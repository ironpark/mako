package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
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
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/sidequestion"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestSideQuestionPTYHelper is re-executed on a real OS PTY by the side-question
// cleanup tests when MAKO_TEST_SIDE_TUI=1 is set. It simulates Claude Code,
// Codex, or agy interactive composers, dialogs, Kitty keyboard mode, Vim Normal
// mode, and exact cursor positioning.
func TestSideQuestionPTYHelper(t *testing.T) {
	if os.Getenv("MAKO_TEST_SIDE_TUI") == "" {
		return
	}
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err == nil {
		defer func() { _ = term.Restore(int(os.Stdin.Fd()), oldState) }()
	}

	agentName := os.Getenv("TUI_AGENT")
	scenario := os.Getenv("TUI_SCENARIO")
	kittyMode := os.Getenv("TUI_KITTY")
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

	writeOut := func(s string) {
		_, _ = os.Stdout.WriteString(s)
	}

	// Enable bracketed paste and optional Kitty keyboard protocol.
	writeOut("\x1b[?2004h")
	if kittyMode != "" {
		writeOut("\x1b[>" + kittyMode + "u")
	}

	rule := strings.Repeat("─", 60)
	var (
		mu         sync.Mutex
		composer   string
		dialogOpen bool
		scrollPref string
	)

	if scenario == "scrollback_old_btw" {
		// Emit enough lines to push an old /btw into scrollback and also leave
		// an earlier /btw echo visible above the active composer box.
		var sb strings.Builder
		for i := range 35 {
			fmt.Fprintf(&sb, "❯ /btw check status %d\r\n", i)
		}
		sb.WriteString(rule + "\r\n❯ /btw check status\r\n" + rule + "\r\n⏺ Old answer.\r\n")
		scrollPref = sb.String()
	}

	render := func() {
		mu.Lock()
		text := composer
		inDialog := dialogOpen
		mu.Unlock()

		var b strings.Builder
		b.WriteString("\x1b[2J\x1b[H")
		if inDialog {
			b.WriteString("⏺ Bash(rm -rf /tmp/x)\r\n")
			b.WriteString(rule + "\r\n")
			b.WriteString(" Bash command\r\n\r\n")
			b.WriteString("   rm -rf /tmp/x\r\n\r\n")
			b.WriteString(" Do you want to proceed?\r\n")
			b.WriteString(" ❯ 1. Yes\r\n")
			b.WriteString("   2. No\r\n\r\n")
			b.WriteString(" Esc to cancel · Tab to amend\r\n")
			writeOut(b.String())
			return
		}

		switch agentName {
		case "codex":
			b.WriteString("• Working (3s • esc to interrupt)\r\n\r\n")
			promptRow := 3 // 1-based terminal row
			b.WriteString("› " + text + "\r\n\r\n")
			b.WriteString("  100% context left\r\n")
			curCol := 2 + agent.TerminalDisplayWidth(text) + 1
			fmt.Fprintf(&b, "\x1b[%d;%dH", promptRow, curCol)
		case "agy":
			b.WriteString("  ● Ready.\r\n")
			b.WriteString(rule + "\r\n")
			promptRow := 3
			b.WriteString("> " + text + "\r\n")
			b.WriteString(rule + "\r\n")
			if scenario == "vim_normal_badge" && text != "" {
				b.WriteString("-- NORMAL -- · ? for shortcuts       auto · Gemini 4 Neon · high\r\n")
			} else {
				b.WriteString("? for shortcuts                      auto · Gemini 4 Neon · high\r\n")
			}
			curCol := 2 + agent.TerminalDisplayWidth(text) + 1
			if scenario == "vim_normal_cursor" && text != "" {
				// Vim Normal mode places cursor ON the last character, 1 cell left of Insert end.
				curCol--
			}
			fmt.Fprintf(&b, "\x1b[%d;%dH", promptRow, curCol)
		default: // claude
			if scrollPref != "" {
				b.WriteString("❯ /btw check status\r\n")
				b.WriteString("⏺ Old answer.\r\n")
			} else {
				b.WriteString("✻ Pondering… (5s · esc to interrupt)\r\n")
			}
			b.WriteString(rule + "\r\n")
			promptRow := 3
			if scrollPref != "" {
				promptRow = 4
			}
			lines := strings.Split(text, "\n")
			b.WriteString("❯\u00a0" + lines[0] + "\r\n")
			for _, extra := range lines[1:] {
				b.WriteString(extra + "\r\n")
			}
			b.WriteString(rule + "\r\n")
			b.WriteString("  ? for shortcuts\r\n")
			lastLine := lines[len(lines)-1]
			curRow := promptRow + len(lines) - 1
			curCol := agent.TerminalDisplayWidth(lastLine) + 1
			if len(lines) == 1 {
				curCol = 2 + agent.TerminalDisplayWidth(lastLine) + 1
			}
			fmt.Fprintf(&b, "\x1b[%d;%dH", curRow, curCol)
		}
		writeOut(b.String())
	}

	if scrollPref != "" {
		writeOut(scrollPref)
	}
	render()

	// Exit safety cap so a stray test child never hangs.
	go func() {
		time.Sleep(25 * time.Second)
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

						switch scenario {
						case "delayed_echo_clear":
							go func(p string) {
								time.Sleep(180 * time.Millisecond)
								mu.Lock()
								composer = p
								mu.Unlock()
								render()
							}(pasted)
						case "dialog_hold", "dialog_then_approve":
							mu.Lock()
							composer = pasted
							dialogOpen = true
							mu.Unlock()
							render()
						case "scrollback_old_btw":
							mu.Lock()
							composer = "my unsent draft"
							mu.Unlock()
							render()
						case "case_edited":
							mu.Lock()
							composer = strings.Replace(pasted, "check", "Check", 1)
							mu.Unlock()
							render()
						case "multiline_draft":
							mu.Lock()
							composer = pasted + "\n\nsecond paragraph"
							mu.Unlock()
							render()
						default:
							mu.Lock()
							composer = pasted
							mu.Unlock()
							render()
						}
						continue
					}
					// Keep trailing potential prefix of \x1b[201~.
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
				// Wait if buf is a strict prefix of bracketed paste start or Kitty CSI sequence.
				if buf[0] == 0x1b {
					if len(buf) == 1 {
						// Could be standalone ESC or start of CSI; wait briefly for more bytes if needed.
						logEvent("KEY:1b")
						buf = buf[1:]
						continue
					}
					if buf[1] == '[' {
						// Find CSI final byte 0x40..0x7e.
						end := -1
						for i := 2; i < len(buf); i++ {
							if buf[i] >= 0x40 && buf[i] <= 0x7e {
								end = i
								break
							}
						}
						if end < 0 {
							break // wait for rest of CSI
						}
						seq := string(buf[:end+1])
						buf = buf[end+1:]
						logEvent("CSI:" + hex.EncodeToString([]byte(seq)) + ":" + seq)
						switch seq {
						case "\x1b[117;5u", "\x1b[27;5;117~":
							logEvent("CTRL_U_KITTY")
							mu.Lock()
							if !dialogOpen {
								composer = ""
							}
							mu.Unlock()
							render()
						case "\x1b[13u":
							logEvent("ENTER_KITTY")
							mu.Lock()
							inDlg := dialogOpen
							if inDlg {
								dialogOpen = false
							}
							mu.Unlock()
							if inDlg {
								render()
							} else if scenario == "kitty_submit" {
								var ob strings.Builder
								ob.WriteString("\x1b[2J\x1b[H")
								ob.WriteString(rule + "\r\n")
								ob.WriteString("/btw kitty enter ok\r\n\r\n")
								ob.WriteString("Kitty submit worked.\r\n\r\n")
								ob.WriteString("Esc to close\r\n")
								ob.WriteString(rule + "\r\n")
								writeOut(ob.String())
							}
						}
						continue
					}
				}

				b := buf[0]
				buf = buf[1:]
				logEvent(fmt.Sprintf("BYTE:%02x", b))
				switch b {
				case 0x15: // legacy Ctrl+U
					logEvent("CTRL_U_LEGACY")
					mu.Lock()
					if !dialogOpen {
						composer = ""
					}
					mu.Unlock()
					render()
				case '\r':
					logEvent("ENTER_LEGACY")
					mu.Lock()
					inDlg := dialogOpen
					if inDlg {
						dialogOpen = false
					}
					mu.Unlock()
					if inDlg {
						render()
					}
				default:
					if b >= 0x20 && b <= 0x7e {
						mu.Lock()
						if !dialogOpen {
							composer += string(b)
						}
						mu.Unlock()
						render()
					}
				}
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				logEvent("READERR:" + rerr.Error())
			}
			return
		}
	}
}

