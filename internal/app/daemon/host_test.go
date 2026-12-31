//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// hostFollower is a front-end following a session's host: each state it
// held, copied.
type hostFollower struct {
	t      *testing.T
	states chan *protocol.HostState
	cancel context.CancelFunc
	done   chan *protocol.HostState
}

func followHost(t *testing.T, c *client.Client, req *protocol.SubscribeSession, held *protocol.HostState) *hostFollower {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	f := &hostFollower{t: t, states: make(chan *protocol.HostState, 1024), cancel: cancel, done: make(chan *protocol.HostState, 1)}
	go func() {
		last, _ := c.FollowSession(ctx, req, held, func(st *protocol.HostState, _ *protocol.HostEvent) {
			f.states <- proto.CloneOf(st)
		})
		f.done <- last
	}()
	t.Cleanup(cancel)
	return f
}

// until is the first state the follower holds that ok takes.
func (f *hostFollower) until(what string, ok func(*protocol.HostState) bool) *protocol.HostState {
	f.t.Helper()
	timeout := time.After(10 * time.Second)
	var last *protocol.HostState
	for {
		select {
		case st := <-f.states:
			if ok(st) {
				return st
			}
			last = st
		case <-timeout:
			f.t.Fatalf("no state with %s; the last was %v", what, last)
		}
	}
}

// stop ends the follow and returns the state it held last.
func (f *hostFollower) stop() *protocol.HostState {
	f.cancel()
	return <-f.done
}

func clientIDs(st *protocol.HostState) []string {
	var out []string
	for _, c := range st.GetClients().GetClients() {
		out = append(out, c.GetId())
	}
	return out
}

func lastText(st *protocol.HostState) string {
	msgs := st.GetChat().GetMessages()
	if len(msgs) == 0 {
		return ""
	}
	return msgs[len(msgs)-1].GetText()
}

// claudeLog is a Claude log of session s, records appended to it in turn.
// It is bound to s once it has its first: its identity is read from it
// once.
type claudeLog struct {
	t     *testing.T
	s     *session.Session
	path  string
	at    time.Time
	n     int
	bound bool
}

func newClaudeLog(t *testing.T, s *session.Session) *claudeLog {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return &claudeLog{t: t, s: s, path: path, at: time.Now().UTC()}
}

func (l *claudeLog) add(role, text string) {
	l.t.Helper()
	l.at = l.at.Add(time.Second)
	l.n++
	rec := map[string]any{"type": role, "sessionId": "c", "cwd": l.s.Info().GetProject(), "timestamp": l.at.Format(time.RFC3339Nano), "uuid": fmt.Sprintf("u%d", l.n)}
	if role == "user" {
		rec["message"] = map[string]any{"role": "user", "content": text}
	} else {
		rec["message"] = map[string]any{"id": fmt.Sprintf("m%d", l.n), "role": "assistant", "content": []map[string]any{{"type": "text", "text": text}}}
	}
	l.write(rec)
}

// queue appends a prompt the agent took in while it worked, as Claude Code
// logs one: an attachment record, not a user's turn.
func (l *claudeLog) queue(text string) {
	l.t.Helper()
	l.at = l.at.Add(time.Second)
	l.n++
	l.write(map[string]any{"type": "attachment", "sessionId": "c", "cwd": l.s.Info().GetProject(), "timestamp": l.at.Format(time.RFC3339Nano), "uuid": fmt.Sprintf("u%d", l.n),
		"attachment": map[string]any{"type": "queued_command", "prompt": text, "source_uuid": fmt.Sprintf("q%d", l.n), "commandMode": "prompt", "origin": map[string]any{"kind": "human"}}})
}

func (l *claudeLog) write(rec map[string]any) {
	l.t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		l.t.Fatal(err)
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		l.t.Fatal(err)
	}
	if !l.bound {
		l.bound = true
		l.s.SetConversation("c", l.path)
	}
}

