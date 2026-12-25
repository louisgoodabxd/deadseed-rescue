package baidu

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const ProofBytes = 4096
const UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
const PanDLUA = "pan.baidu.com"

var BlockSizes = [][2]int64{{32 << 30, 64 << 20}, {8 << 30, 16 << 20}}

type BaiduError struct{ Msg string }

func (e *BaiduError) Error() string   { return e.Msg }
func newErr(f string, a ...any) error { return &BaiduError{Msg: fmt.Sprintf(f, a...)} }
func BlockSizeFor(size int64) int64 {
	for _, p := range BlockSizes {
		if size >= p[0] {
			return p[1]
		}
	}
	return 4 << 20
}
func DummyBlockList(size int64) []string {
	blk := BlockSizeFor(size)
	count := (size + blk - 1) / blk
	if count < 1 {
		count = 1
	}
	sum := md5.Sum([]byte("0"))
	seed := hex.EncodeToString(sum[:])
	out := make([]string, count)
	for i := range out {
		out[i] = seed
	}
	return out
}
func SeededOffset(uk int64, contentMD5 string, ts int64, size int64, sub int64) int64 {
	if sub <= 0 {
		sub = ProofBytes
	}
	if size-sub+1 <= 1 {
		return 0
	}
	h := md5.Sum([]byte(fmt.Sprintf("%d%s%d", uk, strings.ToLower(contentMD5), ts)))
	raw, _ := strconv.ParseUint(hex.EncodeToString(h[:])[:8], 16, 64)
	return int64(raw % uint64(size-sub+1))
}

type Span struct{ Start, End int64 }

