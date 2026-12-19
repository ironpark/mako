//go:build windows

package codexbridge

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/corewire"
)

const codexWSTokenEnv = "MAKO_CODEX_WS_TOKEN"

var codexWSListenRe = regexp.MustCompile(`ws://127\.0\.0\.1:\d+`)

type codexAppServerTransport struct {
	tokPath         string
	token           string
	listenArg       string
	remoteArg       string
	extraServerArgs []string
	extraTUIArgs    []string
	extraTUIEnv     map[string]string
}

// SocketPath is where session sessionID's codex app-server listens:
// nowhere on Windows, where it listens on loopback.
func SocketPath(_, _ string) (string, func(), error) { return "", func() {}, nil }

func SandboxSocketPath(string) (string, func(), error) { return "", func() {}, nil }

func newCodexAppServerTransport(runDir, _, sessionID string) (*codexAppServerTransport, error) {
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(raw[:])
	tokPath := filepath.Join(runDir, "codex-"+sessionID+".tok")
	if err := os.WriteFile(tokPath, []byte(token), 0o600); err != nil {
		return nil, err
	}
	return &codexAppServerTransport{
		tokPath:         tokPath,
		token:           token,
		listenArg:       "ws://127.0.0.1:0",
		extraServerArgs: []string{"--ws-auth", "capability-token", "--ws-token-file", tokPath},
		extraTUIArgs:    []string{"--remote-auth-token-env", codexWSTokenEnv},
		extraTUIEnv:     map[string]string{codexWSTokenEnv: token},
	}, nil
}

func (t *codexAppServerTransport) waitReady(ctx context.Context, procDone <-chan struct{}, stderr io.Reader, tail *stderrTail) (*appserver.AppServerClient, string, error) {
	if stderr == nil {
		return nil, "", errors.New("codex app-server: missing stderr pipe for ws discovery")
	}
	found := make(chan string, 1)
	go func() {
		src := stderr
		if tail != nil {
			src = io.TeeReader(stderr, tail)
		}
		br := bufio.NewReader(src)
		var sent bool
		for !sent {
			line, err := br.ReadString('\n')
			if url := codexWSListenRe.FindString(line); url != "" {
				sent = true
				found <- url
				break
			}
			if err != nil {
				break
			}
		}
		if !sent {
			close(found)
		}
		// Keep draining stderr for the server's lifetime so it can never block on a full pipe.
		_, _ = io.Copy(io.Discard, br)
	}()

	var wsURL string
	select {
	case url, ok := <-found:
		if !ok || url == "" {
			time.Sleep(25 * time.Millisecond)
			return nil, "", errors.New("codex app-server exited without printing ws listen address")
		}
		wsURL = url
	case <-procDone:
		time.Sleep(25 * time.Millisecond)
		return nil, "", errors.New("codex app-server exited before ws listener was ready")
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}

	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := appserver.DialAppServerWS(dialCtx, wsURL, t.token)
	if err != nil {
		return nil, "", fmt.Errorf("codex app-server ws dial %s: %w", wsURL, err)
	}
	t.remoteArg = wsURL
	return client, wsURL, nil
}

func (t *codexAppServerTransport) initialCodexMeta() *corewire.CodexMeta {
	if t == nil {
		return nil
	}
	return &corewire.CodexMeta{
		Transport: "ws",
		TokenFile: t.tokPath,
	}
}

func (t *codexAppServerTransport) coreCleanupPaths() []string {
	if t == nil || t.tokPath == "" {
		return nil
	}
	return []string{t.tokPath}
}

func (t *codexAppServerTransport) waitReadyCore(ctx context.Context, coreClient *core.Client, procDone chan struct{}, tail *stderrTail) (*appserver.AppServerClient, string, error) {
	if coreClient == nil {
		return nil, "", errors.New("codex app-server: nil core client")
	}
	if err := coreClient.Attach(0, false); err != nil {
		return nil, "", fmt.Errorf("codex app-server attach core: %w", err)
	}
	found := make(chan string, 1)
	var (
		lineBuf   strings.Builder
		foundOnce sync.Once
	)
	checkText := func(text string) {
		if url := codexWSListenRe.FindString(text); url != "" {
			foundOnce.Do(func() {
				found <- url
			})
		}
	}
	onOutput := func(data []byte) {
		if lineBuf.Len() > 64<<10 {
			s := lineBuf.String()
			lineBuf.Reset()
			lineBuf.WriteString(s[len(s)-(32<<10):])
		}
		lineBuf.Write(data)
		for {
			cur := lineBuf.String()
			idx := strings.IndexByte(cur, '\n')
			if idx < 0 {
				break
			}
			line := cur[:idx+1]
			rest := cur[idx+1:]
			lineBuf.Reset()
			lineBuf.WriteString(rest)
			checkText(line)
		}
	}
	onEnd := func() {
		if lineBuf.Len() > 0 {
			checkText(lineBuf.String())
			lineBuf.Reset()
		}
		foundOnce.Do(func() {
			close(found)
		})
	}
	go drainCoreExecEvents(coreClient, procDone, tail, onOutput, onEnd)

	var wsURL string
	select {
	case url, ok := <-found:
		if !ok || url == "" {
			time.Sleep(25 * time.Millisecond)
			return nil, "", errors.New("codex app-server exited without printing ws listen address")
		}
		wsURL = url
	case <-procDone:
		time.Sleep(25 * time.Millisecond)
		return nil, "", errors.New("codex app-server exited before ws listener was ready")
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}

	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := appserver.DialAppServerWS(dialCtx, wsURL, t.token)
	if err != nil {
		return nil, "", fmt.Errorf("codex app-server ws dial %s: %w", wsURL, err)
	}
	if err := coreClient.UpdateMeta(corewire.UpdateMetaPayload{
		Codex: &corewire.CodexMeta{
			Transport: "ws",
			Addr:      wsURL,
			TokenFile: t.tokPath,
		},
	}); err != nil {
		_ = client.Close()
		return nil, "", fmt.Errorf("codex app-server update core metadata: %w", err)
	}
	t.remoteArg = wsURL
	return client, wsURL, nil
}

func (t *codexAppServerTransport) cleanupFiles() {
	if t != nil && t.tokPath != "" {
		_ = os.Remove(t.tokPath)
	}
}

func ConfigureServerCmd(*exec.Cmd) {}

// codexServerJobs are the kill-on-close jobs of the app-servers the daemon
// runs itself, by their commands, from their start to their stop.
var codexServerJobs sync.Map // *exec.Cmd -> *procscope.Job

// startedCodexServerCmd puts the app-server cmd just started in a
// kill-on-close job, which stopCodexServerCmd closes: the tools it runs
// end with it, and with the daemon should the daemon end first. It is put
// in its job as it starts, before it runs a tool. Should the system not
// nest it in a job (the daemon's own), it runs without one.
func startedCodexServerCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	job, err := procscope.NewJob()
	if err != nil {
		return
	}
	// cmd.Process holds the process's handle open, so its PID still names
	// it.
	if err := job.AssignPID(cmd.Process.Pid); err != nil {
		_ = job.Close()
		return
	}
	codexServerJobs.Store(cmd, job)
}

func stopCodexServerCmd(cmd *exec.Cmd, exited <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	// Closing its job ends the server and every process in the job.
	if job, ok := codexServerJobs.LoadAndDelete(cmd); ok {
		_ = job.(*procscope.Job).Close()
	}
	_ = cmd.Process.Kill()
	if exited == nil {
		return
	}
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
	}
}
