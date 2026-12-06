package session

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestTaskSourceEpochGuardAndChangedWakeup proves:
//  1. ReportBridgeTasks immediately wakes both Session.Changed() and Spec.OnChange
//     when tasks change, and is a no-op when tasks are unchanged.
//  2. Delayed snapshots from an older bridge epoch cannot overwrite a newer
//     bridge epoch or a log fallback after ReleaseTaskBridge.
//  3. Log ReportTasks is ignored while a bridge owns task authority, and resumes
//     working once ReleaseTaskBridge hands authority back to log.
//  4. Mismatched conversation IDs are rejected atomically under s.mu.
func TestTaskSourceEpochGuardAndChangedWakeup(t *testing.T) {
	var onChangeCalls atomic.Int32
	s, err := StartHeadless(Spec{
		ID:       "task-epoch-sess",
		NodeID:   "node-1",
		Agent:    "codex",
		Project:  t.TempDir(),
		OnChange: func() { onChangeCalls.Add(1) },
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	s.SetConversation("conv-1", "/tmp/conv-1.jsonl")

	// Initially log is authoritative.
	changed := s.Changed()
	s.ReportTasks("conv-1", []*protocol.BackgroundTask{{Id: "log-1", Command: "tail -f", Running: true, Started: time.Now().Unix() + 10}})
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("ReportTasks did not wake Session.Changed()")
	}
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-1" {
		t.Fatalf("initial log tasks = %+v, want [log-1]", got)
	}

	// Bind bridge epoch 1: clears stale log tasks and wakes Changed() + OnChange.
	beforeOnChange := onChangeCalls.Load()
	changed = s.Changed()
	epoch1 := s.BindTaskBridge()
	if epoch1 == 0 {
		t.Fatal("BindTaskBridge returned epoch 0")
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("BindTaskBridge clearing stale tasks did not wake Session.Changed()")
	}
	if onChangeCalls.Load() <= beforeOnChange {
		t.Fatal("BindTaskBridge did not invoke OnChange")
	}
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("tasks after BindTaskBridge = %+v, want empty", got)
	}

	// Log reports must be ignored while bridge owns authority.
	s.ReportTasks("conv-1", []*protocol.BackgroundTask{{Id: "log-ignored", Command: "ignored", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("log tasks leaked while bridge owned authority: %+v", got)
	}

	// Bridge report with wrong conversation ID must be rejected.
	s.ReportBridgeTasks("conv-other", epoch1, []*protocol.BackgroundTask{{Id: "wrong-conv", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("bridge tasks with wrong convID were committed: %+v", got)
	}

	// Valid bridge report commits and wakes BOTH Changed() and OnChange.
	beforeOnChange = onChangeCalls.Load()
	changed = s.Changed()
	task1 := []*protocol.BackgroundTask{{Id: "bg-1", Command: "sleep 60", Running: true, Started: 100}}
	s.ReportBridgeTasks("conv-1", epoch1, task1)
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("ReportBridgeTasks did not wake Session.Changed()")
	}
	if onChangeCalls.Load() <= beforeOnChange {
		t.Fatal("ReportBridgeTasks did not invoke OnChange")
	}
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bg-1" {
		t.Fatalf("bridge tasks = %+v, want [bg-1]", got)
	}

	// Identical bridge report must NOT fire spurious Changed().
	changed = s.Changed()
	s.ReportBridgeTasks("conv-1", epoch1, []*protocol.BackgroundTask{{Id: "bg-1", Command: "sleep 60", Running: true, Started: 100}})
	select {
	case <-changed:
		t.Fatal("identical ReportBridgeTasks unexpectedly woke Session.Changed()")
	default:
	}

	// Simulate bridge restart / replacement: BindTaskBridge allocates epoch2 > epoch1.
	epoch2 := s.BindTaskBridge()
	if epoch2 <= epoch1 {
		t.Fatalf("epoch2 (%d) <= epoch1 (%d)", epoch2, epoch1)
	}
	// Delayed snapshot from epoch1 must NOT commit under epoch2.
	s.ReportBridgeTasks("conv-1", epoch1, []*protocol.BackgroundTask{{Id: "stale-epoch1", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("stale epoch1 snapshot overwrote epoch2: %+v", got)
	}

	// Epoch2 commits cleanly.
	s.ReportBridgeTasks("conv-1", epoch2, []*protocol.BackgroundTask{{Id: "bg-2", Command: "watch", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bg-2" {
		t.Fatalf("epoch2 tasks = %+v, want [bg-2]", got)
	}

	// ReleaseTaskBridge with stale epoch1 must NOT affect epoch2.
	s.ReleaseTaskBridge(epoch1)
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bg-2" {
		t.Fatalf("stale ReleaseTaskBridge(epoch1) disturbed epoch2: %+v", got)
	}

	// ReleaseTaskBridge(epoch2) returns authority to log and clears stale bridge tasks.
	changed = s.Changed()
	s.ReleaseTaskBridge(epoch2)
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("ReleaseTaskBridge(epoch2) did not wake Session.Changed()")
	}
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("tasks after ReleaseTaskBridge = %+v, want empty", got)
	}

	// Delayed epoch2 snapshot arriving after release must NOT overwrite log tasks.
	s.ReportTasks("conv-1", []*protocol.BackgroundTask{{Id: "log-2", Command: "npm test", Running: true, Started: time.Now().Unix() + 10}})
	s.ReportBridgeTasks("conv-1", epoch2, []*protocol.BackgroundTask{{Id: "late-epoch2", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-2" {
		t.Fatalf("late bridge snapshot overwrote log tasks: %+v", got)
	}
}