func FindProofTimestamp(uk int64, contentMD5 string, size int64, spans []Span, windowPast, windowFuture int64, nowTS int64) (int64, int64, int, bool) {
	now := nowTS
	if now == 0 {
		now = time.Now().Unix()
	}
	if size <= ProofBytes {
		for _, s := range spans {
			if s.Start == 0 && s.End >= size {
				return now, 0, 0, true
			}
		}
		return 0, 0, 0, false
	}
	tries := 0
	match := func(ts int64) (int64, bool) {
		off := SeededOffset(uk, contentMD5, ts, size, ProofBytes)
		for _, s := range spans {
			if s.Start <= off && off+ProofBytes <= s.End {
				return off, true
			}
		}
		return 0, false
	}
	for ts := now; ts > now-windowPast; ts-- {
		if off, ok := match(ts); ok {
			return ts, off, tries, true
		}
		tries++
	}
	for ts := now + 1; ts < now+windowFuture; ts++ {
		if off, ok := match(ts); ok {
			return ts, off, tries, true
		}
		tries++
	}
	return 0, 0, tries, false
}
func ParseCookieText(text string) (string, string) {
	cleaned := strings.TrimSpace(text)
	if strings.HasPrefix(strings.ToLower(cleaned), "cookie:") {
		cleaned = strings.TrimSpace(cleaned[strings.Index(cleaned, ":")+1:])
	}
	var bduss, stoken string
	for _, part := range strings.Split(cleaned, ";") {
		part = strings.TrimSpace(part)
		if part == "" || !strings.Contains(part, "=") {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		k := strings.ToUpper(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		if k == "BDUSS" && bduss == "" {
			bduss = v
		} else if k == "STOKEN" && stoken == "" {
			stoken = v
		}
	}
	return bduss, stoken
}
func LoadCookie(cookieFile string) (string, string) {
	bduss := strings.TrimSpace(os.Getenv("BAIDU_BDUSS"))
	stoken := strings.TrimSpace(os.Getenv("BAIDU_STOKEN"))
	if bduss != "" {
		return bduss, stoken
	}
	if cookieFile != "" {
		if b, err := os.ReadFile(cookieFile); err == nil {
			return ParseCookieText(string(b))
		}
	}
	return "", ""
}
func NormalizeRemotePath(p string) string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	for strings.Contains(cleaned, "//") {
		cleaned = strings.ReplaceAll(cleaned, "//", "/")
	}
	return cleaned
}

type AccountInfo struct {
	UK    int64
	Uname string
}
type QuotaInfo struct {
	Total  int64 `json:"total"`
	Used   int64 `json:"used"`
	Free   int64 `json:"free"`
	Expire bool  `json:"expire"`
}
type PrecreateResult struct {
	Status     string
	ReturnType int
	Errno      int
	ErrMsg     string
	FsID       int64
	RemotePath string
	Raw        map[string]any
}
type Client struct {
	bduss, stoken string
	timeout       time.Duration
	maxRetries    int
	baseURL       string
	httpClient    *http.Client
	mu            sync.Mutex
	uk            *int64
	bdsToken      string
}

func New(bduss, stoken string) *Client {
	return &Client{bduss: strings.TrimSpace(bduss), stoken: strings.TrimSpace(stoken), timeout: 60 * time.Second, maxRetries: 2, httpClient: &http.Client{Timeout: 60 * time.Second}}
}
func NewWithOptions(bduss, stoken string, timeoutSeconds, maxRetries int) *Client {
	c := New(bduss, stoken)
	if timeoutSeconds > 0 {
		c.timeout = time.Duration(timeoutSeconds) * time.Second
		c.httpClient.Timeout = c.timeout
	}
	if maxRetries >= 0 {
		c.maxRetries = maxRetries
	}
	return c
}
func (c *Client) HasSToken() bool            { return c != nil && c.stoken != "" }
func (c *Client) SetUKForTest(uk int64)      { c.mu.Lock(); defer c.mu.Unlock(); v := uk; c.uk = &v }
func (c *Client) SetBaseURLForTest(u string) { c.baseURL = strings.TrimRight(u, "/") }
func (c *Client) CookieHeader() string {
	if c.stoken != "" {
		return "BDUSS=" + c.bduss + "; STOKEN=" + c.stoken
	}
	return "BDUSS=" + c.bduss
}
func (c *Client) resolveURL(raw string) string {
	if c.baseURL == "" {
		return raw
	}
	base, err1 := url.Parse(c.baseURL)
	u, err2 := url.Parse(raw)
	if err1 != nil || err2 != nil {
		return raw
	}
	if u.IsAbs() {
		u.Scheme = base.Scheme
		u.Host = base.Host
		return u.String()
	}
	u.Scheme = base.Scheme
	u.Host = base.Host
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = base.Path + "/" + u.Path
	}
	return u.String()
}
func (c *Client) RequestJSON(method, rawURL string, form url.Values, extraHeaders map[string]string) (map[string]any, error) {
	if c.bduss == "" {
		return nil, newErr("Missing BDUSS credential (set BAIDU_BDUSS or pass --cookie-file)")
	}
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		m := method
		if m == "" {
			if form != nil {
				m = "POST"
			} else {
				m = "GET"
			}
		}
		req, err := http.NewRequest(m, c.resolveURL(rawURL), body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", UserAgent)
		req.Header.Set("Cookie", c.CookieHeader())
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		if form != nil && req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
		} else {
			payload, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if rerr != nil {
				lastErr = rerr
			} else {
				var m2 map[string]any
				dec := json.NewDecoder(bytes.NewReader(payload))
				dec.UseNumber()
				if jerr := dec.Decode(&m2); jerr != nil {
					lastErr = jerr
				} else {
					return m2, nil
				}
			}
		}
		if attempt < c.maxRetries {
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
		}
	}
	return nil, newErr("Baidu HTTP request failed after retries: %v", lastErr)
}