func startFakeSideTUISession(t *testing.T, d *Daemon, id, agentName, scenario, kittyMode string) (*session.Session, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX real-PTY test")
	}
	logFile := filepath.Join(t.TempDir(), "tui-events.log")
	s, err := session.Start(session.Spec{
		ID:      id,
		NodeID:  d.config().NodeID,
		Agent:   agentName,
		Project: t.TempDir(),
		Command: []string{os.Args[0], "-test.run=^TestSideQuestionPTYHelper$"},
		Env: map[string]string{
			"MAKO_TEST_SIDE_TUI": "1",
			"TUI_AGENT":          agentName,
			"TUI_SCENARIO":       scenario,
			"TUI_KITTY":          kittyMode,
			"TUI_LOG":            logFile,
		},
		Cols:     100,
		Rows:     30,
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatalf("session.Start(%s): %v", id, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)

	glyph := "❯"
	switch agentName {
	case "codex":
		glyph = "›"
	case "agy":
		glyph = ">"
	}
	waitForWithin(t, 5*time.Second, agentName+" prompt rendered", func() bool {
		snap, ok := s.ViewportSnapshot()
		return ok && strings.Contains(snap.Screen, glyph)
	})
	return s, logFile
}

func tuneCleanupTimingsForTest(t *testing.T) {
	t.Helper()
	origTimeout := sideQuestionCleanupTimeout
	origSettle := sideQuestionCleanupSettle
	origPoll := sideQuestionCleanupPoll
	origVerify := sideQuestionCleanupVerify
	origSQPoll := sideQuestionPoll
	origSQSettle := sideQuestionSettle
	sideQuestionCleanupTimeout = 6 * time.Second
	sideQuestionCleanupSettle = 350 * time.Millisecond
	sideQuestionCleanupPoll = 25 * time.Millisecond
	sideQuestionCleanupVerify = 200 * time.Millisecond
	sideQuestionPoll = 20 * time.Millisecond
	sideQuestionSettle = 40 * time.Millisecond
	t.Cleanup(func() {
		sideQuestionCleanupTimeout = origTimeout
		sideQuestionCleanupSettle = origSettle
		sideQuestionCleanupPoll = origPoll
		sideQuestionCleanupVerify = origVerify
		sideQuestionPoll = origSQPoll
		sideQuestionSettle = origSQSettle
	})
}

func readEventLog(path string) string {
	raw, _ := os.ReadFile(path)
	return string(raw)
}

func assertNoForbiddenBytesInEventLog(t *testing.T, events string) {
	t.Helper()
	for _, forbidden := range []string{"BYTE:03", "BYTE:05", "BYTE:1a", "KEY:1b"} {
		if strings.Contains(events, forbidden) {
			t.Fatalf("forbidden key %s emitted to PTY:\n%s", forbidden, events)
		}
	}
}

// Scenario 1: ctx cancellation during pasteGap clears the aborted /btw paste
// (including when the TUI paints the echo after a brief delay inside the settle window).
func TestSideQuestionCleanupScenario1CtxCancelClears(t *testing.T) {
	tuneCleanupTimingsForTest(t)

	for _, tc := range []struct {
		name     string
		scenario string
	}{
		{name: "immediate_echo", scenario: "cancel_clear"},
		{name: "delayed_echo_settle_window", scenario: "delayed_echo_clear"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cli := startTestDaemonForGoal(t)
			s, logFile := startFakeSideTUISession(t, d, "sq-cancel-"+tc.name, "claude", tc.scenario, "")

			reqCtx, cancelReq := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := cli.AskSideQuestion(reqCtx, &protocol.AskSideQuestion{
					NodeId:    d.config().NodeID,
					SessionId: s.ID(),
					Question:  "check status",
				})
				errCh <- err
			}()

			// Cancel right after paste lands in the PTY (during pasteGap).
			waitForWithin(t, 3*time.Second, "paste delivered to PTY", func() bool {
				return strings.Contains(readEventLog(logFile), "PASTE:/btw check status")
			})
			cancelReq()

			select {
			case err := <-errCh:
				if err == nil {
					t.Fatal("expected cancel error, got nil")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("AskSideQuestion did not return after cancel")
			}

			// Cleanup must send exactly one Ctrl+U, zero Enter, zero forbidden keys,
			// leave composer empty, and release ptyCleanup guard.
			waitForWithin(t, 3*time.Second, "cleanup cleared composer and released guard", func() bool {
				return !d.sideQuestions.pty.CleanupActive(s.ID()) &&
					strings.Contains(readEventLog(logFile), "CTRL_U_LEGACY")
			})
			events := readEventLog(logFile)
			if strings.Contains(events, "ENTER_") {
				t.Fatalf("Enter was sent after ctx cancel:\n%s", events)
			}
			if got := strings.Count(events, "CTRL_U_LEGACY"); got != 1 {
				t.Fatalf("Ctrl+U count = %d, want exactly 1:\n%s", got, events)
			}
			assertNoForbiddenBytesInEventLog(t, events)

			composer := mustSideQuestionComposer(t, "claude")
			snap, ok := s.ViewportSnapshot()
			if !ok {
				t.Fatal("session stopped unexpectedly")
			}
			st := composer.InspectComposer(snap.Screen, snap.Title, snap.CursorX, snap.CursorY, snap.Cols, snap.Rows)
			if !st.Active || st.Text != "" {
				t.Fatalf("composer not empty after cleanup: %+v\nscreen:\n%s", st, snap.Screen)
			}
		})
	}
}

