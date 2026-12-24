// Package scanner: discovers rescuable partial files in dead qBittorrent torrents.
package scanner

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"deadseed-rescue/internal/qbittorrent"
	"deadseed-rescue/internal/torrent"
)

type Candidate struct {
	InfoHash     string  `json:"info_hash"`
	TorrentName  string  `json:"torrent_name"`
	SavePath     string  `json:"save_path"`
	File         string  `json:"file"`
	Size         int64   `json:"size"`
	Progress     float64 `json:"progress"`
	ContentMD5   string  `json:"content_md5"`
	FirstPieceOk bool    `json:"first_piece_ok"`
}

type ScanSummary struct {
	TotalTorrents          int   `json:"total_torrents"`
	DeadPartialTorrents    int   `json:"dead_partial_torrents"`
	DeadZeroTorrents       int   `json:"dead_zero_torrents"`
	IncompletePartialFiles int   `json:"incomplete_partial_files"`
	MD5NamedFiles          int   `json:"md5_named_files"`
	RescuableFiles         int   `json:"rescuable_files"`
	RescuableTorrents      int   `json:"rescuable_torrents"`
	RescuableTotalBytes    int64 `json:"rescuable_total_bytes"`
	RescuableMissingBytes  int64 `json:"rescuable_missing_bytes"`
}

func LoadMD5Map(path string) (map[string]string, error) {
	out := map[string]string{}
	if path == "" {
		return out, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("MD5 manifest JSON must be an object mapping filename -> md5")
	}
	for k, v := range raw {
		if s, ok := v.(string); ok && torrent.IsMD5Hex(strings.TrimSpace(s)) {
			out[strings.ReplaceAll(k, "\\", "/")] = strings.ToLower(strings.TrimSpace(s))
		}
	}
	return out, nil
}

func baseOf(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func ResolveContentMD5(rel string, md5Map map[string]string) string {
	norm := strings.ReplaceAll(rel, "\\", "/")
	if v, ok := md5Map[norm]; ok {
		return v
	}
	base := baseOf(norm)
	if v, ok := md5Map[base]; ok {
		return v
	}
	if torrent.IsMD5Hex(base) {
		return strings.ToLower(base)
	}
	return ""
}

// ScanOptions: MinSize==0 means default torrent.SliceBytes (existing callers/tests rely on this); negative disables minimum.
type ScanOptions struct {
	Workers           int
	MinSize           int64
	MaxSize           int64
	RequireFirstPiece bool
	MD5Map            map[string]string
	OnlyHashes        []string
}

type scanResult struct {
	inc   int
	md5n  int
	found []Candidate
	err   error
}

func ScanQBittorrent(client *qbittorrent.Client, opts ScanOptions) (ScanSummary, []Candidate, error) {
	workers := opts.Workers
	if workers <= 0 {
		workers = 8
	}
	minSize := opts.MinSize
	if minSize == 0 {
		minSize = torrent.SliceBytes
	}
	md5Map := opts.MD5Map
	if md5Map == nil {
		md5Map = map[string]string{}
	}
	torrents, err := client.ListTorrents(opts.OnlyHashes)
	if err != nil {
		return ScanSummary{}, nil, err
	}
	var deadPartial []qbittorrent.TorrentInfo
	deadZero := 0
	for _, t := range torrents {
		if t.NumSeeds > 0 {
			continue
		}
		if t.Progress == 0 {
			deadZero++
		} else if t.Progress > 0 && t.Progress < 1 {
			deadPartial = append(deadPartial, t)
		}
	}
	results := make([]scanResult, len(deadPartial))
	var wg sync.WaitGroup
	jobs := make(chan int)
	nw := workers
	if nw > len(deadPartial) {
		nw = len(deadPartial)
	}
	for w := 0; w < nw; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i] = scanOne(client, deadPartial[i], minSize, opts.MaxSize, opts.RequireFirstPiece, md5Map)
			}
		}()
	}
	for i := range deadPartial {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	candidates := []Candidate{}
	incomplete, md5Count := 0, 0
	for _, r := range results {
		if r.err != nil {
			return ScanSummary{}, nil, r.err
		}
		incomplete += r.inc
		md5Count += r.md5n
		candidates = append(candidates, r.found...)
	}
	seenCand := map[[3]string]bool{}
	deduped := candidates[:0]
	for _, cand := range candidates {
		k := [3]string{cand.InfoHash, cand.File, cand.ContentMD5}
		if seenCand[k] {
			continue
		}
		seenCand[k] = true
		deduped = append(deduped, cand)
	}
	candidates = deduped
	unique := map[string]bool{}
	var totalBytes, missingBytes int64
	for _, c := range candidates {
		unique[c.InfoHash] = true
		totalBytes += c.Size
		missingBytes += int64(float64(c.Size) * (1.0 - c.Progress))
	}
	return ScanSummary{
		TotalTorrents: len(torrents), DeadPartialTorrents: len(deadPartial), DeadZeroTorrents: deadZero,
		IncompletePartialFiles: incomplete, MD5NamedFiles: md5Count, RescuableFiles: len(candidates),
		RescuableTorrents: len(unique), RescuableTotalBytes: totalBytes, RescuableMissingBytes: missingBytes,
	}, candidates, nil
}

