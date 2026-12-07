package ahp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gosuda/go-ahp/host"
	"github.com/gosuda/go-ahp/jsonrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

type actionKey struct {
	clientID string
	seq      uint64
}

type actionOutcome struct {
	res *protocol.SessionActionResult
	err error
}

// fakeQueueHost is an in-memory session host wired through Bridge.action.
// It enforces (client_id, client_seq) deduplication, maintains the shared
// prompt queue and delivery log, and supports fault injection.
type fakeQueueHost struct {
	mu sync.Mutex

	nextID     int
	items      []*protocol.HostQueued
	seen       map[actionKey]actionOutcome
	delivered  []string
	cancels    []string
	escapes    int
	attempts   []*protocol.SessionAction
	working    bool
	msgs       []*protocol.ChatMessage
	msgCounter int

	dropNext      int   // apply action & cache in seen, then return transient error
	failNext      int   // return transient error before reaching host
	rejectNext    error // reject next action permanently without applying
	rejectEnqueue error // reject SendPrompt{Queue: true} permanently
	rejectCancel  error // reject CancelQueued permanently

	onAction func(req *protocol.SessionAction)
}

func newFakeQueueHost() *fakeQueueHost {
	return &fakeQueueHost{
		seen: map[actionKey]actionOutcome{},
	}
}

func (h *fakeQueueHost) action(ctx context.Context, req *protocol.SessionAction) (*protocol.SessionActionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.attempts = append(h.attempts, req)
	hook := h.onAction
	if h.failNext > 0 {
		h.failNext--
		h.mu.Unlock()
		if hook != nil {
			hook(req)
		}
		return nil, errors.New("transient transport failure")
	}
	key := actionKey{clientID: req.GetClientId(), seq: req.GetClientSeq()}
	if out, dup := h.seen[key]; dup {
		drop := h.dropNext > 0
		if drop {
			h.dropNext--
		}
		h.mu.Unlock()
		if hook != nil {
			hook(req)
		}
		if drop {
			return nil, errors.New("dropped response")
		}
		if out.err != nil {
			return nil, out.err
		}
		cp := proto.CloneOf(out.res)
		cp.Duplicate = true
		return cp, nil
	}
	if h.rejectNext != nil {
		err := h.rejectNext
		h.rejectNext = nil
		h.seen[key] = actionOutcome{err: err}
		h.mu.Unlock()
		if hook != nil {
			hook(req)
		}
		return nil, err
	}

	var res *protocol.SessionActionResult
	var err error
	switch a := req.GetAction().(type) {
	case *protocol.SessionAction_SendPrompt:
		sp := a.SendPrompt
		switch {
		case len(sp.GetKeys()) > 0 && sp.GetText() == "":
			h.escapes++
			res = &protocol.SessionActionResult{}
		case sp.GetQueue():
			if h.rejectEnqueue != nil {
				err = h.rejectEnqueue
			} else {
				h.nextID++
				id := fmt.Sprintf("q%d", h.nextID)
				h.items = append(h.items, &protocol.HostQueued{
					Id:   id,
					Text: sp.GetText(),
					Origin: &protocol.HostOrigin{
						ClientId:  req.GetClientId(),
						ClientSeq: req.GetClientSeq(),
					},
				})
				res = &protocol.SessionActionResult{Queued: true, QueuedId: id}
			}
		default:
			h.deliverLocked(sp.GetText())
			res = &protocol.SessionActionResult{}
		}
	case *protocol.SessionAction_CancelQueued:
		id := a.CancelQueued.GetId()
		if h.rejectCancel != nil {
			err = h.rejectCancel
		} else if i := slices.IndexFunc(h.items, func(it *protocol.HostQueued) bool { return it.GetId() == id }); i >= 0 {
			h.items = slices.Delete(h.items, i, i+1)
			h.cancels = append(h.cancels, id)
			res = &protocol.SessionActionResult{}
		} else {
			err = &protocol.CodedError{Code: protocol.CodeNotTaken, Message: "not queued"}
		}
	default:
		res = &protocol.SessionActionResult{}
	}

	h.seen[key] = actionOutcome{res: res, err: err}
	drop := h.dropNext > 0
	if drop {
		h.dropNext--
	}
	h.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	if drop {
		return nil, errors.New("dropped response")
	}
	if err != nil {
		return nil, err
	}
	return proto.CloneOf(res), nil
}

func (h *fakeQueueHost) deliverLocked(text string) {
	h.delivered = append(h.delivered, text)
	h.working = true
	h.msgCounter++
	h.msgs = append(h.msgs, &protocol.ChatMessage{
		Role: "user",
		Text: text,
		Id:   fmt.Sprintf("u%d", h.msgCounter),
	})
}

func (h *fakeQueueHost) enqueueFromOther(text string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	id := fmt.Sprintf("q%d", h.nextID)
	h.items = append(h.items, &protocol.HostQueued{
		Id:     id,
		Text:   text,
		Origin: &protocol.HostOrigin{ClientId: "other-frontend", ClientSeq: uint64(h.nextID)},
	})
	return id
}

func (h *fakeQueueHost) cancelFromOther(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := slices.IndexFunc(h.items, func(it *protocol.HostQueued) bool { return it.GetId() == id }); i >= 0 {
		h.items = slices.Delete(h.items, i, i+1)
		return true
	}
	return false
}

