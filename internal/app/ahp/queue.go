package ahp

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gosuda/go-ahp/host"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// queuedPrefix marks the chat's queued messages that are prompts of the
// session's queue, the one every front-end of the session shares: the rest
// of the ID is the prompt's (HostQueued.id).
const queuedPrefix = "queued:"

// localPrefix marks a queued message kept in the AHP chat after the
// session's host rejected taking it to its queue: stripping queuedPrefix
// lets clients edit or remove it as a local pending message without
// colliding with the host's queue namespace.
const localPrefix = "local:"

// queuedMetaKey is the _meta key on a mirrored queued message carrying its
// HostQueued.id so StartTurn can identify the exact prompt go-ahp promoted
// even when multiple prompts share the same text.
const queuedMetaKey = "dev.ironpark.mako/queued"

// goneMax bounds the prompts kept that left the session's queue after a
// turn was started from them, until the turn claims its prompt.
const goneMax = 32

// queuedItem is a prompt of the session's queue.
type queuedItem struct {
	id, text string
}

// queuedKind reports whether k is a queued message's: an absent kind is.
func queuedKind(k ahptypes.PendingMessageKind) bool {
	return k == "" || k == ahptypes.PendingMessageKindQueued
}

// queuedMessage builds the user message for host queue prompt id, carrying
// its host queue identity in _meta.
func queuedMessage(id, text string) ahptypes.Message {
	msg := userMessage(text)
	raw, err := json.Marshal(id)
	if err == nil {
		msg.Meta = map[string]json.RawMessage{queuedMetaKey: raw}
	}
	return msg
}

