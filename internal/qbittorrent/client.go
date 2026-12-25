// Package qbittorrent: minimal qBittorrent WebUI API v2 client (stdlib only).
package qbittorrent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

type QBittorrentError struct{ Msg string }

func (e *QBittorrentError) Error() string { return e.Msg }
func qerr(format string, a ...any) error  { return &QBittorrentError{Msg: fmt.Sprintf(format, a...)} }

type TorrentInfo struct {
	Hash     string  `json:"hash"`
	Name     string  `json:"name"`
	SavePath string  `json:"save_path"`
	Progress float64 `json:"progress"`
	NumSeeds int     `json:"num_seeds"`
	Size     int64   `json:"size"`
	State    string  `json:"state"`
}

type TorrentFileInfo struct {
	Name       string  `json:"name"`
	Size       int64   `json:"size"`
	Progress   float64 `json:"progress"`
	PieceRange []int   `json:"piece_range"`
	Priority   int     `json:"priority"`
}

type Client struct {
	mu       sync.Mutex
	BaseURL  string
	Username string
	Password string
	Timeout  time.Duration
	http     *http.Client
	loggedIn bool
}

func New(baseURL, username, password string) *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Username: username, Password: password, Timeout: 30 * time.Second, http: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}
func NewWithHTTP(baseURL, username, password string, hc *http.Client, timeout time.Duration) *Client {
	c := New(baseURL, username, password)
	if hc != nil {
		c.http = hc
	}
	if timeout > 0 {
		c.Timeout = timeout
	}
	return c
}
func (c *Client) HTTPClient() *http.Client { return c.http }

func (c *Client) setLoggedIn(v bool) { c.mu.Lock(); c.loggedIn = v; c.mu.Unlock() }
func (c *Client) Login() error {
	if c.Username == "" && c.Password == "" {
		c.setLoggedIn(true)
		return nil
	}
	status, text, err := c.postFormWithStatus("/api/v2/auth/login", url.Values{"username": {c.Username}, "password": {c.Password}}, false)
	if err != nil {
		return qerr("failed to connect to qBittorrent at %s: %v", c.BaseURL, err)
	}
	trimmed := strings.TrimSpace(text)
	// qBittorrent >= v5.2 returns HTTP 204 No Content (empty body) with QBT_SID_<port> cookie;
	// older versions return HTTP 200 with "Ok.".
	if status == http.StatusNoContent || (status == http.StatusOK && (trimmed == "Ok." || trimmed == "Ok")) {
		c.setLoggedIn(true)
		return nil
	}
	return qerr("qBittorrent login rejected (HTTP %d): %q", status, text)
}
func (c *Client) ensureLogin() error {
	c.mu.Lock()
	logged := c.loggedIn
	c.mu.Unlock()
	if logged {
		return nil
	}
	return c.Login()
}
func (c *Client) client() *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.http == nil {
		jar, _ := cookiejar.New(nil)
		c.http = &http.Client{Jar: jar, Timeout: c.Timeout}
	}
	if c.Timeout > 0 && c.http.Timeout == 0 {
		cp := *c.http
		cp.Timeout = c.Timeout
		return &cp
	}
	return c.http
}
func (c *Client) do(req *http.Request) (string, error) {
	_, text, err := c.doWithStatus(req)
	return text, err
}
func (c *Client) doWithStatus(req *http.Request) (int, string, error) {
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, "", err
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, "", qerr("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp.StatusCode, string(b), nil
}
func (c *Client) getRaw(path string) (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Referer", c.BaseURL)
	return c.do(req)
}
func (c *Client) postForm(path string, form url.Values, ensure bool) (string, error) {
	_, text, err := c.postFormWithStatus(path, form, ensure)
	return text, err
}
func (c *Client) postFormWithStatus(path string, form url.Values, ensure bool) (int, string, error) {
	if ensure {
		if err := c.ensureLogin(); err != nil {
			return 0, "", err
		}
	}
	req, err := http.NewRequest(http.MethodPost, c.BaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", c.BaseURL)
	return c.doWithStatus(req)
}
func (c *Client) getJSON(path string, out any) error {
	text, err := c.getRaw(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return qerr("decode %s: %v", path, err)
	}
	return nil
}
func (c *Client) Version() (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+"/api/v2/app/version", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Referer", c.BaseURL)
	text, err := c.do(req)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(text), nil
}
func (c *Client) ListTorrents(hashes []string) ([]TorrentInfo, error) {
	path := "/api/v2/torrents/info"
	if len(hashes) > 0 {
		path += "?" + url.Values{"hashes": {strings.Join(hashes, "|")}}.Encode()
	}
	text, err := c.getRaw(path)
	if err != nil {
		return nil, err
	}
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return nil, qerr("unexpected torrents/info response")
	}
	out := []TorrentInfo{}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, err
	}
	return out, nil
}
func (c *Client) ListFiles(hash string) ([]TorrentFileInfo, error) {
	text, err := c.getRaw("/api/v2/torrents/files?hash=" + url.QueryEscape(hash))
	if err != nil {
		return nil, err
	}
	var out []TorrentFileInfo
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, qerr("unexpected torrents/files response for %s", hash)
	}
	return out, nil
}
func (c *Client) PieceStates(hash string) ([]int, error) {
	var out []int
	if err := c.getJSON("/api/v2/torrents/pieceStates?hash="+url.QueryEscape(hash), &out); err != nil {
		return nil, err
	}
	return out, nil
}
func (c *Client) Recheck(hash string) error {
	_, err := c.postForm("/api/v2/torrents/recheck", url.Values{"hashes": {hash}}, true)
	return err
}
func (c *Client) Resume(hash string) error {
	_, err := c.postForm("/api/v2/torrents/start", url.Values{"hashes": {hash}}, true)
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "HTTP 404") || strings.Contains(err.Error(), "HTTP 405") {
		_, err2 := c.postForm("/api/v2/torrents/resume", url.Values{"hashes": {hash}}, true)
		return err2
	}
	return err
}
