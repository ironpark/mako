//go:build windows

package core

import (
	"errors"
	"os"
	"sync"
	"time"
	"unsafe"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/corewire"
	"golang.org/x/sys/windows"
)

type winExecChild struct {
	process   windows.Handle
	job       *procscope.Job
	pid       int
	startedNS int64
	stderrR   *os.File

	procMu     sync.Mutex
	procClosed bool

	exited   chan struct{}
	exitCode int64
}

func startExecChild(cfg corewire.BootConfig) (childProcess, error) {
	return startPipedExecChild(cfg, nil, nil)
}

// startPipedExecChild shares the exec lifecycle with stdio. Nil pipe ends
// select the original exec-mode null stdin and stdout.
func startPipedExecChild(cfg corewire.BootConfig, stdin, stdout *os.File) (childProcess, error) {
	var stderrR, stderrW windows.Handle
	sa := &windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	if err := windows.CreatePipe(&stderrR, &stderrW, sa, 0); err != nil {
		return nil, err
	}
	_ = windows.SetHandleInformation(stderrR, windows.HANDLE_FLAG_INHERIT, 0)

	nulPath, _ := windows.UTF16PtrFromString("NUL")
	nulHandle, err := windows.CreateFile(
		nulPath,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		sa,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		return nil, err
	}

	job, err := procscope.NewJob()
	if err != nil {
		_ = windows.CloseHandle(nulHandle)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		return nil, err
	}

	line, err := windows.UTF16PtrFromString(procscope.FormatWindowsCommandLine(cfg.Argv, os.Getenv("ComSpec")))
	if err != nil {
		_ = job.Close()
		_ = windows.CloseHandle(nulHandle)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		return nil, err
	}
	block, err := procscope.BuildWindowsEnvBlock(buildChildEnv(cfg))
	if err != nil {
		_ = job.Close()
		_ = windows.CloseHandle(nulHandle)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		return nil, err
	}
	var cwd *uint16
	if cfg.Dir != "" {
		if cwd, err = windows.UTF16PtrFromString(cfg.Dir); err != nil {
			_ = job.Close()
			_ = windows.CloseHandle(nulHandle)
			_ = windows.CloseHandle(stderrR)
			_ = windows.CloseHandle(stderrW)
			return nil, err
		}
	}

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput = nulHandle
	si.StdOutput = nulHandle
	if stdin != nil {
		si.StdInput = windows.Handle(stdin.Fd())
		si.StdOutput = windows.Handle(stdout.Fd())
	}
	si.StdErr = stderrW

	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	err = windows.CreateProcess(nil, line, nil, nil, true, flags, block, cwd, &si, &pi)
	_ = windows.CloseHandle(nulHandle)
	_ = windows.CloseHandle(stderrW)
	if err != nil {
		_ = job.Close()
		_ = windows.CloseHandle(stderrR)
		return nil, err
	}

	if err := job.AssignProcess(pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = job.Close()
		_ = windows.CloseHandle(stderrR)
		return nil, err
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = job.Close()
		_ = windows.CloseHandle(stderrR)
		return nil, err
	}
	_ = windows.CloseHandle(pi.Thread)

	c := &winExecChild{
		process:   pi.Process,
		job:       job,
		pid:       int(pi.ProcessId),
		startedNS: time.Now().UnixNano(),
		stderrR:   os.NewFile(uintptr(stderrR), "exec-stderr"),
		exited:    make(chan struct{}),
		exitCode:  -1,
	}
	go c.watch()
	return c, nil
}

func (c *winExecChild) watch() {
	if _, err := windows.WaitForSingleObject(c.process, windows.INFINITE); err == nil {
		var code uint32
		if windows.GetExitCodeProcess(c.process, &code) == nil {
			c.exitCode = int64(code)
		}
	}
	// Terminate and close the kill-on-close Job Object before signaling exited
	// so descendant tools/MCP servers holding inherited stdio pipes exit too.
	_ = c.job.Terminate(1)
	_ = c.job.Close()
	close(c.exited)
}

func (c *winExecChild) PID() int         { return c.pid }
func (c *winExecChild) StartedNS() int64 { return c.startedNS }

func (c *winExecChild) ReadOutput(b []byte) (int, error) {
	n, err := c.stderrR.Read(b)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) {
		err = os.ErrClosed
	}
	return n, err
}

func (c *winExecChild) WriteInput([]byte) (int, error)              { return 0, errExecUnsupported }
func (c *winExecChild) Resize(uint16, uint16, uint16, uint16) error { return errExecUnsupported }
func (c *winExecChild) Idle() bool                                  { return false }
func (c *winExecChild) EndOutput(time.Duration)                     {}

func (c *winExecChild) closeProcessHandle() {
	c.procMu.Lock()
	if !c.procClosed {
		c.procClosed = true
		_ = windows.CloseHandle(c.process)
	}
	c.procMu.Unlock()
}

func (c *winExecChild) Signal(int) error {
	c.procMu.Lock()
	defer c.procMu.Unlock()
	if c.procClosed {
		return nil
	}
	select {
	case <-c.exited:
		return nil
	default:
		if c.job != nil {
			if err := c.job.Terminate(1); err == nil {
				return nil
			}
		}
		return windows.TerminateProcess(c.process, 1)
	}
}

func (c *winExecChild) WaitExit() int64 {
	<-c.exited
	c.closeProcessHandle()
	return c.exitCode
}

func (c *winExecChild) SweepAndClose(time.Duration, string) error {
	select {
	case <-c.exited:
	default:
		_ = c.Signal(0)
		<-c.exited
	}
	_ = c.job.Close()
	_ = c.stderrR.Close()
	c.closeProcessHandle()
	return nil
}
