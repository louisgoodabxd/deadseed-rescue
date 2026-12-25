package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"deadseed-rescue/internal/baidu"
	"deadseed-rescue/internal/qbittorrent"
	"deadseed-rescue/internal/saveanna"
	"deadseed-rescue/internal/scanner"
	"deadseed-rescue/internal/torrent"
)

type persistedUIConfig struct {
	ManifestPath string `json:"manifest,omitempty"`
	DataRoot     string `json:"data_root,omitempty"`
	SaveDir      string `json:"save_dir,omitempty"`
	Delay        string `json:"delay,omitempty"`
	Limit        *int   `json:"limit,omitempty"`
	QBURL        string `json:"qb_url,omitempty"`
	SiteURL      string `json:"site_url,omitempty"`
}

func loadPersistedUIConfig(path string) (persistedUIConfig, error) {
	if path == "" {
		return persistedUIConfig{}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return persistedUIConfig{}, nil
		}
		return persistedUIConfig{}, err
	}
	var pc persistedUIConfig
	if err := json.Unmarshal(b, &pc); err != nil {
		return persistedUIConfig{}, err
	}
	return pc, nil
}

func savePersistedUIConfig(path string, pc persistedUIConfig) error {
	if path == "" {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(pc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func isLoopbackAddr(addr string) bool {
	if addr == "" {
		return true
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func validateQBURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "http://127.0.0.1:8080", nil
	}
	if strings.ContainsRune(s, '\x00') || strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("invalid qBittorrent URL characters")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("qBittorrent URL 必须是 http:// 或 https:// 地址（不含内嵌密码）")
	}
	return strings.TrimRight(s, "/"), nil
}

func validateManifestPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("清单路径不能为空")
	}
	if strings.ContainsRune(s, '\x00') || strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("清单路径包含非法字符")
	}
	if !strings.HasSuffix(strings.ToLower(s), ".json") {
		return "", fmt.Errorf("清单文件必须以 .json 结尾")
	}
	if !filepath.IsAbs(s) {
		for _, seg := range strings.Split(strings.ReplaceAll(s, "\\", "/"), "/") {
			if seg == ".." {
				return "", fmt.Errorf("相对清单路径不能包含 '..'")
			}
		}
	}
	return filepath.Clean(s), nil
}

func validateDataRoot(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsRune(s, '\x00') || strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("数据目录包含非法字符")
	}
	clean := filepath.Clean(s)
	fi, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("数据目录不存在: %s", clean)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("数据目录不是文件夹: %s", clean)
	}
	return clean, nil
}

func saveCookieSecure(cookieFile, rawCookie, bdussIn, stokenIn, testBaseURL string) (baiduStatusSnapshot, error) {
	if strings.TrimSpace(cookieFile) == "" {
		return baiduStatusSnapshot{}, fmt.Errorf("服务端未配置 cookie_file 路径")
	}
	var bduss, stoken string
	if strings.TrimSpace(rawCookie) != "" {
		bduss, stoken = baidu.ParseCookieText(rawCookie)
	} else {
		bduss = strings.TrimSpace(bdussIn)
		stoken = strings.TrimSpace(stokenIn)
	}
	if bduss == "" {
		return baiduStatusSnapshot{}, fmt.Errorf("未识别到 BDUSS，请粘贴包含 BDUSS=... 的 Cookie 或单独填写 BDUSS")
	}
	if strings.ContainsAny(bduss, "\r\n;\x00") || strings.ContainsAny(stoken, "\r\n;\x00") {
		return baiduStatusSnapshot{}, fmt.Errorf("BDUSS 或 STOKEN 包含非法字符")
	}
	c := baidu.New(bduss, stoken)
	if testBaseURL != "" {
		c.SetBaseURLForTest(testBaseURL)
	}
	acc, err := c.VerifyAccount()
	if err != nil {
		return baiduStatusSnapshot{}, fmt.Errorf("百度 Cookie 校验失败（未覆盖原文件）: %v", err)
	}
	snap := baiduStatusSnapshot{
		Configured: true,
		UK:         acc.UK,
		Uname:      acc.Uname,
		HasSToken:  stoken != "",
		CheckedAt:  time.Now().Unix(),
	}
	if q, qerr := c.GetQuota(); qerr == nil {
		snap.QuotaTotal = q.Total
		snap.QuotaUsed = q.Used
		snap.QuotaFree = q.Free
	} else {
		snap.Error = qerr.Error()
	}

	line := "BDUSS=" + bduss
	if stoken != "" {
		line += "; STOKEN=" + stoken
	}
	line += "\n"

	dir := filepath.Dir(cookieFile)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return baiduStatusSnapshot{}, err
		}
	}
	tmp, err := os.CreateTemp(dir, ".baidu_cookie_*.tmp")
	if err != nil {
		return baiduStatusSnapshot{}, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(line); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return baiduStatusSnapshot{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return baiduStatusSnapshot{}, err
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, cookieFile); err != nil {
		_ = os.Remove(tmpPath)
		return baiduStatusSnapshot{}, err
	}
	_ = os.Chmod(cookieFile, 0o600)
	return snap, nil
}

