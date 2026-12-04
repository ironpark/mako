//go:build windows

package shim

import (
	"errors"
	"os"
	"sync"
	"time"
	"unsafe"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/shimwire"
	"golang.org/x/sys/windows"
)

type winPTYChild struct {
	console   windows.Handle
	process   windows.Handle
	job       *procscope.Job
	pid       int
	startedNS int64
	in        *os.File
	out       *os.File

	consoleMu     sync.Mutex
	consoleClosed bool
	procMu        sync.Mutex
	procClosed    bool

	drainNow  chan struct{}
	drainOnce sync.Once
	exited    chan struct{}
	exitCode  int64
}

func startPTYChild(cfg shimwire.BootConfig) (p childProcess, err error) {
	cols, rows := cfg.Cols, cfg.Rows
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}

	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		return nil, err
	}
	defer windows.CloseHandle(inRead)
	defer windows.CloseHandle(outWrite)

	in, out := os.NewFile(uintptr(inWrite), "console-in"), os.NewFile(uintptr(outRead), "console-out")
	defer func() {
		if err != nil {
			_ = in.Close()
			_ = out.Close()
		}
	}()

	var console windows.Handle
	if err := windows.CreatePseudoConsole(winCoord(cols, rows), inRead, outWrite, 0, &console); err != nil {
		return nil, err
	}
	closeConsole := sync.OnceFunc(func() { windows.ClosePseudoConsole(console) })
	defer func() {
		if err != nil {
			closeConsole()
		}
	}()

	job, err := procscope.NewJob()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = job.Close()
		}
	}()

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, err
	}
	defer attrs.Delete()
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&console)), unsafe.Sizeof(console)); err != nil {
		return nil, err
	}

	si := &windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(*si))
	si.Flags = windows.STARTF_USESTDHANDLES

	line, err := windows.UTF16PtrFromString(procscope.FormatWindowsCommandLine(cfg.Argv, os.Getenv("ComSpec")))
	if err != nil {
		return nil, err
	}
	block, err := procscope.BuildWindowsEnvBlock(buildChildEnv(cfg))
	if err != nil {
		return nil, err
	}
	var cwd *uint16
	if cfg.Dir != "" {
		if cwd, err = windows.UTF16PtrFromString(cfg.Dir); err != nil {
			return nil, err
		}
	}

	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(nil, line, nil, nil, false, flags, block, cwd, &si.StartupInfo, &pi); err != nil {
		return nil, err
	}

	if err := job.AssignProcess(pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		return nil, err
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		return nil, err
	}
	_ = windows.CloseHandle(pi.Thread)

	wp := &winPTYChild{
		console:   console,
		process:   pi.Process,
		job:       job,
		pid:       int(pi.ProcessId),
		startedNS: time.Now().UnixNano(),
		in:        in,
		out:       out,
		drainNow:  make(chan struct{}),
		exited:    make(chan struct{}),
		exitCode:  -1,
	}
	go wp.watch()
	return wp, nil
}

func (p *winPTYChild) watch() {
	if _, err := windows.WaitForSingleObject(p.process, windows.INFINITE); err == nil {
		var code uint32
		if windows.GetExitCodeProcess(p.process, &code) == nil {
			p.exitCode = int64(code)
		}
	}
	close(p.exited)

	// Drain the ConPTY output pipe for up to 1s before tearing down the
	// pseudoconsole and job so trailing output is not lost.
	select {
	case <-p.drainNow:
	case <-time.After(time.Second):
	}
	p.closeConsoleLocked()
	_ = p.job.Terminate(1)
	_ = p.job.Close()
}

func (p *winPTYChild) closeConsoleLocked() {
	p.consoleMu.Lock()
	if !p.consoleClosed {
		p.consoleClosed = true
		windows.ClosePseudoConsole(p.console)
	}
	p.consoleMu.Unlock()
}

func (p *winPTYChild) closeProcessHandle() {
	p.procMu.Lock()
	if !p.procClosed {
		p.procClosed = true
		_ = windows.CloseHandle(p.process)
	}
	p.procMu.Unlock()
}

func winCoord(cols, rows uint16) windows.Coord {
	return windows.Coord{X: int16(min(cols, 0x7fff)), Y: int16(min(rows, 0x7fff))}
}

func (p *winPTYChild) PID() int         { return p.pid }
func (p *winPTYChild) StartedNS() int64 { return p.startedNS }

func (p *winPTYChild) ReadOutput(b []byte) (int, error) {
	n, err := p.out.Read(b)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) {
		err = os.ErrClosed
	}
	return n, err
}

func (p *winPTYChild) WriteInput(b []byte) (int, error) { return p.in.Write(b) }
func (p *winPTYChild) EndOutput(time.Duration)          {}

func (p *winPTYChild) Resize(cols, rows, _, _ uint16) error {
	p.consoleMu.Lock()
	defer p.consoleMu.Unlock()
	if p.consoleClosed {
		return os.ErrClosed
	}
	return windows.ResizePseudoConsole(p.console, winCoord(cols, rows))
}

func (p *winPTYChild) Signal(int) error {
	p.procMu.Lock()
	defer p.procMu.Unlock()
	if p.procClosed {
		return nil
	}
	select {
	case <-p.exited:
		return nil
	default:
		return windows.TerminateProcess(p.process, 1)
	}
}

func (p *winPTYChild) Idle() bool { return false }

func (p *winPTYChild) WaitExit() int64 {
	<-p.exited
	p.closeProcessHandle()
	return p.exitCode
}

func (p *winPTYChild) SweepAndClose(grace time.Duration, _ string) error {
	select {
	case <-p.exited:
	default:
		_ = p.Signal(0)
		_ = p.job.Terminate(1)
		<-p.exited
	}
	p.drainOnce.Do(func() { close(p.drainNow) })
	p.closeConsoleLocked()
	_ = p.job.Close()
	_ = p.in.Close()
	_ = p.out.Close()
	p.closeProcessHandle()
	return nil
}
