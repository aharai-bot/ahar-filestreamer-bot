// Package dl drives yt-dlp and aria2c. It uses only the standard library.
package dl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// MaxBytes is just under Telegram's 2000 MiB upload limit for bots.
const MaxBytes = int64(1990) << 20

// Qualities are the choices offered to users.
var Qualities = []string{"best", "2160", "1440", "1080", "720", "480", "360", "mp3"}

// Valid reports whether q is one of Qualities.
func Valid(q string) bool {
	for _, x := range Qualities {
		if x == q {
			return true
		}
	}
	return false
}

// CheckURL allows only public http(s) addresses.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("send a full http(s) link")
	}
	ips, err := net.LookupIP(u.Hostname())
	if err != nil {
		return errors.New("that host could not be found")
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return errors.New("that address is not allowed")
		}
	}
	return nil
}

// fetchCookies downloads a fresh cookie file into dir. It is called before every
// yt-dlp run. It returns "" with no error when COOKIES_URL is not set.
func fetchCookies(ctx context.Context, dir, source string) (string, error) {
	src := os.Getenv(source)
	if src == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return "", errors.New("COOKIES_URL is not a valid URL")
	}
	req.Header.Set("Cache-Control", "no-cache")
	if t := os.Getenv("COOKIES_TOKEN"); t != "" {
		req.Header.Set("Authorization", "Bearer "+t)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		// the error text would contain the secret URL, so it is not passed on
		return "", errors.New("could not reach the cookie server")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cookie server answered %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return "", errors.New("could not read the cookie file")
	}
	body = bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	if !bytes.Contains(body, []byte("\t")) {
		return "", errors.New("the cookie file is not in Netscape cookies.txt format")
	}
	if !bytes.HasPrefix(body, []byte("# ")) {
		body = append([]byte("# Netscape HTTP Cookie File\n"), body...)
	}
	path := filepath.Join(dir, ".cookies.txt")
	return path, os.WriteFile(path, body, 0o600)
}

// run executes a tool with a minimal environment (no bot secrets), calling
// onLine for every stdout line.
func run(ctx context.Context, onLine func(string), name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "LANG=C.UTF-8"}
	setGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s is not installed", name)
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		onLine(sc.Text())
	}
	_, _ = io.Copy(io.Discard, out)
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		msg := lines[len(lines)-1]
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

func baseArgs(ctx context.Context, dir string, link ...string) ([]string, error) {
	args := []string{"--ignore-config", "--no-warnings", "--js-runtimes", "node", "--socket-timeout", "30", "--retries", "5"}
	source := "COOKIES_URL"
	if len(link) > 0 && strings.Contains(link[0], "instagram.com") && os.Getenv("INSTAGRAM_COOKIES_URL") != "" {
		source = "INSTAGRAM_COOKIES_URL"
	}
	cookies, err := fetchCookies(ctx, dir, source)
	if err != nil {
		return nil, err
	}
	if cookies != "" {
		args = append(args, "--cookies", cookies)
	}
	return args, nil
}

