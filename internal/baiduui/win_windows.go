//go:build windows

package baiduui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32                         = syscall.NewLazyDLL("user32.dll")
	gdi32                          = syscall.NewLazyDLL("gdi32.dll")
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procEnumWindows                = user32.NewProc("EnumWindows")
	procIsWindowVisible            = user32.NewProc("IsWindowVisible")
	procGetWindowTextLengthW       = user32.NewProc("GetWindowTextLengthW")
	procGetWindowTextW             = user32.NewProc("GetWindowTextW")
	procGetClassNameW              = user32.NewProc("GetClassNameW")
	procGetWindowRect              = user32.NewProc("GetWindowRect")
	procGetWindowThreadProcessId   = user32.NewProc("GetWindowThreadProcessId")
	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procCloseHandle                = kernel32.NewProc("CloseHandle")
	procIsIconic                   = user32.NewProc("IsIconic")
	procShowWindow                 = user32.NewProc("ShowWindow")
	procSetForegroundWindow        = user32.NewProc("SetForegroundWindow")
	procPrintWindow                = user32.NewProc("PrintWindow")
	procGetWindowDC                = user32.NewProc("GetWindowDC")
	procReleaseDC                  = user32.NewProc("ReleaseDC")
	procCreateCompatibleDC         = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap     = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject               = gdi32.NewProc("SelectObject")
	procGetDIBits                  = gdi32.NewProc("GetDIBits")
	procDeleteObject               = gdi32.NewProc("DeleteObject")
	procDeleteDC                   = gdi32.NewProc("DeleteDC")
	procSetCursorPos               = user32.NewProc("SetCursorPos")
	procMouseEvent                 = user32.NewProc("mouse_event")
	procKeybdEvent                 = user32.NewProc("keybd_event")
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procGlobalAlloc                = kernel32.NewProc("GlobalAlloc")
	procGlobalLock                 = kernel32.NewProc("GlobalLock")
	procRtlMoveMemory              = kernel32.NewProc("RtlMoveMemory")
	procGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
	procGlobalFree                 = kernel32.NewProc("GlobalFree")
)

type WindowBounds struct{ Left, Top, Right, Bottom int }
type rect struct{ Left, Top, Right, Bottom int32 }

func getRect(hwnd uintptr) WindowBounds {
	var r rect
	procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	return WindowBounds{int(r.Left), int(r.Top), int(r.Right), int(r.Bottom)}
}
func getText(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+1)
	procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(n+1))
	return syscall.UTF16ToString(buf)
}
func processBasename(hwnd uintptr) string {
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return ""
	}
	h, _, _ := procOpenProcess.Call(0x1000, 0, uintptr(pid))
	if h == 0 {
		return ""
	}
	defer procCloseHandle.Call(h)
	size := uint32(1024)
	buf := make([]uint16, 1024)
	r, _, _ := procQueryFullProcessImageNameW.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		return ""
	}
	return strings.ToLower(filepath.Base(syscall.UTF16ToString(buf[:size])))
}

func FindBaiduMainWindow() (uintptr, WindowBounds, error) {
	type cand struct {
		prio, area int
		hwnd       uintptr
		b          WindowBounds
	}
	var found []cand
	cb := syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			return 1
		}
		title := strings.TrimSpace(getText(hwnd))
		if !strings.Contains(title, "百度网盘") {
			return 1
		}
		buf := make([]uint16, 256)
		procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), 256)
		if syscall.UTF16ToString(buf) != "Chrome_WidgetWin_1" {
			return 1
		}
		proc := processBasename(hwnd)
		isBaidu := strings.HasPrefix(proc, "baidunetdisk") || strings.HasPrefix(proc, "baiduyun")
		exact := title == "百度网盘"
		if !isBaidu && !exact {
			return 1
		}
		b := getRect(hwnd)
		w, h := b.Right-b.Left, b.Bottom-b.Top
		if w >= 500 && h >= 400 {
			prio := 0
			if isBaidu {
				prio += 2
			}
			if exact {
				prio += 1
			}
			found = append(found, cand{prio, w * h, hwnd, b})
		}
		return 1
	})
	procEnumWindows.Call(cb, 0)
	if len(found) == 0 {
		return 0, WindowBounds{}, errors.New("未找到百度网盘 Windows 客户端主窗口，请先打开并登录百度网盘客户端。")
	}
	best := found[0]
	for _, c := range found[1:] {
		if c.prio > best.prio || (c.prio == best.prio && c.area > best.area) {
			best = c
		}
	}
	return best.hwnd, best.b, nil
}

