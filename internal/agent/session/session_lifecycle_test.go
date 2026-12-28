package session

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSessionLifecycleTurnEndWithUnchangedStatus(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestSessionProcessHooksOrdering(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell sleep fixture")
	}
	var mu sync.Mutex
	var events []string
	var upPIDs []int
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	s, err := Start(Spec{
		ID:      "hooks-order",
		NodeID:  "node-1",
		Agent:   "test",
		Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		OnProcessUp: func(pid int) {
			mu.Lock()
			upPIDs = append(upPIDs, pid)
			events = append(events, "up")
			mu.Unlock()
		},
		OnProcessDown: func() {
			record("down")
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	mu.Lock()
	if len(events) != 1 || events[0] != "up" || len(upPIDs) != 1 || upPIDs[0] != s.PID() {
		t.Fatalf("after Start: events=%v upPIDs=%v pid=%d", events, upPIDs, s.PID())
	}
	mu.Unlock()

	err = s.Restart(func(_ context.Context) ([]string, map[string]string, error) {
		record("prepare")
		return []string{"/bin/sh", "-c", "sleep 30"}, nil, nil
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}

	mu.Lock()
	// Verify: initial "up", then "down" strictly BEFORE "prepare", then second "up"
	// before Restart returns with the new PID.
	firstDown := slices.Index(events, "down")
	prepIdx := slices.Index(events, "prepare")
	lastUp := len(events) - 1
	for lastUp >= 0 && events[lastUp] != "up" {
		lastUp--
	}
	if firstDown < 0 || prepIdx < 0 || !(0 < firstDown && firstDown < prepIdx && prepIdx < lastUp) {
		t.Fatalf("invalid hook ordering during Restart: events=%v", events)
	}
	if len(upPIDs) != 2 || upPIDs[1] == 0 || upPIDs[1] == upPIDs[0] || upPIDs[1] != s.PID() {
		t.Fatalf("unexpected upPIDs=%v final s.PID()=%d", upPIDs, s.PID())
	}
	mu.Unlock()

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	if events[len(events)-1] != "down" {
		t.Fatalf("expected final down hook after Close, events=%v", events)
	}
	mu.Unlock()
}

// Each turn and each move to another conversation is told of as it begins,
// with the session free to be read, and not what follows within a turn.
func TestSessionTellsWhatItsAgentWorksOn(t *testing.T) {
	t.Parallel()
	s := &Session{headless: true, state: protocol.StateRunning}
	var told []WorkEvent
	s.spec.OnWork = func(ev WorkEvent) { s.Info(); told = append(told, ev) }
	expect := func(what string, want ...WorkEvent) {
		t.Helper()
		if !slices.Equal(told, want) {
			t.Fatalf("%s: told %v, want %v", what, told, want)
		}
		told = nil
	}
	s.SetConversation("first", "")
	expect("first conversation")
	s.SetStatus(protocol.AgentWorking)
	expect("a turn", WorkBegan)
	s.SetStatus(protocol.AgentWaiting)
	s.SetStatus(protocol.AgentWorking)
	s.SetStatus(protocol.AgentDone)
	expect("the same turn", WorkEnded)
	s.SetStatus(protocol.AgentWorking)
	s.SetStatus(protocol.AgentDone)
	expect("another turn", WorkBegan, WorkEnded)
	s.SetStatus(protocol.AgentWorking)
	s.SetStatus(protocol.AgentIdle)
	expect("a canceled turn", WorkBegan)
	s.SetConversation("first", "")
	expect("the same conversation")
	s.SetConversation("second", "")
	expect("another conversation", WorkMoved)
	s.SetStatus(protocol.AgentWorking)
	s.ReportSubagent("second", "child", true, time.Now().UnixNano())
	s.SetStatus(protocol.AgentDone)
	expect("a turn whose subagents go on", WorkBegan)
	s.ReportPrompt(false, s.StatusWatermark()+1)
	expect("a prompt meanwhile", WorkBegan)
	s.SetStatus(protocol.AgentDone)
	s.ReportSubagent("second", "child", false, time.Now().UnixNano())
	expect("the end of both", WorkEnded)
}

// Where only the screen tells, a session that is resumed first shows a prompt
// at rest, which is no end of the turn that was cut short before it.
func TestAResumedScreenEndsNoTurn(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	var told []WorkEvent
	s.spec.OnWork = func(ev WorkEvent) { told = append(told, ev) }
	shows := func(state detect.State) {
		s.mu.Lock()
		s.screen = &screenWatch{state: state, visible: true, at: time.Now()}
		s.recomputeLocked(time.Now())
		s.unlockLifecycle(nil)
	}
	shows(detect.Idle)
	if len(told) != 0 {
		t.Errorf("at rest from the start: told %v", told)
	}
	shows(detect.Working)
	shows(detect.Unknown)
	shows(detect.Idle)
	if want := []WorkEvent{WorkBegan, WorkEnded}; !slices.Equal(told, want) {
		t.Errorf("a turn: told %v, want %v", told, want)
	}
}