// Scenario 2: dialog popup during pasteGap sends neither Enter nor clear keys.
func TestSideQuestionCleanupScenario2DialogPopupSendsNoKeys(t *testing.T) {
	tuneCleanupTimingsForTest(t)
	sideQuestionCleanupTimeout = 500 * time.Millisecond

	d, cli := startTestDaemonForGoal(t)
	s, logFile := startFakeSideTUISession(t, d, "sq-dialog-hold", "claude", "dialog_hold", "")

	_, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		Question:  "what is running?",
	})
	if err == nil {
		t.Fatal("expected refusal error when dialog appeared during pasteGap")
	}

	// Wait for bounded cleanup goroutine to time out cleanly.
	waitForWithin(t, 3*time.Second, "bounded cleanup exited", func() bool {
		return !d.sideQuestions.pty.CleanupActive(s.ID())
	})
	events := readEventLog(logFile)
	if strings.Contains(events, "ENTER_") || strings.Contains(events, "CTRL_U_") || strings.Contains(events, "BYTE:7f") {
		t.Fatalf("unexpected keys written into open dialog:\n%s", events)
	}
	assertNoForbiddenBytesInEventLog(t, events)
}

// Scenario 3: GUI AnswerDialog approval advances writeGen (fencing Enter)
// without advancing userGen, allowing post-dialog cleanup once prompt returns.
func TestSideQuestionCleanupScenario3AnswerDialogAllowsPostDialogCleanup(t *testing.T) {
	tuneCleanupTimingsForTest(t)
	sideQuestionCleanupTimeout = 8 * time.Second

	d, cli := startTestDaemonForGoal(t)
	s, logFile := startFakeSideTUISession(t, d, "sq-dialog-approve", "claude", "dialog_then_approve", "")

	_, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		Question:  "what is running?",
	})
	if err == nil {
		t.Fatal("expected refusal error when dialog popped during pasteGap")
	}

	// Confirm cleanup guard is active and zero Enter/clear keys were sent into the dialog.
	if !d.sideQuestions.pty.CleanupActive(s.ID()) {
		t.Fatal("expected ptyCleanup guard to remain active while dialog is open")
	}
	time.Sleep(150 * time.Millisecond)
	preEvents := readEventLog(logFile)
	if strings.Contains(preEvents, "ENTER_") || strings.Contains(preEvents, "CTRL_U_") {
		t.Fatalf("keys sent while dialog was still open:\n%s", preEvents)
	}

	// Wait for watchScreen (past screenGrace) to expose the real ScreenDialog.
	var dlg *protocol.ScreenDialog
	waitForWithin(t, 6*time.Second, "ScreenDialog detected by watchScreen", func() bool {
		dlg = s.Info().GetDialog()
		return dlg != nil && len(dlg.GetOptions()) >= 2
	})

	// Approve option 0 via real GUI AnswerDialog RPC (bumps writeGen, preserves userGen).
	if _, err := cli.AnswerDialog(t.Context(), &protocol.AnswerDialog{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		DialogId:  dlg.GetId(),
		Option:    0,
	}); err != nil {
		t.Fatalf("AnswerDialog failed: %v", err)
	}

	// After dialog closes and composer reappears holding "/btw what is running?",
	// cleanup must send exactly 1 Ctrl+U and leave composer empty.
	waitForWithin(t, 4*time.Second, "post-dialog cleanup cleared composer", func() bool {
		return !d.sideQuestions.pty.CleanupActive(s.ID()) &&
			strings.Contains(readEventLog(logFile), "CTRL_U_LEGACY")
	})
	events := readEventLog(logFile)
	if got := strings.Count(events, "CTRL_U_LEGACY"); got != 1 {
		t.Fatalf("Ctrl+U count = %d, want 1:\n%s", got, events)
	}
	assertNoForbiddenBytesInEventLog(t, events)

	composer := mustSideQuestionComposer(t, "claude")
	snap, ok := s.ViewportSnapshot()
	if !ok {
		t.Fatal("session exited unexpectedly")
	}
	st := composer.InspectComposer(snap.Screen, snap.Title, snap.CursorX, snap.CursorY, snap.Cols, snap.Rows)
	if !st.Active || st.Text != "" {
		t.Fatalf("composer not empty after post-dialog cleanup: %+v\nscreen:\n%s", st, snap.Screen)
	}
}

