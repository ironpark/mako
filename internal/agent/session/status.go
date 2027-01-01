package session

import (
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's status is made in one place. What tells of the agent only
// records its evidence: its hooks (ReportStatus, ordered by when each ran),
// its log (ReportActivity, by when each record was written), its approvals,
// its subagents, its screen (scanScreen) and its terminal's progress
// (feed). Then recomputeLocked works out from all of it what the agent is
// doing, and publishes that, numbered, when it changed. Reading a status
// changes nothing: what time alone changes, work gone quiet or a subagent
// whose hooks fell silent, a timer recomputes, and announces as any other
// change.
//
// The hooks, the log and the daemon's own observations are ordered on one
// clock, the wall clock of the session's node, which runs them all. Of
// them, the newest report says what the agent reported; an end of work
// the terminal or the screen showed, or the quiet after a minute, refuses
// work reported from before it; then, over what was reported:
//
//  1. an ended session has no status;
//  2. an approval held for the user is waiting;
//  3. a dialog the screen shows, since the reports last said anything, is
//     waiting; work it shows outright for a second since they said a turn
//     ended, or asked, is working; an agent never reported on is what its
//     screen shows;
//  4. a turn reported done or idle while its subagents work, or other work
//     it left that another turn is to follow, is working;
//  5. otherwise what was reported.

// published is what recomputeLocked last made of a session's evidence.
type published struct {
	status        protocol.AgentStatus
	at            time.Time
	approval      string                  // the ID of the approval held, "" for none
	authError     *protocol.AuthError     // active provider auth failure, nil for none
	programStatus *protocol.ProgramStatus // effective OSC 7501 status, nil for none

	// seq numbers the changes to status, approval, and authError; attention
	// is the seq of the last that asks for the user: a turn done, unless a
	// quiet one (ReportPrompt), a request for an answer, or a provider
	// authentication failure. seen is the
	// attention the user has looked at, as a front-end says with See. A
	// front-end shows the session unread while attention is past seen, and
	// tells the user of each attention it had not seen before.
	seq, attention, seen uint64

	turns  uint64 // turns ended: work that went idle or done
	inTurn bool   // at work since the last turn ended
}

// turnLocked works out whether the agent itself is on a turn, whatever its
// subagents do, and names one that begins by when. One that waits for the user
// amid a turn is on that still. It reports whether that changed.
func (s *Session) turnLocked(now time.Time) bool {
	own, _ := s.deriveLocked(now, false)
	switch on := protocol.AtWork(own) || own == protocol.AgentWaiting && s.turn != 0; {
	case on == (s.turn != 0):
		return false
	case on:
		s.turn = uint64(now.UnixNano())
	default:
		s.turn = 0
	}
	return true
}

// timeTick is how often a running session's status is recomputed for
// what time alone changes.
const timeTick = time.Second

// watchTime recomputes the status as time passes, until the agent exits,
// for a session whose screen is not read: watchScreen, which recomputes on
// every reading, does it for the rest.
func (s *Session) watchTime() {
	t := time.NewTicker(timeTick)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case now := <-t.C:
			s.maybeRefreshTUIActions(now)
			s.mu.Lock()
			if s.state == protocol.StateRunning {
				s.recomputeLocked(now)
			}
			s.unlockLifecycle(nil)
		}
	}
}

// recomputeLocked works out the status from the evidence, as of now, and
// publishes it, announced, when it changed.
func (s *Session) recomputeLocked(now time.Time) {
	previous := s.pub.status
	s.updatePublishedLocked(now)
	if previous != s.pub.status && !s.progSuppressAttention && s.lifecycleWantedLocked(LifecycleStatus) {
		s.pendingLifecycle = append(s.pendingLifecycle, LifecycleEvent{Kind: LifecycleStatus, PreviousStatus: previous, Session: s.infoLocked()})
	}
	s.announceDetachedLocked()
}

