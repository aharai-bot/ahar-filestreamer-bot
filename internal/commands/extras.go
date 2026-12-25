package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/dl"
	"EverythingSuckz/fsb/internal/store"
	"EverythingSuckz/fsb/internal/utils"

	"github.com/celestix/gotgproto/dispatcher"
	"github.com/celestix/gotgproto/dispatcher/handlers"
	"github.com/celestix/gotgproto/ext"
	"github.com/gotd/td/tg"
)

func (m *command) LoadExtras(d dispatcher.Dispatcher) {
	for name, h := range map[string]func(*ext.Context, *ext.Update) error{
		"tools": cmdTools, "lens": cmdLens, "feedback": cmdFeedback,
		"subscribe": cmdSubscribe, "unsubscribe": cmdUnsubscribe, "channels": cmdChannels, "search_channel": cmdSearchChannel,
		"stats": cmdStats, "speedtest": cmdSpeedtest, "logs": cmdLogs, "restart": cmdRestart, "backup": cmdBackup,
		"delall": cmdDelAll, "shell": cmdShell,
	} {
		d.AddHandler(handlers.NewCommand(name, h))
	}
	go background()
}

func cmdTools(ctx *ext.Context, u *ext.Update) error {
	uid, ok := gate(ctx, u)
	if !ok {
		return endGroups()
	}
	s := `⚡ <b>Ahar All-In-One</b>

<b>⬇️ Download</b>
Paste any link, or use /dl /playlist /search /url /sniff

<b>📺 YouTube</b>
/search_channel /subscribe /unsubscribe /channels

<b>🔍 Search by image</b>
/lens (reply to a photo)

<b>🧰 Tools</b>
/stats /speedtest /cancel /feedback /myfiles`
	if IsOwner(uid) {
		s += "\n\n<b>👑 Owner</b>\n/torrent /logs /backup /restart /delall /shell"
	}
	say(ctx, uid, s)
	return endGroups()
}

// ---------- Lens, feedback ----------

func cmdLens(ctx *ext.Context, u *ext.Update) error {
	uid, ok := userGate(ctx, u)
	if !ok {
		return endGroups()
	}
	m := repliedMessage(ctx, u, uid)
	if m == nil || m.Media == nil {
		say(ctx, uid, "🔍 Reply to a photo with /lens.")
		return endGroups()
	}
	if _, isPhoto := m.Media.(*tg.MessageMediaPhoto); !isPhoto {
		say(ctx, uid, "🔍 Lens works with photos.")
		return endGroups()
	}
	// Google needs to fetch the picture, so it gets a link that expires in one hour
	hour := 1
	rec, err := createLinkFrom(ctx, uid, uid, m.ID, m.Media, LinkOptions{ExpiryHours: &hour})
	if err != nil {
		say(ctx, uid, "❌ "+esc(err.Error()))
		return endGroups()
	}
	say(ctx, uid, "🔍 <b>Google Lens</b>\nTap to search. Google can see this photo for one hour.",
		kb([]tg.KeyboardButtonClass{btnURL("Open in Lens", "https://lens.google.com/uploadbyurl?url="+url.QueryEscape(streamURL(rec)))}))
	return endGroups()
}

func cmdFeedback(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /feedback <message>", func(uid int64, a string) {
		for _, o := range config.ValueOf.Admins {
			say(ctx, o, fmt.Sprintf("💬 <b>Feedback</b> from <code>%d</code>\n%s", uid, esc(a)))
		}
		say(ctx, uid, "💙 Thanks, your feedback was sent.")
	})
}

// ---------- subscriptions ----------

type channel struct {
	Name, Last string
	Subs       map[int64]bool
}

var subMu sync.Mutex

func subsPath() string { return filepath.Join(filepath.Dir(config.ValueOf.DBPath), "subs.json") }

