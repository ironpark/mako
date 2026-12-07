//go:build unix

package session

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/codex"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A turn's end the screen only suggests is confirmed before it is taken;
// one it shows outright, or work, is taken at once.
func TestTheScreensTurnEndIsConfirmed(t *testing.T) {
	now := time.Now()
	w := &screenWatch{state: detect.Working, at: now}
	gone := detect.Rule{}
	for i := range screenConfirms {
		w.observe(gone, now.Add(time.Duration(i)*screenRecheck))
		if w.state != detect.Working {
			t.Fatalf("reading %d took the spinner's end at once", i)
		}
	}
	if w.observe(gone, now.Add(screenConfirms*screenRecheck)); w.state != detect.Unknown || !w.pendingAt.IsZero() {
		t.Fatalf("confirmed end not taken: %+v", w)
	}

	w = &screenWatch{state: detect.Working, at: now}
	w.observe(gone, now)
	w.observe(detect.Rule{State: detect.Working}, now.Add(screenRecheck))
	if w.state != detect.Working || !w.pendingAt.IsZero() || !w.at.Equal(now) {
		t.Fatalf("a spinner back at work: %+v", w)
	}
	w.observe(detect.Rule{State: detect.Idle}, now.Add(2*screenRecheck))
	if w.state != detect.Idle || !w.visible {
		t.Fatalf("a prompt shown is not taken at once: %+v", w)
	}
	w.observe(detect.Rule{Hold: true}, now.Add(3*screenRecheck))
	if w.state != detect.Idle {
		t.Fatal("a screen that hides the state replaced it")
	}
}

// A dialog the screen shows since the hooks last reported makes the agent
// waiting, and keeps messages from being typed into it; one older than
// them does not.
func TestADialogOnScreenWaits(t *testing.T) {
	now := time.Now()
	s := &Session{state: protocol.StateRunning, status: protocol.AgentWorking, statusAt: now}
	s.screen = &screenWatch{scanned: true, state: detect.Blocked, visible: true, at: now.Add(time.Second)}
	if statusOf(s) != protocol.AgentWaiting {
		t.Fatal("a dialog newer than the hooks is not waiting")
	}
	s.status, s.statusAt = protocol.AgentIdle, now.Add(time.Second)
	if ok, _ := s.AtPrompt(); ok {
		t.Fatal("a dialog on screen is taken for a prompt")
	}
	s.statusAt = now.Add(2 * time.Second)
	if statusOf(s) != protocol.AgentIdle {
		t.Fatal("a dialog older than the hooks outweighed them")
	}
	if ok, _ := s.AtPrompt(); !ok {
		t.Fatal("the hooks' prompt is not one")
	}
	s.screen.visible = false
	s.statusAt = now
	if statusOf(s) != protocol.AgentIdle {
		t.Fatal("a dialog the screen only suggests outweighed the hooks")
	}
}

// An agent no hook reported on is what its screen shows, and at its
// prompt when that shows one.
func TestAnUnheardAgentIsWhatItsScreenShows(t *testing.T) {
	s := &Session{state: protocol.StateRunning}
	s.screen = &screenWatch{scanned: true, state: detect.Working, at: time.Now()}
	if ok, _ := s.AtPrompt(); statusOf(s) != protocol.AgentWorking || ok {
		t.Fatal("working on screen")
	}
	s.screen.state = detect.Idle
	if ok, _ := s.AtPrompt(); statusOf(s) != protocol.AgentIdle || !ok {
		t.Fatal("idle on screen")
	}
	s.screen.state = detect.Unknown
	if statusOf(s) != "" {
		t.Fatal("nothing on screen")
	}
}

// The screen ends a turn the hooks left at work once it has shown the
// prompt, since they last said work, for screenSettle.
func TestThePromptOnScreenEndsAnUnreportedTurn(t *testing.T) {
	now := time.Now()
	s := &Session{state: protocol.StateRunning, status: protocol.AgentWorking, statusAt: now}
	s.screen = &screenWatch{scanned: true, state: detect.Idle, visible: true, at: now.Add(time.Second)}
	s.screenEndsTurnLocked(now.Add(time.Second + screenSettle/2))
	if s.status != protocol.AgentWorking {
		t.Fatal("ended before the prompt settled")
	}
	s.screenEndsTurnLocked(now.Add(time.Second + screenSettle))
	if s.status != protocol.AgentIdle {
		t.Fatal("a settled prompt did not end the turn")
	}
	if s.ReportStatus(protocol.AgentWorking, s.workEndedAt) {
		t.Fatal("a hook from before the end revived the turn")
	}

	// A prompt shown before the hooks said work is the one the turn began at.
	s = &Session{state: protocol.StateRunning, status: protocol.AgentWorking, statusAt: now}
	s.screen = &screenWatch{scanned: true, state: detect.Idle, visible: true, at: now.Add(-time.Second)}
	if s.screenEndsTurnLocked(now.Add(time.Minute)); s.status != protocol.AgentWorking {
		t.Fatal("a prompt older than the turn ended it")
	}
}

