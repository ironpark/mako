//go:build !windows

package crashdump

import (
	"errors"
	"os"
	"syscall"
)

// PIDAlive reports whether a process with pid is currently running.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer func() { _ = proc.Release() }()
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
