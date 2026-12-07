//go:build windows

package zedhost

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

const winStillActive = 259

var errProcessAlreadyExited = errors.New("process already exited")

type winJob struct {
	mu         sync.Mutex
	handle     windows.Handle
	assigned   bool
	terminated bool
	closed     bool
}

func newKillOnCloseJob() (*winJob, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return &winJob{handle: h}, nil
}

func (j *winJob) assign(pid int) error {
	proc, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(pid),
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(proc)

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.handle == 0 {
		_ = windows.TerminateProcess(proc, 1)
		return windows.ERROR_INVALID_HANDLE
	}
	if err := windows.AssignProcessToJobObject(j.handle, proc); err != nil {
		var code uint32
		if getErr := windows.GetExitCodeProcess(proc, &code); getErr == nil && code != winStillActive {
			return errProcessAlreadyExited
		}
		_ = windows.TerminateProcess(proc, 1)
		return err
	}
	j.assigned = true
	if j.terminated {
		_ = windows.TerminateJobObject(j.handle, 1)
	}
	return nil
}

func (j *winJob) terminate() (wasAssigned bool, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.terminated = true
	if j.closed || j.handle == 0 || !j.assigned {
		return false, nil
	}
	return true, windows.TerminateJobObject(j.handle, 1)
}

func (j *winJob) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	j.closed = true
	if j.handle != 0 {
		_ = windows.CloseHandle(j.handle)
		j.handle = 0
	}
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 500 * time.Millisecond
}

// runProcessTree starts cmd inside a Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so cancellation, worker exit, or normal
// completion tears down the entire process tree without handle leaks.
func runProcessTree(cmd *exec.Cmd) error {
	return runWithWindowsJob(cmd, nil, nil)
}

// runWorkerProcessTree starts an isolated worker inside a Windows Job Object
// (whose nested job membership automatically covers child npm/runCommand
// processes and grandchildren) while keeping stdinPipe open until cancellation
// or worker exit.
func runWorkerProcessTree(cmd *exec.Cmd, stdinPipe io.WriteCloser, payload []byte) error {
	return runWithWindowsJob(cmd, stdinPipe, payload)
}

func runWithWindowsJob(cmd *exec.Cmd, stdinPipe io.WriteCloser, payload []byte) error {
	job, err := newKillOnCloseJob()
	if err != nil {
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		return err
	}
	defer job.close()

	killTree := func() error {
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		wasAssigned, termErr := job.terminate()
		if wasAssigned && termErr == nil {
			return nil
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return termErr
	}
	cmd.Cancel = killTree
	cmd.WaitDelay = 500 * time.Millisecond

	if err := safeexec.Start(cmd); err != nil {
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		return err
	}
	if err := job.assign(cmd.Process.Pid); err != nil && !errors.Is(err, errProcessAlreadyExited) {
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		_, _ = job.terminate()
		_ = cmd.Process.Kill()
		job.close()
		_ = cmd.Wait()
		return err
	}

	unregister := activeProcessTrees.register(func() {
		_ = killTree()
	})
	defer unregister()

	var writeDone chan struct{}
	if stdinPipe != nil {
		line := append(bytes.Clone(payload), '\n')
		writeDone = make(chan struct{})
		go func() {
			defer close(writeDone)
			_, _ = stdinPipe.Write(line)
		}()
	}

	waitErr := cmd.Wait()
	if stdinPipe != nil {
		_ = stdinPipe.Close()
		<-writeDone
	}
	return waitErr
}