// heldHost is session s's host, held until the test ends.
func heldHost(t *testing.T, d *Daemon, s *session.Session) *sessionHost {
	t.Helper()
	h, let, err := d.host(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(let)
	return h
}

func act(t *testing.T, c *client.Client, req *protocol.SessionAction) *protocol.SessionActionResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := c.SessionAction(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Two front-ends of one session share its host: who is there, the draft,
// the conversation and the queue. An action sent twice is taken once, and
// one that leaves and comes back is replayed what it missed.
func TestSessionHostIsSharedByItsFrontEnds(t *testing.T) {
	d := meshDaemon(t, "host")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	log := newClaudeLog(t, s)
	log.add("user", "Look at the build")
	log.add("assistant", "Reading the logs.")

	desk := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", ClientName: "desktop", Approvals: true}, nil)
	first := desk.until("the session", func(st *protocol.HostState) bool {
		return st.GetInfo().GetId() == "agent" && lastText(st) == "Reading the logs."
	})
	if first.GetSeq() == 0 {
		t.Fatal("the state has no seq")
	}
	phone := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "phone"}, nil)
	both := func(st *protocol.HostState) bool { return len(clientIDs(st)) == 2 }
	desk.until("both front-ends", both)
	st := phone.until("both front-ends", both)
	if c := st.GetClients().GetClients()[0]; c.GetId() != "desk" || c.GetName() != "desktop" || !c.GetApprovals() {
		t.Fatalf("first client: %v", c)
	}

	c := dialDaemon(t, d)
	res := act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "Fix the build"}}})
	if res.GetSeq() == 0 || res.GetDuplicate() {
		t.Fatalf("set_draft: %v", res)
	}
	phone.until("the desk's draft", func(st *protocol.HostState) bool {
		return st.GetDraft().GetText() == "Fix the build" && st.GetDraft().GetClientId() == "desk"
	})
	again := act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "Something else"}}})
	if !again.GetDuplicate() || again.GetSeq() != res.GetSeq() {
		t.Fatalf("the action sent again: %v", again)
	}
	if h := heldHost(t, d, s); h.snapshot().GetDraft().GetText() != "Fix the build" {
		t.Fatal("an action sent again was taken again")
	}

	log.add("user", "Fix the build")
	log.add("assistant", "Fixed it.")
	for _, f := range []*hostFollower{desk, phone} {
		f.until("the new turn", func(st *protocol.HostState) bool {
			return lastText(st) == "Fixed it." && len(st.GetChat().GetMessages()) == 4
		})
	}

	q := act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "phone", ClientSeq: 1, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "Then run the tests", Queue: true}}})
	if !q.GetQueued() {
		t.Fatalf("send_prompt with queue: %v", q)
	}
	st = desk.until("the queued prompt", func(st *protocol.HostState) bool { return len(st.GetQueue().GetItems()) == 1 })
	item := st.GetQueue().GetItems()[0]
	if item.GetText() != "Then run the tests" || item.GetOrigin().GetClientId() != "phone" {
		t.Fatalf("queued: %v", item)
	}
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 2, Action: &protocol.SessionAction_CancelQueued{CancelQueued: &protocol.HostCancelQueued{Id: item.GetId()}}})
	phone.until("the queue emptied", func(st *protocol.HostState) bool { return len(st.GetQueue().GetItems()) == 0 })

	// The desk goes: the phone carries on with the session as it was, and
	// its approvals still wait for a window a while.
	held := desk.stop()
	phone.until("the phone alone", func(st *protocol.HostState) bool { return len(clientIDs(st)) == 1 && clientIDs(st)[0] == "phone" })
	if !d.approvals.watchingSession("agent") {
		t.Fatal("the approvals of a session handed over went to the terminal")
	}

	// It comes back, and is replayed what came while it was away.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var replay *protocol.HostSubscribed
	_ = dialDaemon(t, d).SubscribeSession(ctx, &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", LastSeenSeq: held.GetSeq()}, func(first *protocol.HostSubscribed, _ *protocol.HostEvent) error {
		replay = first
		return context.Canceled
	})
	if replay == nil || replay.GetState() != nil || len(replay.GetReplay()) == 0 {
		t.Fatalf("coming back: %v", replay)
	}
	for _, ev := range replay.GetReplay() {
		if !protocol.ApplyHostEvent(held, ev) {
			t.Fatalf("a replayed event does not apply: %v", ev)
		}
	}
	if ids := clientIDs(held); len(ids) != 1 || ids[0] != "phone" {
		t.Fatalf("replayed clients: %v", ids)
	}
	// A seq of an earlier run is sent the state whole.
	_ = dialDaemon(t, d).SubscribeSession(ctx, &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", LastSeenSeq: 7}, func(first *protocol.HostSubscribed, _ *protocol.HostEvent) error {
		replay = first
		return context.Canceled
	})
	if replay.GetState() == nil || replay.GetState().GetDraft().GetText() != "Fix the build" {
		t.Fatalf("an earlier run's seq: %v", replay)
	}
}

// An observer follows a host as its front-ends do, but is none of them:
// they are not shown it, and it holds no approvals, even when it asks to.
func TestSessionHostObserverIsNotAFrontEnd(t *testing.T) {
	d := meshDaemon(t, "host-observer")
	addSessionOf(t, d, "agent", "claude")

	bridge := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "AHP", Approvals: true, Observer: true}, nil)
	bridge.until("the session", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == "agent" })
	desk := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", ClientName: "desktop"}, nil)
	desk.until("the desk alone", func(st *protocol.HostState) bool {
		ids := clientIDs(st)
		return len(ids) == 1 && ids[0] == "desk"
	})
	if d.approvals.watchingSession("agent") {
		t.Fatal("an observer holds the session's approvals")
	}

	// It is told what the front-ends do, and acts as one of them.
	c := dialDaemon(t, d)
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "from the desk"}}})
	bridge.until("the desk's draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "from the desk" })
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "bridge", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "from AHP"}}})
	st := desk.until("the bridge's draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "from AHP" })
	if ids := clientIDs(st); len(ids) != 1 || ids[0] != "desk" {
		t.Fatalf("an observer's action made it a client: %v", ids)
	}

	// Following as a front-end, it is shown, and leaving it is not.
	present := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "VS Code (AHP)"}, nil)
	desk.until("the bridge shown", func(st *protocol.HostState) bool { return slices.Contains(clientIDs(st), "bridge") })
	present.stop()
	desk.until("the bridge gone", func(st *protocol.HostState) bool { return !slices.Contains(clientIDs(st), "bridge") })
	bridge.stop()
	s, _ := d.sessions.get("agent")
	if ids := clientIDs(heldHost(t, d, s).snapshot()); len(ids) != 1 || ids[0] != "desk" {
		t.Fatalf("clients after the observer left: %v", ids)
	}
}

// A prompt queued waits while the agent works, and goes once it is at its
// prompt, the front-ends told who sent it.
func TestSessionHostDeliversItsQueue(t *testing.T) {
	d := meshDaemon(t, "host-queue")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	newClaudeLog(t, s)
	s.SetStatus(protocol.AgentWorking)

	f := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk"}, nil)
	f.until("the session", func(st *protocol.HostState) bool { return st.GetInfo().GetStatus() == protocol.AgentWorking })
	c := dialDaemon(t, d)
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "phone", ClientSeq: 1, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "Then run the tests", Queue: true}}})
	f.until("the queued prompt", func(st *protocol.HostState) bool { return len(st.GetQueue().GetItems()) == 1 })
	h := heldHost(t, d, s)
	h.deliver(t.Context(), s)
	if len(h.snapshot().GetQueue().GetItems()) != 1 {
		t.Fatal("a prompt went to an agent at work")
	}

	h.mu.Lock()
	sub := &hostSub{client: "probe", cursor: h.state.GetSeq(), wake: make(chan struct{}, 1)}
	h.subs[sub] = struct{}{}
	h.mu.Unlock()
	s.SetStatus(protocol.AgentIdle)
	f.until("the queue emptied", func(st *protocol.HostState) bool { return len(st.GetQueue().GetItems()) == 0 })
	events, _ := h.pending(sub)
	var prompt *protocol.HostEvent
	for _, ev := range events {
		if ev.GetPrompt() != nil {
			prompt = ev
		}
	}
	if prompt == nil || prompt.GetPrompt().GetText() != "Then run the tests" || prompt.GetPrompt().GetQueuedId() == "" || prompt.GetOrigin().GetClientId() != "phone" {
		t.Fatalf("the prompt sent: %v", prompt)
	}
}