func scanOne(client *qbittorrent.Client, t qbittorrent.TorrentInfo, minSize, maxSize int64, requireFirst bool, md5Map map[string]string) scanResult {
	files, err := client.ListFiles(t.Hash)
	if err != nil {
		return scanResult{err: err}
	}
	pstates, err := client.PieceStates(t.Hash)
	if err != nil {
		return scanResult{err: err}
	}
	var inc, md5n int
	var found []Candidate
	for _, f := range files {
		if !(f.Progress > 0 && f.Progress < 1) {
			continue
		}
		inc++
		if f.Size < minSize || (maxSize > 0 && f.Size > maxSize) {
			continue
		}
		cmd5 := ResolveContentMD5(f.Name, md5Map)
		if cmd5 == "" {
			continue
		}
		firstOk := false
		if len(f.PieceRange) == 2 && f.PieceRange[0] >= 0 && f.PieceRange[1] >= f.PieceRange[0] && f.PieceRange[0] < len(pstates) {
			firstOk = pstates[f.PieceRange[0]] == 2
		}
		if requireFirst && !firstOk {
			continue
		}
		md5n++
		found = append(found, Candidate{InfoHash: t.Hash, TorrentName: t.Name, SavePath: t.SavePath, File: f.Name, Size: f.Size, Progress: math.Round(f.Progress*1e6) / 1e6, ContentMD5: cmd5, FirstPieceOk: firstOk})
	}
	return scanResult{inc: inc, md5n: md5n, found: found}
}

func WriteManifest(path string, summary ScanSummary, candidates []Candidate) error {
	if d := filepath.Dir(path); d != "" && d != "." {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if candidates == nil {
		candidates = []Candidate{}
	}
	b, err := json.MarshalIndent(map[string]any{"summary": summary, "candidates": candidates}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func LoadManifest(path string) ([]Candidate, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Candidates []map[string]any `json:"candidates"`
	}
	var items []map[string]any
	if err := json.Unmarshal(b, &envelope); err == nil && envelope.Candidates != nil {
		items = envelope.Candidates
	} else if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("invalid manifest format: expected list or {'candidates': [...]}")
	}
	out := []Candidate{}
	for _, item := range items {
		rel := strOr(item, "file")
		if rel == "" {
			continue
		}
		cmd5 := strings.ToLower(strOr(item, "content_md5"))
		if cmd5 == "" {
			cmd5 = strings.ToLower(baseOf(rel))
		}
		if !torrent.IsMD5Hex(cmd5) {
			continue
		}
		hash := strOr(item, "info_hash")
		if hash == "" {
			hash = strOr(item, "hash")
		}
		firstOk := true
		if v, ok := item["first_piece_ok"].(bool); ok {
			firstOk = v
		}
		out = append(out, Candidate{InfoHash: hash, TorrentName: strOr(item, "torrent_name"), SavePath: strOr(item, "save_path"), File: rel, Size: int64(numOr(item, "size")), Progress: numOr(item, "progress"), ContentMD5: cmd5, FirstPieceOk: firstOk})
	}
	return out, nil
}

func strOr(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}
func numOr(m map[string]any, k string) float64 {
	if v, ok := m[k].(float64); ok {
		return v
	}
	return 0
}
