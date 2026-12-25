package commands

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"EverythingSuckz/fsb/internal/dl"
	"EverythingSuckz/fsb/internal/utils"

	"github.com/celestix/gotgproto/dispatcher"
	"github.com/celestix/gotgproto/dispatcher/handlers"
	"github.com/celestix/gotgproto/dispatcher/handlers/filters"
	"github.com/celestix/gotgproto/ext"
	tghtml "github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

const playlistLimit = 10

type choice struct {
	uid      int64
	url      string
	playlist bool
	at       time.Time
}

// JobStatus is shown on the web page.
type JobStatus struct {
	Running bool    `json:"running"`
	Stage   string  `json:"stage"`
	Percent float64 `json:"percent"`
	Detail  string  `json:"detail"`
}

var (
	dlMu    sync.Mutex
	choices = map[string]choice{}
	jobs    = map[int64]context.CancelFunc{} // one running job per user
	states  = map[int64]JobStatus{}
	slots   = make(chan struct{}, envInt("DL_CONCURRENCY", 2))
)

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n >= 0 {
		if n == 0 && k == "DL_CONCURRENCY" {
			return def
		}
		return n
	}
	return def
}

func (m *command) LoadDownload(d dispatcher.Dispatcher) {
	for name, h := range map[string]func(*ext.Context, *ext.Update) error{
		"dl": cmdDL, "youtube": cmdDL, "download": cmdDL, "insta": cmdDL,
		"playlist": cmdPlaylist, "search": cmdSearch, "torrent": cmdTorrent,
		"url": cmdURL, "sniff": cmdSniff,
	} {
		d.AddHandler(handlers.NewCommand(name, h))
	}
	d.AddHandler(handlers.NewCallbackQuery(filters.CallbackQuery.Prefix("dl:"), onDownloadCB))
}

// ---------- HTML messages ----------

func render(s string) (string, []tg.MessageEntityClass) {
	text, ents, err := build(parts(tghtml.String(nil, s)))
	if err != nil {
		return s, nil
	}
	return text, ents
}

func say(ctx *ext.Context, uid int64, s string, markup ...tg.ReplyMarkupClass) int {
	text, ents := render(s)
	req := &tg.MessagesSendMessageRequest{Message: text, Entities: ents, NoWebpage: true}
	if len(markup) > 0 {
		req.ReplyMarkup = markup[0]
	}
	m, err := ctx.SendMessage(uid, req)
	if err != nil {
		utils.Logger.Sugar().Warnf("send failed: %v", err)
		return 0
	}
	return m.ID
}

func edit(ctx *ext.Context, uid int64, id int, s string, markup tg.ReplyMarkupClass) {
	text, ents := render(s)
	_, _ = ctx.EditMessage(uid, &tg.MessagesEditMessageRequest{ID: id, Message: text, Entities: ents, ReplyMarkup: markup, NoWebpage: true})
}

func esc(s string) string { return html.EscapeString(s) }

// ---------- force subscribe ----------

func joined(ctx *ext.Context, uid int64) bool {
	name := strings.TrimPrefix(os.Getenv("FORCE_SUB_CHANNEL"), "@")
	if name == "" || IsAdmin(uid) {
		return true
	}
	res, err := ctx.Raw.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: name})
	if err == nil && len(res.Chats) > 0 {
		if ch, ok := res.Chats[0].(*tg.Channel); ok {
			_, err = ctx.Raw.ChannelsGetParticipant(ctx, &tg.ChannelsGetParticipantRequest{
				Channel: ch.AsInput(), Participant: ctx.PeerStorage.GetInputPeerById(uid)})
			if err == nil {
				return true
			}
		}
	}
	say(ctx, uid, "🔒 <b>Join our channel first</b>\nThen send your link again.",
		kb([]tg.KeyboardButtonClass{btnURL("📢 Join @"+name, "https://t.me/"+name)}))
	return false
}

func userGate(ctx *ext.Context, u *ext.Update) (int64, bool) {
	uid, ok := gate(ctx, u)
	return uid, ok && joined(ctx, uid)
}

// ---------- video card ----------

func remember(c choice) string {
	raw := make([]byte, 6)
	_, _ = rand.Read(raw)
	id := hex.EncodeToString(raw)
	dlMu.Lock()
	defer dlMu.Unlock()
	for k, v := range choices {
		if time.Since(v.at) > time.Hour {
			delete(choices, k)
		}
	}
	c.at = time.Now()
	choices[id] = c
	return id
}

