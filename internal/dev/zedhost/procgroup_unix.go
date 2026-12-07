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

// inWorkerProcess reports whether the current process is executing as an
// isolated zedhost worker subprocess. It checks both runningInWorker (set by
// MaybeRunWorker before unsetting WorkerEnv) and the WorkerEnv variable itself
// (for tests exercising worker behavior directly).
func inWorkerProcess() bool {
	return runningInWorker.Load() || os.Getenv(WorkerEnv) == "1"
}

// configureProcessGroup prepares cmd for forceful cancellation. Outside an
// isolated worker, cmd is started as its own process group leader (Setpgid:
// true) so cancellation terminates both cmd and any grandchildren it spawns.
// Inside an isolated worker, the worker itself is already a dedicated process
// group leader (created by runWorkerProcessTree), so Setpgid is left false and
// children inherit the worker's PGID; signaling SIGKILL to -workerPID then
// tears down the worker and its entire descendant tree atomically.
func configureProcessGroup(cmd *exec.Cmd) {
	if !inWorkerProcess() {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Setpgid = true
	} else if cmd.SysProcAttr != nil {
		cmd.SysProcAttr.Setpgid = false
	}
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 500 * time.Millisecond
}

// killProcessGroup sends SIGKILL to cmd's entire process group when cmd was
// started as a process group leader (Setpgid: true), falling back to killing
// cmd.Process directly if group signaling fails for a reason other than ESRCH.
// When cmd inherited the caller's process group (Setpgid: false), it kills
// cmd.Process directly instead of signaling -pid (which would return ESRCH and
// falsely report os.ErrProcessDone without killing cmd.Process).
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		if pid := cmd.Process.Pid; pid > 0 {
			err := syscall.Kill(-pid, syscall.SIGKILL)
			if err == nil {
				return nil
			}
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
		}
	}
	return cmd.Process.Kill()
}

// runProcessTree configures cmd's process group and cancellation hook, starts
// it, registers its killer with activeProcessTrees for worker shutdown cleanup,
// and waits for it.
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

// runWorkerProcessTree runs an isolated worker subprocess as its own process
// group leader (PGID == worker PID) while keeping stdinPipe open until
// cancellation or worker exit. Subprocesses spawned inside the worker
// (npm/runCommand) inherit the worker's PGID via configureProcessGroup, so on
// cancellation closing stdinPipe and signaling SIGKILL to -workerPID kills the
// worker and all children/grandchildren atomically in one kernel signal—even
// if the worker itself is stopped (SIGSTOP) and cannot process stdin EOF.
// Keeping stdinPipe open until exit also allows the worker's stdin-EOF monitor
// to clean up if the parent dies unexpectedly.
func runWorkerProcessTree(cmd *exec.Cmd, stdinPipe io.WriteCloser, payload []byte) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Cancel = func() error {
		_ = stdinPipe.Close()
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
