// SPDX-License-Identifier: AGPL-3.0-only

//go:build windows

// liveness_windows.go — the Windows half of the LIA-464 probe (the
// process liveness law, docs/architecture.md): OpenProcess +
// GetExitCodeProcess (the spec's Windows mechanism).
//
// The mapping:
//
//	OpenProcess fails (ERROR_FILE_NOT_FOUND) — the process is gone
//	                                        (dead)
//	OpenProcess fails (access denied)         — the process exists
//	                                        under another context
//	                                        (alive)
//	OpenProcess fails (anything else)         — unknown (fail-closed:
//	                                        the touch-based reading stands)
//	GetExitCodeProcess == STILL_ACTIVE        — alive
//	any other exit code                       — dead
package logic

import (
	"syscall"
	"unsafe"
)

const (
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259 // ST_ACTIVE, the GetExitCodeProcess sentinel
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess        = kernel32.NewProc("OpenProcess")
	procGetExitCodeProcess = kernel32.NewProc("GetExitCodeProcess")
	procCloseHandle        = kernel32.NewProc("CloseHandle")
)

// probePID answers the platform PID check for one registration.
func probePID(pid int) LivenessState {
	h, _, err := procOpenProcess.Call(
		uintptr(processQueryLimitedInformation), 0, uintptr(pid))
	if h == 0 {
		switch err {
		case syscall.ERROR_FILE_NOT_FOUND:
			return LivenessDead
		case syscall.ERROR_ACCESS_DENIED:
			return LivenessAlive
		default:
			return LivenessUnknown
		}
	}
	defer procCloseHandle.Call(h)

	var code uint32
	if r1, _, _ := procGetExitCodeProcess.Call(h, uintptr(unsafe.Pointer(&code))); r1 == 0 {
		return LivenessUnknown
	}
	if code == stillActive {
		return LivenessAlive
	}
	return LivenessDead
}
