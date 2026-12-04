// Package daemonctl manages the local background mako daemon process
// (starting, stopping, restarting, inspecting status, and reading makod.log)
// on behalf of both the CLI (cmd/mako) and the desktop app (internal/gui).
package daemonctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonlock"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
)

const (
	// LogFileName is the daemon log file kept in the configuration directory.
	LogFileName = "makod.log"

	// DefaultTailMaxBytes bounds how much of the end of makod.log TailLog reads.
	DefaultTailMaxBytes = 256 << 10
)

// Status describes the current state of the local daemon.
type Status struct {
	Running   bool   // socket reachable or lock held
	Reachable bool   // socket accepted a client connection
	LockHeld  bool   // another process holds makod.lock
	PID       int    // PID from makod.lock when LockHeld is true
	Addr      string // daemon socket path
	Dir       string // configuration directory
	LogPath   string // path to makod.log
	NodeID    string // local daemon node ID when Reachable
	NodeName  string // local daemon node name when Reachable
}

// StartOptions configures how Start launches a background daemon.
type StartOptions struct {
	Dir     string   // configuration directory (default: config.Dir())
	Addr    string   // daemon socket path (default: config.SocketPath(Dir))
	Binary  string   // explicit daemon executable (empty: discover makod / mako-gui)
	Args    []string // arguments for Binary (used only when Binary != "")
	Environ []string // environment override (nil: CleanEnv(os.Environ()))
}

// StartResult reports the outcome of Start or Restart.
type StartResult struct {
	PID            int    // spawned PID, or 0 if already running / another won the lock
	AlreadyRunning bool   // daemon was already reachable or starting
	Addr           string // socket address the daemon is serving
	LogPath        string // path to makod.log
}

// StopOptions configures how Stop terminates the local daemon.
type StopOptions struct {
	Dir   string // configuration directory (default: config.Dir())
	Addr  string // daemon socket path (default: config.SocketPath(Dir))
	Force bool   // escalate to forceful kill if graceful shutdown does not finish
}

// ResolveDir resolves dir, falling back to config.Dir().
func ResolveDir(dir string) (string, error) {
	if dir != "" {
		return filepath.Clean(dir), nil
	}
	return config.Dir()
}

// LogPath returns the path to makod.log inside dir (or config.Dir() when empty).
func LogPath(dir string) (string, error) {
	d, err := ResolveDir(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(d, LogFileName), nil
}

// IsDefaultSocket reports whether addr matches the default local daemon socket
// for the current MAKO_HOME (or is empty).
func IsDefaultSocket(addr string) bool {
	if addr == "" {
		return true
	}
	sock, err := config.SocketPath("")
	if err != nil || sock == "" {
		return false
	}
	return filepath.Clean(addr) == filepath.Clean(sock)
}

// Inspect checks whether the local daemon is running, reads its PID from
// makod.lock, and dials its socket to retrieve node metadata.
func Inspect(ctx context.Context, dir, addr string) (Status, error) {
	d, err := ResolveDir(dir)
	if err != nil {
		return Status{}, err
	}
	if addr == "" {
		if addr, err = config.SocketPath(d); err != nil {
			return Status{}, err
		}
	}
	st := Status{
		Dir:     d,
		Addr:    addr,
		LogPath: filepath.Join(d, LogFileName),
	}
	if pid, ok := daemonlock.LockPID(d); ok {
		st.LockHeld = true
		st.PID = pid
		st.Running = true
	} else if daemonlock.DirLockHeld(d) {
		st.LockHeld = true
		st.Running = true
	}

	dialCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if c, err := client.Dial(dialCtx, addr); err == nil {
		st.Reachable = true
		st.Running = true
		if node := c.Node(); node != nil {
			st.NodeID = node.GetId()
			st.NodeName = node.GetName()
		}
		_ = c.Close()
	}
	return st, nil
}

// MacOSAppBundleMakodPaths returns standard macOS .app bundle locations where
// makod may be installed when not on PATH or in ~/.mako/bin.
func MacOSAppBundleMakodPaths(home string) []string {
	var paths []string
	if home != "" {
		paths = append(paths,
			filepath.Join(home, "Applications", "Mako.app", "Contents", "MacOS", "makod"),
			filepath.Join(home, "Applications", "mako.app", "Contents", "MacOS", "makod"),
		)
	}
	paths = append(paths,
		"/Applications/Mako.app/Contents/MacOS/makod",
		"/Applications/mako.app/Contents/MacOS/makod",
	)
	return paths
}

// FindExecutable locates a standalone makod executable to launch. If
// opts.Binary is set, it is returned directly with opts.Args. Otherwise
// FindExecutable searches for makod beside the current binary (e.g.
// Contents/MacOS/makod or bin/makod), in ~/.mako/bin, on PATH, and on macOS
// inside installed Mako.app / mako.app bundles.
func FindExecutable(opts StartOptions) (string, []string, error) {
	if opts.Binary != "" {
		return opts.Binary, opts.Args, nil
	}
	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}
	makodName := "makod" + exeSuffix

	if self, err := os.Executable(); err == nil && self != "" {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
		cand := filepath.Join(filepath.Dir(self), makodName)
		if safeexec.CheckExecutable(cand) == nil {
			return cand, nil, nil
		}
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		cand := filepath.Join(home, ".mako", "bin", makodName)
		if safeexec.CheckExecutable(cand) == nil {
			return cand, nil, nil
		}
	}
	if lp, err := exec.LookPath(makodName); err == nil {
		return lp, nil, nil
	}
	if runtime.GOOS == "darwin" {
		for _, cand := range MacOSAppBundleMakodPaths(home) {
			if safeexec.CheckExecutable(cand) == nil {
				return cand, nil, nil
			}
		}
	}
	if runtime.GOOS == "darwin" {
		return "", nil, errors.New("could not find makod executable beside this app, in ~/.mako/bin, on PATH, or in ~/Applications/Mako.app or /Applications/Mako.app")
	}
	return "", nil, errors.New("could not find makod executable beside this app, in ~/.mako/bin, or on PATH")
}

