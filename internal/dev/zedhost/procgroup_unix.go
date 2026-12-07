//go:build !windows

package zedhost

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

// configureProcessGroup starts cmd in its own process group so cancellation
// terminates both the direct child and any grandchildren it spawned.
func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
}

// killProcessGroup sends SIGKILL to cmd's entire process group, falling back
// to killing cmd.Process directly if group signaling fails for a reason other
// than ESRCH.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if pid := cmd.Process.Pid; pid > 0 {
		err := syscall.Kill(-pid, syscall.SIGKILL)
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
	}
	return cmd.Process.Kill()
}

// runProcessTree starts cmd in its own process group, registers its group
// killer with activeProcessTrees for worker shutdown cleanup, and waits for it.
func runProcessTree(cmd *exec.Cmd) error {
	configureProcessGroup(cmd)
	if err := safeexec.Start(cmd); err != nil {
		return err
	}
	unregister := activeProcessTrees.register(func() {
		_ = killProcessGroup(cmd)
	})
	defer unregister()
	return cmd.Wait()
}

// runWorkerProcessTree runs an isolated worker subprocess in its own process
// group while keeping stdinPipe open until cancellation or worker exit.
// On cancellation it closes stdinPipe first so the worker's stdin-EOF monitor
// can tear down child process groups (npm/runCommand) that have their own PGIDs
// before falling back to SIGKILL on the worker's own process group.
func runWorkerProcessTree(cmd *exec.Cmd, stdinPipe io.WriteCloser, payload []byte) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Cancel = func() error {
		_ = stdinPipe.Close()
		if cmd.Process == nil {
			return nil
		}
		if pid := cmd.Process.Pid; pid > 0 {
			deadline := time.Now().Add(200 * time.Millisecond)
			for time.Now().Before(deadline) {
				if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
					return os.ErrProcessDone
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		return killProcessGroup(cmd)
	}

	if err := safeexec.Start(cmd); err != nil {
		_ = stdinPipe.Close()
		return err
	}
	unregister := activeProcessTrees.register(func() {
		_ = stdinPipe.Close()
		_ = killProcessGroup(cmd)
	})
	defer unregister()

	line := append(bytes.Clone(payload), '\n')
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = stdinPipe.Write(line)
	}()

	err := cmd.Wait()
	_ = stdinPipe.Close()
	<-writeDone
	return err
}