// deliverHead pops the head of the host queue and delivers it to the agent.
func (h *fakeQueueHost) deliverHead() (id, text string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.items) == 0 {
		return "", "", false
	}
	it := h.items[0]
	h.items = h.items[1:]
	h.deliverLocked(it.GetText())
	return it.GetId(), it.GetText(), true
}

func (h *fakeQueueHost) setWorking(w bool) {
	h.mu.Lock()
	h.working = w
	h.mu.Unlock()
}

func (h *fakeQueueHost) recreate() {
	h.mu.Lock()
	h.nextID = 0
	h.items = nil
	h.seen = map[actionKey]actionOutcome{}
	h.mu.Unlock()
}

func (h *fakeQueueHost) snapshot() *protocol.HostState {
	h.mu.Lock()
	defer h.mu.Unlock()
	status := protocol.AgentIdle
	if h.working {
		status = protocol.AgentWorking
	}
	items := make([]*protocol.HostQueued, len(h.items))
	for i, it := range h.items {
		cp := &protocol.HostQueued{Id: it.GetId(), Text: it.GetText()}
		if orig := it.GetOrigin(); orig != nil {
			cp.Origin = &protocol.HostOrigin{ClientId: orig.GetClientId(), ClientSeq: orig.GetClientSeq()}
		}
		items[i] = cp
	}
	msgs := slices.Clone(h.msgs)
	return &protocol.HostState{
		Info:  &protocol.SessionInfo{Id: "s", Agent: "claude", Status: status},
		Chat:  &protocol.Chat{Conversation: "c", Messages: msgs},
		Queue: &protocol.HostQueue{Items: items},
	}
}

func (h *fakeQueueHost) syncSnapshot(m *mirror) {
	m.apply(h.snapshot())
}

func (h *fakeQueueHost) syncQueueEvent(m *mirror) {
	m.applyEvent(h.snapshot(), &protocol.HostEvent{Body: &protocol.HostEvent_Queue{}})
}

func (h *fakeQueueHost) syncChatEvent(m *mirror) {
	m.applyEvent(h.snapshot(), &protocol.HostEvent{Body: &protocol.HostEvent_Chat{
		Chat: &protocol.HostChatPatch{Conversation: "c", Whole: true},
	}})
}

func (h *fakeQueueHost) syncInfoEvent(m *mirror) {
	st := h.snapshot()
	m.applyEvent(st, &protocol.HostEvent{Body: &protocol.HostEvent_Info{Info: st.GetInfo()}})
}

func (h *fakeQueueHost) queueItems() []*protocol.HostQueued {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.items)
}

func (h *fakeQueueHost) deliveredTexts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.delivered)
}

func (h *fakeQueueHost) cancelledIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.cancels)
}

func (h *fakeQueueHost) recordedAttempts() []*protocol.SessionAction {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.attempts)
}

// ahpTestClient is a real AHP client connected to Bridge over jsonrpc.Pipe.
type ahpTestClient struct {
	id   string
	b    *Bridge
	conn *jsonrpc.Conn

	mu        sync.Mutex
	seq       int64
	envelopes map[int64]ahptypes.ActionEnvelope
	waiters   map[int64]chan ahptypes.ActionEnvelope
}

type acceptedSeqKey struct {
	b       *Bridge
	channel string
}

var acceptedClientSeqs sync.Map // map[acceptedSeqKey]*atomic.Int64

