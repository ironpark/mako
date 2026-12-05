package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/wire/ompview"
)

type ompSubagentTransportFunc func(context.Context, string, any, time.Duration) (json.RawMessage, error)

func (f ompSubagentTransportFunc) Call(ctx context.Context, command string, params any, timeout time.Duration) (json.RawMessage, error) {
	return f(ctx, command, params, timeout)
}

func assertOMPSubagentArchiveInvariant(t *testing.T, s *ompRPCSubagentsState) {
	t.Helper()
	s.mu.Lock()
	if len(s.archives) > ompSubagentArchiveLimit {
		s.mu.Unlock()
		t.Fatalf("archive length %d exceeds cap %d", len(s.archives), ompSubagentArchiveLimit)
	}
	inArchive := make(map[string]struct{}, len(s.archives))
	for _, id := range s.archives {
		if _, dup := inArchive[id]; dup {
			s.mu.Unlock()
			t.Fatalf("duplicate id %q in s.archives", id)
		}
		inArchive[id] = struct{}{}
		row, ok := s.rows[id]
		if !ok {
			s.mu.Unlock()
			t.Fatalf("archived id %q missing from s.rows", id)
		}
		if !row.archived {
			s.mu.Unlock()
			t.Fatalf("id %q in s.archives has row.archived=false (status=%q)", id, row.view.Status)
		}
		if row.view.Status.Active() {
			s.mu.Unlock()
			t.Fatalf("archived id %q has active status %q", id, row.view.Status)
		}
	}
	for id, row := range s.rows {
		_, archived := inArchive[id]
		if row.archived != archived {
			s.mu.Unlock()
			t.Fatalf("invariant violation for id %q: row.archived=%t, id∈s.archives=%t (status=%q)", id, row.archived, archived, row.view.Status)
		}
		if row.archived == row.view.Status.Active() {
			s.mu.Unlock()
			t.Fatalf("status/archive mismatch for id %q: row.archived=%t, status=%q", id, row.archived, row.view.Status)
		}
	}
	wantCount := len(s.rows)
	s.mu.Unlock()

	listed := s.list()
	if len(listed) != wantCount {
		t.Fatalf("list() returned %d rows, want %d", len(listed), wantCount)
	}
	seenIDs := make(map[string]struct{}, len(listed))
	seenRuns := make(map[string]struct{}, len(listed))
	for _, row := range listed {
		if _, dup := seenIDs[row.ID]; dup {
			t.Fatalf("list() returned duplicate ID %q", row.ID)
		}
		seenIDs[row.ID] = struct{}{}
		if _, dup := seenRuns[row.Run]; dup {
			t.Fatalf("list() returned duplicate Run %q", row.Run)
		}
		seenRuns[row.Run] = struct{}{}
	}
}

func makeSubagentProgress(fields map[string]any) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		out[k] = raw
	}
	return out
}

func TestOMPSubagentArchiveIsScopedToItsBridge(t *testing.T) {
	first, second := &ompRPCBridge{}, &ompRPCBridge{}
	start := omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Status:      omprpc.SubagentLifecycleStatusStarted,
		SessionFile: omprpc.Ptr("first/Worker.jsonl"),
	}
	event := func(b *ompRPCBridge, p omprpc.SubagentLifecyclePayload) {
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentLifecycleEvent{Payload: p}})
	}
	event(first, start)
	other := start
	other.SessionFile = omprpc.Ptr("second/Worker.jsonl")
	event(second, other)
	ref := first.subagents.list()[0].SubagentRef
	finished := start
	finished.Status = omprpc.SubagentLifecycleStatusCompleted
	event(first, finished)
	rows := first.subagents.list()
	if len(rows) != 1 || rows[0].Status != ompview.SubagentCompleted || !rows[0].Transcript || rows[0].SubagentRef != ref {
		t.Fatalf("completed child cannot be revisited: %+v", rows)
	}

	input, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.ompSubagentsAction(context.Background(), "messages", input); err == nil {
		t.Fatal("a different RPC session could access the same-named child's transcript")
	}
	result, err := first.ompSubagentsAction(context.Background(), "cancel", input)
	if err != nil || result != (ompview.SubagentCancelResult{}) {
		t.Fatalf("canceling a completed child returned %v, %v", result, err)
	}
}

