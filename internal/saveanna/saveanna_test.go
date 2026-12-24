package saveanna

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDefaultAssetsAndFormatNote(t *testing.T) {
	a := DefaultAssets("https://101.saveanna.ru/")
	if !strings.HasSuffix(a.SeedMapJS, "/js/seed-map.js") {
		t.Fatalf("unexpected SeedMapJS: %s", a.SeedMapJS)
	}
	if a.DefaultPanDir != "/deadseed_rescue" {
		t.Fatalf("unexpected DefaultPanDir: %s", a.DefaultPanDir)
	}
	note := FormatNote("9x2k", "ABCD1234", "book.pdf", "/deadseed_rescue")
	for _, want := range []string{"提取码：9x2k", "BTIH: abcd1234", "文件: book.pdf", "网盘目录: /deadseed_rescue"} {
		if !strings.Contains(note, want) {
			t.Fatalf("note missing %q: %s", want, note)
		}
	}
}

func TestParseShareCardsHTML(t *testing.T) {
	sample := `
	<div class="seed-share-card">
	  <a class="seed-share-card__url" href="https://pan.baidu.com/s/1abcDEF">link</a>
	  <div class="seed-share-card__note">提取码：8k2m 说明</div>
	</div></div>`
	cards := ParseShareCardsHTML(sample)
	if len(cards) != 1 {
		t.Fatalf("expected 1 card, got %d", len(cards))
	}
	if cards[0].URL != "https://pan.baidu.com/s/1abcDEF" || cards[0].Pwd != "8k2m" {
		t.Fatalf("unexpected card: %+v", cards[0])
	}
}

func TestClientRegisterLoginMapAndSubmit(t *testing.T) {
	var gotSubmitForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/account/register":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok"})
			_, _ = w.Write([]byte(`<p>你的密钥: AbCdEf1234567890</p>`))
		case r.Method == http.MethodPost && r.URL.Path == "/account/":
			_ = r.ParseForm()
			if r.FormValue("key") != "AbCdEf1234567890" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`<html>ok</html>`))
		case r.Method == http.MethodGet && r.URL.Path == "/map/data.json":
			_ = json.NewEncoder(w).Encode(MapData{
				Schema: "v1",
				Torrents: []MapTorrentItem{
					{BTIH: "dead01", Danger: "dead", SizeGB: 1.5},
					{BTIH: "ok01", Danger: "healthy", SizeGB: 2.0},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/map/torrent/dead01/":
			_ = r.ParseForm()
			gotSubmitForm = r.Form.Encode()
			if r.FormValue("website") != "" {
				t.Fatalf("honeypot website must be empty, got %q", r.FormValue("website"))
			}
			_, _ = w.Write([]byte(`<div class="seed-alert--success">提交成功，等待审核</div>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL)
	reg, err := c.Register("")
	if err != nil {
		t.Fatalf("Register error: %v", err)
	}
	if reg.Key != "AbCdEf1234567890" {
		t.Fatalf("expected extracted key, got %q", reg.Key)
	}
	if _, err := c.Login(reg.Key, "/map/my-shares"); err != nil {
		t.Fatalf("Login error: %v", err)
	}
	md, err := c.FetchMapData()
	if err != nil {
		t.Fatalf("FetchMapData error: %v", err)
	}
	dead := FilterDead(md, "dead")
	if len(dead) != 1 || dead[0].BTIH != "dead01" {
		t.Fatalf("unexpected dead filter result: %+v", dead)
	}
	res, err := c.SubmitTorrentShare("dead01", ShareSubmission{
		ShareURL: "https://pan.baidu.com/s/1test",
		Note:     FormatNote("abcd", "dead01", "f", "/deadseed_rescue"),
	})
	if err != nil || !res.Success || !res.Pending {
		t.Fatalf("unexpected SubmitResult: %+v err=%v form=%s", res, err, gotSubmitForm)
	}
}