func recordAcceptedClientSeq(b *Bridge, channel string, seq int64) {
	if b == nil || seq <= 0 {
		return
	}
	v, _ := acceptedClientSeqs.LoadOrStore(acceptedSeqKey{b: b, channel: channel}, &atomic.Int64{})
	cell := v.(*atomic.Int64)
	for {
		cur := cell.Load()
		if seq <= cur || cell.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func targetAcceptedClientSeq(b *Bridge, channel string) int64 {
	v, ok := acceptedClientSeqs.Load(acceptedSeqKey{b: b, channel: channel})
	if !ok {
		return 0
	}
	return v.(*atomic.Int64).Load()
}

func connectTestClient(t testing.TB, b *Bridge, id string, subs ...string) *ahpTestClient {
	t.Helper()
	cSide, sSide := jsonrpc.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	doneServe := make(chan struct{})
	go func() {
		defer close(doneServe)
		_ = b.ServeConn(ctx, sSide)
	}()

	tc := &ahpTestClient{
		id:        id,
		b:         b,
		envelopes: map[int64]ahptypes.ActionEnvelope{},
		waiters:   map[int64]chan ahptypes.ActionEnvelope{},
	}
	tc.conn = jsonrpc.NewConn(cSide, jsonrpc.Options{
		Handler: jsonrpc.HandlerFunc(func(_ context.Context, req *jsonrpc.Request, _ jsonrpc.Replier) {
			if req.Method != "action" {
				return
			}
			var env ahptypes.ActionEnvelope
			if json.Unmarshal(req.Params, &env) != nil {
				return
			}
			if env.Origin != nil && env.Origin.ClientId == tc.id {
				tc.mu.Lock()
				tc.envelopes[env.Origin.ClientSeq] = env
				if ch := tc.waiters[env.Origin.ClientSeq]; ch != nil {
					ch <- env
					delete(tc.waiters, env.Origin.ClientSeq)
				}
				tc.mu.Unlock()
			}
		}),
	})
	doneConn := make(chan struct{})
	go func() {
		defer close(doneConn)
		_ = tc.conn.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = tc.conn.Close()
		_ = cSide.Close()
		_ = sSide.Close()
		<-doneConn
		<-doneServe
	})

	var initRes json.RawMessage
	initCtx, initCancel := context.WithTimeout(ctx, 5*time.Second)
	defer initCancel()
	if err := tc.conn.Call(initCtx, "initialize", ahptypes.InitializeParams{
		Channel:              ahptypes.RootResourceURI,
		ClientId:             id,
		ProtocolVersions:     []string{ahptypes.ProtocolVersion},
		InitialSubscriptions: subs,
	}, &initRes); err != nil {
		t.Fatalf("client %s initialize: %v", id, err)
	}
	return tc
}

// dispatch sends action from this client and waits for the host's echo
// envelope, returning the rejection reason (empty when accepted).
func (tc *ahpTestClient) dispatch(t testing.TB, channel string, action ahptypes.StateAction) string {
	t.Helper()
	tc.mu.Lock()
	tc.seq++
	seq := tc.seq
	ch := make(chan ahptypes.ActionEnvelope, 1)
	tc.waiters[seq] = ch
	tc.mu.Unlock()

	if err := tc.conn.Notify("dispatchAction", map[string]any{
		"channel":   channel,
		"clientSeq": seq,
		"action":    action,
	}); err != nil {
		t.Fatalf("client %s dispatchAction: %v", tc.id, err)
	}
	select {
	case env := <-ch:
		if env.RejectionReason != nil {
			return *env.RejectionReason
		}
		recordAcceptedClientSeq(tc.b, channel, env.ServerSeq)
		return ""
	case <-time.After(5 * time.Second):
		t.Fatalf("client %s timed out waiting for action echo (seq=%d)", tc.id, seq)
		return "timeout"
	}
}

func setupQueueTest(t testing.TB) (*Bridge, *mirror, *fakeQueueHost) {
	t.Helper()
	b, err := New(Options{
		Dial:              func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") },
		MaxDispatchPerSec: 1e6,
		MaxDispatchBurst:  10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.retryBase = time.Millisecond
	t.Cleanup(func() { _ = b.Close() })

	fh := newFakeQueueHost()
	b.action = fh.action

	info := &protocol.SessionInfo{Id: "s", Agent: "claude", State: protocol.StateRunning}
	if err := b.advertise("claude"); err != nil {
		t.Fatal(err)
	}
	uri, chatURI := SessionURI("s"), ChatURI("s")
	chat, err := b.host.AddSession(host.OwnedSession{Session: uri, Chat: chatURI, Provider: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	key := sessionKey{node: info.GetNodeId(), id: info.GetId()}
	m := newMirror(b, info, key, uri, chat, b.ctx)
	m.turnEndGrace = time.Millisecond
	b.sessions[key] = m
	b.byURI[uri] = m
	b.byChat[chat] = m
	t.Cleanup(func() { acceptedClientSeqs.Delete(acceptedSeqKey{b: b, channel: chat}) })
	return b, m, fh
}

// drainLane waits until go-ahp's per-session observer queue has handed all
// accepted client actions on m.chat to ObserveAction and all queued operations
// on m.lane have finished.
func drainLane(t testing.TB, b *Bridge, m *mirror) {
	t.Helper()
	if target := targetAcceptedClientSeq(b, m.chat); target > 0 {
		deadline := time.Now().Add(5 * time.Second)
		for m.observedSeq.Load() < target {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for go-ahp session observer queue (got %d, want >= %d)", m.observedSeq.Load(), target)
			}
			time.Sleep(time.Millisecond)
		}
	}
	done := make(chan struct{})
	if !m.lane.enqueue(b, m.ctx, func() { close(done) }) {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out draining mirror queue lane")
	}
}

func TestQueueHelpers(t *testing.T) {
	msg := queuedMessage("q42", "hello")
	if id, ok := queuedIDOf(msg); !ok || id != "q42" {
		t.Fatalf("queuedIDOf = (%q, %v), want (q42, true)", id, ok)
	}
	if id, ok := queuedIDOf(userMessage("hello")); ok || id != "" {
		t.Fatalf("queuedIDOf(plain) = (%q, %v), want ('', false)", id, ok)
	}
	if id, ok := queuedIDOf(stripQueuedMeta(msg)); ok || id != "" {
		t.Fatalf("queuedIDOf(stripped) = (%q, %v), want ('', false)", id, ok)
	}
	// Malformed/empty _meta values must be rejected.
	for _, raw := range []string{`""`, `null`, `123`, `{}`} {
		bad := userMessage("x")
		bad.Meta = map[string]json.RawMessage{queuedMetaKey: json.RawMessage(raw)}
		if id, ok := queuedIDOf(bad); ok || id != "" {
			t.Fatalf("queuedIDOf(%s) = (%q, %v), want ('', false)", raw, id, ok)
		}
	}
	if id, ok := queuedPrompt("queued:q1"); !ok || id != "q1" {
		t.Fatalf("queuedPrompt(queued:q1) = (%q, %v)", id, ok)
	}
	for _, s := range []string{"queued:", "local:1", "q1", ""} {
		if id, ok := queuedPrompt(s); ok || id != "" {
			t.Fatalf("queuedPrompt(%q) = (%q, %v), want ('', false)", s, id, ok)
		}
	}
}

// 1. Two identical-text prompts: only the promoted _meta ID is claimed.
func TestQueueClaimIdenticalTextByMetaID(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	fh.setWorking(true)
	fh.deliverLocked("work")
	q1 := fh.enqueueFromOther("same")
	q2 := fh.enqueueFromOther("same")
	fh.syncSnapshot(m)

	// Verify both identical-text prompts are shown with distinct _meta markers.
	c, _ := b.host.ChatState(m.chat)
	if len(c.QueuedMessages) != 2 {
		t.Fatalf("queued = %+v, want 2", c.QueuedMessages)
	}
	for i, wantID := range []string{q1, q2} {
		if gotID, ok := queuedIDOf(c.QueuedMessages[i].Message); !ok || gotID != wantID {
			t.Fatalf("queued[%d] meta = (%q, %v), want %q", i, gotID, ok, wantID)
		}
	}

	// Agent goes idle -> active turn ends -> go-ahp promotes queued:q1.
	fh.setWorking(false)
	fh.syncInfoEvent(m)

	waitCond(t, 2*time.Second, "q1 claimed by promoted turn", func() bool {
		return m.stands(q1)
	})
	c, _ = b.host.ChatState(m.chat)
	if len(c.QueuedMessages) != 1 || c.QueuedMessages[0].Id != queuedPrefix+q2 {
		t.Fatalf("remaining queued = %q, want only %s", queuedIDs(c), queuedPrefix+q2)
	}
	if got := fh.deliveredTexts(); !slices.Equal(got, []string{"work"}) {
		t.Fatalf("host delivered = %q, want no duplicate SendPrompt", got)
	}
}

// 2. Stale gone entry does not swallow a new un-marked turn with identical text ("yes").
func TestQueueStaleGoneDoesNotSwallowUnmarkedTurn(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	fh.setWorking(true)
	fh.deliverLocked("work")
	q1 := fh.enqueueFromOther("yes")
	fh.syncSnapshot(m)

	// Remove queued:q1 from chat, then empty host queue so q1 lands in m.gone.
	if _, err := b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + q1,
	}}); err != nil {
		t.Fatal(err)
	}
	fh.cancelFromOther(q1)
	fh.syncQueueEvent(m)

	// Complete the current turn so a client can start a fresh un-marked "yes" turn.
	fh.setWorking(false)
	fh.syncSnapshot(m)

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type:      ahptypes.ActionTypeChatTurnStarted,
		TurnId:    "t-unmarked",
		StartedAt: now(),
		Message:   userMessage("yes"),
	}}); reason != "" {
		t.Fatalf("turnStarted rejected: %s", reason)
	}

	waitCond(t, 2*time.Second, "unmarked yes delivered to host", func() bool {
		return slices.Equal(fh.deliveredTexts(), []string{"work", "yes"})
	})
}