// Scenario 4: concurrent direct user s.Write during pasteGap aborts BOTH Enter and clear.
func TestSideQuestionCleanupScenario4UserWriteDuringPasteGapAbortsBoth(t *testing.T) {
	tuneCleanupTimingsForTest(t)

	d, cli := startTestDaemonForGoal(t)
	s, logFile := startFakeSideTUISession(t, d, "sq-user-race", "claude", "user_write_race", "")

	errCh := make(chan error, 1)
	go func() {
		_, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
			NodeId:    d.config().NodeID,
			SessionId: s.ID(),
			Question:  "check status",
		})
		errCh <- err
	}()

	// As soon as paste arrives (during pasteGap), simulate direct user typing via s.Write.
	waitForWithin(t, 3*time.Second, "paste delivered to PTY", func() bool {
		return strings.Contains(readEventLog(logFile), "PASTE:/btw check status")
	})
	if _, err := s.Write([]byte(" mine")); err != nil {
		t.Fatalf("s.Write: %v", err)
	}

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected refusal error when user wrote during pasteGap")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("AskSideQuestion did not return")
	}

	time.Sleep(250 * time.Millisecond)
	if d.sideQuestions.pty.CleanupActive(s.ID()) {
		t.Fatal("cleanup guard should not run after direct user s.Write")
	}
	events := readEventLog(logFile)
	if strings.Contains(events, "ENTER_") || strings.Contains(events, "CTRL_U_") {
		t.Fatalf("Enter or clear key sent after user s.Write:\n%s", events)
	}
	assertNoForbiddenBytesInEventLog(t, events)

	composer := mustSideQuestionComposer(t, "claude")
	snap, ok := s.ViewportSnapshot()
	if !ok {
		t.Fatal("session not running")
	}
	st := composer.InspectComposer(snap.Screen, snap.Title, snap.CursorX, snap.CursorY, snap.Cols, snap.Rows)
	if !st.Active || st.Text != "/btw check status mine" {
		t.Fatalf("user text in composer = %+v, want %q", st, "/btw check status mine")
	}
}

