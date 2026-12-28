package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

func startTerminalTestDaemon(t *testing.T) (*client.Client, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"term-test-node","name":"term-box","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := daemon.New(cfg, log)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	sock, err := config.SocketPath(home)
	if err != nil {
		cancel()
		t.Fatalf("SocketPath: %v", err)
	}
	var c *client.Client
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err = client.Dial(ctx, sock)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if c == nil {
		cancel()
		t.Fatalf("daemon did not become reachable: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return c, sock
}

func waitForCaptureContains(t *testing.T, ctx context.Context, c *client.Client, sessionID, want string) string {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		var out, errBuf bytes.Buffer
		if err := captureCmd(ctx, c, "", []string{sessionID}, &out, &errBuf); err == nil {
			last = out.String()
			if strings.Contains(last, want) {
				return last
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("capture for %s did not contain %q before timeout; last output:\n%s", sessionID, want, last)
	return ""
}

func TestSendSendKeyCaptureAndWaitEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	workDir := t.TempDir()
	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: workDir,
		Args:    []string{"-c", "PS1='MK_PROMPT> ' exec sh -i"},
		Cols:    80,
		Rows:    12,
	})
	if err != nil {
		t.Fatalf("Open shell: %v", err)
	}
	sid := info.GetId()
	t.Cleanup(func() {
		killCtx, killCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer killCancel()
		_ = c.Kill(killCtx, &protocol.CloseSession{SessionId: sid})
	})

	waitForCaptureContains(t, ctx, c, sid, "MK_PROMPT>")

	var errBuf bytes.Buffer
	// 1. Send command via `mako send --enter` that writes ANSI color and scrollback.
	cmdStr := `printf '\033[32m%s\033[0m\n' "COLOR""_TOP"; for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do echo "row-$i"; done`
	if err := sendCmd(ctx, c, "", []string{sid, "--enter", cmdStr}, strings.NewReader(""), &errBuf); err != nil {
		t.Fatalf("sendCmd --enter: %v", err)
	}
	fullText := waitForCaptureContains(t, ctx, c, sid, "row-15")
	if !strings.Contains(fullText, "COLOR_TOP") {
		t.Errorf("full capture missing scrollback COLOR_TOP:\n%s", fullText)
	}

	// 2. Capture screen-only, vt, and html formats.
	var screenOut bytes.Buffer
	if err := captureCmd(ctx, c, "", []string{"--screen", sid}, &screenOut, &errBuf); err != nil {
		t.Fatalf("captureCmd --screen: %v", err)
	}
	if strings.Contains(screenOut.String(), "COLOR_TOP") {
		t.Errorf("screen-only capture unexpectedly included scrolled-off COLOR_TOP:\n%s", screenOut.String())
	}

	var vtOut bytes.Buffer
	if err := captureCmd(ctx, c, "", []string{"--format", "vt", sid}, &vtOut, &errBuf); err != nil {
		t.Fatalf("captureCmd vt: %v", err)
	}
	if !strings.Contains(vtOut.String(), "\x1b[") || !strings.Contains(vtOut.String(), "COLOR_TOP") {
		t.Errorf("vt capture missing ANSI sequence or text: %q", vtOut.String())
	}

	var htmlOut bytes.Buffer
	if err := captureCmd(ctx, c, "", []string{"--format", "html", sid}, &htmlOut, &errBuf); err != nil {
		t.Fatalf("captureCmd html: %v", err)
	}
	if !strings.Contains(htmlOut.String(), "<") || !strings.Contains(htmlOut.String(), "COLOR_TOP") {
		t.Errorf("html capture missing HTML markup or text: %q", htmlOut.String())
	}

	// 3. Run a foreground command via --stdin + --raw, interrupt it with Ctrl+C,
	// wait until the trap output and next shell prompt both appear, then exit 7.
	intCmd := "sh -c 'trap \"printf %s\\\\n CAUGHT\"\"_INT; exit 0\" INT; printf %s\\\\n WAIT\"\"_START; read dummy'\n"
	if err := sendCmd(ctx, c, "", []string{"--stdin", "--raw", sid}, strings.NewReader(intCmd), &errBuf); err != nil {
		t.Fatalf("sendCmd --stdin --raw: %v", err)
	}
	waitForCaptureContains(t, ctx, c, sid, "WAIT_START")

	if err := sendKeyCmd(ctx, c, "", []string{sid, "Ctrl+C"}, &errBuf); err != nil {
		t.Fatalf("sendKeyCmd Ctrl+C: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	var afterInt string
	for time.Now().Before(deadline) {
		var out bytes.Buffer
		if err := captureCmd(ctx, c, "", []string{sid}, &out, &errBuf); err == nil {
			afterInt = out.String()
			if idx := strings.Index(afterInt, "CAUGHT_INT"); idx >= 0 && strings.Contains(afterInt[idx:], "MK_PROMPT>") {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if idx := strings.Index(afterInt, "CAUGHT_INT"); idx < 0 || !strings.Contains(afterInt[idx:], "MK_PROMPT>") {
		t.Fatalf("shell did not return to prompt after Ctrl+C; capture:\n%s", afterInt)
	}

	// Send `exit 7` via send without enter, then Enter via send-key.
	if err := sendCmd(ctx, c, "", []string{"--raw", sid, "exit 7"}, strings.NewReader(""), &errBuf); err != nil {
		t.Fatalf("sendCmd exit 7: %v", err)
	}
	if err := sendKeyCmd(ctx, c, "", []string{"--delay", "5ms", sid, "Enter"}, &errBuf); err != nil {
		t.Fatalf("sendKeyCmd Enter: %v", err)
	}

	// 4. Wait blocks until exit and propagates exact exit code 7.
	err = waitCmd(ctx, c, "", []string{"--timeout", "8s", sid}, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 7 {
		t.Fatalf("waitCmd err = %v, want exitCodeError(7)", err)
	}

	// 5. Capture still works on the exited session in text, vt, and html.
	for _, format := range []string{"text", "vt", "html"} {
		var out bytes.Buffer
		if err := captureCmd(ctx, c, "", []string{"--format", format, sid}, &out, &errBuf); err != nil {
			t.Fatalf("captureCmd(%q) after exit: %v", format, err)
		}
		if !strings.Contains(out.String(), "COLOR_TOP") {
			t.Errorf("captureCmd(%q) after exit missing COLOR_TOP", format)
		}
	}
}

func TestRunWaitPropagatesExitStatusAndTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	workDir := t.TempDir()

	// Exit 0 succeeds cleanly.
	if err := runAgent(ctx, c, "", workDir, false, "", false, true, 10*time.Second, agentspec.ShellName, []string{"--", "-c", "exit 0"}, nil); err != nil {
		t.Fatalf("runAgent --wait exit 0: %v", err)
	}

	// Non-zero exit code propagates via quiet exitCodeError.
	err := runAgent(ctx, c, "", workDir, false, "", false, true, 10*time.Second, agentspec.ShellName, []string{"--", "-c", "exit 42"}, nil)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 42 || exitErr.msg != "" {
		t.Fatalf("runAgent --wait exit 42 err = %#v, want quiet exitCodeError(42)", err)
	}

	// Timeout expires cleanly for a long-running command with exit code 124 and diagnostic message.
	err = runAgent(ctx, c, "", workDir, false, "", false, true, 150*time.Millisecond, agentspec.ShellName, []string{"--", "-c", "sleep 30"}, nil)
	exitErr = nil
	if !errors.As(err, &exitErr) || exitErr.code != 124 || exitErr.msg == "" || !strings.Contains(exitErr.Error(), "timed out") {
		t.Fatalf("runAgent --wait timeout err = %#v, want exitCodeError(124, timed out)", err)
	}

	// waitCmd timeout also returns exit code 124 with diagnostic message.
	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: workDir,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open sleep session: %v", err)
	}
	t.Cleanup(func() {
		killCtx, killCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer killCancel()
		_ = c.Kill(killCtx, &protocol.CloseSession{SessionId: info.GetId()})
	})
	var errBuf bytes.Buffer
	err = waitCmd(ctx, c, "", []string{"--timeout", "150ms", info.GetId()}, &errBuf)
	exitErr = nil
	if !errors.As(err, &exitErr) || exitErr.code != 124 || exitErr.msg == "" || !strings.Contains(exitErr.Error(), "timed out") {
		t.Fatalf("waitCmd timeout err = %#v, want exitCodeError(124, timed out)", err)
	}
}

func TestTerminalCLIArgValidation(t *testing.T) {
	t.Parallel()
	var out, errBuf bytes.Buffer
	ctx := context.Background()

	if err := sendCmd(ctx, nil, "", nil, strings.NewReader(""), &errBuf); err == nil {
		t.Error("sendCmd with no args should fail")
	}
	if err := sendCmd(ctx, nil, "", []string{"s1"}, strings.NewReader(""), &errBuf); err == nil {
		t.Error("sendCmd with no text or -enter should fail")
	}
	if err := sendCmd(ctx, nil, "", []string{"--stdin", "s1", "extra"}, strings.NewReader("hi"), &errBuf); err == nil {
		t.Error("sendCmd with both --stdin and text args should fail")
	}
	if err := sendKeyCmd(ctx, nil, "", []string{"s1"}, &errBuf); err == nil {
		t.Error("sendKeyCmd without key names should fail")
	}
	if err := sendKeyCmd(ctx, nil, "", []string{"--delay", "-1s", "s1", "Enter"}, &errBuf); err == nil {
		t.Error("sendKeyCmd with negative delay should fail")
	}
	if err := captureCmd(ctx, nil, "", nil, &out, &errBuf); err == nil {
		t.Error("captureCmd without session ID should fail")
	}
	if err := captureCmd(ctx, nil, "", []string{"--format", "pdf", "s1"}, &out, &errBuf); err == nil {
		t.Error("captureCmd with unsupported format should fail")
	}
	if err := waitCmd(ctx, nil, "", nil, &errBuf); err == nil {
		t.Error("waitCmd without session ID should fail")
	}
	if err := waitCmd(ctx, nil, "", []string{"--timeout", "-1s", "s1"}, &errBuf); err == nil {
		t.Error("waitCmd with negative timeout should fail")
	}
	for _, tc := range []struct {
		in   int
		want int
	}{
		{-1, 1},
		{0, 0},
		{9, 9},
		{255, 255},
		{256, 1},
		{300, 1},
	} {
		if got := exitCodeForProcess(tc.in); got != tc.want {
			t.Errorf("exitCodeForProcess(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if got := (&exitCodeError{code: 7}).Error(); got != "session exited with status 7" {
		t.Errorf("quiet exitCodeError.Error() = %q", got)
	}
	if got := (&exitCodeError{code: 124, msg: "timed out waiting for session \"s1\""}).Error(); got != "timed out waiting for session \"s1\"" {
		t.Errorf("msg exitCodeError.Error() = %q", got)
	}
}

type countingRepeatReader struct {
	b    byte
	read int64
}

func (r *countingRepeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	r.read += int64(len(p))
	return len(p), nil
}

func TestBuildSendRequestContractAndStdinLimit(t *testing.T) {
	t.Parallel()
	var errBuf bytes.Buffer

	// Non-raw --enter uses legacy submit contract (Keys: "\r", no KeyNames).
	req, err := buildSendRequest([]string{"--enter", "s1", "hello", "world"}, strings.NewReader(""), &errBuf)
	if err != nil {
		t.Fatalf("buildSendRequest non-raw --enter: %v", err)
	}
	if req.GetSessionId() != "s1" || req.GetText() != "hello world" || req.GetRaw() {
		t.Fatalf("unexpected non-raw req: %+v", req)
	}
	if string(req.GetKeys()) != "\r" || len(req.GetKeyNames()) != 0 {
		t.Fatalf("non-raw --enter keys=%q keyNames=%v, want keys=\\r keyNames=[]", req.GetKeys(), req.GetKeyNames())
	}

	// Raw --enter uses named Enter key and sets Raw=true.
	req, err = buildSendRequest([]string{"--raw", "--enter", "s1", "ls"}, strings.NewReader(""), &errBuf)
	if err != nil {
		t.Fatalf("buildSendRequest raw --enter: %v", err)
	}
	if !req.GetRaw() || req.GetText() != "ls" || len(req.GetKeys()) != 0 || !slices.Equal(req.GetKeyNames(), []string{"Enter"}) {
		t.Fatalf("raw --enter req = %+v, want Raw=true Keys=[] KeyNames=[Enter]", req)
	}

	// Stdin exactly at maxSendStdinBytes succeeds.
	exact := &countingRepeatReader{b: 'x'}
	req, err = buildSendRequest([]string{"--stdin", "s1"}, io.LimitReader(exact, maxSendStdinBytes), &errBuf)
	if err != nil {
		t.Fatalf("buildSendRequest stdin exact limit: %v", err)
	}
	if len(req.GetText()) != maxSendStdinBytes {
		t.Fatalf("len(req.Text) = %d, want %d", len(req.GetText()), maxSendStdinBytes)
	}

	// Stdin exceeding maxSendStdinBytes fails cleanly without unbounded reads.
	infinite := &countingRepeatReader{b: 'a'}
	if _, err := buildSendRequest([]string{"--stdin", "s1"}, infinite, &errBuf); err == nil || !strings.Contains(err.Error(), "exceeds maximum send size") {
		t.Fatalf("buildSendRequest oversized stdin err = %v, want size limit error", err)
	}
	if infinite.read > maxSendStdinBytes+1 {
		t.Fatalf("oversized stdin read %d bytes, want <= %d", infinite.read, maxSendStdinBytes+1)
	}
}

func dialFakeDaemon(t *testing.T, node *protocol.Node, handle func(s *transport.Stream, env *protocol.Envelope)) *client.Client {
	t.Helper()
	ctx := context.Background()
	c, err := client.DialFunc(ctx, func(context.Context) (net.Conn, error) {
		cc, sc := net.Pipe()
		go func() {
			defer sc.Close()
			s := transport.NewStream(sc)
			if _, err := s.Recv(); err != nil {
				return
			}
			if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: node}); err != nil {
				return
			}
			env, err := s.Recv()
			if err != nil {
				return
			}
			if handle != nil {
				handle(s, env)
			}
		}()
		return cc, nil
	})
	if err != nil {
		t.Fatalf("DialFunc: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestTerminalCommandsRevisionGateAndWaitResolveTimeout(t *testing.T) {
	t.Parallel()
	oldNode := &protocol.Node{Id: "old-node", Name: "old-box", Revision: protocol.RevisionTerminalIO - 1}
	var (
		mu       sync.Mutex
		gotTypes []protocol.Type
		gotSend  *protocol.Send
	)
	c := dialFakeDaemon(t, oldNode, func(s *transport.Stream, env *protocol.Envelope) {
		mu.Lock()
		gotTypes = append(gotTypes, env.Type())
		mu.Unlock()
		switch env.Type() {
		case protocol.TypeSend:
			req, _ := protocol.Body[*protocol.Send](env)
			mu.Lock()
			gotSend = req
			mu.Unlock()
			_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: oldNode.GetId()})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected rpc: " + string(env.Type())})
		}
	})

	ctx := context.Background()
	var out, errBuf bytes.Buffer

	// Plain `send --enter` (non-raw) remains compatible with older daemons.
	if err := sendCmd(ctx, c, oldNode.GetId(), []string{"--enter", "s1", "hello"}, strings.NewReader(""), &errBuf); err != nil {
		t.Fatalf("plain send --enter on old daemon failed: %v", err)
	}
	mu.Lock()
	sent := gotSend
	mu.Unlock()
	if sent == nil || string(sent.GetKeys()) != "\r" || len(sent.GetKeyNames()) != 0 || sent.GetRaw() {
		t.Fatalf("plain send --enter wire payload = %+v, want Keys=\\r KeyNames=[] Raw=false", sent)
	}

	// All RevisionTerminalIO commands fail locally before sending their RPCs.
	mu.Lock()
	gotTypes = nil
	mu.Unlock()

	if err := sendCmd(ctx, c, oldNode.GetId(), []string{"--raw", "s1", "hi"}, strings.NewReader(""), &errBuf); err == nil || !strings.Contains(err.Error(), "send --raw") {
		t.Errorf("send --raw on old daemon err = %v, want revision error for send --raw", err)
	}
	if err := sendKeyCmd(ctx, c, oldNode.GetId(), []string{"s1", "Enter"}, &errBuf); err == nil || !strings.Contains(err.Error(), "send-key") {
		t.Errorf("send-key on old daemon err = %v, want revision error for send-key", err)
	}
	if err := captureCmd(ctx, c, oldNode.GetId(), []string{"s1"}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "capture") {
		t.Errorf("capture on old daemon err = %v, want revision error for capture", err)
	}
	if err := waitCmd(ctx, c, oldNode.GetId(), []string{"s1"}, &errBuf); err == nil || !strings.Contains(err.Error(), "wait") {
		t.Errorf("wait on old daemon err = %v, want revision error for wait", err)
	}
	if err := runAgent(ctx, c, oldNode.GetId(), t.TempDir(), false, "", false, true, 0, agentspec.ShellName, nil, nil); err == nil || !strings.Contains(err.Error(), "run --wait") {
		t.Errorf("run --wait on old daemon err = %v, want revision error for run --wait", err)
	}
	mu.Lock()
	sentTypes := append([]protocol.Type(nil), gotTypes...)
	mu.Unlock()
	if len(sentTypes) != 0 {
		t.Fatalf("gated commands unexpectedly sent RPCs to old daemon: %v", sentTypes)
	}

	// waitCmd timeout covers sessionNode resolution before WaitSession.
	slowNode := &protocol.Node{Id: "slow-node", Name: "slow-box", Revision: protocol.RevisionTerminalIO}
	stalled := dialFakeDaemon(t, slowNode, func(s *transport.Stream, env *protocol.Envelope) {
		// Stall until client hangs up due to timeout.
		_, _ = s.Recv()
	})
	err := waitCmd(ctx, stalled, "", []string{"--timeout", "80ms", "s1"}, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 124 || !strings.Contains(exitErr.Error(), "timed out") {
		t.Fatalf("waitCmd stalled during sessionNode err = %#v, want exitCodeError(124, timed out)", err)
	}
}

func init() { fsutil.DisableSync() }