func qualityKeyboard(id string, info *dl.Info) *tg.ReplyInlineMarkup {
	btn := func(label, q string) tg.KeyboardButtonClass { return btnCB(label, "dl:"+q+":"+id) }
	heights := map[int]float64{1080: 0, 720: 0, 480: 0, 360: 0}
	if info != nil {
		heights = info.Heights()
	}
	rows := [][]tg.KeyboardButtonClass{{btn("✨ Best quality", "best")}}
	var row []tg.KeyboardButtonClass
	for _, h := range []int{2160, 1440, 1080, 720, 480, 360} {
		size, ok := heights[h]
		if !ok {
			continue
		}
		label := fmt.Sprintf("🎬 %dp", h)
		if size > 0 {
			label += " · " + dl.Size(size)
		}
		row = append(row, btn(label, strconv.Itoa(h)))
		if len(row) == 2 {
			rows, row = append(rows, row), nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	rows = append(rows, []tg.KeyboardButtonClass{btn("🎵 MP3", "mp3")})
	if info != nil {
		rows = append(rows, []tg.KeyboardButtonClass{btn("📝 Captions", "cap"), btn("ℹ️ Details", "info")})
	}
	rows = append(rows, []tg.KeyboardButtonClass{btn("✖️ Close", "close")})
	return kb(rows...)
}

// quick runs a short task with a temporary folder, away from the update handler.
func quick(uid int64, f func(ctx context.Context, bot *ext.Context, dir string) error) {
	go func() {
		bot := Client.CreateContext()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		dir, err := os.MkdirTemp(os.Getenv("DOWNLOAD_DIR"), "q-")
		if err == nil {
			defer os.RemoveAll(dir)
			err = f(ctx, bot, dir)
		}
		if err != nil {
			say(bot, uid, "❌ "+esc(err.Error()))
		}
	}()
}

// offerDownload shows the video card with its quality buttons.
func offerDownload(ctx *ext.Context, u *ext.Update, uid int64, link string, playlist bool) {
	if !joined(ctx, uid) {
		return
	}
	if err := dl.CheckURL(link); err != nil {
		reply(ctx, u, p("⚠️ "+err.Error()))
		return
	}
	id := remember(choice{uid: uid, url: link, playlist: playlist})
	if playlist {
		say(ctx, uid, fmt.Sprintf("📃 <b>Playlist</b> (first %d)\nChoose a quality:", playlistLimit), qualityKeyboard(id, nil))
		return
	}
	wait := say(ctx, uid, "🔍 <i>Reading the link…</i>")
	quick(uid, func(tctx context.Context, bot *ext.Context, dir string) error {
		info, err := dl.Inspect(tctx, dir, link)
		if err != nil {
			edit(bot, uid, wait, "⚠️ <i>No preview:</i> "+esc(err.Error())+"\nYou can still try:", qualityKeyboard(id, nil))
			return nil
		}
		card := fmt.Sprintf("🎬 <b>%s</b>\n\n👤 %s\n⏱ %s", esc(utils.ShortName(info.Title, 120)), esc(info.Uploader), clock(info.Duration))
		if info.ViewCount > 0 {
			card += fmt.Sprintf("\n👁 %d views", info.ViewCount)
		}
		card += "\n\n<b>Choose what you want:</b>"
		if info.Thumbnail != "" {
			text, ents := render(card)
			_, err := bot.SendMedia(uid, &tg.MessagesSendMediaRequest{
				Media: &tg.InputMediaPhotoExternal{URL: info.Thumbnail}, Message: text, Entities: ents, ReplyMarkup: qualityKeyboard(id, info)})
			if err == nil {
				_ = bot.DeleteMessages(uid, []int{wait})
				return nil
			}
		}
		edit(bot, uid, wait, card, qualityKeyboard(id, info))
		return nil
	})
}

func clock(sec float64) string {
	s := int(sec)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// ---------- commands ----------

func withArg(ctx *ext.Context, u *ext.Update, usage string, f func(uid int64, arg string)) error {
	uid, ok := userGate(ctx, u)
	if !ok {
		return endGroups()
	}
	if a := argsAfterCommand(u); a != "" {
		f(uid, a)
	} else {
		say(ctx, uid, esc(usage))
	}
	return endGroups()
}

func cmdDL(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /dl <link> — or just paste a link.", func(uid int64, a string) {
		offerDownload(ctx, u, uid, strings.Fields(a)[0], false)
	})
}

func cmdPlaylist(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /playlist <link>", func(uid int64, a string) {
		offerDownload(ctx, u, uid, strings.Fields(a)[0], true)
	})
}

