//go:build !windows

package agent

import (
	"errors"
	"syscall"
)

// dshPIDAlive reports whether pid is running on this machine, and whether
// that could be determined.
func dshPIDAlive(pid int) (alive, known bool) {
	if pid <= 0 {
		return false, true
	}
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, true
	}
	if errors.Is(err, syscall.ESRCH) {
		return false, true
	}
	return true, false
}