// The turn the screen ends ended when it first showed the prompt: a
// prompt given while that settled starts the next turn, though its hook
// comes in after.
func TestAPromptGivenAsTheScreenSettlesStartsATurn(t *testing.T) {
	now := time.Now()
	s := &Session{state: protocol.StateRunning, status: protocol.AgentWorking, statusAt: now}
	shown := now.Add(time.Second)
	s.screen = &screenWatch{scanned: true, state: detect.Idle, visible: true, at: shown}
	s.screenEndsTurnLocked(shown.Add(screenSettle))
	if s.status != protocol.AgentIdle {
		t.Fatal("a settled prompt did not end the turn")
	}
	if s.ReportStatus(protocol.AgentWorking, shown.Add(-time.Millisecond).UnixNano()) {
		t.Fatal("a hook of the turn ended revived it")
	}
	if !s.ReportStatus(protocol.AgentWorking, shown.Add(screenSettle/2).UnixNano()) {
		t.Fatal("a prompt given as the screen settled was refused")
	}
}

// Work the screen shows outright, for a while since the hooks said the
// turn ended, is a turn they did not tell of; a glimpse of it is not.
func TestWorkOnScreenOutweighsAnEndedTurn(t *testing.T) {
	now := time.Now()
	s := &Session{state: protocol.StateRunning, status: protocol.AgentDone, statusAt: now}
	s.screen = &screenWatch{scanned: true, state: detect.Working, visible: true, at: now.Add(time.Second)}
	if status, _ := s.deriveLocked(now.Add(time.Second+screenWorkSettle/2), true); status != protocol.AgentDone {
		t.Fatal("a glimpse of work on screen outweighed the hooks")
	}
	if status, _ := s.deriveLocked(now.Add(time.Second+screenWorkSettle), true); status != protocol.AgentWorking {
		t.Fatal("work shown on screen since the turn ended was not taken")
	}
	// Work shown before the hooks said the turn ended is that turn's.
	s.screen.at = now.Add(-time.Second)
	if status, _ := s.deriveLocked(now.Add(time.Minute), true); status != protocol.AgentDone {
		t.Fatal("the screen's last turn outweighed its end")
	}
}

