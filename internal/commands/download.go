package commands

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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

var (
	dlMu    sync.Mutex
	choices = map[string]choice{}
	jobs    = map[int64]context.CancelFunc{} // one running job per user
	slots   = make(chan struct{}, envInt("DL_CONCURRENCY", 2))
)

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n > 0 {
		return n
	}
	return def
}

func (m *command) LoadDownload(d dispatcher.Dispatcher) {
	for _, name := range []string{"dl", "youtube", "download", "insta"} {
		d.AddHandler(handlers.NewCommand(name, cmdDL))
	}
	d.AddHandler(handlers.NewCommand("playlist", cmdPlaylist))
	d.AddHandler(handlers.NewCommand("search", cmdSearch))
	d.AddHandler(handlers.NewCommand("torrent", cmdTorrent))
	d.AddHandler(handlers.NewCallbackQuery(filters.CallbackQuery.Prefix("dl:"), onDownloadCB))
}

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

func qualityKeyboard(id string) *tg.ReplyInlineMarkup {
	btn := func(label, q string) tg.KeyboardButtonClass { return btnCB(label, "dl:"+q+":"+id) }
	return kb(
		[]tg.KeyboardButtonClass{btn("✨ Best", "best")},
		[]tg.KeyboardButtonClass{btn("🎬 1080p", "1080"), btn("🎬 720p", "720")},
		[]tg.KeyboardButtonClass{btn("📱 480p", "480"), btn("📱 360p", "360")},
		[]tg.KeyboardButtonClass{btn("🎵 MP3", "mp3")},
	)
}

// offerDownload shows the quality buttons for a link.
func offerDownload(ctx *ext.Context, u *ext.Update, uid int64, link string, playlist bool) {
	if err := dl.CheckURL(link); err != nil {
		reply(ctx, u, p("⚠️ "+err.Error()))
		return
	}
	title := "⬇️ Choose a quality"
	if playlist {
		title = fmt.Sprintf("📃 Playlist (first %d) — choose a quality", playlistLimit)
	}
	replyKb(ctx, u, qualityKeyboard(remember(choice{uid: uid, url: link, playlist: playlist})), b(title))
}

func linkArg(ctx *ext.Context, u *ext.Update, playlist bool, usage string) error {
	uid, ok := gate(ctx, u)
	if !ok {
		return endGroups()
	}
	f := strings.Fields(argsAfterCommand(u))
	if len(f) == 0 {
		reply(ctx, u, p(usage))
		return endGroups()
	}
	offerDownload(ctx, u, uid, f[0], playlist)
	return endGroups()
}

func cmdDL(ctx *ext.Context, u *ext.Update) error {
	return linkArg(ctx, u, false, "Usage: /dl <link> — or just paste a link.")
}

func cmdPlaylist(ctx *ext.Context, u *ext.Update) error {
	return linkArg(ctx, u, true, "Usage: /playlist <link>")
}

func cmdSearch(ctx *ext.Context, u *ext.Update) error {
	uid, ok := gate(ctx, u)
	if !ok {
		return endGroups()
	}
	q := argsAfterCommand(u)
	if q == "" {
		reply(ctx, u, p("Usage: /search <words>"))
		return endGroups()
	}
	reply(ctx, u, p("🔎 Searching…"))
	go func() {
		bg := Client.CreateContext()
		dir, err := os.MkdirTemp("", "search-")
		if err != nil {
			return
		}
		defer os.RemoveAll(dir)
		tctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, err := dl.List(tctx, dir, "ytsearch6:"+q, 6)
		if err != nil || len(res) == 0 {
			msg := "No results."
			if err != nil {
				msg = "❌ " + err.Error()
			}
			say(bg, uid, msg)
			return
		}
		var rows [][]tg.KeyboardButtonClass
		for _, e := range res {
			label := fmt.Sprintf("%s · %d:%02d", utils.ShortName(e.Title, 45), int(e.Duration)/60, int(e.Duration)%60)
			rows = append(rows, []tg.KeyboardButtonClass{btnCB(label, "dl:pick:"+remember(choice{uid: uid, url: e.URL}))})
		}
		_, _ = bg.SendMessage(uid, &tg.MessagesSendMessageRequest{Message: "Results — tap one:", ReplyMarkup: kb(rows...)})
	}()
	return endGroups()
}

func cmdTorrent(ctx *ext.Context, u *ext.Update) error {
	uid, ok := adminGate(ctx, u)
	if !ok {
		return endGroups()
	}
	link := argsAfterCommand(u)
	if link == "" {
		reply(ctx, u, p("Usage: /torrent <magnet or .torrent link>"))
		return endGroups()
	}
	if err := startJob(uid, link, "", jobTorrent); err != nil {
		reply(ctx, u, p("⚠️ "+err.Error()))
	}
	return endGroups()
}