// CleanEnv strips GUI viewer/session-only variables that must not leak into a
// long-lived background daemon.
func CleanEnv(environ []string) []string {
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

// Start launches a detached background daemon process in its own OS
// session/process group and waits until its socket accepts connections. If a
// daemon is already serving addr (or holds makod.lock while starting), Start
// waits for it and returns AlreadyRunning=true without spawning a duplicate.
func Start(ctx context.Context, opts StartOptions) (StartResult, error) {
	dir, err := ResolveDir(opts.Dir)
	if err != nil {
		return StartResult{}, err
	}
	addr := opts.Addr
	if addr == "" {
		if addr, err = config.SocketPath(dir); err != nil {
			return StartResult{}, err
		}
	}
	logPath := filepath.Join(dir, LogFileName)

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

	if tryDial() {
		return StartResult{AlreadyRunning: true, Addr: addr, LogPath: logPath}, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return StartResult{}, err
	}
	if daemonlock.DirLockHeld(dir) {
		if err := awaitOther(); err != nil {
			return StartResult{}, err
		}
		return StartResult{AlreadyRunning: true, Addr: addr, LogPath: logPath}, nil
	}

	prog, args, err := FindExecutable(opts)
	if err != nil {
		return StartResult{}, err
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return StartResult{}, err
	}
	cmd := exec.Command(prog, args...)
	env := opts.Environ
	if env == nil {
		env = CleanEnv(os.Environ())
	}
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detachProcess(cmd)

	if err := safeexec.Start(cmd); err != nil {
		_ = logFile.Close()
		return StartResult{}, fmt.Errorf("start background daemon: %w", err)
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
			return StartResult{PID: pid, Addr: addr, LogPath: logPath}, nil
		}
		select {
		case err := <-waitCh:
			if tryDial() {
				return StartResult{AlreadyRunning: true, Addr: addr, LogPath: logPath}, nil
			}
			if daemonlock.DirLockHeld(dir) {
				if aerr := awaitOther(); aerr != nil {
					return StartResult{}, aerr
				}
				return StartResult{AlreadyRunning: true, Addr: addr, LogPath: logPath}, nil
			}
			if err != nil {
				return StartResult{}, fmt.Errorf("background daemon exited: %w", err)
			}
			return StartResult{}, errors.New("background daemon exited before opening its socket")
		case <-ctx.Done():
			return StartResult{}, ctx.Err()
		case <-tick.C:
		}
	}
}

// Stop terminates the local daemon holding dir/makod.lock and waits until the
// lock is released. It returns (false, nil) when no daemon is running.
func Stop(ctx context.Context, opts StopOptions) (bool, error) {
	dir, err := ResolveDir(opts.Dir)
	if err != nil {
		return false, err
	}
	pid, ok := daemonlock.LockPID(dir)
	if !ok {
		if !daemonlock.DirLockHeld(dir) {
			return false, nil
		}
		return false, errors.New("makod.lock is held, but does not contain a readable PID")
	}
	if pid == os.Getpid() {
		return false, errors.New("refusing to stop the current process")
	}

	if err := terminatePID(pid, opts.Force); err != nil {
		return false, fmt.Errorf("signal daemon pid %d: %w", pid, err)
	}

	graceTimer := time.NewTimer(5 * time.Second)
	defer graceTimer.Stop()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()

	escalated := opts.Force
	for {
		if !daemonlock.DirLockHeld(dir) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("timed out waiting for daemon pid %d to stop: %w", pid, ctx.Err())
		case <-graceTimer.C:
			if opts.Force && !escalated {
				escalated = true
				_ = terminatePID(pid, true)
			}
		case <-tick.C:
		}
	}
}

// Restart stops any running local daemon and starts a fresh detached one.
func Restart(ctx context.Context, stopOpts StopOptions, startOpts StartOptions) (StartResult, error) {
	if _, err := Stop(ctx, stopOpts); err != nil {
		return StartResult{}, err
	}
	return Start(ctx, startOpts)
}

// TailLog returns up to the last maxLines lines from path (without trailing
// newlines). A missing file returns (nil, nil).
func TailLog(path string, maxLines int) ([]string, error) {
	if maxLines <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size == 0 {
		return nil, nil
	}
	start := max(size-DefaultTailMaxBytes, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	// If we started mid-file, discard the leading partial line.
	if start > 0 {
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		}
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil, nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

// FollowLog writes up to initialLines trailing lines of path to w and then
// streams newly appended bytes until ctx is cancelled.
func FollowLog(ctx context.Context, path string, initialLines int, w io.Writer) error {
	lines, err := TailLog(path, initialLines)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}

	var offset int64
	if info, err := os.Stat(path); err == nil {
		offset = info.Size()
	}

	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	buf := make([]byte, 16<<10)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			if info.Size() < offset {
				offset = 0 // log file was truncated or rotated
			}
			if info.Size() == offset {
				continue
			}
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			if _, err := f.Seek(offset, io.SeekStart); err == nil {
				for {
					n, rerr := f.Read(buf)
					if n > 0 {
						offset += int64(n)
						if _, werr := w.Write(buf[:n]); werr != nil {
							_ = f.Close()
							return werr
						}
					}
					if rerr != nil {
						break
					}
				}
			}
			_ = f.Close()
		}
	}
}
