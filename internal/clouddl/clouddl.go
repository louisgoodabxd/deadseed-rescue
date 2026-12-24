// Package clouddl implements Baidu Netdisk's direct HTTP offline-download API
// (rest/2.0/services/cloud_dl), replacing fragile desktop client UI automation.
package clouddl

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"deadseed-rescue/internal/baidu"
)

const (
	baseEndpoint = "https://pan.baidu.com/rest/2.0/services/cloud_dl"
	appID        = "250528"

	TypeHTTP   = 1 // HTTP / HTTPS / FTP / ed2k
	TypeBT     = 2 // .torrent file path stored on Baidu Netdisk
	TypeMagnet = 4 // magnet:?xt=urn:btih:...
)

// CloudDLError wraps non-zero error_code/errno values from services/cloud_dl.
type CloudDLError struct {
	Code int
	Msg  string
}

func (e *CloudDLError) Error() string {
	return fmt.Sprintf("cloud_dl failed (code=%d): %s", e.Code, e.Msg)
}

func (e *CloudDLError) IsQuotaLimit() bool  { return e.Code == 36021 || e.Code == 36023 || e.Code == 36013 || e.Code == 36022 }
func (e *CloudDLError) IsDeadSource() bool  { return e.Code == 36028 || e.Code == 36020 }
func (e *CloudDLError) IsBanned() bool      { return e.Code == 36032 }
func (e *CloudDLError) IsAuthExpired() bool { return e.Code == -6 }

type AddTaskResult struct {
	TaskID        int64          `json:"task_id"`
	RapidDownload int            `json:"rapid_download"`
	Raw           map[string]any `json:"raw,omitempty"`
}

func DetectTaskType(sourceURL string) int {
	low := strings.ToLower(strings.TrimSpace(sourceURL))
	if strings.HasPrefix(low, "magnet:") {
		return TypeMagnet
	}
	if strings.HasSuffix(low, ".torrent") && strings.HasPrefix(low, "/") {
		return TypeBT
	}
	return TypeHTTP
}

func buildURL(client *baidu.Client) string {
	qs := url.Values{
		"channel":    {"chunlei"},
		"clienttype": {"0"},
		"web":        {"1"},
		"app_id":     {appID},
	}
	if tok, err := client.GetBDSToken(); err == nil && tok != "" {
		qs.Set("bdstoken", tok)
	}
	return baseEndpoint + "?" + qs.Encode()
}

func checkRespErr(resp map[string]any) error {
	code := 0
	for _, k := range []string{"error_code", "errno"} {
		if v, ok := resp[k]; ok {
			switch x := v.(type) {
			case float64:
				code = int(x)
			case int:
				code = x
			case string:
				code, _ = strconv.Atoi(strings.TrimSpace(x))
			}
			if code != 0 {
				msg := ""
				for _, mk := range []string{"error_msg", "errmsg", "show_msg"} {
					if s, ok := resp[mk].(string); ok && s != "" {
						msg = s
						break
					}
				}
				return &CloudDLError{Code: code, Msg: msg}
			}
		}
	}
	return nil
}

func stdHeaders() map[string]string {
	return map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Referer":      "https://pan.baidu.com/disk/main",
	}
}

// AddTask submits an offline download task. If taskType == 0, it is inferred from sourceURL.
func AddTask(client *baidu.Client, sourceURL, savePath string, taskType int, selectedIdx string) (AddTaskResult, error) {
	src := strings.TrimSpace(sourceURL)
	if src == "" {
		return AddTaskResult{}, fmt.Errorf("source_url is required")
	}
	if taskType == 0 {
		taskType = DetectTaskType(src)
	}
	normSave := baidu.NormalizeRemotePath(savePath)
	if normSave == "" || normSave == "/" {
		normSave = "/deadseed_rescue"
	}
	if !strings.HasSuffix(normSave, "/") {
		normSave += "/"
	}
	form := url.Values{
		"method":     {"add_task"},
		"app_id":     {appID},
		"source_url": {src},
		"save_path":  {normSave},
		"type":       {strconv.Itoa(taskType)},
	}
	if strings.TrimSpace(selectedIdx) != "" {
		form.Set("selected_idx", strings.TrimSpace(selectedIdx))
	}
	resp, err := client.RequestJSON("POST", buildURL(client), form, stdHeaders())
	if err != nil {
		return AddTaskResult{}, err
	}
	if err := checkRespErr(resp); err != nil {
		return AddTaskResult{}, err
	}
	var taskID int64
	switch v := resp["task_id"].(type) {
	case float64:
		taskID = int64(v)
	case string:
		taskID, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	}
	rapid := 0
	if v, ok := resp["rapid_download"].(float64); ok {
		rapid = int(v)
	}
	return AddTaskResult{TaskID: taskID, RapidDownload: rapid, Raw: resp}, nil
}

// ListTasks fetches offline tasks for the current account.
func ListTasks(client *baidu.Client) (map[string]any, error) {
	form := url.Values{
		"method":         {"list_task"},
		"app_id":         {appID},
		"need_task_info": {"1"},
	}
	resp, err := client.RequestJSON("POST", buildURL(client), form, stdHeaders())
	if err != nil {
		return nil, err
	}
	if err := checkRespErr(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// QueryTasks queries status of one or more offline task IDs.
func QueryTasks(client *baidu.Client, taskIDs []int64) (map[string]any, error) {
	if len(taskIDs) == 0 {
		return nil, fmt.Errorf("at least one task_id required")
	}
	parts := make([]string, 0, len(taskIDs))
	for _, id := range taskIDs {
		if id > 0 {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("no valid task_ids provided")
	}
	form := url.Values{
		"method":         {"query_task"},
		"app_id":         {appID},
		"task_ids":       {strings.Join(parts, ",")},
		"op_type":        {"1"},
		"need_task_info": {"1"},
	}
	resp, err := client.RequestJSON("POST", buildURL(client), form, stdHeaders())
	if err != nil {
		return nil, err
	}
	if err := checkRespErr(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// CancelTask cancels an offline download task by task_id.
func CancelTask(client *baidu.Client, taskID int64) (map[string]any, error) {
	if taskID <= 0 {
		return nil, fmt.Errorf("invalid task_id")
	}
	form := url.Values{
		"method":  {"cancel_task"},
		"app_id":  {appID},
		"task_id": {strconv.FormatInt(taskID, 10)},
	}
	resp, err := client.RequestJSON("POST", buildURL(client), form, stdHeaders())
	if err != nil {
		return nil, err
	}
	if err := checkRespErr(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// QueryMagnetInfo fetches file metadata inside a magnet link before calling AddTask.
func QueryMagnetInfo(client *baidu.Client, magnetURL, savePath string) (map[string]any, error) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(magnetURL)), "magnet:") {
		return nil, fmt.Errorf("expected magnet: URI")
	}
	normSave := baidu.NormalizeRemotePath(savePath)
	if normSave == "" {
		normSave = "/"
	}
	form := url.Values{
		"method":     {"query_magnetinfo"},
		"app_id":     {appID},
		"source_url": {strings.TrimSpace(magnetURL)},
		"save_path":  {normSave},
		"type":       {strconv.Itoa(TypeMagnet)},
	}
	resp, err := client.RequestJSON("POST", buildURL(client), form, stdHeaders())
	if err != nil {
		return nil, err
	}
	if err := checkRespErr(resp); err != nil {
		return nil, err
	}
	return resp, nil
}