// ToInt64 converts JSON-decoded numeric values (including json.Number from
// RequestJSON's UseNumber decoding) to int64 without float64 precision loss.
func ToInt64(v any) (int64, bool) { return toInt64(v) }
func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case json.Number:
		n, e := x.Int64()
		return n, e == nil
	case string:
		n, e := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, e == nil
	}
	return 0, false
}
func firstInt64(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		if v, ok := toInt64(m[k]); ok {
			return v, true
		}
	}
	return 0, false
}
func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
func (c *Client) GetQuota() (QuotaInfo, error) {
	d, err := c.RequestJSON("GET", "https://pan.baidu.com/api/quota?checkfree=1&checkexpire=1", nil, map[string]string{"User-Agent": "netdisk;pan.baidu.com"})
	if err != nil {
		return QuotaInfo{}, err
	}
	if errno, ok := firstInt64(d, "errno"); ok && errno != 0 {
		return QuotaInfo{}, newErr("quota failed: errno=%d %s", errno, firstStr(d, "errmsg"))
	}
	total, _ := firstInt64(d, "total")
	used, _ := firstInt64(d, "used")
	free := total - used
	if free < 0 {
		free = 0
	}
	exp, _ := d["expire"].(bool)
	return QuotaInfo{Total: total, Used: used, Free: free, Expire: exp}, nil
}
func (c *Client) VerifyAccount() (AccountInfo, error) {
	uk, uname, err := c.fetchAccount()
	return AccountInfo{UK: uk, Uname: uname}, err
}
func (c *Client) fetchAccount() (int64, string, error) {
	d, err := c.RequestJSON("GET", "https://pan.baidu.com/api/user/getinfo?need_selfinfo=1", nil, nil)
	if err != nil {
		return 0, "", err
	}
	var uk int64
	var uname string
	found := false
	if v, ok := firstInt64(d, "uk"); ok {
		uk, found = v, true
	}
	uname = firstStr(d, "uname", "username", "user_name")
	search := func(m map[string]any) {
		if !found {
			if v, ok := firstInt64(m, "uk"); ok {
				uk, found = v, true
			}
		}
		if uname == "" {
			uname = firstStr(m, "uname", "username", "user_name")
		}
	}
	if s, ok := d["self"].(map[string]any); ok {
		search(s)
	}
	if recs, ok := d["records"].([]any); ok && len(recs) > 0 {
		if m, ok := recs[0].(map[string]any); ok {
			search(m)
		}
	}
	if u2, ok := d["user"].(map[string]any); ok {
		search(u2)
	}
	if !found {
		return 0, uname, newErr("getinfo failed (check BDUSS/STOKEN): errno=%v errmsg=%v", d["errno"], firstStr(d, "errmsg", "error"))
	}
	c.mu.Lock()
	c.uk = &uk
	c.mu.Unlock()
	return uk, uname, nil
}
func (c *Client) GetUK() (int64, error) {
	c.mu.Lock()
	if c.uk != nil {
		v := *c.uk
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()
	uk, _, err := c.fetchAccount()
	return uk, err
}
func (c *Client) Precreate(savePath string, size int64, contentMD5, sliceMD5 string, proofBytes []byte, ts int64, blockList []string, rtype int) (PrecreateResult, error) {
	uk, err := c.GetUK()
	if err != nil {
		return PrecreateResult{}, err
	}
	normPath := NormalizeRemotePath(savePath)
	parent := normPath[:strings.LastIndex(normPath, "/")]
	targetDir := "/"
	if parent != "" {
		targetDir = parent + "/"
	}
	var offset int64
	dataContent := ""
	if len(proofBytes) > 0 {
		offset = SeededOffset(uk, contentMD5, ts, size, ProofBytes)
		dataContent = strings.TrimRight(base64.StdEncoding.EncodeToString(proofBytes), "=")
	}
	blocks := blockList
	if blocks == nil {
		blocks = DummyBlockList(size)
	}
	lowered := make([]string, len(blocks))
	for i, b := range blocks {
		lowered[i] = strings.ToLower(b)
	}
	blocksJSON, _ := json.Marshal(lowered)
	if rtype == 0 {
		rtype = 3
	}
	form := url.Values{}
	form.Set("path", normPath)
	form.Set("target_path", targetDir)
	form.Set("size", strconv.FormatInt(size, 10))
	form.Set("data_offset", strconv.FormatInt(offset, 10))
	form.Set("isdir", "0")
	form.Set("local_mtime", strconv.FormatInt(ts, 10))
	form.Set("local_ctime", strconv.FormatInt(ts, 10))
	form.Set("rtype", strconv.Itoa(rtype))
	form.Set("checkexist", "0")
	form.Set("autoinit", "1")
	form.Set("content-md5", strings.ToLower(contentMD5))
	form.Set("slice-md5", strings.ToLower(sliceMD5))
	form.Set("data_time", strconv.FormatInt(ts, 10))
	form.Set("data_length", strconv.Itoa(len(proofBytes)))
	form.Set("data_content", dataContent)
	form.Set("block_list", string(blocksJSON))
	form.Set("mode", "1")
	resp, err := c.RequestJSON("POST", "https://pan.baidu.com/api/precreate", form, map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if err != nil {
		return PrecreateResult{}, err
	}
	rt, _ := firstInt64(resp, "return_type")
	errno, _ := firstInt64(resp, "errno")
	errmsg := firstStr(resp, "errmsg", "error_msg", "error")
	status := "ERROR"
	if rt == 2 && errno == 0 {
		status = "HIT"
	} else if rt == 1 && errno == 0 {
		status = "MISS"
	}
	var fsID int64
	if info, ok := resp["info"].(map[string]any); ok {
		fsID, _ = firstInt64(info, "fs_id")
	}
	return PrecreateResult{Status: status, ReturnType: int(rt), Errno: int(errno), ErrMsg: errmsg, FsID: fsID, RemotePath: normPath, Raw: resp}, nil
}
func (c *Client) DeleteFiles(paths []string) error {
	normed := make([]string, 0, len(paths))
	for _, p := range paths {
		normed = append(normed, NormalizeRemotePath(p))
	}
	if len(normed) == 0 {
		return nil
	}
	fl, _ := json.Marshal(normed)
	_, err := c.RequestJSON("POST", "https://pan.baidu.com/api/filemanager?opera=delete&async=2&onnest=fail", url.Values{"filelist": {string(fl)}}, map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	return err
}

// InvalidateBDSToken clears the cached bdstoken so the next GetBDSToken
// refetches it (e.g. after an auth-expired errno -6/112 response).
func (c *Client) InvalidateBDSToken() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bdsToken = ""
}
func (c *Client) GetBDSToken() (string, error) {
	c.mu.Lock()
	if c.bdsToken != "" {
		tok := c.bdsToken
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()
	u := `https://pan.baidu.com/api/gettemplatevariable?fields=%5B%22bdstoken%22%5D&channel=chunlei&web=1&clienttype=0&app_id=250528`
	d, err := c.RequestJSON("GET", u, nil, map[string]string{"Referer": "https://pan.baidu.com/disk/main"})
	if err != nil {
		c.InvalidateBDSToken()
		return "", err
	}
	if errno, ok := firstInt64(d, "errno"); ok && errno != 0 {
		c.InvalidateBDSToken()
		return "", newErr("gettemplatevariable failed: errno=%d %s", errno, firstStr(d, "errmsg"))
	}
	if res, ok := d["result"].(map[string]any); ok {
		if tok, ok := res["bdstoken"].(string); ok && tok != "" {
			c.mu.Lock()
			c.bdsToken = tok
			c.mu.Unlock()
			return tok, nil
		}
	}
	return "", newErr("bdstoken missing in gettemplatevariable response")
}

func IsDownloadRiskError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "31326") || strings.Contains(s, "31119") || strings.Contains(s, "anti hotlinking")
}

func IsDownloadVerifyError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "9019") || strings.Contains(s, "need verify")
}