// Scenario 5: Claude ❯\u00a0 NBSP + scrollback old /btw preserves active user draft,
// and NBSP echo masking works for verifySideQuestionSubmitSafe.
func TestSideQuestionCleanupScenario5ClaudeNBSPAndScrollbackPreservesDraft(t *testing.T) {
	tuneCleanupTimingsForTest(t)

	d, cli := startTestDaemonForGoal(t)
	s, logFile := startFakeSideTUISession(t, d, "sq-scrollback-draft", "claude", "scrollback_old_btw", "")

	reqCtx, cancelReq := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := cli.AskSideQuestion(reqCtx, &protocol.AskSideQuestion{
			NodeId:    d.config().NodeID,
			SessionId: s.ID(),
			Question:  "check status",
		})
		errCh <- err
	}()

	waitForWithin(t, 3*time.Second, "paste delivered and user draft rendered", func() bool {
		snap, ok := s.ViewportSnapshot()
		return ok && strings.Contains(snap.Screen, "my unsent draft")
	})
	cancelReq()
	<-errCh

	waitForWithin(t, 3*time.Second, "cleanup abstained and released guard", func() bool {
		return !d.sideQuestions.pty.CleanupActive(s.ID())
	})
	events := readEventLog(logFile)
	if strings.Contains(events, "ENTER_") || strings.Contains(events, "CTRL_U_") || strings.Contains(events, "BYTE:7f") {
		t.Fatalf("cleanup sent clear/enter keys despite active user draft and old scrollback /btw:\n%s", events)
	}
	assertNoForbiddenBytesInEventLog(t, events)

	composer := mustSideQuestionComposer(t, "claude")
	snap, ok := s.ViewportSnapshot()
	if !ok {
		t.Fatal("session exited")
	}
	st := composer.InspectComposer(snap.Screen, snap.Title, snap.CursorX, snap.CursorY, snap.Cols, snap.Rows)
	if !st.Active || st.Text != "my unsent draft" {
		t.Fatalf("active user draft corrupted: %+v", st)
	}

	// Verify NBSP blind-spot fix in MaskVerifiedComposerEchoLower / VerifySubmitSafe.
	cmd := "/btw what does Ctrl+E to explain do?"
	nbspScreen := "✻ Pondering… (5s · esc to interrupt)\n" +
		"────────────────────────────────────────────────\n" +
		"❯\u00a0" + cmd + "\n" +
		"────────────────────────────────────────────────\n" +
		"  ? for shortcuts\n"
	masked := sidequestion.MaskVerifiedComposerEchoLower(nbspScreen, cmd)
	if strings.Contains(masked, "ctrl+e to explain") {
		t.Fatalf("MaskVerifiedComposerEchoLower failed to mask NBSP prompt echo:\n%s", masked)
	}
	nbspWithFooter := nbspScreen + "  Ctrl+E to explain\n"
	maskedFooter := sidequestion.MaskVerifiedComposerEchoLower(nbspWithFooter, cmd)
	if !strings.Contains(maskedFooter, "ctrl+e to explain") {
		t.Fatalf("MaskVerifiedComposerEchoLower over-masked real footer cue:\n%s", maskedFooter)
	}
}

