package main

import (
	"bufio"
	"context"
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
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"deadseed-rescue/internal/baidu"
	"deadseed-rescue/internal/saveanna"
	"deadseed-rescue/internal/share"
)

type webUIConfig struct {
	Addr                string
	AllowedSites        []string
	CookieFile          string
	ManifestPath        string
	DataRoot            string
	SaveDir             string
	StatePath           string
	PIDFile             string
	LogFile             string
	ShareDir            string
	ConfigFile          string
	QBURL               string
	SiteURL             string
	DefaultDelay        string
	DefaultLimit        int
	SeedManifestPath    string
	SeedStatePath       string
	SeedPIDFile         string
	SeedLogFile         string
	TorrentDir          string
	BackupDir           string
	StageDir            string
	PCSGoBin            string
	ExePath             string
	baiduBaseURLForTest string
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

func (mc *manifestCache) invalidate() {
	mc.mu.Lock()
	mc.path = ""
	mc.size = 0
	mc.modTime = time.Time{}
	mc.mu.Unlock()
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

func (pm *probeManager) setConfig(cfg webUIConfig) {
	pm.mu.Lock()
	pm.cfg = cfg
	pm.mu.Unlock()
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

func (bc *baiduStatusCache) set(snap baiduStatusSnapshot) {
	bc.mu.Lock()
	bc.snap = snap
	bc.expires = time.Now().Add(30 * time.Second)
	bc.mu.Unlock()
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
	if cfg.QBURL == "" {
		cfg.QBURL = "http://127.0.0.1:8080"
	}
	if cfg.SiteURL == "" && len(cfg.AllowedSites) > 0 {
		cfg.SiteURL = strings.TrimSpace(cfg.AllowedSites[0])
	}
	allowed := cfg.AllowedSites
	if cfg.SeedStatePath == "" {
		cfg.SeedStatePath = "state/baidu_rescue.jsonl"
	}
	if cfg.SeedPIDFile == "" {
		cfg.SeedPIDFile = "state/seed.pid"
	}
	if cfg.SeedLogFile == "" {
		cfg.SeedLogFile = "logs/baidu_rescue_full.log"
	}
	mc := &manifestCache{}
	seedMC := &manifestCache{}
	pm := &probeManager{cfg: cfg}
	sm := &seedManager{cfg: cfg}
	bc := &baiduStatusCache{}
	rt := &webUIRuntime{cfg: cfg, mc: mc, pm: pm, seed: sm, bc: bc, scan: &qbScanJob{}, browser: newBrowserLoginManager()}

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
	registerSetupRoutes(mux, rt, checkPost)
	registerSeedRoutes(mux, rt, seedMC, checkPost)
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
		cur := rt.getConfig()
		writeJSON(w, http.StatusOK, bc.get(cur.CookieFile, force))
	})

	mux.HandleFunc("/api/probe/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
			return
		}
		cur := rt.getConfig()
		q := r.URL.Query()
		tail, _ := strconv.Atoi(q.Get("tail"))
		ms, merr := mc.get(cur.ManifestPath)
		stats := computeProbeStats(cur.StatePath, ms, tail, q.Get("status"), q.Get("q"), time.Now().Unix())
		bduss, _ := baidu.LoadCookie(cur.CookieFile)
		resp := map[string]any{
			"process":  pm.status(),
			"stats":    stats,
			"log_tail": readLogTail(cur.LogFile, 30),
			"config": map[string]any{
				"manifest":          cur.ManifestPath,
				"data_root":         cur.DataRoot,
				"state":             cur.StatePath,
				"save_dir":          cur.SaveDir,
				"log_file":          cur.LogFile,
				"delay":             cur.DefaultDelay,
				"limit":             cur.DefaultLimit,
				"share_dir":         cur.ShareDir,
				"qb_url":            cur.QBURL,
				"site_url":          cur.SiteURL,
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
		cur := rt.getConfig()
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
			req.Delay = cur.DefaultDelay
		}
		if req.SaveDir == "" {
			req.SaveDir = cur.SaveDir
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
		cur := rt.getConfig()
		entries, err := share.LoadEntriesFromJSONL(cur.StatePath)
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
			c, err := makeBaidu(cur.CookieFile)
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
		outPath, sjErr := safeJoin(cur.ShareDir, fname)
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

func openSystemBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	case "darwin":
		cmd = exec.Command("open", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	return cmd.Start()
}

func findLocalPCSGo(baseDir string) string {
	names := []string{"BaiduPCS-Go"}
	if runtime.GOOS == "windows" {
		names = []string{"BaiduPCS-Go.exe", "BaiduPCS-Go"}
	}
	dirs := []string{baseDir, filepath.Join(baseDir, "bin")}
	for _, d := range dirs {
		for _, n := range names {
			p := filepath.Join(d, n)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		}
	}
	return ""
}

func listenLoopbackWithFallback(startPort, maxTries int) (net.Listener, string, error) {
	if maxTries <= 0 {
		maxTries = 16
	}
	var lastErr error
	for i := 0; i < maxTries; i++ {
		addr := fmt.Sprintf("127.0.0.1:%d", startPort+i)
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			return ln, addr, nil
		}
		lastErr = err
	}
	return nil, "", fmt.Errorf("no free loopback port in %d..%d: %w", startPort, startPort+maxTries-1, lastErr)
}

func serveWebUI(ln net.Listener, handler http.Handler, openBrowser bool, displayURL string) error {
	srv := &http.Server{Handler: handler}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()
	if openBrowser {
		go func() {
			time.Sleep(250 * time.Millisecond)
			if err := openSystemBrowser(displayURL); err != nil {
				fmt.Fprintf(os.Stderr, "提示：自动打开浏览器失败（%v），请手动访问 %s\n", err, displayURL)
			}
		}()
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-sigCh:
		fmt.Println("\n正在退出 deadseed-rescue...")
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		return nil
	}
}

func runInteractiveDoubleClick() error {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if dir != "" && dir != "." {
			_ = os.Chdir(dir)
		}
	}
	cwd, _ := os.Getwd()
	ln, addr, err := listenLoopbackWithFallback(18920, 16)
	if err != nil {
		return err
	}
	displayURL := "http://" + addr
	tokBytes := make([]byte, 32)
	if _, err := rand.Read(tokBytes); err != nil {
		_ = ln.Close()
		return err
	}
	csrfToken := hex.EncodeToString(tokBytes)

	cfg := webUIConfig{
		Addr:             addr,
		AllowedSites:     []string{saveanna.DefaultBaseURL},
		CookieFile:       "baidu_cookie.txt",
		ManifestPath:     "candidates.json",
		SaveDir:          saveanna.DefaultPanDir,
		StatePath:        filepath.Join("state", "probe.jsonl"),
		PIDFile:          filepath.Join("state", "probe.pid"),
		LogFile:          filepath.Join("logs", "probe_full.log"),
		ShareDir:         "shares",
		ConfigFile:       filepath.Join("state", "webui_config.json"),
		QBURL:            "http://127.0.0.1:8080",
		DefaultDelay:     "800ms",
		SeedStatePath:    filepath.Join("state", "baidu_rescue.jsonl"),
		SeedPIDFile:      filepath.Join("state", "seed.pid"),
		SeedLogFile:      filepath.Join("logs", "baidu_rescue_full.log"),
		PCSGoBin:         findLocalPCSGo(cwd),
		SeedManifestPath: "",
	}
	if pc, err := loadPersistedUIConfig(cfg.ConfigFile); err == nil {
		if pc.ManifestPath != "" {
			cfg.ManifestPath = pc.ManifestPath
		}
		if pc.DataRoot != "" {
			cfg.DataRoot = pc.DataRoot
		}
		if pc.SaveDir != "" {
			cfg.SaveDir = pc.SaveDir
		}
		if pc.Delay != "" {
			cfg.DefaultDelay = pc.Delay
		}
		if pc.Limit != nil {
			cfg.DefaultLimit = *pc.Limit
		}
		if pc.QBURL != "" {
			cfg.QBURL = pc.QBURL
		}
		if pc.SiteURL != "" {
			cfg.SiteURL = pc.SiteURL
		}
	}
	if _, err := os.Stat("download_manifest.json"); err == nil {
		cfg.SeedManifestPath = "download_manifest.json"
	}

	cookieStatus := "未配置（打开网页后按向导一键登录）"
	if bduss, _ := baidu.LoadCookie(cfg.CookieFile); bduss != "" {
		cookieStatus = "已检测到"
	}
	pcsStatus := "未检测到（可选：将 BaiduPCS-Go 放到同目录或 bin\\ 下）"
	if cfg.PCSGoBin != "" {
		pcsStatus = cfg.PCSGoBin
	}

	fmt.Println("============================================================")
	fmt.Printf("  deadseed-rescue %s  正在运行\n", version)
	fmt.Println("============================================================")
	fmt.Printf("  控制台地址 : %s\n", displayURL)
	fmt.Printf("  工作目录   : %s\n", cwd)
	fmt.Printf("  百度登录   : %s\n", cookieStatus)
	fmt.Printf("  BaiduPCS-Go: %s\n", pcsStatus)
	fmt.Println("------------------------------------------------------------")
	fmt.Println("  请保持本终端窗口打开（开着终端 = 软件正在运行）")
	fmt.Println("  关闭本窗口或按 Ctrl+C 即可停止控制台")
	fmt.Println("  命令行帮助 : deadseed-rescue help")
	fmt.Println("============================================================")
	return serveWebUI(ln, newWebUIMux(cfg, csrfToken), true, displayURL)
}

func cmdWebUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:18920", "Listen address")
	openBrowser := fs.Bool("open", false, "Automatically open default browser after startup")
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
	configFile := fs.String("config", "state/webui_config.json", "Persistent non-secret Web UI config file")
	qbURL := fs.String("qb-url", "http://127.0.0.1:8080", "Default qBittorrent WebUI URL for setup wizard")
	seedManifest := fs.String("seed-manifest", "", "Optional download manifest JSON for seed rescue tab")
	seedState := fs.String("seed-state", "state/baidu_rescue.jsonl", "Seed rescue JSONL ledger path")
	seedPIDFile := fs.String("seed-pid-file", "state/seed.pid", "Seed rescue PID file path")
	seedLogFile := fs.String("seed-log-file", "logs/baidu_rescue_full.log", "Seed rescue log file path")
	torrentDir := fs.String("torrent-dir", "", "Directory with <hash>.torrent for seed verification")
	backupDir := fs.String("backup-dir", "", "Optional backup directory before --replace")
	stageDir := fs.String("stage-dir", "", "Optional staging directory for seed downloads")
	pcsgoBin := fs.String("pcsgo-bin", "", "Optional BaiduPCS-Go binary path for seed downloads")
	_ = fs.Parse(args)

	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	tokBytes := make([]byte, 32)
	if _, err := rand.Read(tokBytes); err != nil {
		return err
	}
	csrfToken := hex.EncodeToString(tokBytes)

	if !isLoopbackAddr(*addr) {
		fmt.Fprintf(os.Stderr, "SECURITY WARNING: --addr %s is not loopback; WebUI (with CSRF token) will be network-accessible.\n", *addr)
	}
	cfg := webUIConfig{
		Addr:             *addr,
		AllowedSites:     strings.Split(*allowedSite, ","),
		CookieFile:       *cookieFile,
		ManifestPath:     *manifest,
		DataRoot:         *dataRoot,
		SaveDir:          *saveDir,
		StatePath:        *statePath,
		PIDFile:          *pidFile,
		LogFile:          *logFile,
		ShareDir:         *shareDir,
		ConfigFile:       *configFile,
		QBURL:            *qbURL,
		DefaultDelay:     *delay,
		DefaultLimit:     *limit,
		SeedManifestPath: *seedManifest,
		SeedStatePath:    *seedState,
		SeedPIDFile:      *seedPIDFile,
		SeedLogFile:      *seedLogFile,
		TorrentDir:       *torrentDir,
		BackupDir:        *backupDir,
		StageDir:         *stageDir,
		PCSGoBin:         *pcsgoBin,
	}
	if pc, err := loadPersistedUIConfig(*configFile); err == nil {
		if !explicit["manifest"] && pc.ManifestPath != "" {
			cfg.ManifestPath = pc.ManifestPath
		}
		if !explicit["data-root"] && pc.DataRoot != "" {
			cfg.DataRoot = pc.DataRoot
		}
		if !explicit["save-dir"] && pc.SaveDir != "" {
			cfg.SaveDir = pc.SaveDir
		}
		if !explicit["delay"] && pc.Delay != "" {
			cfg.DefaultDelay = pc.Delay
		}
		if !explicit["limit"] && pc.Limit != nil {
			cfg.DefaultLimit = *pc.Limit
		}
		if !explicit["qb-url"] && pc.QBURL != "" {
			cfg.QBURL = pc.QBURL
		}
		if pc.SiteURL != "" {
			cfg.SiteURL = pc.SiteURL
		}
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	displayAddr := *addr
	if host, port, err := net.SplitHostPort(*addr); err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		displayAddr = "127.0.0.1:" + port
	}
	displayURL := "http://" + displayAddr
	fmt.Printf("Deadseed Rescue Go %s Web UI listening on http://%s\n", version, *addr)
	fmt.Println("保持本终端窗口打开即表示软件正在运行；按 Ctrl+C 或关闭窗口退出。")
	return serveWebUI(ln, newWebUIMux(cfg, csrfToken), *openBrowser, displayURL)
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
.warnbox{background:#fef3c7;border:1px solid #fcd34d;border-radius:8px;padding:10px 12px;margin-bottom:12px;font-size:12px;color:#92400e}
.okbox{background:#ecfdf5;border:1px solid #6ee7b7;border-radius:8px;padding:10px 12px;margin-bottom:12px;font-size:12px;color:#065f46}
.tab-badge{display:inline-block;margin-left:6px;padding:1px 7px;border-radius:999px;font-size:11px;font-weight:700;background:#fef3c7;color:#92400e}
.tab-badge.ok{background:#d1fae5;color:#065f46}
.tab.active .tab-badge{background:rgba(255,255,255,.22);color:#fff}
.stepper{display:grid;grid-template-columns:repeat(5,1fr);gap:8px;margin-bottom:14px}
@media(max-width:760px){.stepper{grid-template-columns:repeat(2,1fr)}}
.step-item{display:flex;align-items:center;gap:8px;padding:9px 10px;border:1px solid var(--line);border-radius:10px;background:#fff;cursor:pointer;text-align:left;color:#334155}
.step-item:hover{background:#f8fafc}
.step-item.active{border-color:var(--pri);background:#eff6ff;color:#1e3a8a}
.step-item.done{border-color:#6ee7b7;background:#ecfdf5;color:#065f46}
.step-num{width:24px;height:24px;border-radius:50%;display:inline-flex;align-items:center;justify-content:center;font-weight:700;font-size:12px;flex-shrink:0;background:#e2e8f0;color:#334155}
.step-item.active .step-num{background:var(--pri);color:#fff}
.step-item.done .step-num{background:var(--ok);color:#fff}
.step-title{font-size:12px;font-weight:600;line-height:1.25}
.wiz-pane{display:none}.wiz-pane.active{display:block}
.guide-list{margin:8px 0 12px;padding-left:20px;font-size:13px;line-height:1.7;color:#334155}
.guide-list code{background:#f1f5f9;padding:1px 5px;border-radius:4px;font-family:ui-monospace,Consolas,monospace;font-size:12px}
textarea{width:100%;padding:8px 10px;border:1px solid #cbd5e1;border-radius:7px;font-size:12px;font-family:ui-monospace,Consolas,monospace;background:#fff;color:var(--ink);resize:vertical}
textarea:focus{outline:2px solid #93c5fd;border-color:var(--pri)}
.mode-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(240px,1fr));gap:12px}
.mode-card{border:1px solid var(--line);border-radius:10px;padding:14px;background:#f8fafc;display:flex;flex-direction:column;gap:8px}
.mode-card h4{margin:0;font-size:14px}
.mode-card p{margin:0;font-size:12px;color:#475569;line-height:1.55;flex:1}
.check-row{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:9px 12px;border:1px solid var(--line);border-radius:8px;margin-bottom:8px;font-size:13px;background:#f8fafc;flex-wrap:wrap}
.wiz-nav{display:flex;justify-content:space-between;align-items:center;gap:8px;margin-top:14px;padding-top:12px;border-top:1px solid var(--line);flex-wrap:wrap}
.preset-row{display:flex;gap:6px;flex-wrap:wrap;margin-top:6px}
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
  <button class="tab" data-tab="setup" onclick="switchTab('setup')">设置向导<span id="setupTabBadge" class="tab-badge">检查中</span></button>
  <button class="tab active" data-tab="probe" onclick="switchTab('probe')">秒传命中（闪传获取）</button>
  <button class="tab" data-tab="seed" onclick="switchTab('seed')">下载校验做种</button>
  <button class="tab" data-tab="share" onclick="switchTab('share')">生成分享链接</button>
  <button class="tab" data-tab="saveanna" onclick="switchTab('saveanna')">101.saveanna.ru 联动</button>
</div>

<section id="tab-setup" class="panel">
  <div class="stepper">
    <button type="button" class="step-item active" data-step="1" onclick="goStep(1)"><span class="step-num" id="sn1">1</span><span class="step-title">登录百度网盘</span></button>
    <button type="button" class="step-item" data-step="2" onclick="goStep(2)"><span class="step-num" id="sn2">2</span><span class="step-title">准备死种清单</span></button>
    <button type="button" class="step-item" data-step="3" onclick="goStep(3)"><span class="step-num" id="sn3">3</span><span class="step-title">目录与参数确认</span></button>
    <button type="button" class="step-item" data-step="4" onclick="goStep(4)"><span class="step-num" id="sn4">4</span><span class="step-title">选择使用模式</span></button>
    <button type="button" class="step-item" data-step="5" onclick="goStep(5)"><span class="step-num" id="sn5">5</span><span class="step-title">完成与启动</span></button>
  </div>

  <div class="card wiz-pane active" id="wiz-1">
    <h3>第 1 步：登录百度网盘（自动打开网页抓取 Cookie）</h3>
    <div id="wLanWarn" class="warnbox" style="display:none">提示：当前 Web UI 绑定在非回环地址（HTTP 明文），建议仅在可信局域网或 Tailscale 内填写 Cookie。</div>
    <div id="wCookieState" class="okbox" style="display:none"></div>
    <div class="card" style="background:#eff6ff;border-color:#bfdbfe;margin-bottom:12px">
      <h3 style="font-size:14px;color:#1e3a8a;margin-bottom:6px">方式 A（推荐）：自动打开百度网盘网页，登录后自动获取</h3>
      <p style="margin:0 0 10px;font-size:12px;color:#1e40af;line-height:1.55">将弹出一个<strong>完全独立</strong>的临时浏览器窗口打开 <code>https://pan.baidu.com/</code>（不影响你日常浏览器数据）。你在窗口里用手机扫码、短信或密码登录后，程序会按 BaiduPCS-Go 规则自动提取 <code>.baidu.com</code> 的 <code>BDUSS</code> 与 <code>pan.baidu.com</code> 下的 <code>STOKEN</code>，校验通过后保存并自动关闭窗口。</p>
      <div class="btns">
        <button id="btnBrowserLogin" onclick="wizardStartBrowserLogin()">自动打开百度网盘网页登录</button>
        <button id="btnBrowserCancel" class="danger" style="display:none" onclick="wizardCancelBrowserLogin()">取消 / 关闭登录窗口</button>
        <button class="ghost" onclick="loadSetup(true)">重新检测当前登录态</button>
      </div>
      <div id="wBrowserStatus" style="margin-top:8px;font-size:12px;color:#1e3a8a"></div>
    </div>
    <details style="border:1px solid var(--line);border-radius:10px;padding:10px 14px;background:#f8fafc">
      <summary style="cursor:pointer;font-size:13px;font-weight:600;color:#334155">方式 B（无头 NAS / 手动兜底）：手动粘贴 Cookie 或 BDUSS / STOKEN</summary>
      <ol class="guide-list" style="margin-top:10px">
        <li>在浏览器打开并登录 <code>https://pan.baidu.com/</code>。</li>
        <li>按 <code>F12</code> 打开开发者工具，切换到 <code>Network</code>（网络）或 <code>Application</code> → <code>Cookies</code>。</li>
        <li>复制 <code>pan.baidu.com</code> 请求头里的整段 <code>Cookie</code>（需包含 <code>BDUSS</code> 和 <code>STOKEN</code>），粘贴到下面输入框即可。</li>
      </ol>
      <label for="wCookieRaw">粘贴整段 Cookie（推荐）</label>
      <textarea id="wCookieRaw" rows="3" placeholder="BDUSS=xxxx; STOKEN=yyyy; ..."></textarea>
      <div class="row" style="margin-top:8px">
        <div><label for="wBDUSS">或单独填写 BDUSS</label><input id="wBDUSS" type="password" placeholder="仅在未粘贴整段 Cookie 时使用"></div>
        <div><label for="wSTOKEN">或单独填写 STOKEN</label><input id="wSTOKEN" type="password" placeholder="建议一并填写，用于分享与转存"></div>
      </div>
      <div class="btns" style="margin-top:12px">
        <button onclick="wizardSaveCookie()">验证并保存 Cookie</button>
      </div>
    </details>
    <div id="wToast1" class="toast"></div>
    <div class="wiz-nav">
      <span style="font-size:12px;color:#64748b">仅保存于服务端 <code>0600</code> 权限文件，网页不会回显凭据</span>
      <button class="alt" onclick="goStep(2)">下一步：准备死种清单 →</button>
    </div>
  </div>

  <div class="card wiz-pane" id="wiz-2">
    <h3>第 2 步：准备死种候选清单（candidates.json）</h3>
    <div id="wManifestState" class="okbox" style="display:none"></div>
    <div class="card" style="background:#f8fafc;margin-bottom:12px">
      <h3 style="font-size:14px">方式 A：连接 qBittorrent 自动扫描生成清单</h3>
      <div class="controls" style="grid-template-columns:repeat(auto-fit,minmax(170px,1fr))">
        <div><label for="wQBURL">qBittorrent WebUI 地址</label><input id="wQBURL" value="http://127.0.0.1:8080"></div>
        <div><label for="wQBUser">用户名（未开启验证可留空）</label><input id="wQBUser" autocomplete="off"></div>
        <div><label for="wQBPass">密码（不落盘保存）</label><input id="wQBPass" type="password" autocomplete="off"></div>
        <div><label for="wWorkers">并发数 workers</label><input id="wWorkers" type="number" min="1" max="32" value="8"></div>
      </div>
      <div class="row" style="margin-top:8px">
        <div><label for="wScanManifest">输出清单路径</label><input id="wScanManifest" value="candidates.json"></div>
        <div><label for="wScanHashes">仅扫描指定 BTIH（可选，逗号分隔）</label><input id="wScanHashes" placeholder="留空扫描全部"></div>
      </div>
      <div class="btns" style="margin-top:10px">
        <button class="ghost" onclick="wizardTestQB()">测试 qBittorrent 连接</button>
        <button id="btnQBScan" onclick="wizardStartScan()">开始扫描生成清单</button>
      </div>
      <div id="wScanStatus" style="margin-top:8px;font-size:12px;color:#334155"></div>
    </div>
    <div class="card" style="background:#f8fafc;margin-bottom:0">
      <h3 style="font-size:14px">方式 B：直接使用已有清单文件</h3>
      <div class="row" style="align-items:end">
        <div><label for="wManifestPath">已有清单路径（.json）</label><input id="wManifestPath" value="candidates.json"></div>
        <div style="flex:0 0 auto"><button class="alt" onclick="wizardSaveManifestPath()">应用此清单路径</button></div>
      </div>
    </div>
    <div id="wToast2" class="toast"></div>
    <div class="wiz-nav">
      <button class="ghost" onclick="goStep(1)">← 上一步</button>
      <button class="alt" onclick="goStep(3)">下一步：确认目录与参数 →</button>
    </div>
  </div>

  <div class="card wiz-pane" id="wiz-3">
    <h3>第 3 步：确认本地残片目录与运行参数</h3>
    <div id="wPreflight"></div>
    <div class="controls" style="grid-template-columns:repeat(auto-fit,minmax(190px,1fr));margin-top:10px">
      <div><label for="wDataRoot">本地残片根目录 data_root（留空用清单内路径）</label><input id="wDataRoot" placeholder="如 D:\BTData 或 /vol1/1000/annas-archive-seed"></div>
      <div><label for="wSaveDir">百度网盘保存目录 save_dir</label><input id="wSaveDir" value="/deadseed_rescue"></div>
      <div><label for="wDelay">请求间隔 delay</label><input id="wDelay" value="800ms"><div class="preset-row"><button type="button" class="pill" onclick="setDelayPreset('400ms')">400ms 较快</button><button type="button" class="pill" onclick="setDelayPreset('800ms')">800ms 稳妥</button><button type="button" class="pill" onclick="setDelayPreset('1500ms')">1500ms 保守</button></div></div>
      <div><label for="wLimit">默认处理数量 limit（0=全量）</label><input id="wLimit" type="number" min="0" value="0"></div>
    </div>
    <div class="btns" style="margin-top:12px">
      <button onclick="wizardSavePaths()">保存并重新抽检</button>
      <button id="btnTrial20" class="alt" onclick="wizardTrial20()">先试跑 20 个验证命中率</button>
    </div>
    <div id="wToast3" class="toast"></div>
    <div class="wiz-nav">
      <button class="ghost" onclick="goStep(2)">← 上一步</button>
      <button class="alt" onclick="goStep(4)">下一步：选择使用模式 →</button>
    </div>
  </div>

  <div class="card wiz-pane" id="wiz-4">
    <h3>第 4 步：选择使用模式（可选对接 101.saveanna.ru）</h3>
    <div class="mode-grid">
      <div class="mode-card">
        <h4>模式 A：全量秒传获取入盘</h4>
        <p>把命中的死种文件通过百度闪传（precreate）直接保存到网盘 <code>/deadseed_rescue</code>，零本地写入、不改原始残片，随时可断点续传。</p>
        <button onclick="switchTab('probe')">前往秒传控制台</button>
      </div>
      <div class="mode-card">
        <h4>模式 B：生成并分发分享链接</h4>
        <p>从已命中的记录批量生成百度分享链接、提取码与不含账号信息的 <code>.deadseed.json</code> 清单，方便他人用自己账号转存。</p>
        <button class="alt" onclick="switchTab('share')">前往生成分享链接</button>
      </div>
      <div class="mode-card">
        <h4>模式 C：对接 101.saveanna.ru</h4>
        <p>查询已通过审核的网盘替代链接，或提交你生成的百度分享链接。无需邮箱/验证码，可匿名提交，也可一键注册站点密钥管理历史分享。</p>
        <div class="btns">
          <button class="ghost" onclick="wizardRegisterSite()">一键注册站点密钥</button>
          <button class="alt" onclick="switchTab('saveanna')">前往站点联动</button>
        </div>
      </div>
    </div>
    <div id="wToast4" class="toast"></div>
    <div class="wiz-nav">
      <button class="ghost" onclick="goStep(3)">← 上一步</button>
      <button class="alt" onclick="goStep(5)">下一步：完成与总览 →</button>
    </div>
  </div>

  <div class="card wiz-pane" id="wiz-5">
    <h3>第 5 步：设置完成总览</h3>
    <div id="wSummary"></div>
    <div class="btns" style="margin-top:14px">
      <button id="btnWizRunAll" onclick="wizardStartFull()">启动全量秒传（limit=0）</button>
      <button class="alt" onclick="switchTab('probe')">进入秒传控制台</button>
      <button class="ghost" onclick="goStep(1)">重新从第 1 步检查</button>
    </div>
    <div id="wToast5" class="toast"></div>
    <div class="wiz-nav">
      <button class="ghost" onclick="goStep(4)">← 上一步</button>
      <span style="font-size:12px;color:#64748b">随时可点击顶部「设置向导」修改参数或更换 Cookie</span>
    </div>
  </div>
</section>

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

<section id="tab-seed" class="panel">
  <div class="card">
    <h3>下载校验与回写做种（兼容 BaiduPCS-Go + 流式 MD5 + 内部片 SHA1 + 熔断）</h3>
    <div id="sdMeta" class="meta">配置加载中…</div>
    <div class="controls" style="grid-template-columns:repeat(auto-fit,minmax(160px,1fr))">
      <div><label for="sdLimit">本次数量 limit（0=全量）</label><input id="sdLimit" type="number" min="0" value="0"></div>
      <div><label for="sdMaxErr">连续错误熔断阈值</label><input id="sdMaxErr" type="number" min="0" value="10"></div>
      <div style="display:flex;flex-direction:column;gap:6px;font-size:12px">
        <label class="chk"><input type="checkbox" id="sdSkipPre" checked>跳过秒传（直下网盘已有文件）</label>
        <label class="chk"><input type="checkbox" id="sdReplace" checked>校验通过后备份并原子替换</label>
        <label class="chk"><input type="checkbox" id="sdRecheck" checked>按种子触发 qBittorrent recheck</label>
      </div>
      <div class="btns">
        <button id="btnSeedStart" onclick="startSeed()">启动 / 续传下载</button>
        <button id="btnSeedStop" class="danger" onclick="stopSeed()">停止下载</button>
        <button class="ghost" onclick="loadSeedStatus()">刷新</button>
      </div>
    </div>
    <div id="sdToast" class="toast"></div>
  </div>
  <div class="card">
    <div class="prog-head">
      <div class="prog-big" id="sdProgText">0 / 0 (0.00%)</div>
      <div class="prog-sub" id="sdProgMeta">等待数据…</div>
    </div>
    <div class="bar-wrap"><div class="bar-fill" id="sdBarFill"></div></div>
    <div class="grid">
      <div class="stat hit"><div class="k">已救活（RESCUED）</div><div class="v" id="sdRescued">0</div><div class="s" id="sdRescuedBytes">0 GB</div></div>
      <div class="stat"><div class="k">已救活种子数</div><div class="v" id="sdTorrents">0</div><div class="s" id="sdTotalTorrents">总种子 0</div></div>
      <div class="stat err"><div class="k">错误（ERROR）</div><div class="v" id="sdErr">0</div><div class="s" id="sdCB">熔断：正常</div></div>
      <div class="stat skip"><div class="k">下载速率</div><div class="v" id="sdRate">—</div><div class="s" id="sdSpeed">文件/分钟 —</div></div>
    </div>
    <div id="sdErrBox" class="errbox" style="display:none"></div>
  </div>
  <div class="card">
    <div class="toolbar">
      <div class="toolbar-left">
        <strong style="margin-right:4px">最近救援记录</strong>
        <button class="pill active" data-sdst="ALL" onclick="setSeedFilter('ALL')">全部</button>
        <button class="pill" data-sdst="RESCUED" onclick="setSeedFilter('RESCUED')">RESCUED</button>
        <button class="pill" data-sdst="ERROR" onclick="setSeedFilter('ERROR')">ERROR</button>
      </div>
      <div class="toolbar-right">
        <input id="sdQ" placeholder="搜索文件名 / MD5 / BTIH" style="width:200px" oninput="loadSeedStatus()">
      </div>
    </div>
    <div class="table-wrap" style="max-height:380px">
      <table>
        <thead><tr><th>状态</th><th>大小</th><th>文件</th><th>内部片 SHA1</th><th>信息</th><th>时间</th></tr></thead>
        <tbody id="sdBody"><tr><td colspan="6" style="color:#64748b">加载中…</td></tr></tbody>
      </table>
    </div>
  </div>
  <div class="card">
    <h3>下载日志尾</h3>
    <pre id="sdLogOut">（暂无日志输出）</pre>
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
var curSeedFilter='ALL';
var pollTimer=null;
var filterTimer=null;
var scanTimer=null;
var blTimer=null;
var cfgLoaded=false;
var setupAutoDone=false;
var curStep=1;
var lastQuotaFree=0;
var lastShare=null;
var lastSetup=null;
var lastProcRunning=false;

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
function goStep(n){
  curStep=n;
  var items=document.querySelectorAll('.step-item');
  for(var i=0;i<items.length;i++){
    var s=parseInt(items[i].getAttribute('data-step'),10);
    items[i].classList.toggle('active',s===n);
  }
  var panes=document.querySelectorAll('.wiz-pane');
  for(var j=0;j<panes.length;j++)panes[j].classList.toggle('active',panes[j].id==='wiz-'+n);
}
function setDelayPreset(v){el('wDelay').value=v;}
function makeCheckRow(label,val,ok,warn){
  var row=document.createElement('div');row.className='check-row';
  var left=document.createElement('div');
  var tag=document.createElement('span');
  tag.className='tag '+(ok?'HIT':(warn?'SKIP':'ERROR'));
  tag.textContent=ok?'已就绪':(warn?'建议检查':'待配置');
  left.appendChild(tag);
  left.appendChild(document.createTextNode('  '+label));
  var right=document.createElement('span');right.style.fontFamily='ui-monospace,Consolas,monospace';right.style.fontSize='12px';right.textContent=val;
  row.appendChild(left);row.appendChild(right);
  return row;
}
async function loadSetup(force){
  try{
    var r=await fetch('/api/setup/status'+(force?'?refresh=1':''));
    var j=await r.json();
    lastSetup=j;
    renderSetup(j);
    if(!setupAutoDone){
      setupAutoDone=true;
      if(!j.complete){
        switchTab('setup');
        goStep(j.next_step||1);
      }
    }
  }catch(e){}
}
function renderSetup(j){
  var badge=el('setupTabBadge');
  if(j.complete){badge.textContent='已就绪';badge.className='tab-badge ok';}
  else{badge.textContent='待设置 '+(j.completed_steps||0)+'/'+(j.required_steps||3);badge.className='tab-badge';}

  var ck=j.cookie||{}, mf=j.manifest||{}, pa=j.paths||{}, sa=j.saveanna||{};
  el('wLanWarn').style.display=j.loopback_only?'none':'block';

  var stepDone={1:!!ck.ok,2:!!mf.ok,3:!!pa.ok,4:!!j.complete,5:!!j.complete};
  var items=document.querySelectorAll('.step-item');
  for(var i=0;i<items.length;i++){
    var s=parseInt(items[i].getAttribute('data-step'),10);
    items[i].classList.toggle('done',!!stepDone[s]&&s!==curStep);
    var num=el('sn'+s);
    if(num)num.textContent=stepDone[s]?'✓':String(s);
  }

  var cs=el('wCookieState');
  if(ck.ok){
    cs.style.display='block';
    cs.textContent='当前已登录：'+(ck.uname||('uk='+ck.uk))+(ck.stoken?'（含 STOKEN）':'（无 STOKEN，分享/转存可能受限）')+(ck.quota_total?(' · 剩余 '+fmtBytes(ck.quota_free)+' / '+fmtBytes(ck.quota_total)):'');
  }else{
    cs.style.display='none';
  }

  var ms=el('wManifestState');
  if(mf.ok){
    ms.style.display='block';
    ms.textContent='当前清单就绪：'+mf.path+' · 共 '+mf.total+' 个文件 / '+mf.total_torrents+' 个种子 / '+fmtBytes(mf.total_bytes);
  }else{
    ms.style.display='none';
  }

  if(el('wScanManifest').dataset.dirty!=='1'&&mf.path)el('wScanManifest').value=mf.path;
  if(el('wManifestPath').dataset.dirty!=='1'&&mf.path)el('wManifestPath').value=mf.path;
  if(el('wQBURL').dataset.dirty!=='1'&&pa.qb_url)el('wQBURL').value=pa.qb_url;
  if(el('wDataRoot').dataset.dirty!=='1')el('wDataRoot').value=pa.data_root||'';
  if(el('wSaveDir').dataset.dirty!=='1'&&pa.save_dir)el('wSaveDir').value=pa.save_dir;
  if(el('wDelay').dataset.dirty!=='1'&&pa.delay)el('wDelay').value=pa.delay;
  if(el('wLimit').dataset.dirty!=='1'&&pa.limit!==undefined)el('wLimit').value=pa.limit;

  var sc=mf.scan||{};
  var ss=el('wScanStatus');
  if(sc.running){
    el('btnQBScan').disabled=true;
    ss.textContent='正在扫描 qBittorrent 死种并写入 '+sc.manifest_path+' …（请稍候）';
    if(!scanTimer)scanTimer=setTimeout(function(){scanTimer=null;loadSetup(false);},2000);
  }else{
    el('btnQBScan').disabled=false;
    if(sc.error)ss.textContent='上次扫描失败：'+sc.error;
    else if(sc.finished_at)ss.textContent='上次扫描完成：共发现 '+sc.count+' 个可救候选文件，已写入 '+sc.manifest_path;
    else ss.textContent='';
  }

  var pf=el('wPreflight');pf.textContent='';
  var smp=pa.sample||{};
  var smpTxt=smp.checked>0?(smp.found+'/'+smp.checked+' 个抽检文件存在'+(smp.first_missing?'（缺失示例：'+smp.first_missing+'）':'')):'尚未抽检（请先完成第 2 步）';
  pf.appendChild(makeCheckRow('百度网盘剩余空间 vs 清单总大小',ck.ok?('剩余 '+fmtBytes(ck.quota_free)+' / 需要 '+fmtBytes(mf.total_bytes)): '请先登录百度网盘',!!ck.ok&&!!pa.enough_space,!!ck.ok&&!pa.enough_space));
  pf.appendChild(makeCheckRow('候选清单文件',mf.ok?(mf.total+' 个文件'):(mf.error||'未找到清单'),!!mf.ok,false));
  pf.appendChild(makeCheckRow('本地残片目录抽检',smpTxt,smp.checked>0&&smp.missing===0,smp.checked>0&&smp.found>0&&smp.missing>0));

  var sum=el('wSummary');sum.textContent='';
  sum.appendChild(makeCheckRow('1. 百度网盘 Cookie',ck.ok?((ck.uname||('uk='+ck.uk))+' · 剩余 '+fmtBytes(ck.quota_free)):(ck.error||'未配置'),!!ck.ok,false));
  sum.appendChild(makeCheckRow('2. 死种候选清单',mf.ok?(mf.path+' ('+mf.total+' 个 / '+fmtBytes(mf.total_bytes)+')'):'未就绪',!!mf.ok,false));
  sum.appendChild(makeCheckRow('3. 目录与参数',pa.save_dir+' · delay='+pa.delay+' · '+(smp.checked>0?('抽检 '+smp.found+'/'+smp.checked):'未抽检'),!!pa.ok,false));
  sum.appendChild(makeCheckRow('4. 101.saveanna.ru（可选）',(sa.site_url||'https://101.saveanna.ru')+' · 目录 '+(sa.default_pan_dir||'/deadseed_rescue'),true,false));
  el('btnWizRunAll').disabled=!j.complete||lastProcRunning;
}
async function loadBrowserLogin(){
  try{
    var r=await fetch('/api/setup/browser-login/status');
    var j=await r.json();
    var btn=el('btnBrowserLogin');
    var cancelBtn=el('btnBrowserCancel');
    var st=el('wBrowserStatus');
    if(!j.available){
      btn.disabled=true;
      cancelBtn.style.display='none';
      if(!j.loopback_only)st.textContent='当前为非本机回环访问，出于安全限制已禁用远程弹窗，请展开下方「方式 B」手动粘贴 Cookie。';
      else st.textContent='本机未检测到 Edge / Chrome 浏览器，请展开下方「方式 B」手动粘贴 Cookie。';
      return;
    }
    btn.disabled=!!j.running;
    btn.textContent=j.running?'等待登录中…':('自动打开 '+j.browser_name+' 登录百度网盘');
    cancelBtn.style.display=j.running?'inline-block':'none';
    if(j.state==='success'){
      st.textContent='✓ '+(j.message||'登录成功')+'：'+(j.uname||('uk='+j.uk))+(j.quota_total?(' · 剩余 '+fmtBytes(j.quota_free)):'');
      toast('wToast1','已自动获取并验证保存 Cookie：'+(j.uname||('uk='+j.uk)),false);
      await loadBaidu(true);
      await loadSetup(false);
      return;
    }
    if(j.error)st.textContent='✗ '+j.error;
    else st.textContent=j.message||'';
    if(j.running){
      if(blTimer)clearTimeout(blTimer);
      blTimer=setTimeout(function(){blTimer=null;loadBrowserLogin();},1200);
    }
  }catch(e){}
}
async function wizardStartBrowserLogin(){
  try{
    el('wToast1').className='toast';
    var r=await fetch('/api/setup/browser-login/start',{method:'POST',headers:csrfH(),body:'{}'});
    var j=await r.json();
    if(!r.ok){toast('wToast1',j.error||'启动失败',true);return;}
    loadBrowserLogin();
  }catch(e){toast('wToast1','请求失败: '+e,true);}
}
async function wizardCancelBrowserLogin(){
  try{
    await fetch('/api/setup/browser-login/cancel',{method:'POST',headers:csrfH(),body:'{}'});
    if(blTimer){clearTimeout(blTimer);blTimer=null;}
    setTimeout(loadBrowserLogin,300);
  }catch(e){}
}
async function wizardSaveCookie(){
  try{
    var r=await fetch('/api/setup/cookie',{method:'POST',headers:csrfH(),body:JSON.stringify({cookie:el('wCookieRaw').value.trim(),bduss:el('wBDUSS').value.trim(),stoken:el('wSTOKEN').value.trim()})});
    var j=await r.json();
    if(!r.ok){toast('wToast1',j.error||'验证失败',true);return;}
    el('wCookieRaw').value='';el('wBDUSS').value='';el('wSTOKEN').value='';
    toast('wToast1','验证成功并已保存：'+(j.uname||('uk='+j.uk))+'（剩余 '+fmtBytes(j.quota_free)+'）',false);
    await loadBaidu(true);
    await loadSetup(false);
  }catch(e){toast('wToast1','请求失败: '+e,true);}
}
async function wizardTestQB(){
  try{
    var r=await fetch('/api/setup/qb-test',{method:'POST',headers:csrfH(),body:JSON.stringify({qb_url:el('wQBURL').value.trim(),qb_user:el('wQBUser').value.trim(),qb_pass:el('wQBPass').value})});
    var j=await r.json();
    if(!r.ok){toast('wToast2',j.error||'连接失败',true);return;}
    toast('wToast2','qBittorrent 连接成功（版本 '+j.version+'）',false);
  }catch(e){toast('wToast2','请求失败: '+e,true);}
}
async function wizardStartScan(){
  try{
    var r=await fetch('/api/setup/scan',{method:'POST',headers:csrfH(),body:JSON.stringify({qb_url:el('wQBURL').value.trim(),qb_user:el('wQBUser').value.trim(),qb_pass:el('wQBPass').value,manifest:el('wScanManifest').value.trim(),workers:parseInt(el('wWorkers').value||'8',10)||8,hashes:el('wScanHashes').value.trim()})});
    var j=await r.json();
    if(!r.ok){toast('wToast2',j.error||'启动扫描失败',true);return;}
    toast('wToast2','已启动后台扫描，正在自动刷新进度…',false);
    loadSetup(false);
  }catch(e){toast('wToast2','请求失败: '+e,true);}
}
async function wizardSaveManifestPath(){
  try{
    var r=await fetch('/api/setup/config',{method:'POST',headers:csrfH(),body:JSON.stringify({manifest:el('wManifestPath').value.trim()})});
    var j=await r.json();
    if(!r.ok){toast('wToast2',j.error||'保存失败',true);return;}
    el('wManifestPath').dataset.dirty='';el('wScanManifest').dataset.dirty='';
    toast('wToast2','已更新清单路径：'+j.config.manifest,false);
    await loadSetup(false);await loadStatus();
  }catch(e){toast('wToast2','请求失败: '+e,true);}
}
async function wizardSavePaths(){
  try{
    var body={data_root:el('wDataRoot').value.trim(),save_dir:el('wSaveDir').value.trim(),delay:el('wDelay').value.trim(),limit:parseInt(el('wLimit').value||'0',10)||0};
    var r=await fetch('/api/setup/config',{method:'POST',headers:csrfH(),body:JSON.stringify(body)});
    var j=await r.json();
    if(!r.ok){toast('wToast3',j.error||'保存失败',true);return false;}
    ['wDataRoot','wSaveDir','wDelay','wLimit'].forEach(function(id){el(id).dataset.dirty='';});
    el('pSaveDir').value=j.config.save_dir;el('pDelay').value=j.config.delay;el('pLimit').value=j.config.limit;
    toast('wToast3','已保存参数并重新完成抽检',false);
    await loadSetup(false);await loadStatus();
    return true;
  }catch(e){toast('wToast3','请求失败: '+e,true);return false;}
}
async function wizardTrial20(){
  if(!(await wizardSavePaths()))return;
  try{
    var r=await fetch('/api/probe/start',{method:'POST',headers:csrfH(),body:JSON.stringify({limit:20,delay:el('wDelay').value.trim(),save_dir:el('wSaveDir').value.trim()})});
    var j=await r.json();
    if(!r.ok){toast('wToast3',j.error||'试跑启动失败',true);return;}
    toast('probeToast','已启动 20 个试跑任务（PID '+j.process.pid+'）',false);
    switchTab('probe');loadStatus();
  }catch(e){toast('wToast3','请求失败: '+e,true);}
}
async function wizardRegisterSite(){
  try{
    var r=await fetch('/api/saveanna/register',{method:'POST',headers:csrfH(),body:JSON.stringify({site_url:el('site').value.trim()})});
    var j=await r.json();
    if(!r.ok){toast('wToast4',j.error||'注册失败',true);return;}
    if(j.key)el('key').value=j.key;
    toast('wToast4','注册成功，密钥已自动填入「101.saveanna.ru 联动」页（请自行妥善备份）',false);
  }catch(e){toast('wToast4','请求失败: '+e,true);}
}
async function wizardStartFull(){
  try{
    var r=await fetch('/api/probe/start',{method:'POST',headers:csrfH(),body:JSON.stringify({limit:0,delay:el('wDelay').value.trim()||'800ms',save_dir:el('wSaveDir').value.trim()||'/deadseed_rescue'})});
    var j=await r.json();
    if(!r.ok){toast('wToast5',j.error||'启动失败',true);return;}
    toast('probeToast','已启动全量秒传任务（PID '+j.process.pid+'）',false);
    switchTab('probe');loadStatus();
  }catch(e){toast('wToast5','请求失败: '+e,true);}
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
  if(el('autoPoll').checked)pollTimer=setInterval(function(){loadStatus();loadSeedStatus();},3000);
}
function setSeedFilter(st){
  curSeedFilter=st;
  var btns=document.querySelectorAll('[data-sdst]');
  for(var i=0;i<btns.length;i++)btns[i].classList.toggle('active',btns[i].getAttribute('data-sdst')===st);
  loadSeedStatus();
}
async function loadSeedStatus(){
  try{
    var q=el('sdQ').value||'';
    var r=await fetch('/api/seed/status?tail=50&status='+encodeURIComponent(curSeedFilter)+'&q='+encodeURIComponent(q));
    var j=await r.json();
    renderSeedStatus(j);
  }catch(e){}
}
function renderSeedStatus(j){
  var p=j.process||{}, s=j.stats||{}, cfg=j.config||{};
  el('btnSeedStart').disabled=!!p.running;
  el('btnSeedStop').disabled=!p.running;
  var meta=el('sdMeta');meta.textContent='';
  [['清单',cfg.manifest||'—'],['账本',cfg.state||'—'],['种子目录',cfg.torrent_dir||'未指定'],['备份目录',cfg.backup_dir||'未启用'],['BaiduPCS-Go',cfg.pcsgo_bin||'未配置(直连dlink)']].forEach(function(pair){
    var sp=document.createElement('span');sp.appendChild(document.createTextNode(pair[0]+' '));
    var cd=document.createElement('code');cd.textContent=pair[1];sp.appendChild(cd);meta.appendChild(sp);
  });
  var pct=(Number(s.percent)||0).toFixed(2);
  var c=s.counts||{};
  el('sdProgText').textContent=(c.RESCUED||0)+' / '+(s.total||0)+' ('+pct+'%)';
  el('sdBarFill').style.width=Math.min(100,Math.max(0,Number(s.percent)||0))+'%';
  var parts=['剩余 '+(s.remaining||0)];
  if(s.eta_sec>0)parts.push('ETA '+fmtDur(s.eta_sec));
  if(s.last_ts>0)parts.push('最新 '+fmtTS(s.last_ts)+' (lag '+s.lag_sec+'s)');
  if(p.running)parts.push('Go 进程运行中 PID '+p.pid);
  el('sdProgMeta').textContent=parts.join(' · ');
  el('sdRescued').textContent=c.RESCUED||0;
  el('sdRescuedBytes').textContent=fmtBytes(s.rescued_bytes||0)+' / '+fmtBytes(s.total_bytes||0);
  el('sdTorrents').textContent=s.torrents_rescued||0;
  el('sdTotalTorrents').textContent='总种子 '+(s.total_torrents||0);
  el('sdErr').textContent=c.ERROR||0;
  el('sdCB').textContent=s.circuit_broken?'熔断：已触发！':'熔断：正常';
  el('sdRate').textContent=s.bytes_per_sec>0?(fmtBytes(s.bytes_per_sec)+'/s'):'—';
  el('sdSpeed').textContent=s.speed_per_min>0?('速度 '+s.speed_per_min.toFixed(1)+' 个/分'):'速度 —';
  var eb=el('sdErrBox'), es=s.errors||[];
  if(es.length>0){
    eb.style.display='block';eb.textContent='';
    var t=document.createElement('strong');t.textContent='错误汇总：';eb.appendChild(t);
    es.forEach(function(it){var d=document.createElement('div');d.textContent=it.count+'x ['+it.status+'] '+it.message;eb.appendChild(d);});
  }else{eb.style.display='none';}
  var tb=el('sdBody');tb.textContent='';
  var recs=s.recent||[];
  if(recs.length===0){
    var tr=document.createElement('tr'),td=document.createElement('td');td.colSpan=6;td.style.color='#64748b';td.textContent='暂无救援记录';tr.appendChild(td);tb.appendChild(tr);
  }else{
    recs.forEach(function(rec){
      var tr=document.createElement('tr');
      var tdS=document.createElement('td'),tag=document.createElement('span');
      tag.className='tag '+(rec.status||'');tag.textContent=rec.status||'—';tdS.appendChild(tag);tr.appendChild(tdS);
      var tdSz=document.createElement('td');tdSz.className='mono';tdSz.textContent=fmtBytes(rec.size||0);tr.appendChild(tdSz);
      var tdF=document.createElement('td');tdF.className='path';tdF.textContent=rec.file||rec.content_md5||'—';tr.appendChild(tdF);
      var tdP=document.createElement('td');tdP.className='mono';tdP.textContent=rec.verified_pieces||'—';tr.appendChild(tdP);
      var tdM=document.createElement('td');tdM.textContent=rec.message||(rec.md5_ok?'MD5 OK':'');tr.appendChild(tdM);
      var tdT=document.createElement('td');tdT.className='mono';tdT.textContent=fmtTS(rec.timestamp);tr.appendChild(tdT);
      tb.appendChild(tr);
    });
  }
  var logs=j.log_tail||[];
  el('sdLogOut').textContent=logs.length?logs.join('\n'):'（暂无日志输出）';
}
async function startSeed(){
  try{
    var body={limit:parseInt(el('sdLimit').value||'0',10)||0,max_consec_errors:parseInt(el('sdMaxErr').value||'10',10)||0,skip_precreate:el('sdSkipPre').checked,replace:el('sdReplace').checked,recheck:el('sdRecheck').checked};
    var r=await fetch('/api/seed/start',{method:'POST',headers:csrfH(),body:JSON.stringify(body)});
    var j=await r.json();
    if(!r.ok){toast('sdToast',j.error||'启动失败',true);return;}
    toast('sdToast','已启动下载救援（PID '+j.process.pid+'）',false);
    loadSeedStatus();
  }catch(e){toast('sdToast','请求失败: '+e,true);}
}
async function stopSeed(){
  try{
    var r=await fetch('/api/seed/stop',{method:'POST',headers:csrfH(),body:'{}'});
    var j=await r.json();
    if(!r.ok){toast('sdToast',j.error||'停止失败',true);return;}
    toast('sdToast','已停止下载救援（PID '+j.stopped_pid+'）',false);
    loadSeedStatus();
  }catch(e){toast('sdToast','请求失败: '+e,true);}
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
  lastProcRunning=!!p.running;
  el('btnStart').disabled=!!p.running;
  el('btnStop').disabled=!p.running;
  if(el('btnWizRunAll')&&lastSetup)el('btnWizRunAll').disabled=!lastSetup.complete||lastProcRunning;
  if(el('btnTrial20'))el('btnTrial20').disabled=lastProcRunning;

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

['wScanManifest','wManifestPath','wQBURL','wDataRoot','wSaveDir','wDelay','wLimit'].forEach(function(id){
  var n=el(id);if(n)n.addEventListener('input',function(){n.dataset.dirty='1';});
});
loadBaidu(false);
loadSetup(false);
loadBrowserLogin();
loadStatus();
loadSeedStatus();
syncPoll();
</script>
</body>
</html>`