func (c *Client) GetDlink(fsID int64) (string, error) {
	fsids, _ := json.Marshal([]int64{fsID})
	u := "https://pan.baidu.com/rest/2.0/xpan/multimedia?method=filemetas&fsids=" + url.QueryEscape(string(fsids)) + "&dlink=1"
	resp, err := c.RequestJSON("GET", u, nil, map[string]string{"User-Agent": PanDLUA})
	if err != nil {
		return "", err
	}
	if errno, ok := firstInt64(resp, "errno"); !ok || errno != 0 {
		return "", newErr("filemetas failed for fs_id=%d: errno=%v errmsg=%v", fsID, resp["errno"], resp["errmsg"])
	}
	list, ok := resp["list"].([]any)
	if !ok || len(list) == 0 {
		return "", newErr("filemetas returned empty list for fs_id=%d", fsID)
	}
	item, ok := list[0].(map[string]any)
	if !ok {
		return "", newErr("filemetas returned empty list for fs_id=%d", fsID)
	}
	dlink, _ := item["dlink"].(string)
	if dlink == "" {
		return "", newErr("No dlink available for fs_id=%d", fsID)
	}
	return dlink, nil
}
func (c *Client) DownloadToFile(remotePath, destPath string, fsID int64, pcsgoBin string, expectedSize int64) (string, error) {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil && filepath.Dir(destPath) != "." {
		return "", err
	}
	absDest, _ := filepath.Abs(destPath)
	if pcsgoBin != "" {
		timeout := 300 * time.Second
		if expectedSize > 0 {
			if est := time.Duration(expectedSize/400_000) * time.Second; est > timeout {
				timeout = est
			}
		}
		if timeout > 3600*time.Second {
			timeout = 3600 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		saveParent := filepath.Dir(absDest)
		stageDir, err := os.MkdirTemp(saveParent, ".pcsgo_*")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(stageDir)

		normRemote := NormalizeRemotePath(remotePath)
		targetName := filepath.Base(normRemote)
		cmd := exec.CommandContext(ctx, pcsgoBin, "download", "--saveto", stageDir, "--ow", normRemote)
		out, err := cmd.CombinedOutput()
		if err != nil {
			s := string(out)
			if len(s) > 300 {
				s = s[len(s)-300:]
			}
			return "", newErr("BaiduPCS-Go download failed: %v: %s", err, s)
		}
		// Walk stageDir recursively because BaiduPCS-Go may preserve subdirs.
		downloaded := ""
		_ = filepath.WalkDir(stageDir, func(path string, d os.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return nil
			}
			if d.Name() == targetName {
				downloaded = path
				return filepath.SkipAll
			}
			return nil
		})
		if downloaded == "" {
			s := string(out)
			if len(s) > 300 {
				s = s[len(s)-300:]
			}
			return "", newErr("BaiduPCS-Go exited 0 but file missing under %s: %s", stageDir, s)
		}
		if expectedSize > 0 {
			if fi, serr := os.Stat(downloaded); serr == nil && fi.Size() != expectedSize {
				return "", newErr("Downloaded size mismatch: got %d, expected %d", fi.Size(), expectedSize)
			}
		}
		if err := os.Rename(downloaded, absDest); err != nil {
			in, oerr := os.Open(downloaded)
			if oerr != nil {
				return "", oerr
			}
			outF, cerr := os.Create(absDest)
			if cerr != nil {
				in.Close()
				return "", cerr
			}
			_, cpErr := io.Copy(outF, in)
			in.Close()
			outF.Close()
			if cpErr != nil {
				_ = os.Remove(absDest)
				return "", cpErr
			}
		}
		return destPath, nil
	}
	if fsID == 0 {
		return "", newErr("fs_id required for direct dlink download (or pass --pcsgo-bin)")
	}
	dlink, err := c.GetDlink(fsID)
	if err != nil {
		if IsDownloadVerifyError(err) || IsDownloadRiskError(err) {
			return "", newErr("%v (hint: pass --pcsgo-bin to fall back to BaiduPCS-Go)", err)
		}
		return "", err
	}
	req, err := http.NewRequest("GET", c.resolveURL(dlink), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", PanDLUA)
	req.Header.Set("Cookie", c.CookieHeader())
	client := &http.Client{
		Timeout: 300 * time.Second,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return newErr("too many redirects downloading dlink")
			}
			// Preserve required UA across CDN redirects (files > ~20MB fail without it).
			next.Header.Set("User-Agent", PanDLUA)
			if len(via) > 0 && next.URL.Host != via[0].URL.Host {
				next.Header.Del("Cookie")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var errObj map[string]any
		if json.Unmarshal(body, &errObj) == nil {
			code, _ := firstInt64(errObj, "error_code", "errno")
			msg := firstStr(errObj, "error_msg", "errmsg")
			return "", newErr("dlink HTTP %d (code=%d): %s", resp.StatusCode, code, msg)
		}
		return "", newErr("dlink HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	tmp := destPath + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	_, cerr := io.Copy(f, resp.Body)
	f.Close()
	if cerr != nil {
		os.Remove(tmp)
		return "", cerr
	}
	if expectedSize != 0 {
		if fi, serr := os.Stat(tmp); serr == nil && fi.Size() != expectedSize {
			got := fi.Size()
			os.Remove(tmp)
			return "", newErr("Downloaded size mismatch: got %d, expected %d", got, expectedSize)
		}
	}
	if err := os.Rename(tmp, destPath); err != nil {
		return "", err
	}
	return destPath, nil
}