// Scenario 6: Vim Normal mode (badge and cursor geometry), case-edited command,
// and multiline draft all abstain without sending any clear keys.
func TestSideQuestionCleanupScenario6VimNormalCaseEditMultilineAbstain(t *testing.T) {
	tuneCleanupTimingsForTest(t)
	sideQuestionCleanupTimeout = 600 * time.Millisecond

	cases := []struct {
		name      string
		agentName string
		scenario  string
		waitToken string
	}{
		{name: "agy_vim_normal_badge", agentName: "agy", scenario: "vim_normal_badge", waitToken: "-- NORMAL --"},
		{name: "agy_vim_normal_cursor_geometry", agentName: "agy", scenario: "vim_normal_cursor", waitToken: "/btw check status"},
		{name: "claude_case_edited", agentName: "claude", scenario: "case_edited", waitToken: "/btw Check status"},
		{name: "claude_multiline_draft", agentName: "claude", scenario: "multiline_draft", waitToken: "second paragraph"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, cli := startTestDaemonForGoal(t)
			s, logFile := startFakeSideTUISession(t, d, "sq-abstain-"+tc.name, tc.agentName, tc.scenario, "")

			reqCtx, cancelReq := context.WithCancel(t.Context())
			errCh := make(chan error, 1)
			go func() {
				_, err := cli.AskSideQuestion(reqCtx, &protocol.AskSideQuestion{
					NodeId:    d.config().NodeID,
					SessionId: s.ID(),
					Question:  "check status",
				})
				errCh <- err
			}()

			waitForWithin(t, 3*time.Second, "scenario screen rendered", func() bool {
				snap, ok := s.ViewportSnapshot()
				return ok && strings.Contains(snap.Screen, tc.waitToken)
			})
			cancelReq()
			<-errCh

			waitForWithin(t, 3*time.Second, "cleanup abstained and released guard", func() bool {
				return !d.sideQuestions.pty.CleanupActive(s.ID())
			})
			events := readEventLog(logFile)
			if strings.Contains(events, "ENTER_") || strings.Contains(events, "CTRL_U_") || strings.Contains(events, "BYTE:7f") {
				t.Fatalf("%s: cleanup sent keys when it must abstain:\n%s", tc.name, events)
			}
			assertNoForbiddenBytesInEventLog(t, events)
		})
	}
}

