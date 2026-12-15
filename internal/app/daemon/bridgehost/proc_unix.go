//go:build unix

package bridgehost

import (
	"os/exec"
	"syscall"
	"time"
)

// PrepareProcessGroup puts an ACP child process (or opt-in ACP terminal command)
// into its own process group so teardown can terminate the entire process tree
// without leaving orphaned grandchildren behind.
func PrepareProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// KillProcessGroup terminates the process group led by pid. If exited is
// non-nil, it returns immediately if the process has already exited (avoiding
// signaling a reused PID), otherwise sends SIGTERM first and escalates to
// SIGKILL only if the process does not exit within grace.
func KillProcessGroup(pid int, exited <-chan struct{}, grace time.Duration) {
	if pid <= 0 {
		return
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}
	if grace > 0 && exited != nil {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		timer := time.NewTimer(grace)
		select {
		case <-exited:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func signalProcessGroup(pid int, force bool) {
	if pid <= 0 {
		return
	}
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(-pid, sig)
}