func (s *Session) updatePublishedLocked(now time.Time) {
	s.updateChildrenLocked(now)
	// The ends of turns no report told of, latched, so that a redraw after
	// cannot revive them: the prompt the screen shows, and work reported,
	// then a minute without a word or a redraw.
	if s.screen != nil {
		s.screenEndsTurnLocked(now)
	}
	if !s.headless && !s.agentsWorking && protocol.AtWork(s.status) && now.Sub(s.LastOutput()) > staleWork && now.Sub(s.statusAt) > staleWork {
		s.endWorkLocked(now)
	}
	// If a CLI program reported OSC 7501 working and then exited or was
	// interrupted without sending clear/done, expire its stale working status
	// after the same inactivity window used for agent turns.
	if !s.headless && !s.hasAgentDriverLocked() && s.progStatus != nil && s.progStatus.GetState() == osc7501.StateWorking &&
		now.Sub(s.LastOutput()) > staleWork && now.Sub(protocol.TimeOf(s.progStatus.GetUpdatedAt())) > staleWork {
		s.progTracker.Reset()
		s.progStatus = nil
	}
	turned := s.turnLocked(now)
	status, at := s.deriveLocked(now, true)
	approval := s.shownApprovalLocked(status).GetId()
	authErr := s.authError
	progStatus := s.progStatus
	if s.state == protocol.StateExited {
		authErr = nil
		progStatus = nil
	}
	p := &s.pub
	if status == p.status && approval == p.approval && authErrorEqual(authErr, p.authError) && programStatusEqual(progStatus, p.programStatus) {
		p.at = at // renewed evidence of the same: no change to tell
		if turned {
			s.changedLocked()
		}
		return
	}
	prev, prevApproval, prevAuthErr, prevProg := p.status, p.approval, p.authError, p.programStatus
	p.status, p.at, p.approval, p.authError, p.programStatus = status, at, approval, authErr, proto.CloneOf(progStatus)
	p.seq++
	if works := protocol.AtWork(status); works != protocol.AtWork(prev) {
		s.worked, s.workSince = s.workedLocked(now), time.Time{}
		if works {
			s.workSince = now
		}
	}
	switch {
	case protocol.AtWork(status):
		// A finished job was an earlier turn's: the agent is at another now.
		if j := s.jobProgress; !p.inTurn && j != nil && j.GetDone() >= j.GetTotal() {
			s.jobProgress = nil
		}
		if !p.inTurn && !s.progSuppressAttention { // not one a replay shows again
			s.workLocked(WorkBegan)
		}
		p.inTurn = true
		if p.seen >= p.attention {
			s.notice = nil
		}
	case status != protocol.AgentWaiting && p.inTurn:
		p.turns++
		p.inTurn = false
	}
	// Idle is also what is left of a turn that was canceled, or of the
	// conversation, except where only the screen or the program tells: there
	// it ends the turn they told of, not one cut short before.
	if !s.progSuppressAttention && status != prev && (status == protocol.AgentDone || status == protocol.AgentIdle && s.status == "" && s.workBegun) {
		s.workLocked(WorkEnded)
	}
	authAttention := authErr != nil && !authErrorEqual(authErr, prevAuthErr)
	progAttention := !s.progSuppressAttention && !s.hasAgentDriverLocked() && s.isProgramAttentionChangeLocked(progStatus, prevProg, now)
	if !s.progSuppressAttention {
		approvalAttention := approval != "" && approval != prevApproval
		if asks := approvalAttention || (status == protocol.AgentWaiting && prev != protocol.AgentWaiting); asks ||
			status == protocol.AgentDone && prev != protocol.AgentDone && !s.quietTurn ||
			status == protocol.AgentError && prev != protocol.AgentError ||
			authAttention || progAttention {
			p.attention = p.seq
			s.hushed = nil
			if progAttention {
				s.progLastAttentionAt = now
			}
			// A new status/approval/auth/program attention event supersedes any earlier
			// notice so subsequent finished turns do not keep displaying stale text.
			s.notice = nil
		}
	}
	if !protocol.AtWork(status) {
		s.owed = false
		if s.quietTurn { // it ended, or asked the user
			if status == protocol.AgentDone {
				s.hushed = append(s.hushed, hushedTurn{after: s.quietAfter, end: s.restAt})
				if len(s.hushed) > maxHushedTurns {
					s.hushed = s.hushed[len(s.hushed)-maxHushedTurns:]
				}
			}
			s.quietTurn = false
		}
	}
	s.changedLocked()
}

// authErrorEqual compares two AuthErrors by their user-visible classification
// and guidance, ignoring DetectedAt so duplicate reports of the same failure
// do not spam state_seq or attention notifications.
func authErrorEqual(a, b *protocol.AuthError) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetKind() == b.GetKind() &&
		a.GetProvider() == b.GetProvider() &&
		a.GetSummary() == b.GetSummary() &&
		a.GetGuidance() == b.GetGuidance() &&
		a.GetCommand() == b.GetCommand()
}

