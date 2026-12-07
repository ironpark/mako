package session

import (
	"errors"
	"os"
	"sync"
	"time"
	"unsafe"

	"github.com/ironpark/mako/internal/agent/procscope"
	"golang.org/x/sys/windows"
)

// directProc is the agent's process on a pseudoconsole: reading it reads the
// console's output, as a terminal's, and writing it types.
//
// A pseudoconsole's output does not end when its process does, so a
// watcher closes the console once the process exits, which ends the
// output after the last of it.
//
// The process runs in a kill-on-close job object, which the watcher closes
// once the process exits: what the program started and left behind ends
// with it, as a sweep of its terminal's session ends it on Unix, and with
// the daemon should the daemon end first.
type directProc struct {
	// mu guards the console's and the process's handles, each zero once
	// closed, so that no kill or resize uses a handle closed, or one that
	// a later handle reuses.
	mu      sync.Mutex
	console windows.Handle
	process windows.Handle

	job *procscope.Job // nil when the process could not be put in one
	id  int
	in  *os.File // the console's input, written
	out *os.File // the console's output, read

	exited   chan struct{}
	exitCode int64
}

// startProc starts argv in dir with env, on a pseudoconsole cols by rows.
func startProc(argv []string, dir string, env []string, cols, rows uint16) (_ proc, err error) {
	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		windows.CloseHandle(inRead)
		windows.CloseHandle(inWrite)
		return nil, err
	}
	// The console holds its ends of the pipes from here, and the process
	// started on it; this one keeps only its own.
	defer windows.CloseHandle(inRead)
	defer windows.CloseHandle(outWrite)
	in, out := os.NewFile(uintptr(inWrite), "console-in"), os.NewFile(uintptr(outRead), "console-out")
	defer func() {
		if err != nil {
			in.Close()
			out.Close()
		}
	}()

	var console windows.Handle
	if err := windows.CreatePseudoConsole(coord(cols, rows), inRead, outWrite, 0, &console); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			windows.ClosePseudoConsole(console)
		}
	}()

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, err
	}
	defer attrs.Delete()
	// The attribute's value is the console's handle itself.
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, *(*unsafe.Pointer)(unsafe.Pointer(&console)), unsafe.Sizeof(console)); err != nil {
		return nil, err
	}
	si := &windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(*si))
	// No standard handles of this process's, so the program's are the
	// console's.
	si.Flags = windows.STARTF_USESTDHANDLES

	line, err := windows.UTF16PtrFromString(commandLine(argv, os.Getenv("ComSpec")))
	if err != nil {
		return nil, err
	}
	block, err := envBlock(env)
	if err != nil {
		return nil, err
	}
	var cwd *uint16
	if dir != "" {
		if cwd, err = windows.UTF16PtrFromString(dir); err != nil {
			return nil, err
		}
	}
	var pi windows.ProcessInformation
	// Suspended until it is in its job, so that nothing it starts escapes
	// the job.
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	if err := windows.CreateProcess(nil, line, nil, nil, false, flags, block, cwd, &si.StartupInfo, &pi); err != nil {
		return nil, err
	}
	job := jobFor(pi.Process)
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		windows.CloseHandle(pi.Thread)
		windows.CloseHandle(pi.Process)
		if job != nil {
			_ = job.Close()
		}
		return nil, err
	}
	windows.CloseHandle(pi.Thread)

	dp := &directProc{
		console: console, process: pi.Process, job: job, id: int(pi.ProcessId),
		in: in, out: out, exited: make(chan struct{}),
	}
	go dp.watch(pi.Process)
	return dp, nil
}

// jobFor puts process in a new kill-on-close job, and returns it; nil when
// it cannot, as where the system cannot nest jobs and the daemon runs in
// one of its own: the process then runs as it would without one.
func jobFor(process windows.Handle) *procscope.Job {
	job, err := procscope.NewJob()
	if err != nil {
		return nil
	}
	if err := job.AssignProcess(process); err != nil {
		_ = job.Close()
		return nil
	}
	return job
}

// watch waits for the process, whose handle it is given, to exit, keeps
// its code, closes the console, which ends its output, and closes its job,
// which ends what it left running.
func (p *directProc) watch(process windows.Handle) {
	p.exitCode = -1
	if _, err := windows.WaitForSingleObject(process, windows.INFINITE); err == nil {
		var code uint32
		if windows.GetExitCodeProcess(process, &code) == nil {
			p.exitCode = int64(code)
		}
	}
	close(p.exited)
	p.closeConsole()
	p.closeJob()
}

// closeConsole closes the console, once. ClosePseudoConsole may wait for
// the console's last output to be read, so it is called off the lock, which
// a kill or a resize then never waits on.
func (p *directProc) closeConsole() {
	p.mu.Lock()
	console := p.console
	p.console = 0
	p.mu.Unlock()
	if console != 0 {
		windows.ClosePseudoConsole(console)
	}
}

// closeJob closes the process's job, ending every process still in it.
func (p *directProc) closeJob() {
	if p.job != nil {
		_ = p.job.Close()
	}
}

// coord is a size as a console takes it.
func coord(cols, rows uint16) windows.Coord {
	return windows.Coord{X: int16(min(cols, 0x7fff)), Y: int16(min(rows, 0x7fff))}
}

func (p *directProc) Read(b []byte) (int, error) {
	n, err := p.out.Read(b)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) {
		err = os.ErrClosed // the console closed
	}
	return n, err
}

func (p *directProc) Write(b []byte) (int, error) { return p.in.Write(b) }

// Close closes the console, the process's job and this process's ends of
// the console's pipes.
func (p *directProc) Close() error {
	p.closeConsole()
	p.closeJob()
	return errors.Join(p.in.Close(), p.out.Close())
}

func (p *directProc) detach() error { return p.Close() }

// sweepsInternally is false: the process does not outlive the daemon
// (Session.CanDetach). Its job, closed as it exits, does what a sweep of
// its terminal's session does on Unix.
func (p *directProc) sweepsInternally() bool { return false }
func (p *directProc) sendCheckpoint(uint64, uint16, uint16, uint16, uint16, string, []byte) error {
	return nil
}

// endOutput leaves the output to end as it does: the watcher closes the
// console once the process exits.
func (p *directProc) endOutput(time.Duration) {}

// resize sizes the console cols by rows; a console has no pixel size.
func (p *directProc) resize(cols, rows, _, _ uint16) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.console == 0 {
		return os.ErrClosed
	}
	return windows.ResizePseudoConsole(p.console, coord(cols, rows))
}

func (p *directProc) pid() int { return p.id }

// kill terminates the process, unless it has exited, when its handle may
// be closed already.
func (p *directProc) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.exited:
	default:
		if p.process != 0 {
			_ = windows.TerminateProcess(p.process, 1)
		}
	}
}

// wait is the process's exit code once it exits, -1 when it says none. It
// closes the process's handle, once.
func (p *directProc) wait() int64 {
	<-p.exited
	p.mu.Lock()
	if p.process != 0 {
		windows.CloseHandle(p.process)
		p.process = 0
	}
	p.mu.Unlock()
	return p.exitCode
}

// idle cannot tell a console's foreground program, so a session never
// counts as idle.
func (p *directProc) idle() bool { return false }

// commandLine is argv as Windows passes a command line.
func commandLine(argv []string, comspec string) string {
	return procscope.FormatWindowsCommandLine(argv, comspec)
}

// envBlock is env as CreateProcess takes it.
func envBlock(env []string) (*uint16, error) {
	return procscope.BuildWindowsEnvBlock(env)
}