func onDownloadCB(ctx *ext.Context, u *ext.Update) error {
	cb := u.CallbackQuery
	parts := strings.Split(string(cb.Data), ":")
	if len(parts) != 3 {
		return endGroups()
	}
	q, id, uid := parts[1], parts[2], cb.UserID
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
	if q == "pick" {
		answerCB(ctx, cb, "", false)
		_, _ = ctx.EditMessage(uid, &tg.MessagesEditMessageRequest{ID: cb.MsgID, Message: "⬇️ Choose a quality", ReplyMarkup: qualityKeyboard(id)})
		return endGroups()
	}
	kind := jobSingle
	if c.playlist {
		kind = jobPlaylist
	}
	if !dl.Valid(q) {
		return endGroups()
	}
	if err := startJob(uid, c.url, q, kind); err != nil {
		answerCB(ctx, cb, err.Error(), true)
		return endGroups()
	}
	answerCB(ctx, cb, "Starting…", false)
	return endGroups()
}

type jobKind int

const (
	jobSingle jobKind = iota
	jobPlaylist
	jobTorrent
)

// StartDownload is used by the web page. The file is delivered to the user's chat.
func StartDownload(uid int64, link, quality string) error {
	if Client == nil {
		return errors.New("the bot is not ready yet")
	}
	if err := UserAllowed(uid); err != nil {
		return err
	}
	if !dl.Valid(quality) {
		return errors.New("unknown quality")
	}
	if err := dl.CheckURL(link); err != nil {
		return err
	}
	return startJob(uid, link, quality, jobSingle)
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

func say(ctx *ext.Context, uid int64, text string) int {
	m, err := ctx.SendMessage(uid, &tg.MessagesSendMessageRequest{Message: text, NoWebpage: true})
	if err != nil {
		utils.Logger.Sugar().Warnf("send failed: %v", err)
		return 0
	}
	return m.ID
}

func runJob(ctx context.Context, uid int64, link, quality string, kind jobKind) {
	bot := Client.CreateContext()
	status := say(bot, uid, "⏳ Queued…  (/cancel to stop)")
	var last time.Time
	show := func(text string, force bool) {
		if status == 0 || (!force && time.Since(last) < 4*time.Second) {
			return
		}
		last = time.Now()
		_, _ = bot.EditMessage(uid, &tg.MessagesEditMessageRequest{ID: status, Message: text})
	}
	fail := func(err error) {
		if errors.Is(err, context.Canceled) {
			show("🛑 Cancelled.", true)
			return
		}
		show("❌ "+err.Error(), true)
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
		links = links[:0]
		for _, e := range entries {
			if dl.CheckURL(e.URL) == nil {
				links = append(links, e.URL)
			}
		}
	}

	failed := 0
	for i, l := range links {
		prefix := ""
		if len(links) > 1 {
			prefix = fmt.Sprintf("[%d/%d] ", i+1, len(links))
		}
		dir := filepath.Join(root, strconv.Itoa(i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			fail(err)
			return
		}
		show(prefix+"⬇️ Downloading…", true)
		progress := func(s string) { show(prefix+"⬇️ "+s, false) }
		var files []string
		if kind == jobTorrent {
			files, err = dl.Torrent(ctx, dir, l, progress)
		} else {
			var f string
			f, err = dl.Download(ctx, dir, l, quality, progress)
			files = []string{f}
		}
		for _, f := range files {
			if err != nil {
				break
			}
			show(prefix+"⬆️ Uploading "+utils.ShortName(filepath.Base(f), 50), true)
			err = deliver(ctx, bot, uid, f)
		}
		_ = os.RemoveAll(dir)
		if err != nil {
			if ctx.Err() != nil || len(links) == 1 {
				fail(err)
				return
			}
			failed++
			say(bot, uid, prefix+"❌ "+err.Error())
		}
	}
	show(fmt.Sprintf("✅ Done — %d sent, %d failed.", len(links)-failed, failed), true)
}

// deliver uploads the file to the user, then makes the usual stream link for it.
func deliver(ctx context.Context, bot *ext.Context, uid int64, path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Size() > dl.MaxBytes {
		return errors.New("the file is over Telegram's 2 GB limit")
	}
	file, err := uploader.NewUploader(Client.API()).WithPartSize(512 * 1024).WithThreads(4).FromPath(ctx, path)
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	name := filepath.Base(path)
	mt := mime.TypeByExtension(filepath.Ext(name))
	attrs := []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}
	dur, w, h := dl.Probe(ctx, path)
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4":
		mt = "video/mp4"
		attrs = append(attrs, &tg.DocumentAttributeVideo{SupportsStreaming: true, Duration: dur, W: w, H: h})
	case ".mp3":
		mt = "audio/mpeg"
		attrs = append(attrs, &tg.DocumentAttributeAudio{Duration: int(dur), Title: strings.TrimSuffix(name, ".mp3")})
	}
	if mt == "" {
		mt = "application/octet-stream"
	}
	msg, err := bot.SendMedia(uid, &tg.MessagesSendMediaRequest{
		Message: "📥 " + utils.ShortName(name, 80),
		Media:   &tg.InputMediaUploadedDocument{File: file, MimeType: mt, Attributes: attrs},
	})
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	rec, err := createLink(bot, uid, msg.ID, msg.Media)
	if err != nil {
		say(bot, uid, "⚠️ File sent, but no link was made: "+err.Error())
		return nil
	}
	say(bot, uid, "🔗 "+streamURL(rec))
	return nil
}
