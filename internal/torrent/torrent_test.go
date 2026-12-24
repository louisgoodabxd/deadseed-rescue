package torrent

import (
	"bytes"
	"crypto/sha1"
	"os"
	"path/filepath"
	"testing"
)

func buildTorrent(t *testing.T, content []byte, pieceLen int64) ([]byte, *TorrentMeta) {
	t.Helper()
	var pieces []byte
	for i := int64(0); i < int64(len(content)); i += pieceLen {
		end := i + pieceLen
		if end > int64(len(content)) {
			end = int64(len(content))
		}
		s := sha1.Sum(content[i:end])
		pieces = append(pieces, s[:]...)
	}
	info := map[string]any{"name": "f.bin", "piece length": pieceLen, "pieces": pieces, "length": int64(len(content))}
	raw, _ := Bencode(map[string]any{"announce": "http://x/announce", "info": info})
	meta, err := ParseTorrentBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return raw, meta
}
func TestBencodeRoundTrip(t *testing.T) {
	v := map[string]any{"a": int64(42), "l": []any{[]byte("hi")}}
	b, _ := Bencode(v)
	if string(b) != "d1:ai42e1:ll2:hiee" {
		t.Fatalf("%s", b)
	}
	d, n, err := Bdecode(b)
	if err != nil || n != len(b) {
		t.Fatal(err, n)
	}
	_ = d
	var nilv any = nil
	if _, err := Bencode(nilv); err == nil {
		t.Fatal("nil")
	}
	// dict sorted regardless of insertion; decode nested
	d2, _, _ := Bdecode([]byte("d1:ali1eee"))
	m := d2.(map[string]any)
	_ = m
}
func TestParseAndVerifyAndOwned(t *testing.T) {
	content := bytes.Repeat([]byte("abcd"), 2000) // 8000
	_, meta := buildTorrent(t, content, 4096)
	if meta.InfoHash == "" || len(meta.Files) != 1 || meta.TotalSize() != 8000 {
		t.Fatalf("%+v", meta)
	}
	if meta.FindFile("f.bin") == nil || meta.FindFile("nope") != nil {
		t.Fatal("find")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "f.bin")
	os.WriteFile(p, content, 0o644)
	ok, total, err := VerifyTorrentFiles(meta, dir)
	if err != nil || ok != 2 || total != 2 {
		t.Fatal(ok, total, err)
	}
	res, err := InspectOwnedSpans(meta, meta.Files[0], p, true)
	if err != nil || !res.SliceOk || res.OkPieces != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	md5, err := ComputeSliceMD5(p, 8000)
	if err != nil || !IsMD5Hex(md5) {
		t.Fatal(md5, err)
	}
	// corrupt first byte -> slice fails
	bad := append([]byte{}, content...)
	bad[0] ^= 0xff
	os.WriteFile(p, bad, 0o644)
	res, _ = InspectOwnedSpans(meta, meta.Files[0], p, true)
	if res.SliceOk {
		t.Fatal("expected slice not ok")
	}
	if !IsMD5Hex("0123456789abcdef0123456789ABCDEF") || IsMD5Hex("zz") {
		t.Fatal("md5hex")
	}
}
func TestMultiFileAndResolve(t *testing.T) {
	files := []any{map[string]any{"length": int64(3), "path": []any{[]byte("a.txt")}}, map[string]any{"length": int64(3), "path": []any{[]byte("sub"), []byte("b.txt")}}}
	info := map[string]any{"name": "root", "piece length": int64(16384), "pieces": []byte{}, "files": files}
	// pieces empty -> adjust: one piece hash of "abcabc"
	s := sha1.Sum([]byte("abcabc"))
	info["pieces"] = append([]byte{}, s[:]...)
	raw, _ := Bencode(map[string]any{"info": info})
	meta, err := ParseTorrentBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.IsMultiFile || meta.Files[1].Path != "sub/b.txt" || meta.Files[1].Offset != 3 {
		t.Fatalf("%+v", meta.Files)
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "root", "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "root", "a.txt"), []byte("abc"), 0o644)
	os.WriteFile(filepath.Join(dir, "root", "sub", "b.txt"), []byte("abc"), 0o644)
	if got := ResolveLocalFile(meta, dir, meta.Files[0]); got != filepath.Join(dir, "root", "a.txt") {
		t.Fatal(got)
	}
	ok, total, err := VerifyTorrentFiles(meta, dir)
	if err != nil || ok != 1 || total != 1 {
		t.Fatal(ok, total, err)
	}
}
func TestEmptyFileOwned(t *testing.T) {
	_, meta := buildTorrent(t, []byte{}, 4096)
	res, err := InspectOwnedSpans(meta, meta.Files[0], filepath.Join(t.TempDir(), "x"), true)
	// empty size shortcut only after stat succeeds in Python impl stat first; Go same via os.Stat -> missing error expected
	if err == nil {
		t.Fatalf("expected missing error, got %+v", res)
	}
}
