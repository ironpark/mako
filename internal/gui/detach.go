package gui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/ironpark/mako/internal/daemonctl"
	"github.com/ironpark/mako/internal/safeexec"
)

// DaemonSubcommand is passed as argv[1] to mako-gui to run a standalone
// background daemon process when auto mode starts one on demand.
const DaemonSubcommand = "daemon"

var (
	detachedMu            sync.RWMutex
	detachedDaemonSpawner func(ctx context.Context, addr string) error
	detachedDaemonStopper func(ctx context.Context, addr string) error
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

// SetDetachedDaemonStopper sets the terminator used when stopping a local
// detached/external daemon from Settings, returning the previous stopper so
// tests can restore it.
func SetDetachedDaemonStopper(fn func(ctx context.Context, addr string) error) func(ctx context.Context, addr string) error {
	detachedMu.Lock()
	prev := detachedDaemonStopper
	detachedDaemonStopper = fn
	detachedMu.Unlock()
	return prev
}

func stopDetachedDaemon(ctx context.Context, addr string) error {
	detachedMu.RLock()
	fn := detachedDaemonStopper
	detachedMu.RUnlock()
	if fn != nil {
		return fn(ctx, addr)
	}
	_, err := daemonctl.Stop(ctx, daemonctl.StopOptions{Addr: addr})
	return err
}

// isDefaultDaemonSocket reports whether addr is the default local daemon socket
// for the current MAKO_HOME, rather than a custom -daemon / Prefs.Daemon path.
func isDefaultDaemonSocket(addr string) bool {
	if addr == "" {
		return false
	}
	return daemonctl.IsDefaultSocket(addr)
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
	prog, args := daemonCommand(selfExe)
	if prog == "" {
		return 0, errors.New("no daemon executable available")
	}
	res, err := daemonctl.Start(ctx, daemonctl.StartOptions{
		Addr:   addr,
		Binary: prog,
		Args:   args,
	})
	if err != nil {
		return 0, err
	}
	return res.PID, nil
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
	return daemonctl.CleanEnv(environ)
}