// Download saves one video or audio file into dir and returns its path.
func Download(ctx context.Context, dir, link, quality string, progress func(Progress)) (string, error) {
	args, err := baseArgs(ctx, dir, link)
	if err != nil {
		return "", err
	}
	args = append(args, "--no-playlist", "--restrict-filenames", "--newline", "--progress", "--no-simulate",
		"--max-filesize", strconv.FormatInt(MaxBytes, 10),
		"--progress-template", "download:PROG %(progress.downloaded_bytes)s %(progress.total_bytes,progress.total_bytes_estimate)s %(progress.speed)s %(progress.eta)s %(info.vcodec)s",
		"--progress-template", "postprocess:POST %(progress.postprocessor)s",
		"--print", "after_move:FILE %(filepath)s",
		"-o", filepath.Join(dir, "%(title).80s_%(id)s.%(ext)s"))
	switch quality {
	case "mp3":
		args = append(args, "-f", "ba/b", "-x", "--audio-format", "mp3", "--audio-quality", "0", "--embed-metadata")
	case "best":
		args = append(args, "-S", "ext:mp4:m4a", "--merge-output-format", "mp4")
	default:
		args = append(args, "-S", "res:"+quality+",ext:mp4:m4a", "--merge-output-format", "mp4")
	}
	var file string
	err = run(ctx, func(l string) {
		if v, ok := strings.CutPrefix(l, "FILE "); ok {
			file = v
		} else if v, ok := strings.CutPrefix(l, "PROG "); ok {
			progress(parseProgress(v))
		} else if strings.HasPrefix(l, "POST ") {
			progress(Progress{Stage: "⚙️ Processing (merge / convert)"})
		}
	}, "yt-dlp", append(args, "--", link)...)
	// YouTube bot checks: retry once with other player clients
	if err != nil && (strings.Contains(err.Error(), "not a bot") || strings.Contains(err.Error(), "needs to be reloaded")) {
		args = append(args, "--extractor-args", "youtube:player_client=tv,web_embedded,mweb")
		err = run(ctx, func(l string) {
			if v, ok := strings.CutPrefix(l, "FILE "); ok {
				file = v
			} else if v, ok := strings.CutPrefix(l, "PROG "); ok {
				progress(parseProgress(v))
			}
		}, "yt-dlp", append(args, "--", link)...)
	}
	if err != nil {
		return "", err
	}
	if file == "" {
		return "", errors.New("nothing was downloaded (the file may be over 2 GB)")
	}
	return file, nil
}

// Entry is one search result or playlist item.
type Entry struct {
	Title    string  `json:"title"`
	URL      string  `json:"url"`
	Duration float64 `json:"duration"`
}

// List returns up to n entries of a playlist URL or a "ytsearchN:query".
func List(ctx context.Context, dir, target string, n int) ([]Entry, error) {
	args, err := baseArgs(ctx, dir)
	if err != nil {
		return nil, err
	}
	args = append(args, "--flat-playlist", "--playlist-end", strconv.Itoa(n), "-J", "--", target)
	var out strings.Builder
	if err := run(ctx, func(l string) { out.WriteString(l) }, "yt-dlp", args...); err != nil {
		return nil, err
	}
	var res struct {
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
		return nil, errors.New("could not read the result list")
	}
	return res.Entries, nil
}

// Torrent downloads a magnet or .torrent link with aria2c and returns the files.
func Torrent(ctx context.Context, dir, link string, progress func(Progress)) ([]string, error) {
	if !strings.HasPrefix(link, "magnet:?") {
		if err := CheckURL(link); err != nil {
			return nil, err
		}
	}
	err := run(ctx, func(l string) {
		if strings.HasPrefix(l, "[#") {
			progress(parseAria(l))
		}
	}, "aria2c", "--no-conf", "--dir="+dir, "--seed-time=0", "--summary-interval=5",
		"--bt-stop-timeout=300", "--console-log-level=warn", "--follow-torrent=mem", "--", link)
	if err != nil {
		return nil, err
	}
	var files []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasSuffix(p, ".aria2") {
			files = append(files, p)
		}
		return nil
	})
	if len(files) == 0 {
		return nil, errors.New("the torrent produced no files")
	}
	return files, nil
}

// Probe returns duration (seconds), width and height using ffprobe.
func Probe(ctx context.Context, path string) (dur float64, w, h int) {
	var out strings.Builder
	_ = run(ctx, func(l string) { out.WriteString(l) }, "ffprobe", "-v", "quiet", "-print_format", "json",
		"-show_entries", "format=duration:stream=width,height", path)
	var r struct {
		Format  struct{ Duration string }
		Streams []struct{ Width, Height int }
	}
	_ = json.Unmarshal([]byte(out.String()), &r)
	dur, _ = strconv.ParseFloat(r.Format.Duration, 64)
	for _, s := range r.Streams {
		if s.Width > 0 {
			return dur, s.Width, s.Height
		}
	}
	return dur, 0, 0
}