func loadSubs() map[string]*channel {
	m := map[string]*channel{}
	if b, err := os.ReadFile(subsPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func saveSubs(m map[string]*channel) error {
	b, _ := json.Marshal(m)
	return os.WriteFile(subsPath(), b, 0o600)
}

func channelURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || u.Scheme != "https" || (u.Host != "youtube.com" && u.Host != "www.youtube.com") || u.Path == "" {
		return "", errors.New("send a https://youtube.com/@channel link")
	}
	return "https://www.youtube.com" + strings.TrimSuffix(u.Path, "/videos") + "/videos", nil
}

func subscribe(ctx *ext.Context, uid int64, raw string) {
	link, err := channelURL(raw)
	if err != nil {
		say(ctx, uid, "⚠️ "+esc(err.Error()))
		return
	}
	quick(uid, func(tctx context.Context, bot *ext.Context, dir string) error {
		latest, err := dl.List(tctx, dir, link, 1)
		if err != nil || len(latest) == 0 {
			return errors.New("could not read that channel")
		}
		subMu.Lock()
		defer subMu.Unlock()
		m := loadSubs()
		c := m[link]
		if c == nil {
			name := strings.TrimSuffix(strings.TrimPrefix(link, "https://www.youtube.com/"), "/videos")
			c = &channel{Name: name, Last: latest[0].URL, Subs: map[int64]bool{}}
			m[link] = c
		}
		c.Subs[uid] = true
		if err := saveSubs(m); err != nil {
			return err
		}
		say(bot, uid, "🔔 Subscribed to <b>"+esc(c.Name)+"</b>")
		return nil
	})
}

func cmdSubscribe(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /subscribe <channel link>", func(uid int64, a string) { subscribe(ctx, uid, a) })
}

func cmdUnsubscribe(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /unsubscribe <channel link>", func(uid int64, a string) {
		link, err := channelURL(a)
		if err != nil {
			say(ctx, uid, "⚠️ "+esc(err.Error()))
			return
		}
		subMu.Lock()
		defer subMu.Unlock()
		m := loadSubs()
		if c := m[link]; c != nil && c.Subs[uid] {
			delete(c.Subs, uid)
			if len(c.Subs) == 0 {
				delete(m, link)
			}
			_ = saveSubs(m)
			say(ctx, uid, "🔕 Unsubscribed.")
		} else {
			say(ctx, uid, "You are not subscribed to that channel.")
		}
	})
}

// Channels lists the user's subscriptions (also used by the web page).
func Channels(uid int64) []string {
	subMu.Lock()
	defer subMu.Unlock()
	out := []string{}
	for link, c := range loadSubs() {
		if c.Subs[uid] {
			out = append(out, link)
		}
	}
	return out
}

func cmdChannels(ctx *ext.Context, u *ext.Update) error {
	uid, ok := gate(ctx, u)
	if ok {
		s := "📺 <b>Your channels</b>\n"
		for _, l := range Channels(uid) {
			s += "\n• " + esc(l)
		}
		say(ctx, uid, s)
	}
	return endGroups()
}

func cmdSearchChannel(ctx *ext.Context, u *ext.Update) error {
	return withArg(ctx, u, "Usage: /search_channel <name>", func(uid int64, q string) {
		quick(uid, func(tctx context.Context, bot *ext.Context, dir string) error {
			res, err := dl.List(tctx, dir, "https://www.youtube.com/results?sp=EgIQAg%3D%3D&search_query="+url.QueryEscape(q), 6)
			if err != nil {
				return err
			}
			s := "📺 <b>Channels</b> — copy a command to subscribe:\n"
			for _, e := range res {
				s += fmt.Sprintf("\n<b>%s</b>\n<code>/subscribe %s</code>\n", esc(e.Title), esc(e.URL))
			}
			say(bot, uid, s)
			return nil
		})
	})
}

// ---------- background: new videos and daily music ----------

func background() {
	subTick := time.NewTicker(12 * time.Hour)
	hourTick := time.NewTicker(time.Hour)
	lastDay := ""
	for {
		select {
		case <-subTick.C:
			checkSubs()
		case now := <-hourTick.C:
			day := now.Format("2006-01-02")
			if os.Getenv("DAILY_MUSIC") == "true" && now.Hour() == envInt("DAILY_HOUR", 10) && day != lastDay {
				lastDay = day
				dailyMusic()
			}
		}
	}
}

