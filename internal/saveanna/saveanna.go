// Package saveanna implements the client contract for https://101.saveanna.ru/
// (Anna's Seed), enabling dual-mode dead-torrent rescue:
//   - Mode 1 (seed): fetch approved Baidu Netdisk share links for a torrent/book,
//     transfer & download, SHA1-verify against the torrent, and seed.
//   - Mode 2 (share): submit newly created Baidu Netdisk share links (with extraction
//     code in `note` and empty honeypot `website`) to replace seeding.
package saveanna

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultBaseURL = "https://101.saveanna.ru"
	DefaultPanDir  = "/deadseed_rescue"
)

// Known frontend JS modules and data routes on 101.saveanna.ru (verified read-only).
type AssetMap struct {
	BaseURL       string `json:"base_url"`
	AppJS         string `json:"app_js"`
	SeedMapJS     string `json:"seed_map_js"`
	SeedTorrentJS string `json:"seed_torrent_js"`
	SeedBookJS    string `json:"seed_book_js"`
	MapDataJSON   string `json:"map_data_json"`
	RegisterPath  string `json:"register_path"`
	LoginPath     string `json:"login_path"`
	MySharesPath  string `json:"my_shares_path"`
	IssuePath     string `json:"issue_path"`
	DefaultPanDir string `json:"default_pan_dir"`
}

func DefaultAssets(baseURL string) AssetMap {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = DefaultBaseURL
	}
	return AssetMap{
		BaseURL:       b,
		AppJS:         b + "/js/app.js",
		SeedMapJS:     b + "/js/seed-map.js",
		SeedTorrentJS: b + "/js/seed-torrent.js",
		SeedBookJS:    b + "/js/seed-book-shares.js",
		MapDataJSON:   b + "/map/data.json",
		RegisterPath:  "/account/register",
		LoginPath:     "/account/",
		MySharesPath:  "/map/my-shares",
		IssuePath:     "/issue",
		DefaultPanDir: DefaultPanDir,
	}
}

type MapData struct {
	Schema      string           `json:"schema"`
	GeneratedAt string           `json:"generated_at"`
	ScrapeTime  string           `json:"scrape_time"`
	Stats       map[string]any   `json:"stats"`
	Torrents    []MapTorrentItem `json:"torrents"`
}

type MapTorrentItem struct {
	BTIH        string   `json:"btih"`
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Source      string   `json:"source"`
	Group       string   `json:"group"`
	SizeGB      float64  `json:"size_gb"`
	Seeders     int      `json:"seeders"`
	Leechers    int      `json:"leechers"`
	Completed   int      `json:"completed"`
	Danger      string   `json:"danger"`
	Trend       string   `json:"trend"`
	IsMetadata  bool     `json:"is_metadata"`
	HasRecords  bool     `json:"has_records"`
	RecordCount int      `json:"record_count"`
	Domains     []string `json:"domains"`
	Multi       bool     `json:"multi"`
}

type ShareCard struct {
	URL  string `json:"url"`
	Note string `json:"note"`
	Pwd  string `json:"pwd,omitempty"`
}

type ShareSubmission struct {
	ShareURL string
	Note     string
	Email    string
	UseAlias bool
	Alias    string
	// Book-level optional context (Form B: /map/book-shares/<md5>)
	BTIHs string
	BTIH  string
}

type SubmitResult struct {
	Endpoint  string `json:"endpoint"`
	Status    int    `json:"status"`
	Success   bool   `json:"success"`
	Pending   bool   `json:"pending"`
	Message   string `json:"message"`
	FinalPath string `json:"final_path,omitempty"`
}

type RegisterResult struct {
	Status int    `json:"status"`
	Key    string `json:"key,omitempty"`
	HTML   string `json:"-"`
}

type Client struct {
	BaseURL string
	Key     string
	http    *http.Client
}

func New(baseURL string) *Client {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = DefaultBaseURL
	}
	jar, _ := cookiejar.New(nil)
	return &Client{
		BaseURL: b,
		http: &http.Client{
			Jar:     jar,
			Timeout: 60 * time.Second,
		},
	}
}

func (c *Client) SetHTTPClient(hc *http.Client) {
	c.http = hc
}

