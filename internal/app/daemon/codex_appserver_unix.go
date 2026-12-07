//go:build !windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/wire/corewire"
)

const maxUnixSocketPathLen = 96

type codexAppServerTransport struct {
	sockPath        string
	tempDir         string
	cleanupDir      func()
	listenArg       string
	remoteArg       string
	extraServerArgs []string
	extraTUIArgs    []string
	extraTUIEnv     map[string]string
}

func newCodexAppServerTransport(runDir, sandboxSockPath, sessionID string) (*codexAppServerTransport, error) {
	var (
		sockPath   string
		tempDir    string
		cleanupDir func()
	)
	if sandboxSockPath != "" {
		sockPath = sandboxSockPath
		dir := filepath.Dir(sockPath)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(dir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, fmt.Errorf("codex app-server: unsafe socket directory %s", dir)
		}
	} else {
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			return nil, err
		}
		var err error
		sockPath, cleanupDir, err = codexSocketPath(runDir, sessionID)
		if err != nil {
			return nil, err
		}
		if filepath.Dir(sockPath) != filepath.Clean(runDir) {
			tempDir = filepath.Dir(sockPath)
		}
	}
	_ = os.Remove(sockPath)
	uri := "unix://" + sockPath
	return &codexAppServerTransport{
		sockPath:   sockPath,
		tempDir:    tempDir,
		cleanupDir: cleanupDir,
		listenArg:  uri,
		remoteArg:  uri,
	}, nil
}

// codexSandboxSocketPath returns the Unix socket path for a sandboxed Codex
// session: inside tempDir (the session's own 0700 Temp folder) whenever it
// fits the Unix socket path limit, or inside a dedicated 0700 temp directory
// under /tmp (which cleanup removes) when tempDir is too long. It never
// places the socket inside Mako's run directory.
func codexSandboxSocketPath(tempDir string) (sockPath string, cleanup func(), err error) {
	if tempDir != "" {
		candidate := filepath.Join(tempDir, "codex.sock")
		if len(candidate) <= maxUnixSocketPathLen {
			return candidate, func() {}, nil
		}
	}
	dir, err := os.MkdirTemp("/tmp", "mako-cx-")
	if err != nil {
		return "", nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return filepath.Join(dir, "s.sock"), func() { _ = os.RemoveAll(dir) }, nil
}

// codexSocketPath returns the Unix socket path for an unsandboxed Codex
// app-server: inside runDir whenever it fits maxUnixSocketPathLen, or inside a
// dedicated 0700 private temp directory (removed by cleanup) when runDir is
// too long. It never binds directly in world-writable /tmp.
func codexSocketPath(runDir, sessionID string) (sockPath string, cleanup func(), err error) {
	candidate := filepath.Join(runDir, "codex-"+sessionID+".sock")
	// Unix domain socket paths are limited to 104 bytes on macOS and 108 on Linux.
	if len(candidate) <= maxUnixSocketPathLen {
		return candidate, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "mako-codex-*")
	if err != nil {
		return "", nil, err
	}
	if len(filepath.Join(dir, "s.sock")) > maxUnixSocketPathLen {
		_ = os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "mako-codex-*")
		if err != nil {
			return "", nil, err
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return filepath.Join(dir, "s.sock"), func() { _ = os.RemoveAll(dir) }, nil
}

func (t *codexAppServerTransport) waitReady(ctx context.Context, procDone <-chan struct{}, stderr io.Reader, tail *stderrTail) (*appserver.AppServerClient, string, error) {
	if stderr != nil {
		go func() {
			if tail != nil {
				_, _ = io.Copy(tail, stderr)
			} else {
				_, _ = io.Copy(io.Discard, stderr)
			}
		}()
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		if _, err := os.Stat(t.sockPath); err == nil {
			dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			client, err := appserver.DialAppServerUnix(dialCtx, t.sockPath)
			cancel()
			if err == nil {
				return client, t.remoteArg, nil
			}
			lastErr = err
		}
		select {
		case <-procDone:
			// Give stderr reader a brief moment to drain final bytes on exit.
			time.Sleep(25 * time.Millisecond)
			if lastErr != nil {
				return nil, "", fmt.Errorf("codex app-server exited before ready: %w", lastErr)
			}
			return nil, "", errors.New("codex app-server exited before socket became ready")
		case <-ctx.Done():
			if lastErr != nil {
				return nil, "", fmt.Errorf("codex app-server socket timeout: %w", lastErr)
			}
			return nil, "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (t *codexAppServerTransport) initialCodexMeta() *corewire.CodexMeta {
	if t == nil {
		return nil
	}
	return &corewire.CodexMeta{
		Transport: "unix",
		Addr:      t.remoteArg,
	}
}

func (t *codexAppServerTransport) coreCleanupPaths() []string {
	if t == nil || t.sockPath == "" {
		return nil
	}
	if t.tempDir != "" {
		return []string{t.sockPath, t.tempDir}
	}
	return []string{t.sockPath}
}

func (t *codexAppServerTransport) waitReadyCore(ctx context.Context, coreClient *core.Client, procDone chan struct{}, tail *stderrTail) (*appserver.AppServerClient, string, error) {
	if coreClient == nil {
		return nil, "", errors.New("codex app-server: nil core client")
	}
	if err := coreClient.Attach(0, false); err != nil {
		return nil, "", fmt.Errorf("codex app-server attach core: %w", err)
	}
	go drainCoreExecEvents(coreClient, procDone, tail, nil, nil)
	return t.waitReady(ctx, procDone, nil, tail)
}

func (t *codexAppServerTransport) cleanupFiles() {
	if t == nil {
		return
	}
	if t.sockPath != "" {
		_ = os.Remove(t.sockPath)
	}
	if t.cleanupDir != nil {
		t.cleanupDir()
	}
}

func configureCodexServerCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// startedCodexServerCmd has nothing to do: the server leads a process
// group of its own, which stopCodexServerCmd signals whole.
func startedCodexServerCmd(*exec.Cmd) {}

func stopCodexServerCmd(cmd *exec.Cmd, exited <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if exited == nil {
		return
	}
	select {
	case <-exited:
		return
	case <-time.After(2 * time.Second):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-exited:
	case <-time.After(500 * time.Millisecond):
	}
}
