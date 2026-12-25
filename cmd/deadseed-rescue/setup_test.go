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
	"time"
)

func TestSetupCookieVerificationAndConfigPersistence(t *testing.T) {
	// Fake Baidu API server
	baiduSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ck := r.Header.Get("Cookie")
		if !strings.Contains(ck, "BDUSS=good_bduss") {
			_, _ = w.Write([]byte(`{"errno":-6,"errmsg":"not logged in"}`))
			return
		}
		switch r.URL.Path {
		case "/api/user/getinfo":
			_, _ = w.Write([]byte(`{"errno":0,"uk":777888,"uname":"wizard_user"}`))
		case "/api/quota":
			_, _ = w.Write([]byte(`{"errno":0,"total":1000000,"used":200000}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer baiduSrv.Close()

	// Fake qBittorrent server
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v5.0.0"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "btdata")
	_ = os.MkdirAll(filepath.Join(dataDir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(dataDir, "sub", "deadbeef"), []byte("hello"), 0o644)

	manifest := filepath.Join(dir, "candidates.json")
	_ = os.WriteFile(manifest, []byte(`[{"info_hash":"0123456789abcdef0123456789abcdef01234567","save_path":"`+filepath.ToSlash(dataDir)+`","file":"sub/deadbeef","size":5}]`), 0o644)
	cookieFile := filepath.Join(dir, "baidu_cookie.txt")
	configFile := filepath.Join(dir, "webui_config.json")

	t.Setenv("BAIDU_BDUSS", "")
	t.Setenv("BAIDU_STOKEN", "")
	cfg := webUIConfig{
		Addr:                "127.0.0.1:18920",
		AllowedSites:        []string{"https://101.saveanna.ru"},
		CookieFile:          cookieFile,
		ManifestPath:        manifest,
		DataRoot:            "",
		SaveDir:             "/deadseed_rescue",
		StatePath:           filepath.Join(dir, "probe.jsonl"),
		PIDFile:             filepath.Join(dir, "probe.pid"),
		LogFile:             filepath.Join(dir, "probe.log"),
		ShareDir:            filepath.Join(dir, "shares"),
		ConfigFile:          configFile,
		DefaultDelay:        "800ms",
		baiduBaseURLForTest: baiduSrv.URL,
	}
	const tok = "wizard-csrf"
	h := newWebUIMux(cfg, tok)

	post := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", tok)
		h.ServeHTTP(rec, req)
		return rec
	}

	// Initially incomplete because cookie is missing
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/setup/status", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"complete":false`) || !strings.Contains(rec.Body.String(), `"next_step":1`) {
		t.Fatalf("initial status %d %s", rec.Code, rec.Body.String())
	}

	// Reject bad cookie without creating file
	rec = post("/api/setup/cookie", `{"cookie":"BDUSS=bad; STOKEN=s1"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad cookie, got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(cookieFile); !os.IsNotExist(err) {
		t.Fatalf("cookie file must not be written on failed verification")
	}

	// Accept good cookie, verify response never echoes BDUSS/STOKEN
	rec = post("/api/setup/cookie", `{"cookie":"Cookie: BDUSS=good_bduss; STOKEN=good_stoken"}`)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "good_bduss") || strings.Contains(rec.Body.String(), "good_stoken") {
		t.Fatalf("good cookie resp bad %d %s", rec.Code, rec.Body.String())
	}
	rawCk, err := os.ReadFile(cookieFile)
	if err != nil || !strings.Contains(string(rawCk), "BDUSS=good_bduss") {
		t.Fatalf("saved cookie wrong: %v %q", err, string(rawCk))
	}

	// qB test succeeds
	rec = post("/api/setup/qb-test", `{"qb_url":"`+qbSrv.URL+`","qb_user":"u","qb_pass":"p"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "v5.0.0") {
		t.Fatalf("qb-test failed %d %s", rec.Code, rec.Body.String())
	}

	// Save config rejects invalid delay and persists valid config (without secrets)
	rec = post("/api/setup/config", `{"delay":"10ms"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 tiny delay, got %d", rec.Code)
	}
	rec = post("/api/setup/config", `{"data_root":`+mustJSONStr(dataDir)+`,"save_dir":"/custom_dir","delay":"500ms","limit":20,"qb_url":`+mustJSONStr(qbSrv.URL)+`}`)
	if rec.Code != 200 {
		t.Fatalf("save config failed %d %s", rec.Code, rec.Body.String())
	}
	pc, err := loadPersistedUIConfig(configFile)
	if err != nil || pc.SaveDir != "/custom_dir" || pc.Delay != "500ms" || pc.Limit == nil || *pc.Limit != 20 {
		t.Fatalf("persisted config bad: %+v err=%v", pc, err)
	}

	// Setup status should now report complete with sample 1/1 found
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/setup/status", nil))
	var st struct {
		Complete bool `json:"complete"`
		Paths    struct {
			Sample dataRootSample `json:"sample"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Complete || st.Paths.Sample.Found != 1 || st.Paths.Sample.Checked != 1 {
		t.Fatalf("expected complete setup, got %+v raw=%s", st, rec.Body.String())
	}

	// Wait briefly to ensure no leaked background work
	_ = time.Millisecond
}

func mustJSONStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
