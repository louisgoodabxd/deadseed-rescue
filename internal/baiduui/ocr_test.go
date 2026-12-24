package baiduui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func box(text string, x, y, w, h int) OcrBox { return OcrBox{text, x, y, w, h} }
func TestParseOCRJSON(t *testing.T) {
	if len(ParseOCRJSON("")) != 0 || len(ParseOCRJSON("  \n")) != 0 {
		t.Fatal("empty")
	}
	b := ParseOCRJSON(`{"text":"下载","x":10,"y":20,"w":40,"h":12}`)
	if len(b) != 1 || b[0].X != 10 {
		t.Fatalf("%v", b)
	}
	b = ParseOCRJSON(`[{"text":"下载","x":1,"y":2,"w":3,"h":4},{"text":"取消"}]`)
	if len(b) != 2 {
		t.Fatalf("%v", b)
	}
	b = ParseOCRJSON(`[{"x":1},{"text":""},{"text":null},{"text":"确定","x":9,"y":9,"w":9,"h":9},"nope",42]`)
	if len(b) != 1 || b[0].Text != "确定" {
		t.Fatalf("%v", b)
	}
	b = ParseOCRJSON(`[{"text":"搜索"}]`)
	if b[0].X != 0 || b[0].W != 0 {
		t.Fatalf("%v", b)
	}
}
func TestOcrBox(t *testing.T) {
	b := box("x", 10, 20, 41, 11)
	cx, cy := b.Center()
	if cx != 30 || cy != 25 {
		t.Fatal(cx, cy)
	}
	if box(" Down load 文件 ", 0, 0, 0, 0).Compact() != "download文件" {
		t.Fatal(box(" Down load 文件 ", 0, 0, 0, 0).Compact())
	}
	if box("A\tB\nC", 0, 0, 0, 0).Compact() != "abc" {
		t.Fatal("compact")
	}
}
func TestFindOCRMatch(t *testing.T) {
	boxes := []OcrBox{box("开始下载", 0, 0, 100, 20), box("取消", 0, 0, 100, 20)}
	if FindOCRMatch(boxes, []string{"下载"}, MatchFilter{}) != &boxes[0] {
		t.Fatal("chinese")
	}
	if FindOCRMatch([]OcrBox{box("下 载 到 电 脑", 0, 0, 100, 20)}, []string{"下载"}, MatchFilter{}) == nil {
		t.Fatal("ws")
	}
	if FindOCRMatch([]OcrBox{box("  Down   LOAD  ", 0, 0, 100, 20)}, []string{"download"}, MatchFilter{}) == nil {
		t.Fatal("en")
	}
	if FindOCRMatch([]OcrBox{box("取消", 0, 0, 100, 20)}, []string{"下载"}, MatchFilter{}) != nil {
		t.Fatal("none")
	}
	inside := box("下载", 100, 0, 100, 20)
	outside := box("下载", 500, 0, 100, 20)
	if FindOCRMatch([]OcrBox{outside, inside}, []string{"下载"}, MatchFilter{MinX: 100, MaxX: IntPtr(200)}) != &[]OcrBox{outside, inside}[1] && FindOCRMatch([]OcrBox{outside, inside}, []string{"下载"}, MatchFilter{MinX: 100, MaxX: IntPtr(200)}).X != 100 {
		t.Fatal("xfilter")
	}
	top := box("下载", 0, 0, 100, 20)
	bottom := box("下载", 0, 300, 100, 20)
	if FindOCRMatch([]OcrBox{top, bottom}, []string{"下载"}, MatchFilter{MinY: 250}).Y != 300 {
		t.Fatal("yfilter")
	}
	if FindOCRMatch([]OcrBox{top, bottom}, []string{"下载"}, MatchFilter{MaxY: IntPtr(100)}).Y != 0 {
		t.Fatal("ymax")
	}
}
func TestFindDownloadedFile(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, data string) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, []byte(data), 0644)
	}
	write("movie.mkv", "data")
	if FindDownloadedFile(dir, "movie.mkv", nil) != filepath.Join(dir, "movie.mkv") {
		t.Fatal("find")
	}
	if FindDownloadedFile(dir, "nope.mkv", nil) != "" || FindDownloadedFile(filepath.Join(dir, "gone"), "x", nil) != "" {
		t.Fatal("missing")
	}
	write("movie.mkv.baiduyun.p.downloading", "")
	if FindDownloadedFile(dir, "movie.mkv", nil) != "" {
		t.Fatal("p.downloading")
	}
	os.Remove(filepath.Join(dir, "movie.mkv.baiduyun.p.downloading"))
	write("movie.mkv.baiduyun.downloading", "")
	if FindDownloadedFile(dir, "movie.mkv", nil) != "" {
		t.Fatal("downloading")
	}
	os.Remove(filepath.Join(dir, "movie.mkv.baiduyun.downloading"))
	sz := int64(5)
	write("a.mkv", "12345")
	if FindDownloadedFile(dir, "a.mkv", &sz) == "" {
		t.Fatal("size ok")
	}
	sz = 6
	if FindDownloadedFile(dir, "a.mkv", &sz) != "" {
		t.Fatal("size bad")
	}
	write(filepath.Join("sub", "nested", "deep.mkv"), "data")
	if FindDownloadedFile(dir, "deep.mkv", nil) == "" {
		t.Fatal("deep")
	}
}
func TestValidateOfflineURL(t *testing.T) {
	for _, u := range []string{"magnet:?xt=urn:btih:abc", "ed2k://|file|x|1|ABC|/", "http://example.com/f", "https://example.com/f", " MAGNET:?xt=x "} {
		if err := ValidateOfflineURL(u); err != nil {
			t.Fatalf("valid %q: %v", u, err)
		}
	}
	for _, u := range []string{"", "  ", "ftp://example.com/f", "just some text", "magnet:"} {
		if err := ValidateOfflineURL(u); err == nil {
			t.Fatalf("invalid %q accepted", u)
		}
	}
}
func TestParseShareClipboard(t *testing.T) {
	r := ParseShareClipboard("链接: https://pan.baidu.com/s/1AbC_dEf-123 提取码: ab12 复制内容")
	if r.URL != "https://pan.baidu.com/s/1AbC_dEf-123" || r.Pwd != "ab12" {
		t.Fatalf("cn: %+v", r)
	}
	r = ParseShareClipboard("https://pan.baidu.com/s/1XyZ?pwd=zz99")
	if r.Pwd != "zz99" || !strings.Contains(r.URL, "pan.baidu.com/s/1XyZ") {
		t.Fatalf("pwd url: %+v", r)
	}
	r = ParseShareClipboard("")
	if r.URL != "" || r.Pwd != "" || r.Raw != "" {
		t.Fatalf("empty: %+v", r)
	}
	r = ParseShareClipboard("提取码 ab12")
	if r.Pwd != "ab12" {
		t.Fatalf("cn spaced: %+v", r)
	}
}
func TestWaitForDownload(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "movie.mkv")
	os.WriteFile(p, []byte("data"), 0644)
	if WaitForDownload(dir, "movie.mkv", nil, 5*time.Second, 10*time.Millisecond, nil) != p {
		t.Fatal("immediate")
	}
	if WaitForDownload(dir, "movie.mkv", nil, 5*time.Second, 10*time.Millisecond, func() bool { return true }) != "" {
		t.Fatal("stop")
	}
	if WaitForDownload(dir, "movie.mkv", nil, 5*time.Second, 10*time.Millisecond, func() bool { return false }) != p {
		t.Fatal("stop false")
	}
	if WaitForDownload(dir, "missing.mkv", nil, 50*time.Millisecond, 10*time.Millisecond, nil) != "" {
		t.Fatal("timeout")
	}
}
