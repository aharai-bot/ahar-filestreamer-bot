package dl

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Progress is one snapshot of a transfer. Zero values mean "unknown".
type Progress struct {
	Stage              string
	Done, Total, Speed float64
	ETA                int
}

// Percent is 0..100.
func (p Progress) Percent() float64 {
	if p.Total <= 0 {
		return 0
	}
	return min(100, p.Done*100/p.Total)
}

// Size formats bytes.
func Size(b float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for b >= 1024 && i < len(units)-1 {
		b /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", b, units[i])
}

// Bar is a 14 cell progress bar.
func Bar(percent float64) string {
	n := int(max(0, min(100, percent)) / 100 * 14)
	return strings.Repeat("▰", n) + strings.Repeat("▱", 14-n)
}

// HTML renders the progress block used in chat messages.
func (p Progress) HTML() string {
	s := "<b>" + p.Stage + "</b>"
	if p.Total <= 0 {
		if p.Done > 0 {
			s += "\n📦 " + Size(p.Done)
		}
		return s
	}
	s += fmt.Sprintf("\n<code>%s</code> <b>%.1f%%</b>\n📦 %s of %s", Bar(p.Percent()), p.Percent(), Size(p.Done), Size(p.Total))
	if p.Speed > 0 {
		s += "\n🚀 " + Size(p.Speed) + "/s"
	}
	if p.ETA > 0 {
		s += fmt.Sprintf("   ⏱ %d:%02d left", p.ETA/60, p.ETA%60)
	}
	return s
}

func num(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64) // "NA" becomes 0
	return v
}

func parseProgress(line string) Progress {
	f := strings.Fields(line)
	if len(f) < 5 {
		return Progress{Stage: "⬇️ Downloading"}
	}
	p := Progress{Stage: "⬇️ Downloading video", Done: num(f[0]), Total: num(f[1]), Speed: num(f[2]), ETA: int(num(f[3]))}
	if f[4] == "none" {
		p.Stage = "⬇️ Downloading audio"
	}
	return p
}

var ariaRe = regexp.MustCompile(`([\d.]+)([KMG]?i?B)/([\d.]+)([KMG]?i?B)`)
var ariaSpeed = regexp.MustCompile(`DL:([\d.]+)([KMG]?i?B)`)

func unit(n, u string) float64 {
	m := map[byte]float64{'K': 1 << 10, 'M': 1 << 20, 'G': 1 << 30}[u[0]]
	if m == 0 {
		m = 1
	}
	return num(n) * m
}

func parseAria(line string) Progress {
	p := Progress{Stage: "🧲 Torrent"}
	if m := ariaRe.FindStringSubmatch(line); m != nil {
		p.Done, p.Total = unit(m[1], m[2]), unit(m[3], m[4])
	}
	if m := ariaSpeed.FindStringSubmatch(line); m != nil {
		p.Speed = unit(m[1], m[2])
		if p.Speed > 0 && p.Total > p.Done {
			p.ETA = int((p.Total - p.Done) / p.Speed)
		}
	}
	return p
}
