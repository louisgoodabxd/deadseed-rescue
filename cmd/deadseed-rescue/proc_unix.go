//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(data)
		if idx := strings.LastIndexByte(s, ')'); idx >= 0 && idx+2 < len(s) {
			fields := strings.Fields(s[idx+2:])
			if len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X") {
				return false
			}
		}
	}
	return true
}

func isDeadseedProcess(pid int) bool {
	if !isProcessAlive(pid) {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return isProcessAlive(pid)
	}
	parts := strings.Split(string(data), "\x00")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(parts[0]))
	if strings.Contains(base, "deadseed-rescue") {
		return true
	}
	if exe, err := os.Executable(); err == nil {
		exeBase := strings.ToLower(filepath.Base(exe))
		if exeBase != "" && base == exeBase {
			return true
		}
	}
	return false
}

func processStartTime(pid int) time.Time {
	if pid <= 0 {
		return time.Time{}
	}
	if fi, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

func stopProcess(pid int) error {
	if !isDeadseedProcess(pid) {
		return fmt.Errorf("process %d is not a running deadseed-rescue instance", pid)
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}