// A front-end on one node hands a session of another to a front-end
// there: the draft written on the first is the second's.
func TestSessionHostAcrossNodes(t *testing.T) {
	a := meshDaemon(t, "host-a")
	b := meshDaemon(t, "host-b", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	addSessionOf(t, b, "agent", "claude")
	s, _ := b.sessions.get("agent")
	log := newClaudeLog(t, s)
	log.add("user", "Look at the build")
	waitFor(t, "the other node", func() bool { return lists(t.Context(), dialDaemon(t, a), "agent") })

	node := b.config().NodeID
	laptop := followHost(t, dialDaemon(t, a), &protocol.SubscribeSession{NodeId: node, SessionId: "agent", ClientId: "laptop"}, nil)
	laptop.until("the session", func(st *protocol.HostState) bool { return lastText(st) == "Look at the build" })
	act(t, dialDaemon(t, a), &protocol.SessionAction{NodeId: node, SessionId: "agent", ClientId: "laptop", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "and the tests"}}})
	laptop.until("its draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "and the tests" })
	laptop.stop()

	desk := followHost(t, dialDaemon(t, b), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk"}, nil)
	desk.until("the laptop's draft", func(st *protocol.HostState) bool {
		return st.GetDraft().GetText() == "and the tests" && st.GetDraft().GetClientId() == "laptop" && lastText(st) == "Look at the build"
	})
}

// A front-end on another node is the same front-end however the mesh
// routes its requests: when its node's direct link to the session's goes
// and a third passes them on, its actions are still taken, each once.
func TestSessionHostFollowsAFrontEndsRoute(t *testing.T) {
	server := meshDaemon(t, "route-server")
	relay := meshDaemon(t, "route-relay", p2pAddr(server))
	laptop := meshDaemon(t, "route-laptop", p2pAddr(server), p2pAddr(relay))
	for _, pair := range [][2]*Daemon{{server, laptop}, {server, relay}, {relay, laptop}} {
		letIn(t, pair[0], pair[1])
		letIn(t, pair[1], pair[0])
	}
	addSessionOf(t, server, "agent", "claude")
	node := server.config().NodeID
	waitFor(t, "the laptop to reach the server directly", func() bool { return laptop.routing()[node] == meshroute.Route{Hops: 1} })

	fromLaptop := dialDaemon(t, laptop)
	draft := func(seq uint64, text string) *protocol.SessionActionResult {
		return act(t, fromLaptop, &protocol.SessionAction{NodeId: node, SessionId: "agent", ClientId: "android:laptop", ClientSeq: seq,
			Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: text}}})
	}
	first := draft(1, "direct")

	// The server no longer lets the laptop in itself: the relay passes its requests on.
	if _, err := server.p2p.Keys().Remove(ssh.FingerprintSHA256(laptop.p2p.Key())); err != nil {
		t.Fatal(err)
	}
	server.p2p.Reconsider()
	waitFor(t, "the laptop to reach the server through the relay", func() bool {
		return laptop.routing()[node] == meshroute.Route{Hops: 2, Via: relay.config().NodeID}
	})

	if res := draft(2, "relayed"); res.GetDuplicate() {
		t.Fatalf("a new action through the relay was taken as a duplicate: %v", res)
	}
	s, _ := server.sessions.get("agent")
	if got := heldHost(t, server, s).snapshot().GetDraft().GetText(); got != "relayed" {
		t.Fatalf("draft = %q, want %q", got, "relayed")
	}
	// An action retried on the new route is still taken once.
	if dup := draft(1, "direct"); !dup.GetDuplicate() || dup.GetSeq() != first.GetSeq() {
		t.Fatalf("retried action = %v, want a duplicate of seq %d", dup, first.GetSeq())
	}
}

// A replay leaves out events a later one makes moot, and a front-end the
// ring left behind is sent the state whole.
func TestSessionHostReplay(t *testing.T) {
	d := New(&config.Config{NodeID: "n"}, nil)
	h := &sessionHost{d: d, state: &protocol.HostState{}, subs: map[*hostSub]struct{}{}, clients: map[string]*hostClient{}, known: map[string]*hostKnown{}, stopped: make(chan struct{})}
	h.mu.Lock()
	start := h.state.GetSeq()
	for i := range 3 {
		h.state.Info = &protocol.SessionInfo{Name: fmt.Sprint(i)}
		h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Info{Info: h.state.Info}})
		h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Chat{Chat: &protocol.HostChatPatch{Messages: []*protocol.ChatMessage{{Text: fmt.Sprint(i)}}}}})
	}
	events := h.afterLocked(start)
	h.mu.Unlock()
	var infos, chats int
	for _, ev := range events {
		switch {
		case ev.GetInfo() != nil:
			infos++
			if ev.GetInfo().GetName() != "2" {
				t.Fatalf("the info kept is %q", ev.GetInfo().GetName())
			}
		case ev.GetChat() != nil:
			chats++
		}
	}
	if infos != 1 || chats != 3 {
		t.Fatalf("replayed %d infos, %d patches", infos, chats)
	}

	h.mu.Lock()
	for range hostRing {
		h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Prompt{Prompt: &protocol.HostPrompt{}}})
	}
	h.mu.Unlock()
	_, first, err := h.subscribe(&protocol.SubscribeSession{ClientId: "c", LastSeenSeq: start + 1}, "")
	if err != nil || first.GetState() == nil {
		t.Fatalf("behind the ring: %v %v", first, err)
	}
}

// A subscriber that falls behind while a reply streams is sent the reply as
// it stands, not each of its lengths on the way, and a front-end that comes
// back is still replayed what it missed from before the reply.
func TestSessionHostSendsAStreamingReplyOnce(t *testing.T) {
	d := New(&config.Config{NodeID: "n"}, nil)
	h := &sessionHost{d: d, state: &protocol.HostState{}, subs: map[*hostSub]struct{}{}, clients: map[string]*hostClient{}, known: map[string]*hostKnown{}, stopped: make(chan struct{})}
	h.mu.Lock()
	start := h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Prompt{Prompt: &protocol.HostPrompt{Text: "go"}}})
	h.mu.Unlock()
	sub, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "c"}, "")
	if err != nil {
		t.Fatal(err)
	}
	h.pending(sub)
	const ticks = 1000
	reply := strings.Repeat("A reply of some sixty bytes more at each tick of the stream. ", ticks)
	for i := range ticks {
		h.setLive(&protocol.ChatLive{Blocks: []*protocol.LiveBlock{{Kind: "text", Text: reply[:(i+1)*len(reply)/ticks]}}})
	}
	events, again := h.pending(sub)
	if again != nil || len(events) != 1 || events[0].GetLive().GetBlocks()[0].GetText() != reply {
		t.Fatalf("sent %d events, state again %v", len(events), again != nil)
	}
	if h.ringBytes > 2*len(reply) {
		t.Fatalf("a reply of %d bytes takes %d in the ring", len(reply), h.ringBytes)
	}
	_, first, err := h.subscribe(&protocol.SubscribeSession{ClientId: "back", LastSeenSeq: start}, "")
	if err != nil || first.GetState() != nil || len(first.GetReplay()) == 0 {
		t.Fatalf("the front-end back was not replayed: %v", err)
	}
}