func latestOf(link string, n int) []dl.Entry {
	dir, err := os.MkdirTemp("", "bg-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := dl.List(ctx, dir, link, n)
	if err != nil {
		utils.Logger.Sugar().Warnf("background lookup failed: %v", err)
	}
	return res
}

func checkSubs() {
	subMu.Lock()
	snapshot := loadSubs()
	subMu.Unlock()
	for link := range snapshot {
		res := latestOf(link, 1)
		if len(res) == 0 {
			continue
		}
		subMu.Lock()
		m := loadSubs()
		c := m[link]
		fresh := c != nil && c.Last != res[0].URL
		if fresh {
			c.Last = res[0].URL
			_ = saveSubs(m)
		}
		subMu.Unlock()
		if !fresh {
			continue
		}
		bot := Client.CreateContext()
		for uid := range c.Subs {
			if UserAllowed(uid) == nil {
				say(bot, uid, fmt.Sprintf("🔔 <b>New video from %s</b>\n\n🎬 %s\n%s\n\n<i>Send the link back to download it.</i>", esc(c.Name), esc(res[0].Title), esc(res[0].URL)))
				time.Sleep(200 * time.Millisecond)
			}
		}
	}
}

func dailyMusic() {
	queries := []string{"new music videos", "trending songs", "popular pop songs", "lofi mix"}
	res := latestOf("ytsearch15:"+queries[rand.IntN(len(queries))], 15)
	if len(res) == 0 {
		return
	}
	e := res[rand.IntN(len(res))]
	bot := Client.CreateContext()
	for _, uid := range store.Default.AllUserIDs() {
		if UserAllowed(uid) == nil {
			say(bot, uid, "🌟 <b>Daily music pick</b>\n\n🎵 "+esc(e.Title)+"\n"+esc(e.URL))
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// ---------- system ----------

func cmdStats(ctx *ext.Context, u *ext.Update) error {
	uid, ok := gate(ctx, u)
	if !ok {
		return endGroups()
	}
	dlMu.Lock()
	active := len(jobs)
	dlMu.Unlock()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	users, _ := store.Default.UserCount()
	s := fmt.Sprintf("📊 <b>Stats</b>\n\n⏱ Up %s\n⬇️ Active jobs: %d\n👥 Users: %d\n🧠 Bot memory: %s\n🖥 CPUs: %d",
		utils.TimeFormat(uint64(time.Since(StartTime).Seconds())), active, users, dl.Size(float64(mem.Sys)), runtime.NumCPU())
	say(ctx, uid, s)
	return endGroups()
}

func cmdSpeedtest(ctx *ext.Context, u *ext.Update) error {
	uid, ok := adminGate(ctx, u)
	if !ok {
		return endGroups()
	}
	say(ctx, uid, "🚀 <i>Testing…</i>")
	quick(uid, func(tctx context.Context, bot *ext.Context, _ string) error {
		down, up, err := dl.Speedtest(tctx)
		if err != nil {
			return err
		}
		say(bot, uid, fmt.Sprintf("🚀 <b>Speed test</b>\n⬇️ %.0f Mbit/s\n⬆️ %.0f Mbit/s", down, up))
		return nil
	})
	return endGroups()
}

func sendToOwner(uid int64, files ...string) {
	quick(uid, func(tctx context.Context, bot *ext.Context, _ string) error {
		for _, f := range files {
			if _, err := os.Stat(f); err != nil {
				continue
			}
			if err := sendFile(tctx, bot, uid, f, "📎 "+filepath.Base(f), nil); err != nil {
				return err
			}
		}
		return nil
	})
}

func cmdLogs(ctx *ext.Context, u *ext.Update) error {
	if uid, ok := ownerGate(ctx, u); ok {
		sendToOwner(uid, "logs/app.log")
	}
	return endGroups()
}

func cmdBackup(ctx *ext.Context, u *ext.Update) error {
	if uid, ok := ownerGate(ctx, u); ok {
		_ = store.Default.Flush()
		sendToOwner(uid, config.ValueOf.DBPath, subsPath())
	}
	return endGroups()
}

func cmdRestart(ctx *ext.Context, u *ext.Update) error {
	uid, ok := ownerGate(ctx, u)
	if !ok {
		return endGroups()
	}
	say(ctx, uid, "♻️ Restarting…")
	_ = store.Default.Flush()
	// a non-zero exit makes Koyeb / Docker start the container again
	time.AfterFunc(2*time.Second, func() { os.Exit(1) })
	return endGroups()
}

func cmdDelAll(ctx *ext.Context, u *ext.Update) error {
	uid, ok := ownerGate(ctx, u)
	if ok {
		dlMu.Lock()
		n := len(jobs)
		for _, cancel := range jobs {
			cancel()
		}
		dlMu.Unlock()
		say(ctx, uid, fmt.Sprintf("🧹 Stopped %d jobs.", n))
	}
	return endGroups()
}

func cmdShell(ctx *ext.Context, u *ext.Update) error {
	uid, ok := ownerGate(ctx, u)
	if !ok {
		return endGroups()
	}
	cmd := argsAfterCommand(u)
	if os.Getenv("ENABLE_SHELL") != "true" || cmd == "" {
		say(ctx, uid, "Set <code>ENABLE_SHELL=true</code>, then use /shell &lt;command&gt;.")
		return endGroups()
	}
	quick(uid, func(tctx context.Context, bot *ext.Context, _ string) error {
		out, err := dl.Shell(tctx, cmd)
		if err != nil {
			out += "\n" + err.Error()
		}
		say(bot, uid, "<pre>"+esc(utils.ShortName(out+" ", 3500))+"</pre>")
		return nil
	})
	return endGroups()
}