// Register performs POST /account/register (`next=`).
// The server generates an opaque secret key (密钥) and/or sets a session cookie.
// Because 101.saveanna.ru returns HTML, this method heuristically extracts a
// candidate key if present; callers should also retain the CookieJar session.
func (c *Client) Register(next string) (RegisterResult, error) {
	form := url.Values{}
	form.Set("next", next)
	body, status, _, err := c.postForm("/account/register", form, c.BaseURL+"/account/")
	if err != nil {
		return RegisterResult{}, err
	}
	key := extractSecretKey(body)
	if key != "" {
		c.Key = key
	}
	return RegisterResult{Status: status, Key: key, HTML: body}, nil
}

// Login authenticates with the opaque secret key via POST /account/ (`key=...&next=...`).
func (c *Client) Login(key, next string) (int, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return 0, fmt.Errorf("saveanna login requires non-empty key")
	}
	form := url.Values{}
	form.Set("key", k)
	form.Set("next", next)
	body, status, _, err := c.postForm("/account/", form, c.BaseURL+"/account/")
	if err != nil {
		return status, err
	}
	if status >= 400 {
		return status, fmt.Errorf("saveanna login failed: HTTP %d", status)
	}
	if strings.Contains(body, "Invalid secret key") || strings.Contains(body, "密钥无效") {
		return status, fmt.Errorf("saveanna login rejected secret key")
	}
	c.Key = k
	return status, nil
}

// FetchMapData downloads GET /map/data.json (~11 MB, cacheable 300s).
func (c *Client) FetchMapData() (*MapData, error) {
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+"/map/data.json", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "deadseed-rescue-go/0.2")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch /map/data.json: HTTP %d", resp.StatusCode)
	}
	var data MapData
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("decode /map/data.json: %w", err)
	}
	return &data, nil
}

// FilterDead returns torrents matching danger level ("dead", "critical", "endangered").
func FilterDead(data *MapData, maxDanger string) []MapTorrentItem {
	if data == nil {
		return nil
	}
	allow := map[string]bool{"dead": true}
	switch strings.ToLower(strings.TrimSpace(maxDanger)) {
	case "critical":
		allow["critical"] = true
	case "endangered":
		allow["critical"] = true
		allow["endangered"] = true
	case "all":
		return append([]MapTorrentItem(nil), data.Torrents...)
	}
	var out []MapTorrentItem
	for _, t := range data.Torrents {
		if allow[strings.ToLower(t.Danger)] {
			out = append(out, t)
		}
	}
	return out
}

// FetchTorrentShares fetches GET /map/torrent/<btih>/ and parses approved share cards.
func (c *Client) FetchTorrentShares(btih string) ([]ShareCard, string, error) {
	h := strings.ToLower(strings.TrimSpace(btih))
	if h == "" {
		return nil, "", fmt.Errorf("empty btih")
	}
	body, status, err := c.getText(fmt.Sprintf("/map/torrent/%s/", url.PathEscape(h)))
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("fetch torrent page: HTTP %d", status)
	}
	return ParseShareCardsHTML(body), body, nil
}

// FetchBookShares fetches GET /map/book-shares/<md5>?btihs=<btihs> and parses approved share cards.
func (c *Client) FetchBookShares(md5Hex, btihs string) ([]ShareCard, string, error) {
	m := strings.ToLower(strings.TrimSpace(md5Hex))
	if m == "" {
		return nil, "", fmt.Errorf("empty md5")
	}
	q := ""
	if strings.TrimSpace(btihs) != "" {
		q = "?btihs=" + url.QueryEscape(btihs)
	}
	body, status, err := c.getText(fmt.Sprintf("/map/book-shares/%s%s", url.PathEscape(m), q))
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("fetch book shares: HTTP %d", status)
	}
	return ParseShareCardsHTML(body), body, nil
}

// SubmitTorrentShare submits Form A: POST /map/torrent/<btih>/ (leaving honeypot `website` empty).
func (c *Client) SubmitTorrentShare(btih string, sub ShareSubmission) (SubmitResult, error) {
	h := strings.ToLower(strings.TrimSpace(btih))
	if h == "" {
		return SubmitResult{}, fmt.Errorf("empty btih")
	}
	if strings.TrimSpace(sub.ShareURL) == "" {
		return SubmitResult{}, fmt.Errorf("share_url is required")
	}
	ep := fmt.Sprintf("/map/torrent/%s/", url.PathEscape(h))
	form := buildShareForm(sub, false)
	body, status, finalPath, err := c.postForm(ep, form, c.BaseURL+ep)
	if err != nil {
		return SubmitResult{}, err
	}
	return classifySubmitResponseFull(c.BaseURL+ep, status, body, finalPath), nil
}

