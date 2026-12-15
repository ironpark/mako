package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAgentMessagesSurviveReconnectAndRestart(t *testing.T) {
	dir := t.TempDir()
	var store agentMessages
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}
	first, err := store.send("a", "b", "review this", "/project")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.send("b", "a", "result", "/project")
	if err != nil || second.ID <= first.ID {
		t.Fatalf("sequence: %+v %v", second, err)
	}
	for range 2 {
		got, err := store.read(t.Context(), "b", 0, 0, 10, 0)
		if err != nil || len(got) != 1 || got[0] != first {
			t.Fatalf("replayed messages: %v %v", got, err)
		}
	}
	var restored agentMessages
	if err := restored.load(dir); err != nil {
		t.Fatal(err)
	}
	got, err := restored.read(t.Context(), "b", 0, 0, 1, 0)
	if err != nil || len(got) != 1 || got[0].ID != first.ID || got[0].Text != first.Text {
		t.Fatalf("restored %v %v", got, err)
	}
	if _, err := restored.read(t.Context(), "b", 0, first.ID, 10, 0); err != nil {
		t.Fatal(err)
	}
	var acknowledged agentMessages
	if err := acknowledged.load(dir); err != nil {
		t.Fatal(err)
	}
	got, err = acknowledged.read(t.Context(), "b", 0, 0, 10, 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("acknowledged messages survived: %v %v", got, err)
	}
	got, err = acknowledged.read(t.Context(), "a", 0, 0, 10, 0)
	if err != nil || len(got) != 1 || got[0].ID != second.ID {
		t.Fatal("acknowledging one inbox changed another")
	}
}

