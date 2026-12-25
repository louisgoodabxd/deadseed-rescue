// Package torrent: bencode, .torrent v1 parsing, streaming owned-span
// detection and SHA1 verification. Go stdlib only.
package torrent

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	SliceBytes = 256 * 1024
	ProofBytes = 4096
)

type TorrentError struct{ Msg string }

func (e *TorrentError) Error() string    { return e.Msg }
func terr(format string, a ...any) error { return &TorrentError{Msg: fmt.Sprintf(format, a...)} }

func IsMD5Hex(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ---------- Bencode ----------
// Decode types: int64, []byte, []any, map[string]any (keys are raw bytes as string).

const maxBdecodeDepth = 64

func Bdecode(data []byte) (any, int, error) { return bdecodeAt(data, 0, 0) }

func bdecodeAt(data []byte, idx int, depth int) (any, int, error) {
	if depth > maxBdecodeDepth {
		return nil, idx, terr("bencode nesting exceeds max depth %d", maxBdecodeDepth)
	}
	if idx >= len(data) {
		return nil, idx, terr("unexpected end of bencoded data")
	}
	switch data[idx] {
	case 'i':
		end := bytes.IndexByte(data[idx+1:], 'e')
		if end < 0 {
			return nil, idx, terr("unterminated integer")
		}
		end += idx + 1
		n, err := strconv.ParseInt(string(data[idx+1:end]), 10, 64)
		if err != nil {
			return nil, idx, err
		}
		return n, end + 1, nil
	case 'l':
		idx++
		out := []any{}
		for {
			if idx >= len(data) {
				return nil, idx, terr("unexpected end in list")
			}
			if data[idx] == 'e' {
				return out, idx + 1, nil
			}
			v, nidx, err := bdecodeAt(data, idx, depth+1)
			if err != nil {
				return nil, idx, err
			}
			out = append(out, v)
			idx = nidx
		}
	case 'd':
		idx++
		out := map[string]any{}
		for {
			if idx >= len(data) {
				return nil, idx, terr("unexpected end in dict")
			}
			if data[idx] == 'e' {
				return out, idx + 1, nil
			}
			kv, nidx, err := bdecodeAt(data, idx, depth+1)
			if err != nil {
				return nil, idx, err
			}
			kb, ok := kv.([]byte)
			if !ok {
				return nil, idx, terr("bencode dict key must be bytes")
			}
			idx = nidx
			v, nidx2, err := bdecodeAt(data, idx, depth+1)
			if err != nil {
				return nil, idx, err
			}
			out[string(kb)] = v
			idx = nidx2
		}
	default:
		colon := bytes.IndexByte(data[idx:], ':')
		if colon < 0 {
			return nil, idx, terr("malformed string")
		}
		colon += idx
		length, err := strconv.ParseInt(string(data[idx:colon]), 10, 64)
		if err != nil {
			return nil, idx, err
		}
		if length < 0 {
			return nil, idx, terr("negative string length")
		}
		start := colon + 1
		end := start + int(length)
		if end > len(data) {
			return nil, idx, terr("truncated byte string")
		}
		b := make([]byte, length)
		copy(b, data[start:end])
		return b, end, nil
	}
}

func Bencode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := bencodeInto(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func bencodeInto(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		return terr("unsupported bencode type: nil")
	case bool:
		if t {
			return bencodeInto(buf, 1)
		}
		return bencodeInto(buf, 0)
	case int:
		fmt.Fprintf(buf, "i%de", t)
	case int64:
		fmt.Fprintf(buf, "i%de", t)
	case int32:
		fmt.Fprintf(buf, "i%de", t)
	case uint64:
		fmt.Fprintf(buf, "i%de", t)
	case string:
		fmt.Fprintf(buf, "%d:", len(t))
		buf.WriteString(t)
	case []byte:
		fmt.Fprintf(buf, "%d:", len(t))
		buf.Write(t)
	case []any:
		buf.WriteByte('l')
		for _, e := range t {
			if err := bencodeInto(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case []string:
		buf.WriteByte('l')
		for _, e := range t {
			if err := bencodeInto(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('d')
		for _, k := range keys {
			if err := bencodeInto(buf, k); err != nil {
				return err
			}
			if err := bencodeInto(buf, t[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	default:
		return terr("unsupported bencode type: %T", v)
	}
	return nil
}

// ---------- Torrent metadata ----------

type TorrentFile struct {
	Path   string
	Size   int64
	Offset int64
}

type TorrentMeta struct {
	Name        string
	PieceLength int64
	Pieces      [][]byte
	Files       []TorrentFile
	IsMultiFile bool
	Announce    string
	InfoHash    string
}

func (m *TorrentMeta) TotalSize() int64 {
	var s int64
	for _, f := range m.Files {
		s += f.Size
	}
	return s
}

func normalizeRel(p string) string {
	return strings.TrimLeft(strings.ReplaceAll(p, "\\", "/"), "/")
}

func (m *TorrentMeta) FindFile(rel string) *TorrentFile {
	norm := normalizeRel(rel)
	for i := range m.Files {
		if m.Files[i].Path == norm {
			return &m.Files[i]
		}
	}
	if m.IsMultiFile && m.Name != "" {
		prefix := normalizeRel(m.Name) + "/"
		if strings.HasPrefix(norm, prefix) {
			stripped := strings.TrimPrefix(norm, prefix)
			for i := range m.Files {
				if m.Files[i].Path == stripped {
					return &m.Files[i]
				}
			}
		}
		for i := range m.Files {
			if prefix+m.Files[i].Path == norm {
				return &m.Files[i]
			}
		}
	}
	return nil
}

func ParseTorrent(path string) (*TorrentMeta, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseTorrentBytes(raw)
}

func asStr(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case int:
		return int64(t), true
	}
	return 0, false
}

func ParseTorrentBytes(raw []byte) (*TorrentMeta, error) {
	mv, _, err := Bdecode(raw)
	if err != nil {
		return nil, terr("invalid bencoded torrent: %v", err)
	}
	meta, ok := mv.(map[string]any)
	if !ok {
		return nil, terr("missing 'info' dictionary in torrent")
	}
	iv, ok := meta["info"]
	if !ok {
		return nil, terr("missing 'info' dictionary in torrent")
	}
	info, ok := iv.(map[string]any)
	if !ok {
		return nil, terr("'info' entry must be a dict")
	}
	for _, k := range []string{"piece length", "pieces", "name"} {
		if _, ok := info[k]; !ok {
			return nil, terr("torrent v1 info dict missing required fields")
		}
	}
	pieceLength, _ := asInt(info["piece length"])
	piecesRaw, ok := info["pieces"].([]byte)
	if !ok || len(piecesRaw)%20 != 0 {
		return nil, terr("invalid 'pieces' SHA1 table")
	}
	var pieces [][]byte
	for i := 0; i < len(piecesRaw); i += 20 {
		p := make([]byte, 20)
		copy(p, piecesRaw[i:i+20])
		pieces = append(pieces, p)
	}
	name := asStr(info["name"])
	enc, err := Bencode(info)
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(enc)
	infoHash := hex.EncodeToString(sum[:])

	var files []TorrentFile
	var offset int64
	isMulti := false
	if fv, ok := info["files"]; ok {
		isMulti = true
		rawFiles, ok := fv.([]any)
		if !ok {
			return nil, terr("'files' entry must be a list")
		}
		for _, fe := range rawFiles {
			fd, ok := fe.(map[string]any)
			if !ok {
				return nil, terr("each file entry must be a dict")
			}
			partsRaw, _ := fd["path"].([]any)
			var parts []string
			for _, p := range partsRaw {
				parts = append(parts, asStr(p))
			}
			size, _ := asInt(fd["length"])
			files = append(files, TorrentFile{Path: strings.Join(parts, "/"), Size: size, Offset: offset})
			offset += size
		}
	} else {
		size, _ := asInt(info["length"])
		files = append(files, TorrentFile{Path: name, Size: size, Offset: 0})
	}
	return &TorrentMeta{
		Name: name, PieceLength: pieceLength, Pieces: pieces, Files: files,
		IsMultiFile: isMulti, Announce: asStr(meta["announce"]), InfoHash: infoHash,
	}, nil
}

// SafeJoin joins root and rel, rejecting absolute/volume-relative rel and any escape from root.
func SafeJoin(root, rel string) (string, error) {
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || (len(rel) >= 2 && rel[1] == ':') {
		return "", terr("absolute/volume-relative path not allowed: %q", rel)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(filepath.Join(absRoot, rel))
	if err != nil {
		return "", err
	}
	relToRoot, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return "", err
	}
	if relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) {
		return "", terr("path escapes root: %q", rel)
	}
	return absTarget, nil
}

// ResolveLocalFile returns on-disk path for entry under rootDir, or "" if traversal detected.
func ResolveLocalFile(meta *TorrentMeta, rootDir string, entry TorrentFile) string {
	var candidates []string
	if meta.IsMultiFile {
		if x, err := SafeJoin(rootDir, filepath.Join(meta.Name, filepath.FromSlash(entry.Path))); err == nil {
			candidates = append(candidates, x)
		}
	}
	if x, err := SafeJoin(rootDir, filepath.FromSlash(entry.Path)); err == nil {
		candidates = append(candidates, x)
	}
	if len(candidates) == 0 {
		return ""
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return candidates[0]
}

// ---------- Owned spans (streaming, constant memory) ----------

type OwnedSpan struct {
	Start int64
	End   int64
}

type OwnedSpanResult struct {
	Spans       []OwnedSpan
	SliceOk     bool
	OkPieces    int
	TotalPieces int
	InsideOk    int
	InsideTotal int
	FileSize    int64
}

type InsideVerifyResult struct {
	OK          bool
	SizeOK      bool
	MD5OK       bool
	ActualMD5   string
	InsideOk    int
	InsideTotal int
	FileSize    int64
	Reason      string
}

// ComputeFileMD5 streams the full file MD5 using a fixed 1 MiB buffer.
func ComputeFileMD5(localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	buf := make([]byte, 1<<20)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// InspectOwnedSpans streams each piece via SectionReader+hash (no whole-piece buffer held).
func InspectOwnedSpans(meta *TorrentMeta, entry TorrentFile, localPath string, verifyAll bool) (OwnedSpanResult, error) {
	fi, err := os.Stat(localPath)
	if err != nil {
		if os.IsNotExist(err) {
			return OwnedSpanResult{}, fmt.Errorf("partial file not found: %s", localPath)
		}
		return OwnedSpanResult{}, err
	}
	actualSize := fi.Size()
	if entry.Size == 0 {
		return OwnedSpanResult{Spans: []OwnedSpan{{0, 0}}, SliceOk: true, FileSize: 0}, nil
	}
	if meta.PieceLength <= 0 {
		return OwnedSpanResult{}, terr("invalid piece length")
	}
	plen := meta.PieceLength
	goff := entry.Offset
	gend := goff + entry.Size
	torrentTotal := meta.TotalSize()
	pFirst := goff / plen
	pLast := (gend - 1) / plen
	totalPieces := int(pLast - pFirst + 1)
	var spans []OwnedSpan
	var runStart int64 = -1
	okCount := 0
	insideOk := 0
	insideTotal := 0
	sliceTarget := min64(SliceBytes, entry.Size)

	f, err := os.Open(localPath)
	if err != nil {
		return OwnedSpanResult{}, err
	}
	defer f.Close()
	buf := make([]byte, 32*1024)

	for pi := pFirst; pi <= pLast; pi++ {
		gs := pi * plen
		// Use full torrent total size so trailing cross-file boundary pieces
		// are never truncated and mis-classified as strictly inside this file.
		ge := min64(gs+plen, torrentTotal)
		fs := max64(gs, goff) - goff
		fe := min64(ge, gend) - goff
		ok := false
		if gs >= goff && ge <= gend && pi < int64(len(meta.Pieces)) {
			insideTotal++
			if fe <= actualSize {
				need := ge - gs
				sr := io.NewSectionReader(f, fs, need)
				h := sha1.New()
				if _, err := io.CopyBuffer(h, sr, buf); err == nil && bytes.Equal(h.Sum(nil), meta.Pieces[pi]) {
					ok = true
					insideOk++
				}
			}
		}
		if ok {
			okCount++
			if runStart < 0 {
				runStart = fs
			}
		}
		if (!ok || pi == pLast) && runStart >= 0 {
			end := fs
			if ok {
				end = fe
			}
			spans = append(spans, OwnedSpan{runStart, end})
			runStart = -1
		}
		if !verifyAll && fs >= sliceTarget && len(spans) > 0 {
			break
		}
	}
	sliceOk := false
	for _, s := range spans {
		if s.Start == 0 && s.End >= sliceTarget {
			sliceOk = true
		}
	}
	if spans == nil {
		spans = []OwnedSpan{}
	}
	return OwnedSpanResult{
		Spans: spans, SliceOk: sliceOk,
		OkPieces: okCount, TotalPieces: totalPieces,
		InsideOk: insideOk, InsideTotal: insideTotal,
		FileSize: entry.Size,
	}, nil
}

// VerifyFileInside performs constant-memory verification of a downloaded file:
// exact size + optional full-file MD5 + SHA1 of all pieces strictly inside [offset, offset+size].
// Multi-file cross-boundary pieces are excluded so complete files never false-fail.
func VerifyFileInside(meta *TorrentMeta, entry TorrentFile, localPath, expectedMD5 string) (InsideVerifyResult, error) {
	fi, err := os.Stat(localPath)
	if err != nil {
		return InsideVerifyResult{}, err
	}
	res := InsideVerifyResult{FileSize: entry.Size, MD5OK: true}
	if fi.Size() != entry.Size {
		res.Reason = fmt.Sprintf("size mismatch: got %d want %d", fi.Size(), entry.Size)
		return res, nil
	}
	res.SizeOK = true
	if exp := strings.ToLower(strings.TrimSpace(expectedMD5)); IsMD5Hex(exp) {
		actual, err := ComputeFileMD5(localPath)
		if err != nil {
			return InsideVerifyResult{}, err
		}
		res.ActualMD5 = actual
		if actual != exp {
			res.MD5OK = false
			res.Reason = fmt.Sprintf("md5 mismatch: got %s want %s", actual, exp)
			return res, nil
		}
	}
	if meta != nil {
		span, err := InspectOwnedSpans(meta, entry, localPath, true)
		if err != nil {
			return InsideVerifyResult{}, err
		}
		res.InsideOk = span.InsideOk
		res.InsideTotal = span.InsideTotal
		if span.InsideOk != span.InsideTotal {
			res.Reason = fmt.Sprintf("inside piece SHA1 mismatch (%d/%d)", span.InsideOk, span.InsideTotal)
			return res, nil
		}
	}
	res.OK = true
	return res, nil
}

func ComputeSliceMD5(localPath string, size int64) (string, error) {
	want := min64(SliceBytes, size)
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	n, err := io.CopyN(h, f, want)
	if err != nil && err != io.EOF {
		return "", err
	}
	if n < want {
		return "", terr("file shorter than expected slice (%d < %d)", n, want)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyTorrentFiles streams every piece (hashing file segments incrementally).
func VerifyTorrentFiles(meta *TorrentMeta, rootDir string) (int, int, error) {
	if meta.PieceLength <= 0 {
		return 0, 0, terr("invalid piece length")
	}
	type handle struct {
		entry TorrentFile
		f     *os.File
	}
	var handles []handle
	defer func() {
		for _, h := range handles {
			if h.f != nil {
				h.f.Close()
			}
		}
	}()
	for _, e := range meta.Files {
		p := ResolveLocalFile(meta, rootDir, e)
		var f *os.File
		if _, err := os.Stat(p); err == nil {
			ff, err := os.Open(p)
			if err != nil {
				return 0, 0, err
			}
			f = ff
		}
		handles = append(handles, handle{e, f})
	}
	plen := meta.PieceLength
	totalSize := meta.TotalSize()
	ok := 0
	buf := make([]byte, 32*1024)
	for pi, want := range meta.Pieces {
		gs := int64(pi) * plen
		ge := min64(gs+plen, totalSize)
		h := sha1.New()
		missing := false
		for _, hd := range handles {
			fEnd := hd.entry.Offset + hd.entry.Size
			if fEnd <= gs || hd.entry.Offset >= ge {
				continue
			}
			if hd.f == nil {
				missing = true
				break
			}
			rs := max64(gs, hd.entry.Offset) - hd.entry.Offset
			re := min64(ge, fEnd) - hd.entry.Offset
			sr := io.NewSectionReader(hd.f, rs, re-rs)
			n, err := io.CopyBuffer(h, sr, buf)
			if err != nil || n != re-rs {
				missing = true
				break
			}
		}
		if !missing && bytes.Equal(h.Sum(nil), want) {
			ok++
		}
	}
	return ok, len(meta.Pieces), nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
