package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestComputeProbeStatsAndFilters(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "probe.jsonl")
	lines := []string{
		// Earlier session before a >120s gap
		`{"info_hash":"h1","file":"a/f1","content_md5":"m1","size":1000,"status":"HIT","timestamp":1000}`,
		// Error later retried and turned into HIT
		`{"info_hash":"h2","file":"a/f2","content_md5":"m2","size":2000,"status":"ERROR","errno":-6,"message":"expired","timestamp":1002}`,
		// Current contiguous run (starts at 2000)
		`{"info_hash":"h2","file":"a/f2","content_md5":"m2","size":2000,"status":"HIT","return_type":2,"timestamp":2000}`,
		`{"info_hash":"h3","file":"b/f3","content_md5":"m3","size":3000,"status":"MISS","return_type":1,"timestamp":2002}`,
		`{"info_hash":"h4","file":"b/f4","content_md5":"m4","size":4000,"status":"SKIP","message":"file missing","timestamp":2004}`,
		// Corrupt partial trailing line must be ignored safely
		`{"info_hash":"broken`,
	}
	if err := os.WriteFile(state, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	ms := manifestSummary{Total: 10, TotalBytes: 50000, TotalHashes: 8}
	st := computeProbeStats(state, ms, 50, "ALL", "", 2010)
	if st.Processed != 4 {
		t.Fatalf("processed got %d want 4", st.Processed)
	}
	if st.RawLines != 5 {
		t.Fatalf("rawLines got %d want 5", st.RawLines)
	}
	if st.Counts["HIT"] != 2 || st.Counts["MISS"] != 1 || st.Counts["ERROR"] != 0 || st.Counts["SKIP"] != 1 {
		t.Fatalf("counts %+v", st.Counts)
	}
	if st.HitBytes != 3000 || st.MissBytes != 3000 {
		t.Fatalf("bytes hit=%d miss=%d", st.HitBytes, st.MissBytes)
	}
	if st.TorrentsTouched != 4 || st.TorrentsWithHit != 2 {
		t.Fatalf("torrents %d/%d", st.TorrentsWithHit, st.TorrentsTouched)
	}
	if st.Remaining != 7 {
		t.Fatalf("remaining got %d want 7 (ERROR/SKIP don't count as done)", st.Remaining)
	}
	// Contiguous run: 2000 -> 2004 (2 intervals, 4s => 2.0 s/file => 30/min)
	if st.SecPerFile != 2 || st.SpeedPerMin != 30 || st.ETASec != 14 {
		t.Fatalf("speed sec=%.2f min=%.2f eta=%d", st.SecPerFile, st.SpeedPerMin, st.ETASec)
	}
	if st.LagSec != 6 {
		t.Fatalf("lag got %d want 6", st.LagSec)
	}
	if len(st.ErrorsSkips) != 1 || st.ErrorsSkips[0].Status != "SKIP" {
		t.Fatalf("errors_skips %+v", st.ErrorsSkips)
	}
	hitOnly := computeProbeStats(state, ms, 50, "HIT", "f2", 2010)
	if len(hitOnly.Recent) != 1 || hitOnly.Recent[0].ContentMD5 != "m2" {
		t.Fatalf("filtered recent %+v", hitOnly.Recent)
	}
}