// programStatusEqual compares two ProgramStatus messages by their user-visible
// fields, ignoring UpdatedAt and Seq so duplicate OSC 7501 reports do not spam
// state_seq or attention notifications.
func programStatusEqual(a, b *protocol.ProgramStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetState() == b.GetState() &&
		a.GetId() == b.GetId() &&
		a.GetKind() == b.GetKind() &&
		a.GetApp() == b.GetApp() &&
		a.GetTitle() == b.GetTitle() &&
		a.GetMessage() == b.GetMessage() &&
		a.GetProgress() == b.GetProgress()
}

// programStatusAttentionEqual ignores Progress in addition to UpdatedAt/Seq so
// progress updates on a blocked record do not re-trigger attention notifications.
func programStatusAttentionEqual(a, b *protocol.ProgramStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetState() == b.GetState() &&
		a.GetId() == b.GetId() &&
		a.GetKind() == b.GetKind() &&
		a.GetApp() == b.GetApp() &&
		a.GetTitle() == b.GetTitle() &&
		a.GetMessage() == b.GetMessage()
}

// programAttentionCooldown throttles repeated same-state OSC 7501 attention
// notifications (e.g. a test runner emitting many done/error records in a burst)
// while still notifying immediately on state transitions or blocked-kind changes.
const programAttentionCooldown = 5 * time.Second

func (s *Session) isProgramAttentionChangeLocked(cur, prev *protocol.ProgramStatus, now time.Time) bool {
	if cur == nil {
		return false
	}
	switch cur.GetState() {
	case osc7501.StateBlocked, osc7501.StateDone, osc7501.StateError:
		if programStatusAttentionEqual(cur, prev) {
			return false
		}
		// State entry/transition or blocked kind change always notifies immediately.
		if prev == nil || cur.GetState() != prev.GetState() {
			return true
		}
		if cur.GetState() == osc7501.StateBlocked && cur.GetKind() != prev.GetKind() {
			return true
		}
		// Repeated records within the same attention state are rate-limited.
		return s.progLastAttentionAt.IsZero() || now.Sub(s.progLastAttentionAt) >= programAttentionCooldown
	default:
		return false
	}
}

func programAgentStatus(state string) protocol.AgentStatus {
	switch state {
	case osc7501.StateWorking:
		return protocol.AgentWorking
	case osc7501.StateBlocked:
		return protocol.AgentWaiting
	case osc7501.StateDone:
		return protocol.AgentDone
	case osc7501.StateError:
		return protocol.AgentError
	case osc7501.StateIdle:
		return protocol.AgentIdle
	default:
		return ""
	}
}

// deriveLocked is what the evidence says the agent is doing, and since
// when, by the order at the head of this file; its subagents, and the work
// it left, left out unless subagents.
func (s *Session) deriveLocked(now time.Time, subagents bool) (protocol.AgentStatus, time.Time) {
	switch {
	case s.state == protocol.StateExited:
		return "", s.statusAt
	case s.approval != nil:
		return protocol.AgentWaiting, s.statusAt
	}
	if status, at, ok := s.screenStatusLocked(now); ok {
		return status, at
	}
	if subagents && (s.agentsWorking || s.held.seq != 0) && s.status != protocol.AgentWaiting && !protocol.AtWork(s.status) {
		return protocol.AgentWorking, s.statusAt
	}
	if s.status == "" && !s.hasAgentDriverLocked() && s.progStatus != nil {
		return programAgentStatus(s.progStatus.GetState()), protocol.TimeOf(s.progStatus.GetUpdatedAt())
	}
	return s.status, s.statusAt
}

// See records that the user has looked at the session's attention up to
// seq, as a front-end showing it says, and reports whether that is news.
// A seq past the attention is taken as the attention: the user saw what
// there was.
func (s *Session) See(seq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq = min(seq, s.pub.attention)
	if seq <= s.pub.seen {
		return false
	}
	s.pub.seen = seq
	if s.pub.seen >= s.pub.attention {
		s.notice = nil
	}
	s.changedLocked()
	return true
}

// MarkAttention records a daemon-initiated event on the session (such as a
// background Auto-fix dispatch) as needing the user's attention so open and
// newly opened windows surface it in Needs You until viewed.
func (s *Session) MarkAttention() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	s.markAttentionLocked()
}

func (s *Session) markAttentionLocked() {
	s.pub.seq++
	s.pub.attention = s.pub.seq
	s.changedLocked()
}