func TestOMPSubagentRerunWithNewSessionFileClearsArchive(t *testing.T) {
	b := &ompRPCBridge{}
	sendLifecycle := func(p omprpc.SubagentLifecyclePayload) {
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentLifecycleEvent{Payload: p}})
	}
	sendProgress := func(p omprpc.SubagentProgressPayload) {
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentProgressEvent{Payload: p}})
	}

	// First run completes and enters the archive.
	sendLifecycle(omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Index:       0,
		Status:      omprpc.SubagentLifecycleStatusStarted,
		SessionFile: omprpc.Ptr("run1/Worker.jsonl"),
	})
	firstRun := b.subagents.list()[0].Run
	sendLifecycle(omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Index:       0,
		Status:      omprpc.SubagentLifecycleStatusCompleted,
		SessionFile: omprpc.Ptr("run1/Worker.jsonl"),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)

	// Re-execute the same ID via a progress event carrying a new SessionFile.
	sendProgress(omprpc.SubagentProgressPayload{
		Index:       1,
		Agent:       "scout",
		SessionFile: omprpc.Ptr("run2/Worker.jsonl"),
		Progress: makeSubagentProgress(map[string]any{
			"id":          "Worker",
			"status":      "running",
			"description": "second execution",
			"toolCount":   2,
			"currentTool": "bash",
		}),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)

	rows := b.subagents.list()
	if len(rows) != 1 {
		t.Fatalf("expected 1 row without duplicates after re-run, got %d: %+v", len(rows), rows)
	}
	if rows[0].Status != ompview.SubagentRunning || rows[0].Run == firstRun || rows[0].Description != "second execution" {
		t.Fatalf("unexpected row after re-run: %+v (firstRun=%q)", rows[0], firstRun)
	}
	secondRun := rows[0].Run

	// Overflow the archive cap with other subagents; the active re-run must never be evicted.
	for i := range ompSubagentArchiveLimit + 5 {
		id := fmt.Sprintf("other-%d", i)
		file := fmt.Sprintf("run/%s.jsonl", id)
		sendLifecycle(omprpc.SubagentLifecyclePayload{
			ID:          id,
			Agent:       "scout",
			Index:       int64(i + 2),
			Status:      omprpc.SubagentLifecycleStatusStarted,
			SessionFile: omprpc.Ptr(file),
		})
		sendLifecycle(omprpc.SubagentLifecyclePayload{
			ID:          id,
			Agent:       "scout",
			Index:       int64(i + 2),
			Status:      omprpc.SubagentLifecycleStatusCompleted,
			SessionFile: omprpc.Ptr(file),
		})
	}
	assertOMPSubagentArchiveInvariant(t, &b.subagents)

	rows = b.subagents.list()
	if len(rows) != ompSubagentArchiveLimit+1 {
		t.Fatalf("expected %d rows (1 active + %d archived), got %d", ompSubagentArchiveLimit+1, ompSubagentArchiveLimit, len(rows))
	}
	if rows[0].ID != "Worker" || rows[0].Run != secondRun || rows[0].Status != ompview.SubagentRunning {
		t.Fatalf("active re-run row was evicted or corrupted: %+v", rows[0])
	}

	// Complete run 2 and re-start via lifecycle without a SessionFile yet; must not reuse run 2's Run or file.
	sendLifecycle(omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Index:       1,
		Status:      omprpc.SubagentLifecycleStatusCompleted,
		SessionFile: omprpc.Ptr("run2/Worker.jsonl"),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)

	sendLifecycle(omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Index:       2,
		Status:      omprpc.SubagentLifecycleStatusStarted,
		Description: omprpc.Ptr("third execution"),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)
	rows = b.subagents.list()
	if rows[0].ID != "Worker" || rows[0].Run == secondRun || rows[0].Transcript || rows[0].Status != ompview.SubagentRunning {
		t.Fatalf("lifecycle restart without SessionFile reused stale run: %+v", rows[0])
	}
}