// SubmitBookShare submits Form B: POST /map/book-shares/<md5> (leaving honeypot `website` empty).
func (c *Client) SubmitBookShare(md5Hex string, sub ShareSubmission) (SubmitResult, error) {
	m := strings.ToLower(strings.TrimSpace(md5Hex))
	if m == "" {
		return SubmitResult{}, fmt.Errorf("empty md5")
	}
	if strings.TrimSpace(sub.ShareURL) == "" {
		return SubmitResult{}, fmt.Errorf("share_url is required")
	}
	ep := fmt.Sprintf("/map/book-shares/%s", url.PathEscape(m))
	form := buildShareForm(sub, true)
	body, status, finalPath, err := c.postForm(ep, form, c.BaseURL+"/md5/"+m)
	if err != nil {
		return SubmitResult{}, err
	}
	return classifySubmitResponseFull(c.BaseURL+ep, status, body, finalPath), nil
}

// FormatNote builds a concise <=500 char note suitable for 101.saveanna.ru (no separate pwd field).
func FormatNote(pwd, btih, filename, panDir string) string {
	var parts []string
	if strings.TrimSpace(pwd) != "" {
		parts = append(parts, "提取码："+strings.TrimSpace(pwd))
	}
	if strings.TrimSpace(btih) != "" {
		parts = append(parts, "BTIH: "+strings.ToLower(strings.TrimSpace(btih)))
	}
	if strings.TrimSpace(filename) != "" {
		parts = append(parts, "文件: "+strings.TrimSpace(filename))
	}
	if strings.TrimSpace(panDir) != "" {
		parts = append(parts, "网盘目录: "+strings.TrimSpace(panDir))
	}
	out := strings.Join(parts, "\n")
	runes := []rune(out)
	if len(runes) > 500 {
		out = string(runes[:500])
	}
	return out
}

func buildShareForm(sub ShareSubmission, includeBookFields bool) url.Values {
	note := sub.Note
	if runes := []rune(note); len(runes) > 500 {
		note = string(runes[:500])
	}
	form := url.Values{}
	form.Set("share_url", strings.TrimSpace(sub.ShareURL))
	form.Set("note", note)
	if strings.TrimSpace(sub.Email) != "" {
		form.Set("email", strings.TrimSpace(sub.Email))
	}
	if sub.UseAlias && strings.TrimSpace(sub.Alias) != "" {
		form.Set("use_alias", "1")
		alias := sub.Alias
		if runes := []rune(alias); len(runes) > 40 {
			alias = string(runes[:40])
		}
		form.Set("alias", strings.TrimSpace(alias))
	}
	// Honeypot MUST remain empty.
	form.Set("website", "")
	if includeBookFields {
		if strings.TrimSpace(sub.BTIHs) != "" {
			form.Set("btihs", strings.TrimSpace(sub.BTIHs))
		}
		if strings.TrimSpace(sub.BTIH) != "" {
			form.Set("btih", strings.ToLower(strings.TrimSpace(sub.BTIH)))
		}
	}
	return form
}

func (c *Client) getText(path string) (string, int, error) {
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "deadseed-rescue-go/0.2")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", resp.StatusCode, err
	}
	return string(b), resp.StatusCode, nil
}

func (c *Client) postForm(path string, form url.Values, referer string) (string, int, string, error) {
	req, err := http.NewRequest(http.MethodPost, c.BaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, path, err
	}
	req.Header.Set("User-Agent", "deadseed-rescue-go/0.2")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, path, err
	}
	defer resp.Body.Close()
	finalPath := path
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Path != "" {
		finalPath = resp.Request.URL.Path
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", resp.StatusCode, finalPath, err
	}
	return string(b), resp.StatusCode, finalPath, nil
}

