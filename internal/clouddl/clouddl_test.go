package clouddl

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"deadseed-rescue/internal/baidu"
)

func TestDetectTaskType(t *testing.T) {
	if got := DetectTaskType("magnet:?xt=urn:btih:0123456789abcdef"); got != TypeMagnet {
		t.Fatalf("expected magnet, got %d", got)
	}
	if got := DetectTaskType("/torrents/a.torrent"); got != TypeBT {
		t.Fatalf("expected BT, got %d", got)
	}
	if got := DetectTaskType("https://example.com/file.bin"); got != TypeHTTP {
		t.Fatalf("expected HTTP, got %d", got)
	}
}

func TestAddListQueryCancelAndErrors(t *testing.T) {
	var sawBDSToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/gettemplatevariable":
			_, _ = w.Write([]byte(`{"errno":0,"result":{"bdstoken":"bds_dl"}}`))
		case "/rest/2.0/services/cloud_dl":
			_ = r.ParseForm()
			sawBDSToken = r.URL.Query().Get("bdstoken")
			switch r.FormValue("method") {
			case "add_task":
				if r.FormValue("type") == "4" && r.FormValue("selected_idx") == "dead" {
					_, _ = w.Write([]byte(`{"error_code":36028,"error_msg":"no torrent info"}`))
					return
				}
				_, _ = w.Write([]byte(`{"task_id":12345,"rapid_download":1,"error_code":0}`))
			case "list_task":
				_, _ = w.Write([]byte(`{"task_info":{"12345":{"status":"0"}},"error_code":0}`))
			case "query_task":
				_, _ = w.Write([]byte(`{"task_info":{"12345":{"status":"0","finished_size":"100"}},"error_code":0}`))
			case "cancel_task":
				_, _ = w.Write([]byte(`{"error_code":0}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := baidu.New("testbduss", "tok")
	c.SetBaseURLForTest(srv.URL)

	res, err := AddTask(c, "magnet:?xt=urn:btih:abc", "/deadseed_rescue", 0, "1")
	if err != nil || res.TaskID != 12345 || res.RapidDownload != 1 || sawBDSToken != "bds_dl" {
		t.Fatalf("AddTask got %+v bds=%q err=%v", res, sawBDSToken, err)
	}
	if _, err := ListTasks(c); err != nil {
		t.Fatalf("ListTasks err=%v", err)
	}
	if _, err := QueryTasks(c, []int64{12345}); err != nil {
		t.Fatalf("QueryTasks err=%v", err)
	}
	if _, err := CancelTask(c, 12345); err != nil {
		t.Fatalf("CancelTask err=%v", err)
	}
	_, err = AddTask(c, "magnet:?xt=urn:btih:dead", "/deadseed_rescue", TypeMagnet, "dead")
	ce, ok := err.(*CloudDLError)
	if !ok || !ce.IsDeadSource() {
		t.Fatalf("expected *CloudDLError(36028), got %T %v", err, err)
	}
	if !(&CloudDLError{Code: 36023}).IsQuotaLimit() || !(&CloudDLError{Code: 36032}).IsBanned() || !(&CloudDLError{Code: -6}).IsAuthExpired() {
		t.Fatalf("CloudDLError classifiers failed")
	}
}
