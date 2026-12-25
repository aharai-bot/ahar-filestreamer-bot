package dl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Info is the metadata shown on the video card.
type Info struct {
	Title       string
	Thumbnail   string
	Uploader    string
	Description string
	Duration    float64
	ViewCount   int64  `json:"view_count"`
	UploadDate  string `json:"upload_date"`
	Formats     []struct {
		Height         int
		Vcodec, Acodec string
		Filesize       float64
		FilesizeApprox float64 `json:"filesize_approx"`
	}
}

// Heights maps each offered resolution that exists to an estimated size (0 = unknown).
func (i *Info) Heights() map[int]float64 {
	var audio float64
	for _, f := range i.Formats {
		if f.Vcodec == "none" {
			audio = max(audio, f.Filesize, f.FilesizeApprox)
		}
	}
	out := map[int]float64{}
	for _, h := range []int{2160, 1440, 1080, 720, 480, 360} {
		for _, f := range i.Formats {
			// within 10% so that odd sizes such as 1012p still count as 1080p
			if f.Vcodec != "none" && f.Height <= h && f.Height*10 >= h*9 {
				size := max(f.Filesize, f.FilesizeApprox)
				if size > 0 && (f.Acodec == "none" || f.Acodec == "") {
					size += audio
				}
				out[h] = max(out[h], size)
			}
		}
	}
	return out
}

// Inspect reads a link's metadata without downloading it.
func Inspect(ctx context.Context, dir, link string) (*Info, error) {
	args, err := baseArgs(ctx, dir, link)
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	if err := run(ctx, func(l string) { out.WriteString(l) }, "yt-dlp", append(args, "--no-playlist", "-J", "--", link)...); err != nil {
		return nil, err
	}
	i := &Info{}
	return i, json.Unmarshal([]byte(out.String()), i)
}

// Captions saves subtitles in lang as .srt and returns the file.
func Captions(ctx context.Context, dir, link, lang string) (string, error) {
	args, err := baseArgs(ctx, dir, link)
	if err != nil {
		return "", err
	}
	args = append(args, "--no-playlist", "--restrict-filenames", "--skip-download", "--write-subs", "--write-auto-subs",
		"--sub-langs", lang, "--convert-subs", "srt", "-o", filepath.Join(dir, "%(title).60s.%(ext)s"), "--", link)
	if err := run(ctx, func(string) {}, "yt-dlp", args...); err != nil {
		return "", err
	}
	found, _ := filepath.Glob(filepath.Join(dir, "*.srt"))
	if len(found) == 0 {
		return "", errors.New("no captions in that language")
	}
	return found[0], nil
}

// web refuses to connect to private addresses, including after redirects.
var web = &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{
	Timeout: 20 * time.Second,
	Control: func(_, address string, _ syscall.RawConn) error {
		host, _, _ := net.SplitHostPort(address)
		ip := net.ParseIP(host)
		if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return errors.New("that address is not allowed")
		}
		return nil
	},
}).DialContext}}

func get(ctx context.Context, link string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, errors.New("bad link")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0 Safari/537.36")
	res, err := web.Do(req)
	if err != nil {
		return nil, errors.New("could not open that link")
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("the server answered %d", res.StatusCode)
	}
	return res, nil
}

var mediaRe = regexp.MustCompile(`https?://[^"'\s\\<>]+\.(?:m3u8|mpd|mp4|webm|mkv)(?:\?[^"'\s\\<>]*)?`)

// Sniff finds media links written in a page's HTML. It does not run JavaScript.
func Sniff(ctx context.Context, link string) ([]string, error) {
	res, err := get(ctx, link)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 5<<20))
	if err != nil {
		return nil, err
	}
	body = bytes.ReplaceAll(body, []byte(`\/`), []byte("/"))
	seen := map[string]bool{}
	var out []string
	for _, m := range mediaRe.FindAllString(string(body), -1) {
		m = strings.ReplaceAll(m, "&amp;", "&")
		if !seen[m] && len(out) < 8 {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out, nil
}

type counter struct {
	total, done float64
	start       time.Time
	report      func(Progress)
}

func (c *counter) Write(b []byte) (int, error) {
	c.done += float64(len(b))
	if int64(c.done) > MaxBytes {
		return 0, errors.New("the file is over 2 GB")
	}
	p := Progress{Stage: "⬇️ Downloading", Done: c.done, Total: c.total}
	if s := time.Since(c.start).Seconds(); s > 0 {
		p.Speed = c.done / s
		if c.total > c.done {
			p.ETA = int((c.total - c.done) / p.Speed)
		}
	}
	c.report(p)
	return len(b), nil
}

// Fetch downloads a direct file link into dir.
func Fetch(ctx context.Context, dir, link string, progress func(Progress)) (string, error) {
	res, err := get(ctx, link)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.ContentLength > MaxBytes {
		return "", errors.New("the file is over 2 GB")
	}
	name := path.Base(res.Request.URL.Path)
	if _, p, err := mime.ParseMediaType(res.Header.Get("Content-Disposition")); err == nil && p["filename"] != "" {
		name = p["filename"]
	}
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == ".." || name == "/" || len(name) > 180 {
		name = "download.bin"
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	defer f.Close()
	c := &counter{total: float64(max(0, res.ContentLength)), start: time.Now(), report: progress}
	if _, err := io.Copy(f, io.TeeReader(res.Body, c)); err != nil {
		return "", err
	}
	return f.Name(), nil
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// Speedtest measures the server's speed against Cloudflare, in Mbit/s.
func Speedtest(ctx context.Context) (down, up float64, err error) {
	start := time.Now()
	res, err := get(ctx, "https://speed.cloudflare.com/__down?bytes=25000000")
	if err != nil {
		return 0, 0, err
	}
	n, err := io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if err != nil {
		return 0, 0, err
	}
	down = float64(n) * 8 / 1e6 / time.Since(start).Seconds()
	start = time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://speed.cloudflare.com/__up", io.LimitReader(zeros{}, 10_000_000))
	req.ContentLength = 10_000_000
	r2, err := web.Do(req)
	if err != nil {
		return down, 0, err
	}
	r2.Body.Close()
	return down, 80 / time.Since(start).Seconds(), nil
}

// Shell runs a command for the bot owner without the bot's secrets in its environment.
func Shell(ctx context.Context, command string) (string, error) {
	var out strings.Builder
	err := run(ctx, func(l string) {
		if out.Len() < 3500 {
			out.WriteString(l + "\n")
		}
	}, "sh", "-c", command)
	return out.String(), err
}