var (
	reShareCardStart = regexp.MustCompile(`(?is)<div[^>]*class="[^"]*\bseed-share-card\b[^"]*"[^>]*>`)
	reCardURL        = regexp.MustCompile(`(?is)href="(https?://[^"]+)"`)
	rePanURL         = regexp.MustCompile(`https?://pan\.baidu\.com/s/[A-Za-z0-9_-]+(?:\?[^\s"<]*?\bpwd=[A-Za-z0-9]{4})?`)
	reCardNote       = regexp.MustCompile(`(?is)class="[^"]*seed-share-card__note[^"]*"[^>]*>(.*?)</`)
	rePwd            = regexp.MustCompile(`(?i)(?:提取码|密码|pwd)\s*[:：=]?\s*([A-Za-z0-9]{4})`)
	reTagStrip       = regexp.MustCompile(`(?is)<[^>]+>`)
	reSecretKey      = regexp.MustCompile(`(?i)(?:密钥|secret\s*key)[^A-Za-z0-9]{0,20}([A-Za-z0-9_-]{12,64})`)
	reErrBlock       = regexp.MustCompile(`(?is)class="[^"]*(?:js-share-error|seed-alert--error)[^"]*"[^>]*>(.*?)</`)
	reOkBlock        = regexp.MustCompile(`(?is)class="[^"]*(?:seed-shares__success|seed-alert--success)[^"]*"[^>]*>(.*?)</`)
)

func ParseShareCardsHTML(pageHTML string) []ShareCard {
	var cards []ShareCard
	seen := map[string]bool{}

	locs := reShareCardStart.FindAllStringIndex(pageHTML, -1)
	for i, loc := range locs {
		end := len(pageHTML)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		if i+1 == len(locs) {
			if idx := strings.Index(strings.ToLower(pageHTML[loc[1]:]), "</body>"); idx >= 0 {
				end = loc[1] + idx
			}
		}
		block := pageHTML[loc[1]:end]
		u := ""
		if pm := rePanURL.FindString(block); pm != "" {
			u = html.UnescapeString(pm)
		} else if um := reCardURL.FindStringSubmatch(block); len(um) > 1 {
			u = html.UnescapeString(um[1])
		}
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		note := ""
		if nm := reCardNote.FindStringSubmatch(block); len(nm) > 1 {
			note = strings.TrimSpace(html.UnescapeString(reTagStrip.ReplaceAllString(nm[1], " ")))
		}
		pwd := extractPwd(u + " " + note)
		cards = append(cards, ShareCard{URL: u, Note: note, Pwd: pwd})
	}
	if len(cards) > 0 {
		return cards
	}
	// Fallback: scan bare pan.baidu.com/s/... URLs in page HTML.
	for _, u := range rePanURL.FindAllString(pageHTML, -1) {
		u = html.UnescapeString(u)
		if seen[u] {
			continue
		}
		seen[u] = true
		cards = append(cards, ShareCard{URL: u, Pwd: extractPwd(u)})
	}
	return cards
}

func extractPwd(text string) string {
	if m := rePwd.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	return ""
}

func extractSecretKey(body string) string {
	plain := html.UnescapeString(reTagStrip.ReplaceAllString(body, " "))
	if m := reSecretKey.FindStringSubmatch(plain); len(m) > 1 {
		return m[1]
	}
	return ""
}

func classifySubmitResponse(endpoint string, status int, body string) SubmitResult {
	return classifySubmitResponseFull(endpoint, status, body, "")
}
func classifySubmitResponseFull(endpoint string, status int, body string, finalPath string) SubmitResult {
	res := SubmitResult{Endpoint: endpoint, Status: status, FinalPath: finalPath}
	if m := reErrBlock.FindStringSubmatch(body); len(m) > 1 {
		res.Message = strings.TrimSpace(html.UnescapeString(reTagStrip.ReplaceAllString(m[1], " ")))
		return res
	}
	if m := reOkBlock.FindStringSubmatch(body); len(m) > 1 {
		res.Success = true
		res.Pending = true
		res.Message = strings.TrimSpace(html.UnescapeString(reTagStrip.ReplaceAllString(m[1], " ")))
		return res
	}
	// Redirected away from submission path (e.g. to login) without explicit
	// success block: do not claim success.
	if finalPath != "" {
		if eu, err := url.Parse(endpoint); err == nil && eu.Path != "" && finalPath != eu.Path {
			res.Message = fmt.Sprintf("redirected to %s (HTTP %d)", finalPath, status)
			return res
		}
	}
	ok := status >= 200 && status < 400
	res.Success = ok
	res.Pending = ok && (strings.Contains(body, "审核") || strings.Contains(body, "pending"))
	res.Message = fmt.Sprintf("HTTP %d", status)
	if res.Pending {
		res.Message = "已提交，等待管理员审核"
	}
	return res
}