// However slowly a subscriber takes its events, and wherever a front-end
// comes back from, each event applies, in order, and the last leaves the
// state the host has.
func FuzzSessionHostSubscribers(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 5, 0, 0, 3, 0, 5, 1, 1, 4, 2, 6})
	f.Add([]byte{3, 3, 0, 6, 0, 3, 7, 0, 3, 5, 6})
	f.Add([]byte{7, 1, 5, 7, 2, 6, 3, 7, 7, 5})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 64 {
			return
		}
		d := New(&config.Config{NodeID: "n"}, nil)
		h := &sessionHost{d: d, state: &protocol.HostState{}, subs: map[*hostSub]struct{}{}, clients: map[string]*hostClient{}, known: map[string]*hostKnown{}, stopped: make(chan struct{})}
		took := func(held *protocol.HostState, state *protocol.HostState, events []*protocol.HostEvent) *protocol.HostState {
			if state != nil {
				held = proto.CloneOf(state)
			}
			for _, ev := range events {
				if !protocol.ApplyHostEvent(held, ev) {
					t.Fatalf("event %d does not apply after %d", ev.GetSeq(), held.GetSeq())
				}
			}
			if now := h.snapshot(); !proto.Equal(held, now) {
				t.Fatalf("held\n%v\nthe host has\n%v", held, now)
			}
			return held
		}
		emit := func(ev *protocol.HostEvent) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.emitLocked(nil, ev)
		}
		slow, first, err := h.subscribe(&protocol.SubscribeSession{ClientId: "slow"}, "")
		if err != nil {
			t.Fatal(err)
		}
		arrived, _ := h.pending(slow)
		held := took(nil, first.GetState(), arrived)
		var back *protocol.HostState // what a front-end that left holds
		for i, op := range ops {
			text := fmt.Sprint(i)
			switch op % 8 {
			case 0:
				h.setLive(&protocol.ChatLive{Blocks: []*protocol.LiveBlock{{Kind: "text", Text: text}}})
			case 1:
				if _, err := h.setDraft(&protocol.HostOrigin{ClientId: "c"}, text); err != nil {
					t.Fatal(err)
				}
			case 2:
				if _, err := h.queuePrompt(&protocol.HostOrigin{ClientId: "c"}, text, nil, false); err != nil {
					t.Fatal(err)
				}
				if i%2 == 0 {
					if _, err := h.cancelQueued(nil, h.queue[0].item.GetId()); err != nil {
						t.Fatal(err)
					}
				}
			case 3:
				h.mu.Lock()
				old := h.state.GetChat()
				chat := &protocol.Chat{Messages: append(slices.Clone(old.GetMessages()), &protocol.ChatMessage{Text: text})}
				p := chatPatch(old, chat)
				h.state.Chat = chat
				h.emitLocked(nil, &protocol.HostEvent{Body: &protocol.HostEvent_Chat{Chat: p}})
				h.mu.Unlock()
			case 4:
				emit(&protocol.HostEvent{Body: &protocol.HostEvent_Prompt{Prompt: &protocol.HostPrompt{Text: text}}})
			case 5:
				events, again := h.pending(slow)
				held = took(held, again.GetState(), events)
			case 6:
				sub, first, err := h.subscribe(&protocol.SubscribeSession{ClientId: "back", LastSeenSeq: back.GetSeq()}, "")
				if err != nil {
					t.Fatal(err)
				}
				events, again := h.pending(sub) // its own arrival
				if again != nil {
					t.Fatal("a subscriber just come is behind")
				}
				back = took(back, first.GetState(), append(first.GetReplay(), events...))
				h.unsubscribe(sub)
			case 7:
				for range hostRing {
					emit(&protocol.HostEvent{Body: &protocol.HostEvent_Prompt{Prompt: &protocol.HostPrompt{}}})
				}
			}
		}
		events, again := h.pending(slow)
		took(held, again.GetState(), events)
	})
}

// Drafts and events go on while host.json is written, a stop waits for the
// write under way, and what is saved last is the last draft.
func TestSessionHostDoesNotWaitForTheDisk(t *testing.T) {
	d := New(&config.Config{NodeID: "n"}, nil)
	hub, dir := &d.hosts, t.TempDir()
	if err := hub.load(dir, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	h := &sessionHost{d: d, id: "s", state: &protocol.HostState{}}
	hub.hosts = map[string]*sessionHost{"s": h}
	draft := func(text string) {
		if _, err := h.setDraft(&protocol.HostOrigin{ClientId: "c"}, text); err != nil {
			t.Error(err)
		}
	}
	writing, disk := make(chan struct{}, 2), make(chan struct{})
	var written atomic.Int32
	hub.write = func(path string, data []byte) error {
		writing <- struct{}{}
		<-disk
		defer written.Add(1)
		return fsutil.Write(path, data)
	}
	flush := func(least int32) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := hub.flush(); err != nil {
				t.Error(err)
			}
			if n := written.Load(); n < least {
				t.Errorf("flushed after %d writes, want %d", n, least)
			}
		}()
		return done
	}

	draft("one")
	first := flush(1)
	<-writing
	stop := flush(1) // nothing more is due, but the write is not through
	typed := make(chan struct{})
	go func() {
		defer close(typed)
		draft("two")
	}()
	select {
	case <-typed:
	case <-time.After(10 * time.Second):
		t.Error("a draft waits for the disk")
	}
	close(disk)
	<-typed
	<-first
	<-stop
	<-flush(2)

	var next hostHub
	if err := next.load(dir, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if got := next.drafts["s"].GetText(); got != "two" {
		t.Fatalf("the draft saved is %q", got)
	}
	if next.epoch() <= hub.next() {
		t.Fatalf("the next run's seqs start at %d, not after this one's", next.epoch())
	}
}

