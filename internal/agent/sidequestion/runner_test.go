package sidequestion_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/term"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/codex"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/sidequestion"
)

// TestSideQuestionRunnerPTYHelper runs on a real OS PTY when
// MAKO_TEST_RUNNER_TUI=1 is set, simulating an interactive agent composer
// without any daemon dependency.
func TestSideQuestionRunnerPTYHelper(t *testing.T) {
	if os.Getenv("MAKO_TEST_RUNNER_TUI") == "" {
		return
	}
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err == nil {
		defer func() { _ = term.Restore(int(os.Stdin.Fd()), oldState) }()
	}

	agentName := os.Getenv("TUI_AGENT")
	mode := os.Getenv("TUI_MODE")
	kittyFlags := os.Getenv("TUI_KITTY")
	logPath := os.Getenv("TUI_LOG")

	logEvent := func(line string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.WriteString(line + "\n")
		_ = f.Close()
	}

	writeOut := func(s string) { _, _ = os.Stdout.WriteString(s) }
	writeOut("\x1b[?2004h")
	if kittyFlags != "" {
		writeOut("\x1b[>" + kittyFlags + "u")
	}

	rule := strings.Repeat("─", 56)
	var (
		mu       sync.Mutex
		composer string
		overlay  bool
		dialog   bool
	)

	render := func() {
		mu.Lock()
		text := composer
		inOverlay := overlay
		inDialog := dialog
		mu.Unlock()

		var b strings.Builder
		b.WriteString("\x1b[2J\x1b[H")
		if inDialog {
			b.WriteString("⏺ Bash(rm -rf /tmp/x)\r\n" + rule + "\r\n Do you want to proceed?\r\n ❯ 1. Yes\r\n   2. No\r\n Esc to cancel · Tab to amend\r\n")
			writeOut(b.String())
			return
		}
		if inOverlay {
			b.WriteString(rule + "\r\n/btw runner answer\r\n\r\nRunner answered directly.\r\n\r\nEsc to close\r\n" + rule + "\r\n")
			writeOut(b.String())
			return
		}
		if agentName == "codex" {
			b.WriteString("• Working (3s • esc to interrupt)\r\n\r\n")
			b.WriteString("› " + text + "\r\n\r\n  100% context left\r\n")
			fmt.Fprintf(&b, "\x1b[3;%dH", 2+agent.TerminalDisplayWidth(text)+1)
		} else {
			b.WriteString("✻ Pondering… (5s · esc to interrupt)\r\n" + rule + "\r\n")
			b.WriteString("❯\u00a0" + text + "\r\n" + rule + "\r\n  ? for shortcuts\r\n")
			fmt.Fprintf(&b, "\x1b[3;%dH", 2+agent.TerminalDisplayWidth(text)+1)
		}
		writeOut(b.String())
	}
	render()

	go func() {
		time.Sleep(20 * time.Second)
		os.Exit(0)
	}()

	var buf []byte
	tmp := make([]byte, 512)
	inPaste := false
	var pasteBuf bytes.Buffer
	for {
		n, rerr := os.Stdin.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			for len(buf) > 0 {
				if inPaste {
					if idx := bytes.Index(buf, []byte("\x1b[201~")); idx >= 0 {
						pasteBuf.Write(buf[:idx])
						buf = buf[idx+len("\x1b[201~"):]
						inPaste = false
						pasted := pasteBuf.String()
						pasteBuf.Reset()
						logEvent("PASTE:" + pasted)
						mu.Lock()
						composer = pasted
						if mode == "dialog" {
							dialog = true
						}
						mu.Unlock()
						render()
						continue
					}
					if len(buf) > 6 {
						pasteBuf.Write(buf[:len(buf)-6])
						buf = buf[len(buf)-6:]
					}
					break
				}
				if bytes.HasPrefix(buf, []byte("\x1b[200~")) {
					buf = buf[len("\x1b[200~"):]
					inPaste = true
					continue
				}
				if buf[0] == 0x1b {
					if len(buf) == 1 {
						logEvent("ESC")
						mu.Lock()
						overlay = false
						mu.Unlock()
						render()
						buf = buf[1:]
						continue
					}
					if buf[1] == '[' {
						end := -1
						for i := 2; i < len(buf); i++ {
							if buf[i] >= 0x40 && buf[i] <= 0x7e {
								end = i
								break
							}
						}
						if end < 0 {
							break
						}
						seq := string(buf[:end+1])
						buf = buf[end+1:]
						if seq == "\x1b[117;5u" {
							logEvent("CTRL_U_KITTY")
							mu.Lock()
							if !dialog {
								composer = ""
							}
							mu.Unlock()
							render()
						}
						continue
					}
				}
				b := buf[0]
				buf = buf[1:]
				switch b {
				case 0x15:
					logEvent("CTRL_U_LEGACY")
					mu.Lock()
					if !dialog {
						composer = ""
					}
					mu.Unlock()
					render()
				case '\r':
					logEvent("ENTER")
					mu.Lock()
					if !dialog {
						overlay = true
						composer = ""
					}
					mu.Unlock()
					render()
				default:
					if b >= 0x20 && b <= 0x7e {
						mu.Lock()
						composer += string(b)
						mu.Unlock()
						render()
					}
				}
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				logEvent("ERR:" + rerr.Error())
			}
			return
		}
	}
}

