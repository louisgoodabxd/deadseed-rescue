package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cdpCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
	Path   string `json:"path"`
}

func isBaiduDomain(domain string) bool {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
	return d == "baidu.com" || strings.HasSuffix(d, ".baidu.com")
}

func isPanBaiduDomain(domain string) bool {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
	return d == "pan.baidu.com" || strings.HasSuffix(d, ".pan.baidu.com")
}

// extractBaiduNetdiskCookie follows BaiduPCS-Go's rule:
// BDUSS from *.baidu.com and STOKEN specifically from pan.baidu.com.
func extractBaiduNetdiskCookie(cookies []cdpCookie) (bduss, stoken string) {
	bdussRank := 0
	stokenRank := 0
	for _, c := range cookies {
		if c.Value == "" {
			continue
		}
		switch c.Name {
		case "BDUSS":
			if !isBaiduDomain(c.Domain) {
				continue
			}
			rank := 1
			if isPanBaiduDomain(c.Domain) {
				rank = 3
			} else if strings.ToLower(strings.TrimSpace(c.Domain)) == ".baidu.com" {
				rank = 2
			}
			if rank > bdussRank {
				bdussRank = rank
				bduss = c.Value
			}
		case "STOKEN":
			if !isPanBaiduDomain(c.Domain) {
				continue
			}
			rank := 1
			if strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c.Domain), ".")) == "pan.baidu.com" {
				rank = 2
			}
			if rank > stokenRank {
				stokenRank = rank
				stoken = c.Value
			}
		}
	}
	return bduss, stoken
}

func findBrowserExe() string {
	var candidates []string
	if runtime.GOOS == "windows" {
		if pf86 := os.Getenv("ProgramFiles(x86)"); pf86 != "" {
			candidates = append(candidates,
				filepath.Join(pf86, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(pf86, "Google", "Chrome", "Application", "chrome.exe"),
			)
		}
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			candidates = append(candidates,
				filepath.Join(pf, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(pf, "Google", "Chrome", "Application", "chrome.exe"),
			)
		}
		if lad := os.Getenv("LOCALAPPDATA"); lad != "" {
			candidates = append(candidates,
				filepath.Join(lad, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(lad, "Microsoft", "Edge", "Application", "msedge.exe"),
			)
		}
	} else if runtime.GOOS == "darwin" {
		candidates = append(candidates,
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		)
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	for _, name := range []string{"msedge", "microsoft-edge", "google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func browserDisplayName(exe string) string {
	base := strings.ToLower(filepath.Base(exe))
	switch {
	case strings.Contains(base, "edge"):
		return "Microsoft Edge"
	case strings.Contains(base, "chromium"):
		return "Chromium"
	case strings.Contains(base, "chrome"):
		return "Google Chrome"
	case exe == "":
		return ""
	default:
		return filepath.Base(exe)
	}
}

// cdpConn is a minimal RFC 6455 client for local loopback Chrome DevTools Protocol.
type cdpConn struct {
	conn   net.Conn
	br     *bufio.Reader
	mu     sync.Mutex
	nextID int
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func cdpDial(host string, port int, wsPath string, timeout time.Duration) (*cdpConn, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", wsPath, addr, wsKey)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !strings.Contains(statusLine, " 101 ") {
		_ = conn.Close()
		return nil, fmt.Errorf("CDP websocket upgrade failed: %s", strings.TrimSpace(statusLine))
	}
	var accept string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if idx := strings.IndexByte(trimmed, ':'); idx > 0 {
			k := strings.ToLower(strings.TrimSpace(trimmed[:idx]))
			if k == "sec-websocket-accept" {
				accept = strings.TrimSpace(trimmed[idx+1:])
			}
		}
	}
	h := sha1.Sum([]byte(wsKey + wsGUID))
	want := base64.StdEncoding.EncodeToString(h[:])
	if accept != want {
		_ = conn.Close()
		return nil, fmt.Errorf("CDP websocket accept mismatch")
	}
	_ = conn.SetDeadline(time.Time{})
	return &cdpConn{conn: conn, br: br}, nil
}

func (c *cdpConn) Close() error {
	return c.conn.Close()
}

func (c *cdpConn) writeFrame(opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode) // FIN=1
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n)) // masked
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(n))
		hdr = append(hdr, lenBuf[:]...)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