// A patch, applied to the conversation it was made from, makes the new.
func TestChatPatchApplies(t *testing.T) {
	m := func(texts ...string) []*protocol.ChatMessage {
		var out []*protocol.ChatMessage
		for _, s := range texts {
			out = append(out, &protocol.ChatMessage{Role: "assistant", Text: s})
		}
		return out
	}
	cases := []struct {
		name     string
		old, cur *protocol.Chat
		whole    bool
		sent     int
	}{
		{"first", nil, &protocol.Chat{Conversation: "c", Messages: m("a")}, true, 1},
		{"grown", &protocol.Chat{Conversation: "c", Messages: m("a", "b")}, &protocol.Chat{Conversation: "c", Messages: m("a", "b", "c")}, false, 1},
		{"last rewritten", &protocol.Chat{Conversation: "c", Messages: m("a", "b")}, &protocol.Chat{Conversation: "c", Messages: m("a", "b2")}, false, 1},
		{"window moved", &protocol.Chat{Conversation: "c", Messages: m("a", "b", "c")}, &protocol.Chat{Conversation: "c", Messages: m("b", "c", "d")}, false, 1},
		{"usage alone", &protocol.Chat{Conversation: "c", Messages: m("a")}, &protocol.Chat{Conversation: "c", Messages: m("a"), Usage: &protocol.Usage{Input: 3}}, false, 0},
		{"another conversation", &protocol.Chat{Conversation: "c", Messages: m("a")}, &protocol.Chat{Conversation: "d", Messages: m("a")}, true, 1},
		{"emptied", &protocol.Chat{Conversation: "c", Messages: m("a")}, &protocol.Chat{Conversation: "c"}, false, 0},
	}
	for _, c := range cases {
		p := chatPatch(c.old, c.cur)
		if p == nil {
			t.Fatalf("%s: no patch", c.name)
		}
		if p.GetWhole() != c.whole || len(p.GetMessages()) != c.sent {
			t.Fatalf("%s: whole %v, %d sent", c.name, p.GetWhole(), len(p.GetMessages()))
		}
		got := p.Apply(c.old)
		if got == nil || !proto.Equal(&protocol.Chat{Conversation: got.GetConversation(), Messages: got.GetMessages(), Usage: got.GetUsage()}, c.cur) {
			t.Fatalf("%s: applied %v, want %v", c.name, got, c.cur)
		}
	}
	same := &protocol.Chat{Conversation: "c", Messages: m("a")}
	if chatPatch(same, &protocol.Chat{Conversation: "c", Messages: m("a")}) != nil {
		t.Fatal("a patch for no change")
	}
	if (&protocol.HostChatPatch{Drop: 1, Keep: 1}).Apply(same) != nil {
		t.Fatal("a patch past the conversation held applied")
	}
}

// A session's approvals wait for a window while a subscriber shows them,
// and for the grace after the last left; a session closed, or one whose
// grace is over, is forgotten even while a front-end watches them all.
func TestApprovalsHeldForASession(t *testing.T) {
	var a approvals
	if a.watchingSession("s") {
		t.Fatal("watching with no one")
	}
	release := a.holdSession("s", time.Hour)
	if !a.watchingSession("s") || a.watchingSession("other") {
		t.Fatal("the hold is not the session's")
	}
	release()
	release() // once is enough
	if !a.watchingSession("s") {
		t.Fatal("no grace")
	}
	a.holdSession("brief", time.Nanosecond)()
	waitFor(t, "the grace to end", func() bool { return !a.watchingSession("brief") })

	a.watch(true) // a front-end watching them all
	a.holdSession("gone", time.Nanosecond)()
	waitFor(t, "the ended grace forgotten", func() bool {
		a.watchingSession("other")
		a.mu.Lock()
		defer a.mu.Unlock()
		_, ok := a.sessions["gone"]
		return !ok
	})
	a.forgetSession("s")
	a.mu.Lock()
	_, kept := a.sessions["s"]
	a.mu.Unlock()
	if kept {
		t.Fatal("a closed session's hold was kept")
	}
}

// addScriptSession is a session of agent claude whose program is script.
func addScriptSession(t *testing.T, d *Daemon, id, script string) *session.Session {
	t.Helper()
	s, err := session.Start(session.Spec{
		ID: id, NodeID: d.config().NodeID, Agent: "claude", Project: t.TempDir(),
		Command: []string{"sh", "-c", script}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)
	return s
}

// A prompt sent at once with no keys is submitted, as one queued is.
func TestSessionHostSubmitsAPromptWithNoKeys(t *testing.T) {
	d := meshDaemon(t, "host-enter")
	out := filepath.Join(t.TempDir(), "line")
	addScriptSession(t, d, "agent", `read line; printf '%s' "$line" > `+out+`; sleep 30`)
	act(t, dialDaemon(t, d), &protocol.SessionAction{SessionId: "agent", ClientId: "phone", ClientSeq: 1, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "hello"}}})
	waitFor(t, "the prompt submitted", func() bool {
		data, _ := os.ReadFile(out)
		return string(data) == "hello"
	})
}

// Submitting an adopted draft from another client clears the host draft when
// the text matches, while preserving a newer unrelated draft written by
// another client.
func TestSessionHostClearDraftOnAdoptedHandoff(t *testing.T) {
	d := meshDaemon(t, "host-handoff")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	c := dialDaemon(t, d)

	phone := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "phone"}, nil)
	phone.until("initial state", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == "agent" })

	// Phone writes a draft; desktop adopts it and submits without editing.
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "phone", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "handoff prompt"}}})
	phone.until("phone draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "handoff prompt" })

	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 1, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "handoff prompt", ClearDraft: true}}})
	phone.until("adopted draft cleared", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "" })

	// If phone wrote a newer unrelated draft, desktop sending a different
	// prompt must not clear phone's draft.
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "phone", ClientSeq: 2, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "phone newer draft"}}})
	phone.until("phone newer draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "phone newer draft" })

	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 2, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "other prompt", ClearDraft: true}}})
	if got := heldHost(t, d, s).snapshot().GetDraft().GetText(); got != "phone newer draft" {
		t.Fatalf("unrelated phone draft = %q, want %q", got, "phone newer draft")
	}

	// Queuing an adopted draft with clear_draft also clears it.
	s.SetStatus(protocol.AgentWorking)
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 3, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "phone newer draft", Queue: true, ClearDraft: true}}})
	phone.until("queued adopted draft cleared", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "" })
}

