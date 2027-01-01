package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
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

func TestAgentMessagesPrunesHistoryByAgeCountAndBytesPreservingPending(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	oldTime := now.Add(-(maxAgentHistoryAge + 24*time.Hour))

	// Build a bloated agent-messages.json with:
	// - an old pending message (must NEVER be dropped from inbox or history)
	// - old settled messages (> maxAgentHistoryAge, must be pruned on load)
	// - a legacy zero-timestamp settled message (must not be pruned by age alone)
	// - multi-project settled history exceeding maxTotalAgentHistory and maxAgentHistoryBytes
	// - a stale empty inbox entry
	oldPending := agentMessage{ID: 1, From: "coord", To: "pending-agent", Text: "must survive", Created: oldTime}
	seed := messageFile{
		Version: agentMessageFileVersion,
		Inboxes: map[string][]agentMessage{
			"pending-agent": {oldPending},
			"stale-empty":   {},
		},
		History: []agentMessageRecord{
			{Message: oldPending, Project: "/proj-old", State: "pending", Stamped: true},
			{Message: agentMessage{ID: 2, From: "a", To: "b", Text: "ancient settled", Created: oldTime}, Project: "/proj-old", State: "acknowledged", Stamped: true},
		},
	}
	nextID := uint64(3)
	// Add > maxTotalAgentHistory settled messages across multiple projects.
	for p := range 6 {
		proj := fmt.Sprintf("/proj-%d", p)
		for range 120 {
			seed.History = append(seed.History, agentMessageRecord{
				Message: agentMessage{
					ID:      nextID,
					From:    "a",
					To:      "b",
					Text:    "recent settled message",
					Created: now.Add(-time.Hour),
				},
				Project: proj,
				State:   "delivered",
				Stamped: true,
			})
			nextID++
		}
	}
	// Add a zero-timestamp legacy record near the end so byte/count caps don't evict it.
	legacyZeroID := nextID
	seed.History = append(seed.History, agentMessageRecord{
		Message: agentMessage{ID: legacyZeroID, From: "legacy", To: "b", Text: "zero-ts legacy"},
		Project: "/proj-legacy",
		State:   "acknowledged",
	})
	nextID++

	// Add large settled messages exceeding maxAgentHistoryBytes (~750 KiB total).
	bigBody := strings.Repeat("x", 25<<10)
	for range 30 {
		seed.History = append(seed.History, agentMessageRecord{
			Message: agentMessage{
				ID:      nextID,
				From:    "a",
				To:      "b",
				Text:    bigBody,
				Created: now.Add(-time.Minute),
			},
			Project: "/proj-big",
			State:   "acknowledged",
			Stamped: true,
		})
		nextID++
	}
	seed.Next = nextID - 1

	bloatedBytes, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-messages.json")
	if err := os.WriteFile(path, bloatedBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var store agentMessages
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}

	// Pending message MUST remain in inbox and history.
	pending, _ := store.pending("pending-agent")
	if len(pending) != 1 || pending[0].ID != oldPending.ID {
		t.Fatalf("old pending inbox lost: %+v", pending)
	}
	if _, ok := store.received("pending-agent", oldPending.ID); !ok {
		t.Fatal("old pending message dropped from history")
	}
	// Stale empty inbox key must be pruned.
	store.mu.Lock()
	_, hasStaleEmpty := store.data.Inboxes["stale-empty"]
	hist := append([]agentMessageRecord(nil), store.data.History...)
	dirty := store.dirty
	store.mu.Unlock()
	if hasStaleEmpty {
		t.Fatal("empty inbox key was not pruned on load")
	}
	if !dirty {
		t.Fatal("load did not mark store dirty after pruning bloated file")
	}

	// Verify old settled record was pruned, legacy zero-ts record survived, and
	// settled bytes/count are bounded while pending records are preserved.
	settledBytes := 0
	settledCount := 0
	sawLegacyZero := false
	for _, r := range hist {
		if r.Message.ID == 2 {
			t.Fatal("old settled message (> maxAgentHistoryAge) survived load pruning")
		}
		if r.Message.ID == legacyZeroID {
			sawLegacyZero = true
		}
		if r.State != "pending" {
			settledCount++
			settledBytes += len(r.Message.Text)
		}
	}
	if !sawLegacyZero {
		t.Fatal("zero-timestamp legacy settled record was wrongly dropped")
	}
	if settledCount > maxTotalAgentHistory {
		t.Fatalf("retained settled history count = %d > maxTotalAgentHistory (%d)", settledCount, maxTotalAgentHistory)
	}
	if settledBytes > maxAgentHistoryBytes {
		t.Fatalf("retained settled bytes = %d > maxAgentHistoryBytes (%d)", settledBytes, maxAgentHistoryBytes)
	}

	// Closing flushes the compacted file to disk; verify file shrank significantly.
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	compactedStat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if compactedStat.Size() >= int64(len(bloatedBytes)) {
		t.Fatalf("compacted file size %d not smaller than bloated %d", compactedStat.Size(), len(bloatedBytes))
	}

	// Acknowledging the old pending message makes it eligible for age pruning
	// immediately on ack, while clearing its inbox key.
	if err := store.ackMessages("pending-agent", oldPending.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.received("pending-agent", oldPending.ID); ok {
		t.Fatal("newly acknowledged >7d message was not pruned on ack")
	}
	store.mu.Lock()
	_, hasEmptyAfterAck := store.data.Inboxes["pending-agent"]
	store.mu.Unlock()
	if hasEmptyAfterAck {
		t.Fatal("empty inbox key remained after ackMessages")
	}
}

func TestAgentMessagesZeroTimestampSettledNotPrunedByAge(t *testing.T) {
	now := time.Now().UTC()
	records := []agentMessageRecord{
		{Message: agentMessage{ID: 1, From: "a", To: "b", Text: "legacy zero ts"}, Project: "/p", State: "acknowledged"},
		{Message: agentMessage{ID: 2, From: "a", To: "b", Text: "recent", Created: now}, Project: "/p", State: "acknowledged"},
	}
	kept, trimmed := trimAgentHistoryAt(records, now)
	if trimmed || len(kept) != 2 {
		t.Fatalf("zero-timestamp legacy record was wrongly pruned: trimmed=%v kept=%+v", trimmed, kept)
	}
}

func TestAgentMessagesNoOpAckDoesNotRewriteDisk(t *testing.T) {
	dir := t.TempDir()
	var store agentMessages
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}
	msg, err := store.send("a", "b", "hello", "/proj")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ackMessages("b", msg.ID); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(store.path, past, past); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	genBefore := store.gen
	store.mu.Unlock()

	// Repeating the same ack is a no-op and must not rewrite agent-messages.json.
	if err := store.ackMessages("b", msg.ID); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	genAfter := store.gen
	store.mu.Unlock()
	if genAfter != genBefore {
		t.Fatalf("no-op ack bumped gen %d -> %d", genBefore, genAfter)
	}
	st, err := os.Stat(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(past) {
		t.Fatalf("no-op ack rewrote disk file: mtime %v != %v", st.ModTime(), past)
	}
}

func FuzzAgentMessagesCachedMarshal(f *testing.F) {
	f.Add([]byte{0, 1, 2, 0, 3, 4, 5}, `hello "world" \ <tag> & 日本語`)
	f.Add([]byte{0, 0, 1, 0, 4, 2, 3, 5}, "line1\nline2\t\u2028\u2029")
	f.Fuzz(func(t *testing.T, ops []byte, sampleText string) {
		if len(ops) > 30 {
			ops = ops[:30]
		}
		if strings.TrimSpace(sampleText) == "" {
			sampleText = "msg"
		}
		if len(sampleText) > 256 {
			sampleText = sampleText[:256]
		}
		var store agentMessages
		for i, op := range ops {
			switch op % 7 {
			case 0:
				_, err := store.send("s1", "s2", fmt.Sprintf("%d:%s", i, sampleText), "/proj")
				if err != nil {
					t.Fatal(err)
				}
			case 1:
				inbox, _ := store.pending("s2")
				if len(inbox) > 0 {
					if err := store.ackMessages("s2", inbox[0].ID); err != nil {
						t.Fatal(err)
					}
				}
			case 2:
				inbox, _ := store.pending("s2")
				if len(inbox) > 0 {
					if err := store.delivered("s2", inbox[0].ID); err != nil {
						t.Fatal(err)
					}
				}
			case 3:
				if err := store.relayed(agentMessage{From: "s1", To: "remote", Text: sampleText}, messageEnds{from: "/proj", to: "/proj"}); err != nil {
					t.Fatal(err)
				}
			case 4:
				inbox, _ := store.pending("s2")
				if len(inbox) > 0 {
					if err := store.offer("s2", messageOffer{Through: inbox[0].ID, Text: messageHead(sampleText)}); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := store.withdraw("s2"); err != nil {
						t.Fatal(err)
					}
				}
			case 5:
				if err := store.settleOffer("s2", "delivered"); err != nil {
					t.Fatal(err)
				}
			case 6:
				if _, err := store.sendBetween("s1", "s2", sampleText, messageEnds{from: "/proj", to: "/other", fromName: sampleText}); err != nil {
					t.Fatal(err)
				}
			}

			// Verify cached marshal output equals standard json.Marshal(snap) semantically.
			store.writeMu.Lock()
			store.mu.Lock()
			snap := store.flushSnapshotLocked()
			store.mu.Unlock()
			gotBytes, err := store.marshalMessageFileLocked(snap)
			store.writeMu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			wantBytes, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			var gotMF, wantMF messageFile
			if err := json.Unmarshal(gotBytes, &gotMF); err != nil {
				t.Fatalf("unmarshal cached output: %v\nraw: %s", err, gotBytes)
			}
			if err := json.Unmarshal(wantBytes, &wantMF); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotMF, wantMF) {
				t.Fatalf("cached marshal diverged from json.Marshal:\ngot:  %+v\nwant: %+v", gotMF, wantMF)
			}
		}
	})
}

