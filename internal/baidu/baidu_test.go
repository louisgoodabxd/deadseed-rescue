package baidu

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlockSizeAndDummy(t *testing.T) {
	if BlockSizeFor(1<<30) != 4<<20 {
		t.Fatal("small block")
	}
	if BlockSizeFor(9<<30) != 16<<20 {
		t.Fatal("mid block")
	}
	if BlockSizeFor(33<<30) != 64<<20 {
		t.Fatal("large block")
	}
	if len(DummyBlockList(1)) != 1 || len(DummyBlockList((4<<20)+1)) != 2 {
		t.Fatal("dummy count")
	}
}
func TestSeededOffsetAndFind(t *testing.T) {
	// md5("123abc...") reference computed via same algorithm check determinism/range
	off := SeededOffset(42, "ABCDEF", 100, 100000, ProofBytes)
	if off < 0 || off+ProofBytes > 100000 {
		t.Fatalf("range %d", off)
	}
	if SeededOffset(42, "abcdef", 100, 100000, ProofBytes) != off {
		t.Fatal("case-insensitive md5")
	}
	if SeededOffset(1, "x", 1, 100, ProofBytes) != 0 {
		t.Fatal("small file")
	}
	ts, off2, _, ok := FindProofTimestamp(42, "abcdef", 100000, []Span{{0, 100000}}, 20000, 3500, 100000)
	if !ok || off2 != SeededOffset(42, "abcdef", ts, 100000, ProofBytes) {
		t.Fatal("find full span")
	}
	if _, _, _, ok := FindProofTimestamp(42, "abcdef", 100, []Span{{0, 100}}, 20000, 3500, 100); !ok {
		t.Fatal("find small")
	}
}
func TestCookieAndPath(t *testing.T) {
	b, s := ParseCookieText("Cookie: BDUSS=abc; STOKEN=xyz; foo=1")
	if b != "abc" || s != "xyz" {
		t.Fatalf("%q %q", b, s)
	}
	t.Setenv("BAIDU_BDUSS", "env-b")
	t.Setenv("BAIDU_STOKEN", "env-s")
	if b, s := LoadCookie(filepath.Join(t.TempDir(), "nope")); b != "env-b" || s != "env-s" {
		t.Fatal("env priority")
	}
	if NormalizeRemotePath(`a\\b//c`) != "/a/b/c" {
		t.Fatal("normalize")
	}
}
func TestClientPrecreateAndAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "BDUSS=testbduss") {
			t.Errorf("cookie missing")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/user/getinfo":
			json.NewEncoder(w).Encode(map[string]any{"errno": 0, "uk": 12345, "uname": "tester"})
		case "/api/quota":
			json.NewEncoder(w).Encode(map[string]any{"errno": 0, "total": 8801460000000, "used": 762500000000, "expire": false})
		case "/api/precreate":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Form.Get("content-md5") != "abcdef" {
				t.Errorf("md5 form %v", r.Form)
			}
			json.NewEncoder(w).Encode(map[string]any{"errno": 0, "return_type": 2, "info": map[string]any{"fs_id": 999}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)
	if !c.HasSToken() || c.CookieHeader() != "BDUSS=testbduss; STOKEN=tok" {
		t.Fatal("cookie header")
	}
	info, err := c.VerifyAccount()
	if err != nil || info.UK != 12345 || info.Uname != "tester" {
		t.Fatalf("account %+v %v", info, err)
	}
	q, err := c.GetQuota()
	if err != nil || q.Total != 8801460000000 || q.Used != 762500000000 || q.Free != 8038960000000 {
		t.Fatalf("quota %+v %v", q, err)
	}
	res, err := c.Precreate("/a/b.txt", 100000, "ABCDEF", "slicemd5", []byte("proof"), 100, nil, 3)
	if err != nil || res.Status != "HIT" || res.FsID != 999 {
		t.Fatalf("precreate %+v %v", res, err)
	}
	_ = os.Stdout
}

func TestGetBDSTokenAndDlinkRiskError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/gettemplatevariable":
			_, _ = w.Write([]byte(`{"errno":0,"result":{"bdstoken":"tok_abc123"}}`))
		case "/rest/2.0/xpan/multimedia":
			_, _ = w.Write([]byte(`{"errno":0,"list":[{"fs_id":1,"dlink":"` + "http://" + r.Host + `/dl/1"}]}`))
		case "/dl/1":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error_code":31326,"error_msg":"user is not authorized"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)
	tok, err := c.GetBDSToken()
	if err != nil || tok != "tok_abc123" {
		t.Fatalf("GetBDSToken got %q err=%v", tok, err)
	}
	dest := t.TempDir() + "/out.bin"
	_, err = c.DownloadToFile("/x", dest, 1, "", 10)
	if err == nil || !IsDownloadRiskError(err) {
		t.Fatalf("expected risk error 31326, got %v", err)
	}
	if !IsDownloadVerifyError(newErr("errno=9019 errmsg=need verify")) {
		t.Fatal("expected IsDownloadVerifyError for 9019")
	}
}

func TestRequestJSONUseNumberPrecision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errno":0,"uk":9223372036854775806,"share_id":1234567890123456789,"fs_id":9223372036854775807}`))
	}))
	defer srv.Close()
	c := New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)
	m, err := c.RequestJSON("GET", "/api/user/getinfo", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := m["uk"].(json.Number); !ok || n.String() != "9223372036854775806" {
		t.Fatalf("uk type %T %v", m["uk"], m["uk"])
	}
	if v, ok := ToInt64(m["fs_id"]); !ok || v != 9223372036854775807 {
		t.Fatalf("fs_id %d %v", v, ok)
	}
	if v, ok := ToInt64(m["share_id"]); !ok || v != 1234567890123456789 {
		t.Fatalf("share_id %d", v)
	}
	// InvalidateBDSToken clears cache
	c.bdsToken = "old"
	c.InvalidateBDSToken()
	if c.bdsToken != "" {
		t.Fatal("invalidate")
	}
}
