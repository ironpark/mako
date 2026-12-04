//go:build unix

package core

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/corewire"
	"golang.org/x/sys/unix"
)

type unixPTYChild struct {
	cmd       *exec.Cmd
	tty       *os.File
	pid       int
	startedNS int64

	waitOnce sync.Once
	waitDone chan struct{}
	exitCode int64
}

func startPTYChild(cfg corewire.BootConfig) (childProcess, error) {
	cols, rows := cfg.Cols, cfg.Rows
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}

	cmd := exec.Command(cfg.Argv[0], cfg.Argv[1:]...)
	cmd.Dir = cfg.Dir
	cmd.Env = buildChildEnv(cfg)

	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, err
	}

	p := &unixPTYChild{
		cmd:       cmd,
		tty:       pollable(tty),
		pid:       cmd.Process.Pid,
		startedNS: time.Now().UnixNano(),
		waitDone:  make(chan struct{}),
		exitCode:  -1,
	}
	go p.runWait()
	return p, nil
}

func pollable(f *os.File) *os.File {
	fd, err := unix.Dup(int(f.Fd()))
	if err != nil {
		return f
	}
	unix.CloseOnExec(fd)
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return f
	}
	g := os.NewFile(uintptr(fd), f.Name())
	_ = f.Close()
	return g
}

func (p *unixPTYChild) runWait() {
	p.waitOnce.Do(func() {
		err := p.cmd.Wait()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			p.exitCode = 0
		case errors.As(err, &exitErr):
			p.exitCode = int64(exitErr.ExitCode())
		default:
			p.exitCode = -1
		}
		close(p.waitDone)
	})
}

func (p *unixPTYChild) PID() int                         { return p.pid }
func (p *unixPTYChild) StartedNS() int64                 { return p.startedNS }
func (p *unixPTYChild) ReadOutput(b []byte) (int, error) { return p.tty.Read(b) }
func (p *unixPTYChild) WriteInput(b []byte) (int, error) { return p.tty.Write(b) }

func (p *unixPTYChild) EndOutput(grace time.Duration) {
	if grace <= 0 {
		grace = time.Millisecond
	}
	_ = p.tty.SetReadDeadline(time.Now().Add(grace))
}

func (p *unixPTYChild) Resize(cols, rows, cellW, cellH uint16) error {
	raw, err := p.tty.SyscallConn()
	if err != nil {
		return err
	}
	ws := &unix.Winsize{Col: cols, Row: rows, Xpixel: cols * cellW, Ypixel: rows * cellH}
	if cerr := raw.Control(func(fd uintptr) {
		err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	}); cerr != nil {
		return cerr
	}
	return err
}

func (p *unixPTYChild) Signal(sig int) error {
	if sig <= 0 {
		return errors.New("core: invalid signal")
	}
	return unix.Kill(p.pid, syscall.Signal(sig))
}

func (p *unixPTYChild) Idle() bool {
	raw, err := p.tty.SyscallConn()
	if err != nil {
		return false
	}
	pgrp := -1
	_ = raw.Control(func(fd uintptr) {
		if v, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil {
			pgrp = v
		}
	})
	return pgrp == p.pid
}

func (p *unixPTYChild) WaitExit() int64 {
	<-p.waitDone
	return p.exitCode
}

func (p *unixPTYChild) SweepAndClose(grace time.Duration, scope string) error {
	if grace <= 0 {
		grace = 2 * time.Second
	}

	select {
	case <-p.waitDone:
	default:
		_ = unix.Kill(-p.pid, unix.SIGHUP)
		_ = unix.Kill(p.pid, unix.SIGHUP)
		select {
		case <-p.waitDone:
		case <-time.After(min(grace/3, 300*time.Millisecond)):
			_ = unix.Kill(-p.pid, unix.SIGTERM)
			_ = unix.Kill(p.pid, unix.SIGTERM)
			select {
			case <-p.waitDone:
			case <-time.After(min(grace/3, 400*time.Millisecond)):
				_ = unix.Kill(-p.pid, unix.SIGKILL)
				_ = unix.Kill(p.pid, unix.SIGKILL)
				<-p.waitDone
			}
		}
	}

	sweepErr := procscope.SweepSync(scope, p.pid, grace)
	_ = p.tty.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	_ = p.tty.Close()
	return sweepErr
}