func TestManifestCacheFormats(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cands.json")
	if err := os.WriteFile(p, []byte(`{"candidates":[{"info_hash":"h1","size":10},{"info_hash":"h1","size":20},{"info_hash":"h2","size":30}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mc := &manifestCache{}
	s, err := mc.get(p)
	if err != nil || s.Total != 3 || s.TotalBytes != 60 || s.TotalHashes != 2 {
		t.Fatalf("wrapped %+v %v", s, err)
	}
	p2 := filepath.Join(dir, "arr.json")
	if err := os.WriteFile(p2, []byte(`[{"info_hash":"h9","size":99}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	s2, err := mc.get(p2)
	if err != nil || s2.Total != 1 || s2.TotalBytes != 99 || s2.TotalHashes != 1 {
		t.Fatalf("array %+v %v", s2, err)
	}
}

func TestWebUIEndpointsAndSecurity(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "candidates.json")
	state := filepath.Join(dir, "probe.jsonl")
	logFile := filepath.Join(dir, "probe.log")
	shareDir := filepath.Join(dir, "shares")
	_ = os.WriteFile(manifest, []byte(`[{"info_hash":"h1","size":1234}]`), 0o644)
	_ = os.WriteFile(state, []byte(`{"info_hash":"h1","file":"f1","content_md5":"abc","size":1234,"status":"HIT","fs_id":9007199254740993,"timestamp":100}`+"\n"), 0o644)
	_ = os.WriteFile(logFile, []byte("line1\nline2\n"), 0o644)

	cfg := webUIConfig{
		AllowedSites: []string{"https://101.saveanna.ru"},
		CookieFile:   filepath.Join(dir, "missing_cookie.txt"),
		ManifestPath: manifest,
		StatePath:    state,
		PIDFile:      filepath.Join(dir, "probe.pid"),
		LogFile:      logFile,
		ShareDir:     shareDir,
		DefaultDelay: "800ms",
	}
	t.Setenv("BAIDU_BDUSS", "")
	t.Setenv("BAIDU_STOKEN", "")
	const tok = "test-csrf-token"
	h := newWebUIMux(cfg, tok)

	// Index HTML injects token & version
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), tok) || strings.Contains(rec.Body.String(), "__CSRF_TOKEN__") {
		t.Fatalf("index bad code=%d", rec.Code)
	}

	// Probe status works
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/probe/status?tail=10", nil))
	if rec.Code != 200 {
		t.Fatalf("status code=%d body=%s", rec.Code, rec.Body.String())
	}
	var stResp struct {
		Stats   probeStats `json:"stats"`
		LogTail []string   `json:"log_tail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil {
		t.Fatal(err)
	}
	if stResp.Stats.Total != 1 || stResp.Stats.Counts["HIT"] != 1 || len(stResp.LogTail) != 2 {
		t.Fatalf("status payload %+v", stResp)
	}

	// CSRF rejection on start
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/probe/start", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF, got %d", rec.Code)
	}

	// Bad Origin rejection
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/probe/start", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tok)
	req.Header.Set("Origin", "https://evil.example")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 bad Origin, got %d", rec.Code)
	}

	// Validation: unsafe save_dir & too-small delay
	for _, body := range []string{`{"limit":-1}`, `{"delay":"10ms"}`, `{"save_dir":"/a/../b"}`} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/api/probe/start", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", tok)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s expected 400 got %d (%s)", body, rec.Code, rec.Body.String())
		}
	}

	// Stop when not running -> 409
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/probe/stop", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tok)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stop when idle, got %d", rec.Code)
	}

	// Export share dry-run (no_share_api) preserves 64-bit fs_id
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/probe/export-share", bytes.NewBufferString(`{"no_share_api":true,"limit":10}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tok)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export-share failed %d %s", rec.Code, rec.Body.String())
	}
	var ex map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ex); err != nil {
		t.Fatal(err)
	}
	mp, _ := ex["manifest_path"].(string)
	data, err := os.ReadFile(mp)
	if err != nil || !strings.Contains(string(data), "9007199254740993") {
		t.Fatalf("manifest missing precision fs_id: err=%v body=%s", err, string(data))
	}

	// Baidu status unconfigured
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/baidu/status", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("baidu status %d %s", rec.Code, rec.Body.String())
	}

	// Existing SaveAnna assets route preserved
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/assets", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "101.saveanna.ru") {
		t.Fatalf("assets %d %s", rec.Code, rec.Body.String())
	}
}

func TestListenLoopbackWithFallback(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	_, portStr, err := net.SplitHostPort(occupied.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	ln, addr, err := listenLoopbackWithFallback(port, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if addr == occupied.Addr().String() {
		t.Fatalf("expected fallback off occupied port %s, got %s", occupied.Addr().String(), addr)
	}
}