// Scenario 7: Kitty keyboard mode encoding on real PTY (Codex >5u clear and
// >31u Enter + clear).
func TestSideQuestionCleanupScenario7KittyModeEncoding(t *testing.T) {
	tuneCleanupTimingsForTest(t)

	t.Run("codex_kitty5_cancel_clears_with_csi_u", func(t *testing.T) {
		d, cli := startTestDaemonForGoal(t)
		s, logFile := startFakeSideTUISession(t, d, "sq-codex-kitty5", "codex", "cancel_clear", "5")

		// Wait until Kitty flags >5u are applied on the terminal.
		waitForWithin(t, 3*time.Second, "kitty flags >5u enabled", func() bool {
			snap, ok := s.ViewportSnapshot()
			return ok && snap.KeyMode.KittyFlags == 5
		})

		reqCtx, cancelReq := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() {
			_, err := cli.AskSideQuestion(reqCtx, &protocol.AskSideQuestion{
				NodeId:    d.config().NodeID,
				SessionId: s.ID(),
				Question:  "check kitty",
			})
			errCh <- err
		}()

		waitForWithin(t, 3*time.Second, "paste delivered to codex PTY", func() bool {
			return strings.Contains(readEventLog(logFile), "PASTE:/side check kitty")
		})
		cancelReq()
		<-errCh

		waitForWithin(t, 3*time.Second, "kitty Ctrl+U cleared codex composer", func() bool {
			return !d.sideQuestions.pty.CleanupActive(s.ID()) &&
				strings.Contains(readEventLog(logFile), "CTRL_U_KITTY")
		})
		events := readEventLog(logFile)
		if strings.Contains(events, "CTRL_U_LEGACY") {
			t.Fatalf("sent legacy 0x15 instead of Kitty CSI 117;5u:\n%s", events)
		}
		if !strings.Contains(events, "CSI:1b5b3131373b3575:") {
			t.Fatalf("expected Kitty Ctrl+U sequence \\x1b[117;5u in log:\n%s", events)
		}
		assertNoForbiddenBytesInEventLog(t, events)
	})

	t.Run("claude_kitty31_submit_uses_csi_13u", func(t *testing.T) {
		d, cli := startTestDaemonForGoal(t)
		s, logFile := startFakeSideTUISession(t, d, "sq-claude-kitty31", "claude", "kitty_submit", "31")

		waitForWithin(t, 3*time.Second, "kitty flags >31u enabled", func() bool {
			snap, ok := s.ViewportSnapshot()
			return ok && snap.KeyMode.KittyFlags == 31
		})

		res, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
			NodeId:    d.config().NodeID,
			SessionId: s.ID(),
			Question:  "kitty enter ok",
		})
		if err != nil {
			t.Fatalf("AskSideQuestion in Kitty>31u failed: %v", err)
		}
		if res.GetAnswer() != "Kitty submit worked." {
			t.Fatalf("answer = %q, want %q", res.GetAnswer(), "Kitty submit worked.")
		}
		events := readEventLog(logFile)
		if !strings.Contains(events, "ENTER_KITTY") {
			t.Fatalf("expected Kitty Enter (\\x1b[13u) in PTY log:\n%s", events)
		}
	})
}

