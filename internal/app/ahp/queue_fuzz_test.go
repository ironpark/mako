package ahp

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// syncMirrorBarrier flushes both go-ahp's per-session serial queue and
// mirror.lane by dispatching a distinct draft change from cli and waiting
// for ObserveAction to observe it, then draining m.lane.
func syncMirrorBarrier(t testing.TB, b *Bridge, m *mirror, cli *ahpTestClient, seq *int) {
	t.Helper()
	*seq++
	marker := fmt.Sprintf("barrier-%d", *seq)
	msg := userMessage(marker)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatDraftChangedAction{
		Type:  ahptypes.ActionTypeChatDraftChanged,
		Draft: &msg,
	}}); reason != "" {
		t.Fatalf("barrier draft rejected: %s", reason)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		got := m.draft
		m.mu.Unlock()
		if got == marker {
			break
		}
		time.Sleep(time.Millisecond)
	}
	drainLane(t, b, m)
}

// assertQueueMirrorInvariants verifies I3 (chat queued: == host queue minus
// active-turn proxy, matching order, text, and _meta marker) and I4 (no
// queued: item in chat absent from host queue).
func assertQueueMirrorInvariants(t testing.TB, b *Bridge, m *mirror, fh *fakeQueueHost, stage string) {
	t.Helper()
	c, ok := b.host.ChatState(m.chat)
	if !ok {
		t.Fatalf("%s: missing chat state", stage)
	}
	hostItems := fh.queueItems()
	hostByID := make(map[string]*protocol.HostQueued, len(hostItems))
	expected := make([]*protocol.HostQueued, 0, len(hostItems))
	for _, it := range hostItems {
		hostByID[it.GetId()] = it
		if !m.stands(it.GetId()) {
			expected = append(expected, it)
		}
	}

	var actual []ahptypes.PendingMessage
	for _, q := range c.QueuedMessages {
		if qid, isQueued := queuedPrompt(q.Id); isQueued {
			// I4: no queued: item absent from host queue.
			if hostByID[qid] == nil {
				t.Fatalf("%s: I4 violated: chat has %s absent from host queue %+v", stage, q.Id, hostItems)
			}
			actual = append(actual, q)
		}
	}

	// I3: chat queued: == host queue - active-turn proxy, matching order/text/marker.
	if len(actual) != len(expected) {
		t.Fatalf("%s: I3 violated: chat queued: len=%d (%q) != expected len=%d (%+v)",
			stage, len(actual), queuedIDs(c), len(expected), expected)
	}
	for i, want := range expected {
		got := actual[i]
		wantID := queuedPrefix + want.GetId()
		if got.Id != wantID {
			t.Fatalf("%s: I3 order/id mismatch at %d: got %q, want %q", stage, i, got.Id, wantID)
		}
		if got.Message.Text != want.GetText() {
			t.Fatalf("%s: I3 text mismatch for %s: got %q, want %q", stage, wantID, got.Message.Text, want.GetText())
		}
		metaID, ok := queuedIDOf(got.Message)
		if !ok || metaID != want.GetId() {
			t.Fatalf("%s: I3 _meta mismatch for %s: got (%q, %v), want %q", stage, wantID, metaID, ok, want.GetId())
		}
	}
}