func pickButtons(uid int64, labels, links []string) *tg.ReplyInlineMarkup {
	var rows [][]tg.KeyboardButtonClass
	for i := range links {
		rows = append(rows, []tg.KeyboardButtonClass{btnCB(labels[i], "dl:pick:"+remember(choice{uid: uid, url: links[i]}))})
	}
	return kb(rows...)
}

func cmdSearch(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /search <words>", func(uid int64, q string) {
		say(ctx, uid, "🔎 <i>Searching…</i>")
		quick(uid, func(tctx context.Context, bot *ext.Context, dir string) error {
			res, err := dl.List(tctx, dir, "ytsearch8:"+q, 8)
			if err != nil {
				return err
			}
			var labels, links []string
			for _, e := range res {
				labels = append(labels, utils.ShortName(e.Title, 45)+" · "+clock(e.Duration))
				links = append(links, e.URL)
			}
			say(bot, uid, "🎯 <b>Results for</b> "+esc(q), pickButtons(uid, labels, links))
			return nil
		})
	})
}

func cmdSniff(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /sniff <page link>", func(uid int64, page string) {
		say(ctx, uid, "🕵️ <i>Looking for video streams…</i>")
		quick(uid, func(tctx context.Context, bot *ext.Context, _ string) error {
			found, err := dl.Sniff(tctx, page)
			if err != nil {
				return err
			}
			if len(found) == 0 {
				return errors.New("no streams found in the page source; try /dl on the same link")
			}
			var labels []string
			for i, l := range found {
				labels = append(labels, fmt.Sprintf("📡 %d · %s", i+1, utils.ShortName(filepath.Base(strings.Split(l, "?")[0]), 40)))
			}
			say(bot, uid, "📡 <b>Streams found</b>", pickButtons(uid, labels, found))
			return nil
		})
	})
}

func cmdURL(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /url <direct file link>. To get a link for a file, just send me the file.", func(uid int64, a string) {
		if err := startJob(uid, a, "", jobDirect); err != nil {
			say(ctx, uid, "⚠️ "+esc(err.Error()))
		}
	})
}

func cmdTorrent(ctx *ext.Context, u *ext.Update) error {
	uid, ok := adminGate(ctx, u)
	if !ok {
		return endGroups()
	}
	link := argsAfterCommand(u)
	if link == "" {
		say(ctx, uid, "Usage: /torrent &lt;magnet or .torrent link&gt;")
	} else if err := startJob(uid, link, "", jobTorrent); err != nil {
		say(ctx, uid, "⚠️ "+esc(err.Error()))
	}
	return endGroups()
}

var captionLangs = [][2]string{{"en", "English"}, {"si", "Sinhala"}, {"ta", "Tamil"}, {"hi", "Hindi"}, {"ar", "Arabic"}}

func onDownloadCB(ctx *ext.Context, u *ext.Update) error {
	cb := u.CallbackQuery
	seg := strings.Split(string(cb.Data), ":")
	if len(seg) != 3 {
		return endGroups()
	}
	q, id, uid := seg[1], seg[2], cb.UserID
	if err := UserAllowed(uid); err != nil {
		answerCB(ctx, cb, err.Error(), true)
		return endGroups()
	}
	dlMu.Lock()
	c, ok := choices[id]
	dlMu.Unlock()
	if !ok || c.uid != uid {
		answerCB(ctx, cb, "This button has expired. Send the link again.", true)
		return endGroups()
	}
	answerCB(ctx, cb, "", false)
	switch {
	case q == "close":
		_ = ctx.DeleteMessages(uid, []int{cb.MsgID})
	case q == "pick":
		offerDownload(ctx, u, uid, c.url, false)
	case q == "info":
		quick(uid, func(tctx context.Context, bot *ext.Context, dir string) error {
			i, err := dl.Inspect(tctx, dir, c.url)
			if err != nil {
				return err
			}
			say(bot, uid, fmt.Sprintf("ℹ️ <b>%s</b>\n📅 %s\n\n%s", esc(i.Title), esc(i.UploadDate), esc(utils.ShortName(i.Description, 1500))))
			return nil
		})
	case q == "cap":
		var row []tg.KeyboardButtonClass
		for _, l := range captionLangs {
			row = append(row, btnCB(l[1], "dl:c_"+l[0]+":"+id))
		}
		say(ctx, uid, "📝 <b>Caption language</b>", kb(row[:3], row[3:]))
	case strings.HasPrefix(q, "c_"):
		lang := strings.TrimPrefix(q, "c_")
		quick(uid, func(tctx context.Context, bot *ext.Context, dir string) error {
			file, err := dl.Captions(tctx, dir, c.url, lang)
			if err != nil {
				return err
			}
			return sendFile(tctx, bot, uid, file, "📝 Captions", nil)
		})
	case dl.Valid(q):
		kind := jobSingle
		if c.playlist {
			kind = jobPlaylist
		}
		if err := startJob(uid, c.url, q, kind); err != nil {
			say(ctx, uid, "⚠️ "+esc(err.Error()))
		}
	}
	return endGroups()
}