// 3. Host accepts request, response dropped once -> retry with same client_seq
// results in exactly 1 host queue item.
func TestQueueRetrySameClientSeqAfterDroppedResponse(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	fh.setWorking(true)
	fh.deliverLocked("work")
	fh.syncSnapshot(m)

	fh.mu.Lock()
	fh.dropNext = 1
	fh.mu.Unlock()

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type:    ahptypes.ActionTypeChatPendingMessageSet,
		Kind:    ahptypes.PendingMessageKindQueued,
		Id:      "local-1",
		Message: userMessage("once"),
	}}); reason != "" {
		t.Fatalf("pendingMessageSet rejected: %s", reason)
	}

	waitCond(t, 2*time.Second, "retried enqueue settled on host", func() bool {
		return len(fh.recordedAttempts()) >= 2 && len(fh.queueItems()) == 1
	})
	drainLane(t, b, m)

	items := fh.queueItems()
	if len(items) != 1 || items[0].GetText() != "once" {
		t.Fatalf("host queue = %+v, want exactly 1 item 'once'", items)
	}
	attempts := fh.recordedAttempts()
	if len(attempts) < 2 {
		t.Fatalf("attempts = %d, want >= 2", len(attempts))
	}
	if attempts[0].GetClientSeq() == 0 || attempts[0].GetClientSeq() != attempts[1].GetClientSeq() {
		t.Fatalf("retry changed client_seq: %d -> %d", attempts[0].GetClientSeq(), attempts[1].GetClientSeq())
	}

	fh.syncQueueEvent(m)
	c, _ := b.host.ChatState(m.chat)
	if got := queuedIDs(c); !slices.Equal(got, []string{"queued:q1=once"}) {
		t.Fatalf("chat queued = %q, want [queued:q1=once]", got)
	}
}

// 4. Transient cancel failure -> stays hidden while retrying until removed from host queue.
func TestQueueTransientCancelFailureStaysHiddenUntilSettled(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	fh.setWorking(true)
	fh.deliverLocked("work")
	q1 := fh.enqueueFromOther("drop-me")
	fh.syncSnapshot(m)

	firstFailed := make(chan struct{})
	release := make(chan struct{})
	var failCount int
	var gateMu sync.Mutex

	b.action = func(ctx context.Context, req *protocol.SessionAction) (*protocol.SessionActionResult, error) {
		if req.GetCancelQueued() != nil {
			gateMu.Lock()
			failCount++
			n := failCount
			gateMu.Unlock()
			if n == 1 {
				close(firstFailed)
				return nil, errors.New("transient cancel error")
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return fh.action(ctx, req)
	}

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved,
		Kind: ahptypes.PendingMessageKindQueued,
		Id:   queuedPrefix + q1,
	}}); reason != "" {
		t.Fatalf("pendingMessageRemoved rejected: %s", reason)
	}

	<-firstFailed
	// Host still has q1 while cancel is retrying: syncing must NOT re-show it!
	fh.syncQueueEvent(m)
	c, _ := b.host.ChatState(m.chat)
	if len(c.QueuedMessages) != 0 {
		t.Fatalf("cancelled prompt reappeared while retrying: %q", queuedIDs(c))
	}

	// Let retry succeed.
	close(release)
	waitCond(t, 2*time.Second, "q1 cancelled on host", func() bool {
		return len(fh.queueItems()) == 0
	})
	drainLane(t, b, m)

	fh.syncQueueEvent(m)
	c, _ = b.host.ChatState(m.chat)
	if len(c.QueuedMessages) != 0 {
		t.Fatalf("chat queued after settle = %q, want empty", queuedIDs(c))
	}
	if !slices.Equal(fh.cancelledIDs(), []string{q1}) {
		t.Fatalf("cancelled IDs = %q, want [%s]", fh.cancelledIDs(), q1)
	}
}

