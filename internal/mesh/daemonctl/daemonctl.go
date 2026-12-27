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
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonlock"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	SelfExe string   // caller executable path to check beside before os.Executable()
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
	Dir          string // configuration directory (default: config.Dir())
	Addr         string // daemon socket path (default: config.SocketPath(Dir))
	Force        bool   // escalate to forceful kill if graceful shutdown does not finish
	KillSessions bool   // close all running local sessions instead of detaching them
	IfIdle       bool   // stop only when no active sessions or connected clients exist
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
// for the current MAKO_HOME (or is empty). It performs pure path computation
// without creating any directories.
func IsDefaultSocket(addr string) bool {
	if addr == "" {
		return true
	}
	sock, err := config.SocketPathFor("")
	if err != nil || sock == "" {
		return false
	}
	return filepath.Clean(addr) == filepath.Clean(sock)
}

// LockStatus reports whether another process currently holds makod.lock in dir
// (defaulting to config.Dir() when empty) and, when readable, its PID. It never
// creates files or directories.
func LockStatus(dir string) (held bool, pid int) {
	if p, ok := daemonlock.LockPID(dir); ok {
		return true, p
	}
	if daemonlock.DirLockHeld(dir) {
		return true, 0
	}
	return false, 0
}

// Inspect checks whether the local daemon is running, reads its PID from
// makod.lock, and dials its socket to retrieve node metadata.
func Inspect(ctx context.Context, dir, addr string) (Status, error) {
	d, err := ResolveDir(dir)
	if err != nil {
		return Status{}, err
	}
	if addr == "" {
		if addr, err = config.SocketPathFor(d); err != nil {
			return Status{}, err
		}
	}
	st := Status{
		Dir:     d,
		Addr:    addr,
		LogPath: filepath.Join(d, LogFileName),
	}
	if held, pid := LockStatus(d); held {
		st.LockHeld = true
		st.PID = pid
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

	self := opts.SelfExe
	if self == "" {
		self, _ = os.Executable()
	}
	if self != "" {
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
		return "", nil, errors.New("could not find makod executable beside this app, in ~/.mako/bin, on PATH, or in ~/Applications/Mako.app or /Applications/Mako.app")
	}
	return "", nil, errors.New("could not find makod executable beside this app, in ~/.mako/bin, or on PATH")
}

// CleanEnv strips GUI viewer/session-only variables (and any Mako per-session
// or sandbox SSH_AUTH_SOCK proxy socket) that must not leak into a long-lived
// background daemon.
func CleanEnv(environ []string) []string {
	return CleanEnvForDir(environ, "")
}

// CleanEnvForDir sanitizes environ for a background daemon rooted at dir.
// If SSH_AUTH_SOCK points to a Mako SSH-agent proxy socket, it resolves it back
// to any real non-Mako upstream recorded in dir's core metadata or strips it.
func CleanEnvForDir(environ []string, dir string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(k, "GGUI_") {
			continue
		}
		if ok && (k == "SSH_AUTH_SOCK" || (runtime.GOOS == "windows" && strings.EqualFold(k, "SSH_AUTH_SOCK"))) {
			if makoenv.IsMakoSSHAgentSocket(v, dir) {
				if resolved := corewire.ResolveHostSSHAuthSock(v, dir); resolved != "" {
					out = append(out, k+"="+resolved)
				}
				continue
			}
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
		env = CleanEnvForDir(os.Environ(), dir)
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

// StopResult reports daemon shutdown and any sessions closed by the daemon or
// by direct core cleanup. ClosedSessions can be positive even if the daemon
// was already down. When IfIdle refused shutdown because sessions or client
// streams are active, Busy is true and Stopped is false.
type StopResult struct {
	Stopped        bool `json:"stopped"`
	Busy           bool `json:"busy,omitempty"`
	ActiveSessions int  `json:"active_sessions,omitempty"`
	ActiveClients  int  `json:"active_clients,omitempty"`
	ClosedSessions int  `json:"closed_sessions"`
}

// Stop stops the local daemon. Its boolean reports whether a daemon was stopped.
func Stop(ctx context.Context, opts StopOptions) (bool, error) {
	res, err := StopWithResult(ctx, opts)
	return res.Stopped, err
}

const shutdownGrace = 5 * time.Second

// StopWithResult requests shutdown over the daemon socket when supported.
// For a missing or older daemon, or a failed RPC, it falls back to the lock
// owner's PID and, if requested, closes surviving cores under the home lock.
func StopWithResult(ctx context.Context, opts StopOptions) (StopResult, error) {
	var res StopResult
	dir, err := ResolveDir(opts.Dir)
	if err != nil {
		return res, err
	}
	addr := opts.Addr
	if addr == "" {
		if addr, err = config.SocketPathFor(dir); err != nil {
			return res, err
		}
	}

	pid, _ := daemonlock.LockPID(dir)

	dialCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	c, dialErr := client.Dial(dialCtx, addr)
	cancel()
	var acknowledged bool
	var rpcErr error
	if dialErr == nil {
		rev := c.Node().GetRevision()
		if opts.IfIdle && rev < protocol.RevisionIdleShutdown {
			rpcErr = fmt.Errorf("running daemon (revision %d) is too old to support --if-idle (requires revision %d)", rev, protocol.RevisionIdleShutdown)
		} else if rev >= protocol.RevisionSessionCore {
			rpcCtx, cancel := context.WithTimeout(ctx, shutdownGrace)
			reply, err := c.ShutdownDaemonWithOptions(rpcCtx, &protocol.ShutdownDaemon{
				KillSessions: opts.KillSessions,
				IfIdle:       opts.IfIdle,
			})
			cancel()
			rpcErr = err
			acknowledged = err == nil
			res.ClosedSessions = int(reply.GetClosedSessions())
			if acknowledged && reply.GetBusy() {
				res.Busy = true
				res.ActiveSessions = int(reply.GetActiveSessions())
				res.ActiveClients = int(reply.GetActiveClients())
				_ = c.Close()
				return res, nil
			}
		}
		_ = c.Close()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if opts.IfIdle && !acknowledged {
		if dialErr == nil || pid != 0 || daemonlock.DirLockHeld(dir) {
			if rpcErr != nil {
				return res, rpcErr
			}
			return res, errors.New("cannot verify daemon idle state while daemon socket is unreachable")
		}
		return res, nil
	}

	// Only signal the PID observed before dialing. A replacement daemon may
	// already have acquired the lock while the old daemon was shutting down.
	if !acknowledged {
		if err := signalLockOwner(dir, pid, false); err != nil {
			return res, errors.Join(rpcErr, err)
		}
		if pid == 0 && dialErr == nil && socketListening(ctx, addr) {
			return res, errors.Join(rpcErr, errors.New("daemon socket is active but no daemon PID is available"))
		}
	}

	if pid != 0 || dialErr == nil {
		forced, err := waitForDaemonExit(ctx, dir, addr, pid, opts.Force)
		if err != nil {
			return res, fmt.Errorf("waiting for daemon to stop: %w", err)
		}
		res.Stopped = true
		if acknowledged && !forced {
			return res, nil
		}
	}
	if opts.KillSessions {
		closed, err := closeSurvivingSessions(ctx, dir)
		res.ClosedSessions += closed
		return res, err
	}
	return res, nil
}

func closeSurvivingSessions(ctx context.Context, dir string) (int, error) {
	lock, err := daemonlock.LockDir(dir)
	if err != nil {
		return 0, fmt.Errorf("lock daemon home for session cleanup: %w", err)
	}
	defer lock.Release()
	runDir, err := config.RunDir(dir)
	if err != nil {
		return 0, err
	}
	closed, err := corewire.CloseAllInDir(ctx, runDir, 2*time.Second)
	if err != nil {
		return closed, fmt.Errorf("close surviving sessions: %w", err)
	}
	return closed, ctx.Err()
}

func signalLockOwner(dir string, pid int, force bool) error {
	owner, ok := daemonlock.LockPID(dir)
	if !ok {
		if daemonlock.DirLockHeld(dir) {
			return errors.New("makod.lock is held, but does not contain a readable PID")
		}
		return nil
	}
	if owner != pid {
		return fmt.Errorf("daemon lock owner changed to pid %d during shutdown", owner)
	}
	if pid == os.Getpid() {
		return errors.New("refusing to stop the current process")
	}
	if err := terminatePID(pid, force); err != nil {
		return fmt.Errorf("signal daemon pid %d: %w", pid, err)
	}
	return nil
}

// waitForDaemonExit reports whether it escalated to a forceful kill.
func waitForDaemonExit(ctx context.Context, dir, addr string, pid int, force bool) (bool, error) {
	var escalate <-chan time.Time
	if force {
		timer := time.NewTimer(shutdownGrace)
		defer timer.Stop()
		escalate = timer.C
	}
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	var forced bool
	for {
		if !daemonlock.DirLockHeld(dir) && !socketListening(ctx, addr) {
			return forced, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return forced, ctx.Err()
		case <-escalate:
			if err := ctx.Err(); err != nil {
				return forced, err
			}
			if pid == 0 {
				return forced, errors.New("no daemon PID is available to force-kill")
			}
			if err := signalLockOwner(dir, pid, true); err != nil {
				return forced, err
			}
			forced = true
		case <-tick.C:
			// A new daemon can win the lock before we observe it free.
			if owner, ok := daemonlock.LockPID(dir); pid != 0 && ok && owner != pid {
				return forced, nil
			}
		}
	}
}

func socketListening(ctx context.Context, addr string) bool {
	d := net.Dialer{Timeout: 200 * time.Millisecond}
	conn, err := d.DialContext(ctx, "unix", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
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
	return tailLines(raw, maxLines), nil
}

// tailLines splits up to the last maxLines lines from raw (normalizing \r\n
// and trimming one trailing newline) without converting discarded prefix bytes
// into strings or retaining the backing slice in memory.
func tailLines(raw []byte, maxLines int) []string {
	if maxLines <= 0 {
		return nil
	}
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
	}
	if len(raw) == 0 {
		return nil
	}
	tail := raw
	seen := 1
	for i := len(raw) - 1; i >= 0; i-- {
		if raw[i] == '\n' {
			if seen == maxLines {
				tail = raw[i+1:]
				break
			}
			seen++
		}
	}
	lines := make([]string, 0, seen)
	for {
		idx := bytes.IndexByte(tail, '\n')
		if idx < 0 {
			lines = append(lines, string(tail))
			break
		}
		line := tail[:idx]
		line = bytes.TrimSuffix(line, []byte{'\r'})
		lines = append(lines, string(line))
		tail = tail[idx+1:]
	}
	return lines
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