// ---------- jobs ----------

type jobKind int

const (
	jobSingle jobKind = iota
	jobPlaylist
	jobTorrent
	jobDirect
)

// StartDownload is used by the web page. The file is delivered to the user's chat.
func StartDownload(uid int64, link, quality string) error {
	if Client == nil {
		return errors.New("the bot is not ready yet")
	}
	if err := UserAllowed(uid); err != nil {
		return err
	}
	if !joined(Client.CreateContext(), uid) {
		return errors.New("join the channel first (see your Telegram chat)")
	}
	if !dl.Valid(quality) {
		return errors.New("unknown quality")
	}
	if err := dl.CheckURL(link); err != nil {
		return err
	}
	return startJob(uid, link, quality, jobSingle)
}

// Status returns the user's current job for the web page.
func Status(uid int64) JobStatus {
	dlMu.Lock()
	defer dlMu.Unlock()
	return states[uid]
}

func setStatus(uid int64, s JobStatus) {
	dlMu.Lock()
	defer dlMu.Unlock()
	states[uid] = s
}

// CancelDownload stops the user's running job.
func CancelDownload(uid int64) bool {
	dlMu.Lock()
	defer dlMu.Unlock()
	cancel, ok := jobs[uid]
	if ok {
		cancel()
	}
	return ok
}

