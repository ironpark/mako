//go:build windows

package procscope

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Job wraps a non-inheritable Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so all assigned processes and their
// descendants are terminated when the job handle is closed.
type Job struct {
	mu     sync.Mutex
	handle windows.Handle
}

// NewJob creates a non-inheritable Windows Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE enabled.
func NewJob() (*Job, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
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
	return &Job{handle: h}, nil
}

// AssignProcess assigns an existing process handle to the job object.
func (j *Job) AssignProcess(handle windows.Handle) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return windows.ERROR_INVALID_HANDLE
	}
	return windows.AssignProcessToJobObject(j.handle, handle)
}

// AssignPID opens the process with the permissions required by
// AssignProcessToJobObject and assigns it to the job object.
func (j *Job) AssignPID(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("procscope: invalid pid %d", pid)
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(proc)
	return j.AssignProcess(proc)
}

// Terminate terminates every process currently associated with the job object
// with exitCode.
func (j *Job) Terminate(exitCode uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return windows.ERROR_INVALID_HANDLE
	}
	return windows.TerminateJobObject(j.handle, exitCode)
}

// Close closes the underlying job handle, terminating all assigned processes
// via JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE. Close is idempotent.
func (j *Job) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return nil
	}
	h := j.handle
	j.handle = 0
	return windows.CloseHandle(h)
}
