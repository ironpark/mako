//go:build unix

package usage

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// configureUsageCmd starts cmd in its own process group and kills the entire
// group with SIGKILL on timeout or cancellation so grandchild processes cannot
// outlive a timed-out probe or hold stdout/stderr pipes open.
func configureUsageCmd(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err != nil {
			if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				return killErr
			}
			return err
		}
		return nil
	}
}