// A host refuses what it could not take whole or safely: a prompt or keys
// too long, a queued prompt that would end a paste, a front-end's ID from
// elsewhere, and an approval of another session.
func TestSessionHostRefuses(t *testing.T) {
	d := meshDaemon(t, "host-refuse")
	addSessionOf(t, d, "agent", "claude")
	addSessionOf(t, d, "other", "claude")
	s, _ := d.sessions.get("agent")
	h := heldHost(t, d, s)
	ctx := t.Context()
	prompt := func(p *protocol.HostSendPrompt) error {
		_, err := h.act(ctx, &protocol.SessionAction{ClientId: "desk", Action: &protocol.SessionAction_SendPrompt{SendPrompt: p}}, false, "")
		return err
	}
	if err := prompt(&protocol.HostSendPrompt{Text: strings.Repeat("a", hostPromptMax+1), Queue: true}); err == nil {
		t.Fatal("a prompt past the limit was taken")
	}
	if err := prompt(&protocol.HostSendPrompt{Text: "hi", Keys: make([]byte, hostKeysMax+1)}); err == nil {
		t.Fatal("keys past the limit were taken")
	}
	if err := prompt(&protocol.HostSendPrompt{Text: "end \x1b[201~ rm -rf", Queue: true}); err == nil {
		t.Fatal("a queued prompt that ends a paste was taken")
	}
	if len(h.snapshot().GetQueue().GetItems()) != 0 {
		t.Fatal("a refused prompt was queued")
	}
	// Refused, it is said so, as no failure on the way would be.
	_, err := dialDaemon(t, d).SessionAction(ctx, &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 9, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: strings.Repeat("a", hostDraftMax+1)}}})
	if !protocol.HasCode(err, protocol.CodeNotTaken) {
		t.Fatalf("a refused action: %v", err)
	}

	draft := func(client, origin, text string) error {
		_, err := h.act(ctx, &protocol.SessionAction{ClientId: client, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: text}}}, origin != "", origin)
		return err
	}
	if err := draft("desk", "", "mine"); err != nil {
		t.Fatal(err)
	}
	if err := draft("desk", "peer-x", "hijacked"); err == nil {
		t.Fatal("a peer acted as the desk")
	}
	if _, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "desk", ClientName: "spoof"}, "peer-x"); err == nil {
		t.Fatal("a peer subscribed as the desk")
	}
	if got := h.snapshot().GetDraft().GetText(); got != "mine" {
		t.Fatalf("draft %q", got)
	}
	if err := draft("desk\x1b[2J", "", "x"); err == nil {
		t.Fatal("a client_id that is not printable was taken")
	}

	// The name others see is one printable line.
	sub, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "named", ClientName: "evil\n\x1b]0;title\x07" + strings.Repeat("n", 100)}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer h.unsubscribe(sub)
	for _, c := range h.snapshot().GetClients().GetClients() {
		if c.GetId() == "named" && (strings.ContainsFunc(c.GetName(), protocol.Spoofing) || len([]rune(c.GetName())) > hostNameMax) {
			t.Fatalf("name %q", c.GetName())
		}
	}

	// An approval of another session is not this one's to answer.
	other, _ := d.sessions.get("other")
	d.approvals.mu.Lock()
	if d.approvals.pending == nil {
		d.approvals.pending = map[string]*pendingApproval{}
	}
	d.approvals.pending["ap"] = &pendingApproval{session: other, reply: make(chan *protocol.AnswerApproval, 1)}
	d.approvals.mu.Unlock()
	_, err = h.act(ctx, &protocol.SessionAction{ClientId: "desk", Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: &protocol.AnswerApproval{ApprovalId: "ap", Decision: protocol.DecisionAllow}}}, false, "")
	if err == nil {
		t.Fatal("another session's approval was answered")
	}
	for _, ev := range h.afterLockedCopy(0) {
		if ev.GetApprovalAnswered() != nil {
			t.Fatal("an approval answered for another session was told")
		}
	}
}

// afterLockedCopy is afterLocked for a caller without the lock.
func (h *sessionHost) afterLockedCopy(seq uint64) []*protocol.HostEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.afterLocked(seq)
}

// A host held by a request outlives its linger, a session closed takes
// its host and draft with it for good, and one waited for gives up with
// the request.
func TestSessionHostLifecycle(t *testing.T) {
	d := meshDaemon(t, "host-life")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")

	h, let, err := d.host(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	h.lingered() // the linger ends as a request has the host
	if again, letAgain, err := d.host(t.Context(), s); err != nil || again != h {
		t.Fatalf("the host held stopped: %v", err)
	} else {
		letAgain()
	}
	let()
	h.lingered()
	next, letNext, err := d.host(t.Context(), s)
	if err != nil || next == h {
		t.Fatalf("no new host after the old one's linger: %v", err)
	}

	// An action under way as the session closes leaves no draft behind.
	if _, err := next.setDraft(&protocol.HostOrigin{ClientId: "desk"}, "kept"); err != nil {
		t.Fatal(err)
	}
	d.forgetHost("agent")
	if _, err := next.setDraft(&protocol.HostOrigin{ClientId: "desk"}, "back"); err == nil {
		t.Fatal("a closed session's host took a draft")
	}
	next.mu.Lock()
	next.shut = false // as if it had looked before the close
	next.draftLocked(&protocol.HostOrigin{ClientId: "desk"}, "back")
	next.shut = true
	next.mu.Unlock()
	letNext()
	d.hosts.mu.Lock()
	_, kept := d.hosts.drafts["agent"]
	d.hosts.mu.Unlock()
	if kept {
		t.Fatal("a closed session's draft came back")
	}
	if _, _, err := d.host(t.Context(), s); err == nil {
		t.Fatal("a host started for a closed session")
	}

	// A host starting is waited for no longer than the request.
	addSessionOf(t, d, "slow", "claude")
	slow, _ := d.sessions.get("slow")
	d.hosts.mu.Lock()
	starting := d.newHostLocked(slow)
	d.hosts.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := d.host(ctx, slow); err == nil {
		t.Fatal("a host not ready was taken")
	}
	close(starting.ready)

	// The daemon stopping stops its hosts.
	d.stopHosts()
	if !starting.isShut() {
		t.Fatal("a host outlived its daemon")
	}
	if _, _, err := d.host(t.Context(), slow); err == nil {
		t.Fatal("a host started after its daemon stopped")
	}
}

func (h *sessionHost) isShut() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.shut
}

