// SPDX-License-Identifier: AGPL-3.0-only

//go:build !windows

// liveness_unix.go — the POSIX half of the LIA-464 probe (the
// process liveness law, docs/architecture.md): signal 0. SIGKILL is
// never sent — signal 0 performs the error checks only, which is
// exactly the existence question (the spec: "POSIX: signal 0").
//
// The error mapping:
//
//	(nil)      — the process exists (alive)
//	(ESRCH)    — no such process (dead)
//	(EPERM)    — the process exists but the check is not permitted
//	             (alive — it runs under another context)
//	(anything else) — unknown (fail-closed: the touch-based reading stands)
package logic

import (
	"syscall"
)

// probePID answers the platform PID check for one registration.
func probePID(pid int) LivenessState {
	err := syscall.Kill(pid, 0)
	switch {
	case err == nil:
		return LivenessAlive
	case err == syscall.ESRCH:
		return LivenessDead
	case err == syscall.EPERM:
		return LivenessAlive
	default:
		return LivenessUnknown
	}
}
