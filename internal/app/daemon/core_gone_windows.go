//go:build windows

package daemon

import (
	"errors"

	"golang.org/x/sys/windows"
)

const winStillActive = 259

func coreGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// ERROR_INVALID_PARAMETER means the PID does not exist.
		// ERROR_ACCESS_DENIED means a process with that PID is still alive.
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code != winStillActive
}
