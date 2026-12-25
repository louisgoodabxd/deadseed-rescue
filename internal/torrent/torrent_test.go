package torrent

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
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
	p := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(p, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := InspectOwnedSpans(meta, meta.Files[0], p, true)
	if err != nil || !res.SliceOk || res.FileSize != 0 || len(res.Spans) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}
func TestSafeJoinTraversal(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"../escape", "../../etc/passwd", filepath.Join(root, "abs"), `C:\evil`, `C:evil`, "sub/../../escape"} {
		if _, err := SafeJoin(root, rel); err == nil {
			t.Fatalf("expected rejection %q", rel)
		}
	}
	if got, err := SafeJoin(root, "sub/file.txt"); err != nil || got != filepath.Join(root, "sub", "file.txt") {
		t.Fatalf("%s %v", got, err)
	}
	_, meta := buildTorrent(t, []byte("hi"), 4096)
	bad := meta.Files[0]
	bad.Path = "../escape.txt"
	if got := ResolveLocalFile(meta, root, bad); got != "" {
		t.Fatalf("traversal resolved to %q", got)
	}
}
func TestThreeFileSinglePieceSpan(t *testing.T) {
	contents := [][]byte{[]byte("aaa"), []byte("bb"), []byte("c")}
	full := append(append(append([]byte{}, contents[0]...), contents[1]...), contents[2]...)
	s := sha1.Sum(full)
	mk := func(b []byte, name string) map[string]any {
		return map[string]any{"length": int64(len(b)), "path": []any{[]byte(name)}}
	}
	info := map[string]any{"name": "root", "piece length": int64(16384), "pieces": append([]byte{}, s[:]...), "files": []any{mk(contents[0], "a"), mk(contents[1], "b"), mk(contents[2], "c")}}
	raw, _ := Bencode(map[string]any{"info": info})
	meta, err := ParseTorrentBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for i, e := range meta.Files {
		p := ResolveLocalFile(meta, dir, e)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, contents[i], 0o644)
	}
	ok, total, err := VerifyTorrentFiles(meta, dir)
	if err != nil || ok != 1 || total != 1 {
		t.Fatalf("verify %d %d %v", ok, total, err)
	}
	// Middle file spans within single piece: not piece-aligned, so InspectOwnedSpans requires piece within file bounds -> SliceOk false but no error; first file also partial-piece.
	// Verify via corrupted middle file yields 0 ok.
	p1 := ResolveLocalFile(meta, dir, meta.Files[1])
	os.WriteFile(p1, []byte("XX"), 0o644)
	ok, _, _ = VerifyTorrentFiles(meta, dir)
	if ok != 0 {
		t.Fatal("expected corrupt piece")
	}
	if _, err := InspectOwnedSpans(meta, meta.Files[1], p1, true); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyFileInsideMultiFileBoundary(t *testing.T) {
	// 3 files with piece length 10:
	// f0: 6 bytes [0..6)   -> touches piece 0 (boundary)
	// f1: 20 bytes [6..26) -> touches pieces 0 (boundary), 1 (INSIDE [10..20)), 2 (boundary)
	// f2: 4 bytes [26..30) -> touches piece 2 (boundary)
	f0 := []byte("012345")
	f1 := []byte("ABCDEFGHIJKLMNOPQRST")
	f2 := []byte("wxyz")
	full := append(append(append([]byte{}, f0...), f1...), f2...)
	var pieces []byte
	for i := 0; i < len(full); i += 10 {
		s := sha1.Sum(full[i : i+10])
		pieces = append(pieces, s[:]...)
	}
	mk := func(b []byte, name string) map[string]any {
		return map[string]any{"length": int64(len(b)), "path": []any{[]byte("sub"), []byte(name)}}
	}
	info := map[string]any{
		"name": "bundle", "piece length": int64(10), "pieces": pieces,
		"files": []any{mk(f0, "f0"), mk(f1, "f1"), mk(f2, "f2")},
	}
	raw, _ := Bencode(map[string]any{"info": info})
	meta, err := ParseTorrentBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	// FindFile handles both stripped and prefixed paths.
	if meta.FindFile("sub/f1") == nil || meta.FindFile("bundle/sub/f1") == nil {
		t.Fatal("FindFile prefix handling failed")
	}
	dir := t.TempDir()
	p1 := filepath.Join(dir, "f1")
	_ = os.WriteFile(p1, f1, 0o644)
	sum := md5.Sum(f1)
	f1MD5 := hex.EncodeToString(sum[:])

	vr, err := VerifyFileInside(meta, meta.Files[1], p1, f1MD5)
	if err != nil || !vr.OK || vr.InsideOk != 1 || vr.InsideTotal != 1 {
		t.Fatalf("expected OK 1/1 for middle file, got %+v err=%v", vr, err)
	}
	// Corrupt an edge byte outside the interior piece -> MD5 must still catch it!
	bad := append([]byte{}, f1...)
	bad[0] ^= 0xff
	_ = os.WriteFile(p1, bad, 0o644)
	vr2, err := VerifyFileInside(meta, meta.Files[1], p1, f1MD5)
	if err != nil || vr2.OK || vr2.MD5OK {
		t.Fatalf("expected MD5 failure on boundary byte flip, got %+v err=%v", vr2, err)
	}
}
