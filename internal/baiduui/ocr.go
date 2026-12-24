package baiduui

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type OcrBox struct {
	Text string `json:"text"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
}

func (b OcrBox) Compact() string {
	var sb strings.Builder
	for _, r := range b.Text {
		if !unicode.IsSpace(r) {
			sb.WriteRune(unicode.ToLower(r))
		}
	}
	return sb.String()
}
func Compact(s string) string       { return OcrBox{Text: s}.Compact() }
func (b OcrBox) Center() (int, int) { return b.X + b.W/2, b.Y + b.H/2 }

func ParseOCRJSON(raw string) []OcrBox {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var generic any
	if json.Unmarshal([]byte(raw), &generic) != nil {
		return nil
	}
	var items []any
	switch v := generic.(type) {
	case map[string]any:
		items = []any{v}
	case []any:
		items = v
	default:
		return nil
	}
	var out []OcrBox
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		tv, _ := m["text"].(string)
		if tv == "" {
			continue
		}
		get := func(k string) int {
			if f, ok := m[k].(float64); ok {
				return int(f)
			}
			return 0
		}
		out = append(out, OcrBox{tv, get("x"), get("y"), get("w"), get("h")})
	}
	return out
}

type MatchFilter struct {
	MinY int
	MaxY *int
	MinX int
	MaxX *int
}

func IntPtr(v int) *int { return &v }

func FindOCRMatch(boxes []OcrBox, targets []string, f MatchFilter) *OcrBox {
	var norm []string
	for _, t := range targets {
		if strings.TrimSpace(t) != "" {
			norm = append(norm, Compact(t))
		}
	}
	for i := range boxes {
		b := boxes[i]
		cx, cy := b.Center()
		if cy < f.MinY || (f.MaxY != nil && cy > *f.MaxY) {
			continue
		}
		if cx < f.MinX || (f.MaxX != nil && cx > *f.MaxX) {
			continue
		}
		c := b.Compact()
		for _, t := range norm {
			if strings.Contains(c, t) {
				return &boxes[i]
			}
		}
	}
	return nil
}

func DetectBaiduDownloadDir() string {
	home, _ := os.UserHomeDir()
	var candidates []string
	for _, d := range []string{"D", "E", "F", "G", "C"} {
		candidates = append(candidates, d+":\\BaiduNetdiskDownload")
	}
	candidates = append(candidates, filepath.Join(home, "Downloads", "BaiduNetdiskDownload"), filepath.Join(home, "Downloads"))
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.IsDir() && strings.Contains(p, "BaiduNetdiskDownload") {
			return p
		}
	}
	if st, err := os.Stat(`D:\`); err == nil && st.IsDir() {
		return `D:\BaiduNetdiskDownload`
	}
	return filepath.Join(home, "Downloads")
}

func FindDownloadedFile(dir, filename string, expectedSize *int64) string {
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return ""
	}
	var candidates []string
	direct := filepath.Join(dir, filename)
	candidates = append(candidates, direct)
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		depth := strings.Count(rel, string(os.PathSeparator))
		if d.IsDir() && depth >= 2 {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == filename && path != direct {
			candidates = append(candidates, path)
		}
		return nil
	})
	for _, p := range candidates {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		if _, err := os.Stat(p + ".baiduyun.p.downloading"); err == nil {
			continue
		}
		if _, err := os.Stat(p + ".baiduyun.downloading"); err == nil {
			continue
		}
		if expectedSize != nil && st.Size() != *expectedSize {
			continue
		}
		return p
	}
	return ""
}

type OfflineOptions struct{ Log func(string) }
type ShareUIOptions struct{ Log func(string) }
type ShareUIResult struct {
	URL string `json:"url"`
	Pwd string `json:"pwd"`
	Raw string `json:"raw"`
}

func ValidateOfflineURL(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return errors.New("offline URL is empty")
	}
	lower := strings.ToLower(s)
	for _, p := range []string{"magnet:", "ed2k://", "http://", "https://"} {
		if strings.HasPrefix(lower, p) {
			if len(strings.TrimSpace(s[len(p):])) == 0 {
				return errors.New("offline URL has empty address after scheme")
			}
			return nil
		}
	}
	return errors.New("unsupported offline URL scheme (expected magnet:, ed2k://, http:// or https://)")
}

var (
	shareURLRe    = regexp.MustCompile(`(?i)https?://pan\.baidu\.com/s/[A-Za-z0-9_\-]+(?:\?[^\s\"'，。；]*pwd=[A-Za-z0-9]{4}[^\s\"'，。；]*)?`)
	sharePwdURLRe = regexp.MustCompile(`(?i)[?&]pwd=([A-Za-z0-9]{4})`)
	sharePwdCNRe  = regexp.MustCompile(`提取码\s*[:：]?\s*([A-Za-z0-9]{4})`)
	sharePwdENRe  = regexp.MustCompile(`(?i)\bpwd\s*[:：=]?\s*([A-Za-z0-9]{4})\b`)
)

func ParseShareClipboard(text string) ShareUIResult {
	res := ShareUIResult{Raw: text}
	if m := shareURLRe.FindString(text); m != "" {
		res.URL = strings.TrimRight(m, ".,;:!?")
	}
	if m := sharePwdURLRe.FindStringSubmatch(text); m != nil {
		res.Pwd = m[1]
	} else if m := sharePwdCNRe.FindStringSubmatch(text); m != nil {
		res.Pwd = m[1]
	} else if m := sharePwdENRe.FindStringSubmatch(text); m != nil {
		res.Pwd = m[1]
	}
	return res
}

// WaitForDownload polls; stop may be nil. Returns "" on timeout/stop.
func WaitForDownload(dir, filename string, expectedSize *int64, timeout, pollInterval time.Duration, stop func() bool) string {
	if pollInterval <= 0 {
		pollInterval = 1500 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if stop != nil && stop() {
			return ""
		}
		if p := FindDownloadedFile(dir, filename, expectedSize); p != "" {
			return p
		}
		if !time.Now().Before(deadline) {
			return ""
		}
		time.Sleep(pollInterval)
	}
}
