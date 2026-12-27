package session

import (
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// backgroundSettle is how long an agent must have said that nothing it
// started runs any more before the turn it left is over: the turn it takes
// once a task ends begins a moment after.
const backgroundSettle = 5 * time.Second

// backgroundHold is how long at most a turn is held for the work it left, so
// that a build or a test run ends with the turn that reads its result. Work
// that goes on for longer may never end, as a server's does not: the turn is
// over then, and one the agent takes yet is told of as its own.
const backgroundHold = 2 * time.Minute

// heldTurn is a turn that ended, but for another of the agent's own to follow:
// once work it left running ends, or on messages its hook replied with. Until
// that one ends the agent is at work, though it takes a prompt meanwhile.
type heldTurn struct {
	seq   int64     // of the report of its end, 0 for none
	since time.Time // when it ended, or the agent last worked since
	quiet time.Time // since when it has said none does, zero while it has not
}

// hushedTurn is a turn whose end did not ask for the user, of the reports
// after after and up to end. At most maxHushedTurns are kept until attention
// advances.
type hushedTurn struct{ after, end int64 }

const maxHushedTurns = 8

// openQuestion is a question the agent asked of the user with a tool, which
// the end of its call, callID, answers.
type openQuestion struct {
	open   bool
	callID string
}

// ReportTurnHeld is a report that the agent ended its turn, and is to take
// another of its own: no end to tell of yet. It says whether it is one
// AwaitBackground is to follow.
func (s *Session) ReportTurnHeld(seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state == protocol.StateExited || seq <= max(s.turnAt, s.lastTurnEnd, s.held.seq) {
		return false
	}
	s.held = heldTurn{seq: seq, since: time.Now()}
	if !s.reportStatusLocked(protocol.AgentDone, seq) {
		s.recomputeLocked(time.Now())
	}
	if !s.quietTurn && protocol.AtWork(s.pub.status) {
		s.owed = true
	}
	return true
}

// ReportBackground is what the agent, idle, says of the work it started.
func (s *Session) ReportBackground(running bool, seq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.held.seq == 0 || seq <= s.held.seq:
	case running:
		s.held.quiet = time.Time{}
	case s.held.quiet.IsZero():
		s.held.quiet = time.Now()
	}
}

// AwaitBackground waits for the turn ReportTurnHeld was told of at seq, and
// says whether it is over with no turn having followed: the work it left was
// stopped, or went on for backgroundHold. It is false once another report took
// the turn's place, and when the agent exited.
func (s *Session) AwaitBackground(seq int64) bool {
	t := time.NewTicker(timeTick)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return false
		case now := <-t.C:
			if over, held := s.backgroundOver(seq, now); over || !held {
				return over
			}
		}
	}
}

func (s *Session) backgroundOver(seq int64, now time.Time) (over, held bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || s.held.seq != seq {
		return false, false
	}
	if protocol.AtWork(s.status) || s.status == protocol.AgentWaiting || s.agentsWorking {
		return false, true
	}
	quiet := !s.held.quiet.IsZero() && now.Sub(s.held.quiet) >= backgroundSettle
	return quiet || now.Sub(s.held.since) >= backgroundHold, true
}

// ReportQuestion is a report that the agent asks the user a question with the
// tool call callID, and waits. What else it says meanwhile, that a tool runs,
// is of this one: only the call's end, or the turn's, answers it.
func (s *Session) ReportQuestion(callID string, seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	// A heartbeat that ran after the call may have come in before it. The
	// end of the turn is what a late question must not reopen.
	if s.state == protocol.StateExited || seq <= s.workEndedAt || (seq <= s.statusSeq && !protocol.AtWork(s.status)) ||
		(s.approval != nil && !s.approvalDetached) {
		return false
	}
	s.question = openQuestion{open: true, callID: callID}
	s.status, s.statusAt = protocol.AgentWaiting, time.Now()
	s.statusSeq = max(s.statusSeq, seq)
	s.recomputeLocked(s.statusAt)
	return true
}

// ReportAnswered is a report that the tool call callID ended: the question it
// asked, if any, waits no more. ReportToolDone, which follows, says what the
// agent does then.
func (s *Session) ReportAnswered(callID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.question.callID == callID {
		s.question = openQuestion{}
	}
}
