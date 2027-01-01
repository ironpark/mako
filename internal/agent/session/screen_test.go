//go:build unix

package session

import (
	"testing"
	"time"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A turn's end the screen only suggests is confirmed before it is taken;
// one it shows outright, or work, is taken at once.
func TestTheScreensTurnEndIsConfirmed(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

	// The agent waits on that dialog, and not on a card beside its work.
	if _, err := s.HoldDetachedApproval(&protocol.Approval{Id: "card"}); err != nil || s.Info().GetApproval() != nil || s.Info().GetDialog() == nil {
		t.Fatalf("a detached card stands before the dialog: %v", s.Info())
	}
	// An approval over the dialog does not lose it, though the screen stays as
	// it is, and so is not read again.
	seq, _, _ := s.HoldApproval(&protocol.Approval{Id: "tool"})
	s.readDialogLocked()
	if s.Info().GetDialog() != nil || s.Info().GetApproval().GetId() != "tool" {
		t.Fatalf("the approval does not stand before the dialog: %v", s.Info())
	}
	s.FinishApproval(seq, "tool", protocol.AgentWorking)
	if s.Info().GetApproval() != nil || s.Info().GetDialog() == nil {
		t.Fatalf("a card stands before the dialog the screen shows still: %v", s.Info())
	}
	s.screen.state = detect.Idle
	s.readDialogLocked()
	if s.Info().GetApproval().GetId() != "card" {
		t.Fatal("the card did not come back once the dialog was gone")
	}
}

func TestEncodeKeysEncodesSpace(t *testing.T) {
	t.Parallel()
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
