//go:build unix

package acpbridge

import "syscall"

func testProcessAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) == nil
}
