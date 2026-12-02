//go:build unix

package daemon

import (
	"os/exec"
	"syscall"
	"time"
)

// prepareACPCommand puts an ACP child process (or opt-in ACP terminal command)
// into its own process group so teardown can terminate the entire process tree
// without leaving orphaned grandchildren behind.
func prepareACPCommand(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killACPProcessGroup terminates the process group led by pid. If exited is
// non-nil, it sends SIGTERM first and waits briefly before escalating to
// SIGKILL.
func killACPProcessGroup(pid int, exited <-chan struct{}, grace time.Duration) {
	if pid <= 0 {
		return
	}
	if grace > 0 && exited != nil {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		timer := time.NewTimer(grace)
		select {
		case <-exited:
			timer.Stop()
		case <-timer.C:
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