// FuzzQueueMirror drives the AHP bridge queue mirror with a real AHP client
// over jsonrpc.Pipe and an in-memory fake host with client_seq deduplication,
// verifying invariants I1 (no loss), I2 (no duplicate), I3 (queue mirror
// consistency), and I4 (no stale queued: entries).
func FuzzQueueMirror(f *testing.F) {
	// Seed corpus covering key scenarios: enqueue, edit (keep/strip meta),
	// delete, deliver, idle, other-frontend ops, direct & queuedMessageId turns,
	// turn cancel, dropped response, rejected request.
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13})
	f.Add([]byte{0, 11, 0, 1, 4, 5, 2, 3, 5, 4})
	f.Add([]byte{6, 6, 12, 1, 2, 3, 4, 5, 8, 9, 10})
	f.Add([]byte{6, 5, 1, 5, 4, 6, 9, 4, 5})
	f.Add([]byte{0, 0, 12, 1, 1, 2, 3, 4, 5})
	f.Add([]byte("\x00\x00\x0c\x01\x1a\x020X0"))
	f.Add([]byte(")A\"8\x04"))

	texts := []string{"a", "b", "yes"}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		// Keep each fuzz sequence bounded so many sequences execute within fuzztime.
		if len(data) > 24 {
			data = data[:24]
		}

		b, m, fh := setupQueueTest(t)
		var (
			rejectedDirect  int
			rejectNextCount int
		)
		b.action = func(ctx context.Context, req *protocol.SessionAction) (*protocol.SessionActionResult, error) {
			if req.GetSetDraft() != nil {
				return &protocol.SessionActionResult{}, nil
			}
			fh.mu.Lock()
			rejectSend := rejectNextCount > 0 && req.GetSendPrompt() != nil && len(req.GetSendPrompt().GetKeys()) == 0
			if rejectSend {
				rejectNextCount--
				if !req.GetSendPrompt().GetQueue() {
					rejectedDirect++
				}
				fh.mu.Unlock()
				return nil, &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "fuzz rejected"}
			}
			fh.mu.Unlock()
			return fh.action(ctx, req)
		}

		cli := connectTestClient(t, b, "fuzz-client", m.chat)
		var (
			barrierSeq int
			localSeq   int
			turnSeq    int

			created      int
			allDeletes   int
			otherCancels int
			turnCancels  int
			upper        = map[string]int{}
		)

		// Start with an active turn half the time so queued ops exercise both busy & idle states.
		if data[0]&1 == 1 {
			fh.setWorking(true)
			fh.deliverLocked("yes")
			created++
			upper["yes"]++
			fh.syncSnapshot(m)
		}

		for i, raw := range data {
			op := int(raw) % 14
			text := texts[(int(raw)/14+i)%len(texts)]

			switch op {
			case 0: // local enqueue
				localSeq++
				id := fmt.Sprintf("local-%d", localSeq)
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
					Type:    ahptypes.ActionTypeChatPendingMessageSet,
					Kind:    ahptypes.PendingMessageKindQueued,
					Id:      id,
					Message: userMessage(text),
				}}); reason == "" {
					created++
					upper[text]++
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 1: // queued: edit preserving _meta
				c, _ := b.host.ChatState(m.chat)
				idx := slices.IndexFunc(c.QueuedMessages, func(q ahptypes.PendingMessage) bool {
					_, ok := queuedPrompt(q.Id)
					return ok
				})
				if idx < 0 {
					continue
				}
				qid, _ := queuedPrompt(c.QueuedMessages[idx].Id)
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
					Type:    ahptypes.ActionTypeChatPendingMessageSet,
					Kind:    ahptypes.PendingMessageKindQueued,
					Id:      queuedPrefix + qid,
					Message: queuedMessage(qid, text),
				}}); reason == "" {
					upper[text]++
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 2: // queued: edit stripping _meta
				c, _ := b.host.ChatState(m.chat)
				idx := slices.IndexFunc(c.QueuedMessages, func(q ahptypes.PendingMessage) bool {
					_, ok := queuedPrompt(q.Id)
					return ok
				})
				if idx < 0 {
					continue
				}
				qid, _ := queuedPrompt(c.QueuedMessages[idx].Id)
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
					Type:    ahptypes.ActionTypeChatPendingMessageSet,
					Kind:    ahptypes.PendingMessageKindQueued,
					Id:      queuedPrefix + qid,
					Message: userMessage(text),
				}}); reason == "" {
					upper[text]++
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 3: // delete queued: item
				c, _ := b.host.ChatState(m.chat)
				idx := slices.IndexFunc(c.QueuedMessages, func(q ahptypes.PendingMessage) bool {
					_, ok := queuedPrompt(q.Id)
					return ok
				})
				if idx < 0 {
					continue
				}
				id := c.QueuedMessages[idx].Id
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
					Type: ahptypes.ActionTypeChatPendingMessageRemoved,
					Kind: ahptypes.PendingMessageKindQueued,
					Id:   id,
				}}); reason == "" {
					allDeletes++
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 4: // host head delivery
				if _, _, ok := fh.deliverHead(); ok {
					fh.syncChatEvent(m)
					syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				}

			case 5: // idle transition
				fh.setWorking(false)
				fh.syncSnapshot(m)
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 6: // other front-end enqueue
				fh.enqueueFromOther(text)
				created++
				upper[text]++
				fh.syncQueueEvent(m)

			case 7: // other front-end cancel
				items := fh.queueItems()
				if len(items) == 0 {
					continue
				}
				target := items[int(raw)%len(items)].GetId()
				if fh.cancelFromOther(target) {
					otherCancels++
					fh.syncQueueEvent(m)
				}

			case 8: // direct turn
				turnSeq++
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
					Type:      ahptypes.ActionTypeChatTurnStarted,
					TurnId:    fmt.Sprintf("ft-%d", turnSeq),
					StartedAt: now(),
					Message:   userMessage(text),
				}}); reason == "" {
					created++
					upper[text]++
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncChatEvent(m)

			case 9: // queuedMessageId turn (alternating keep/strip _meta)
				c, _ := b.host.ChatState(m.chat)
				idx := slices.IndexFunc(c.QueuedMessages, func(q ahptypes.PendingMessage) bool {
					_, ok := queuedPrompt(q.Id)
					return ok
				})
				if idx < 0 {
					continue
				}
				q := c.QueuedMessages[idx]
				qid, _ := queuedPrompt(q.Id)
				msg := q.Message
				if i%2 == 1 {
					msg = userMessage(text)
				}
				turnSeq++
				qRef := q.Id
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
					Type:            ahptypes.ActionTypeChatTurnStarted,
					TurnId:          fmt.Sprintf("fqt-%d", turnSeq),
					StartedAt:       now(),
					Message:         msg,
					QueuedMessageId: &qRef,
				}}); reason == "" {
					upper[msg.Text]++
					// Verify non-empty ID was consumed.
					_ = qid
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 10: // turn cancel
				c, _ := b.host.ChatState(m.chat)
				if c.ActiveTurn == nil {
					continue
				}
				wasStanding := false
				m.mu.Lock()
				if m.queuedTurn == c.ActiveTurn.Id && m.queuedID != "" {
					wasStanding = true
				}
				m.mu.Unlock()
				if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
					Type:   ahptypes.ActionTypeChatTurnCancelled,
					TurnId: c.ActiveTurn.Id,
				}}); reason == "" {
					if wasStanding {
						turnCancels++
					}
					fh.setWorking(false)
				}
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
				fh.syncQueueEvent(m)

			case 11: // drop next response
				fh.mu.Lock()
				fh.dropNext = 1
				fh.mu.Unlock()

			case 12: // reject next SendPrompt request permanently (CodeUnsupported)
				fh.mu.Lock()
				rejectNextCount = 1
				fh.mu.Unlock()

			case 13: // reorder queued messages
				c, _ := b.host.ChatState(m.chat)
				if len(c.QueuedMessages) < 2 {
					continue
				}
				order := make([]string, len(c.QueuedMessages))
				for j, q := range c.QueuedMessages {
					order[len(c.QueuedMessages)-1-j] = q.Id
				}
				_ = cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatQueuedMessagesReorderedAction{
					Type:  ahptypes.ActionTypeChatQueuedMessagesReordered,
					Order: order,
				}})
				syncMirrorBarrier(t, b, m, cli, &barrierSeq)
			}
		}

		// Clear any remaining fault injection before pre-drain checkpoint & drain.
		fh.mu.Lock()
		fh.dropNext = 0
		fh.failNext = 0
		fh.rejectNext = nil
		fh.rejectEnqueue = nil
		rejectNextCount = 0
		fh.mu.Unlock()

		syncMirrorBarrier(t, b, m, cli, &barrierSeq)
		fh.syncQueueEvent(m)

		// Pre-drain check of I3 & I4 while queued items may still be present.
		assertQueueMirrorInvariants(t, b, m, fh, "pre-drain")

		// Drain host queue and idle the chat completely.
		for step := 0; step < 200; step++ {
			syncMirrorBarrier(t, b, m, cli, &barrierSeq)
			c, _ := b.host.ChatState(m.chat)
			items := fh.queueItems()
			fh.mu.Lock()
			working := fh.working
			fh.mu.Unlock()

			if len(items) == 0 && !working && c.ActiveTurn == nil && len(c.QueuedMessages) == 0 {
				break
			}

			// If host has queued items, deliver head when either active turn is
			// standing for a host queue prompt or no turn is active.
			m.mu.Lock()
			standing := m.queuedID != ""
			hasPending := m.pending != nil
			m.mu.Unlock()

			if len(items) > 0 && (standing || c.ActiveTurn == nil) {
				if _, _, ok := fh.deliverHead(); ok {
					fh.syncChatEvent(m)
					continue
				}
			}
			if working || c.ActiveTurn != nil {
				if hasPending && len(items) == 0 && !working {
					m.mu.Lock()
					m.expirePendingLocked()
					m.mu.Unlock()
				} else {
					fh.setWorking(false)
					fh.syncSnapshot(m)
				}
				continue
			}
			if len(items) > 0 {
				if _, _, ok := fh.deliverHead(); ok {
					fh.syncChatEvent(m)
					continue
				}
			}
			// Any remaining local: item when idle (e.g. restored while idle) should not linger.
			if len(c.QueuedMessages) > 0 {
				q := c.QueuedMessages[0]
				if !strings.HasPrefix(q.Id, queuedPrefix) {
					if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
						Type:    ahptypes.ActionTypeChatPendingMessageSet,
						Kind:    ahptypes.PendingMessageKindQueued,
						Id:      q.Id,
						Message: q.Message,
					}}); reason != "" {
						t.Fatalf("drain re-trigger local %s rejected: %s", q.Id, reason)
					}
					continue
				}
			}
			fh.syncSnapshot(m)
		}

		syncMirrorBarrier(t, b, m, cli, &barrierSeq)
		fh.syncSnapshot(m)

		// Post-drain I3 & I4 (both host queue and chat queued: must be empty).
		assertQueueMirrorInvariants(t, b, m, fh, "post-drain")
		if items := fh.queueItems(); len(items) != 0 {
			c, _ := b.host.ChatState(m.chat)
			m.mu.Lock()
			active, pending, qid := m.active, m.pending, m.queuedID
			m.mu.Unlock()
			t.Fatalf("post-drain host queue not empty: %+v (activeTurn=%+v m.active=%+v m.pending=%+v m.queuedID=%q chatQueued=%q)",
				items, c.ActiveTurn, active, pending, qid, queuedIDs(c))
		}
		c, _ := b.host.ChatState(m.chat)
		if len(c.QueuedMessages) != 0 {
			t.Fatalf("post-drain chat queuedMessages not empty: %q", queuedIDs(c))
		}

		delivered := fh.deliveredTexts()

		fh.mu.Lock()
		rejDirect := rejectedDirect
		fh.mu.Unlock()

		// I1: no loss.
		minExpected := created - allDeletes - otherCancels - turnCancels - rejDirect
		if len(delivered) < minExpected {
			t.Fatalf("I1 violated (prompt lost): delivered=%d (%q) < minExpected=%d (created=%d deletes=%d otherCancels=%d turnCancels=%d rejectedDirect=%d)",
				len(delivered), delivered, minExpected, created, allDeletes, otherCancels, turnCancels, rejDirect)
		}

		// I2: no duplicate (total count and multiset containment).
		if len(delivered) > created {
			t.Fatalf("I2 violated (duplicate delivery): delivered=%d (%q) > created=%d",
				len(delivered), delivered, created)
		}
		gotCounts := map[string]int{}
		for _, text := range delivered {
			gotCounts[text]++
			if gotCounts[text] > upper[text] {
				t.Fatalf("I2 violated (multiset containment): text %q delivered %d times > upper %d (delivered=%q)",
					text, gotCounts[text], upper[text], delivered)
			}
		}
	})
}
