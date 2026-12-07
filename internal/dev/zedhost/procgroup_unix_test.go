//go:build !windows

package zedhost

import (
	"errors"
	"syscall"
)

func testProcessStatus(pid int) (alive bool, esrch bool) {
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, false
	}
	return false, errors.Is(err, syscall.ESRCH)
}

func killTestPID(pid int) {
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
