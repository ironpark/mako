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
	t.Parallel()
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

// TestTaskSetConversationHygieneAndReportBridgeTasksGuard verifies:
//  1. ReportBridgeTasks rejects a non-empty convID when s.conversationID is
//     still unbound ("") or bound to a different conversation ID.
//  2. SetConversation to a different non-empty conversation ID clears stale
//     tasks (both bridge- and log-sourced) and wakes Session.Changed() + OnChange
//     only when tasks actually changed.
//  3. SetConversation with the same conversation ID (e.g. path update) does not
//     clear tasks or wake listeners spuriously.
func TestTaskSetConversationHygieneAndReportBridgeTasksGuard(t *testing.T) {
	t.Parallel()
	var onChangeCalls atomic.Int32
	s, err := StartHeadless(Spec{
		ID:       "task-conv-hygiene",
		NodeID:   "node-1",
		Agent:    "codex",
		Project:  t.TempDir(),
		OnChange: func() { onChangeCalls.Add(1) },
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)

	epoch := s.BindTaskBridge()

	// Unbound session (conversationID == "") must reject non-empty convID.
	s.ReportBridgeTasks("conv-1", epoch, []*protocol.BackgroundTask{{Id: "unbound-rejected", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("unbound session accepted non-empty convID bridge tasks: %+v", got)
	}

	// Bind conv-1 and report matching bridge tasks.
	s.SetConversation("conv-1", "/tmp/conv-1.jsonl")
	s.ReportBridgeTasks("conv-1", epoch, []*protocol.BackgroundTask{{Id: "bg-1", Command: "sleep 30", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bg-1" {
		t.Fatalf("tasks after matching conv-1 report = %+v, want [bg-1]", got)
	}

	// Mismatched convID must be rejected and preserve existing tasks.
	s.ReportBridgeTasks("conv-other", epoch, []*protocol.BackgroundTask{{Id: "wrong-conv", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bg-1" {
		t.Fatalf("mismatched convID mutated tasks: %+v", got)
	}

	// Updating path for the same conversation ID must not clear tasks or fire Changed().
	changed := s.Changed()
	s.SetConversation("conv-1", "/tmp/conv-1-moved.jsonl")
	select {
	case <-changed:
		t.Fatal("same-conversation SetConversation unexpectedly woke Session.Changed()")
	default:
	}
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bg-1" {
		t.Fatalf("same-conversation SetConversation cleared tasks: %+v", got)
	}

	// Switching to a different non-empty conversation ID clears stale tasks and wakes Changed() + OnChange.
	beforeOnChange := onChangeCalls.Load()
	changed = s.Changed()
	s.SetConversation("conv-2", "/tmp/conv-2.jsonl")
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("SetConversation clearing stale tasks did not wake Session.Changed()")
	}
	if onChangeCalls.Load() <= beforeOnChange {
		t.Fatal("SetConversation clearing stale tasks did not invoke OnChange")
	}
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("tasks after switching to conv-2 = %+v, want empty", got)
	}

	// Late report for old conv-1 on the same epoch must be rejected now that conv-2 is bound.
	s.ReportBridgeTasks("conv-1", epoch, []*protocol.BackgroundTask{{Id: "late-conv-1", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("late conv-1 report committed after switch to conv-2: %+v", got)
	}

	// Switching when tasks are already empty must not fire a spurious Changed().
	changed = s.Changed()
	s.SetConversation("conv-3", "/tmp/conv-3.jsonl")
	select {
	case <-changed:
		t.Fatal("SetConversation with empty tasks unexpectedly woke Session.Changed()")
	default:
	}

	// Log-sourced tasks are also cleared when switching to a new non-empty conversation ID.
	s.ReleaseTaskBridge(epoch)
	s.ReportTasks("conv-3", []*protocol.BackgroundTask{{Id: "log-3", Command: "tail -f", Running: true, Started: time.Now().Unix() + 10}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-3" {
		t.Fatalf("log tasks for conv-3 = %+v, want [log-3]", got)
	}
	changed = s.Changed()
	s.SetConversation("conv-4", "/tmp/conv-4.jsonl")
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("SetConversation clearing stale log tasks did not wake Session.Changed()")
	}
	if got := s.Info().GetTasks(); len(got) != 0 {
		t.Fatalf("log tasks after switching to conv-4 = %+v, want empty", got)
	}
}

func TestTaskDynamicSessionCapMaskIncludesCapGoal(t *testing.T) {
	t.Parallel()
	if DynamicSessionCapMask&protocol.CapGoal == 0 {
		t.Fatalf("DynamicSessionCapMask (%#x) does not include protocol.CapGoal (%#x)", DynamicSessionCapMask, protocol.CapGoal)
	}
	s, err := StartHeadless(Spec{
		ID:      "cap-goal-sess",
		NodeID:  "node-1",
		Agent:   "codex",
		Project: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)

	changed := s.Changed()
	s.SetDynamicCaps(protocol.CapGoal)
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("SetDynamicCaps(CapGoal) did not wake Session.Changed()")
	}
	if got := s.Info().GetCaps(); got&protocol.CapGoal == 0 {
		t.Fatalf("Info().GetCaps() = %#x, want CapGoal (%#x) set", got, protocol.CapGoal)
	}
}