// Scenario 8: non-PTY side question fallback is NEVER blocked while background
// PTY cleanup is active, while a concurrent native PTY ask is blocked atomically.
func TestSideQuestionCleanupScenario8NonPTYUnblockedDuringCleanup(t *testing.T) {
	tuneCleanupTimingsForTest(t)
	sideQuestionCleanupTimeout = 5 * time.Second

	origRunner := testSideFallbackRunner
	testSideFallbackRunner = func(_ context.Context, _, _, _ string) (string, error) {
		return "non-PTY fallback succeeded concurrently", nil
	}
	t.Cleanup(func() { testSideFallbackRunner = origRunner })

	d, cli := startTestDaemonForGoal(t)
	s, _ := startFakeSideTUISession(t, d, "sq-nonpty-concurrent", "claude", "dialog_hold", "")

	// Request A aborts when dialog pops up during pasteGap and atomically hands
	// off to ptyCleanup while releasing d.sideQuestions.
	if _, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		Question:  "trigger dialog",
	}); err == nil {
		t.Fatal("expected dialog refusal error")
	}

	if !d.sideQuestions.pty.CleanupActive(s.ID()) {
		t.Fatal("expected ptyCleanup guard to be active immediately after Request A returned (atomic handoff)")
	}
	d.sideQuestions.mu.Lock()
	inFlight := d.sideQuestions.inFlight[s.ID()]
	d.sideQuestions.mu.Unlock()
	if inFlight != nil {
		t.Fatal("expected d.sideQuestions inFlight guard to be released immediately after Request A returned")
	}

	// Request B (multi-turn History -> non-PTY transcript fallback) MUST succeed
	// immediately while ptyCleanup is still running!
	res, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		Question:  "follow up question",
		History: []*protocol.SideChatTurn{
			{Question: "earlier", Answer: "earlier answer"},
		},
	})
	if err != nil {
		t.Fatalf("non-PTY fallback was blocked during active PTY cleanup: %v", err)
	}
	if res.GetMode() != protocol.SideQuestionModeFallback || res.GetAnswer() != "non-PTY fallback succeeded concurrently" {
		t.Fatalf("unexpected fallback result: %+v", res)
	}

	// Request C (native PTY path, empty History) MUST be refused cleanly without
	// pasting while ptyCleanup is still active.
	if _, err := cli.AskSideQuestion(t.Context(), &protocol.AskSideQuestion{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		Question:  "concurrent native ask",
	}); err == nil || !strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("concurrent native PTY ask err = %v, want cleanup refusal", err)
	}
}

func mustSideQuestionComposer(t *testing.T, agentName string) agent.SideQuestionComposer {
	t.Helper()
	c, ok := agentreg.As[agent.SideQuestionComposer](agentName)
	if !ok {
		t.Fatalf("%s does not implement agent.SideQuestionComposer", agentName)
	}
	return c
}