// 5. Editing queued:q1 while idle promotes edited turn immediately -> original q1
// cancelled, only edited text delivered once.
func TestQueueEditWhileIdleCancelsOriginalNoDoubleDelivery(t *testing.T) {
	for _, preserveMeta := range []bool{true, false} {
		name := "preserve_meta"
		if !preserveMeta {
			name = "strip_meta"
		}
		t.Run(name, func(t *testing.T) {
			b, m, fh := setupQueueTest(t)
			q1 := fh.enqueueFromOther("original")
			fh.syncSnapshot(m)

			c, _ := b.host.ChatState(m.chat)
			if c.ActiveTurn != nil || len(c.QueuedMessages) != 1 {
				t.Fatalf("precondition failed: active=%v queued=%q", c.ActiveTurn, queuedIDs(c))
			}

			edited := userMessage("edited")
			if preserveMeta {
				edited = queuedMessage(q1, "edited")
			}
			cli := connectTestClient(t, b, "c1", m.chat)
			if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
				Type:    ahptypes.ActionTypeChatPendingMessageSet,
				Kind:    ahptypes.PendingMessageKindQueued,
				Id:      queuedPrefix + q1,
				Message: edited,
			}}); reason != "" {
				t.Fatalf("edit rejected: %s", reason)
			}

			waitCond(t, 2*time.Second, "original cancelled and edited delivered", func() bool {
				return len(fh.queueItems()) == 0 && len(fh.deliveredTexts()) == 1
			})
			drainLane(t, b, m)

			if got := fh.deliveredTexts(); !slices.Equal(got, []string{"edited"}) {
				t.Fatalf("delivered = %q, want [edited]", got)
			}
			if got := fh.cancelledIDs(); !slices.Equal(got, []string{q1}) {
				t.Fatalf("cancelled = %q, want [%s]", got, q1)
			}
		})
	}
}

// 6. Client A edits + Client B deletes (both orderings) -> no hidden prompt left behind.
func TestQueueConcurrentEditAndDeleteBothOrderings(t *testing.T) {
	t.Run("delete_then_edit", func(t *testing.T) {
		b, m, fh := setupQueueTest(t)
		fh.setWorking(true)
		fh.deliverLocked("work")
		q1 := fh.enqueueFromOther("orig")
		fh.syncSnapshot(m)

		cliA := connectTestClient(t, b, "client-a", m.chat)
		cliB := connectTestClient(t, b, "client-b", m.chat)

		if reason := cliB.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
			Type: ahptypes.ActionTypeChatPendingMessageRemoved,
			Kind: ahptypes.PendingMessageKindQueued,
			Id:   queuedPrefix + q1,
		}}); reason != "" {
			t.Fatalf("B delete rejected: %s", reason)
		}
		if reason := cliA.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
			Type:    ahptypes.ActionTypeChatPendingMessageSet,
			Kind:    ahptypes.PendingMessageKindQueued,
			Id:      queuedPrefix + q1,
			Message: queuedMessage(q1, "edited"),
		}}); reason != "" {
			t.Fatalf("A edit rejected: %s", reason)
		}

		waitCond(t, 2*time.Second, "host queue empty", func() bool {
			return len(fh.queueItems()) == 0
		})
		drainLane(t, b, m)
		fh.syncQueueEvent(m)

		c, _ := b.host.ChatState(m.chat)
		if len(c.QueuedMessages) != 0 {
			t.Fatalf("chat queued = %q, want empty", queuedIDs(c))
		}
		if len(fh.queueItems()) != 0 {
			t.Fatalf("host queue = %+v, want empty", fh.queueItems())
		}
	})

	t.Run("edit_then_delete_before_rewrite_takes", func(t *testing.T) {
		b, m, fh := setupQueueTest(t)
		fh.setWorking(true)
		fh.deliverLocked("work")
		q1 := fh.enqueueFromOther("orig")
		fh.syncSnapshot(m)

		// Pause m.lane briefly so A's edit and B's delete both commit on go-ahp
		// before rewrite executes on m.lane.
		block := make(chan struct{})
		blocked := make(chan struct{})
		m.lane.enqueue(b, m.ctx, func() {
			close(blocked)
			<-block
		})
		<-blocked
		b.queueOpTimeout = 10 * time.Millisecond

		cliA := connectTestClient(t, b, "client-a", m.chat)
		cliB := connectTestClient(t, b, "client-b", m.chat)

		if reason := cliA.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
			Type:    ahptypes.ActionTypeChatPendingMessageSet,
			Kind:    ahptypes.PendingMessageKindQueued,
			Id:      queuedPrefix + q1,
			Message: queuedMessage(q1, "edited"),
		}}); reason != "" {
			t.Fatalf("A edit rejected: %s", reason)
		}
		if reason := cliB.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
			Type: ahptypes.ActionTypeChatPendingMessageRemoved,
			Kind: ahptypes.PendingMessageKindQueued,
			Id:   queuedPrefix + q1,
		}}); reason != "" {
			t.Fatalf("B delete rejected: %s", reason)
		}

		close(block)
		waitCond(t, 2*time.Second, "host queue empty after edit+delete", func() bool {
			return len(fh.queueItems()) == 0
		})
		drainLane(t, b, m)
		fh.syncQueueEvent(m)

		c, _ := b.host.ChatState(m.chat)
		if len(c.QueuedMessages) != 0 {
			t.Fatalf("chat queued = %q, want empty", queuedIDs(c))
		}
		if len(fh.queueItems()) != 0 {
			t.Fatalf("host queue = %+v, want empty", fh.queueItems())
		}
	})
}