type dataRootSample struct {
	Checked      int    `json:"checked"`
	Found        int    `json:"found"`
	Missing      int    `json:"missing"`
	FirstMissing string `json:"first_missing,omitempty"`
}

func sampleDataRoot(manifestPath, dataRoot string, maxSample int) dataRootSample {
	if manifestPath == "" {
		return dataRootSample{}
	}
	if maxSample <= 0 || maxSample > 20 {
		maxSample = 10
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return dataRootSample{}
	}
	type minCand struct {
		SavePath string `json:"save_path"`
		File     string `json:"file"`
	}
	var cands []minCand
	var wrapped struct {
		Candidates []minCand `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Candidates != nil {
		cands = wrapped.Candidates
	} else if err := json.Unmarshal(raw, &cands); err != nil || len(cands) == 0 {
		return dataRootSample{}
	}
	var out dataRootSample
	for _, c := range cands {
		if out.Checked >= maxSample {
			break
		}
		root := c.SavePath
		if dataRoot != "" {
			root = dataRoot
		}
		out.Checked++
		p, err := safeJoin(root, c.File)
		if err != nil {
			out.Missing++
			if out.FirstMissing == "" {
				out.FirstMissing = root + "/" + c.File
			}
			continue
		}
		if _, err := os.Stat(p); err == nil {
			out.Found++
		} else {
			out.Missing++
			if out.FirstMissing == "" {
				out.FirstMissing = p
			}
		}
	}
	return out
}

type qbScanStatus struct {
	Running      bool                 `json:"running"`
	StartedAt    int64                `json:"started_at,omitempty"`
	FinishedAt   int64                `json:"finished_at,omitempty"`
	ManifestPath string               `json:"manifest_path,omitempty"`
	Count        int                  `json:"count,omitempty"`
	Summary      *scanner.ScanSummary `json:"summary,omitempty"`
	Error        string               `json:"error,omitempty"`
}

type qbScanJob struct {
	mu     sync.Mutex
	status qbScanStatus
}

func (j *qbScanJob) snapshot() qbScanStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	cp := j.status
	if j.status.Summary != nil {
		s := *j.status.Summary
		cp.Summary = &s
	}
	return cp
}

func (j *qbScanJob) start(qbURL, qbUser, qbPass, manifestPath string, opts scanner.ScanOptions, onDone func()) error {
	j.mu.Lock()
	if j.status.Running {
		j.mu.Unlock()
		return fmt.Errorf("qBittorrent 扫描正在进行中")
	}
	j.status = qbScanStatus{
		Running:      true,
		StartedAt:    time.Now().Unix(),
		ManifestPath: manifestPath,
	}
	j.mu.Unlock()

	go func() {
		defer func() {
			if onDone != nil {
				onDone()
			}
		}()
		qb := qbittorrent.New(qbURL, qbUser, qbPass)
		if err := qb.Login(); err != nil {
			j.mu.Lock()
			j.status.Running = false
			j.status.FinishedAt = time.Now().Unix()
			j.status.Error = err.Error()
			j.mu.Unlock()
			return
		}
		summary, cands, err := scanner.ScanQBittorrent(qb, opts)
		if err != nil {
			j.mu.Lock()
			j.status.Running = false
			j.status.FinishedAt = time.Now().Unix()
			j.status.Error = err.Error()
			j.mu.Unlock()
			return
		}
		if err := scanner.WriteManifest(manifestPath, summary, cands); err != nil {
			j.mu.Lock()
			j.status.Running = false
			j.status.FinishedAt = time.Now().Unix()
			j.status.Error = err.Error()
			j.mu.Unlock()
			return
		}
		s := summary
		j.mu.Lock()
		j.status.Running = false
		j.status.FinishedAt = time.Now().Unix()
		j.status.Count = len(cands)
		j.status.Summary = &s
		j.mu.Unlock()
	}()
	return nil
}

type webUIRuntime struct {
	mu      sync.RWMutex
	cfg     webUIConfig
	mc      *manifestCache
	pm      *probeManager
	seed    *seedManager
	bc      *baiduStatusCache
	scan    *qbScanJob
	browser *browserLoginManager
}

func (rt *webUIRuntime) getConfig() webUIConfig {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.cfg
}

func (rt *webUIRuntime) updateConfig(fn func(*webUIConfig)) webUIConfig {
	rt.mu.Lock()
	fn(&rt.cfg)
	cp := rt.cfg
	rt.mu.Unlock()
	rt.pm.setConfig(cp)
	if rt.seed != nil {
		rt.seed.setConfig(cp)
	}
	return cp
}

func (rt *webUIRuntime) persist(cfg webUIConfig) error {
	if cfg.ConfigFile == "" {
		return nil
	}
	lim := cfg.DefaultLimit
	return savePersistedUIConfig(cfg.ConfigFile, persistedUIConfig{
		ManifestPath: cfg.ManifestPath,
		DataRoot:     cfg.DataRoot,
		SaveDir:      cfg.SaveDir,
		Delay:        cfg.DefaultDelay,
		Limit:        &lim,
		QBURL:        cfg.QBURL,
		SiteURL:      cfg.SiteURL,
	})
}

func registerSetupRoutes(mux *http.ServeMux, rt *webUIRuntime, checkPost func(http.ResponseWriter, *http.Request) bool) {
	if rt.browser == nil {
		rt.browser = newBrowserLoginManager()
	}
	registerBrowserLoginRoutes(mux, rt, rt.browser, checkPost)
	mux.HandleFunc("/api/setup/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
			return
		}
		cfg := rt.getConfig()
		force := r.URL.Query().Get("refresh") == "1"
		bSnap := rt.bc.get(cfg.CookieFile, force)
		cookieOK := bSnap.Configured && bSnap.UK > 0

		ms, merr := rt.mc.get(cfg.ManifestPath)
		manifestExists := false
		if cfg.ManifestPath != "" {
			if fi, err := os.Stat(cfg.ManifestPath); err == nil && !fi.IsDir() {
				manifestExists = true
			}
		}
		manifestOK := manifestExists && merr == nil && ms.Total > 0

		var sample dataRootSample
		if manifestOK {
			sample = sampleDataRoot(cfg.ManifestPath, cfg.DataRoot, 10)
		}
		pathsOK := manifestOK && (sample.Checked == 0 || sample.Found > 0)
		enoughSpace := true
		if bSnap.QuotaFree > 0 && ms.TotalBytes > 0 {
			enoughSpace = bSnap.QuotaFree >= ms.TotalBytes
		}

		completed := 0
		nextStep := 1
		if cookieOK {
			completed++
		}
		if manifestOK {
			completed++
		}
		if pathsOK {
			completed++
		}
		if !cookieOK {
			nextStep = 1
		} else if !manifestOK {
			nextStep = 2
		} else if !pathsOK {
			nextStep = 3
		} else {
			nextStep = 5
		}

		siteURL := cfg.SiteURL
		if siteURL == "" && len(cfg.AllowedSites) > 0 {
			siteURL = strings.TrimSpace(cfg.AllowedSites[0])
		}
		qbURL := cfg.QBURL
		if qbURL == "" {
			qbURL = "http://127.0.0.1:8080"
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"complete":        cookieOK && manifestOK && pathsOK,
			"completed_steps": completed,
			"required_steps":  3,
			"next_step":       nextStep,
			"loopback_only":   isLoopbackAddr(cfg.Addr),
			"cookie": map[string]any{
				"ok":          cookieOK,
				"file":        cfg.CookieFile,
				"configured":  bSnap.Configured,
				"uk":          bSnap.UK,
				"uname":       bSnap.Uname,
				"stoken":      bSnap.HasSToken,
				"quota_total": bSnap.QuotaTotal,
				"quota_used":  bSnap.QuotaUsed,
				"quota_free":  bSnap.QuotaFree,
				"error":       bSnap.Error,
			},
			"manifest": map[string]any{
				"ok":             manifestOK,
				"exists":         manifestExists,
				"path":           cfg.ManifestPath,
				"total":          ms.Total,
				"total_bytes":    ms.TotalBytes,
				"total_torrents": ms.TotalHashes,
				"error": func() string {
					if merr != nil {
						return merr.Error()
					}
					return ""
				}(),
				"scan": rt.scan.snapshot(),
			},
			"paths": map[string]any{
				"ok":           pathsOK,
				"data_root":    cfg.DataRoot,
				"save_dir":     cfg.SaveDir,
				"delay":        cfg.DefaultDelay,
				"limit":        cfg.DefaultLimit,
				"qb_url":       qbURL,
				"enough_space": enoughSpace,
				"sample":       sample,
			},
			"saveanna": map[string]any{
				"site_url":        siteURL,
				"default_pan_dir": saveanna.DefaultPanDir,
			},
		})
	})

	mux.HandleFunc("/api/setup/cookie", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			Cookie string `json:"cookie"`
			BDUSS  string `json:"bduss"`
			STOKEN string `json:"stoken"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cfg := rt.getConfig()
		snap, err := saveCookieSecure(cfg.CookieFile, req.Cookie, req.BDUSS, req.STOKEN, cfg.baiduBaseURLForTest)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		rt.bc.set(snap)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"uk":          snap.UK,
			"uname":       snap.Uname,
			"stoken":      snap.HasSToken,
			"quota_total": snap.QuotaTotal,
			"quota_used":  snap.QuotaUsed,
			"quota_free":  snap.QuotaFree,
			"file":        cfg.CookieFile,
		})
	})

	mux.HandleFunc("/api/setup/qb-test", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			QBURL  string `json:"qb_url"`
			QBUser string `json:"qb_user"`
			QBPass string `json:"qb_pass"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		qbURL, err := validateQBURL(req.QBURL)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		qb := qbittorrent.New(qbURL, req.QBUser, req.QBPass)
		if err := qb.Login(); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		ver, err := qb.Version()
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "qb_url": qbURL, "version": ver})
	})

	mux.HandleFunc("/api/setup/scan", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			QBURL                  string `json:"qb_url"`
			QBUser                 string `json:"qb_user"`
			QBPass                 string `json:"qb_pass"`
			ManifestPath           string `json:"manifest"`
			Workers                int    `json:"workers"`
			MinSize                int64  `json:"min_size"`
			MaxSize                int64  `json:"max_size"`
			Hashes                 string `json:"hashes"`
			AllowMissingFirstPiece bool   `json:"allow_missing_first_piece"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		qbURL, err := validateQBURL(req.QBURL)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cfg := rt.getConfig()
		mPath := cfg.ManifestPath
		if strings.TrimSpace(req.ManifestPath) != "" {
			mPath, err = validateManifestPath(req.ManifestPath)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if mPath == "" {
			mPath = "candidates.json"
		}
		workers := req.Workers
		if workers <= 0 {
			workers = 8
		}
		if workers > 32 {
			workers = 32
		}
		minSize := req.MinSize
		if minSize < 0 {
			minSize = torrent.SliceBytes
		}
		var only []string
		for _, h := range strings.Split(req.Hashes, ",") {
			if t := strings.TrimSpace(h); t != "" {
				only = append(only, t)
			}
		}
		opts := scanner.ScanOptions{
			Workers:           workers,
			MinSize:           minSize,
			MaxSize:           req.MaxSize,
			RequireFirstPiece: !req.AllowMissingFirstPiece,
			OnlyHashes:        only,
		}
		updated := rt.updateConfig(func(c *webUIConfig) {
			c.QBURL = qbURL
			c.ManifestPath = mPath
		})
		_ = rt.persist(updated)
		if err := rt.scan.start(qbURL, req.QBUser, req.QBPass, mPath, opts, func() {
			rt.mc.invalidate()
		}); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scan": rt.scan.snapshot()})
	})

	mux.HandleFunc("/api/setup/config", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			ManifestPath *string `json:"manifest"`
			DataRoot     *string `json:"data_root"`
			SaveDir      *string `json:"save_dir"`
			Delay        *string `json:"delay"`
			Limit        *int    `json:"limit"`
			QBURL        *string `json:"qb_url"`
			SiteURL      *string `json:"site_url"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cur := rt.getConfig()
		next := cur

		if req.ManifestPath != nil {
			mp, err := validateManifestPath(*req.ManifestPath)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			next.ManifestPath = mp
		}
		if req.DataRoot != nil {
			dr, err := validateDataRoot(*req.DataRoot)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			next.DataRoot = dr
		}
		if req.SaveDir != nil {
			sd, err := validateSaveDir(*req.SaveDir)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			next.SaveDir = sd
		}
		if req.Delay != nil {
			d, err := time.ParseDuration(strings.TrimSpace(*req.Delay))
			if err != nil || d < 100*time.Millisecond || d > 60*time.Second {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "delay 需在 100ms 到 60s 之间（如 800ms）"})
				return
			}
			next.DefaultDelay = d.String()
		}
		if req.Limit != nil {
			if *req.Limit < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit 必须 >= 0"})
				return
			}
			next.DefaultLimit = *req.Limit
		}
		if req.QBURL != nil {
			qu, err := validateQBURL(*req.QBURL)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			next.QBURL = qu
		}
		if req.SiteURL != nil && strings.TrimSpace(*req.SiteURL) != "" {
			su, err := validateAllowedSite(*req.SiteURL, cur.AllowedSites)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			next.SiteURL = su
		}

		updated := rt.updateConfig(func(c *webUIConfig) {
			*c = next
		})
		rt.mc.invalidate()
		if err := rt.persist(updated); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存配置失败: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"config": map[string]any{
				"manifest":  updated.ManifestPath,
				"data_root": updated.DataRoot,
				"save_dir":  updated.SaveDir,
				"delay":     updated.DefaultDelay,
				"limit":     updated.DefaultLimit,
				"qb_url":    updated.QBURL,
				"site_url":  updated.SiteURL,
			},
		})
	})
}
