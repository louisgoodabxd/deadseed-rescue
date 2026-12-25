package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComputeSeedStatsCompatPythonAndGo(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "baidu_rescue.jsonl")
	lines := []string{
		// Python baidu_seed_rescue.py format (ts + pieces_inside)
		`{"info_hash":"h1","file":"a/f1","content_md5":"m1","size":10000,"status":"RESCUED","pieces_inside":"5/5","md5_ok":true,"ts":1000}`,
		// Error later rescued
		`{"info_hash":"h2","file":"a/f2","content_md5":"m2","size":20000,"status":"ERROR","message":"pcs failed","timestamp":1010}`,
		`{"info_hash":"h2","file":"a/f2","content_md5":"m2","size":20000,"status":"RESCUED","verified_pieces":"10/10","timestamp":1020}`,
		// Still failing entry
		`{"info_hash":"h3","file":"b/f3","content_md5":"m3","size":5000,"status":"ERROR","message":"md5 mismatch","timestamp":1030}`,
		// Circuit break event
		`{"status":"CIRCUIT_BREAK","ts":1035}`,
	}
	if err := os.WriteFile(state, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	ms := manifestSummary{Total: 10, TotalBytes: 100000, TotalHashes: 4}
	st := computeSeedStats(state, ms, 20, "ALL", "", 1040)
	if st.Counts["RESCUED"] != 2 || st.Counts["ERROR"] != 1 || !st.CircuitBroken {
		t.Fatalf("unexpected counts %+v cb=%v", st.Counts, st.CircuitBroken)
	}
	if st.RescuedBytes != 30000 || st.TorrentsRescued != 2 || st.Remaining != 8 {
		t.Fatalf("unexpected totals %+v", st)
	}
	if st.Recent[0].Status != "CIRCUIT_BREAK" || st.Recent[2].VerifiedPieces != "10/10" {
		t.Fatalf("unexpected recent %+v", st.Recent)
	}
	// Check python ts normalized
	foundPy := false
	for _, r := range st.Recent {
		if r.ContentMD5 == "m1" && r.Timestamp == 1000 && r.VerifiedPieces == "5/5" {
			foundPy = true
		}
	}
	if !foundPy {
		t.Fatalf("python format not normalized: %+v", st.Recent)
	}
}

func TestSeedEndpointsAndValidation(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "download_manifest.json")
	state := filepath.Join(dir, "baidu_rescue.jsonl")
	_ = os.WriteFile(manifest, []byte(`[{"info_hash":"h1","size":1000}]`), 0o644)
	_ = os.WriteFile(state, []byte(`{"info_hash":"h1","file":"f1","content_md5":"m1","size":1000,"status":"RESCUED","pieces_inside":"1/1","ts":500}`+"\n"), 0o644)

	cfg := webUIConfig{
		Addr:             "127.0.0.1:18920",
		AllowedSites:     []string{"https://101.saveanna.ru"},
		CookieFile:       filepath.Join(dir, "cookie.txt"),
		ManifestPath:     manifest,
		SeedManifestPath: manifest,
		SeedStatePath:    state,
		SeedPIDFile:      filepath.Join(dir, "seed.pid"),
		SeedLogFile:      filepath.Join(dir, "seed.log"),
		StatePath:        filepath.Join(dir, "probe.jsonl"),
		PIDFile:          filepath.Join(dir, "probe.pid"),
		LogFile:          filepath.Join(dir, "probe.log"),
	}
	const tok = "seed-csrf"
	h := newWebUIMux(cfg, tok)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/seed/status?tail=10", nil))
	if rec.Code != 200 {
		t.Fatalf("seed status %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Stats seedStats `json:"stats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Stats.Total != 1 || resp.Stats.Counts["RESCUED"] != 1 {
		t.Fatalf("unexpected stats %+v", resp.Stats)
	}

	// skip_precreate without pcsgo_bin rejected
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/seed/start", bytes.NewBufferString(`{"skip_precreate":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tok)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without pcsgo_bin, got %d %s", rec.Code, rec.Body.String())
	}

	// stop when idle -> 409
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/seed/stop", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tok)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stop when idle, got %d", rec.Code)
	}
}
