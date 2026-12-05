package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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

	// Non-zero exit code propagates via exitCodeError.
	err := runAgent(ctx, c, "", workDir, false, "", false, true, 10*time.Second, agentspec.ShellName, []string{"--", "-c", "exit 42"}, nil)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 42 {
		t.Fatalf("runAgent --wait exit 42 err = %v, want exitCodeError(42)", err)
	}

	// Timeout expires cleanly for a long-running command.
	err = runAgent(ctx, c, "", workDir, false, "", false, true, 150*time.Millisecond, agentspec.ShellName, []string{"--", "-c", "sleep 30"}, nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("runAgent --wait timeout err = %v, want timeout error", err)
	}
}

func TestTerminalCLIArgValidation(t *testing.T) {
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
	if got := exitCodeForProcess(-1); got != 1 {
		t.Errorf("exitCodeForProcess(-1) = %d, want 1", got)
	}
	if got := exitCodeForProcess(9); got != 9 {
		t.Errorf("exitCodeForProcess(9) = %d, want 9", got)
	}
}
