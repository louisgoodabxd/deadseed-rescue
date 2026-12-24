package site

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func testServer(t *testing.T) (*httptest.Server, *string) {
	t.Helper()
	var gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"token": "reg-token"}})
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"token": "login-token"})
	})
	mux.HandleFunc("/submit", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if m["link"] == "" {
			http.Error(w, "no link", 400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "link": m["link"]})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &gotAuth
}
func TestRegisterLoginTokenExtraction(t *testing.T) {
	srv, _ := testServer(t)
	cfg := DefaultConfig()
	cfg.BaseURL = srv.URL
	cfg.RegisterURL = "/register"
	cfg.LoginURL = "/login"
	tok, _, err := Register(cfg, map[string]any{"user": "u"})
	if err != nil || tok != "reg-token" {
		t.Fatalf("register %q %v", tok, err)
	}
	cfg.TokenJSONPath = "token"
	tok, _, err = Login(cfg, map[string]any{"user": "u"})
	if err != nil || tok != "login-token" {
		t.Fatalf("login %q %v", tok, err)
	}
}
func TestSubmitShareLinkAuth(t *testing.T) {
	srv, auth := testServer(t)
	cfg := DefaultConfig()
	cfg.BaseURL = srv.URL
	cfg.SubmitURL = "/submit"
	raw, err := SubmitShareLink(cfg, "tok123", "https://example.invalid/s/abc", "pw", map[string]any{"files": 1})
	if err != nil || raw["ok"] != true {
		t.Fatalf("%v %v", raw, err)
	}
	if *auth != "Bearer tok123" {
		t.Fatalf("auth %q", *auth)
	}
}
func TestLocateAssets(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.js"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("x"), 0644)
	cfg := DefaultConfig()
	cfg.JSDir = dir
	cfg.PanDir = "/deadseed_rescue"
	r := LocateAssets(cfg)
	if !r.JSExists || len(r.JSFiles) != 1 || r.JSFiles[0] != "a.js" || !r.PanDirValid || r.PanDirNormalized != "/deadseed_rescue" {
		t.Fatalf("%+v", r)
	}
	cfg.JSDir = filepath.Join(dir, "missing")
	if LocateAssets(cfg).JSExists {
		t.Fatal("missing jsdir should not exist")
	}
	if NormalizePanDir("deadseed_rescue") != "/deadseed_rescue" {
		t.Fatal("normalize")
	}
}
func TestLoadSaveConfigRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cfg.json")
	cfg := DefaultConfig()
	cfg.BaseURL = "https://example.invalid"
	if err := SaveConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(p)
	if err != nil || got.BaseURL != cfg.BaseURL || got.TokenJSONPath != "data.token" {
		t.Fatalf("%+v %v", got, err)
	}
}