// A question dialog answered via KeyedAnswers does not also populate
// ScreenDialog, while non-question dialogs (such as permissions) still do.
func TestKeyedQuestionSuppressesScreenDialog(t *testing.T) {
	term, err := gostty.New(120, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()

	s := &Session{
		spec:   Spec{Agent: "agy", Cols: 120, Rows: 24},
		state:  protocol.StateRunning,
		term:   term,
		screen: &screenWatch{rules: agy.New().ScreenRules(), state: detect.Blocked, visible: true},
	}

	_, _ = term.Write([]byte("Question 1/2: Pick color\r\n\r\n> 1. Red\r\n  2. Blue\r\n  3. Write-in...\r\n\r\n  ↑/↓ Navigate · → Next · enter Select · esc Skip\r\nesc to cancel"))
	s.readDialogLocked()
	if s.screen.dialog != nil {
		t.Fatalf("expected nil ScreenDialog for agy ask_question, got %+v", s.screen.dialog)
	}

	// Non-question permission dialog still parses into ScreenDialog.
	_, _ = term.Write([]byte("\x1b[2J\x1b[HRun this command?\r\n> 1. Yes, run command\r\n  2. No, cancel\r\n\r\n  ↑/↓ Navigate · tab Amend\r\nesc to cancel"))
	s.readDialogLocked()
	if s.screen.dialog == nil || len(s.screen.dialog.GetOptions()) != 2 {
		t.Fatalf("expected ScreenDialog for agy permission prompt, got %+v", s.screen.dialog)
	}
}

func TestEncodeKeysEncodesSpace(t *testing.T) {
	term, err := gostty.New(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	_, _ = term.Write([]byte("\x1b[>5u"))
	s := &Session{state: protocol.StateRunning, term: term}
	got, err := s.encodeKeys([]input.Key{input.KeyArrowDown, input.KeySpace, input.KeyEnter})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "\x1b[B \r" {
		t.Fatalf("encodeKeys = %q, want %q", got, "\x1b[B \r")
	}
}

// A dialog that scrolled into scrollback does not make the session wait.
func TestScrolledOffPromptsDoNotBlockScreenScan(t *testing.T) {
	t.Run("codex trust_directory in scrollback", func(t *testing.T) {
		term, err := gostty.New(80, 10)
		if err != nil {
			t.Fatal(err)
		}
		defer term.Close()

		started := time.Now().Add(-10 * time.Second)
		s := &Session{
			spec:    Spec{ID: "codex-scroll", Agent: "codex", Cols: 80, Rows: 10},
			state:   protocol.StateRunning,
			started: started,
			term:    term,
			title:   "mako",
			screen:  &screenWatch{rules: codex.New().ScreenRules()},
		}

		_, _ = term.Write([]byte("> You are in /tmp/x\r\n\r\n  Do you trust the contents of this directory?\r\n\r\n› 1. Yes, continue\r\n  2. No, quit\r\n"))
		s.outputs.Add(1)
		t0 := started.Add(4 * time.Second)
		s.scanScreen(t0)
		if s.screen.state != detect.Blocked || pubOf(s).status != protocol.AgentWaiting {
			t.Fatalf("active trust_directory: screen=%v status=%q, want blocked/%q", s.screen.state, pubOf(s).status, protocol.AgentWaiting)
		}

		for i := range 12 {
			_, _ = fmt.Fprintf(term, "• Step %d finished.\r\n", i)
		}
		_, _ = term.Write([]byte("• Done.\r\n\r\n› Ask Codex to do anything\r\n\r\n  100% context left"))
		s.outputs.Add(1)
		t1 := t0.Add(time.Second)
		s.scanScreen(t1)

		if s.screen.state != detect.Idle {
			t.Fatalf("scrolled trust_directory: screen state = %v, want %v", s.screen.state, detect.Idle)
		}
		if got := pubOf(s).status; got != protocol.AgentIdle {
			t.Fatalf("scrolled trust_directory: status = %q, want %q", got, protocol.AgentIdle)
		}
		if ok, _ := s.AtPrompt(); !ok {
			t.Fatal("scrolled trust_directory kept AtPrompt false")
		}

		screen, title, ok := s.ScreenState()
		if !ok || title != "mako" {
			t.Fatalf("ScreenState() = (_, %q, %v), want (_, %q, true)", title, ok, "mako")
		}
		if strings.Contains(screen, "Do you trust the contents") {
			t.Fatalf("ScreenState() included scrollback:\n%s", screen)
		}
		if !strings.Contains(screen, "Ask Codex to do anything") {
			t.Fatalf("ScreenState() missed active viewport:\n%s", screen)
		}

		unwrapped, err := s.PlainTextUnwrapped()
		if err != nil || !strings.Contains(unwrapped, "Do you trust the contents") {
			t.Fatalf("PlainTextUnwrapped() lost scrollback: err=%v text=%q", err, unwrapped)
		}
		snap, err := s.Snapshot(false)
		if err != nil || !strings.Contains(snap.GetText(), "Do you trust the contents") {
			t.Fatalf("Snapshot(false) lost scrollback: err=%v text=%q", err, snap.GetText())
		}

		s.ReportStatus(protocol.AgentIdle, t1.UnixNano())
		s.outputs.Add(1)
		s.scanScreen(t1.Add(time.Second))
		if got := pubOf(s).status; got != protocol.AgentIdle {
			t.Fatalf("redraw after hook idle: status = %q, want %q", got, protocol.AgentIdle)
		}
	})

	t.Run("claude whole-screen dialog in scrollback", func(t *testing.T) {
		term, err := gostty.New(80, 10)
		if err != nil {
			t.Fatal(err)
		}
		defer term.Close()

		started := time.Now().Add(-10 * time.Second)
		s := &Session{
			spec:    Spec{ID: "claude-scroll", Agent: "claude", Cols: 80, Rows: 10},
			state:   protocol.StateRunning,
			started: started,
			term:    term,
			title:   "✳ Fix the build",
			screen:  &screenWatch{rules: claude.New().ScreenRules()},
		}

		_, _ = term.Write([]byte("────────────────────────────────────────────────\r\n MCP server \"github\" requests your input\r\n\r\n ❯ Accept\r\n   Decline\r\n\r\n Esc to cancel\r\n"))
		s.outputs.Add(1)
		t0 := started.Add(4 * time.Second)
		s.scanScreen(t0)
		if s.screen.state != detect.Blocked || pubOf(s).status != protocol.AgentWaiting {
			t.Fatalf("active mcp_elicitation: screen=%v status=%q, want blocked/%q", s.screen.state, pubOf(s).status, protocol.AgentWaiting)
		}

		for i := range 12 {
			_, _ = fmt.Fprintf(term, "⏺ Step %d complete.\r\n", i)
		}
		_, _ = term.Write([]byte("⏺ Done.\r\n────────────────────────────────────────────────\r\n❯ \r\n────────────────────────────────────────────────\r\n  ? for shortcuts"))
		s.outputs.Add(1)
		t1 := t0.Add(time.Second)
		s.scanScreen(t1)

		if s.screen.state != detect.Idle {
			t.Fatalf("scrolled mcp_elicitation: screen state = %v, want %v", s.screen.state, detect.Idle)
		}
		if got := pubOf(s).status; got != protocol.AgentIdle {
			t.Fatalf("scrolled mcp_elicitation: status = %q, want %q", got, protocol.AgentIdle)
		}
		if ok, _ := s.AtPrompt(); !ok {
			t.Fatal("scrolled mcp_elicitation kept AtPrompt false")
		}

		screen, _, ok := s.ScreenState()
		if !ok {
			t.Fatal("ScreenState() returned ok=false")
		}
		if strings.Contains(screen, "requests your input") {
			t.Fatalf("ScreenState() included scrollback:\n%s", screen)
		}
		if !strings.Contains(screen, "? for shortcuts") {
			t.Fatalf("ScreenState() missed active viewport:\n%s", screen)
		}
	})
}
