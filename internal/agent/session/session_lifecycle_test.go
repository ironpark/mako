package session

import (
	"github.com/ironpark/mako/internal/agent/detect"
	"slices"
	"testing"
	"testing/synctest"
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

func TestSessionLifecycleEndOnlyTurns(t *testing.T) {
	s := &Session{headless: true, state: protocol.StateRunning}
	var ids []string
	s.spec.OnLifecycleEvent = func(ev LifecycleEvent) {
		if ev.Kind == LifecycleTurnCompleted {
			ids = append(ids, ev.TurnID)
		}
	}
	for _, seq := range []int64{10, 10, 20, 10, 20, 30} {
		s.ReportTurnEnd(seq)
	}
	if !slices.Equal(ids, []string{"10", "20", "30"}) {
		t.Fatalf("turn IDs %v", ids)
	}
}

func TestSessionLifecycleScreenAndTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		events := make(chan LifecycleEvent, 3)
		s := &Session{state: protocol.StateRunning, started: now.Add(-screenGrace), done: make(chan struct{}), spec: Spec{OnLifecycleEvent: func(ev LifecycleEvent) { events <- ev }}}
		s.screen = &screenWatch{scanned: true, visible: true, state: detect.Working, at: now}
		s.scanScreen(now)
		ev := <-events
		if ev.Kind != LifecycleStatus || ev.Session.GetStatus() != protocol.AgentWorking {
			t.Fatalf("screen event %+v", ev)
		}
		s.screen = nil
		s.status, s.statusAt = protocol.AgentWorking, now.Add(-staleWork)
		s.lastOutput.Store(s.statusAt.UnixNano())
		go s.watchTime()
		defer close(s.done)
		time.Sleep(timeTick)
		synctest.Wait()
		select {
		case ev := <-events:
			if ev.Kind != LifecycleStatus || ev.PreviousStatus != protocol.AgentWorking || ev.Session.GetStatus() != protocol.AgentIdle {
				t.Fatalf("timer event %+v", ev)
			}
		default:
			t.Fatal("timer transition missing")
		}
	})
}
