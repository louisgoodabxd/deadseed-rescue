//go:build !windows

package baiduui

import (
	"errors"
	"time"
)

var ErrUnsupported = errors.New("baiduui: Windows desktop UI automation is only supported on Windows")

type WindowBounds struct{ Left, Top, Right, Bottom int }

func FindBaiduMainWindow() (uintptr, WindowBounds, error)             { return 0, WindowBounds{}, ErrUnsupported }
func BringWindowFront(hwnd uintptr) (WindowBounds, error)             { return WindowBounds{}, ErrUnsupported }
func CaptureWindowBMP(hwnd uintptr, outPath string) (int, int, error) { return 0, 0, ErrUnsupported }
func OCRWindow(hwnd uintptr) ([]OcrBox, WindowBounds, error) {
	return nil, WindowBounds{}, ErrUnsupported
}
func ClickScreen(x, y int, right, double bool) error { return ErrUnsupported }
func SetClipboardText(text string) error             { return ErrUnsupported }

type TriggerOptions struct {
	DownloadDir  string
	ExpectedSize *int64
	Wait         time.Duration
	Log          func(string)
}

func TriggerClientDownload(targetName string, opts TriggerOptions) (string, error) {
	return "", ErrUnsupported
}
func TriggerDirectDownload(targetName string, opts TriggerOptions) (string, error) {
	return "", ErrUnsupported
}
func GetClipboardText() (string, error) { return "", ErrUnsupported }
func TriggerOfflineDownload(rawURL string, opts OfflineOptions) error {
	return ErrUnsupported
}
func TriggerCreateShareLink(targetName string, opts ShareUIOptions) (ShareUIResult, error) {
	return ShareUIResult{}, ErrUnsupported
}
