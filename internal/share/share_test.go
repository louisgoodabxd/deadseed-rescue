package share

import (
	"deadseed-rescue/internal/baidu"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPwdAndParse(t *testing.T) {
	if len(GeneratePwd(2)) != 4 || len(GeneratePwd(8)) != 8 {
		t.Fatal("pwd len")
	}
	surl, pwd, err := ParseShareURL("看这个 https://pan.baidu.com/s/1AbC-d_12?pwd=ab12 好")
	if err != nil || surl != "1AbC-d_12" || pwd != "ab12" {
		t.Fatalf("%q %q %v", surl, pwd, err)
	}
	surl, pwd, _ = ParseShareURL("https://pan.baidu.com/s/1xyz 提取码：wxyz")
	if surl != "1xyz" || pwd != "wxyz" {
		t.Fatalf("cn pwd %q %q", surl, pwd)
	}
	if SurlForAPI("1abc") != "abc" || SurlForAPI("abc") != "abc" || SurlForAPI("1") != "1" {
		t.Fatal("surl api")
	}
	if _, _, err := ParseShareURL("no link"); err == nil {
		t.Fatal("expected err")
	}
}
func TestManifestRoundTrip(t *testing.T) {
	id := int64(7)
	fsID := int64(5)
	entries := []DistributionEntry{{InfoHash: "ih", File: "f.txt", Size: 2000000, ContentMD5: "ABC", RemotePath: "/f.txt", FsID: &fsID}}
	m := BuildManifest("标题", entries, &ShareLink{Link: "https://pan.baidu.com/s/1x", ShareID: id, Pwd: "ab12"})
	p := filepath.Join(t.TempDir(), "sub", "m.deadseed.json")
	if err := SaveManifest(p, m); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(p)
	if err != nil || len(got.Entries) != 1 || got.Entries[0].ContentMD5 != "abc" || got.Format != ManifestFormat {
		t.Fatalf("%+v %v", got, err)
	}
	text := FormatShareText(got)
	if !strings.Contains(text, "ab12") || strings.Contains(text, "BDUSS") {
		t.Fatal("format text")
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "BDUSS") {
		t.Fatal("no cookies in manifest")
	}
}
func TestShareAPIWithServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/share/set"):
			json.NewEncoder(w).Encode(map[string]any{"errno": 0, "link": "https://pan.baidu.com/s/1xyz", "shorturl": "1xyz", "shareid": 77})
		case strings.Contains(r.URL.Path, "/share/verify"):
			json.NewEncoder(w).Encode(map[string]any{"errno": 0, "randsk": "rand123"})
		case strings.Contains(r.URL.Path, "/share/list"):
			json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []any{}})
		case strings.Contains(r.URL.Path, "/share/transfer"):
			json.NewEncoder(w).Encode(map[string]any{"errno": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := baidu.New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)
	link, err := CreateShareLink(c, []int64{1, 0, 2}, "ab12", 0, "")
	if err != nil || link.ShareID != 77 || link.Pwd != "ab12" {
		t.Fatalf("%+v %v", link, err)
	}
	rs, err := VerifySharePwd(c, "1xyz", "ab12")
	if err != nil || rs != "rand123" {
		t.Fatalf("%q %v", rs, err)
	}
	if _, err := ListShareInfo(c, "1xyz", rs, "/", 1, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := TransferShare(c, 77, 999, []int64{1}, "/dest", rs, "1xyz"); err != nil {
		t.Fatal(err)
	}
}
func TestLoadEntriesJSONL(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(p, []byte("{\"status\":\"HIT\",\"info_hash\":\"a\",\"file\":\"f\",\"size\":10,\"content_md5\":\"ABC\",\"fs_id\":3}\n{\"status\":\"MISS\",\"content_md5\":\"x\"}\nnotjson\n{\"status\":\"RESCUED\",\"info_hash\":\"a\",\"file\":\"f\",\"size\":10,\"content_md5\":\"abc\"}\n"), 0o644)
	entries, err := LoadEntriesFromJSONL(p)
	if err != nil || len(entries) != 1 || entries[0].ContentMD5 != "abc" {
		t.Fatalf("%+v %v", entries, err)
	}
}

func TestShareErrorClassificationAndBDSToken(t *testing.T) {
	var sawBDSToken, sawAppID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/gettemplatevariable":
			_, _ = w.Write([]byte(`{"errno":0,"result":{"bdstoken":"bds999"}}`))
		case "/share/set":
			sawBDSToken = r.URL.Query().Get("bdstoken")
			sawAppID = r.URL.Query().Get("app_id")
			_, _ = w.Write([]byte(`{"errno":115,"show_msg":"file banned"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := baidu.New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)
	_, err := CreateShareLink(c, []int64{42}, "abcd", 0, "")
	if sawBDSToken != "bds999" || sawAppID != "250528" {
		t.Fatalf("expected bdstoken=bds999 app_id=250528, got %q %q", sawBDSToken, sawAppID)
	}
	se, ok := err.(*ShareError)
	if !ok || !se.IsBannedFile() {
		t.Fatalf("expected *ShareError(115), got %T %v", err, err)
	}
	if !(&ShareError{Errno: 110}).IsDailyLimit() || !(&ShareError{Errno: -1}).IsAccountBanned() || !(&ShareError{Errno: 112}).IsAuthExpired() {
		t.Fatalf("ShareError classifiers failed")
	}
}

func TestTransferShareBDSTokenAndAppID(t *testing.T) {
	var gotTok, gotApp string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/gettemplatevariable":
			_, _ = w.Write([]byte(`{"errno":0,"result":{"bdstoken":"tok999"}}`))
		case "/share/transfer":
			gotTok = r.URL.Query().Get("bdstoken")
			gotApp = r.URL.Query().Get("app_id")
			_, _ = w.Write([]byte(`{"errno":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := baidu.New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)
	if _, err := TransferShare(c, 77, 999, []int64{1}, "/dest", "rs", "1xyz"); err != nil {
		t.Fatal(err)
	}
	if gotTok != "tok999" || gotApp != "250528" {
		t.Fatalf("bdstoken=%q app_id=%q", gotTok, gotApp)
	}
	if !isZeroErrno(map[string]any{"errno": json.Number("0")}) || errnoInt(map[string]any{"errno": json.Number("115")}) != 115 {
		t.Fatal("json.Number errno")
	}
	// rune-safe pwd truncation in CreateShareLink: multibyte pwd truncated to 4 runes without panic
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if strings.Contains(r.URL.Path, "/share/set") {
			if p := r.Form.Get("pwd"); len([]rune(p)) != 4 {
				t.Errorf("pwd runes %q", p)
			}
		}
		_, _ = w.Write([]byte(`{"errno":0,"link":"https://pan.baidu.com/s/1x","shareid":9223372036854775806}`))
	}))
	defer srv2.Close()
	c2 := baidu.New("testbduss", "tok")
	c2.SetBaseURLForTest(srv2.URL)
	link, err := CreateShareLink(c2, []int64{1}, "éééééé", 0, "")
	if err != nil || link.ShareID != 9223372036854775806 {
		t.Fatalf("%+v %v", link, err)
	}
}