// queuedIDOf extracts the non-empty host queue prompt ID from msg's _meta.
func queuedIDOf(msg ahptypes.Message) (string, bool) {
	raw, ok := msg.Meta[queuedMetaKey]
	if !ok || len(raw) == 0 {
		return "", false
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil || id == "" {
		return "", false
	}
	return id, true
}

// queuedPrompt reports whether pendingID names a prompt of the session's
// queue ("queued:<id>" with non-empty id).
func queuedPrompt(pendingID string) (id string, ok bool) {
	id, ok = strings.CutPrefix(pendingID, queuedPrefix)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// stripQueuedMeta returns a copy of msg without queuedMetaKey in its _meta.
func stripQueuedMeta(msg ahptypes.Message) ahptypes.Message {
	if _, ok := msg.Meta[queuedMetaKey]; !ok {
		return msg
	}
	meta := maps.Clone(msg.Meta)
	delete(meta, queuedMetaKey)
	if len(meta) == 0 {
		meta = nil
	}
	msg.Meta = meta
	return msg
}

// queueLane serializes a mirror's queue operations in FIFO order on a
// dedicated goroutine tracked in Bridge.wg.
type queueLane struct {
	mu      sync.Mutex
	started bool
	stopped bool
	ops     []func()
	wake    chan struct{}
}

func (l *queueLane) enqueue(b *Bridge, ctx context.Context, op func()) bool {
	l.mu.Lock()
	if l.stopped || ctx.Err() != nil {
		l.mu.Unlock()
		return false
	}
	l.ops = append(l.ops, op)
	start := false
	if !l.started {
		l.started = true
		start = true
		b.wg.Add(1)
	}
	l.mu.Unlock()
	if start {
		go func() {
			defer b.wg.Done()
			l.run(ctx)
		}()
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
	return true
}

func (l *queueLane) run(ctx context.Context) {
	for {
		l.mu.Lock()
		if l.stopped || ctx.Err() != nil {
			l.ops = nil
			l.mu.Unlock()
			return
		}
		if len(l.ops) == 0 {
			l.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-l.wake:
			}
			continue
		}
		op := l.ops[0]
		l.ops[0] = nil
		l.ops = l.ops[1:]
		if len(l.ops) == 0 {
			l.ops = nil
		}
		l.mu.Unlock()
		op()
	}
}

func (l *queueLane) stop() {
	l.mu.Lock()
	l.stopped = true
	l.ops = nil
	l.mu.Unlock()
}

// queuesNext reports whether the message of the turn a client starts is
// to be queued in the session, which only the first of a session a client
// started is.
func (m *mirror) queuesNext() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queueFirst
}

// expectQueued records the client_seq of an in-flight SendPrompt{Queue: true}
// initiated by StartTurn for turn, so syncQueueLocked can recognize the
// prompt by its origin if the HostEvent_Queue arrives before the RPC reply.
func (m *mirror) expectQueued(turn string, seq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queuedTurn, m.queuedID, m.ownSeq = turn, "", seq
	if m.releasedTurn == turn {
		m.releasedTurn = ""
	}
}

// queued notes that the session took the message of turn to its queue,
// as queuedID: the next message goes to the agent at once. The prompt
// stands for the turn, and the chat does not show it queued. It is
// idempotent when syncQueueLocked already matched the prompt by ownSeq.
func (m *mirror) queued(turn, queuedID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queueFirst = false
	if queuedID == "" {
		if m.queuedTurn == turn {
			m.ownSeq = 0
		}
		return
	}
	if m.queuedTurn == turn && m.queuedID == queuedID {
		m.ownSeq = 0
		return
	}
	if m.queuedTurn != "" && m.queuedTurn != turn {
		return
	}
	if m.queuedTurn == "" && m.releasedTurn == turn {
		return
	}
	m.queuedTurn, m.queuedID, m.ownSeq = turn, queuedID, 0
	if i := slices.IndexFunc(m.shown, func(p queuedItem) bool { return p.id == queuedID }); i >= 0 {
		m.shown = slices.Delete(m.shown, i, i+1)
		m.removeQueuedLocked(queuedID)
	}
}

// stands reports whether the active turn currently represents host queue
// prompt id.
func (m *mirror) stands(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return id != "" && m.queuedID == id
}

// shownText returns the mirrored text of host queue prompt id if it is
// currently shown in the chat.
func (m *mirror) shownText(id string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := slices.IndexFunc(m.shown, func(p queuedItem) bool { return p.id == id }); i >= 0 {
		return m.shown[i].text, true
	}
	return "", false
}

// releaseClaimLocked clears queuedTurn, queuedID, and ownSeq if turn holds
// the current queued-turn claim. Caller holds m.mu.
func (m *mirror) releaseClaimLocked(turn string) {
	if turn != "" && m.queuedTurn == turn {
		m.queuedTurn, m.queuedID, m.ownSeq = "", "", 0
		m.releasedTurn = turn
	}
}

// syncQueueLocked shows the session's queue, items, as the chat's queued
// messages: what left it leaves the chat, and what came to it is added.
func (m *mirror) syncQueueLocked(items []*protocol.HostQueued) {
	in := make(map[string]bool, len(items))
	textByID := make(map[string]string, len(items))
	for _, it := range items {
		id := it.GetId()
		if id == "" {
			continue
		}
		in[id] = true
		textByID[id] = it.GetText()
		if m.ownSeq != 0 {
			if orig := it.GetOrigin(); orig != nil && orig.GetClientId() == m.b.clientID && orig.GetClientSeq() == m.ownSeq {
				m.queuedID = id
				m.ownSeq = 0
				m.queueFirst = false
			}
		}
	}
	for id := range m.dropped {
		if !in[id] {
			delete(m.dropped, id)
		}
	}
	// Remove any ID reappearing in items from gone (e.g. recreated host reusing q1).
	m.gone = slices.DeleteFunc(m.gone, func(p queuedItem) bool { return in[p.id] })

	shown := m.shown[:0:0]
	for _, p := range m.shown {
		if in[p.id] && p.id != m.queuedID {
			if textByID[p.id] != p.text {
				if _, err := m.b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
					Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + p.id, Message: queuedMessage(p.id, textByID[p.id]),
				}}); err != nil {
					m.b.log.Debug("ahp: queued prompt not updated", "session", m.id, "err", err)
				} else {
					p.text = textByID[p.id]
				}
			}
			shown = append(shown, p)
			continue
		}
		if !m.removeQueuedLocked(p.id) && !in[p.id] {
			// go-ahp took it to start a turn, whose StartTurn is to come.
			m.gone = append(m.gone, p)
			if len(m.gone) > goneMax {
				m.gone = m.gone[len(m.gone)-goneMax:]
			}
		}
	}
	m.shown = shown
	for _, it := range items {
		id := it.GetId()
		if id == "" || id == m.queuedID || m.dropped[id] || slices.ContainsFunc(m.shown, func(p queuedItem) bool { return p.id == id }) {
			continue
		}
		if _, err := m.b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
			Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + id, Message: queuedMessage(id, it.GetText()),
		}}); err != nil {
			m.b.log.Debug("ahp: queued prompt not shown", "session", m.id, "err", err)
			continue
		}
		m.shown = append(m.shown, queuedItem{id: id, text: it.GetText()})
	}
}