func startJob(uid int64, link, quality string, kind jobKind) error {
	dlMu.Lock()
	defer dlMu.Unlock()
	if _, busy := jobs[uid]; busy {
		return errors.New("you already have a download running — /cancel to stop it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	jobs[uid] = cancel
	states[uid] = JobStatus{Running: true, Stage: "Queued"}
	go func() {
		defer func() {
			cancel()
			dlMu.Lock()
			delete(jobs, uid)
			dlMu.Unlock()
		}()
		runJob(ctx, uid, link, quality, kind)
	}()
	return nil
}

// board is the single status message of a job.
type board struct {
	mu     sync.Mutex
	bot    *ext.Context
	uid    int64
	id     int
	prefix string
	last   time.Time
}

func (b *board) show(p dl.Progress) {
	b.mu.Lock()
	defer b.mu.Unlock()
	detail := ""
	if p.Total > 0 {
		detail = dl.Size(p.Done) + " of " + dl.Size(p.Total)
		if p.Speed > 0 {
			detail += " · " + dl.Size(p.Speed) + "/s"
		}
	}
	setStatus(b.uid, JobStatus{Running: true, Stage: b.prefix + p.Stage, Percent: p.Percent(), Detail: detail})
	// Telegram limits how often a message can be edited
	if b.id == 0 || time.Since(b.last) < 3*time.Second {
		return
	}
	b.last = time.Now()
	edit(b.bot, b.uid, b.id, b.prefix+p.HTML()+"\n\n<i>/cancel to stop</i>", nil)
}

func (b *board) final(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	setStatus(b.uid, JobStatus{Stage: s})
	if b.id != 0 {
		edit(b.bot, b.uid, b.id, esc(s), nil)
	}
}

func runJob(ctx context.Context, uid int64, link, quality string, kind jobKind) {
	bot := Client.CreateContext()
	st := &board{bot: bot, uid: uid, id: say(bot, uid, "⏳ <b>Queued…</b>")}
	fail := func(err error) {
		if errors.Is(ctx.Err(), context.Canceled) {
			st.final("🛑 Cancelled.")
			return
		}
		st.final("❌ " + err.Error())
	}

	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		fail(ctx.Err())
		return
	}

	root, err := os.MkdirTemp(os.Getenv("DOWNLOAD_DIR"), "job-")
	if err != nil {
		fail(err)
		return
	}
	defer os.RemoveAll(root)

	links := []string{link}
	if kind == jobPlaylist {
		entries, err := dl.List(ctx, root, link, playlistLimit)
		if err != nil {
			fail(err)
			return
		}
		links = nil
		for _, e := range entries {
			if dl.CheckURL(e.URL) == nil {
				links = append(links, e.URL)
			}
		}
	}

	failed := 0
	for i, l := range links {
		if len(links) > 1 {
			st.prefix = fmt.Sprintf("[%d/%d] ", i+1, len(links))
		}
		dir := filepath.Join(root, strconv.Itoa(i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			fail(err)
			return
		}
		st.show(dl.Progress{Stage: "🔗 Connecting"})
		var files []string
		var f string
		switch kind {
		case jobTorrent:
			files, err = dl.Torrent(ctx, dir, l, st.show)
		case jobDirect:
			f, err = dl.Fetch(ctx, dir, l, st.show)
			files = []string{f}
		default:
			f, err = dl.Download(ctx, dir, l, quality, st.show)
			files = []string{f}
		}
		for _, f := range files {
			if err != nil {
				break
			}
			err = sendFile(ctx, bot, uid, f, "", st)
		}
		_ = os.RemoveAll(dir)
		if err != nil {
			if ctx.Err() != nil || len(links) == 1 {
				fail(err)
				return
			}
			failed++
			say(bot, uid, st.prefix+"❌ "+esc(err.Error()))
		}
	}
	st.final(fmt.Sprintf("✅ Done — %d sent, %d failed.", len(links)-failed, failed))
}

type upload struct {
	st    *board
	start time.Time
}

func (u upload) Chunk(_ context.Context, s uploader.ProgressState) error {
	p := dl.Progress{Stage: "⬆️ Uploading to Telegram", Done: float64(s.Uploaded), Total: float64(s.Total)}
	if sec := time.Since(u.start).Seconds(); sec > 0 && p.Done > 0 {
		p.Speed = p.Done / sec
		p.ETA = int(max(0, p.Total-p.Done) / p.Speed)
	}
	u.st.show(p)
	return nil
}

// sendFile uploads a file to the user and makes the usual stream link for it.
func sendFile(ctx context.Context, bot *ext.Context, uid int64, path, caption string, st *board) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > dl.MaxBytes {
		return errors.New("the file is over Telegram's 2 GB limit")
	}
	up := uploader.NewUploader(Client.API()).WithPartSize(512 * 1024).WithThreads(4)
	if st != nil {
		up = up.WithProgress(upload{st, time.Now()})
	}
	file, err := up.FromPath(ctx, path)
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	name := filepath.Base(path)
	mt := mime.TypeByExtension(filepath.Ext(name))
	attrs := []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4":
		dur, w, h := dl.Probe(ctx, path)
		mt = "video/mp4"
		attrs = append(attrs, &tg.DocumentAttributeVideo{SupportsStreaming: true, Duration: dur, W: w, H: h})
	case ".mp3":
		dur, _, _ := dl.Probe(ctx, path)
		mt = "audio/mpeg"
		attrs = append(attrs, &tg.DocumentAttributeAudio{Duration: int(dur), Title: strings.TrimSuffix(name, ".mp3")})
	}
	if mt == "" {
		mt = "application/octet-stream"
	}
	if caption == "" {
		caption = fmt.Sprintf("📥 %s\n💾 %s", utils.ShortName(name, 80), dl.Size(float64(info.Size())))
	}
	msg, err := bot.SendMedia(uid, &tg.MessagesSendMediaRequest{
		Message: caption,
		Media:   &tg.InputMediaUploadedDocument{File: file, MimeType: mt, Attributes: attrs},
	})
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	if st == nil {
		return nil
	}
	rec, err := createLink(bot, uid, msg.ID, msg.Media)
	if err != nil {
		say(bot, uid, "⚠️ File sent, but no link was made: "+esc(err.Error()))
		return nil
	}
	say(bot, uid, "🔗 <b>Stream / download link</b>\n<code>"+esc(streamURL(rec))+"</code>")
	return nil
}
