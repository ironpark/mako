package transcript

import (
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// goalTracker folds goal status events recorded in a conversation's log
// (agent.LogGoals), deduplicating by revision, verifying session ID match, and
// preventing delayed or out-of-order condition-less terminal markers from
// closing a replacement goal.
type goalTracker struct {
	seen             map[string]bool
	status           *protocol.GoalStatus
	activeOrdinal    int64
	hasActiveOrdinal bool
	activeAt         time.Time
}

// take applies ev if it belongs to sessionID and has not already been seen.
func (g *goalTracker) take(ev agent.GoalEvent, sessionID string) {
	if ev.SessionID == "" && sessionID != "" {
		ev.SessionID = sessionID
	}
	if sessionID != "" && ev.SessionID != sessionID {
		return
	}
	if ev.Revision == "" || ev.SessionID == "" {
		return
	}
	cond := strings.TrimSpace(ev.Condition)
	if cond == "" && !ev.Met {
		return
	}
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	if g.seen[ev.Revision] {
		return
	}
	g.seen[ev.Revision] = true

	source := ev.Source
	if source == "" {
		source = "claude"
	}
	observedAt := protocol.Time(ev.Timestamp)
	if ev.Met {
		if cond == "" {
			// Terminal completion/cancellation markers without an embedded
			// condition (e.g. agy) only fold an active goal for this session;
			// they never create a phantom inactive goal when none is active,
			// and delayed/out-of-order markers from before the active goal
			// cannot close a replacement goal.
			if !g.status.Active() {
				return
			}
			if curSess := g.status.GetSourceSessionId(); curSess != "" && ev.SessionID != curSess {
				return
			}
			if (ev.HasOrdinal && g.hasActiveOrdinal && ev.Ordinal <= g.activeOrdinal) ||
				(!ev.Timestamp.IsZero() && !g.activeAt.IsZero() && ev.Timestamp.Before(g.activeAt)) {
				return
			}
			if ev.Source == "" && g.status.GetSource() != "" {
				source = g.status.GetSource()
			}
		}
		reason := protocol.GoalReasonCompleted
		if ev.Sentinel {
			reason = protocol.GoalReasonCleared
		}
		g.status = &protocol.GoalStatus{
			Source:          source,
			Status:          protocol.GoalInactive,
			Reason:          reason,
			ObservedAt:      observedAt,
			SourceSessionId: ev.SessionID,
			SourceRevision:  ev.Revision,
		}
		g.activeOrdinal = 0
		g.hasActiveOrdinal = false
		g.activeAt = time.Time{}
		return
	}
	g.status = &protocol.GoalStatus{
		Source:          source,
		Status:          protocol.GoalActive,
		Text:            cond,
		ObservedAt:      observedAt,
		SourceSessionId: ev.SessionID,
		SourceRevision:  ev.Revision,
	}
	g.activeOrdinal = ev.Ordinal
	g.hasActiveOrdinal = ev.HasOrdinal
	g.activeAt = ev.Timestamp
}

// snapshot returns a defensive copy of the latest observed goal state, or nil
// when no goal event has been seen in the log.
func (g *goalTracker) snapshot() *protocol.GoalStatus {
	return proto.CloneOf(g.status)
}
