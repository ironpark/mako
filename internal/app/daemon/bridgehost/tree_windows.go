//go:build windows

package bridgehost

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"golang.org/x/sys/windows"
)

// Tree is a command the daemon started together with every process it
// spawns, so teardown reaches grandchildren as well as the command itself.
// On Unix the command leads a process group of its own; on Windows it runs
// in a kill-on-close Job Object it joins before its first instruction runs.
//
// A nil *Tree is valid and does nothing.
type Tree struct {
	pid        int
	proc       *os.Process
	job        *procscope.Job // nil when the system would not nest the command in one
	mu         sync.Mutex
	waitHandle windows.Handle
	waitRefs   int
	waitClosed bool
	reaped     bool
	pidSignals atomic.Int64
}

// startTree creates cmd suspended, puts it in a fresh kill-on-close job and
// only then resumes it, so nothing it spawns can escape the job. Should the
// system not nest it in a job (the daemon's own may forbid that), it runs
// without one and teardown reaches the command alone.
func startTree(cmd *exec.Cmd) (*Tree, error) {
	job, err := procscope.NewJob()
	if err != nil {
		job = nil
	}
	if job != nil {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	}
	if err := safeexec.Start(cmd); err != nil {
		if job != nil {
			_ = job.Close()
		}
		return nil, err
	}
	t := &Tree{pid: cmd.Process.Pid, proc: cmd.Process}
	if h, herr := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(t.pid)); herr == nil {
		t.waitHandle = h
	}
	if job == nil {
		return t, nil
	}
	// cmd.Process holds the process's handle open, so its PID still names it.
	if err := job.AssignPID(t.pid); err != nil {
		_ = job.Close()
	} else {
		t.job = job
	}
	if err := resumeProcess(uint32(t.pid)); err != nil {
		t.close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("resume %s: %w", cmd.Path, err)
	}
	return t, nil
}

// resumeProcess resumes the threads of a process created suspended. os/exec
// closes the main thread's handle, so the thread is found by its owner.
func resumeProcess(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := false
	for err = windows.Thread32First(snap, &entry); err == nil; err = windows.Thread32Next(snap, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		th, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if openErr != nil {
			return openErr
		}
		_, resumeErr := windows.ResumeThread(th)
		_ = windows.CloseHandle(th)
		if resumeErr != nil {
			return resumeErr
		}
		resumed = true
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return err
	}
	if !resumed {
		return errors.New("no thread to resume")
	}
	return nil
}

func (t *Tree) kill(exited <-chan struct{}, _ time.Duration) {
	if t.job != nil {
		// A job is named by its handle, never by a PID, so terminating it
		// is safe even after the command was reaped.
		_ = t.job.Terminate(1)
		return
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}
	t.mu.Lock()
	if t.reaped {
		t.mu.Unlock()
		return
	}
	t.pidSignals.Add(1)
	_ = t.proc.Kill()
	t.mu.Unlock()
}

func (t *Tree) closeWaitHandleLocked() windows.Handle {
	t.waitClosed = true
	if t.waitRefs > 0 || t.waitHandle == 0 {
		return 0
	}
	h := t.waitHandle
	t.waitHandle = 0
	return h
}

func (t *Tree) waitLeaderExit() {
	t.mu.Lock()
	if t.waitClosed || t.waitHandle == 0 {
		t.mu.Unlock()
		return
	}
	h := t.waitHandle
	t.waitRefs++
	t.mu.Unlock()

	_, _ = windows.WaitForSingleObject(h, windows.INFINITE)

	t.mu.Lock()
	t.waitRefs--
	var closeH windows.Handle
	if t.waitRefs == 0 && t.waitClosed && t.waitHandle != 0 {
		closeH = t.waitHandle
		t.waitHandle = 0
	}
	t.mu.Unlock()
	if closeH != 0 {
		_ = windows.CloseHandle(closeH)
	}
}

func (t *Tree) reap(cmd *exec.Cmd) error {
	t.mu.Lock()
	t.reaped = true
	h := t.closeWaitHandleLocked()
	t.mu.Unlock()
	if h != 0 {
		_ = windows.CloseHandle(h)
	}
	if cmd == nil {
		return nil
	}
	return cmd.Wait()
}

func (t *Tree) close() {
	// Close the Job Object first so any blocked WaitForSingleObject unblocks
	// promptly; waitHandle is only closed once no goroutine is waiting on it.
	if t.job != nil {
		_ = t.job.Close()
	}
	t.mu.Lock()
	h := t.closeWaitHandleLocked()
	t.mu.Unlock()
	if h != 0 {
		_ = windows.CloseHandle(h)
	}
}
