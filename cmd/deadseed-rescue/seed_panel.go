package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type seedLedgerRecord struct {
	InfoHash       string `json:"info_hash"`
	File           string `json:"file"`
	ContentMD5     string `json:"content_md5"`
	Size           int64  `json:"size"`
	Status         string `json:"status"`
	Errno          int    `json:"errno,omitempty"`
	VerifiedPieces string `json:"verified_pieces,omitempty"`
	PiecesInside   string `json:"pieces_inside,omitempty"`
	MD5OK          bool   `json:"md5_ok,omitempty"`
	Backup         string `json:"backup,omitempty"`
	Message        string `json:"message,omitempty"`
	Timestamp      int64  `json:"timestamp"`
	TS             int64  `json:"ts,omitempty"`
}

func (r *seedLedgerRecord) normalize() {
	if r.Timestamp == 0 && r.TS > 0 {
		r.Timestamp = r.TS
	}
	if r.VerifiedPieces == "" && r.PiecesInside != "" {
		r.VerifiedPieces = r.PiecesInside
	}
}

type seedStats struct {
	Total           int                `json:"total"`
	TotalBytes      int64              `json:"total_bytes"`
	TotalTorrents   int                `json:"total_torrents"`
	Processed       int                `json:"processed"`
	Remaining       int                `json:"remaining"`
	Percent         float64            `json:"percent"`
	Counts          map[string]int     `json:"counts"`
	RescuedBytes    int64              `json:"rescued_bytes"`
	TorrentsRescued int                `json:"torrents_rescued"`
	SpeedPerMin     float64            `json:"speed_per_min"`
	BytesPerSec     float64            `json:"bytes_per_sec"`
	ETASec          int64              `json:"eta_sec"`
	LastTS          int64              `json:"last_ts"`
	LagSec          int64              `json:"lag_sec"`
	CircuitBroken   bool               `json:"circuit_broken"`
	Errors          []errorSkipGroup   `json:"errors"`
	Recent          []seedLedgerRecord `json:"recent"`
}