// removeQueuedLocked takes the queued prompt id out of the chat, and
// reports whether the chat still showed it.
func (m *mirror) removeQueuedLocked(id string) bool {
	_, err := m.b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + id,
	}})
	return err == nil
}

// claim identifies the host queue prompt that go-ahp started turn t from,
// using the prompt's _meta identity marker. If claimed, the session delivers
// it itself and StartTurn does not send a duplicate.
func (m *mirror) claim(t *host.Turn) bool {
	id, ok := queuedIDOf(t.Message)
	if !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := slices.IndexFunc(m.gone, func(p queuedItem) bool { return p.id == id }); i >= 0 {
		text := m.gone[i].text
		m.gone = slices.Delete(m.gone, i, i+1)
		return text == t.Message.Text
	}
	i := slices.IndexFunc(m.shown, func(p queuedItem) bool { return p.id == id })
	if i < 0 || m.shown[i].text != t.Message.Text {
		return false
	}
	chat, _ := m.b.host.ChatState(m.chat)
	if slices.ContainsFunc(chat.QueuedMessages, func(q ahptypes.PendingMessage) bool { return q.Id == queuedPrefix+id }) {
		return false
	}
	m.queuedTurn, m.queuedID, m.ownSeq = t.ID, id, 0
	if m.releasedTurn == t.ID {
		m.releasedTurn = ""
	}
	m.shown = slices.Delete(m.shown, i, i+1)
	return true
}

// dropQueued forgets the queued prompt id, which a client took out of the
// chat, and reports whether the chat showed it. No turn was started from
// it, and none claims it.
func (m *mirror) dropQueued(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dropped == nil {
		m.dropped = map[string]bool{}
	}
	m.dropped[id] = true
	byID := func(p queuedItem) bool { return p.id == id }
	m.gone = slices.DeleteFunc(m.gone, byID)
	i := slices.IndexFunc(m.shown, byID)
	if i < 0 {
		return false
	}
	m.shown = slices.Delete(m.shown, i, i+1)
	return true
}

// undropQueued removes id from m.dropped if an attempted host cancellation
// was permanently unsupported so future queue syncs can display it again.
func (m *mirror) undropQueued(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.dropped, id)
}

// takeQueued returns the id that the message of turn has in the session's
// queue, "" for a message that did not go to the queue.
func (m *mirror) takeQueued(turn string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if turn == "" || m.queuedTurn != turn {
		return ""
	}
	id := m.queuedID
	m.releaseClaimLocked(turn)
	if id != "" {
		if m.dropped == nil {
			m.dropped = map[string]bool{}
		}
		m.dropped[id] = true
	}
	return id
}

// reorderQueued restores the host queue's order in the chat when a client
// reorders queued messages.
func (m *mirror) reorderQueued() {
	m.mu.Lock()
	if m.stopped || len(m.shown) == 0 {
		m.mu.Unlock()
		return
	}
	order := make([]string, len(m.shown))
	for i, p := range m.shown {
		order[i] = queuedPrefix + p.id
	}
	m.mu.Unlock()
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatQueuedMessagesReorderedAction{Order: order}})
}

// settled stamps req once and retries it with backoff using the same
// client_seq until m.ctx ends or the host returns a settled outcome
// (success or a permanent rejection such as CodeNotTaken / CodeUnsupported).
func (b *Bridge) settled(m *mirror, req *protocol.SessionAction) (*protocol.SessionActionResult, error) {
	return b.send(m.ctx, m, b.stamp(m, req), 0)
}

func (b *Bridge) queueOpWait() time.Duration {
	if b.queueOpTimeout > 0 {
		return b.queueOpTimeout
	}
	return actionRetryTimeout
}

// queueOp enqueues op FIFO onto m.lane and waits up to actionRetryTimeout
// for it to finish. If the wait expires, op continues running to completion
// on m.lane so go-ahp's serial queue is not blocked indefinitely.
func (b *Bridge) queueOp(ctx context.Context, m *mirror, op func()) {
	done := make(chan struct{})
	if !m.lane.enqueue(b, m.ctx, func() {
		defer close(done)
		op()
	}) {
		return
	}
	timer := time.NewTimer(b.queueOpWait())
	defer timer.Stop()
	select {
	case <-done:
	case <-ctx.Done():
	case <-m.ctx.Done():
	case <-timer.C:
	}
}

