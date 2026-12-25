package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExtractBaiduNetdiskCookie(t *testing.T) {
	cookies := []cdpCookie{
		{Name: "BDUSS", Value: "wrong_domain", Domain: ".example.com"},
		{Name: "BDUSS", Value: "root_bduss", Domain: ".baidu.com"},
		{Name: "STOKEN", Value: "passport_stoken_must_ignore", Domain: "passport.baidu.com"},
		{Name: "STOKEN", Value: "pan_stoken_ok", Domain: "pan.baidu.com"},
	}
	b, s := extractBaiduNetdiskCookie(cookies)
	if b != "root_bduss" || s != "pan_stoken_ok" {
		t.Fatalf("got bduss=%q stoken=%q", b, s)
	}

	// Only passport STOKEN -> stoken must stay empty (BaiduPCS-Go rule)
	b2, s2 := extractBaiduNetdiskCookie([]cdpCookie{
		{Name: "BDUSS", Value: "b2", Domain: ".baidu.com"},
		{Name: "STOKEN", Value: "wrong", Domain: "passport.baidu.com"},
	})
	if b2 != "b2" || s2 != "" {
		t.Fatalf("expected empty stoken for passport domain, got %q %q", b2, s2)
	}
}

func TestCDPDialAndCallRoundTrip(t *testing.T) {
	// Minimal RFC6455 echo-style CDP mock server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		h := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(h[:])
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()

		// Read one masked client frame
		var hdr [2]byte
		if _, err := rw.Read(hdr[:]); err != nil {
			return
		}
		n := int(hdr[1] & 0x7f)
		var mask [4]byte
		_, _ = rw.Read(mask[:])
		payload := make([]byte, n)
		_, _ = rw.Read(payload)
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
		var req struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(payload, &req)
		respObj := map[string]any{
			"id": req.ID,
			"result": map[string]any{
				"cookies": []map[string]string{
					{"name": "BDUSS", "value": "mock_bduss", "domain": ".baidu.com"},
					{"name": "STOKEN", "value": "mock_stoken", "domain": "pan.baidu.com"},
					{"name": "PAD", "value": strings.Repeat("x", 200), "domain": "pan.baidu.com"},
				},
			},
		}
		body, _ := json.Marshal(respObj)
		// Write unmasked server frame (exercises 16-bit length >= 126!)
		var out []byte
		out = append(out, 0x81)
		if len(body) < 126 {
			out = append(out, byte(len(body)))
		} else {
			out = append(out, 126, 0, 0)
			binary.BigEndian.PutUint16(out[2:4], uint16(len(body)))
		}
		out = append(out, body...)
		_, _ = conn.Write(out)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	c, err := cdpDial("127.0.0.1", port, "/devtools/browser/test", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	raw, err := c.call("Storage.getCookies", nil, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	b, s := extractBaiduNetdiskCookie(res.Cookies)
	if b != "mock_bduss" || s != "mock_stoken" {
		t.Fatalf("unexpected cookies %q %q", b, s)
	}
}

func TestBrowserLoginNonLoopbackRejected(t *testing.T) {
	dir := t.TempDir()
	cfg := webUIConfig{
		Addr:         "0.0.0.0:18920",
		AllowedSites: []string{"https://101.saveanna.ru"},
		CookieFile:   filepath.Join(dir, "baidu_cookie.txt"),
		ManifestPath: filepath.Join(dir, "candidates.json"),
		StatePath:    filepath.Join(dir, "probe.jsonl"),
		PIDFile:      filepath.Join(dir, "probe.pid"),
		LogFile:      filepath.Join(dir, "probe.log"),
		ShareDir:     filepath.Join(dir, "shares"),
	}
	const tok = "bl-csrf"
	h := newWebUIMux(cfg, tok)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/setup/browser-login/start", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tok)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on non-loopback browser login, got %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/setup/browser-login/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"available":false`) {
		t.Fatalf("expected available=false on non-loopback, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestIsBrowserGone(t *testing.T) {
	// Stub launcher exit alone must NOT declare the browser window closed
	// while CDP is still reachable (Windows Edge/Chrome de-elevation handoff).
	if isBrowserGone(true, 0) || isBrowserGone(true, 1) {
		t.Fatal("should keep waiting when CDP has fewer than 2 consecutive failures after launcher exit")
	}
	if !isBrowserGone(true, 2) {
		t.Fatal("expected gone after 2 CDP failures once launcher exited")
	}
	if isBrowserGone(false, 4) || !isBrowserGone(false, 5) {
		t.Fatal("expected gone only after 5 CDP failures when launcher is still alive")
	}
}