func TestAgentMessagesWaitCancelAndBackpressure(t *testing.T) {
	var store agentMessages
	result := make(chan []agentMessage, 1)
	go func() { msgs, _ := store.read(t.Context(), "b", 0, 0, 10, time.Second); result <- msgs }()
	if _, err := store.send("a", "b", "hello", "/project"); err != nil {
		t.Fatal(err)
	}
	select {
	case msgs := <-result:
		if len(msgs) != 1 || msgs[0].Text != "hello" {
			t.Fatal(msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting inbox did not wake")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.read(ctx, "empty", 0, 0, 10, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	for i := 1; i < maxAgentInbox; i++ {
		if _, err := store.send("a", "b", "fill", "/project"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.send("a", "b", "overflow", "/project"); err == nil {
		t.Fatal("full inbox silently dropped a message")
	}
	if _, err := store.read(t.Context(), "b", 0, 1, 10, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.send("a", "b", "room again", "/project"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentMessageWriteFailureDoesNotConsumeIDs(t *testing.T) {
	var store agentMessages
	store.path = filepath.Join(t.TempDir(), "missing", "messages.json")
	if _, err := store.send("a", "b", "failed", "/project"); err == nil {
		t.Fatal("missing storage accepted a message")
	}
	if store.data.Next != 0 || len(store.data.Inboxes) != 0 {
		t.Fatal("failed write mutated the mailbox")
	}
}

func TestAgentMessagesConcurrentSendsHaveUniqueIDs(t *testing.T) {
	var store agentMessages
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, err := store.send("a", "b", "message", "/project"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	got, err := store.read(t.Context(), "b", 0, 0, 100, 0)
	if err != nil || len(got) != 50 {
		t.Fatalf("messages %d %v", len(got), err)
	}
	for i, msg := range got {
		if msg.ID != uint64(i+1) {
			t.Fatalf("unordered IDs: %v", got)
		}
	}
}

func TestAgentMessagesAsyncCoalescedFlushAndClose(t *testing.T) {
	dir := t.TempDir()
	var store agentMessages
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.start(ctx)

	var wg sync.WaitGroup
	for g := range 5 {
		wg.Go(func() {
			for range 10 {
				if _, err := store.send("a", "b", "burst", "/proj"); err != nil {
					t.Error(err)
				}
				if g == 0 {
					_, _ = store.monitor("/proj", map[string]bool{"b": true}, 50)
				}
			}
		})
	}
	wg.Wait()

	// Acknowledge first 20 messages asynchronously, then close to flush deterministically.
	if _, err := store.read(t.Context(), "b", 0, 20, 50, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	var restored agentMessages
	if err := restored.load(dir); err != nil {
		t.Fatal(err)
	}
	got, err := restored.read(t.Context(), "b", 0, 0, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 30 {
		t.Fatalf("restored inbox len = %d, want 30", len(got))
	}
	if restored.data.Next != 50 {
		t.Fatalf("restored Next = %d, want 50", restored.data.Next)
	}
}

func TestAgentMessagesSyncFlushDoesNotHoldMuDuringWrite(t *testing.T) {
	dir := t.TempDir()
	var store agentMessages
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.start(ctx)

	// Hold writeMu (simulating an in-flight disk fsync) and verify send + monitor
	// complete immediately without blocking on disk I/O.
	store.writeMu.Lock()
	var completed atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := store.send("a", "b", "non-blocking", "/proj"); err != nil {
			t.Error(err)
		}
		_, _ = store.monitor("/proj", map[string]bool{"b": true}, 10)
		completed.Store(true)
	}()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		store.writeMu.Unlock()
		t.Fatal("async send/monitor blocked while writeMu was held")
	}
	store.writeMu.Unlock()
	if !completed.Load() {
		t.Fatal("send/monitor did not complete")
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "agent-messages.json")); err != nil {
		t.Fatalf("expected agent-messages.json after close: %v", err)
	}
}

func TestAgentMessagesPostCloseFallsBackToSync(t *testing.T) {
	dir := t.TempDir()
	var store agentMessages
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.start(ctx)
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	store.mu.Lock()
	asyncAfterClose := store.async
	store.mu.Unlock()
	if asyncAfterClose {
		t.Fatal("store.async should be false after close()")
	}

	// Post-close send must persist synchronously to disk immediately.
	if _, err := store.send("a", "b", "post-close", "/proj"); err != nil {
		t.Fatal(err)
	}
	var restored agentMessages
	if err := restored.load(dir); err != nil {
		t.Fatal(err)
	}
	got, err := restored.read(t.Context(), "b", 0, 0, 10, 0)
	if err != nil || len(got) != 1 || got[0].Text != "post-close" {
		t.Fatalf("post-close synchronous persistence failed: got=%+v err=%v", got, err)
	}
}

func TestAgentMessagesReadHistoryScopingAndPagination(t *testing.T) {
	var store agentMessages
	m1, err := store.send("worker-1", "coord", "first delivered", "/proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.delivered("coord", m1.ID); err != nil {
		t.Fatal(err)
	}
	m2, err := store.send("worker-2", "coord", "uncertain reply", "/proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.deliveredUncertain("coord", m2.ID); err != nil {
		t.Fatal(err)
	}
	// Unrelated conversation in the same project must never leak to coord.
	if _, err := store.send("worker-1", "worker-2", "private between workers", "/proj-a"); err != nil {
		t.Fatal(err)
	}
	// Message sent BY coord (outbound).
	mOut, err := store.send("coord", "worker-1", "please review", "/proj-a")
	if err != nil {
		t.Fatal(err)
	}
	// Message addressed to coord in another project (blocked by allow predicate).
	mForeign, err := store.send("other-proj-peer", "coord", "cross-project secret", "/proj-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.delivered("coord", mForeign.ID); err != nil {
		t.Fatal(err)
	}
	// Still-pending message to coord.
	mPending, err := store.send("worker-3", "coord", "still pending", "/proj-a")
	if err != nil {
		t.Fatal(err)
	}

	allowProjA := func(rec agentMessageRecord) bool {
		return rec.Project == "" || rec.Project == "/proj-a"
	}

	// Default history query (incoming only, all states) recovers delivered, uncertain, and pending.
	got, hasMore := store.readHistory("coord", 0, 50, false, nil, allowProjA)
	if hasMore {
		t.Fatal("unexpected hasMore=true")
	}
	if len(got) != 3 {
		t.Fatalf("got %d messages, want 3: %+v", len(got), got)
	}
	if got[0].ID != m1.ID || got[0].State != "delivered" || got[1].ID != m2.ID || got[1].State != "uncertain" || got[2].ID != mPending.ID || got[2].State != "pending" {
		t.Fatalf("unexpected history records: %+v", got)
	}

	// State filter: delivered + uncertain only.
	states, err := parseMessageStateFilter("delivered, uncertain")
	if err != nil {
		t.Fatal(err)
	}
	filtered, _ := store.readHistory("coord", 0, 50, false, states, allowProjA)
	if len(filtered) != 2 || filtered[0].ID != m1.ID || filtered[1].ID != m2.ID {
		t.Fatalf("filtered delivered,uncertain = %+v", filtered)
	}

	// includeSent=true includes coord's outbound message but still excludes worker-1 -> worker-2 and /proj-b.
	withSent, _ := store.readHistory("coord", 0, 50, true, nil, allowProjA)
	if len(withSent) != 4 || withSent[2].ID != mOut.ID {
		t.Fatalf("withSent = %+v", withSent)
	}

	// Pagination with limit=2 and after cursor.
	page1, more1 := store.readHistory("coord", 0, 2, false, nil, allowProjA)
	if !more1 || len(page1) != 2 || page1[0].ID != m1.ID || page1[1].ID != m2.ID {
		t.Fatalf("page1 = (%+v, more=%v)", page1, more1)
	}
	page2, more2 := store.readHistory("coord", page1[len(page1)-1].ID, 2, false, nil, allowProjA)
	if more2 || len(page2) != 1 || page2[0].ID != mPending.ID {
		t.Fatalf("page2 = (%+v, more=%v)", page2, more2)
	}

	// History reads are strictly read-only: pending inbox must remain untouched.
	pending, _ := store.pending("coord")
	if len(pending) != 1 || pending[0].ID != mPending.ID {
		t.Fatalf("pending inbox mutated by history read: %+v", pending)
	}
}

func FuzzParseMessageStateFilter(f *testing.F) {
	f.Add("")
	f.Add("all")
	f.Add("delivered,uncertain")
	f.Add("PENDING, acknowledged")
	f.Add("delivered,all")
	f.Add("delivered,")
	f.Add("unknown")
	f.Fuzz(func(t *testing.T, raw string) {
		states, err := parseMessageStateFilter(raw)
		if err != nil {
			return
		}
		for k, v := range states {
			if !v || !validMessageStates[k] {
				t.Fatalf("parseMessageStateFilter(%q) returned invalid key %q=%v", raw, k, v)
			}
		}
	})
}
