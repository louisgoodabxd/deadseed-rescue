package scanner

import (
	"deadseed-rescue/internal/qbittorrent"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const md5name = "0123456789abcdef0123456789abcdef"

func server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			w.Write([]byte(`[{"hash":"H1","name":"t1","save_path":"/dl","progress":0.5,"num_seeds":0},{"hash":"H0","name":"z","save_path":"/dl","progress":0,"num_seeds":0},{"hash":"HS","name":"s","save_path":"/dl","progress":0.5,"num_seeds":3}]`))
		case "/api/v2/torrents/files":
			w.Write([]byte(`[{"name":"` + md5name + `","size":300000,"progress":0.5,"piece_range":[0,1]},{"name":"other.bin","size":300000,"progress":0.5,"piece_range":[2,3]}]`))
		case "/api/v2/torrents/pieceStates":
			w.Write([]byte(`[2,1,2]`))
		default:
			http.NotFound(w, r)
		}
	}))
}
func TestInvalidPieceRangeNotFirstOk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			w.Write([]byte(`[{"hash":"H1","name":"t","save_path":"/dl","progress":0.5,"num_seeds":0}]`))
		case "/api/v2/torrents/files":
			w.Write([]byte(`[{"name":"` + md5name + `","size":300000,"progress":0.5}]`))
		case "/api/v2/torrents/pieceStates":
			w.Write([]byte(`[2]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := qbittorrent.New(srv.URL, "", "")
	sum, cands, err := ScanQBittorrent(c, ScanOptions{RequireFirstPiece: true})
	if err != nil || len(cands) != 0 || sum.MD5NamedFiles != 0 {
		t.Fatalf("%+v %+v %v", sum, cands, err)
	}
}
func TestScanAndManifest(t *testing.T) {
	srv := server()
	defer srv.Close()
	c := qbittorrent.New(srv.URL, "", "")
	sum, cands, err := ScanQBittorrent(c, ScanOptions{Workers: 2, RequireFirstPiece: true})
	if err != nil {
		t.Fatal(err)
	}
	if sum.TotalTorrents != 3 || sum.DeadZeroTorrents != 1 || sum.DeadPartialTorrents != 1 || len(cands) != 1 || cands[0].ContentMD5 != md5name {
		t.Fatalf("%+v %+v", sum, cands)
	}
	p := filepath.Join(t.TempDir(), "sub", "m.json")
	if err := WriteManifest(p, sum, cands); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadManifest(p)
	if err != nil || len(loaded) != 1 || loaded[0].InfoHash != "H1" {
		t.Fatal(loaded, err)
	}
	// md5 map resolution
	m2 := map[string]string{"x.bin": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if ResolveContentMD5("d/x.bin", m2) == "" {
		t.Fatal("basename")
	}
	if ResolveContentMD5("plain.bin", nil) != "" {
		t.Fatal("none")
	}
	// LoadMD5Map
	mp := filepath.Join(t.TempDir(), "md5.json")
	os.WriteFile(mp, []byte(`{"A.bin":"0123456789ABCDEF0123456789ABCDEF","bad":"zz"}`), 0o644)
	mm, err := LoadMD5Map(mp)
	if err != nil || mm["A.bin"] != "0123456789abcdef0123456789abcdef" || len(mm) != 1 {
		t.Fatal(mm, err)
	}
	if mm2, _ := LoadMD5Map(""); len(mm2) != 0 {
		t.Fatal(mm2)
	}
}