func BringWindowFront(hwnd uintptr) (WindowBounds, error) {
	if ic, _, _ := procIsIconic.Call(hwnd); ic != 0 {
		procShowWindow.Call(hwnd, 9)
		time.Sleep(300 * time.Millisecond)
	}
	procSetForegroundWindow.Call(hwnd)
	time.Sleep(250 * time.Millisecond)
	return getRect(hwnd), nil
}

type bitmapInfoHeader struct {
	Size                   uint32
	Width, Height          int32
	Planes, BitCount       uint16
	Compression, SizeImage uint32
	XPels, YPels           int32
	ClrUsed, ClrImportant  uint32
}
type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [3]uint32
}

func CaptureWindowBMP(hwnd uintptr, outPath string) (int, int, error) {
	b := getRect(hwnd)
	w := b.Right - b.Left
	h := b.Bottom - b.Top
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	hdcWin, _, _ := procGetWindowDC.Call(hwnd)
	hdcMem, _, _ := procCreateCompatibleDC.Call(hdcWin)
	hbmp, _, _ := procCreateCompatibleBitmap.Call(hdcWin, uintptr(w), uintptr(h))
	old, _, _ := procSelectObject.Call(hdcMem, hbmp)
	defer func() {
		procSelectObject.Call(hdcMem, old)
		procDeleteObject.Call(hbmp)
		procDeleteDC.Call(hdcMem)
		procReleaseDC.Call(hwnd, hdcWin)
	}()
	procPrintWindow.Call(hwnd, hdcMem, 2)
	var bmi bitmapInfo
	bmi.Header.Size = uint32(unsafe.Sizeof(bmi.Header))
	bmi.Header.Width = int32(w)
	bmi.Header.Height = int32(h)
	bmi.Header.Planes = 1
	bmi.Header.BitCount = 24
	stride := ((w*3 + 3) / 4) * 4
	imgSize := stride * h
	buf := make([]byte, imgSize)
	procGetDIBits.Call(hdcMem, hbmp, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bmi)), 0)
	f, err := os.Create(outPath)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	hdr := make([]byte, 14)
	copy(hdr, "BM")
	put32 := func(off int, v uint32) {
		hdr[off] = byte(v)
		hdr[off+1] = byte(v >> 8)
		hdr[off+2] = byte(v >> 16)
		hdr[off+3] = byte(v >> 24)
	}
	put32(2, uint32(54+imgSize))
	put32(10, 54)
	if _, err := f.Write(hdr); err != nil {
		return 0, 0, err
	}
	hb := make([]byte, unsafe.Sizeof(bmi.Header))
	for i := range hb {
		hb[i] = byte(uint32(bmi.Header.Size) >> (8 * (i % 4)))
	} // placeholder replaced below
	// Serialize header properly
	fields := []uint32{bmi.Header.Size, uint32(bmi.Header.Width), uint32(bmi.Header.Height), uint32(bmi.Header.Planes) | uint32(bmi.Header.BitCount)<<16, bmi.Header.Compression, bmi.Header.SizeImage, uint32(bmi.Header.XPels), uint32(bmi.Header.YPels), bmi.Header.ClrUsed, bmi.Header.ClrImportant}
	hb = hb[:0]
	for _, v := range fields {
		hb = append(hb, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
	}
	if _, err := f.Write(hb); err != nil {
		return 0, 0, err
	}
	if _, err := f.Write(buf); err != nil {
		return 0, 0, err
	}
	return w, h, nil
}

