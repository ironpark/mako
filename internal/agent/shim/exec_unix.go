//go:build unix

package shim

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/shimwire"
	"golang.org/x/sys/unix"
)

type unixExecChild struct {
	cmd       *exec.Cmd
	stderrR   *os.File
	pid       int
	startedNS int64

	waitOnce sync.Once
	waitDone chan struct{}
	exitCode int64
}

func startExecChild(cfg shimwire.BootConfig) (childProcess, error) {
	return startPipedExecChild(cfg, nil, nil)
}

// startPipedExecChild shares the exec lifecycle with stdio. Nil pipe ends
// select the original exec-mode null stdin and stdout.
func startPipedExecChild(cfg shimwire.BootConfig, stdin, stdout *os.File) (childProcess, error) {
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(cfg.Argv[0], cfg.Argv[1:]...)
	cmd.Dir = cfg.Dir
	cmd.Env = buildChildEnv(cfg)
	if stdin != nil {
		cmd.Stdin = stdin
		cmd.Stdout = stdout
	}
	cmd.Stderr = stderrW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, err
	}
	_ = stderrW.Close()

	c := &unixExecChild{
		cmd:       cmd,
		stderrR:   stderrR,
		pid:       cmd.Process.Pid,
		startedNS: time.Now().UnixNano(),
		waitDone:  make(chan struct{}),
		exitCode:  -1,
	}
	go c.runWait()
	return c, nil
}

func (c *unixExecChild) runWait() {
	c.waitOnce.Do(func() {
		err := c.cmd.Wait()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			c.exitCode = 0
		case errors.As(err, &exitErr):
			c.exitCode = int64(exitErr.ExitCode())
		default:
			c.exitCode = -1
		}
		close(c.waitDone)
	})
}

func (c *unixExecChild) PID() int                         { return c.pid }
func (c *unixExecChild) StartedNS() int64                 { return c.startedNS }
func (c *unixExecChild) ReadOutput(b []byte) (int, error) { return c.stderrR.Read(b) }
func (c *unixExecChild) WriteInput([]byte) (int, error)   { return 0, errExecUnsupported }
func (c *unixExecChild) Resize(uint16, uint16, uint16, uint16) error {
	return errExecUnsupported
}
func (c *unixExecChild) Idle() bool { return false }

func (c *unixExecChild) EndOutput(grace time.Duration) {
	if grace <= 0 {
		grace = time.Millisecond
	}
	_ = c.stderrR.SetReadDeadline(time.Now().Add(grace))
}

func (c *unixExecChild) Signal(sig int) error {
	if sig <= 0 {
		return errors.New("shim: invalid signal")
	}
	return unix.Kill(c.pid, syscall.Signal(sig))
}

func (c *unixExecChild) WaitExit() int64 {
	<-c.waitDone
	return c.exitCode
}

func (c *unixExecChild) SweepAndClose(grace time.Duration, scope string) error {
	if grace <= 0 {
		grace = 2 * time.Second
	}
	select {
	case <-c.waitDone:
	default:
		_ = unix.Kill(-c.pid, unix.SIGTERM)
		_ = unix.Kill(c.pid, unix.SIGTERM)
		select {
		case <-c.waitDone:
		case <-time.After(min(grace/2, time.Second)):
			_ = unix.Kill(-c.pid, unix.SIGKILL)
			_ = unix.Kill(c.pid, unix.SIGKILL)
			<-c.waitDone
		}
	}
	sweepErr := procscope.SweepSync(scope, c.pid, grace)
	_ = c.stderrR.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	_ = c.stderrR.Close()
	return sweepErr
}
