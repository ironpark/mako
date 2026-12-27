//go:build !windows

package gitops

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// openNonblock opens a FIFO without waiting for a writer, so that what is
// opened is seen to be no regular file and refused.
const openNonblock = syscall.O_NONBLOCK

// hookGroup starts the hook cmd runs in a process group of its own, and
// has its context ending kill the group: the shell and whatever it
// started, which would otherwise outlive it.
func hookGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// gitEndGrace is how long git, and what it started, has to end once asked.
const gitEndGrace = 5 * time.Second

// gitGroup starts git in a process group of its own, and has its context
// ending ask the group to end, as a terminal does: git then removes its lock
// files, which killed it would leave to refuse every git after it. What is
// left of the group after gitEndGrace, as a hook that does not listen, is
// killed.
func gitGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		group := -cmd.Process.Pid
		if syscall.Kill(group, syscall.SIGTERM) != nil {
			return os.ErrProcessDone // none is left to ask, or none but the dead
		}
		for asked := time.Now(); time.Since(asked) < gitEndGrace; time.Sleep(5 * time.Millisecond) {
			if syscall.Kill(group, 0) != nil {
				return nil
			}
		}
		_ = syscall.Kill(group, syscall.SIGKILL)
		return nil
	}
}
