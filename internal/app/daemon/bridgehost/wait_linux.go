//go:build linux

package bridgehost

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func waitLeaderUnreaped(pid int) {
	if pid <= 0 {
		return
	}
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.ENOSYS) {
			for !linuxProcessExitedOrZombie(pid) {
				time.Sleep(10 * time.Millisecond)
			}
		}
		return
	}
}

func linuxProcessExitedOrZombie(pid int) bool {
	if unix.Kill(pid, 0) != nil {
		return true
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	rparen := bytes.LastIndexByte(raw, ')')
	if rparen < 0 || rparen+2 >= len(raw) {
		return false
	}
	state := raw[rparen+2]
	return state == 'Z' || state == 'X'
}