func startRunnerTestPTY(t *testing.T, id, agentName, mode, kittyFlags string) (*session.Session, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX real-PTY test")
	}
	logFile := filepath.Join(t.TempDir(), "runner.log")
	s, err := session.Start(session.Spec{
		ID:      id,
		Agent:   agentName,
		Project: t.TempDir(),
		Command: []string{os.Args[0], "-test.run=^TestSideQuestionRunnerPTYHelper$"},
		Env: map[string]string{
			"MAKO_TEST_RUNNER_TUI": "1",
			"TUI_AGENT":            agentName,
			"TUI_MODE":             mode,
			"TUI_KITTY":            kittyFlags,
			"TUI_LOG":              logFile,
		},
		Cols: 90,
		Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	glyph := "❯"
	if agentName == "codex" {
		glyph = "›"
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := s.ViewportSnapshot(); ok && strings.Contains(snap.Screen, glyph) {
			return s, logFile
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("prompt %q never rendered", glyph)
	return nil, ""
}

func TestRunnerStandaloneAskAndCleanup(t *testing.T) {
	fast := sidequestion.Timings{
		Poll:           20 * time.Millisecond,
		Settle:         40 * time.Millisecond,
		CleanupTimeout: 2 * time.Second,
		CleanupSettle:  300 * time.Millisecond,
		CleanupPoll:    25 * time.Millisecond,
		CleanupVerify:  150 * time.Millisecond,
	}

	t.Run("native ask succeeds and dismisses overlay without daemon", func(t *testing.T) {
		var r sidequestion.Runner
		s, logFile := startRunnerTestPTY(t, "runner-ok", "claude", "normal", "")
		ans, err := r.AskWithTimings(t.Context(), t.Context(), s, claude.New(), "runner answer", fast)
		if err != nil {
			t.Fatalf("AskWithTimings: %v", err)
		}
		if ans != "Runner answered directly." {
			t.Fatalf("answer = %q, want %q", ans, "Runner answered directly.")
		}
		var logText string
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			raw, _ := os.ReadFile(logFile)
			logText = string(raw)
			if strings.Contains(logText, "ENTER") && strings.Contains(logText, "ESC") {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !strings.Contains(logText, "ENTER") || !strings.Contains(logText, "ESC") {
			t.Fatalf("expected ENTER and ESC in PTY log:\n%s", logText)
		}
		// Confirm overlay dismissed and prompt returned.
		deadline = time.Now().Add(2 * time.Second)
		dismissed := false
		for time.Now().Before(deadline) {
			if snap, ok := s.ViewportSnapshot(); ok && strings.Contains(snap.Screen, "❯") && !strings.Contains(snap.Screen, "Esc to close") {
				dismissed = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !dismissed {
			snap, _ := s.ViewportSnapshot()
			t.Fatalf("overlay did not dismiss after ESC:\n%s", snap.Screen)
		}
	})

	t.Run("cancel during pasteGap clears Kitty codex composer and releases guard", func(t *testing.T) {
		var r sidequestion.Runner
		s, logFile := startRunnerTestPTY(t, "runner-kitty", "codex", "normal", "5")
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if snap, ok := s.ViewportSnapshot(); ok && snap.KeyMode.KittyFlags == 5 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		reqCtx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, err := r.AskWithTimings(reqCtx, t.Context(), s, codex.New(), "check kitty", fast)
			errCh <- err
		}()

		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			raw, _ := os.ReadFile(logFile)
			if strings.Contains(string(raw), "PASTE:/side check kitty") {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}

		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			raw, _ := os.ReadFile(logFile)
			if !r.CleanupActive(s.ID()) && strings.Contains(string(raw), "CTRL_U_KITTY") {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		raw, _ := os.ReadFile(logFile)
		if !strings.Contains(string(raw), "CTRL_U_KITTY") || strings.Contains(string(raw), "ENTER") {
			t.Fatalf("unexpected PTY log:\n%s", string(raw))
		}
	})

	t.Run("cleanup guard blocks concurrent native Ask while dialog holds cleanup", func(t *testing.T) {
		var r sidequestion.Runner
		s, logFile := startRunnerTestPTY(t, "runner-dialog", "claude", "dialog", "")
		slow := fast
		slow.CleanupTimeout = 500 * time.Millisecond
		if _, err := r.AskWithTimings(t.Context(), t.Context(), s, claude.New(), "trigger dialog", slow); err == nil {
			t.Fatal("expected dialog refusal")
		}
		if !r.CleanupActive(s.ID()) {
			t.Fatal("expected CleanupActive=true immediately after dialog abort")
		}
		if _, err := r.AskWithTimings(t.Context(), t.Context(), s, claude.New(), "second ask", slow); err == nil || !strings.Contains(err.Error(), "cleanup") {
			t.Fatalf("concurrent Ask err = %v, want cleanup refusal", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && r.CleanupActive(s.ID()) {
			time.Sleep(20 * time.Millisecond)
		}
		if r.CleanupActive(s.ID()) {
			t.Fatal("cleanup did not exit within bounded timeout")
		}
		raw, _ := os.ReadFile(logFile)
		if strings.Contains(string(raw), "ENTER") || strings.Contains(string(raw), "CTRL_U_") {
			t.Fatalf("keys sent into open dialog:\n%s", string(raw))
		}
	})
}
