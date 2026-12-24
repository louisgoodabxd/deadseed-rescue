package site

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Config struct {
	Name          string       `json:"name"`
	BaseURL       string       `json:"base_url"`
	RegisterURL   string       `json:"register_url"`
	LoginURL      string       `json:"login_url"`
	TokenJSONPath string       `json:"token_json_path"`
	AuthHeader    string       `json:"auth_header"`
	AuthPrefix    string       `json:"auth_prefix"`
	SubmitURL     string       `json:"submit_url"`
	LinkField     string       `json:"link_field"`
	PwdField      string       `json:"pwd_field"`
	ManifestField string       `json:"manifest_field"`
	JSDir         string       `json:"js_dir"`
	PanDir        string       `json:"pan_dir"`
	HTTPClient    *http.Client `json:"-"`
}

func DefaultConfig() Config {
	return Config{Name: "custom", TokenJSONPath: "data.token", AuthHeader: "Authorization", AuthPrefix: "Bearer ", LinkField: "link", PwdField: "pwd", ManifestField: "manifest", PanDir: "/deadseed_rescue"}
}
func (c *Config) applyDefaults() {
	d := DefaultConfig()
	if c.TokenJSONPath == "" {
		c.TokenJSONPath = d.TokenJSONPath
	}
	if c.AuthHeader == "" {
		c.AuthHeader = d.AuthHeader
	}
	if c.AuthPrefix == "" && !c.authPrefixSet() {
		c.AuthPrefix = d.AuthPrefix
	}
	// AuthPrefix default: only if zero and header defaulted? Keep Bearer unless explicitly empty via load? Use Bearer when empty.
	if c.AuthPrefix == "" {
		c.AuthPrefix = d.AuthPrefix
	}
	if c.LinkField == "" {
		c.LinkField = d.LinkField
	}
	if c.PwdField == "" {
		c.PwdField = d.PwdField
	}
	if c.ManifestField == "" {
		c.ManifestField = d.ManifestField
	}
	if c.PanDir == "" {
		c.PanDir = d.PanDir
	}
	if c.Name == "" {
		c.Name = d.Name
	}
}
func (c *Config) authPrefixSet() bool { return false }
func (c *Config) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}
func (c *Config) resolveURL(u string) string {
	if u == "" || strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	if c.BaseURL == "" {
		return u
	}
	return strings.TrimRight(c.BaseURL, "/") + "/" + strings.TrimLeft(u, "/")
}

func LoadConfig(p string) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(p)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	cfg.applyDefaults()
	return cfg, nil
}
func SaveConfig(p string, cfg Config) error {
	cfg.applyDefaults()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(p); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0755)
	}
	return os.WriteFile(p, data, 0644)
}

func extractToken(raw map[string]any, dotted string) (string, error) {
	if dotted == "" {
		dotted = "token"
	}
	var cur any = raw
	for _, part := range strings.Split(dotted, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", fmt.Errorf("token path %q: not an object at %q", dotted, part)
		}
		cur, ok = m[part]
		if !ok {
			return "", fmt.Errorf("token path %q: missing %q", dotted, part)
		}
	}
	s, ok := cur.(string)
	if !ok || s == "" {
		return "", fmt.Errorf("token path %q: empty or non-string token", dotted)
	}
	return s, nil
}

func postJSON(cfg Config, url string, payload any, token string) (map[string]any, error) {
	cfg.applyDefaults()
	u := cfg.resolveURL(url)
	if u == "" {
		return nil, fmt.Errorf("site %q: empty URL", cfg.Name)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(cfg.AuthHeader, cfg.AuthPrefix+token)
	}
	resp, err := cfg.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode response (%s): %w", resp.Status, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return raw, fmt.Errorf("POST %s: %s", u, resp.Status)
	}
	return raw, nil
}

func authCall(cfg Config, url string, payload map[string]any) (string, map[string]any, error) {
	raw, err := postJSON(cfg, url, payload, "")
	if err != nil {
		return "", raw, err
	}
	tok, err := extractToken(raw, cfg.TokenJSONPath)
	return tok, raw, err
}
func Register(cfg Config, payload map[string]any) (string, map[string]any, error) {
	return authCall(cfg, cfg.RegisterURL, payload)
}
func Login(cfg Config, payload map[string]any) (string, map[string]any, error) {
	return authCall(cfg, cfg.LoginURL, payload)
}

func SubmitShareLink(cfg Config, token, link, pwd string, manifest any) (map[string]any, error) {
	cfg.applyDefaults()
	payload := map[string]any{cfg.LinkField: link}
	if pwd != "" {
		payload[cfg.PwdField] = pwd
	}
	if manifest != nil {
		payload[cfg.ManifestField] = manifest
	}
	return postJSON(cfg, cfg.SubmitURL, payload, token)
}

type AssetReport struct {
	JSDir            string   `json:"js_dir"`
	JSExists         bool     `json:"js_exists"`
	JSFiles          []string `json:"js_files"`
	PanDir           string   `json:"pan_dir"`
	PanDirNormalized string   `json:"pan_dir_normalized"`
	PanDirValid      bool     `json:"pan_dir_valid"`
	Errors           []string `json:"errors,omitempty"`
}

func NormalizePanDir(p string) string {
	if p == "" {
		return "/"
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = path.Clean(p)
	return p
}
func LocateAssets(cfg Config) AssetReport {
	cfg.applyDefaults()
	r := AssetReport{JSDir: cfg.JSDir, PanDir: cfg.PanDir, PanDirNormalized: NormalizePanDir(cfg.PanDir)}
	r.PanDirValid = strings.HasPrefix(r.PanDirNormalized, "/") && r.PanDirNormalized != "../.." && !strings.Contains(r.PanDirNormalized, "..")
	if !r.PanDirValid {
		r.Errors = append(r.Errors, "invalid pan_dir")
	}
	if cfg.JSDir == "" {
		r.Errors = append(r.Errors, "js_dir empty")
		return r
	}
	// Support file:// URLs
	jsDir := cfg.JSDir
	if strings.HasPrefix(jsDir, "file://") {
		jsDir = strings.TrimPrefix(jsDir, "file://")
	}
	if strings.HasPrefix(jsDir, "http://") || strings.HasPrefix(jsDir, "https://") {
		// Remote: cannot list locally; mark existence unknown via HEAD-ish GET? Keep offline-friendly: not checked.
		r.Errors = append(r.Errors, "js_dir is remote URL; local listing skipped")
		return r
	}
	entries, err := os.ReadDir(jsDir)
	if err != nil {
		r.Errors = append(r.Errors, fmt.Sprintf("js_dir: %v", err))
		return r
	}
	r.JSExists = true
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".js") {
			r.JSFiles = append(r.JSFiles, e.Name())
		}
	}
	sort.Strings(r.JSFiles)
	return r
}