func TestOMPSubagentLateProgressForArchivedRowIsIgnored(t *testing.T) {
	b := &ompRPCBridge{}
	sendLifecycle := func(p omprpc.SubagentLifecyclePayload) {
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentLifecycleEvent{Payload: p}})
	}
	sendProgress := func(p omprpc.SubagentProgressPayload) {
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentProgressEvent{Payload: p}})
	}

	sendLifecycle(omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Status:      omprpc.SubagentLifecycleStatusStarted,
		SessionFile: omprpc.Ptr("run1/Worker.jsonl"),
	})
	sendProgress(omprpc.SubagentProgressPayload{
		Agent:       "scout",
		SessionFile: omprpc.Ptr("run1/Worker.jsonl"),
		Progress: makeSubagentProgress(map[string]any{
			"id":          "Worker",
			"status":      "running",
			"toolCount":   3,
			"currentTool": "read",
		}),
	})
	sendLifecycle(omprpc.SubagentLifecyclePayload{
		ID:          "Worker",
		Agent:       "scout",
		Status:      omprpc.SubagentLifecycleStatusCompleted,
		Description: omprpc.Ptr("completed cleanly"),
		SessionFile: omprpc.Ptr("run1/Worker.jsonl"),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)
	want := b.subagents.list()[0]

	// Late progress with the SAME SessionFile must be ignored.
	sendProgress(omprpc.SubagentProgressPayload{
		Agent:       "scout",
		SessionFile: omprpc.Ptr("run1/Worker.jsonl"),
		Progress: makeSubagentProgress(map[string]any{
			"id":          "Worker",
			"status":      "running",
			"description": "stale running description",
			"toolCount":   9,
			"currentTool": "bash",
		}),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)
	if got := b.subagents.list()[0]; got != want {
		t.Fatalf("late progress with same SessionFile mutated archived row:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Late progress with an omitted SessionFile must also be ignored.
	sendProgress(omprpc.SubagentProgressPayload{
		Agent: "scout",
		Progress: makeSubagentProgress(map[string]any{
			"id":          "Worker",
			"status":      "running",
			"toolCount":   10,
			"currentTool": "edit",
		}),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)
	if got := b.subagents.list()[0]; got != want {
		t.Fatalf("late progress without SessionFile mutated archived row:\ngot:  %+v\nwant: %+v", got, want)
	}

	// A row archived via a terminal progress event must also ignore subsequent late progress.
	sendProgress(omprpc.SubagentProgressPayload{
		Agent:       "scout",
		SessionFile: omprpc.Ptr("run1/Worker2.jsonl"),
		Progress: makeSubagentProgress(map[string]any{
			"id":     "Worker2",
			"status": "failed",
		}),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)
	sendProgress(omprpc.SubagentProgressPayload{
		Agent:       "scout",
		SessionFile: omprpc.Ptr("run1/Worker2.jsonl"),
		Progress: makeSubagentProgress(map[string]any{
			"id":     "Worker2",
			"status": "running",
		}),
	})
	assertOMPSubagentArchiveInvariant(t, &b.subagents)
	var worker2 ompview.Subagent
	for _, row := range b.subagents.list() {
		if row.ID == "Worker2" {
			worker2 = row
		}
	}
	if worker2.Status != ompview.SubagentFailed {
		t.Fatalf("Worker2 status = %q, want %q", worker2.Status, ompview.SubagentFailed)
	}
}

func TestOMPSubagentLoadArchivesInactiveRowsByLastUpdate(t *testing.T) {
	newBridge := func(snapshots []omprpc.SubagentSnapshot) *ompRPCBridge {
		return &ompRPCBridge{
			commands: omprpc.Commands{Transport: ompSubagentTransportFunc(func(_ context.Context, command string, _ any, _ time.Duration) (json.RawMessage, error) {
				switch command {
				case "set_subagent_subscription":
					return json.RawMessage(`{"level":"progress"}`), nil
				case "get_subagents":
					raw, err := json.Marshal(map[string]any{"subagents": snapshots})
					if err != nil {
						return nil, err
					}
					return raw, nil
				default:
					return nil, fmt.Errorf("unexpected command %q", command)
				}
			})},
		}
	}

	t.Run("orders inactive snapshots by LastUpdate", func(t *testing.T) {
		b := newBridge([]omprpc.SubagentSnapshot{
			{
				ID:          "done-mid",
				Index:       3,
				Agent:       "scout",
				AgentSource: omprpc.AgentSourceBundled,
				Status:      omprpc.SubagentStatusCompleted,
				LastUpdate:  200,
				SessionFile: omprpc.Ptr("done-mid.jsonl"),
				Progress: makeSubagentProgress(map[string]any{
					"id":          "done-mid",
					"status":      "running", // stale progress status must not override completed snapshot
					"toolCount":   4,
					"currentTool": "grep",
				}),
			},
			{
				ID:          "active-b",
				Index:       2,
				Agent:       "scout",
				AgentSource: omprpc.AgentSourceBundled,
				Status:      omprpc.SubagentStatusRunning,
				LastUpdate:  500,
				SessionFile: omprpc.Ptr("active-b.jsonl"),
			},
			{
				ID:          "done-old",
				Index:       1,
				Agent:       "scout",
				AgentSource: omprpc.AgentSourceBundled,
				Status:      omprpc.SubagentStatusFailed,
				LastUpdate:  100,
				SessionFile: omprpc.Ptr("done-old.jsonl"),
			},
			{
				ID:          "done-new",
				Index:       0,
				Agent:       "scout",
				AgentSource: omprpc.AgentSourceBundled,
				Status:      omprpc.SubagentStatusAborted,
				LastUpdate:  300,
				SessionFile: omprpc.Ptr("done-new.jsonl"),
			},
			{
				ID:          "active-a",
				Index:       1,
				Agent:       "scout",
				AgentSource: omprpc.AgentSourceBundled,
				Status:      omprpc.SubagentStatusPending,
				LastUpdate:  50,
				SessionFile: omprpc.Ptr("active-a.jsonl"),
			},
		})
		if err := b.loadOMPSubagents(t.Context()); err != nil {
			t.Fatalf("loadOMPSubagents failed: %v", err)
		}
		assertOMPSubagentArchiveInvariant(t, &b.subagents)

		wantArchives := []string{"done-old", "done-mid", "done-new"}
		if !slices.Equal(b.subagents.archives, wantArchives) {
			t.Fatalf("archives = %v, want %v", b.subagents.archives, wantArchives)
		}
		rows := b.subagents.list()
		gotIDs := make([]string, len(rows))
		for i, r := range rows {
			gotIDs[i] = r.ID
		}
		wantIDs := []string{"active-a", "active-b", "done-new", "done-mid", "done-old"}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("list IDs = %v, want %v", gotIDs, wantIDs)
		}
		doneMid := rows[3]
		if doneMid.Status != ompview.SubagentCompleted || doneMid.ToolCalls != 4 || doneMid.Tool != "" || doneMid.Detail != "" {
			t.Fatalf("unexpected done-mid row: %+v", doneMid)
		}
	})

	t.Run("enforces archive cap evicting oldest LastUpdate and preserves live events", func(t *testing.T) {
		const extra = 10
		snapshots := make([]omprpc.SubagentSnapshot, 0, ompSubagentArchiveLimit+extra+2)
		snapshots = append(snapshots, omprpc.SubagentSnapshot{
			ID:          "snap-active",
			Index:       0,
			Agent:       "scout",
			AgentSource: omprpc.AgentSourceBundled,
			Status:      omprpc.SubagentStatusRunning,
			LastUpdate:  1,
			SessionFile: omprpc.Ptr("snap-active.jsonl"),
		})
		// Emit inactive snapshots in reverse LastUpdate order to verify sorting before capping.
		for i := ompSubagentArchiveLimit + extra - 1; i >= 0; i-- {
			snapshots = append(snapshots, omprpc.SubagentSnapshot{
				ID:          fmt.Sprintf("snap-%03d", i),
				Index:       int64(i + 1),
				Agent:       "scout",
				AgentSource: omprpc.AgentSourceBundled,
				Status:      omprpc.SubagentStatusCompleted,
				LastUpdate:  int64(1000 + i),
				SessionFile: omprpc.Ptr(fmt.Sprintf("snap-%03d.jsonl", i)),
			})
		}
		snapshots = append(snapshots, omprpc.SubagentSnapshot{
			ID:          "live-done",
			Index:       999,
			Agent:       "scout",
			AgentSource: omprpc.AgentSourceBundled,
			Status:      omprpc.SubagentStatusRunning, // stale compared to observed live completion
			LastUpdate:  9999,
			SessionFile: omprpc.Ptr("live-done.jsonl"),
		})

		b := newBridge(snapshots)
		// Simulate a forwarded lifecycle completion observed before GetSubagents finishes.
		b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentLifecycleEvent{Payload: omprpc.SubagentLifecyclePayload{
			ID:          "live-done",
			Agent:       "scout",
			Status:      omprpc.SubagentLifecycleStatusCompleted,
			Description: omprpc.Ptr("authoritative live event"),
			SessionFile: omprpc.Ptr("live-done.jsonl"),
		}}})

		if err := b.loadOMPSubagents(t.Context()); err != nil {
			t.Fatalf("loadOMPSubagents failed: %v", err)
		}
		assertOMPSubagentArchiveInvariant(t, &b.subagents)

		if len(b.subagents.archives) != ompSubagentArchiveLimit {
			t.Fatalf("archive len = %d, want %d", len(b.subagents.archives), ompSubagentArchiveLimit)
		}
		// Oldest extra+1 snapshots (snap-000 .. snap-010) must be evicted to keep live-done + 255 newest snapshots.
		if b.subagents.archives[0] != fmt.Sprintf("snap-%03d", extra+1) {
			t.Fatalf("oldest retained archive = %q, want %q", b.subagents.archives[0], fmt.Sprintf("snap-%03d", extra+1))
		}
		if b.subagents.archives[len(b.subagents.archives)-1] != "live-done" {
			t.Fatalf("newest retained archive = %q, want %q", b.subagents.archives[len(b.subagents.archives)-1], "live-done")
		}
		rows := b.subagents.list()
		if rows[0].ID != "snap-active" || rows[0].Status != ompview.SubagentRunning {
			t.Fatalf("active snapshot missing or misplaced: %+v", rows[0])
		}
		if rows[1].ID != "live-done" || rows[1].Status != ompview.SubagentCompleted || rows[1].Description != "authoritative live event" {
			t.Fatalf("live-done was overwritten or misplaced: %+v", rows[1])
		}
	})
}

func TestOMPSubagentStateTransitionInvariant(t *testing.T) {
	b := &ompRPCBridge{}
	rng := rand.New(rand.NewPCG(42, 99))
	ids := []string{"alpha", "beta", "gamma", "delta"}
	fileGen := make(map[string]int)
	lifecycleStatuses := []omprpc.SubagentLifecycleStatus{
		omprpc.SubagentLifecycleStatusStarted,
		omprpc.SubagentLifecycleStatusCompleted,
		omprpc.SubagentLifecycleStatusFailed,
		omprpc.SubagentLifecycleStatusAborted,
	}
	progressStatuses := []string{"pending", "running", "completed", "failed", "aborted"}

	for step := range 400 {
		id := ids[rng.IntN(len(ids))]
		var file *string
		switch rng.IntN(3) {
		case 0:
			// Reuse current session file.
			file = omprpc.Ptr(fmt.Sprintf("%s-run-%d.jsonl", id, fileGen[id]))
		case 1:
			// New session file (re-execution).
			fileGen[id]++
			file = omprpc.Ptr(fmt.Sprintf("%s-run-%d.jsonl", id, fileGen[id]))
		case 2:
			// Omitted session file.
			file = nil
		}
		if rng.IntN(2) == 0 {
			b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentLifecycleEvent{Payload: omprpc.SubagentLifecyclePayload{
				ID:          id,
				Agent:       "scout",
				Index:       int64(step),
				Status:      lifecycleStatuses[rng.IntN(len(lifecycleStatuses))],
				SessionFile: file,
			}}})
		} else {
			b.ompSubagentsEvent(omprpc.RpcServerFrame{Value: omprpc.SubagentProgressEvent{Payload: omprpc.SubagentProgressPayload{
				Index:       int64(step),
				Agent:       "scout",
				SessionFile: file,
				Progress: makeSubagentProgress(map[string]any{
					"id":        id,
					"status":    progressStatuses[rng.IntN(len(progressStatuses))],
					"toolCount": step,
				}),
			}}})
		}
		assertOMPSubagentArchiveInvariant(t, &b.subagents)
	}
}