// A front-end with no stream is forgotten a while after it was last heard
// of, with its actions, and its ID is free again.
func TestSessionHostForgetsFrontEnds(t *testing.T) {
	d := New(&config.Config{NodeID: "n"}, nil)
	h := &sessionHost{d: d, state: &protocol.HostState{}, subs: map[*hostSub]struct{}{}, clients: map[string]*hostClient{}, known: map[string]*hostKnown{}, stopped: make(chan struct{})}
	if _, err := h.act(t.Context(), &protocol.SessionAction{ClientId: "old", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "x"}}}, false, ""); err != nil {
		t.Fatal(err)
	}
	sub, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "here"}, "")
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.forgetLocked(time.Now().Add(hostForget + time.Minute))
	_, old := h.known["old"]
	_, here := h.known["here"]
	h.mu.Unlock()
	if old || !here {
		t.Fatalf("known after a while: old %v, here %v", old, here)
	}
	h.unsubscribe(sub)
	h.mu.Lock()
	h.forgetLocked(time.Now().Add(hostForget + time.Minute))
	_, here = h.known["here"]
	h.mu.Unlock()
	if here {
		t.Fatal("a front-end gone was kept")
	}
	if _, err := h.act(t.Context(), &protocol.SessionAction{ClientId: "old", ClientSeq: 2, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "y"}}}, true, "peer-y"); err != nil {
		t.Fatalf("a forgotten ID is not free: %v", err)
	}
}

// A host remembers an observer and its actions for as long as it follows,
// whichever peer passes its requests on, and forgets it hostForget after
// its last stream ends.
func TestSessionHostKnowsAnObserverWhileItFollows(t *testing.T) {
	d := New(&config.Config{NodeID: "n"}, nil)
	h := &sessionHost{
		d:        d,
		state:    &protocol.HostState{},
		subs:     map[*hostSub]struct{}{},
		clients:  map[string]*hostClient{},
		known:    map[string]*hostKnown{},
		returned: map[string][]chan struct{}{},
		stopped:  make(chan struct{}),
	}
	sub, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "bridge", Observer: true}, "peer-a")
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.act(t.Context(), &protocol.SessionAction{
		ClientId:  "bridge",
		ClientSeq: 1,
		Action:    &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "from observer"}},
	}, true, "peer-a")
	if err != nil {
		t.Fatal(err)
	}
	if first.GetDuplicate() || first.GetSeq() == 0 {
		t.Fatalf("first action = %v, want non-duplicate with seq", first)
	}

	h.mu.Lock()
	h.forgetLocked(time.Now().Add(2 * hostForget))
	_, kept := h.known["bridge"]
	h.mu.Unlock()
	if !kept {
		t.Fatal("living observer was forgotten")
	}
	// The mesh's route to it changed: the same front-end comes through
	// another peer, its stream there and its actions still taken once each.
	sub2, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "bridge", Observer: true}, "peer-b")
	if err != nil {
		t.Fatalf("a front-end through another peer was refused: %v", err)
	}
	dup, err := h.act(t.Context(), &protocol.SessionAction{
		ClientId:  "bridge",
		ClientSeq: 1,
		Action:    &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "overwritten"}},
	}, true, "peer-b")
	if err != nil {
		t.Fatal(err)
	}
	if !dup.GetDuplicate() || dup.GetSeq() != first.GetSeq() {
		t.Fatalf("replayed action while observer follows = %v, want Duplicate with seq %d", dup, first.GetSeq())
	}
	if got := h.snapshot().GetDraft().GetText(); got != "from observer" {
		t.Fatalf("draft = %q, want %q", got, "from observer")
	}

	// But a window on this daemon cannot be it.
	if _, _, err := h.subscribe(&protocol.SubscribeSession{ClientId: "bridge", Observer: true}, ""); err == nil {
		t.Fatal("a window here took a mesh front-end's client_id")
	}

	h.unsubscribe(sub)
	h.unsubscribe(sub2)
	h.mu.Lock()
	h.forgetLocked(time.Now().Add(hostForget + time.Minute))
	_, kept = h.known["bridge"]
	h.mu.Unlock()
	if kept {
		t.Fatal("observer was kept after unsubscribing and hostForget")
	}
	if _, err := h.act(t.Context(), &protocol.SessionAction{
		ClientId:  "bridge",
		ClientSeq: 1,
		Action:    &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "reclaimed"}},
	}, false, ""); err != nil {
		t.Fatalf("forgotten observer client_id was not free: %v", err)
	}
}