// 7. Message restored after queue rejection has local: ID and survives re-editing without vanishing.
func TestQueueRestoredLocalIDSurvivesReEditing(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	fh.setWorking(true)
	fh.deliverLocked("work")
	q1 := fh.enqueueFromOther("orig")
	fh.syncSnapshot(m)

	fh.mu.Lock()
	fh.rejectEnqueue = &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "queue unsupported"}
	fh.mu.Unlock()

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type:    ahptypes.ActionTypeChatPendingMessageSet,
		Kind:    ahptypes.PendingMessageKindQueued,
		Id:      queuedPrefix + q1,
		Message: queuedMessage(q1, "edit1"),
	}}); reason != "" {
		t.Fatalf("edit1 rejected: %s", reason)
	}

	var localID string
	waitCond(t, 2*time.Second, "restored with local: ID", func() bool {
		c, _ := b.host.ChatState(m.chat)
		if len(c.QueuedMessages) != 1 {
			return false
		}
		if !strings.HasPrefix(c.QueuedMessages[0].Id, localPrefix) {
			return false
		}
		localID = c.QueuedMessages[0].Id
		return c.QueuedMessages[0].Message.Text == "edit1"
	})
	drainLane(t, b, m)

	c, _ := b.host.ChatState(m.chat)
	if _, hasMeta := queuedIDOf(c.QueuedMessages[0].Message); hasMeta {
		t.Fatalf("restored local message retained queued _meta: %+v", c.QueuedMessages[0].Message.Meta)
	}

	// Re-edit the local: message while queue is still unsupported: must NOT vanish.
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type:    ahptypes.ActionTypeChatPendingMessageSet,
		Kind:    ahptypes.PendingMessageKindQueued,
		Id:      localID,
		Message: userMessage("edit2"),
	}}); reason != "" {
		t.Fatalf("edit2 rejected: %s", reason)
	}
	waitCond(t, 2*time.Second, "edit2 restored under same local: ID", func() bool {
		st, _ := b.host.ChatState(m.chat)
		return len(st.QueuedMessages) == 1 && st.QueuedMessages[0].Id == localID && st.QueuedMessages[0].Message.Text == "edit2"
	})
	drainLane(t, b, m)

	// Now allow host queueing and re-edit once more -> should move to host queue.
	fh.mu.Lock()
	fh.rejectEnqueue = nil
	fh.mu.Unlock()
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type:    ahptypes.ActionTypeChatPendingMessageSet,
		Kind:    ahptypes.PendingMessageKindQueued,
		Id:      localID,
		Message: userMessage("edit3"),
	}}); reason != "" {
		t.Fatalf("edit3 rejected: %s", reason)
	}
	waitCond(t, 2*time.Second, "edit3 accepted by host queue", func() bool {
		items := fh.queueItems()
		return len(items) == 1 && items[0].GetText() == "edit3"
	})
	drainLane(t, b, m)
	fh.syncQueueEvent(m)

	c, _ = b.host.ChatState(m.chat)
	if got := queuedIDs(c); !slices.Equal(got, []string{"queued:q2=edit3"}) {
		t.Fatalf("chat queued = %q, want [queued:q2=edit3]", got)
	}
}

// 8. Client direct turnStarted{queuedMessageId} handled properly both with and without marker.
func TestQueueDirectTurnStartedWithQueuedMessageID(t *testing.T) {
	t.Run("with_marker", func(t *testing.T) {
		b, m, fh := setupQueueTest(t)
		q1 := fh.enqueueFromOther("hello")
		fh.syncSnapshot(m)

		qid := queuedPrefix + q1
		cli := connectTestClient(t, b, "c1", m.chat)
		if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
			Type:            ahptypes.ActionTypeChatTurnStarted,
			TurnId:          "t-with",
			StartedAt:       now(),
			Message:         queuedMessage(q1, "hello"),
			QueuedMessageId: &qid,
		}}); reason != "" {
			t.Fatalf("turnStarted rejected: %s", reason)
		}

		waitCond(t, 2*time.Second, "q1 claimed by direct turnStarted", func() bool {
			return m.stands(q1)
		})
		drainLane(t, b, m)

		if got := fh.deliveredTexts(); len(got) != 0 {
			t.Fatalf("unexpected direct SendPrompt: %q", got)
		}
		if got := fh.cancelledIDs(); len(got) != 0 {
			t.Fatalf("claimed prompt should not be cancelled: %q", got)
		}
		if items := fh.queueItems(); len(items) != 1 || items[0].GetId() != q1 {
			t.Fatalf("host queue = %+v, want [%s]", items, q1)
		}
	})

	t.Run("without_marker", func(t *testing.T) {
		b, m, fh := setupQueueTest(t)
		q1 := fh.enqueueFromOther("hello")
		fh.syncSnapshot(m)

		qid := queuedPrefix + q1
		cli := connectTestClient(t, b, "c1", m.chat)
		if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
			Type:            ahptypes.ActionTypeChatTurnStarted,
			TurnId:          "t-without",
			StartedAt:       now(),
			Message:         userMessage("hello"),
			QueuedMessageId: &qid,
		}}); reason != "" {
			t.Fatalf("turnStarted rejected: %s", reason)
		}

		waitCond(t, 2*time.Second, "unmarked turn delivered and old q1 cancelled", func() bool {
			return slices.Equal(fh.deliveredTexts(), []string{"hello"}) && len(fh.queueItems()) == 0
		})
		drainLane(t, b, m)

		if got := fh.cancelledIDs(); !slices.Equal(got, []string{q1}) {
			t.Fatalf("cancelled = %q, want [%s]", got, q1)
		}
	})
}

