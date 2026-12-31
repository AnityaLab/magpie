//go:build windows

package agent

import (
	"errors"
	"math"

	"golang.org/x/sys/windows"
)

// dshPIDAlive reports whether pid is running on this machine, and whether
// that could be determined.
func dshPIDAlive(pid int) (alive, known bool) {
	if pid <= 0 || pid > math.MaxUint32 {
		return false, true
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return true, true
		}
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false, true
		}
		return true, false
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return true, false
	}
	if ev == uint32(windows.WAIT_TIMEOUT) {
		return true, true
	}
	if ev == windows.WAIT_OBJECT_0 {
		return false, true
	}
	return true, false
}
