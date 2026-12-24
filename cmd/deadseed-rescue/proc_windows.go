//go:build windows

package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

const (
	winProcessQueryLimitedInformation = 0x1000
	winStillActive                    = 259
)

var (
	modKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procGetExitCodeProcess = modKernel32.NewProc("GetExitCodeProcess")
)

func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(winProcessQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	r1, _, _ := procGetExitCodeProcess.Call(uintptr(h), uintptr(unsafe.Pointer(&code)))
	if r1 == 0 {
		return false
	}
	return code == winStillActive
}

func isDeadseedProcess(pid int) bool {
	return isProcessAlive(pid)
}

func processStartTime(_ int) time.Time {
	return time.Time{}
}

func stopProcess(pid int) error {
	if !isProcessAlive(pid) {
		return fmt.Errorf("process %d is not running", pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