// 9. After normal turn end, queuedID is cleared so a recreated host's new q1
// is shown properly; also verifies ownSeq prevents flicker when Queue event
// arrives before StartTurn's RPC response.
func TestQueueClaimClearedOnTurnEndAndOwnSeqNoFlicker(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	m.mu.Lock()
	m.queueFirst = true
	m.mu.Unlock()

	// Deliver Queue event synchronously inside b.action BEFORE StartTurn's RPC returns.
	var sawFlicker bool
	fh.onAction = func(req *protocol.SessionAction) {
		if sp := req.GetSendPrompt(); sp != nil && sp.GetQueue() {
			fh.syncQueueEvent(m)
			c, _ := b.host.ChatState(m.chat)
			if len(c.QueuedMessages) != 0 {
				sawFlicker = true
			}
		}
	}

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type:      ahptypes.ActionTypeChatTurnStarted,
		TurnId:    "t-first",
		StartedAt: now(),
		Message:   userMessage("first"),
	}}); reason != "" {
		t.Fatalf("turnStarted rejected: %s", reason)
	}

	waitCond(t, 2*time.Second, "first turn queued as q1", func() bool {
		return m.stands("q1")
	})
	if sawFlicker {
		t.Fatal("ownSeq failed to prevent flicker when HostEvent_Queue arrived before RPC response")
	}

	// Host delivers q1, chat adopts the turn, and turn ends normally.
	if _, _, ok := fh.deliverHead(); !ok {
		t.Fatal("expected q1 in host queue")
	}
	fh.syncChatEvent(m)
	fh.setWorking(false)
	fh.syncSnapshot(m)

	if m.stands("q1") {
		t.Fatal("queuedID was not cleared after turn completed")
	}

	// Recreated host reuses q1 with new text -> must be shown in chat.
	fh.recreate()
	q1New := fh.enqueueFromOther("recreated")
	if q1New != "q1" {
		t.Fatalf("recreated ID = %q, want q1", q1New)
	}
	fh.syncQueueEvent(m)

	c, _ := b.host.ChatState(m.chat)
	if got := queuedIDs(c); !slices.Equal(got, []string{"queued:q1=recreated"}) {
		t.Fatalf("chat queued after recreate = %q, want [queued:q1=recreated]", got)
	}
}

// CancelTurn must takeQueued BEFORE turnEnded so a queued turn is cancelled
// in the host queue instead of sending Escape.
func TestCancelTurnTakesQueuedBeforeTurnEnded(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	m.mu.Lock()
	m.queueFirst = true
	m.mu.Unlock()

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type:      ahptypes.ActionTypeChatTurnStarted,
		TurnId:    "t-cancel",
		StartedAt: now(),
		Message:   userMessage("cancel-me"),
	}}); reason != "" {
		t.Fatalf("turnStarted rejected: %s", reason)
	}
	waitCond(t, 2*time.Second, "turn queued as q1", func() bool {
		return m.stands("q1")
	})

	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
		Type:   ahptypes.ActionTypeChatTurnCancelled,
		TurnId: "t-cancel",
	}}); reason != "" {
		t.Fatalf("turnCancelled rejected: %s", reason)
	}

	waitCond(t, 2*time.Second, "q1 cancelled on host", func() bool {
		return slices.Equal(fh.cancelledIDs(), []string{"q1"})
	})
	fh.mu.Lock()
	escapes := fh.escapes
	fh.mu.Unlock()
	if escapes != 0 {
		t.Fatalf("escapes = %d, want 0 when prompt was still in host queue", escapes)
	}
}

// Reordering queued messages from a client restores the host queue's order.
func TestQueueReorderRestoresHostOrder(t *testing.T) {
	b, m, fh := setupQueueTest(t)
	fh.setWorking(true)
	fh.deliverLocked("work")
	q1 := fh.enqueueFromOther("one")
	q2 := fh.enqueueFromOther("two")
	fh.syncSnapshot(m)

	cli := connectTestClient(t, b, "c1", m.chat)
	if reason := cli.dispatch(t, m.chat, ahptypes.StateAction{Value: &ahptypes.ChatQueuedMessagesReorderedAction{
		Type:  ahptypes.ActionTypeChatQueuedMessagesReordered,
		Order: []string{queuedPrefix + q2, queuedPrefix + q1},
	}}); reason != "" {
		t.Fatalf("reorder rejected: %s", reason)
	}

	waitCond(t, 2*time.Second, "host queue order restored", func() bool {
		c, _ := b.host.ChatState(m.chat)
		return slices.Equal(queuedIDs(c), []string{"queued:q1=one", "queued:q2=two"})
	})
}