func (c *cdpConn) readFrame() (byte, bool, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return 0, false, nil, err
	}
	fin := (h[0] & 0x80) != 0
	opcode := h[0] & 0x0f
	masked := (h[1] & 0x80) != 0
	length := int64(h[1] & 0x7f)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return 0, false, nil, err
		}
		length = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return 0, false, nil, err
		}
		length = int64(binary.BigEndian.Uint64(b[:]))
	}
	if length < 0 || length > 32*1024*1024 {
		return 0, false, nil, fmt.Errorf("CDP frame too large: %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return 0, false, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, false, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return opcode, fin, payload, nil
}

func (c *cdpConn) readTextMessage(timeout time.Duration) ([]byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	var buf []byte
	for {
		op, fin, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case 0x9: // ping
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x8: // close
			return nil, io.EOF
		case 0x1, 0x0:
			buf = append(buf, payload...)
			if fin {
				return buf, nil
			}
		}
	}
}

func (c *cdpConn) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))
	if err := c.writeFrame(0x1, b); err != nil {
		return nil, err
	}
	_ = c.conn.SetWriteDeadline(time.Time{})
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, fmt.Errorf("CDP call %s timed out", method)
		}
		msg, err := c.readTextMessage(rem)
		if err != nil {
			return nil, err
		}
		var env struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(msg, &env) != nil || env.ID != id {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("CDP %s error %d: %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}

type browserLoginStatus struct {
	Available   bool   `json:"available"`
	BrowserName string `json:"browser_name,omitempty"`
	Running     bool   `json:"running"`
	State       string `json:"state"`
	Message     string `json:"message,omitempty"`
	Error       string `json:"error,omitempty"`
	UK          int64  `json:"uk,omitempty"`
	Uname       string `json:"uname,omitempty"`
	QuotaTotal  int64  `json:"quota_total,omitempty"`
	QuotaFree   int64  `json:"quota_free,omitempty"`
	StartedAt   int64  `json:"started_at,omitempty"`
	FinishedAt  int64  `json:"finished_at,omitempty"`
}

type browserLoginManager struct {
	mu      sync.Mutex
	exe     string
	status  browserLoginStatus
	cancelF context.CancelFunc
	proc    *os.Process
	cdp     *cdpConn
}

func newBrowserLoginManager() *browserLoginManager {
	exe := findBrowserExe()
	return &browserLoginManager{
		exe: exe,
		status: browserLoginStatus{
			Available:   exe != "",
			BrowserName: browserDisplayName(exe),
			State:       "idle",
		},
	}
}

func (m *browserLoginManager) snapshot() browserLoginStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *browserLoginManager) setState(fn func(*browserLoginStatus)) {
	m.mu.Lock()
	fn(&m.status)
	m.mu.Unlock()
}

func (m *browserLoginManager) cancel() bool {
	m.mu.Lock()
	if !m.status.Running {
		m.mu.Unlock()
		return false
	}
	cf := m.cancelF
	cdp := m.cdp
	proc := m.proc
	m.mu.Unlock()

	if cf != nil {
		cf()
	}
	if cdp != nil {
		_, _ = cdp.call("Browser.close", nil, 1500*time.Millisecond)
		_ = cdp.Close()
	}
	if proc != nil {
		_ = proc.Kill()
	}
	return true
}

func readDevToolsActivePort(dir string, timeout time.Duration, ctx context.Context) (int, string, error) {
	p := filepath.Join(dir, "DevToolsActivePort")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return 0, "", ctx.Err()
		default:
		}
		if b, err := os.ReadFile(p); err == nil {
			lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
			if len(lines) >= 2 {
				port, perr := strconv.Atoi(strings.TrimSpace(lines[0]))
				wsPath := strings.TrimSpace(lines[1])
				if perr == nil && port > 0 && strings.HasPrefix(wsPath, "/") {
					return port, wsPath, nil
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return 0, "", fmt.Errorf("等待浏览器调试端口超时（DevToolsActivePort 未生成）")
}

func removeDirRetry(dir string) {
	for i := 0; i < 16; i++ {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func isBrowserGone(procExited bool, cdpErrs int) bool {
	if procExited && cdpErrs >= 2 {
		return true
	}
	return cdpErrs >= 5
}

func (m *browserLoginManager) start(cookieFile, testBaseURL string, onSuccess func(baiduStatusSnapshot)) error {
	m.mu.Lock()
	if m.exe == "" {
		m.mu.Unlock()
		return fmt.Errorf("未检测到本地 Edge 或 Chrome 浏览器，请改用手动粘贴 Cookie")
	}
	if m.status.Running {
		m.mu.Unlock()
		return fmt.Errorf("登录窗口已在运行中，请先完成登录或点击取消")
	}
	if strings.TrimSpace(cookieFile) == "" {
		m.mu.Unlock()
		return fmt.Errorf("未配置 cookie_file 路径")
	}
	tmpDir, err := os.MkdirTemp("", "deadseed-baidu-login-*")
	if err != nil {
		m.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	m.cancelF = cancel
	exe := m.exe
	m.status = browserLoginStatus{
		Available:   true,
		BrowserName: browserDisplayName(exe),
		Running:     true,
		State:       "launching",
		Message:     "正在弹出独立 " + browserDisplayName(exe) + " 窗口打开百度网盘…",
		StartedAt:   time.Now().Unix(),
	}
	m.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			removeDirRetry(tmpDir)
		}()

		args := []string{
			"--user-data-dir=" + tmpDir,
			"--remote-debugging-port=0",
			"--no-first-run",
			"--no-default-browser-check",
			"--new-window",
			"--app=https://pan.baidu.com/",
		}
		cmd := exec.Command(exe, args...)
		if err := cmd.Start(); err != nil {
			m.setState(func(s *browserLoginStatus) {
				s.Running = false
				s.State = "failed"
				s.Error = "启动浏览器失败: " + err.Error()
				s.FinishedAt = time.Now().Unix()
			})
			return
		}
		m.mu.Lock()
		m.proc = cmd.Process
		m.mu.Unlock()

		waitDone := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(waitDone)
		}()
		exited := waitDone

		cleanup := func(closeBrowser bool) {
			m.mu.Lock()
			cdp := m.cdp
			m.cdp = nil
			m.proc = nil
			m.cancelF = nil
			m.mu.Unlock()
			if cdp != nil {
				if closeBrowser {
					_, _ = cdp.call("Browser.close", nil, 1500*time.Millisecond)
				}
				_ = cdp.Close()
			}
			select {
			case <-waitDone:
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				<-waitDone
			}
		}

		port, wsPath, err := readDevToolsActivePort(tmpDir, 20*time.Second, ctx)
		if err != nil {
			cleanup(true)
			m.setState(func(s *browserLoginStatus) {
				s.Running = false
				if ctx.Err() == context.Canceled {
					s.State = "cancelled"
					s.Message = "已取消登录"
				} else {
					s.State = "failed"
					s.Error = err.Error()
				}
				s.FinishedAt = time.Now().Unix()
			})
			return
		}

		cdp, err := cdpDial("127.0.0.1", port, wsPath, 5*time.Second)
		if err != nil {
			cleanup(true)
			m.setState(func(s *browserLoginStatus) {
				s.Running = false
				s.State = "failed"
				s.Error = "连接浏览器调试端口失败: " + err.Error()
				s.FinishedAt = time.Now().Unix()
			})
			return
		}
		m.mu.Lock()
		m.cdp = cdp
		m.mu.Unlock()

		m.setState(func(s *browserLoginStatus) {
			s.State = "waiting"
			s.Message = "请在弹出的百度网盘窗口完成登录（扫码、短信或密码均可），登录后会自动抓取 Cookie 并关闭窗口…"
		})

		var bdussSeenAt time.Time
		procExited := false
		cdpErrs := 0
		ticker := time.NewTicker(1200 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				cleanup(true)
				m.setState(func(s *browserLoginStatus) {
					s.Running = false
					if ctx.Err() == context.Canceled {
						s.State = "cancelled"
						s.Message = "已取消浏览器登录"
					} else {
						s.State = "failed"
						s.Error = "等待登录超时（5 分钟），请重试"
					}
					s.FinishedAt = time.Now().Unix()
				})
				return
			case <-exited:
				// Edge/Chrome on Windows often de-elevates or hands off to a sibling
				// browser process and exits the initial launcher PID immediately.
				// Keep polling CDP instead of slamming the live login window shut.
				procExited = true
				exited = nil
				continue
			case <-ticker.C:
				raw, err := cdp.call("Storage.getCookies", nil, 3*time.Second)
				if err != nil {
					cdpErrs++
					if isBrowserGone(procExited, cdpErrs) {
						cleanup(false)
						m.setState(func(s *browserLoginStatus) {
							s.Running = false
							s.State = "cancelled"
							s.Message = "登录窗口已关闭，未获取到完整 Cookie"
							s.FinishedAt = time.Now().Unix()
						})
						return
					}
					continue
				}
				cdpErrs = 0
				var res struct {
					Cookies []cdpCookie `json:"cookies"`
				}
				if json.Unmarshal(raw, &res) != nil {
					continue
				}
				bduss, stoken := extractBaiduNetdiskCookie(res.Cookies)
				if bduss == "" {
					continue
				}
				if stoken == "" {
					if bdussSeenAt.IsZero() {
						bdussSeenAt = time.Now()
					}
					msg := "已检测到百度账号登录，正在等待进入网盘主页获取 STOKEN…"
					if time.Since(bdussSeenAt) > 6*time.Second {
						msg = "已拿到 BDUSS，如尚未跳转请等待或手动点击进入 pan.baidu.com 网盘主页以获取 STOKEN…"
					}
					m.setState(func(s *browserLoginStatus) {
						s.State = "waiting"
						s.Message = msg
					})
					continue
				}

				m.setState(func(s *browserLoginStatus) {
					s.State = "verifying"
					s.Message = "已捕获 BDUSS 与网盘 STOKEN，正在校验账号并保存…"
				})
				snap, serr := saveCookieSecure(cookieFile, "", bduss, stoken, testBaseURL)
				if serr != nil {
					// Intermediate cookie or transient network glitch; keep polling.
					m.setState(func(s *browserLoginStatus) {
						s.State = "waiting"
						s.Message = "正在等待登录态生效…"
					})
					continue
				}
				if onSuccess != nil {
					onSuccess(snap)
				}
				cleanup(true)
				m.setState(func(s *browserLoginStatus) {
					s.Running = false
					s.State = "success"
					s.UK = snap.UK
					s.Uname = snap.Uname
					s.QuotaTotal = snap.QuotaTotal
					s.QuotaFree = snap.QuotaFree
					s.Message = "登录成功并已自动保存 Cookie（临时窗口已关闭）"
					s.Error = ""
					s.FinishedAt = time.Now().Unix()
				})
				return
			}
		}
	}()
	return nil
}

func registerBrowserLoginRoutes(mux *http.ServeMux, rt *webUIRuntime, bl *browserLoginManager, checkPost func(http.ResponseWriter, *http.Request) bool) {
	mux.HandleFunc("/api/setup/browser-login/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
			return
		}
		cfg := rt.getConfig()
		st := bl.snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"available":     st.Available && isLoopbackAddr(cfg.Addr),
			"browser_found": st.Available,
			"loopback_only": isLoopbackAddr(cfg.Addr),
			"browser_name":  st.BrowserName,
			"running":       st.Running,
			"state":         st.State,
			"message":       st.Message,
			"error":         st.Error,
			"uk":            st.UK,
			"uname":         st.Uname,
			"quota_total":   st.QuotaTotal,
			"quota_free":    st.QuotaFree,
			"started_at":    st.StartedAt,
			"finished_at":   st.FinishedAt,
		})
	})

	mux.HandleFunc("/api/setup/browser-login/start", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		cfg := rt.getConfig()
		if !isLoopbackAddr(cfg.Addr) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "仅本机回环地址（127.0.0.1 / localhost）允许自动弹出浏览器，请使用手动粘贴 Cookie"})
			return
		}
		if err := bl.start(cfg.CookieFile, cfg.baiduBaseURLForTest, func(snap baiduStatusSnapshot) {
			rt.bc.set(snap)
		}); err != nil {
			code := http.StatusBadRequest
			if strings.Contains(err.Error(), "已在运行中") {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": bl.snapshot()})
	})

	mux.HandleFunc("/api/setup/browser-login/cancel", func(w http.ResponseWriter, r *http.Request) {
		if !checkPost(w, r) {
			return
		}
		_ = bl.cancel()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": bl.snapshot()})
	})
}
