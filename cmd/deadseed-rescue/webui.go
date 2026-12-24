package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"deadseed-rescue/internal/baidu"
	"deadseed-rescue/internal/saveanna"
	"deadseed-rescue/internal/share"
)

type webUIConfig struct {
	Addr         string
	AllowedSites []string
	CookieFile   string
	ManifestPath string
	DataRoot     string
	SaveDir      string
	StatePath    string
	PIDFile      string
	LogFile      string
	ShareDir     string
	DefaultDelay string
	DefaultLimit int
	ExePath      string
}

type manifestCache struct {
	mu          sync.Mutex
	path        string
	modTime     time.Time
	size        int64
	total       int
	totalBytes  int64
	totalHashes int
}

type manifestSummary struct {
	Total       int
	TotalBytes  int64
	TotalHashes int
}

func (mc *manifestCache) get(path string) (manifestSummary, error) {
	if path == "" {
		return manifestSummary{}, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return manifestSummary{}, err
	}
	mc.mu.Lock()
	if mc.path == path && mc.size == fi.Size() && mc.modTime.Equal(fi.ModTime()) {
		s := manifestSummary{Total: mc.total, TotalBytes: mc.totalBytes, TotalHashes: mc.totalHashes}
		mc.mu.Unlock()
		return s, nil
	}
	mc.mu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return manifestSummary{}, err
	}
	type minCand struct {
		InfoHash string `json:"info_hash"`
		Size     int64  `json:"size"`
	}
	var cands []minCand
	var wrapped struct {
		Candidates []minCand `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Candidates != nil {
		cands = wrapped.Candidates
	} else if err := json.Unmarshal(raw, &cands); err != nil {
		return manifestSummary{}, err
	}
	hashes := make(map[string]struct{}, len(cands)/4+1)
	var totalBytes int64
	for _, c := range cands {
		totalBytes += c.Size
		if c.InfoHash != "" {
			hashes[c.InfoHash] = struct{}{}
		}
	}
	s := manifestSummary{Total: len(cands), TotalBytes: totalBytes, TotalHashes: len(hashes)}
	mc.mu.Lock()
	mc.path = path
	mc.size = fi.Size()
	mc.modTime = fi.ModTime()
	mc.total = s.Total
	mc.totalBytes = s.TotalBytes
	mc.totalHashes = s.TotalHashes
	mc.mu.Unlock()
	return s, nil
}

type probeProcessInfo struct {
	Running    bool   `json:"running"`
	PID        int    `json:"pid,omitempty"`
	External   bool   `json:"external,omitempty"`
	StartedAt  int64  `json:"started_at,omitempty"`
	ElapsedSec int64  `json:"elapsed_sec,omitempty"`
	LastError  string `json:"last_error,omitempty"`
}

type probeManager struct {
	cfg       webUIConfig
	mu        sync.Mutex
	managedID int
	startedAt time.Time
	lastError string
}

func (pm *probeManager) readPIDFile() int {
	if pm.cfg.PIDFile == "" {
		return 0
	}
	b, err := os.ReadFile(pm.cfg.PIDFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func (pm *probeManager) writePIDFile(pid int) error {
	if pm.cfg.PIDFile == "" {
		return nil
	}
	if dir := filepath.Dir(pm.cfg.PIDFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(pm.cfg.PIDFile, []byte(strconv.Itoa(pid)+"\n"), 0o644)
}

func (pm *probeManager) removePIDFileIfMatches(pid int) {
	if pm.cfg.PIDFile == "" {
		return
	}
	if cur := pm.readPIDFile(); cur == pid {
		_ = os.Remove(pm.cfg.PIDFile)
	}
}

func (pm *probeManager) infoLocked() probeProcessInfo {
	if pm.managedID > 0 && isDeadseedProcess(pm.managedID) {
		st := pm.startedAt
		if st.IsZero() {
			st = processStartTime(pm.managedID)
		}
		var el int64
		var stUnix int64
		if !st.IsZero() {
			stUnix = st.Unix()
			el = int64(time.Since(st).Seconds())
			if el < 0 {
				el = 0
			}
		}
		return probeProcessInfo{Running: true, PID: pm.managedID, External: false, StartedAt: stUnix, ElapsedSec: el, LastError: pm.lastError}
	}
	if pm.managedID > 0 {
		pm.managedID = 0
		pm.startedAt = time.Time{}
	}
	if pid := pm.readPIDFile(); pid > 0 {
		if isDeadseedProcess(pid) {
			st := processStartTime(pid)
			var el int64
			var stUnix int64
			if !st.IsZero() {
				stUnix = st.Unix()
				el = int64(time.Since(st).Seconds())
				if el < 0 {
					el = 0
				}
			}
			return probeProcessInfo{Running: true, PID: pid, External: true, StartedAt: stUnix, ElapsedSec: el, LastError: pm.lastError}
		}
		_ = os.Remove(pm.cfg.PIDFile)
	}
	return probeProcessInfo{Running: false, LastError: pm.lastError}
}

func (pm *probeManager) status() probeProcessInfo {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.infoLocked()
}

func validateSaveDir(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return saveanna.DefaultPanDir, nil
	}
	if strings.ContainsRune(s, '\x00') || strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("invalid save_dir characters")
	}
	norm := baidu.NormalizeRemotePath(s)
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("save_dir must not contain '..'")
		}
	}
	return norm, nil
}

func (pm *probeManager) start(limit int, delayStr, saveDir string) (probeProcessInfo, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if info := pm.infoLocked(); info.Running {
		return info, fmt.Errorf("probe already running (pid=%d)", info.PID)
	}
	if limit < 0 {
		return probeProcessInfo{}, fmt.Errorf("limit must be >= 0")
	}
	if strings.TrimSpace(delayStr) == "" {
		delayStr = pm.cfg.DefaultDelay
	}
	delayDur, err := time.ParseDuration(strings.TrimSpace(delayStr))
	if err != nil {
		return probeProcessInfo{}, fmt.Errorf("invalid delay %q (e.g. 800ms, 1s)", delayStr)
	}
	if delayDur < 100*time.Millisecond || delayDur > 60*time.Second {
		return probeProcessInfo{}, fmt.Errorf("delay must be between 100ms and 60s")
	}
	normSaveDir, err := validateSaveDir(saveDir)
	if err != nil {
		return probeProcessInfo{}, err
	}
	if pm.cfg.ManifestPath == "" {
		return probeProcessInfo{}, fmt.Errorf("manifest path is not configured")
	}
	if _, err := os.Stat(pm.cfg.ManifestPath); err != nil {
		return probeProcessInfo{}, fmt.Errorf("manifest not found: %s", pm.cfg.ManifestPath)
	}
	if os.Getenv("BAIDU_BDUSS") == "" {
		if pm.cfg.CookieFile == "" {
			return probeProcessInfo{}, fmt.Errorf("cookie file not configured")
		}
		if _, err := os.Stat(pm.cfg.CookieFile); err != nil {
			return probeProcessInfo{}, fmt.Errorf("cookie file not found: %s", pm.cfg.CookieFile)
		}
	}
	exe := pm.cfg.ExePath
	if exe == "" {
		exe, err = os.Executable()
		if err != nil {
			return probeProcessInfo{}, err
		}
	}
	if pm.cfg.LogFile != "" {
		if dir := filepath.Dir(pm.cfg.LogFile); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o755)
		}
	}
	logPath := pm.cfg.LogFile
	if logPath == "" {
		logPath = os.DevNull
	}
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return probeProcessInfo{}, err
	}
	args := []string{
		"probe",
		"--cookie-file", pm.cfg.CookieFile,
		"--manifest", pm.cfg.ManifestPath,
		"--state", pm.cfg.StatePath,
		"--save-dir", normSaveDir,
		"--limit", strconv.Itoa(limit),
		"--delay", delayDur.String(),
	}
	if pm.cfg.DataRoot != "" {
		args = append(args, "--data-root", pm.cfg.DataRoot)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Stdin = nil
	cmd.SysProcAttr = detachSysProcAttr()
	_, _ = fmt.Fprintf(logf, "\n[%s] WebUI start: %s %s\n", time.Now().Format(time.RFC3339), filepath.Base(exe), strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		logf.Close()
		return probeProcessInfo{}, err
	}
	pid := cmd.Process.Pid
	pm.managedID = pid
	pm.startedAt = time.Now()
	pm.lastError = ""
	if err := pm.writePIDFile(pid); err != nil {
		fmt.Fprintf(os.Stderr, "WARN write pidfile: %v\n", err)
	}
	go func(c *exec.Cmd, f *os.File, p int) {
		waitErr := c.Wait()
		_ = f.Close()
		pm.mu.Lock()
		defer pm.mu.Unlock()
		if waitErr != nil {
			pm.lastError = waitErr.Error()
		}
		if pm.managedID == p {
			pm.managedID = 0
			pm.startedAt = time.Time{}
		}
		pm.removePIDFileIfMatches(p)
	}(cmd, logf, pid)
	return pm.infoLocked(), nil
}

func (pm *probeManager) stop() (int, error) {
	pm.mu.Lock()
	info := pm.infoLocked()
	if !info.Running {
		pm.mu.Unlock()
		return 0, fmt.Errorf("probe is not running")
	}
	pid := info.PID
	if err := stopProcess(pid); err != nil {
		pm.mu.Unlock()
		return pid, err
	}
	pm.mu.Unlock()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	pm.mu.Lock()
	if !isProcessAlive(pid) {
		if pm.managedID == pid {
			pm.managedID = 0
			pm.startedAt = time.Time{}
		}
		pm.removePIDFileIfMatches(pid)
	}
	pm.mu.Unlock()
	return pid, nil
}

type errorSkipGroup struct {
	Status  string `json:"status"`
	Errno   int    `json:"errno,omitempty"`
	Message string `json:"message,omitempty"`
	Count   int    `json:"count"`
}

type probeStats struct {
	Total           int              `json:"total"`
	TotalBytes      int64            `json:"total_bytes"`
	TotalTorrents   int              `json:"total_torrents"`
	Processed       int              `json:"processed"`
	RawLines        int              `json:"raw_lines"`
	Remaining       int              `json:"remaining"`
	Percent         float64          `json:"percent"`
	Counts          map[string]int   `json:"counts"`
	HitRate         float64          `json:"hit_rate"`
	HitBytes        int64            `json:"hit_bytes"`
	MissBytes       int64            `json:"miss_bytes"`
	TorrentsTouched int              `json:"torrents_touched"`
	TorrentsWithHit int              `json:"torrents_with_hit"`
	SpeedPerMin     float64          `json:"speed_per_min"`
	SecPerFile      float64          `json:"sec_per_file"`
	RecentSpeedMin  float64          `json:"recent_speed_per_min"`
	ETASec          int64            `json:"eta_sec"`
	LastTS          int64            `json:"last_ts"`
	LagSec          int64            `json:"lag_sec"`
	ErrorsSkips     []errorSkipGroup `json:"errors_skips"`
	Recent          []rescueRecord   `json:"recent"`
}

func computeProbeStats(statePath string, ms manifestSummary, tail int, statusFilter, query string, nowUnix int64) probeStats {
	if tail <= 0 {
		tail = 50
	}
	if tail > 200 {
		tail = 200
	}
	if nowUnix == 0 {
		nowUnix = time.Now().Unix()
	}
	counts := map[string]int{"HIT": 0, "MISS": 0, "RESCUED": 0, "ERROR": 0, "SKIP": 0}
	out := probeStats{
		Total:         ms.Total,
		TotalBytes:    ms.TotalBytes,
		TotalTorrents: ms.TotalHashes,
		Counts:        counts,
		ErrorsSkips:   []errorSkipGroup{},
		Recent:        []rescueRecord{},
	}
	if statePath == "" {
		out.Remaining = out.Total
		return out
	}
	f, err := os.Open(statePath)
	if err != nil {
		out.Remaining = out.Total
		return out
	}
	defer f.Close()

	latest := make(map[string]rescueRecord)
	ordered := make([]rescueRecord, 0, 256)
	rawLines := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r rescueRecord
		if json.Unmarshal([]byte(line), &r) != nil || r.Status == "" {
			continue
		}
		rawLines++
		key := r.InfoHash + "|" + strings.ToLower(r.ContentMD5)
		latest[key] = r
		ordered = append(ordered, r)
	}
	out.RawLines = rawLines

	allHashes := make(map[string]struct{})
	hitHashes := make(map[string]struct{})
	errGroups := make(map[errorSkipGroup]int)
	doneCount := 0
	for _, r := range latest {
		counts[r.Status]++
		if r.InfoHash != "" {
			allHashes[r.InfoHash] = struct{}{}
		}
		switch r.Status {
		case "HIT":
			doneCount++
			out.HitBytes += r.Size
			if r.InfoHash != "" {
				hitHashes[r.InfoHash] = struct{}{}
			}
		case "RESCUED":
			doneCount++
			out.HitBytes += r.Size
			if r.InfoHash != "" {
				hitHashes[r.InfoHash] = struct{}{}
			}
		case "MISS":
			doneCount++
			out.MissBytes += r.Size
		case "ERROR", "SKIP":
			msg := r.Message
			if len([]rune(msg)) > 100 {
				msg = string([]rune(msg)[:100])
			}
			g := errorSkipGroup{Status: r.Status, Errno: r.Errno, Message: msg}
			errGroups[g]++
		}
	}
	out.Processed = len(latest)
	out.TorrentsTouched = len(allHashes)
	out.TorrentsWithHit = len(hitHashes)
	if out.Total > 0 {
		rem := out.Total - doneCount
		if rem < 0 {
			rem = 0
		}
		out.Remaining = rem
		pct := float64(doneCount) / float64(out.Total) * 100
		if pct > 100 {
			pct = 100
		}
		out.Percent = pct
	}
	hm := counts["HIT"] + counts["MISS"]
	if hm > 0 {
		out.HitRate = float64(counts["HIT"]) / float64(hm) * 100
	}
	for g, cnt := range errGroups {
		g.Count = cnt
		out.ErrorsSkips = append(out.ErrorsSkips, g)
	}
	sort.Slice(out.ErrorsSkips, func(i, j int) bool {
		if out.ErrorsSkips[i].Count != out.ErrorsSkips[j].Count {
			return out.ErrorsSkips[i].Count > out.ErrorsSkips[j].Count
		}
		if out.ErrorsSkips[i].Status != out.ErrorsSkips[j].Status {
			return out.ErrorsSkips[i].Status < out.ErrorsSkips[j].Status
		}
		return out.ErrorsSkips[i].Message < out.ErrorsSkips[j].Message
	})
	if len(out.ErrorsSkips) > 10 {
		out.ErrorsSkips = out.ErrorsSkips[:10]
	}

	if len(ordered) > 0 {
		lastTS := ordered[len(ordered)-1].Timestamp
		out.LastTS = lastTS
		if lastTS > 0 && nowUnix >= lastTS {
			out.LagSec = nowUnix - lastTS
		}
		// Walk backward across contiguous run (stop on pause gaps > 120s).
		startIdx := len(ordered) - 1
		for i := len(ordered) - 1; i > 0; i-- {
			gap := ordered[i].Timestamp - ordered[i-1].Timestamp
			if gap < 0 || gap > 120 {
				break
			}
			startIdx = i - 1
		}
		if len(ordered)-1 > startIdx {
			dt := lastTS - ordered[startIdx].Timestamp
			n := len(ordered) - 1 - startIdx
			if dt > 0 && n > 0 {
				out.SecPerFile = float64(dt) / float64(n)
				out.SpeedPerMin = float64(n) / float64(dt) * 60
				if out.Remaining > 0 {
					out.ETASec = int64(float64(out.Remaining) * out.SecPerFile)
				}
			}
		}
		wStart := startIdx
		if len(ordered)-60 > wStart {
			wStart = len(ordered) - 60
		}
		if len(ordered)-1 > wStart {
			dtW := lastTS - ordered[wStart].Timestamp
			nW := len(ordered) - 1 - wStart
			if dtW > 0 && nW > 0 {
				out.RecentSpeedMin = float64(nW) / float64(dtW) * 60
			}
		}
	}

	sf := strings.ToUpper(strings.TrimSpace(statusFilter))
	ql := strings.ToLower(strings.TrimSpace(query))
	for i := len(ordered) - 1; i >= 0 && len(out.Recent) < tail; i-- {
		r := ordered[i]
		if sf != "" && sf != "ALL" && r.Status != sf {
			continue
		}
		if ql != "" {
			if !strings.Contains(strings.ToLower(r.File), ql) &&
				!strings.Contains(strings.ToLower(r.ContentMD5), ql) &&
				!strings.Contains(strings.ToLower(r.InfoHash), ql) &&
				!strings.Contains(strings.ToLower(r.Message), ql) {
				continue
			}
		}
		out.Recent = append(out.Recent, r)
	}
	return out
}

func readLogTail(path string, maxLines int) []string {
	if maxLines <= 0 {
		maxLines = 30
	}
	if maxLines > 200 {
		maxLines = 200
	}
	if path == "" {
		return []string{}
	}
	f, err := os.Open(path)
	if err != nil {
		return []string{}
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return []string{}
	}
	const maxRead = 64 * 1024
	offset := fi.Size() - maxRead
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return []string{}
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRead))
	if err != nil {
		return []string{}
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if offset > 0 && len(lines) > 1 {
		lines = lines[1:]
	}
	// Trim trailing empty line caused by final newline.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	if lines == nil {
		return []string{}
	}
	return lines
}

type baiduStatusSnapshot struct {
	Configured bool   `json:"configured"`
	UK         int64  `json:"uk,omitempty"`
	Uname      string `json:"uname,omitempty"`
	HasSToken  bool   `json:"stoken,omitempty"`
	QuotaTotal int64  `json:"quota_total,omitempty"`
	QuotaUsed  int64  `json:"quota_used,omitempty"`
	QuotaFree  int64  `json:"quota_free,omitempty"`
	CheckedAt  int64  `json:"checked_at"`
	Error      string `json:"error,omitempty"`
}

type baiduStatusCache struct {
	mu      sync.Mutex
	snap    baiduStatusSnapshot
	expires time.Time
}

func (bc *baiduStatusCache) get(cookieFile string, force bool) baiduStatusSnapshot {
	bc.mu.Lock()
	if !force && time.Now().Before(bc.expires) && bc.snap.CheckedAt > 0 {
		s := bc.snap
		bc.mu.Unlock()
		return s
	}
	bc.mu.Unlock()

	snap := baiduStatusSnapshot{CheckedAt: time.Now().Unix()}
	bduss, stoken := baidu.LoadCookie(cookieFile)
	if bduss == "" {
		snap.Configured = false
		snap.Error = "未配置百度 Cookie"
	} else {
		snap.Configured = true
		snap.HasSToken = stoken != ""
		c := baidu.New(bduss, stoken)
		acc, err := c.VerifyAccount()
		if err != nil {
			snap.Error = err.Error()
		} else {
			snap.UK = acc.UK
			snap.Uname = acc.Uname
			if q, qerr := c.GetQuota(); qerr == nil {
				snap.QuotaTotal = q.Total
				snap.QuotaUsed = q.Used
				snap.QuotaFree = q.Free
			} else {
				snap.Error = qerr.Error()
			}
		}
	}
	bc.mu.Lock()
	bc.snap = snap
	bc.expires = time.Now().Add(30 * time.Second)
	bc.mu.Unlock()
	return snap
}

func validateAllowedSite(raw string, allowed []string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("site_url must be https URL on allowed host")
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return "", fmt.Errorf("loopback site_url rejected")
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return "", fmt.Errorf("private/loopback site_url rejected")
	}
	for _, a := range allowed {
		a = strings.TrimSpace(a)
		if aun, err := url.Parse(a); err == nil && aun.Host != "" {
			a = aun.Hostname()
		}
		if strings.EqualFold(host, a) {
			return strings.TrimRight(raw, "/"), nil
		}
	}
	return "", fmt.Errorf("site_url host not in --allowed-site: %s", host)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func newWebUIMux(cfg webUIConfig, csrfToken string) http.Handler {
	if len(cfg.AllowedSites) == 0 {
		cfg.AllowedSites = []string{saveanna.DefaultBaseURL}
	}
	if cfg.SaveDir == "" {
		cfg.SaveDir = saveanna.DefaultPanDir
	}
	if cfg.DefaultDelay == "" {
		cfg.DefaultDelay = "800ms"
	}
	if cfg.ShareDir == "" {
		cfg.ShareDir = "shares"
	}
	allowed := cfg.AllowedSites
	mc := &manifestCache{}
	pm := &probeManager{cfg: cfg}
	bc := &baiduStatusCache{}

	checkPost := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
			return false
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrfToken)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "bad CSRF token"})
			return false
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Content-Type must be application/json"})
			return false
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			if ou, err := url.Parse(origin); err != nil || !strings.EqualFold(ou.Host, r.Host) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "bad Origin"})
				return false
			}
		}
		return true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		html := strings.ReplaceAll(webUIHTML, "__CSRF_TOKEN__", csrfToken)
		html = strings.ReplaceAll(html, "__VERSION__", version)
		_, _ = io.WriteString(w, html)
	})

	mux.HandleFunc("/api/baidu/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
			return
		}
		force := r.URL.Query().Get("refresh") == "1"
		writeJSON(w, http.StatusOK, bc.get(cfg.CookieFile, force))
	})

	mux.HandleFunc("/api/probe/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
			return
		}
		q := r.URL.Query()
		tail, _ := strconv.Atoi(q.Get("tail"))
		ms, merr := mc.get(cfg.ManifestPath)
		stats := computeProbeStats(cfg.StatePath, ms, tail, q.Get("status"), q.Get("q"), time.Now().Unix())
		bduss, _ := baidu.LoadCookie(cfg.CookieFile)
		resp := map[string]any{
			"process":  pm.status(),
			"stats":    stats,
			"log_tail": readLogTail(cfg.LogFile, 30),
			"config": map[string]any{
				"manifest":          cfg.ManifestPath,
				"data_root":         cfg.DataRoot,
				"state":             cfg.StatePath,
				"save_dir":          cfg.SaveDir,
				"log_file":          cfg.LogFile,
				"delay":             cfg.DefaultDelay,
				"limit":             cfg.DefaultLimit,
				"share_dir":         cfg.ShareDir,
				"cookie_configured": bduss != "",
			},
			"updated_at": time.Now().Unix(),
		}
		if merr != nil {
			resp["manifest_error"] = merr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("/api/probe/start", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			Limit   int    `json:"limit"`
			Delay   string `json:"delay"`
			SaveDir string `json:"save_dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if req.Delay == "" {
			req.Delay = cfg.DefaultDelay
		}
		if req.SaveDir == "" {
			req.SaveDir = cfg.SaveDir
		}
		info, err := pm.start(req.Limit, req.Delay, req.SaveDir)
		if err != nil {
			code := http.StatusBadRequest
			if strings.Contains(err.Error(), "already running") {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]any{"error": err.Error(), "process": info})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "process": info})
	})

	mux.HandleFunc("/api/probe/stop", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		pid, err := pm.stop()
		if err != nil {
			code := http.StatusInternalServerError
			if strings.Contains(err.Error(), "not running") {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]any{"error": err.Error(), "pid": pid})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped_pid": pid, "process": pm.status()})
	})

	mux.HandleFunc("/api/probe/export-share", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			Title      string `json:"title"`
			Pwd        string `json:"pwd"`
			Period     int    `json:"period"`
			Limit      int    `json:"limit"`
			NoShareAPI bool   `json:"no_share_api"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if req.Limit < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be >= 0"})
			return
		}
		if req.Period != 0 && req.Period != 1 && req.Period != 7 && req.Period != 30 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "period must be 0, 1, 7, or 30"})
			return
		}
		entries, err := share.LoadEntriesFromJSONL(cfg.StatePath)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "读取状态文件失败: " + err.Error()})
			return
		}
		filtered := make([]share.DistributionEntry, 0, len(entries))
		seenID := map[int64]bool{}
		for _, e := range entries {
			if e.FsID == nil || *e.FsID <= 0 || seenID[*e.FsID] {
				continue
			}
			seenID[*e.FsID] = true
			filtered = append(filtered, e)
			if req.Limit > 0 && len(filtered) >= req.Limit {
				break
			}
		}
		if len(filtered) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "没有可用于导出的 HIT fs_id 记录"})
			return
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = "deadseed-rescue-" + time.Now().Format("20060102-150405")
		}
		var sl *share.ShareLink
		if !req.NoShareAPI {
			c, err := makeBaidu(cfg.CookieFile)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			ids := make([]int64, 0, len(filtered))
			for _, e := range filtered {
				ids = append(ids, *e.FsID)
			}
			created, err := share.CreateShareLink(c, ids, req.Pwd, req.Period, title)
			if err != nil {
				code := http.StatusBadGateway
				var se *share.ShareError
				if errors.As(err, &se) {
					writeJSON(w, code, map[string]any{"error": err.Error(), "errno": se.Errno})
					return
				}
				writeJSON(w, code, map[string]string{"error": err.Error()})
				return
			}
			sl = &created
		}
		m := share.BuildManifest(title, filtered, sl)
		fname := "pack_" + time.Now().Format("20060102_150405") + ".deadseed.json"
		outPath, sjErr := safeJoin(cfg.ShareDir, fname)
		if sjErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": sjErr.Error()})
			return
		}
		if err := share.SaveManifest(outPath, m); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		var totalBytes int64
		for _, e := range filtered {
			totalBytes += e.Size
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"manifest_path": outPath,
			"count":         len(filtered),
			"total_bytes":   totalBytes,
			"share_url":     m.ShareURL,
			"share_pwd":     m.SharePwd,
			"share_id":      m.ShareID,
			"share_text":    share.FormatShareText(m),
		})
	})

	mux.HandleFunc("/api/assets", func(w http.ResponseWriter, r *http.Request) {
		siteRaw := r.URL.Query().Get("site")
		if siteRaw == "" {
			siteRaw = strings.TrimSpace(allowed[0])
		}
		site, verr := validateAllowedSite(siteRaw, allowed)
		if verr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": verr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, saveanna.DefaultAssets(site))
	})
	mux.HandleFunc("/api/saveanna/register", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			SiteURL string `json:"site_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		site, verr := validateAllowedSite(req.SiteURL, allowed)
		if verr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": verr.Error()})
			return
		}
		sa := saveanna.New(site)
		res, err := sa.Register("")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("/api/saveanna/submit", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			SiteURL  string `json:"site_url"`
			Key      string `json:"key"`
			BTIH     string `json:"btih"`
			ShareURL string `json:"share_url"`
			Pwd      string `json:"pwd"`
			PanDir   string `json:"pan_dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		site, verr := validateAllowedSite(req.SiteURL, allowed)
		if verr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": verr.Error()})
			return
		}
		sa := saveanna.New(site)
		if req.Key != "" {
			if _, err := sa.Login(req.Key, ""); err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
				return
			}
		}
		res, err := sa.SubmitTorrentShare(req.BTIH, saveanna.ShareSubmission{
			ShareURL: req.ShareURL,
			Note:     saveanna.FormatNote(req.Pwd, req.BTIH, "", req.PanDir),
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("/api/saveanna/fetch", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			SiteURL string `json:"site_url"`
			BTIH    string `json:"btih"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		site, verr := validateAllowedSite(req.SiteURL, allowed)
		if verr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": verr.Error()})
			return
		}
		sa := saveanna.New(site)
		cards, _, err := sa.FetchTorrentShares(req.BTIH)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, cards)
	})
	return mux
}

func cmdWebUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:18920", "Listen address")
	allowedSite := fs.String("allowed-site", "https://101.saveanna.ru", "Comma-separated allowed https site hosts/URLs")
	cookieFile := fs.String("cookie-file", "baidu_cookie.txt", "Baidu cookie file path")
	manifest := fs.String("manifest", "candidates.json", "Candidate manifest JSON path")
	dataRoot := fs.String("data-root", "", "Override partial files root directory")
	saveDir := fs.String("save-dir", saveanna.DefaultPanDir, "Default Baidu cloud save directory")
	statePath := fs.String("state", "state/probe.jsonl", "Probe JSONL checkpoint path")
	pidFile := fs.String("pid-file", "state/probe.pid", "Probe PID file path")
	logFile := fs.String("log-file", "logs/probe_full.log", "Probe log file path")
	shareDir := fs.String("share-dir", "shares", "Directory to save exported .deadseed.json manifests")
	delay := fs.String("delay", "800ms", "Default delay between precreate calls")
	limit := fs.Int("limit", 0, "Default limit for probe starts (0=all)")
	_ = fs.Parse(args)

	tokBytes := make([]byte, 32)
	if _, err := rand.Read(tokBytes); err != nil {
		return err
	}
	csrfToken := hex.EncodeToString(tokBytes)

	if host, _, err := net.SplitHostPort(*addr); err == nil {
		isLoop := host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			isLoop = true
		}
		if !isLoop {
			fmt.Fprintf(os.Stderr, "SECURITY WARNING: --addr %s is not loopback; WebUI (with CSRF token) will be network-accessible.\n", *addr)
		}
	}
	cfg := webUIConfig{
		Addr:         *addr,
		AllowedSites: strings.Split(*allowedSite, ","),
		CookieFile:   *cookieFile,
		ManifestPath: *manifest,
		DataRoot:     *dataRoot,
		SaveDir:      *saveDir,
		StatePath:    *statePath,
		PIDFile:      *pidFile,
		LogFile:      *logFile,
		ShareDir:     *shareDir,
		DefaultDelay: *delay,
		DefaultLimit: *limit,
	}
	fmt.Printf("Deadseed Rescue Go %s Web UI listening on http://%s\n", version, *addr)
	return http.ListenAndServe(*addr, newWebUIMux(cfg, csrfToken))
}

const webUIHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Deadseed Rescue Go · 秒传控制台</title>
<style>
:root{--bg:#f1f5f9;--card:#fff;--line:#e2e8f0;--ink:#0f172a;--muted:#64748b;--pri:#1d4ed8;--pri-h:#1e40af;--ok:#059669;--ok-bg:#d1fae5;--warn:#b45309;--warn-bg:#fef3c7;--bad:#dc2626;--bad-bg:#fee2e2;--slate-bg:#e2e8f0}
*{box-sizing:border-box}
body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;max-width:1160px;margin:0 auto;padding:18px 16px 40px;background:var(--bg);color:var(--ink);font-size:14px}
header{display:flex;flex-wrap:wrap;gap:12px;align-items:center;justify-content:space-between;margin-bottom:14px}
.brand{display:flex;align-items:center;gap:10px;flex-wrap:wrap}
.brand h1{font-size:20px;margin:0;letter-spacing:-.01em}
.badge{display:inline-flex;align-items:center;gap:6px;padding:3px 10px;border-radius:999px;font-size:12px;font-weight:600;background:var(--slate-bg);color:#334155}
.badge.run{background:var(--ok-bg);color:#065f46}
.badge.stop{background:#e2e8f0;color:#475569}
.badge.ver{background:#dbeafe;color:#1e40af}
.dot{width:8px;height:8px;border-radius:50%;background:currentColor}
.acct{display:flex;align-items:center;gap:8px;flex-wrap:wrap;font-size:12px;color:#334155;background:#fff;border:1px solid var(--line);border-radius:999px;padding:5px 12px}
.tabs{display:flex;gap:8px;margin-bottom:14px;flex-wrap:wrap}
.tab{background:#fff;border:1px solid var(--line);color:#334155;padding:8px 16px;border-radius:8px;cursor:pointer;font-weight:600}
.tab.active{background:var(--pri);border-color:var(--pri);color:#fff}
.panel{display:none}.panel.active{display:block}
.card{background:var(--card);border:1px solid var(--line);border-radius:12px;padding:16px;margin-bottom:14px;box-shadow:0 1px 2px rgba(15,23,42,.04)}
.card h3{margin:0 0 12px;font-size:15px}
.meta{display:flex;flex-wrap:wrap;gap:8px 18px;font-size:12px;color:var(--muted);margin-bottom:12px}
.meta code{background:#f1f5f9;color:#0f172a;padding:1px 6px;border-radius:4px;font-family:ui-monospace,Consolas,monospace}
.controls{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:10px;align-items:end}
label{display:block;font-size:12px;color:var(--muted);margin-bottom:4px}
input,select{width:100%;padding:8px 10px;border:1px solid #cbd5e1;border-radius:7px;font-size:13px;background:#fff;color:var(--ink)}
input:focus,select:focus{outline:2px solid #93c5fd;border-color:var(--pri)}
.btns{display:flex;gap:8px;flex-wrap:wrap;align-items:center}
button{background:var(--pri);color:#fff;border:0;border-radius:7px;padding:8px 14px;cursor:pointer;font-weight:600;font-size:13px}
button:hover{background:var(--pri-h)}
button:disabled{opacity:.5;cursor:not-allowed}
button.danger{background:var(--bad)}
button.danger:hover{background:#b91c1c}
button.alt{background:#475569}
button.alt:hover{background:#334155}
button.ghost{background:#f1f5f9;color:#334155;border:1px solid #cbd5e1}
button.ghost:hover{background:#e2e8f0}
button.pill{background:#f1f5f9;color:#334155;padding:5px 11px;border-radius:999px;font-size:12px;font-weight:600}
button.pill.active{background:#0f172a;color:#fff}
.prog-head{display:flex;justify-content:space-between;align-items:baseline;flex-wrap:wrap;gap:8px;margin-bottom:8px}
.prog-big{font-size:22px;font-weight:700;font-variant-numeric:tabular-nums}
.prog-sub{font-size:12px;color:var(--muted);font-variant-numeric:tabular-nums}
.bar-wrap{height:14px;background:#e2e8f0;border-radius:999px;overflow:hidden}
.bar-fill{height:100%;background:linear-gradient(90deg,#2563eb,#059669);transition:width .35s ease;width:0%}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:10px;margin-top:14px}
.stat{border:1px solid var(--line);border-radius:10px;padding:12px;background:#f8fafc}
.stat .k{font-size:12px;color:var(--muted);margin-bottom:4px}
.stat .v{font-size:22px;font-weight:700;font-variant-numeric:tabular-nums}
.stat .s{font-size:12px;color:var(--muted);margin-top:2px;font-variant-numeric:tabular-nums}
.stat.hit .v{color:var(--ok)}
.stat.err .v{color:var(--bad)}
.stat.skip .v{color:var(--warn)}
.toolbar{display:flex;flex-wrap:wrap;gap:8px;align-items:center;justify-content:space-between;margin-bottom:10px}
.toolbar-left,.toolbar-right{display:flex;gap:6px;flex-wrap:wrap;align-items:center}
.table-wrap{overflow:auto;border:1px solid var(--line);border-radius:8px}
table{width:100%;border-collapse:collapse;font-size:12px}
th,td{padding:8px 10px;text-align:left;border-bottom:1px solid #f1f5f9;white-space:nowrap}
th{background:#f8fafc;color:var(--muted);font-weight:600;position:sticky;top:0}
td.path{white-space:normal;word-break:break-all;max-width:360px;font-family:ui-monospace,Consolas,monospace}
td.mono{font-family:ui-monospace,Consolas,monospace;font-variant-numeric:tabular-nums}
.tag{display:inline-block;padding:2px 8px;border-radius:999px;font-weight:700;font-size:11px}
.tag.HIT,.tag.RESCUED{background:var(--ok-bg);color:#065f46}
.tag.MISS{background:var(--slate-bg);color:#334155}
.tag.ERROR{background:var(--bad-bg);color:#991b1b}
.tag.SKIP{background:var(--warn-bg);color:#92400e}
pre{background:#0f172a;color:#e2e8f0;padding:12px;border-radius:8px;overflow:auto;font-size:12px;line-height:1.45;margin:0;max-height:280px}
.row{display:flex;gap:8px;flex-wrap:wrap}.row>*{flex:1;min-width:180px}
.toast{margin-top:8px;font-size:12px;padding:7px 10px;border-radius:6px;display:none}
.toast.ok{display:block;background:var(--ok-bg);color:#065f46}
.toast.err{display:block;background:var(--bad-bg);color:#991b1b}
.chk{display:inline-flex;align-items:center;gap:6px;font-size:12px;color:#334155;cursor:pointer;margin:0}
.chk input{width:auto;margin:0}
.errbox{background:#fff7ed;border:1px solid #fed7aa;border-radius:8px;padding:10px 12px;margin-top:12px;font-size:12px}
</style>
</head>
<body>
<header>
  <div class="brand">
    <h1>Deadseed Rescue Go</h1>
    <span class="badge ver">__VERSION__</span>
    <span id="procBadge" class="badge stop"><span class="dot"></span>检测中…</span>
  </div>
  <div class="acct">
    <span id="acctText">百度账号：加载中…</span>
    <button class="ghost" style="padding:3px 9px;font-size:11px" onclick="loadBaidu(true)">刷新</button>
    <label class="chk"><input type="checkbox" id="autoPoll" checked onchange="syncPoll()">自动刷新(3s)</label>
  </div>
</header>

<div class="tabs">
  <button class="tab active" data-tab="probe" onclick="switchTab('probe')">秒传命中（闪传获取）</button>
  <button class="tab" data-tab="share" onclick="switchTab('share')">生成分享链接</button>
  <button class="tab" data-tab="saveanna" onclick="switchTab('saveanna')">101.saveanna.ru 联动</button>
</div>

<section id="tab-probe" class="panel active">
  <div class="card">
    <h3>任务控制（百度 precreate 闪传秒传入盘）</h3>
    <div id="cfgMeta" class="meta">配置加载中…</div>
    <div class="controls">
      <div><label for="pLimit">本次数量 limit（0=全量）</label><input id="pLimit" type="number" min="0" value="0"></div>
      <div><label for="pDelay">请求间隔 delay</label><input id="pDelay" value="800ms" placeholder="如 800ms / 1s"></div>
      <div><label for="pSaveDir">网盘保存目录 save_dir</label><input id="pSaveDir" value="/deadseed_rescue"></div>
      <div class="btns">
        <button id="btnStart" onclick="startProbe()">启动 / 续传</button>
        <button id="btnStop" class="danger" onclick="stopProbe()">停止任务</button>
        <button class="ghost" onclick="loadStatus()">刷新</button>
      </div>
    </div>
    <div id="probeToast" class="toast"></div>
  </div>

  <div class="card">
    <div class="prog-head">
      <div class="prog-big" id="progText">0 / 0 (0.00%)</div>
      <div class="prog-sub" id="progMeta">等待数据…</div>
    </div>
    <div class="bar-wrap"><div class="bar-fill" id="barFill"></div></div>
    <div class="grid">
      <div class="stat hit"><div class="k">命中（HIT）</div><div class="v" id="sHit">0</div><div class="s" id="sHitRate">命中率 0.00%</div></div>
      <div class="stat hit"><div class="k">已秒传入盘</div><div class="v" id="sHitBytes">0 GB</div><div class="s" id="sQuotaRatio">—</div></div>
      <div class="stat"><div class="k">未命中（MISS）</div><div class="v" id="sMiss">0</div><div class="s" id="sMissBytes">0 GB</div></div>
      <div class="stat"><div class="k">涉及 / 有命中种子</div><div class="v" id="sTorrents">0 / 0</div><div class="s" id="sTotalTorrents">总种子 0</div></div>
      <div class="stat err"><div class="k">错误（ERROR）</div><div class="v" id="sErr">0</div><div class="s">续传会自动重试</div></div>
      <div class="stat skip"><div class="k">跳过（SKIP）</div><div class="v" id="sSkip">0</div><div class="s" id="sSpeed">速度 —</div></div>
    </div>
    <div id="errBox" class="errbox" style="display:none"></div>
  </div>

  <div class="card">
    <div class="toolbar">
      <div class="toolbar-left">
        <strong style="margin-right:4px">最近记录</strong>
        <button class="pill active" data-st="ALL" onclick="setFilter('ALL')">全部</button>
        <button class="pill" data-st="HIT" onclick="setFilter('HIT')">HIT</button>
        <button class="pill" data-st="MISS" onclick="setFilter('MISS')">MISS</button>
        <button class="pill" data-st="ERROR" onclick="setFilter('ERROR')">ERROR</button>
        <button class="pill" data-st="SKIP" onclick="setFilter('SKIP')">SKIP</button>
      </div>
      <div class="toolbar-right">
        <input id="qInput" placeholder="搜索文件名 / MD5 / BTIH" style="width:200px" oninput="scheduleFilter()">
        <select id="tailSel" style="width:92px" onchange="loadStatus()">
          <option value="20">20 条</option>
          <option value="50" selected>50 条</option>
          <option value="100">100 条</option>
          <option value="200">200 条</option>
        </select>
      </div>
    </div>
    <div class="table-wrap" style="max-height:420px">
      <table>
        <thead><tr><th>状态</th><th>大小</th><th>文件</th><th>BTIH</th><th>信息 / errno</th><th>时间</th></tr></thead>
        <tbody id="recBody"><tr><td colspan="6" style="color:#64748b">加载中…</td></tr></tbody>
      </table>
    </div>
  </div>

  <div class="card">
    <h3>运行日志尾</h3>
    <pre id="logOut">（暂无日志输出）</pre>
  </div>
</section>

<section id="tab-share" class="panel">
  <div class="card">
    <h3>从已命中记录生成分享链接 &amp; .deadseed.json 清单</h3>
    <div class="controls" style="grid-template-columns:repeat(auto-fit,minmax(170px,1fr))">
      <div><label for="shTitle">标题（可选）</label><input id="shTitle" placeholder="自动按时间生成"></div>
      <div><label for="shPwd">提取码（留空自动4位）</label><input id="shPwd" maxlength="4" placeholder="如 ab12"></div>
      <div><label for="shPeriod">有效期</label><select id="shPeriod"><option value="0">永久</option><option value="1">1 天</option><option value="7">7 天</option><option value="30">30 天</option></select></div>
      <div><label for="shLimit">打包数量（0=全部）</label><input id="shLimit" type="number" min="0" value="500"></div>
    </div>
    <div class="btns" style="margin-top:12px">
      <button onclick="exportShare()">生成分享链接与清单</button>
      <label class="chk"><input type="checkbox" id="shNoAPI">仅导出 .deadseed.json（不调百度分享 API）</label>
      <button id="btnCopyShare" class="ghost" style="display:none" onclick="copyShareToSaveAnna()">填入 101.saveanna.ru 提交框</button>
    </div>
    <div id="shareToast" class="toast"></div>
  </div>
  <div class="card">
    <h3>导出结果</h3>
    <pre id="shareOut">就绪。</pre>
  </div>
</section>

<section id="tab-saveanna" class="panel">
  <div class="card">
    <h3>1. 站点与路径配置</h3>
    <div class="row">
      <div><label for="site">站点地址</label><input id="site" value="https://101.saveanna.ru"></div>
      <div><label for="pandir">百度网盘约定目录</label><input id="pandir" value="/deadseed_rescue"></div>
    </div>
    <div class="btns" style="margin-top:8px">
      <button onclick="loadAssets()">查看 JS / 接口位置</button>
      <button class="alt" onclick="reg()">注册获取站点密钥</button>
    </div>
    <div style="margin-top:10px"><label for="key">站点密钥（可选，匿名也可提交）</label><input id="key" type="password" placeholder="保存密钥后可查看 /map/my-shares"></div>
  </div>
  <div class="card">
    <h3>2. SaveAnna 种子 BTIH 联动</h3>
    <div class="row">
      <div><label for="btih">种子 40 位 BTIH</label><input id="btih" placeholder="40 位十六进制 BTIH"></div>
      <div><label for="pwd">4 位提取码（自动写入 note）</label><input id="pwd" maxlength="4" placeholder="模式二可选"></div>
    </div>
    <div style="margin-top:8px"><label for="shareurl">模式二：百度网盘分享链接</label><input id="shareurl" placeholder="https://pan.baidu.com/s/..."></div>
    <div class="btns" style="margin-top:10px">
      <button onclick="fetchShares()">查询已通过链接（模式一）</button>
      <button class="alt" onclick="submitShare()">提交分享链接（模式二）</button>
    </div>
  </div>
  <div class="card">
    <h3>返回结果</h3>
    <pre id="out">就绪。</pre>
  </div>
</section>

<script>
var CSRF='__CSRF_TOKEN__';
var curFilter='ALL';
var pollTimer=null;
var filterTimer=null;
var cfgLoaded=false;
var lastQuotaFree=0;
var lastShare=null;

function el(id){return document.getElementById(id);}
function csrfH(){return {'Content-Type':'application/json','X-CSRF-Token':CSRF};}
function out(id,v){el(id).textContent=typeof v==='string'?v:JSON.stringify(v,null,2);}
function toast(id,msg,isErr){var n=el(id);n.textContent=msg;n.className='toast '+(isErr?'err':'ok');}
function fmtBytes(b){
  b=Number(b)||0;
  if(b>=1e12)return (b/1e12).toFixed(2)+' TB';
  if(b>=1e9)return (b/1e9).toFixed(2)+' GB';
  if(b>=1e6)return (b/1e6).toFixed(2)+' MB';
  if(b>=1e3)return (b/1e3).toFixed(1)+' KB';
  return b+' B';
}
function fmtDur(sec){
  sec=Math.max(0,Math.floor(Number(sec)||0));
  var h=Math.floor(sec/3600),m=Math.floor((sec%3600)/60),s=sec%60;
  if(h>0)return h+'h '+m+'m '+s+'s';
  if(m>0)return m+'m '+s+'s';
  return s+'s';
}
function fmtTS(ts){
  if(!ts)return '—';
  return new Date(ts*1000).toLocaleTimeString('zh-CN',{hour12:false});
}
function switchTab(name){
  var tabs=document.querySelectorAll('.tab');
  for(var i=0;i<tabs.length;i++)tabs[i].classList.toggle('active',tabs[i].getAttribute('data-tab')===name);
  var panels=document.querySelectorAll('.panel');
  for(var j=0;j<panels.length;j++)panels[j].classList.toggle('active',panels[j].id==='tab-'+name);
}
function setFilter(st){
  curFilter=st;
  var btns=document.querySelectorAll('.pill');
  for(var i=0;i<btns.length;i++)btns[i].classList.toggle('active',btns[i].getAttribute('data-st')===st);
  loadStatus();
}
function scheduleFilter(){
  if(filterTimer)clearTimeout(filterTimer);
  filterTimer=setTimeout(loadStatus,250);
}
function syncPoll(){
  if(pollTimer){clearInterval(pollTimer);pollTimer=null;}
  if(el('autoPoll').checked)pollTimer=setInterval(loadStatus,3000);
}

async function loadBaidu(force){
  try{
    var r=await fetch('/api/baidu/status'+(force?'?refresh=1':''));
    var j=await r.json();
    if(!j.configured){el('acctText').textContent='百度账号：未配置 Cookie';return;}
    if(j.error&&!j.uname){el('acctText').textContent='百度账号：异常 ('+j.error+')';return;}
    lastQuotaFree=j.quota_free||0;
    var qTxt=j.quota_total?(' · 剩余 '+fmtBytes(j.quota_free)+' / '+fmtBytes(j.quota_total)):'';
    el('acctText').textContent='百度：'+(j.uname||('uk='+j.uk))+qTxt;
  }catch(e){
    el('acctText').textContent='百度账号：请求失败';
  }
}

async function loadStatus(){
  try{
    var tail=el('tailSel').value;
    var q=el('qInput').value||'';
    var url='/api/probe/status?tail='+encodeURIComponent(tail)+'&status='+encodeURIComponent(curFilter)+'&q='+encodeURIComponent(q);
    var r=await fetch(url);
    var j=await r.json();
    renderStatus(j);
  }catch(e){
    el('procBadge').className='badge stop';
    el('procBadge').textContent='连接断开';
  }
}

function renderStatus(j){
  var p=j.process||{};
  var s=j.stats||{};
  var cfg=j.config||{};
  if(!cfgLoaded){
    cfgLoaded=true;
    el('pLimit').value=cfg.limit||0;
    el('pDelay').value=cfg.delay||'800ms';
    el('pSaveDir').value=cfg.save_dir||'/deadseed_rescue';
    el('pandir').value=cfg.save_dir||'/deadseed_rescue';
  }
  var pb=el('procBadge');
  pb.textContent='';
  var dot=document.createElement('span');dot.className='dot';
  pb.appendChild(dot);
  if(p.running){
    pb.className='badge run';
    pb.appendChild(document.createTextNode('运行中 PID '+p.pid+(p.elapsed_sec?' · '+fmtDur(p.elapsed_sec):'')+(p.external?' (已接管)':'')));
  }else{
    pb.className='badge stop';
    pb.appendChild(document.createTextNode('已停止'));
  }
  el('btnStart').disabled=!!p.running;
  el('btnStop').disabled=!p.running;

  var meta=el('cfgMeta');meta.textContent='';
  var pairs=[
    ['清单',cfg.manifest||'—'],
    ['数据目录',cfg.data_root||'(清单内 save_path)'],
    ['状态文件',cfg.state||'—'],
    ['Cookie',cfg.cookie_configured?'已就绪':'缺失']
  ];
  pairs.forEach(function(pair){
    var sp=document.createElement('span');
    sp.appendChild(document.createTextNode(pair[0]+' '));
    var cd=document.createElement('code');cd.textContent=pair[1];
    sp.appendChild(cd);
    meta.appendChild(sp);
  });

  var pct=(Number(s.percent)||0).toFixed(2);
  el('progText').textContent=(s.processed||0)+' / '+(s.total||0)+' ('+pct+'%)';
  el('barFill').style.width=Math.min(100,Math.max(0,Number(s.percent)||0))+'%';
  var metaParts=['剩余 '+(s.remaining||0)];
  if(s.speed_per_min>0)metaParts.push('速度 '+s.speed_per_min.toFixed(1)+' 文件/分钟 ('+s.sec_per_file.toFixed(2)+' s/个)');
  if(s.eta_sec>0)metaParts.push('ETA '+fmtDur(s.eta_sec));
  if(s.last_ts>0)metaParts.push('最新 '+fmtTS(s.last_ts)+' (lag '+s.lag_sec+'s)');
  if(j.manifest_error)metaParts.push('清单读取异常: '+j.manifest_error);
  el('progMeta').textContent=metaParts.join(' · ');

  var c=s.counts||{};
  el('sHit').textContent=c.HIT||0;
  el('sHitRate').textContent='命中率 '+(Number(s.hit_rate)||0).toFixed(2)+'%';
  el('sHitBytes').textContent=fmtBytes(s.hit_bytes||0);
  el('sQuotaRatio').textContent=lastQuotaFree>0?('占剩余空间 '+(((s.hit_bytes||0)/lastQuotaFree)*100).toFixed(2)+'%'):'总候选 '+fmtBytes(s.total_bytes||0);
  el('sMiss').textContent=c.MISS||0;
  el('sMissBytes').textContent=fmtBytes(s.miss_bytes||0);
  el('sTorrents').textContent=(s.torrents_with_hit||0)+' / '+(s.torrents_touched||0);
  el('sTotalTorrents').textContent='总种子 '+(s.total_torrents||0);
  el('sErr').textContent=c.ERROR||0;
  el('sSkip').textContent=c.SKIP||0;
  el('sSpeed').textContent=s.recent_speed_per_min>0?('近60个 '+s.recent_speed_per_min.toFixed(1)+' 个/分'):'速度 —';

  var eb=el('errBox');
  var es=s.errors_skips||[];
  if(es.length>0){
    eb.style.display='block';eb.textContent='';
    var title=document.createElement('strong');title.textContent='错误 / 跳过汇总：';eb.appendChild(title);
    es.forEach(function(it){
      var d=document.createElement('div');
      d.textContent=it.count+'x ['+it.status+']'+(it.errno?' errno='+it.errno:'')+(it.message?' '+it.message:'');
      eb.appendChild(d);
    });
  }else{
    eb.style.display='none';
  }

  var tb=el('recBody');tb.textContent='';
  var recs=s.recent||[];
  if(recs.length===0){
    var tr=document.createElement('tr');
    var td=document.createElement('td');td.colSpan=6;td.style.color='#64748b';td.textContent='暂无符合条件的记录';
    tr.appendChild(td);tb.appendChild(tr);
  }else{
    recs.forEach(function(rec){
      var tr=document.createElement('tr');
      var tdS=document.createElement('td');
      var tag=document.createElement('span');tag.className='tag '+(rec.status||'');tag.textContent=rec.status||'—';
      tdS.appendChild(tag);tr.appendChild(tdS);
      var tdSz=document.createElement('td');tdSz.className='mono';tdSz.textContent=fmtBytes(rec.size||0);tr.appendChild(tdSz);
      var tdF=document.createElement('td');tdF.className='path';tdF.textContent=rec.file||rec.content_md5||'—';tdF.title=rec.remote_path||'';tr.appendChild(tdF);
      var tdH=document.createElement('td');tdH.className='mono';tdH.textContent=(rec.info_hash||'').slice(0,10);tdH.title=rec.info_hash||'';tr.appendChild(tdH);
      var tdM=document.createElement('td');tdM.textContent=(rec.errno?('errno='+rec.errno+' '):'')+(rec.message||(rec.return_type?('rt='+rec.return_type):''));tr.appendChild(tdM);
      var tdT=document.createElement('td');tdT.className='mono';tdT.textContent=fmtTS(rec.timestamp);tr.appendChild(tdT);
      tb.appendChild(tr);
    });
  }

  var logs=j.log_tail||[];
  el('logOut').textContent=logs.length?logs.join('\n'):'（暂无日志输出）';
}

async function startProbe(){
  try{
    var body={limit:parseInt(el('pLimit').value||'0',10)||0,delay:el('pDelay').value.trim(),save_dir:el('pSaveDir').value.trim()};
    var r=await fetch('/api/probe/start',{method:'POST',headers:csrfH(),body:JSON.stringify(body)});
    var j=await r.json();
    if(!r.ok){toast('probeToast',j.error||'启动失败',true);return;}
    toast('probeToast','已启动秒传任务（PID '+j.process.pid+'）',false);
    loadStatus();
  }catch(e){toast('probeToast','请求失败: '+e,true);}
}
async function stopProbe(){
  try{
    var r=await fetch('/api/probe/stop',{method:'POST',headers:csrfH(),body:'{}'});
    var j=await r.json();
    if(!r.ok){toast('probeToast',j.error||'停止失败',true);return;}
    toast('probeToast','已停止任务（PID '+j.stopped_pid+'）',false);
    loadStatus();
  }catch(e){toast('probeToast','请求失败: '+e,true);}
}

async function exportShare(){
  try{
    var body={
      title:el('shTitle').value.trim(),
      pwd:el('shPwd').value.trim(),
      period:parseInt(el('shPeriod').value,10)||0,
      limit:parseInt(el('shLimit').value||'0',10)||0,
      no_share_api:el('shNoAPI').checked
    };
    var r=await fetch('/api/probe/export-share',{method:'POST',headers:csrfH(),body:JSON.stringify(body)});
    var j=await r.json();
    out('shareOut',j.share_text?(j.share_text+'\n\n清单文件：'+j.manifest_path):j);
    if(!r.ok){toast('shareToast',j.error||'导出失败',true);return;}
    lastShare=j;
    el('btnCopyShare').style.display=j.share_url?'inline-block':'none';
    toast('shareToast','已导出 '+j.count+' 个文件（'+fmtBytes(j.total_bytes)+'）',false);
  }catch(e){toast('shareToast','请求失败: '+e,true);}
}
function copyShareToSaveAnna(){
  if(!lastShare)return;
  el('shareurl').value=lastShare.share_url||'';
  el('pwd').value=lastShare.share_pwd||'';
  switchTab('saveanna');
}

async function loadAssets(){out('out',await (await fetch('/api/assets?site='+encodeURIComponent(el('site').value))).json());}
async function reg(){var r=await fetch('/api/saveanna/register',{method:'POST',headers:csrfH(),body:JSON.stringify({site_url:el('site').value})});var j=await r.json();if(j.key)el('key').value=j.key;out('out',j);}
async function fetchShares(){var r=await fetch('/api/saveanna/fetch',{method:'POST',headers:csrfH(),body:JSON.stringify({site_url:el('site').value,btih:el('btih').value})});out('out',await r.json());}
async function submitShare(){var r=await fetch('/api/saveanna/submit',{method:'POST',headers:csrfH(),body:JSON.stringify({site_url:el('site').value,key:el('key').value,btih:el('btih').value,share_url:el('shareurl').value,pwd:el('pwd').value,pan_dir:el('pandir').value})});out('out',await r.json());}

loadBaidu(false);
loadStatus();
syncPoll();
</script>
</body>
</html>`
