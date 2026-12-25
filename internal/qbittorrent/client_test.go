package qbittorrent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientFlow(t *testing.T) {
	var sawLogin, sawStart bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			sawLogin = true
			w.Write([]byte("Ok."))
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "x"})
		case "/api/v2/app/version":
			w.Write([]byte("5.0.0\n"))
		case "/api/v2/torrents/info":
			w.Write([]byte(`[{"hash":"H1","name":"n","save_path":"/dl","progress":0.5,"num_seeds":0}]`))
		case "/api/v2/torrents/files":
			w.Write([]byte(`[{"name":"0123456789abcdef0123456789abcdef","size":1000,"progress":0.5,"piece_range":[0,0]}]`))
		case "/api/v2/torrents/pieceStates":
			w.Write([]byte(`[2,1]`))
		case "/api/v2/torrents/recheck":
			w.Write([]byte("OK"))
		case "/api/v2/torrents/start":
			sawStart = true
			w.Write([]byte("OK"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "u", "p")
	// credentials must not be tested against real host; httptest only
	if err := c.Login(); err != nil || !sawLogin {
		t.Fatal(err)
	}
	v, err := c.Version()
	if err != nil || v != "5.0.0" {
		t.Fatal(v, err)
	}
	ts, _ := c.ListTorrents(nil)
	if len(ts) != 1 || ts[0].Hash != "H1" {
		t.Fatal(ts)
	}
	fs, _ := c.ListFiles("H1")
	if len(fs) != 1 {
		t.Fatal(fs)
	}
	ps, _ := c.PieceStates("H1")
	if len(ps) != 2 || ps[0] != 2 {
		t.Fatal(ps)
	}
	if err := c.Recheck("H1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Resume("H1"); err != nil || !sawStart {
		t.Fatal(err)
	}
	_ = strings.TrimSpace
}
func TestResumeFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/torrents/start" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("OK"))
	}))
	defer srv.Close()
	c := New(srv.URL, "", "")
	if err := c.Resume("H"); err != nil {
		t.Fatal(err)
	}
}
func TestResumeNoFallbackOn500AndEmptyList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/torrents/info" {
			w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(500)
		w.Write([]byte("boom"))
	}))
	defer srv.Close()
	c := New(srv.URL, "", "")
	out, err := c.ListTorrents(nil)
	if err != nil || out == nil || len(out) != 0 {
		t.Fatalf("%v %v", out, err)
	}
	if err := c.Resume("H"); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected /start 500, got %v", err)
	}
}
func TestLoginRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("Fails.")) }))
	defer srv.Close()
	c := New(srv.URL, "u", "p")
	if err := c.Login(); err == nil {
		t.Fatal("expected error")
	}
}

func TestLoginV52NoContentAndCookie(t *testing.T) {
	var sawCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			if r.Header.Get("Referer") == "" {
				t.Error("expected Referer header on login")
			}
			http.SetCookie(w, &http.Cookie{Name: "QBT_SID_8080", Value: "v52-sid", Path: "/"})
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/app/version":
			if ck, err := r.Cookie("QBT_SID_8080"); err == nil {
				sawCookie = ck.Value
			}
			_, _ = w.Write([]byte("5.2.1\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "u", "p")
	if err := c.Login(); err != nil {
		t.Fatalf("expected HTTP 204 login to succeed, got %v", err)
	}
	v, err := c.Version()
	if err != nil || v != "5.2.1" {
		t.Fatalf("version=%q err=%v", v, err)
	}
	if sawCookie != "v52-sid" {
		t.Fatalf("expected QBT_SID_8080 cookie to be sent, got %q", sawCookie)
	}
}

func TestLoginV52UnauthorizedAndEmpty200(t *testing.T) {
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv401.Close()
	if err := New(srv401.URL, "u", "bad").Login(); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 error, got %v", err)
	}

	srvEmpty200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvEmpty200.Close()
	if err := New(srvEmpty200.URL, "u", "p").Login(); err == nil || !strings.Contains(err.Error(), "HTTP 200") {
		t.Fatalf("expected empty 200 to be rejected, got %v", err)
	}
}