func computeSeedStats(statePath string, ms manifestSummary, tail int, statusFilter, query string, nowUnix int64) seedStats {
	if tail <= 0 {
		tail = 50
	}
	if tail > 200 {
		tail = 200
	}
	if nowUnix == 0 {
		nowUnix = time.Now().Unix()
	}
	counts := map[string]int{"RESCUED": 0, "ERROR": 0, "SKIP": 0, "CIRCUIT_BREAK": 0}
	out := seedStats{
		Total:         ms.Total,
		TotalBytes:    ms.TotalBytes,
		TotalTorrents: ms.TotalHashes,
		Counts:        counts,
		Errors:        []errorSkipGroup{},
		Recent:        []seedLedgerRecord{},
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

	latest := make(map[string]seedLedgerRecord)
	ordered := make([]seedLedgerRecord, 0, 256)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r seedLedgerRecord
		if json.Unmarshal([]byte(line), &r) != nil || r.Status == "" {
			continue
		}
		r.normalize()
		ordered = append(ordered, r)
		if r.Status == "CIRCUIT_BREAK" {
			counts["CIRCUIT_BREAK"]++
			out.CircuitBroken = true
			continue
		}
		key := r.InfoHash + "|" + strings.ToLower(r.File) + "|" + strings.ToLower(r.ContentMD5)
		latest[key] = r
	}

	rescuedHashes := make(map[string]struct{})
	errGroups := make(map[errorSkipGroup]int)
	doneCount := 0
	for _, r := range latest {
		counts[r.Status]++
		if r.Status == "RESCUED" {
			doneCount++
			out.RescuedBytes += r.Size
			if r.InfoHash != "" {
				rescuedHashes[r.InfoHash] = struct{}{}
			}
		} else if r.Status == "ERROR" || r.Status == "SKIP" {
			msg := r.Message
			if len([]rune(msg)) > 100 {
				msg = string([]rune(msg)[:100])
			}
			errGroups[errorSkipGroup{Status: r.Status, Errno: r.Errno, Message: msg}]++
		}
	}
	out.Processed = len(latest)
	out.TorrentsRescued = len(rescuedHashes)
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
	for g, cnt := range errGroups {
		g.Count = cnt
		out.Errors = append(out.Errors, g)
	}
	sort.Slice(out.Errors, func(i, j int) bool {
		if out.Errors[i].Count != out.Errors[j].Count {
			return out.Errors[i].Count > out.Errors[j].Count
		}
		return out.Errors[i].Message < out.Errors[j].Message
	})
	if len(out.Errors) > 10 {
		out.Errors = out.Errors[:10]
	}

	// Calculate contiguous run speed (ignore gaps > 10 min for large downloads).
	if len(ordered) > 0 {
		lastTS := ordered[len(ordered)-1].Timestamp
		out.LastTS = lastTS
		if lastTS > 0 && nowUnix >= lastTS {
			out.LagSec = nowUnix - lastTS
		}
		startIdx := len(ordered) - 1
		for i := len(ordered) - 1; i > 0; i-- {
			gap := ordered[i].Timestamp - ordered[i-1].Timestamp
			if gap < 0 || gap > 600 {
				break
			}
			startIdx = i - 1
		}
		if len(ordered)-1 > startIdx {
			dt := lastTS - ordered[startIdx].Timestamp
			n := len(ordered) - 1 - startIdx
			if dt > 0 && n > 0 {
				out.SpeedPerMin = float64(n) / float64(dt) * 60
				var runBytes int64
				for i := startIdx + 1; i < len(ordered); i++ {
					if ordered[i].Status == "RESCUED" {
						runBytes += ordered[i].Size
					}
				}
				out.BytesPerSec = float64(runBytes) / float64(dt)
				if out.Remaining > 0 && out.SpeedPerMin > 0 {
					out.ETASec = int64(float64(out.Remaining) / (out.SpeedPerMin / 60))
				}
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

type seedManager struct {
	mu        sync.Mutex
	cfg       webUIConfig
	managedID int
	startedAt time.Time
	lastError string
}

func (sm *seedManager) setConfig(cfg webUIConfig) {
	sm.mu.Lock()
	sm.cfg = cfg
	sm.mu.Unlock()
}

func (sm *seedManager) readPID() int {
	if sm.cfg.SeedPIDFile == "" {
		return 0
	}
	b, err := os.ReadFile(sm.cfg.SeedPIDFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func (sm *seedManager) infoLocked() probeProcessInfo {
	if sm.managedID > 0 && isDeadseedProcess(sm.managedID) {
		st := sm.startedAt
		if st.IsZero() {
			st = processStartTime(sm.managedID)
		}
		var el, stUnix int64
		if !st.IsZero() {
			stUnix = st.Unix()
			if el = int64(time.Since(st).Seconds()); el < 0 {
				el = 0
			}
		}
		return probeProcessInfo{Running: true, PID: sm.managedID, StartedAt: stUnix, ElapsedSec: el, LastError: sm.lastError}
	}
	if sm.managedID > 0 {
		sm.managedID = 0
		sm.startedAt = time.Time{}
	}
	if pid := sm.readPID(); pid > 0 {
		if isDeadseedProcess(pid) {
			st := processStartTime(pid)
			var el, stUnix int64
			if !st.IsZero() {
				stUnix = st.Unix()
				if el = int64(time.Since(st).Seconds()); el < 0 {
					el = 0
				}
			}
			return probeProcessInfo{Running: true, PID: pid, External: true, StartedAt: stUnix, ElapsedSec: el, LastError: sm.lastError}
		}
		_ = os.Remove(sm.cfg.SeedPIDFile)
	}
	return probeProcessInfo{Running: false, LastError: sm.lastError}
}

func (sm *seedManager) status() probeProcessInfo {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.infoLocked()
}

func (sm *seedManager) start(limit int, skipPrecreate, replaceBack, recheck bool, maxConsec int) (probeProcessInfo, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if info := sm.infoLocked(); info.Running {
		return info, fmt.Errorf("seed rescue already running (pid=%d)", info.PID)
	}
	if limit < 0 || maxConsec < 0 {
		return probeProcessInfo{}, fmt.Errorf("limit and max_consec_errors must be >= 0")
	}
	manifestPath := sm.cfg.SeedManifestPath
	if manifestPath == "" {
		manifestPath = sm.cfg.ManifestPath
	}
	if _, err := os.Stat(manifestPath); err != nil {
		return probeProcessInfo{}, fmt.Errorf("seed manifest not found: %s", manifestPath)
	}
	if skipPrecreate && sm.cfg.PCSGoBin == "" {
		return probeProcessInfo{}, fmt.Errorf("启用跳过秒传(--skip-precreate)需先配置 --pcsgo-bin")
	}
	exe := sm.cfg.ExePath
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return probeProcessInfo{}, err
		}
	}
	logPath := sm.cfg.SeedLogFile
	if logPath == "" {
		logPath = os.DevNull
	} else if dir := filepath.Dir(logPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return probeProcessInfo{}, err
	}
	args := []string{
		"rescue", "--mode=seed",
		"--cookie-file", sm.cfg.CookieFile,
		"--manifest", manifestPath,
		"--save-dir", sm.cfg.SaveDir,
		"--state", sm.cfg.SeedStatePath,
		"--limit", strconv.Itoa(limit),
		"--max-consec-errors", strconv.Itoa(maxConsec),
		"--qb-url", sm.cfg.QBURL,
	}
	if sm.cfg.DataRoot != "" {
		args = append(args, "--data-root", sm.cfg.DataRoot)
	}
	if sm.cfg.TorrentDir != "" {
		args = append(args, "--torrent-dir", sm.cfg.TorrentDir)
	}
	if sm.cfg.BackupDir != "" {
		args = append(args, "--backup-dir", sm.cfg.BackupDir)
	}
	if sm.cfg.StageDir != "" {
		args = append(args, "--stage-dir", sm.cfg.StageDir)
	}
	if sm.cfg.PCSGoBin != "" {
		args = append(args, "--pcsgo-bin", sm.cfg.PCSGoBin)
	}
	if skipPrecreate {
		args = append(args, "--skip-precreate")
	}
	if replaceBack {
		args = append(args, "--replace")
	}
	if recheck {
		args = append(args, "--recheck")
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Stdin = nil
	cmd.SysProcAttr = detachSysProcAttr()
	_, _ = fmt.Fprintf(logf, "\n[%s] WebUI seed start: %s %s\n", time.Now().Format(time.RFC3339), filepath.Base(exe), strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return probeProcessInfo{}, err
	}
	pid := cmd.Process.Pid
	sm.managedID = pid
	sm.startedAt = time.Now()
	sm.lastError = ""
	if sm.cfg.SeedPIDFile != "" {
		if dir := filepath.Dir(sm.cfg.SeedPIDFile); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o755)
		}
		_ = os.WriteFile(sm.cfg.SeedPIDFile, []byte(strconv.Itoa(pid)+"\n"), 0o644)
	}
	go func(c *exec.Cmd, f *os.File, p int) {
		waitErr := c.Wait()
		_ = f.Close()
		sm.mu.Lock()
		defer sm.mu.Unlock()
		if waitErr != nil {
			sm.lastError = waitErr.Error()
		}
		if sm.managedID == p {
			sm.managedID = 0
			sm.startedAt = time.Time{}
		}
		if sm.readPID() == p {
			_ = os.Remove(sm.cfg.SeedPIDFile)
		}
	}(cmd, logf, pid)
	return sm.infoLocked(), nil
}

func (sm *seedManager) stop() (int, error) {
	sm.mu.Lock()
	info := sm.infoLocked()
	if !info.Running {
		sm.mu.Unlock()
		return 0, fmt.Errorf("seed rescue is not running")
	}
	pid := info.PID
	if err := stopProcess(pid); err != nil {
		sm.mu.Unlock()
		return pid, err
	}
	sm.mu.Unlock()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	sm.mu.Lock()
	if !isProcessAlive(pid) {
		if sm.managedID == pid {
			sm.managedID = 0
			sm.startedAt = time.Time{}
		}
		if sm.readPID() == pid {
			_ = os.Remove(sm.cfg.SeedPIDFile)
		}
	}
	sm.mu.Unlock()
	return pid, nil
}

func registerSeedRoutes(mux *http.ServeMux, rt *webUIRuntime, seedMC *manifestCache, checkPost func(http.ResponseWriter, *http.Request) bool) {
	mux.HandleFunc("/api/seed/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
			return
		}
		cfg := rt.getConfig()
		mp := cfg.SeedManifestPath
		if mp == "" {
			mp = cfg.ManifestPath
		}
		ms, merr := seedMC.get(mp)
		q := r.URL.Query()
		tail, _ := strconv.Atoi(q.Get("tail"))
		stats := computeSeedStats(cfg.SeedStatePath, ms, tail, q.Get("status"), q.Get("q"), time.Now().Unix())
		resp := map[string]any{
			"process":  rt.seed.status(),
			"stats":    stats,
			"log_tail": readLogTail(cfg.SeedLogFile, 30),
			"config": map[string]any{
				"manifest":    mp,
				"state":       cfg.SeedStatePath,
				"log_file":    cfg.SeedLogFile,
				"torrent_dir": cfg.TorrentDir,
				"backup_dir":  cfg.BackupDir,
				"stage_dir":   cfg.StageDir,
				"pcsgo_bin":   cfg.PCSGoBin,
				"data_root":   cfg.DataRoot,
				"save_dir":    cfg.SaveDir,
			},
			"updated_at": time.Now().Unix(),
		}
		if merr != nil {
			resp["manifest_error"] = merr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("/api/seed/start", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		var req struct {
			Limit           int  `json:"limit"`
			SkipPrecreate   bool `json:"skip_precreate"`
			Replace         bool `json:"replace"`
			Recheck         bool `json:"recheck"`
			MaxConsecErrors *int `json:"max_consec_errors"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		maxC := 10
		if req.MaxConsecErrors != nil {
			maxC = *req.MaxConsecErrors
		}
		info, err := rt.seed.start(req.Limit, req.SkipPrecreate, req.Replace, req.Recheck, maxC)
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

	mux.HandleFunc("/api/seed/stop", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		pid, err := rt.seed.stop()
		if err != nil {
			code := http.StatusInternalServerError
			if strings.Contains(err.Error(), "not running") {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]any{"error": err.Error(), "pid": pid})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped_pid": pid, "process": rt.seed.status()})
	})
}
