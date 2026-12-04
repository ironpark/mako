package session

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSessionLifecycleTurnEndWithUnchangedStatus(t *testing.T) {
	s := &Session{spec: Spec{ID: "session"}, headless: true, state: protocol.StateRunning}
	// A running subagent keeps the displayed status working between turns.
	s.ReportSubagent("", "child", true, time.Now().UnixNano())
	var ids []string
	s.spec.OnLifecycleEvent = func(ev LifecycleEvent) {
		// A consumer can re-enter the session, including while a turn ends.
		if ev.Kind != LifecycleTurnCompleted || ev.Session.GetId() != s.ID() ||
			ev.Session.GetStatus() != protocol.AgentWorking || ev.Session.GetStatus() != s.Info().GetStatus() {
			t.Fatalf("unexpected event %+v", ev)
		}
		ids = append(ids, ev.TurnID)
	}
	for _, start := range []int64{10, 30} {
		s.ReportStatus(protocol.AgentWorking, start)
		s.ReportStatus(protocol.AgentDone, start+2) // the log reports completion first
		if !s.ReportTurnEnd(start+1) || s.ReportTurnEnd(start+1) || s.ReportTurnEnd(start+3) {
			t.Fatalf("turn starting at %d did not end exactly once", start)
		}
	}
	if !slices.Equal(ids, []string{"10", "30"}) {
		t.Fatalf("turn IDs %v", ids)
	}
}

func TestSessionLifecycleAcceptedApprovalAndStatus(t *testing.T) {
	s := &Session{spec: Spec{ID: "session"}, headless: true, state: protocol.StateRunning}
	var events []LifecycleEvent
	s.spec.OnLifecycleEvent = func(ev LifecycleEvent) {
		if s.Info().GetStatus() != ev.Session.GetStatus() {
			t.Fatalf("status at callback %q, event %q", s.Info().GetStatus(), ev.Session.GetStatus())
		}
		events = append(events, ev)
	}
	s.SetStatus(protocol.AgentWorking)
	seq := s.StatusWatermark() + 1
	s.ReportToolStatus(protocol.AgentWaiting, seq)
	s.ReportToolStatus(protocol.AgentWaiting, seq+1)
	approval := &protocol.Approval{Id: "ask-42", Tool: "Bash"}
	if _, ok := s.BeginApproval(seq, approval); ok {
		t.Fatal("accepted stale approval")
	}
	if _, ok := s.BeginApproval(seq+1, approval); !ok {
		t.Fatal("refused current approval")
	}
	if s.ReportToolDone(seq + 2) {
		t.Fatal("a tool displaced the held approval")
	}
	if len(events) != 3 || events[0].Kind != LifecycleStatus || events[1].Kind != LifecycleStatus ||
		events[1].PreviousStatus != protocol.AgentWorking || events[1].Session.GetStatus() != protocol.AgentWaiting {
		t.Fatalf("status events %+v", events)
	}
	if ev := events[2]; ev.Kind != LifecycleApprovalRequested || ev.ApprovalID != "ask-42" || ev.ApprovalTool != "Bash" {
		t.Fatalf("approval event %+v", ev)
	}
	var lastID string
	for range 2 {
		if _, _, ok := s.HoldApproval(&protocol.Approval{Tool: "Read"}); !ok {
			t.Fatal("refused bridge approval")
		}
		ev := events[len(events)-1]
		if ev.Kind != LifecycleApprovalRequested || ev.ApprovalTool != "Read" || ev.ApprovalID == "" || ev.ApprovalID == lastID {
			t.Fatalf("anonymous approval event %+v", ev)
		}
		lastID = ev.ApprovalID
	}
}