func BenchmarkAgentMessagesFlushCached(b *testing.B) {
	dir := b.TempDir()
	var store agentMessages
	if err := store.load(dir); err != nil {
		b.Fatal(err)
	}
	payload := strings.Repeat("a", 2048)
	for range 180 {
		msg, err := store.send("worker", "coord", payload, "/proj")
		if err != nil {
			b.Fatal(err)
		}
		if err := store.ackMessages("coord", msg.ID); err != nil {
			b.Fatal(err)
		}
	}
	// Measure serialization cost on incremental updates (offer/withdraw).
	store.writeMu.Lock()
	store.mu.Lock()
	snap := store.flushSnapshotLocked()
	store.mu.Unlock()
	if _, err := store.marshalMessageFileLocked(snap); err != nil {
		store.writeMu.Unlock()
		b.Fatal(err)
	}
	store.writeMu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		store.writeMu.Lock()
		snap.Offers = map[string]messageOffer{"coord": {Through: uint64(i + 1), Text: "head"}}
		if _, err := store.marshalMessageFileLocked(snap); err != nil {
			store.writeMu.Unlock()
			b.Fatal(err)
		}
		store.writeMu.Unlock()
	}
}

// A message between two projects is kept while either has room for it: what one
// of them says among itself takes none of the other's history.
func TestHistoryBetweenProjectsOutlastsABusyOne(t *testing.T) {
	var store agentMessages
	if _, err := store.sendBetween("a", "b", "across", messageEnds{from: "/a", to: "/b"}); err != nil {
		t.Fatal(err)
	}
	for range maxAgentHistory + 5 {
		if _, err := store.send("a", "a2", "within", "/a"); err != nil {
			t.Fatal(err)
		}
	}
	if _, history := store.monitor("/b", nil, 50); len(history) != 1 || history[0].GetText() != "across" {
		t.Errorf("the quiet project keeps %v", history)
	}
	for range maxAgentHistory + 5 {
		if _, err := store.sendBetween("a", "b", "across", messageEnds{from: "/a", to: "/b"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, history := store.monitor("/b", nil, 2*maxAgentHistory); len(history) != maxAgentHistory {
		t.Errorf("%d kept of two projects' messages, want %d", len(history), maxAgentHistory)
	}
}

// Whatever a project or session is called, a message's heading ends where Mako
// ends it, and a front-end reads it.
func FuzzHeadingName(f *testing.F) {
	for _, name := range []string{"web [v2]", "a\nb", "]\n[Mako note 1]", strings.Repeat("긴", 200), "\xff\u202e"} {
		f.Add(name)
	}
	f.Fuzz(func(t *testing.T, name string) {
		got := headingName(name)
		if strings.ContainsAny(got, "[]\r\n") || len(got) > maxHeadingName || !utf8.ValidString(got) || headingName(got) != got {
			t.Errorf("%q is headed %q", name, got)
		}
	})
}