// enqueue moves a client-queued message (non-"queued:" id) from the chat to
// the session's shared queue. If the host rejects it, the message is
// restored to the chat under the same id.
func (b *Bridge) enqueue(m *mirror, id string, msg ahptypes.Message) {
	if _, err := b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Kind: ahptypes.PendingMessageKindQueued, Id: id,
	}}); err != nil {
		return // a turn was already started from it
	}
	if _, err := b.settled(m, &protocol.SessionAction{Action: &protocol.SessionAction_SendPrompt{
		SendPrompt: &protocol.HostSendPrompt{Text: msg.Text, Queue: true},
	}}); err != nil {
		if m.ctx.Err() != nil {
			return
		}
		b.log.Warn("ahp: queued message not taken to the session's queue", "session", m.id, "err", err)
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
			Kind: ahptypes.PendingMessageKindQueued, Id: id, Message: msg,
		}})
	}
}

// rewrite replaces a mirrored host queue prompt ("queued:<qid>") that a
// client edited: cancelling the original on the host and re-enqueueing the
// edited text.
func (b *Bridge) rewrite(m *mirror, qid string, msg ahptypes.Message) {
	if m.stands(qid) {
		_, _ = b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
			Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + qid,
		}})
		return
	}
	if text, ok := m.shownText(qid); ok && text == msg.Text {
		if mid, mok := queuedIDOf(msg); mok && mid == qid {
			return
		}
	}
	was := m.dropQueued(qid)
	_, err := b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + qid,
	}})
	took := err == nil
	if !was {
		return // already cancelled or removed; discard the edit
	}
	if !took {
		// Idle state already promoted the edited message to a turn, or another
		// client removed it before we did: cancel the host's old original so
		// original + edit cannot both be delivered.
		if _, err := b.settled(m, &protocol.SessionAction{Action: &protocol.SessionAction_CancelQueued{
			CancelQueued: &protocol.HostCancelQueued{Id: qid},
		}}); err != nil && m.ctx.Err() == nil {
			b.log.Debug("ahp: replaced queued prompt not cancelled", "session", m.id, "err", err)
		}
		return
	}
	if _, err := b.settled(m, &protocol.SessionAction{Action: &protocol.SessionAction_CancelQueued{
		CancelQueued: &protocol.HostCancelQueued{Id: qid},
	}}); err != nil {
		if m.ctx.Err() == nil {
			b.log.Debug("ahp: queued prompt not cancelled for rewrite", "session", m.id, "err", err)
		}
		return // original already delivered or cancelled by another front-end
	}
	if _, err := b.settled(m, &protocol.SessionAction{Action: &protocol.SessionAction_SendPrompt{
		SendPrompt: &protocol.HostSendPrompt{Text: msg.Text, Queue: true},
	}}); err != nil {
		if m.ctx.Err() != nil {
			return
		}
		b.log.Warn("ahp: rewritten prompt not taken to the session's queue", "session", m.id, "err", err)
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
			Kind: ahptypes.PendingMessageKindQueued, Id: localPrefix + randomID(), Message: stripQueuedMeta(msg),
		}})
	}
}

// remove cancels host queue prompt qid after a client removed "queued:<qid>".
func (b *Bridge) remove(m *mirror, qid string) {
	if !m.dropQueued(qid) {
		return
	}
	if _, err := b.settled(m, &protocol.SessionAction{Action: &protocol.SessionAction_CancelQueued{
		CancelQueued: &protocol.HostCancelQueued{Id: qid},
	}}); err != nil && m.ctx.Err() == nil {
		b.log.Debug("ahp: queued prompt not cancelled", "session", m.id, "err", err)
	}
}

// consumed handles a client-dispatched ChatTurnStartedAction whose
// QueuedMessageId referenced "queued:<qid>": if StartTurn did not claim qid
// (e.g. client stripped _meta or edited the text), cancel the host's old qid.
func (b *Bridge) consumed(m *mirror, qid string) {
	if m.stands(qid) || !m.dropQueued(qid) {
		return
	}
	if _, err := b.settled(m, &protocol.SessionAction{Action: &protocol.SessionAction_CancelQueued{
		CancelQueued: &protocol.HostCancelQueued{Id: qid},
	}}); err != nil && m.ctx.Err() == nil {
		b.log.Debug("ahp: consumed queued prompt not cancelled", "session", m.id, "err", err)
	}
}