// 10. Immediately after activeClientSet, resubscribes with Approvals: true
// without waiting for the 2s reconcile polling loop.
func TestImmediatePresenceResubscribesOnActiveClientSet(t *testing.T) {
	subs := make(chan *protocol.SubscribeSession, 8)
	dial := func(ctx context.Context) (*client.Client, error) {
		return client.DialFunc(ctx, func(dctx context.Context) (net.Conn, error) {
			cConn, sConn := net.Pipe()
			go serveFakeSubscribeConn(sConn, subs)
			return cConn, nil
		})
	}

	b, err := New(Options{
		Dial:              dial,
		MaxDispatchPerSec: 1e6,
		MaxDispatchBurst:  10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	// Add session without running b.Run (no 2s reconcile ticker).
	info := &protocol.SessionInfo{Id: "s1", Agent: "claude", State: protocol.StateRunning}
	if err := b.add(b.ctx, info); err != nil {
		t.Fatalf("add session: %v", err)
	}

	// First subscription is observer mode (Approvals: false, Observer: true).
	select {
	case sub := <-subs:
		if sub.GetApprovals() || !sub.GetObserver() {
			t.Fatalf("initial subscribe = approvals:%v observer:%v, want false/true", sub.GetApprovals(), sub.GetObserver())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial SubscribeSession")
	}

	cli := connectTestClient(t, b, "client-1", SessionURI("s1"))
	displayName := "VS Code"
	start := time.Now()
	if reason := cli.dispatch(t, SessionURI("s1"), ahptypes.StateAction{Value: &ahptypes.SessionActiveClientSetAction{
		Type: ahptypes.ActionTypeSessionActiveClientSet,
		ActiveClient: ahptypes.SessionActiveClient{
			ClientId:    "client-1",
			DisplayName: &displayName,
		},
	}}); reason != "" {
		t.Fatalf("activeClientSet rejected: %s", reason)
	}

	// Must resubscribe immediately (well under listEvery = 2s) with Approvals: true.
	select {
	case sub := <-subs:
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("resubscribe took %v, expected immediate reaction without polling", elapsed)
		}
		if !sub.GetApprovals() || sub.GetObserver() || sub.GetClientName() != "VS Code (AHP)" {
			t.Fatalf("resubscribe = approvals:%v observer:%v name:%q, want true/false/'VS Code (AHP)'",
				sub.GetApprovals(), sub.GetObserver(), sub.GetClientName())
		}
	case <-time.After(time.Second):
		t.Fatal("did not resubscribe immediately after activeClientSet")
	}

	// Removing the active client immediately drops back to observer mode.
	if reason := cli.dispatch(t, SessionURI("s1"), ahptypes.StateAction{Value: &ahptypes.SessionActiveClientRemovedAction{
		Type:     ahptypes.ActionTypeSessionActiveClientRemoved,
		ClientId: "client-1",
	}}); reason != "" {
		t.Fatalf("activeClientRemoved rejected: %s", reason)
	}
	select {
	case sub := <-subs:
		if sub.GetApprovals() || !sub.GetObserver() {
			t.Fatalf("after remove subscribe = approvals:%v observer:%v, want false/true", sub.GetApprovals(), sub.GetObserver())
		}
	case <-time.After(time.Second):
		t.Fatal("did not resubscribe immediately after activeClientRemoved")
	}
}

func serveFakeSubscribeConn(conn net.Conn, subs chan<- *protocol.SubscribeSession) {
	defer func() { _ = conn.Close() }()
	s := transport.NewStream(conn)
	env, err := s.Recv()
	if err != nil {
		return
	}
	if err := s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
		Node: &protocol.Node{Id: "node-1", Source: "self"},
	}); err != nil {
		return
	}
	for {
		env, err := s.Recv()
		if err != nil {
			return
		}
		if env.Type() != protocol.TypeSubscribeSession {
			continue
		}
		req, err := transport.Reply[*protocol.SubscribeSession](env)
		if err != nil {
			return
		}
		subs <- req
		if err := s.Send(protocol.TypeHostSubscribed, env.GetId(), &protocol.HostSubscribed{
			State: &protocol.HostState{
				Info: &protocol.SessionInfo{Id: req.GetSessionId(), Agent: "claude", Status: protocol.AgentIdle},
				Chat: &protocol.Chat{Conversation: "c"},
			},
		}); err != nil {
			return
		}
		// Keep stream open until client cancels/closes it.
		_, _ = s.Recv()
		return
	}
}

func TestIsSettledErrorHandlesDeliveryUncertainAndTransientErrors(t *testing.T) {
	if !isSettledError(&protocol.CodedError{Code: protocol.CodeDeliveryUncertain, Message: "ack lost"}) {
		t.Fatal("CodeDeliveryUncertain must be treated as settled (no auto-retry)")
	}
	if !isSettledError(&protocol.CodedError{Code: protocol.CodeNotTaken, Message: "refused"}) {
		t.Fatal("CodeNotTaken must be treated as settled")
	}
	if !isSettledError(&protocol.CodedError{Code: protocol.CodeUnsupported, Message: "unsupported"}) {
		t.Fatal("CodeUnsupported must be treated as settled")
	}
	if isSettledError(errors.New("acp prompt queue is full")) {
		t.Fatal("uncoded transient error must remain retryable")
	}
}
