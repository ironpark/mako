package gui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/client"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/daemon"
	"github.com/ironpark/mako/internal/safeexec"
)

// DaemonSubcommand is passed as argv[1] to mako-gui to run a standalone
// background daemon process when auto mode starts one on demand.
const DaemonSubcommand = "daemon"

var (
	detachedMu            sync.RWMutex
	detachedDaemonSpawner func(ctx context.Context, addr string) error
)

// SetDetachedDaemonSpawner sets the launcher used in auto mode when no daemon
// is listening on the local configuration socket, returning the previous
// spawner so tests can restore it.
func SetDetachedDaemonSpawner(fn func(ctx context.Context, addr string) error) func(ctx context.Context, addr string) error {
	detachedMu.Lock()
	prev := detachedDaemonSpawner
	detachedDaemonSpawner = fn
	detachedMu.Unlock()
	return prev
}

func getDetachedDaemonSpawner() func(ctx context.Context, addr string) error {
	detachedMu.RLock()
	fn := detachedDaemonSpawner
	detachedMu.RUnlock()
	return fn
}

// isDefaultDaemonSocket reports whether addr is the default local daemon socket
// for the current MAKO_HOME, rather than a custom -daemon / Prefs.Daemon path.
func isDefaultDaemonSocket(addr string) bool {
	if addr == "" {
		return false
	}
	sock, err := config.SocketPath("")
	if err != nil || sock == "" {
		return false
	}
	return filepath.Clean(addr) == filepath.Clean(sock)
}

// SpawnDetachedDaemon starts a detached background daemon process in its own OS
// session/process group so shutting down mako-gui (via window close, Quit, or
// terminal SIGINT/SIGHUP) never interrupts or terminates running agent sessions.
func SpawnDetachedDaemon(ctx context.Context, selfExe, addr string) error {
	_, err := spawnDetachedDaemonProcess(ctx, selfExe, addr)
	return err
}

// spawnDetachedDaemonProcess returns the pid of the daemon it started, or 0
// when one was already serving addr, or starting, and none was started.
func spawnDetachedDaemonProcess(ctx context.Context, selfExe, addr string) (int, error) {
	tryDial := func() bool {
		dctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		c, err := client.Dial(dctx, addr)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	// awaitOther waits for the daemon that holds makod.lock to open its
	// socket: it holds the lock from before it reads the login shell's
	// environment, which can take seconds.
	awaitOther := func() error {
		tick := time.NewTicker(40 * time.Millisecond)
		defer tick.Stop()
		for {
			if tryDial() {
				return nil
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("another daemon holds makod.lock and has not opened its socket: %w", ctx.Err())
			case <-tick.C:
			}
		}
	}

	// A daemon already serving, or starting, is used: a second one would
	// only fail on makod.lock.
	if tryDial() {
		return 0, nil
	}
	dir, err := config.Dir()
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	if daemon.DirLockHeld(dir) {
		return 0, awaitOther()
	}
	prog, args := daemonCommand(selfExe)
	if prog == "" {
		return 0, errors.New("no daemon executable available")
	}

	logFile, err := os.OpenFile(filepath.Join(dir, "makod.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(prog, args...)
	cmd.Env = cleanDaemonEnv(os.Environ())
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detachProcess(cmd)

	if err := safeexec.Start(cmd); err != nil {
		_ = logFile.Close()
		return 0, fmt.Errorf("start background daemon: %w", err)
	}
	_ = logFile.Close()
	pid := cmd.Process.Pid

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		if tryDial() {
			return pid, nil
		}
		select {
		case err := <-waitCh:
			// Another daemon may have won makod.lock at the same moment:
			// it is the one to talk to, once its socket is open.
			if tryDial() {
				return 0, nil
			}
			if daemon.DirLockHeld(dir) {
				return 0, awaitOther()
			}
			if err != nil {
				return 0, fmt.Errorf("background daemon exited: %w", err)
			}
			return 0, errors.New("background daemon exited before opening its socket")
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-tick.C:
		}
	}
}

// daemonCommand selects the executable and arguments used to launch a detached
// daemon. Normally mako-gui runs itself with DaemonSubcommand so app bundles
// need no separate binary and always match the UI's protocol revision; when
// running inside `ggui dev` (GGUI_REMOTE != ""), an installed makod binary is
// preferred so hooks survive after the temporary dev binary is removed.
func daemonCommand(selfExe string) (string, []string) {
	if os.Getenv("GGUI_REMOTE") != "" {
		exeSuffix := ""
		if runtime.GOOS == "windows" {
			exeSuffix = ".exe"
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cand := filepath.Join(home, ".mako", "bin", "makod"+exeSuffix)
			if safeexec.CheckExecutable(cand) == nil {
				return cand, nil
			}
		}
		if lp, err := exec.LookPath("makod" + exeSuffix); err == nil {
			return lp, nil
		}
	}
	if selfExe == "" {
		return "", nil
	}
	return selfExe, []string{DaemonSubcommand}
}

// cleanDaemonEnv strips GUI viewer/session-only variables that must not leak
// into a long-lived background daemon.
func cleanDaemonEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		k, _, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(k, "GGUI_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}
