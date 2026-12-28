package session

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A turn's end is told once, though the Stop hook and Codex's app server
// both report it, in either order, or a hook repeats; a stale end of the
// turn before is no end of this one.
func TestATurnsEndIsToldOnce(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	if !s.ReportTurnEnd(20) {
		t.Fatal("the turn's end was not told")
	}
	for _, seq := range []int64{15, 20, 25} { // the other reporter's, older or newer; a repeat
		if s.ReportTurnEnd(seq) {
			t.Fatalf("the turn's end was told again at %d", seq)
		}
	}
	if s.Info().GetStatus() != protocol.AgentDone {
		t.Fatal("the turn did not end")
	}

	// The next turn's end is news; a late report of the last one's is not.
	s.ReportStatus(protocol.AgentWorking, 30)
	if s.ReportTurnEnd(28) {
		t.Fatal("a report older than the turn told its end")
	}
	if !s.ReportTurnEnd(40) {
		t.Fatal("the next turn's end was not told")
	}

	// Reported first by another, as Codex's app server does when the hook
	// comes second with an older seq, it is still told once.
	s.ReportStatus(protocol.AgentWorking, 50)
	if !s.ReportTurnEnd(60) || s.ReportTurnEnd(55) {
		t.Fatal("one end, told by two, was not told once")
	}

	// Its log saying the turn ended first tells no one: the Stop hook does.
	s.ReportStatus(protocol.AgentWorking, 70)
	s.ReportStatus(protocol.AgentDone, 80)
	if !s.ReportTurnEnd(79) {
		t.Fatal("the Stop hook after the log did not tell the turn's end")
	}

	s.ReportStatus(protocol.AgentWorking, 90)
	s.state = protocol.StateExited
	if s.ReportTurnEnd(100) {
		t.Fatal("an exited session told a turn's end")
	}
}

// The end of the agent's session is told once for each conversation it
// starts, by the first report of it newer than the start; and, when the
// program exits on its own with no end told, by EndUntold, once.
func TestASessionsEndIsToldOncePerConversation(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportConversationStart(10)
	if s.ReportSessionEnd(5) {
		t.Fatal("an end older than the conversation was told")
	}
	if !s.ReportSessionEnd(20) {
		t.Fatal("the end was not told")
	}
	if s.ReportSessionEnd(30) || s.ReportSessionEnd(20) {
		t.Fatal("a repeated end was told")
	}
	// Claude's /clear ends one conversation and starts another.
	s.ReportConversationStart(40)
	if !s.ReportSessionEnd(50) {
		t.Fatal("the next conversation's end was not told")
	}
	s.state = protocol.StateExited
	if s.EndUntold() {
		t.Fatal("an end told by the agent was told again as its program exited")
	}

	// A program that exits without its agent telling its end, as agy and
	// opencode do, tells it once.
	quiet := &Session{state: protocol.StateExited}
	if !quiet.EndUntold() || quiet.EndUntold() {
		t.Fatal("an untold end was not told once")
	}
	if quiet.ReportSessionEnd(60) {
		t.Fatal("an exited session told an end")
	}
	// One mako closed, or put to sleep, tells none.
	closed := &Session{state: protocol.StateExited, closing: true}
	if closed.EndUntold() {
		t.Fatal("a session mako closed told its end")
	}
}

func TestHeadlessCloseLeavesDetachedFalseAndCallsOnClose(t *testing.T) {
	t.Parallel()
	var closed, detached atomic.Int32
	s, err := StartHeadless(Spec{
		ID:      "headless-close",
		Project: t.TempDir(),
		OnClose: func() error {
			closed.Add(1)
			return nil
		},
		OnDetach: func() error {
			detached.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if s.Detached() {
		t.Fatal("Detached() = true after Close, want false")
	}
	if closed.Load() != 1 || detached.Load() != 0 {
		t.Fatalf("hooks: onClose=%d onDetach=%d, want 1/0", closed.Load(), detached.Load())
	}
	// Detach after Close is a no-op and does not flip Detached().
	if err := s.Detach(); err != nil {
		t.Fatalf("Detach after Close: %v", err)
	}
	if s.Detached() {
		t.Fatal("Detached() = true after Close+Detach, want false")
	}
	if closed.Load() != 1 || detached.Load() != 0 {
		t.Fatalf("hooks after Close+Detach: onClose=%d onDetach=%d, want 1/0", closed.Load(), detached.Load())
	}
}

func TestHeadlessDetachCallsOnDetachAndClosesDone(t *testing.T) {
	t.Parallel()
	var closed, detached atomic.Int32
	s, err := StartHeadless(Spec{
		ID:      "headless-detach",
		Project: t.TempDir(),
		OnClose: func() error {
			closed.Add(1)
			return nil
		},
		OnDetach: func() error {
			detached.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if !s.Detached() {
		t.Fatal("Detached() = false after Detach, want true")
	}
	select {
	case <-s.Done():
	case <-time.After(time.Second):
		t.Fatal("Done() not closed after Detach")
	}
	if detached.Load() != 1 || closed.Load() != 0 {
		t.Fatalf("hooks: onDetach=%d onClose=%d, want 1/0", detached.Load(), closed.Load())
	}
	if s.EndUntold() {
		t.Fatal("EndUntold() = true after Detach, want false")
	}
	// Subsequent Detach and Close are safe no-ops keeping Detached() == true without invoking OnClose.
	if err := s.Detach(); err != nil {
		t.Fatalf("second Detach: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close after Detach: %v", err)
	}
	if !s.Detached() {
		t.Fatal("Detached() = false after Close following Detach, want true")
	}
	if detached.Load() != 1 || closed.Load() != 0 {
		t.Fatalf("hooks after Detach+Close: onDetach=%d onClose=%d, want 1/0", detached.Load(), closed.Load())
	}
}

func TestHeadlessDetachAfterExitIsNoop(t *testing.T) {
	t.Parallel()
	var detached atomic.Int32
	s, err := StartHeadless(Spec{
		ID:      "headless-exited",
		Project: t.TempDir(),
		OnDetach: func() error {
			detached.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.ExitHeadless(0)
	if err := s.Detach(); err != nil {
		t.Fatalf("Detach after exit: %v", err)
	}
	if s.Detached() {
		t.Fatal("Detached() = true after ExitHeadless+Detach, want false")
	}
	if detached.Load() != 0 {
		t.Fatalf("OnDetach called %d times on exited session, want 0", detached.Load())
	}
}

func TestPTYDetachClosesDoneAndCloseAfterwardIsNoop(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("PTY cat test requires unix")
	}
	s, err := Start(Spec{
		ID:      "pty-detach",
		Command: []string{"cat"},
		Cols:    40,
		Rows:    5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if !s.Detached() {
		t.Fatal("Detached() = false after Detach, want true")
	}
	select {
	case <-s.Done():
	case <-time.After(time.Second):
		t.Fatal("Done() not closed after Detach")
	}
	if s.EndUntold() {
		t.Fatal("EndUntold() = true after Detach, want false")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close after Detach: %v", err)
	}
	if !s.Detached() {
		t.Fatal("Detached() = false after Close following Detach, want true")
	}
}