const ocrPSScript = `
param([Parameter(Mandatory=$true)][string]$ImagePath)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$OutputEncoding = [System.Text.Encoding]::UTF8
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Storage.StorageFile, Windows.Storage, ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrEngine, Windows.Foundation, ContentType=WindowsRuntime]
$null = [Windows.Graphics.Imaging.BitmapDecoder, Windows.Foundation, ContentType=WindowsRuntime]
$null = [Windows.Globalization.Language, Windows.Globalization, ContentType=WindowsRuntime]
$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object { $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`1" + `' })[0]
function Await($op, $t) { $asTaskGeneric.MakeGenericMethod($t).Invoke($null, @($op)).GetAwaiter().GetResult() }
$file = Await ([Windows.Storage.StorageFile]::GetFileFromPathAsync($ImagePath)) ([Windows.Storage.StorageFile])
$stream = Await ($file.OpenAsync([Windows.Storage.FileAccessMode]::Read)) ([Windows.Storage.Streams.IRandomAccessStream])
$decoder = Await ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($stream)) ([Windows.Graphics.Imaging.BitmapDecoder])
$bmp = Await ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
$engine = $null
try { $lang = [Windows.Globalization.Language]::new('zh-Hans-CN'); $engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromLanguage($lang) } catch {}
if (-not $engine) { $engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages() }
$res = Await ($engine.RecognizeAsync($bmp)) ([Windows.Media.Ocr.OcrResult])
$items = New-Object System.Collections.Generic.List[object]
foreach ($line in $res.Lines) {
 $minX=1e9; $minY=1e9; $maxX=0; $maxY=0
 foreach ($w in $line.Words) { $r=$w.BoundingRect; $rx=[double]$r.X; $ry=[double]$r.Y; $rw=[double]$r.Width; $rh=[double]$r.Height; if($rx -lt $minX){$minX=$rx}; if($ry -lt $minY){$minY=$ry}; if(($rx+$rw) -gt $maxX){$maxX=$rx+$rw} }
 if ($minX -lt 1e8) { $items.Add([PSCustomObject]@{ text=$line.Text; x=[int][math]::Round($minX); y=[int][math]::Round($minY); w=[int][math]::Round($maxX-$minX); h=[int][math]::Round($maxY-$minY) }) }
}
$items | ConvertTo-Json -Compress
`

func OCRWindow(hwnd uintptr) ([]OcrBox, WindowBounds, error) {
	bounds := getRect(hwnd)
	tmp, err := os.MkdirTemp("", "deadseed_ocr_")
	if err != nil {
		return nil, bounds, err
	}
	defer os.RemoveAll(tmp)
	img := filepath.Join(tmp, "win.bmp")
	ps := filepath.Join(tmp, "ocr.ps1")
	if _, _, err := CaptureWindowBMP(hwnd, img); err != nil {
		return nil, bounds, err
	}
	if err := os.WriteFile(ps, []byte(ocrPSScript), 0644); err != nil {
		return nil, bounds, err
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", ps, "-ImagePath", img)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		s := errBuf.String()
		if len(s) > 300 {
			s = s[len(s)-300:]
		}
		return nil, bounds, fmt.Errorf("Windows OCR 失败: %s: %w", s, err)
	}
	return ParseOCRJSON(outBuf.String()), bounds, nil
}

func ClickScreen(x, y int, right, double bool) error {
	procSetCursorPos.Call(uintptr(x), uintptr(y))
	time.Sleep(80 * time.Millisecond)
	down, up := uintptr(0x2), uintptr(0x4)
	if right {
		down, up = 0x8, 0x10
	}
	click := func() {
		procMouseEvent.Call(down, 0, 0, 0, 0)
		time.Sleep(40 * time.Millisecond)
		procMouseEvent.Call(up, 0, 0, 0, 0)
	}
	click()
	if double {
		time.Sleep(80 * time.Millisecond)
		click()
	}
	return nil
}
func tapKey(vk uintptr) {
	procKeybdEvent.Call(vk, 0, 0, 0)
	time.Sleep(30 * time.Millisecond)
	procKeybdEvent.Call(vk, 0, 2, 0)
}
func ctrlKey(vk uintptr) {
	procKeybdEvent.Call(0x11, 0, 0, 0)
	time.Sleep(30 * time.Millisecond)
	procKeybdEvent.Call(vk, 0, 0, 0)
	time.Sleep(30 * time.Millisecond)
	procKeybdEvent.Call(vk, 0, 2, 0)
	time.Sleep(30 * time.Millisecond)
	procKeybdEvent.Call(0x11, 0, 2, 0)
}

func SetClipboardText(text string) error {
	data, _ := syscall.UTF16FromString(text)
	r, _, _ := procOpenClipboard.Call(0)
	if r == 0 {
		return errors.New("无法打开剪贴板")
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	size := uintptr(len(data) * 2)
	hmem, _, _ := procGlobalAlloc.Call(0x2, size)
	if hmem == 0 {
		return errors.New("GlobalAlloc failed")
	}
	ptr, _, _ := procGlobalLock.Call(hmem)
	procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&data[0])), size)
	procGlobalUnlock.Call(hmem)
	if r, _, _ := procSetClipboardData.Call(13, hmem); r == 0 {
		procGlobalFree.Call(hmem)
		return errors.New("SetClipboardData failed")
	}
	return nil
}

func GetClipboardText() (string, error) {
	const cfUnicodeText = 13
	r, _, _ := procOpenClipboard.Call(0)
	if r == 0 {
		return "", errors.New("无法打开剪贴板")
	}
	defer procCloseClipboard.Call()
	handle, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if handle == 0 {
		return "", errors.New("剪贴板中没有 Unicode 文本")
	}
	ptr, _, _ := procGlobalLock.Call(handle)
	if ptr == 0 {
		return "", errors.New("GlobalLock failed")
	}
	defer procGlobalUnlock.Call(handle)
	mem := make([]uint16, 65536)
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&mem[0])), ptr, uintptr(len(mem)*2))
	end := 0
	for end < len(mem) && mem[end] != 0 {
		end++
	}
	return syscall.UTF16ToString(mem[:end]), nil
}

func clickOCRBox(bounds WindowBounds, b *OcrBox, right bool) {
	cx, cy := b.Center()
	_ = ClickScreen(bounds.Left+cx, bounds.Top+cy, right, false)
}

// searchInClient performs the live-verified 首页 + magnifier-Q search flow.
func searchInClient(hwnd uintptr, targetName string, emit func(string)) (*OcrBox, []OcrBox, WindowBounds, error) {
	boxes, bounds, err := OCRWindow(hwnd)
	if err != nil {
		return nil, nil, bounds, err
	}
	width, height := bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	if home := FindOCRMatch(boxes, []string{"首页"}, MatchFilter{MaxX: IntPtr(int(float64(width) * 0.25)), MaxY: IntPtr(int(float64(height) * 0.12))}); home != nil {
		clickOCRBox(bounds, home, false)
		time.Sleep(700 * time.Millisecond)
		boxes, bounds, err = OCRWindow(hwnd)
		if err != nil {
			return nil, nil, bounds, err
		}
		width, height = bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	}
	sx, sy := bounds.Left+int(float64(width)*0.45), bounds.Top+int(float64(height)*0.138)
	if a := FindOCRMatch(boxes, []string{"搜索", "我想看", "输入关键词"}, MatchFilter{MinX: int(float64(width) * 0.15), MaxX: IntPtr(int(float64(width) * 0.80)), MinY: int(float64(height) * 0.06), MaxY: IntPtr(int(float64(height) * 0.20))}); a != nil {
		cx, cy := a.Center()
		sx, sy = bounds.Left+cx, bounds.Top+cy
	} else if m := FindOCRMatch(boxes, []string{"q"}, MatchFilter{MinX: int(float64(width) * 0.15), MaxX: IntPtr(int(float64(width) * 0.30)), MinY: int(float64(height) * 0.07), MaxY: IntPtr(int(float64(height) * 0.20))}); m != nil {
		x := m.X + m.W + 120
		if max := int(float64(width) * 0.65); x > max {
			x = max
		}
		_, cy := m.Center()
		sx, sy = bounds.Left+x, bounds.Top+cy
	}
	_ = ClickScreen(sx, sy, false, false)
	time.Sleep(250 * time.Millisecond)
	ctrlKey(0x41)
	if err := SetClipboardText(targetName); err != nil {
		return nil, boxes, bounds, err
	}
	ctrlKey(0x56)
	time.Sleep(200 * time.Millisecond)
	tapKey(0x0D)
	emit("已提交搜索，等待结果刷新...")
	time.Sleep(2200 * time.Millisecond)
	boxes, bounds, err = OCRWindow(hwnd)
	if err != nil {
		return nil, nil, bounds, err
	}
	width, height = bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	short := targetName
	if len([]rune(targetName)) >= 16 {
		r := []rune(targetName)
		short = string(r[:12])
	}
	hit := FindOCRMatch(boxes, []string{targetName, short}, MatchFilter{MinX: int(float64(width) * 0.12), MinY: int(float64(height) * 0.20)})
	return hit, boxes, bounds, nil
}

func TriggerDirectDownload(targetName string, opts TriggerOptions) (string, error) {
	return TriggerClientDownload(targetName, opts)
}

type TriggerOptions struct {
	DownloadDir  string
	ExpectedSize *int64
	Wait         time.Duration
	Log          func(string)
}

func TriggerClientDownload(targetName string, opts TriggerOptions) (string, error) {
	emit := opts.Log
	if emit == nil {
		emit = func(string) {}
	}
	dlDir := opts.DownloadDir
	if dlDir == "" {
		dlDir = DetectBaiduDownloadDir()
	}
	hwnd, _, err := FindBaiduMainWindow()
	if err != nil {
		return "", err
	}
	bounds, err := BringWindowFront(hwnd)
	if err != nil {
		return "", err
	}
	width, height := bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	emit(fmt.Sprintf("已定位百度网盘窗口 (%dx%d)，正在搜索：%s", width, height, targetName))
	hit, boxes, bounds, err := searchInClient(hwnd, targetName, emit)
	if err != nil {
		return "", err
	}
	width, height = bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	if hit == nil {
		emit(fmt.Sprintf("OCR 未在搜索结果中找到 '%s'（可检查客户端是否登录同一账号）", targetName))
		return "", nil
	}
	_ = boxes
	hx, hy := hit.Center()
	emit(fmt.Sprintf("已找到目标 '%s'，正在右键点击 -> 下载", hit.Text))
	_ = ClickScreen(bounds.Left+hx, bounds.Top+hy, true, false)
	time.Sleep(600 * time.Millisecond)
	boxes, bounds, err = OCRWindow(hwnd)
	if err != nil {
		return "", err
	}
	dl := FindOCRMatch(boxes, []string{"下载"}, MatchFilter{MinX: max(0, hit.X-10), MaxX: IntPtr(min(width, hit.X+280)), MinY: max(0, hit.Y-40), MaxY: IntPtr(min(height, hit.Y+360))})
	if dl == nil {
		dl = FindOCRMatch(boxes, []string{"下载"}, MatchFilter{MinX: int(float64(width) * 0.15), MinY: int(float64(height) * 0.15)})
	}
	if dl == nil {
		tapKey(0x1B)
		emit("未找到 '下载' 菜单按钮，请确认百度网盘客户端界面未被遮挡。")
		return "", nil
	}
	cx, cy := dl.Center()
	_ = ClickScreen(bounds.Left+cx, bounds.Top+cy, false, false)
	time.Sleep(900 * time.Millisecond)
	boxes, bounds, err = OCRWindow(hwnd)
	if err != nil {
		return "", err
	}
	if c := FindOCRMatch(boxes, []string{"开始下载", "确认下载", "确定"}, MatchFilter{MinX: int(float64(width) * 0.25), MinY: int(float64(height) * 0.35)}); c != nil {
		emit(fmt.Sprintf("点击确认按钮：'%s'", c.Text))
		cx, cy := c.Center()
		_ = ClickScreen(bounds.Left+cx, bounds.Top+cy, false, false)
		time.Sleep(600 * time.Millisecond)
	}
	if opts.Wait > 0 {
		emit(fmt.Sprintf("等待下载落盘到 %s（最长 %d 秒）...", dlDir, int(opts.Wait.Seconds())))
		return WaitForDownload(dlDir, targetName, opts.ExpectedSize, opts.Wait, time.Second, nil), nil
	}
	return dlDir, nil
}

func TriggerOfflineDownload(rawURL string, opts OfflineOptions) error {
	emit := opts.Log
	if emit == nil {
		emit = func(string) {}
	}
	if err := ValidateOfflineURL(rawURL); err != nil {
		return err
	}
	hwnd, _, err := FindBaiduMainWindow()
	if err != nil {
		return err
	}
	bounds, err := BringWindowFront(hwnd)
	if err != nil {
		return err
	}
	clickText := func(targets []string, f MatchFilter, right bool) (*OcrBox, bool) {
		boxes, b2, err := OCRWindow(hwnd)
		if err != nil {
			return nil, false
		}
		bounds = b2
		if hit := FindOCRMatch(boxes, targets, f); hit != nil {
			emit(fmt.Sprintf("点击 '%s'", hit.Text))
			clickOCRBox(bounds, hit, right)
			return hit, true
		}
		return nil, false
	}
	width := bounds.Right - bounds.Left
	height := bounds.Bottom - bounds.Top
	if _, ok := clickText([]string{"传输"}, MatchFilter{MaxX: IntPtr(int(float64(width) * 0.25))}, false); !ok {
		emit("OCR 未找到 '传输'，按左侧导航比例位置点击")
		_ = ClickScreen(bounds.Left+int(float64(width)*0.08), bounds.Top+int(float64(height)*0.45), false, false)
	}
	time.Sleep(900 * time.Millisecond)
	if _, ok := clickText([]string{"云添加"}, MatchFilter{MinY: int(float64(height) * 0.08), MaxY: IntPtr(int(float64(height) * 0.45))}, false); !ok {
		return errors.New("未找到 '云添加' 按钮（OCR 未匹配，已中止离线添加）")
	}
	time.Sleep(800 * time.Millisecond)
	if _, ok := clickText([]string{"新建链接任务", "添加链接", "新建任务", "+"}, MatchFilter{MinY: int(float64(height) * 0.10)}, false); !ok {
		emit("未 OCR 到新建按钮，按比例位置兜底点击")
		_ = ClickScreen(bounds.Left+int(float64(width)*0.20), bounds.Top+int(float64(height)*0.20), false, false)
		time.Sleep(700 * time.Millisecond)
		_, _ = clickText([]string{"新建链接任务", "添加链接", "新建任务"}, MatchFilter{}, false)
	}
	time.Sleep(700 * time.Millisecond)
	if err := SetClipboardText(rawURL); err != nil {
		return err
	}
	ctrlKey(0x56)
	time.Sleep(400 * time.Millisecond)
	width = bounds.Right - bounds.Left
	height = bounds.Bottom - bounds.Top
	if _, ok := clickText([]string{"开始下载", "确定", "添加"}, MatchFilter{MinX: int(float64(width) * 0.20), MinY: int(float64(height) * 0.30)}, false); !ok {
		return errors.New("未找到 '开始下载'/'确定'/'添加' 按钮，离线任务可能未提交")
	}
	time.Sleep(1200 * time.Millisecond)
	emit("已提交离线下载链接到百度网盘客户端，请在传输列表查看进度。")
	return nil
}

func TriggerCreateShareLink(targetName string, opts ShareUIOptions) (ShareUIResult, error) {
	emit := opts.Log
	if emit == nil {
		emit = func(string) {}
	}
	hwnd, _, err := FindBaiduMainWindow()
	if err != nil {
		return ShareUIResult{}, err
	}
	bounds, err := BringWindowFront(hwnd)
	if err != nil {
		return ShareUIResult{}, err
	}
	width, height := bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	emit(fmt.Sprintf("已定位百度网盘窗口 (%dx%d)，正在搜索：%s", width, height, targetName))
	hit, _, bounds, err := searchInClient(hwnd, targetName, emit)
	if err != nil {
		return ShareUIResult{}, err
	}
	width, height = bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	if hit == nil {
		return ShareUIResult{}, fmt.Errorf("OCR 未在搜索结果中找到 '%s'", targetName)
	}
	emit(fmt.Sprintf("已找到目标 '%s'，正在右键点击 -> 分享", hit.Text))
	hx, hy := hit.Center()
	_ = ClickScreen(bounds.Left+hx, bounds.Top+hy, true, false)
	time.Sleep(700 * time.Millisecond)
	boxes, bounds, err := OCRWindow(hwnd)
	if err != nil {
		return ShareUIResult{}, err
	}
	width, height = bounds.Right-bounds.Left, bounds.Bottom-bounds.Top
	shareBtn := FindOCRMatch(boxes, []string{"分享"}, MatchFilter{MinX: max(0, hit.X-10), MaxX: IntPtr(min(width, hit.X+320)), MinY: max(0, hit.Y-40), MaxY: IntPtr(min(height, hit.Y+400))})
	if shareBtn == nil {
		shareBtn = FindOCRMatch(boxes, []string{"分享"}, MatchFilter{MinX: int(float64(width) * 0.15), MinY: int(float64(height) * 0.15)})
	}
	if shareBtn == nil {
		tapKey(0x1B)
		return ShareUIResult{}, errors.New("未找到 '分享' 菜单按钮")
	}
	clickOCRBox(bounds, shareBtn, false)
	time.Sleep(1000 * time.Millisecond)
	boxes, bounds, err = OCRWindow(hwnd)
	if err != nil {
		return ShareUIResult{}, err
	}
	createBtn := FindOCRMatch(boxes, []string{"创建链接", "复制链接及提取码", "创建并复制链接", "复制链接"}, MatchFilter{MinX: int(float64(width) * 0.20), MinY: int(float64(height) * 0.20)})
	if createBtn == nil {
		return ShareUIResult{}, errors.New("未找到 '创建链接'/'复制链接及提取码' 按钮")
	}
	emit(fmt.Sprintf("点击创建/复制按钮：'%s'", createBtn.Text))
	clickOCRBox(bounds, createBtn, false)
	time.Sleep(1500 * time.Millisecond)
	text, err := GetClipboardText()
	if err != nil {
		return ShareUIResult{Raw: text}, err
	}
	res := ParseShareClipboard(text)
	if res.URL == "" {
		return res, fmt.Errorf("剪贴板未解析到分享链接: %q", text)
	}
	emit(fmt.Sprintf("已创建分享链接：%s", res.URL))
	return res, nil
}
