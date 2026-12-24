package share

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"deadseed-rescue/internal/baidu"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const ManifestFormat = "deadseed-share-v1"

var shareURLRe = regexp.MustCompile(`https?://pan\.baidu\.com/s/([A-Za-z0-9_-]+)(?:\?[^\s]*?\bpwd=([A-Za-z0-9]{4}))?`)
var pwdCNRe = regexp.MustCompile(`(?i)(?:提取码|密码|pwd)\s*[:：=]?\s*([A-Za-z0-9]{4})`)

const alnum = "abcdefghijklmnopqrstuvwxyz0123456789"

func GeneratePwd(length int) string {
	if length < 4 {
		length = 4
	}
	var b strings.Builder
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alnum))))
		if err != nil {
			b.WriteByte(alnum[i%len(alnum)])
			continue
		}
		b.WriteByte(alnum[n.Int64()])
	}
	return b.String()
}
func ParseShareURL(text string) (string, string, error) {
	m := shareURLRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return "", "", fmt.Errorf("未找到有效的百度网盘分享链接（格式如 https://pan.baidu.com/s/1xxxxx）")
	}
	pwd := strings.TrimSpace(m[2])
	if pwd == "" {
		if mm := pwdCNRe.FindStringSubmatch(text); mm != nil {
			pwd = strings.TrimSpace(mm[1])
		}
	}
	return m[1], pwd, nil
}
func SurlForAPI(surl string) string {
	s := strings.TrimSpace(surl)
	if strings.HasPrefix(s, "1") && len(s) > 1 {
		return s[1:]
	}
	return s
}

type ShareLink struct {
	Link        string `json:"link"`
	ShortURL    string `json:"shorturl"`
	ShareID     int64  `json:"share_id"`
	Pwd         string `json:"pwd"`
	ExpiredType int    `json:"expired_type"`
}
type DistributionEntry struct {
	InfoHash   string `json:"info_hash"`
	File       string `json:"file"`
	Size       int64  `json:"size"`
	ContentMD5 string `json:"content_md5"`
	RemotePath string `json:"remote_path,omitempty"`
	FsID       *int64 `json:"fs_id,omitempty"`
}
type DistributionManifest struct {
	Format      string              `json:"format"`
	CreatedAt   int64               `json:"created_at"`
	Title       string              `json:"title"`
	ShareURL    string              `json:"share_url,omitempty"`
	SharePwd    string              `json:"share_pwd,omitempty"`
	ShareID     *int64              `json:"share_id,omitempty"`
	ExpiredType int                 `json:"expired_type"`
	Entries     []DistributionEntry `json:"entries"`
}

func strErr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
func errnoOf(m map[string]any) any { return m["errno"] }
func isZeroErrno(m map[string]any) bool {
	switch v := m["errno"].(type) {
	case float64:
		return v == 0
	case int:
		return v == 0
	case int64:
		return v == 0
	case json.Number:
		n, err := v.Int64()
		return err == nil && n == 0
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return err == nil && n == 0
	case nil:
		return false
	}
	return false
}

// ShareError carries Baidu share API error codes so callers can distinguish
// 115 (file banned from sharing), 110 (daily rate limit), -1 (account banned),
// and -6/112 (expired auth/bdstoken).
type ShareError struct {
	Errno int
	Msg   string
}

func (e *ShareError) Error() string {
	return fmt.Sprintf("创建分享链接失败: errno=%d %s", e.Errno, e.Msg)
}

func (e *ShareError) IsBannedFile() bool    { return e.Errno == 115 }
func (e *ShareError) IsDailyLimit() bool    { return e.Errno == 110 }
func (e *ShareError) IsAccountBanned() bool { return e.Errno == -1 }
func (e *ShareError) IsAuthExpired() bool   { return e.Errno == -6 || e.Errno == 112 }

func errnoInt(resp map[string]any) int {
	switch v := errnoOf(resp).(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	default:
		return -999
	}
}

