package gui

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/mesh/daemonctl"
)

type daemonStopper func(context.Context, daemonctl.StopOptions) error

var (
	detachedMu            sync.RWMutex
	detachedDaemonSpawner func(ctx context.Context, addr string) error
	detachedDaemonStopper daemonStopper

	errTestDetachedDaemonSpawnBlocked = errors.New("gui: detached daemon spawn blocked in tests without SetDetachedDaemonSpawner")
	errTestDetachedDaemonStopBlocked  = errors.New("gui: detached daemon stop blocked in tests without SetDetachedDaemonStopper")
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
func SetDetachedDaemonStopper(fn daemonStopper) daemonStopper {
	detachedMu.Lock()
	prev := detachedDaemonStopper
	detachedDaemonStopper = fn
	detachedMu.Unlock()
	return prev
}

func getDetachedDaemonStopper() daemonStopper {
	detachedMu.RLock()
	defer detachedMu.RUnlock()
	return detachedDaemonStopper
}

func startDetachedDaemonWith(ctx context.Context, addr string, spawner func(ctx context.Context, addr string) error) error {
	if spawner != nil {
		return spawner(ctx, addr)
	}
	if testing.Testing() {
		return errTestDetachedDaemonSpawnBlocked
	}
	_, err := daemonctl.Start(ctx, daemonctl.StartOptions{Addr: addr})
	return err
}

func stopDetachedDaemon(ctx context.Context, addr string, killSessions bool) error {
	return stopDetachedDaemonWith(ctx, addr, killSessions, getDetachedDaemonStopper())
}

func stopDetachedDaemonWith(ctx context.Context, addr string, killSessions bool, stopper daemonStopper) error {
	opts := daemonctl.StopOptions{Addr: addr, KillSessions: killSessions}
	if stopper != nil {
		return stopper(ctx, opts)
	}
	if testing.Testing() {
		return errTestDetachedDaemonStopBlocked
	}
	_, err := daemonctl.Stop(ctx, opts)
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

// SpawnDetachedDaemon starts a standalone makod background process in its own
// OS session/process group so shutting down mako-gui never interrupts or
// terminates running agent sessions.
func SpawnDetachedDaemon(ctx context.Context, selfExe, addr string) error {
	_, err := spawnDetachedDaemonProcess(ctx, selfExe, addr)
	return err
}

// spawnDetachedDaemonProcess returns the pid of the daemon it started, or 0
// when one was already serving addr, or starting, and none was started.
func spawnDetachedDaemonProcess(ctx context.Context, selfExe, addr string) (int, error) {
	prog, args := daemonCommand(selfExe)
	if prog == "" {
		if runtime.GOOS == "darwin" {
			return 0, errors.New("makod executable not found beside mako-gui, in ~/.mako/bin, on PATH, or in ~/Applications/Mako.app or /Applications/Mako.app")
		}
		return 0, errors.New("makod executable not found beside mako-gui, in ~/.mako/bin, or on PATH")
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

// daemonCommand locates the standalone makod binary to launch by delegating to
// daemonctl.FindExecutable so GUI and CLI share one discovery implementation.
func daemonCommand(selfExe string) (string, []string) {
	prog, args, err := daemonctl.FindExecutable(daemonctl.StartOptions{SelfExe: selfExe})
	if err != nil {
		return "", nil
	}
	return prog, args
}

// cleanDaemonEnv strips GUI viewer/session-only variables that must not leak
// into a long-lived background daemon.
func cleanDaemonEnv(environ []string) []string {
	return daemonctl.CleanEnv(environ)
}