// Approval grace applies only while a front-end that showed approvals has not
// returned: switching to an observer releases approvals immediately in either
// ordering, another approvals client keeps them held, and resubscribing with
// approvals keeps them continuously held without dropping.
func TestSessionHostApprovalsHandOff(t *testing.T) {
	streamsOf := func(h *sessionHost, id string) int {
		h.mu.Lock()
		defer h.mu.Unlock()
		if k := h.known[id]; k != nil {
			return k.streams
		}
		return 0
	}
	clientNameOf := func(h *sessionHost, id string) string {
		for _, c := range h.snapshot().GetClients().GetClients() {
			if c.GetId() == id {
				return c.GetName()
			}
		}
		return ""
	}
	withGrace := func(t *testing.T, grace time.Duration) (*Daemon, *sessionHost) {
		t.Helper()
		prev := hostApprovalGrace
		hostApprovalGrace = grace
		t.Cleanup(func() { hostApprovalGrace = prev })
		d := meshDaemon(t, "host-handoff-"+t.Name())
		addSessionOf(t, d, "agent", "claude")
		s, _ := d.sessions.get("agent")
		return d, heldHost(t, d, s)
	}

	t.Run("disconnect_waits_grace_then_releases", func(t *testing.T) {
		d, h := withGrace(t, 300*time.Millisecond)
		desk := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", ClientName: "desktop", Approvals: true}, nil)
		desk.until("desk subscribed", func(st *protocol.HostState) bool { return slices.Contains(clientIDs(st), "desk") })
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals not held while subscribed")
		}
		desk.stop()
		waitFor(t, "desk unsubscribed", func() bool { return streamsOf(h, "desk") == 0 })
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals released before grace")
		}
		time.Sleep(80 * time.Millisecond)
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals released early during grace")
		}
		waitForWithin(t, 2*time.Second, "approvals released after grace", func() bool {
			return !d.approvals.watchingSession("agent")
		})
	})

	t.Run("disconnect_then_observer_releases_immediately", func(t *testing.T) {
		d, h := withGrace(t, 30*time.Second)
		bridge := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "VS Code (AHP)", Approvals: true}, nil)
		bridge.until("bridge subscribed", func(st *protocol.HostState) bool { return slices.Contains(clientIDs(st), "bridge") })
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals not held while subscribed")
		}
		bridge.stop()
		waitFor(t, "bridge unsubscribed", func() bool { return streamsOf(h, "bridge") == 0 })
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals not held during grace before return")
		}
		obs := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "AHP", Observer: true}, nil)
		obs.until("observer subscribed", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == "agent" })
		waitForWithin(t, 2*time.Second, "approvals released immediately after observer returns", func() bool {
			return !d.approvals.watchingSession("agent")
		})
		obs.stop()
	})

	t.Run("observer_first_then_disconnect_releases_immediately", func(t *testing.T) {
		d, h := withGrace(t, 30*time.Second)
		bridge := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "VS Code (AHP)", Approvals: true}, nil)
		bridge.until("bridge subscribed", func(st *protocol.HostState) bool { return slices.Contains(clientIDs(st), "bridge") })
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals not held while subscribed")
		}
		obs := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "AHP", Observer: true}, nil)
		obs.until("observer subscribed", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == "agent" })
		waitFor(t, "both streams active", func() bool { return streamsOf(h, "bridge") == 2 })

		bridge.stop()
		waitFor(t, "old approvals stream closed", func() bool { return streamsOf(h, "bridge") == 1 })
		waitForWithin(t, 2*time.Second, "approvals released immediately when observer already active", func() bool {
			return !d.approvals.watchingSession("agent")
		})
		obs.stop()
	})

	t.Run("second_approvals_client_keeps_hold", func(t *testing.T) {
		d, h := withGrace(t, 30*time.Second)
		desk := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", ClientName: "desktop", Approvals: true}, nil)
		desk.until("desk subscribed", func(st *protocol.HostState) bool { return slices.Contains(clientIDs(st), "desk") })
		bridge := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "VS Code (AHP)", Approvals: true}, nil)
		bridge.until("both subscribed", func(st *protocol.HostState) bool { return len(clientIDs(st)) == 2 })

		bridge.stop()
		waitFor(t, "bridge unsubscribed", func() bool { return streamsOf(h, "bridge") == 0 })
		obs := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "AHP", Observer: true}, nil)
		obs.until("observer subscribed", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == "agent" })
		time.Sleep(50 * time.Millisecond)
		if !d.approvals.watchingSession("agent") {
			t.Fatal("desk's approval hold was dropped when bridge switched to observer")
		}
		obs.stop()
		desk.stop()
	})

	t.Run("resubscribe_with_approvals_stays_continuously_held", func(t *testing.T) {
		d, h := withGrace(t, 400*time.Millisecond)
		first := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "VS Code", Approvals: true}, nil)
		first.until("first subscribed", func(st *protocol.HostState) bool { return clientNameOf(h, "bridge") == "VS Code" })
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals not held initially")
		}

		var dropped atomic.Bool
		stopWatch := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			for {
				if !d.approvals.watchingSession("agent") {
					dropped.Store(true)
				}
				select {
				case <-stopWatch:
					return
				case <-time.After(time.Millisecond):
				}
			}
		}()

		// Ordering A: disconnect first, then reconnect with a new name.
		first.stop()
		waitFor(t, "first unsubscribed", func() bool { return streamsOf(h, "bridge") == 0 })
		second := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "Cursor", Approvals: true}, nil)
		second.until("second subscribed", func(st *protocol.HostState) bool { return clientNameOf(h, "bridge") == "Cursor" })
		time.Sleep(500 * time.Millisecond) // past hostApprovalGrace

		// Ordering B: connect new approvals stream first, then close old one.
		third := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "bridge", ClientName: "Zed", Approvals: true}, nil)
		third.until("third subscribed", func(st *protocol.HostState) bool { return clientNameOf(h, "bridge") == "Zed" })
		waitFor(t, "overlapping streams active", func() bool { return streamsOf(h, "bridge") == 2 })
		second.stop()
		waitFor(t, "second unsubscribed", func() bool { return streamsOf(h, "bridge") == 1 })
		time.Sleep(500 * time.Millisecond) // past hostApprovalGrace

		close(stopWatch)
		<-watchDone
		if dropped.Load() {
			t.Fatal("watchingSession dropped during approvals resubscription")
		}
		if !d.approvals.watchingSession("agent") {
			t.Fatal("approvals not held by third stream")
		}

		third.stop()
		waitForWithin(t, 2*time.Second, "approvals released after final disconnect grace", func() bool {
			return !d.approvals.watchingSession("agent")
		})
	})
}

// A queued prompt that fails each time it is typed is given up, for the
// prompts after it.
func TestSessionHostGivesUpAPromptThatFails(t *testing.T) {
	d := meshDaemon(t, "host-poison")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	h := heldHost(t, d, s)
	h.mu.Lock()
	h.queue = append(h.queue, hostQueued{item: &protocol.HostQueued{Id: "bad", Text: "\x1b[201~"}, keys: []byte{'\r'}})
	h.queueChangedLocked(nil)
	h.mu.Unlock()
	s.SetStatus(protocol.AgentIdle)
	waitForWithin(t, 20*time.Second, "the failing prompt given up", func() bool {
		h.deliver(t.Context(), s)
		return len(h.snapshot().GetQueue().GetItems()) == 0
	})
}