func CreateShareLink(client *baidu.Client, fsIDs []int64, pwd string, period int, remark string) (ShareLink, error) {
	var ids []int64
	for _, id := range fsIDs {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ShareLink{}, fmt.Errorf("创建分享链接至少需要一个有效的 fs_id")
	}
	code := strings.TrimSpace(pwd)
	if code == "" {
		code = GeneratePwd(4)
	}
	if r := []rune(code); len(r) > 4 {
		code = string(r[:4])
	}
	fidList, _ := json.Marshal(ids)
	form := url.Values{"schannel": {"4"}, "channel_list": {"[]"}, "period": {strconv.Itoa(period)}, "pwd": {code}, "fid_list": {string(fidList)}, "eflag_disable": {"true"}}
	if remark != "" {
		form.Set("remark", remark)
	}
	qs := url.Values{"channel": {"chunlei"}, "clienttype": {"0"}, "web": {"1"}, "app_id": {"250528"}}
	// Best-effort bdstoken fetch; proceed even if test stub/session omits it.
	if tok, err := client.GetBDSToken(); err == nil && tok != "" {
		qs.Set("bdstoken", tok)
	}
	resp, err := client.RequestJSON("POST", "https://pan.baidu.com/share/set?"+qs.Encode(), form, map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Referer": "https://pan.baidu.com/disk/main"})
	if err != nil {
		return ShareLink{}, err
	}
	if !isZeroErrno(resp) {
		return ShareLink{}, &ShareError{Errno: errnoInt(resp), Msg: strErr(resp, "errmsg", "show_msg")}
	}
	link := strErr(resp, "link")
	shorturl := strErr(resp, "shorturl")
	if link == "" && shorturl != "" {
		link = "https://pan.baidu.com/s/" + shorturl
	}
	var sid int64
	if v, ok := baidu.ToInt64(resp["shareid"]); ok {
		sid = v
	}
	return ShareLink{Link: link, ShortURL: shorturl, ShareID: sid, Pwd: code, ExpiredType: period}, nil
}
func VerifySharePwd(client *baidu.Client, surl, pwd string) (string, error) {
	apiSurl := SurlForAPI(surl)
	form := url.Values{"pwd": {strings.TrimSpace(pwd)}, "vcode": {""}, "vcode_str": {""}}
	u := "https://pan.baidu.com/share/verify?surl=" + url.QueryEscape(apiSurl) + "&channel=chunlei&web=1&clienttype=0"
	resp, err := client.RequestJSON("POST", u, form, map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Referer": "https://pan.baidu.com/share/init?surl=" + apiSurl})
	if err != nil {
		return "", err
	}
	if !isZeroErrno(resp) {
		return "", fmt.Errorf("分享提取码校验失败: errno=%v %s", errnoOf(resp), strErr(resp, "errmsg"))
	}
	randsk := strErr(resp, "randsk")
	if randsk == "" {
		return "", fmt.Errorf("分享提取码校验未返回 randsk")
	}
	return randsk, nil
}
func ListShareInfo(client *baidu.Client, surl, randsk, dirPath string, page, num int) (map[string]any, error) {
	apiSurl := SurlForAPI(surl)
	if page == 0 {
		page = 1
	}
	if num == 0 {
		num = 100
	}
	if dirPath == "" {
		dirPath = "/"
	}
	params := url.Values{"shorturl": {apiSurl}, "page": {strconv.Itoa(page)}, "num": {strconv.Itoa(num)}, "order": {"name"}, "desc": {"0"}, "web": {"1"}, "clienttype": {"0"}}
	if dirPath == "/" {
		params.Set("root", "1")
	} else {
		params.Set("dir", baidu.NormalizeRemotePath(dirPath))
	}
	if randsk != "" {
		uq, e := url.QueryUnescape(randsk)
		if e == nil {
			randsk = uq
		}
		params.Set("sekey", randsk)
	}
	hdrs := map[string]string{"Referer": "https://pan.baidu.com/s/1" + apiSurl}
	if randsk != "" {
		hdrs["Cookie"] = client.CookieHeader() + "; BDCLND=" + randsk
	}
	resp, err := client.RequestJSON("GET", "https://pan.baidu.com/share/list?"+params.Encode(), nil, hdrs)
	if err != nil {
		return nil, err
	}
	if !isZeroErrno(resp) {
		return nil, fmt.Errorf("读取分享目录失败: errno=%v %s", errnoOf(resp), strErr(resp, "errmsg"))
	}
	return resp, nil
}
func TransferShare(client *baidu.Client, shareID, fromUK int64, fsIDs []int64, destDir, randsk, surl string) (map[string]any, error) {
	var ids []int64
	for _, id := range fsIDs {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("转存至少需要一个有效的 fs_id")
	}
	if destDir == "" {
		destDir = "/deadseed_rescue"
	}
	qs := url.Values{"shareid": {strconv.FormatInt(shareID, 10)}, "from": {strconv.FormatInt(fromUK, 10)}, "ondup": {"overwrite"}, "async": {"1"}, "channel": {"chunlei"}, "web": {"1"}, "clienttype": {"0"}, "app_id": {"250528"}}
	if tok, terr := client.GetBDSToken(); terr == nil && tok != "" {
		qs.Set("bdstoken", tok)
	}
	idJSON, _ := json.Marshal(ids)
	form := url.Values{"fsidlist": {string(idJSON)}, "path": {baidu.NormalizeRemotePath(destDir)}}
	ref := "https://pan.baidu.com/"
	if surl != "" {
		ref = "https://pan.baidu.com/s/1" + SurlForAPI(surl)
	}
	hdrs := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Referer": ref}
	if randsk != "" {
		hdrs["Cookie"] = client.CookieHeader() + "; BDCLND=" + randsk
	}
	resp, err := client.RequestJSON("POST", "https://pan.baidu.com/share/transfer?"+qs.Encode(), form, hdrs)
	if err != nil {
		return nil, err
	}
	if !isZeroErrno(resp) {
		return nil, fmt.Errorf("转存失败: errno=%v %s", errnoOf(resp), strErr(resp, "errmsg", "show_msg"))
	}
	return resp, nil
}
func LoadEntriesFromJSONL(path string) ([]DistributionEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var entries []DistributionEntry
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		dec := json.NewDecoder(bytes.NewReader([]byte(line)))
		dec.UseNumber()
		if dec.Decode(&rec) != nil {
			continue
		}
		st, _ := rec["status"].(string)
		if st != "HIT" && st != "RESCUED" {
			continue
		}
		md5v := strings.ToLower(strOr(rec, "content_md5"))
		ih := strOr(rec, "info_hash")
		key := ih + "\x00" + md5v
		if md5v == "" || seen[key] {
			continue
		}
		seen[key] = true
		file := strOr(rec, "file")
		if file == "" {
			file = md5v
		}
		e := DistributionEntry{InfoHash: ih, File: file, Size: intOr(rec, "size"), ContentMD5: md5v, RemotePath: strOr(rec, "remote_path")}
		if v, ok := rec["fs_id"]; ok && v != nil {
			if n, ok2 := toInt(v); ok2 {
				e.FsID = &n
			}
		}
		entries = append(entries, e)
	}
	return entries, sc.Err()
}
func strOr(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func intOr(m map[string]any, k string) int64  { n, _ := toInt(m[k]); return n }
func toInt(v any) (int64, bool) {
	if n, ok := baidu.ToInt64(v); ok {
		return n, true
	}
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case string:
		n, e := strconv.ParseInt(x, 10, 64)
		return n, e == nil
	}
	return 0, false
}
func BuildManifest(title string, entries []DistributionEntry, share *ShareLink) DistributionManifest {
	m := DistributionManifest{Format: ManifestFormat, CreatedAt: time.Now().Unix(), Title: title, Entries: entries}
	if share != nil {
		m.ShareURL = share.Link
		m.SharePwd = share.Pwd
		sid := share.ShareID
		m.ShareID = &sid
		m.ExpiredType = share.ExpiredType
	}
	if m.Entries == nil {
		m.Entries = []DistributionEntry{}
	}
	return m
}
func SaveManifest(path string, m DistributionManifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil && filepath.Dir(path) != "." {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
func LoadManifest(path string) (DistributionManifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return DistributionManifest{}, err
	}
	var raw map[string]any
	if json.Unmarshal(b, &raw) != nil {
		return DistributionManifest{}, fmt.Errorf("Invalid distribution manifest JSON")
	}
	// Re-unmarshal into typed struct for fidelity, normalizing format/md5.
	var m DistributionManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return DistributionManifest{}, err
	}
	if m.Format == "" {
		m.Format = ManifestFormat
	}
	for i := range m.Entries {
		m.Entries[i].ContentMD5 = strings.ToLower(m.Entries[i].ContentMD5)
	}
	if m.Entries == nil {
		m.Entries = []DistributionEntry{}
	}
	return m, nil
}
func FormatShareText(m DistributionManifest) string {
	var total int64
	for _, e := range m.Entries {
		total += e.Size
	}
	totalMB := float64(total) / 1e6
	title := m.Title
	if title == "" {
		title = "deadseed-rescue"
	}
	lines := []string{fmt.Sprintf("【死种网盘替代分发】%s", title), fmt.Sprintf("文件数量：%d 个（共 %.2f MB）", len(m.Entries), totalMB)}
	if m.ShareURL != "" {
		pwdPart := ""
		if m.SharePwd != "" {
			pwdPart = " 提取码：" + m.SharePwd
		}
		lines = append(lines, "链接："+m.ShareURL+pwdPart)
	}
	lines = append(lines, "用法：使用自己的百度网盘（或 SVIP）账号转存下载，再用 deadseed-rescue verify 校验种子 SHA1。")
	return strings.Join(lines, "\n")
}
