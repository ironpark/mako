package ahp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gosuda/go-ahp/host"
	"github.com/gosuda/go-ahp/jsonrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func testMirror(t *testing.T) (*Bridge, *mirror) {
	t.Helper()
	b, err := New(Options{Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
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
	b.sessions[key] = m
	b.byURI[uri] = m
	b.byChat[chat] = m
	return b, m
}

func state(status string, approval *protocol.Approval, msgs ...*protocol.ChatMessage) *protocol.HostState {
	return &protocol.HostState{
		Info: &protocol.SessionInfo{Id: "s", Agent: "claude", Status: status, Approval: approval},
		Chat: &protocol.Chat{Conversation: "c", Messages: msgs},
	}
}

func toolCalls(c ahptypes.ChatState) map[string]any {
	out := map[string]any{}
	var parts []ahptypes.ResponsePart
	if c.ActiveTurn != nil {
		parts = c.ActiveTurn.ResponseParts
	} else if len(c.Turns) > 0 {
		parts = c.Turns[len(c.Turns)-1].ResponseParts
	}
	for _, p := range parts {
		if tc, ok := p.Value.(*ahptypes.ToolCallResponsePart); ok {
			switch v := tc.ToolCall.Value.(type) {
			case *ahptypes.ToolCallPendingConfirmationState:
				out[v.ToolCallId] = v
			case *ahptypes.ToolCallRunningState:
				out[v.ToolCallId] = v
			case *ahptypes.ToolCallCompletedState:
				out[v.ToolCallId] = v
			case *ahptypes.ToolCallCancelledState:
				out[v.ToolCallId] = v
			default:
				out["other"] = v
			}
		}
	}
	return out
}

func waitCond(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// An approval the agent waits on is a tool call waiting for a client's
// confirmation, closed with its actual decision once answered; the agent's
// calls are tool calls that complete with their results.
func TestMirrorShowsApprovalsAndCalls(t *testing.T) {
	b, m := testMirror(t)
	user := &protocol.ChatMessage{Role: "user", Text: "Clean up", Id: "u1"}
	call := &protocol.ChatMessage{Role: "tool", Id: "c1", Tool: "Bash", Detail: "rm -rf build", Pending: true}
	approval := &protocol.Approval{Id: "a1", Tool: "Bash", Detail: "rm -rf build"}
	m.apply(state(protocol.AgentWaiting, approval, user, call))

	c, _ := b.host.ChatState(m.chat)
	if c.ActiveTurn == nil || c.ActiveTurn.Message.Text != "Clean up" {
		t.Fatalf("active turn: %+v", c.ActiveTurn)
	}
	if _, ok := toolCalls(c)[approvalPrefix+"a1"].(*ahptypes.ToolCallPendingConfirmationState); !ok {
		t.Fatalf("no approval waiting for confirmation: %+v", toolCalls(c))
	}

	// Allowed in Mako: HostEvent_ApprovalAnswered records the allow decision,
	// so closing the approval marks it Completed (not falsely Cancelled).
	stAllow := state(protocol.AgentWaiting, approval, user, call)
	m.applyEvent(stAllow, &protocol.HostEvent{Body: &protocol.HostEvent_ApprovalAnswered{
		ApprovalAnswered: &protocol.HostApprovalAnswered{ApprovalId: "a1", Decision: protocol.DecisionAllow},
	}})
	done := &protocol.ChatMessage{Role: "tool", Id: "c1", Tool: "Bash", Detail: "rm -rf build", Result: "removed"}
	m.apply(state(protocol.AgentWorking, nil, user, done))
	c, _ = b.host.ChatState(m.chat)
	calls := toolCalls(c)
	if _, ok := calls[approvalPrefix+"a1"].(*ahptypes.ToolCallCompletedState); !ok {
		t.Fatalf("the allowed approval is not completed: %+v", calls)
	}
	if _, ok := calls["c1"].(*ahptypes.ToolCallCompletedState); !ok {
		t.Fatalf("the call is not complete: %+v", calls)
	}

	m.apply(state(protocol.AgentIdle, nil, user, done, &protocol.ChatMessage{Role: "assistant", Text: "Done."}))
	c, _ = b.host.ChatState(m.chat)
	if c.ActiveTurn != nil || len(c.Turns) != 1 || c.Turns[0].State != ahptypes.TurnStateComplete {
		t.Fatalf("turn not complete: %+v", c)
	}
}

// Denied or withdrawn approvals do not falsely report Approved: true.
func TestMirrorApprovalDeniedAndWithdrawn(t *testing.T) {
	b, m := testMirror(t)
	user := &protocol.ChatMessage{Role: "user", Text: "Run", Id: "u1"}

	// Denied in Mako -> ToolCallCancelledState with reason "denied".
	a1 := &protocol.Approval{Id: "deny1", Tool: "Bash", Detail: "rm -rf /"}
	m.apply(state(protocol.AgentWaiting, a1, user))
	m.applyEvent(state(protocol.AgentWaiting, a1, user), &protocol.HostEvent{Body: &protocol.HostEvent_ApprovalAnswered{
		ApprovalAnswered: &protocol.HostApprovalAnswered{ApprovalId: "deny1", Decision: protocol.DecisionDeny},
	}})
	m.apply(state(protocol.AgentWorking, nil, user))
	c, _ := b.host.ChatState(m.chat)
	cancelled, ok := toolCalls(c)[approvalPrefix+"deny1"].(*ahptypes.ToolCallCancelledState)
	if !ok || cancelled.Reason != ahptypes.ToolCallCancellationReasonDenied {
		t.Fatalf("denied approval state = %#v, want cancelled/denied", toolCalls(c)[approvalPrefix+"deny1"])
	}

	// Disappeared without explicit allow -> ToolCallCancelledState with reason "skipped".
	a2 := &protocol.Approval{Id: "skip1", Tool: "Bash", Detail: "ls"}
	m.apply(state(protocol.AgentWaiting, a2, user))
	m.apply(state(protocol.AgentWorking, nil, user))
	c, _ = b.host.ChatState(m.chat)
	skipped, ok := toolCalls(c)[approvalPrefix+"skip1"].(*ahptypes.ToolCallCancelledState)
	if !ok || skipped.Reason != ahptypes.ToolCallCancellationReasonSkipped {
		t.Fatalf("withdrawn approval state = %#v, want cancelled/skipped", toolCalls(c)[approvalPrefix+"skip1"])
	}
}

// Non-mirrorable approvals (layout, template, question) are not exposed as
// generic allow/deny tool calls; mirrorable approvals with m.active == nil
// still surface instead of hanging indefinitely.
func TestMirrorApprovalFilteringAndNoActiveTurn(t *testing.T) {
	b, m := testMirror(t)
	user := &protocol.ChatMessage{Role: "user", Text: "Help", Id: "u1"}
	m.apply(state(protocol.AgentWorking, nil, user))

	for _, a := range []*protocol.Approval{
		{Id: "lay1", Tool: "set_layout", Kind: protocol.ToolLayout},
		{Id: "tmpl1", Tool: "save_meta_prompt", Kind: protocol.ToolMetaPrompt},
		{Id: "q1", Tool: "AskUserQuestion", Kind: protocol.ToolQuestion},
		{Id: "q2", Tool: "Ask", Questions: []*protocol.Question{{Question: "Pick one"}}},
	} {
		m.apply(state(protocol.AgentWaiting, a, user))
		c, _ := b.host.ChatState(m.chat)
		if _, found := toolCalls(c)[approvalPrefix+a.Id]; found {
			t.Fatalf("non-mirrorable approval %s (%s) was exposed as a tool call", a.Id, a.Kind)
		}
	}

	// Now finish the turn so m.active == nil, then present a mirrorable approval
	// with no user message in the chat yet: syncApproval must open a turn and
	// expose it so the approval cannot hang indefinitely.
	m.apply(state(protocol.AgentIdle, nil, user))
	c, _ := b.host.ChatState(m.chat)
	if c.ActiveTurn != nil {
		t.Fatalf("expected no active turn before approval: %+v", c.ActiveTurn)
	}
	a3 := &protocol.Approval{Id: "early1", Tool: "Bash", Detail: "echo hi"}
	m.apply(state(protocol.AgentWaiting, a3, user))
	c, _ = b.host.ChatState(m.chat)
	if c.ActiveTurn == nil {
		t.Fatal("expected synthetic active turn for approval when m.active was nil")
	}
	if _, ok := toolCalls(c)[approvalPrefix+"early1"].(*ahptypes.ToolCallPendingConfirmationState); !ok {
		t.Fatalf("approval not exposed when m.active was nil: %+v", toolCalls(c))
	}
}

// Turns are keyed across sliding windows, including repeated ID-less prompts
// ("continue", "yes") once earlier occurrences slide out of the window.
func TestMirrorKeepsTurnsAcrossTheWindow(t *testing.T) {
	b, m := testMirror(t)
	u1 := &protocol.ChatMessage{Role: "user", Text: "one"}
	u2 := &protocol.ChatMessage{Role: "user", Text: "two"}
	m.apply(state(protocol.AgentIdle, nil, u1, &protocol.ChatMessage{Role: "assistant", Text: "1"}, u2, &protocol.ChatMessage{Role: "assistant", Text: "2"}))
	m.apply(state(protocol.AgentWorking, nil, u2, &protocol.ChatMessage{Role: "assistant", Text: "2"}, &protocol.ChatMessage{Role: "user", Text: "three"}, &protocol.ChatMessage{Role: "assistant", Text: "Thr"}))
	m.apply(state(protocol.AgentWorking, nil, u2, &protocol.ChatMessage{Role: "assistant", Text: "2"}, &protocol.ChatMessage{Role: "user", Text: "three"}, &protocol.ChatMessage{Role: "assistant", Text: "Three."}))
	c, _ := b.host.ChatState(m.chat)
	if len(c.Turns) != 2 || c.ActiveTurn == nil || c.ActiveTurn.Message.Text != "three" {
		t.Fatalf("turns %d, active %+v", len(c.Turns), c.ActiveTurn)
	}
	md, ok := c.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart)
	if !ok || md.Content != "Three." {
		t.Fatalf("parts: %+v", c.ActiveTurn.ResponseParts)
	}
}

func TestMirrorRepeatedIDLessPromptsSlidingWindow(t *testing.T) {
	t.Run("distinct replies on snapshot slide", func(t *testing.T) {
		b, m := testMirror(t)
		m.apply(state(protocol.AgentIdle, nil,
			&protocol.ChatMessage{Role: "user", Text: "continue"},
			&protocol.ChatMessage{Role: "assistant", Text: "step 1"},
			&protocol.ChatMessage{Role: "user", Text: "continue"},
			&protocol.ChatMessage{Role: "assistant", Text: "step 2"},
		))
		// Turn 1 slides out of the window and a 3rd "continue" arrives.
		m.apply(state(protocol.AgentIdle, nil,
			&protocol.ChatMessage{Role: "user", Text: "continue"},
			&protocol.ChatMessage{Role: "assistant", Text: "step 2"},
			&protocol.ChatMessage{Role: "user", Text: "continue"},
			&protocol.ChatMessage{Role: "assistant", Text: "step 3"},
		))
		c, _ := b.host.ChatState(m.chat)
		if len(c.Turns) != 3 {
			t.Fatalf("turns = %d, want 3 (3rd repeated prompt must not collide): %+v", len(c.Turns), c.Turns)
		}
		md, ok := c.Turns[2].ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart)
		if !ok || md.Content != "step 3" {
			t.Fatalf("3rd turn reply = %+v, want step 3", c.Turns[2].ResponseParts)
		}
	})

	t.Run("identical replies on incremental HostEvent_Chat Drop", func(t *testing.T) {
		b, m := testMirror(t)
		m.turnEndGrace = 20 * time.Millisecond
		m.apply(state(protocol.AgentIdle, nil,
			&protocol.ChatMessage{Role: "user", Text: "yes"},
			&protocol.ChatMessage{Role: "assistant", Text: "ok"},
			&protocol.ChatMessage{Role: "user", Text: "yes"},
			&protocol.ChatMessage{Role: "assistant", Text: "ok"},
		))
		// Drop the first two messages (turn 1) and append a 3rd identical turn.
		st := state(protocol.AgentWorking, nil,
			&protocol.ChatMessage{Role: "user", Text: "yes"},
			&protocol.ChatMessage{Role: "assistant", Text: "ok"},
			&protocol.ChatMessage{Role: "user", Text: "yes"},
			&protocol.ChatMessage{Role: "assistant", Text: "ok"},
		)
		m.applyEvent(st, &protocol.HostEvent{Body: &protocol.HostEvent_Chat{
			Chat: &protocol.HostChatPatch{Conversation: "c", Drop: 2, Keep: 2},
		}})
		c, _ := b.host.ChatState(m.chat)
		if len(c.Turns) != 2 || c.ActiveTurn == nil || c.ActiveTurn.Message.Text != "yes" {
			t.Fatalf("expected 3rd identical turn active; turns=%d active=%+v", len(c.Turns), c.ActiveTurn)
		}
	})
}

// HostEvent_Info (done/idle) arriving before HostEvent_Chat must not drop
// final assistant text or tool results; AgentCompacting must keep the turn open.
func TestMirrorInfoBeforeChatAndCompacting(t *testing.T) {
	b, m := testMirror(t)
	m.turnEndGrace = 50 * time.Millisecond

	user := &protocol.ChatMessage{Role: "user", Text: "Ship it", Id: "u1"}
	pendingTool := &protocol.ChatMessage{Role: "tool", Id: "t1", Tool: "Bash", Detail: "go test", Pending: true}
	m.applyEvent(state(protocol.AgentWorking, nil, user, pendingTool), &protocol.HostEvent{
		Body: &protocol.HostEvent_Chat{Chat: &protocol.HostChatPatch{Conversation: "c", Whole: true}},
	})

	// Compacting must keep the turn active without scheduling completion.
	m.applyEvent(state(protocol.AgentCompacting, nil, user, pendingTool), &protocol.HostEvent{
		Body: &protocol.HostEvent_Info{Info: &protocol.SessionInfo{Id: "s", Agent: "claude", Status: protocol.AgentCompacting}},
	})
	time.Sleep(120 * time.Millisecond)
	c, _ := b.host.ChatState(m.chat)
	if c.ActiveTurn == nil {
		t.Fatal("AgentCompacting ended the turn prematurely")
	}

	// Info(done) arrives BEFORE Chat flushes the tool result and final text.
	m.applyEvent(state(protocol.AgentDone, nil, user, pendingTool), &protocol.HostEvent{
		Body: &protocol.HostEvent_Info{Info: &protocol.SessionInfo{Id: "s", Agent: "claude", Status: protocol.AgentDone}},
	})
	doneTool := &protocol.ChatMessage{Role: "tool", Id: "t1", Tool: "Bash", Detail: "go test", Result: "PASS"}
	finalReply := &protocol.ChatMessage{Role: "assistant", Text: "All tests pass."}
	m.applyEvent(state(protocol.AgentDone, nil, user, doneTool, finalReply), &protocol.HostEvent{
		Body: &protocol.HostEvent_Chat{Chat: &protocol.HostChatPatch{Conversation: "c", Keep: 1}},
	})

	waitCond(t, 2*time.Second, "turn completed with final parts", func() bool {
		st, _ := b.host.ChatState(m.chat)
		return st.ActiveTurn == nil && len(st.Turns) == 1
	})
	c, _ = b.host.ChatState(m.chat)
	calls := toolCalls(c)
	tc, ok := calls["t1"].(*ahptypes.ToolCallCompletedState)
	if !ok || len(tc.Content) == 0 {
		t.Fatalf("final tool result dropped: %#v", calls["t1"])
	}
	foundText := false
	for _, p := range c.Turns[0].ResponseParts {
		if md, ok := p.Value.(*ahptypes.MarkdownResponsePart); ok && md.Content == "All tests pass." {
			foundText = true
		}
	}
	if !foundText {
		t.Fatalf("final assistant text dropped: %+v", c.Turns[0].ResponseParts)
	}
}

// An idle client turn times out and completes after clientTurnWait even when
// no HostEvent arrives, and a StartTurn failure clears m.pending so the next
// user turn is not dropped.
func TestMirrorClientTurnTimeoutAndStartFailure(t *testing.T) {
	t.Run("idle timer completes without events", func(t *testing.T) {
		b, m := testMirror(t)
		m.pendingWait = 40 * time.Millisecond
		if err := m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
			TurnId: "t-timeout", StartedAt: now(), Message: userMessage("hello"),
		}}); err != nil {
			t.Fatal(err)
		}
		m.clientTurn(&host.Turn{Session: m.uri, Chat: m.chat, ID: "t-timeout", Message: userMessage("hello")})
		waitCond(t, 2*time.Second, "idle pending turn timeout", func() bool {
			c, _ := b.host.ChatState(m.chat)
			return c.ActiveTurn == nil && len(c.Turns) == 1 && c.Turns[0].Id == "t-timeout"
		})
	})

	t.Run("StartTurn failure clears m.pending", func(t *testing.T) {
		b, m := testMirror(t)
		be := backend{b}
		// Dial always fails -> act fails immediately when ctx is cancelled.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := be.StartTurn(ctx, &host.Turn{Session: m.uri, Chat: m.chat, ID: "dead-turn", Message: userMessage("bad")})
		if err == nil {
			t.Fatal("expected StartTurn error")
		}
		m.mu.Lock()
		pending := m.pending
		m.mu.Unlock()
		if pending != nil {
			t.Fatalf("m.pending leaked after StartTurn error: %+v", pending)
		}
		// Next user message in the log starts a fresh turn instead of reusing dead-turn.
		m.apply(state(protocol.AgentWorking, nil, &protocol.ChatMessage{Role: "user", Text: "fresh", Id: "u-fresh"}, &protocol.ChatMessage{Role: "assistant", Text: "hi"}))
		c, _ := b.host.ChatState(m.chat)
		if c.ActiveTurn == nil || c.ActiveTurn.Id == "dead-turn" {
			t.Fatalf("expected fresh active turn, got %+v", c.ActiveTurn)
		}
	})
}

func TestTruncateUTF8AndFileURI(t *testing.T) {
	// Multi-byte UTF-8 truncation must never split a rune.
	s := strings.Repeat("한", 3000) // 9000 bytes (> resultMax = 8192)
	got := truncateUTF8(s, resultMax)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateUTF8 produced invalid UTF-8")
	}
	if !strings.HasSuffix(got, "\n…") {
		t.Fatalf("expected ellipsis suffix, got %q", got[len(got)-10:])
	}

	// fileURI must percent-encode special characters and produce RFC 8089 Windows URIs.
	cases := []struct {
		in, want string
	}{
		{"/Users/lee/repo", "file:///Users/lee/repo"},
		{"/Users/lee/My Project/100% #1?x", "file:///Users/lee/My%20Project/100%25%20%231%3Fx"},
		{`C:\Users\me\My Repo`, "file:///C:/Users/me/My%20Repo"},
		{`\\fileserver\share\dir name`, "file://fileserver/share/dir%20name"},
	}
	for _, tc := range cases {
		if got := fileURI(tc.in); got != tc.want {
			t.Errorf("fileURI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPerBridgeClientID(t *testing.T) {
	dial := func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }
	b1, err := New(Options{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	defer b1.Close()
	b2, err := New(Options{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	if b1.ClientID() == "" || b2.ClientID() == "" || b1.ClientID() == b2.ClientID() {
		t.Fatalf("expected distinct per-bridge ClientIDs, got %q and %q", b1.ClientID(), b2.ClientID())
	}
}

// Guarded transport refuses createSession/disposeSession/createChat/disposeChat
// without mutating go-ahp host state, and enforces dispatchAction rate limits.
func TestGuardedTransportRefusesLifecycleAndRateLimits(t *testing.T) {
	b, _ := New(Options{
		Dial:              func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") },
		MaxDispatchPerSec: 1,
		MaxDispatchBurst:  3,
	})
	defer b.Close()
	if err := b.advertise("claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.host.AddSession(host.OwnedSession{Session: SessionURI("s1"), Chat: ChatURI("s1"), Provider: "claude"}); err != nil {
		t.Fatal(err)
	}

	cSide, sSide := jsonrpc.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- b.ServeConn(t.Context(), sSide)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Lifecycle mutation methods must return JSON-RPC errors without
	// adding/removing sessions. createSession goes to the host (create).
	for i, method := range []string{"disposeSession", "createChat", "disposeChat"} {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      i + 1,
			"method":  method,
			"params":  map[string]any{"channel": SessionURI("s1")},
		})
		if err := cSide.WriteMessage(ctx, req); err != nil {
			t.Fatalf("%s write: %v", method, err)
		}
		raw, err := cSide.ReadMessage(ctx)
		if err != nil {
			t.Fatalf("%s read: %v", method, err)
		}
		var resp struct {
			Error *jsonrpc.Error `json:"error"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || resp.Error == nil {
			t.Fatalf("%s expected error response, got %s", method, raw)
		}
	}
	if _, ok := b.host.SessionState(SessionURI("s1")); !ok {
		t.Fatal("disposeSession removed Mako-owned session from host")
	}

	// The session configuration commands, which go-ahp does not know, are
	// answered: a Mako session takes no options at its start.
	for i, method := range []string{"resolveSessionConfig", "sessionConfigCompletions"} {
		req, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      10 + i,
			"method":  method,
			"params":  map[string]any{"channel": ahptypes.RootResourceURI, "provider": "claude", "workingDirectory": "file:///tmp", "property": "x"},
		})
		if err := cSide.WriteMessage(ctx, req); err != nil {
			t.Fatalf("%s write: %v", method, err)
		}
		raw, err := cSide.ReadMessage(ctx)
		if err != nil {
			t.Fatalf("%s read: %v", method, err)
		}
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *jsonrpc.Error  `json:"error"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || resp.Error != nil || resp.ID != 10+i {
			t.Fatalf("%s: want a result, got %s", method, raw)
		}
		want := map[string]string{
			"resolveSessionConfig":     `{"schema":{"type":"object","properties":{}},"values":{}}`,
			"sessionConfigCompletions": `{"items":[]}`,
		}[method]
		if string(resp.Result) != want {
			t.Fatalf("%s result = %s, want %s", method, resp.Result, want)
		}
	}
	if got := len(b.host.RootState().Agents); got == 0 {
		t.Fatal("unexpected root state")
	}

	// Flooding dispatchAction past burst closes the connection with rate limit.
	for range 10 {
		msg, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "dispatchAction",
			"params":  map[string]any{"channel": ChatURI("s1"), "clientSeq": 1, "action": map[string]any{}},
		})
		_ = cSide.WriteMessage(ctx, msg)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errRateLimited) {
			t.Fatalf("ServeConn err = %v, want %v", err, errRateLimited)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected connection to close after exceeding dispatchAction rate limit")
	}
}

// Rapid draft changes are coalesced off go-ahp's serial queue and Bridge.Close
// aborts retrying actions immediately without hanging for 30s.
func TestDraftCoalescingAndImmediateShutdown(t *testing.T) {
	b, m := testMirror(t)
	be := backend{b}

	// Enqueue 50 rapid draft changes while Dial always fails; ObserveAction
	// must return immediately without blocking on retries.
	start := time.Now()
	for i := range 50 {
		msg := userMessage(strings.Repeat("x", i+1))
		be.ObserveAction(b.ctx, host.ActionEvent{
			Channel: m.chat,
			Action:  ahptypes.StateAction{Value: &ahptypes.ChatDraftChangedAction{Draft: &msg}},
		})
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("ObserveAction blocked for %v on failing daemon", elapsed)
	}

	// Start a blocking StartTurn retry on a goroutine and verify Bridge.Close
	// aborts it immediately instead of waiting 30s.
	errCh := make(chan error, 1)
	go func() {
		errCh <- be.StartTurn(b.ctx, &host.Turn{Session: m.uri, Chat: m.chat, ID: "t1", Message: userMessage("hi")})
	}()
	time.Sleep(30 * time.Millisecond)

	closeStart := time.Now()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(closeStart); elapsed > 2*time.Second {
		t.Fatalf("Close took %v, want immediate shutdown", elapsed)
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected StartTurn to abort on Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartTurn did not abort when Bridge closed")
	}
}

// Multi-node sessions with colliding session IDs are keyed by (nodeID, id)
// and disambiguated cleanly; NodeID scoping filters out other nodes.
func TestMultiNodeKeyingAndScope(t *testing.T) {
	b, err := New(Options{Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	sA := &protocol.SessionInfo{Id: "same", NodeId: "node-a", Agent: "claude", State: protocol.StateRunning}
	sB := &protocol.SessionInfo{Id: "same", NodeId: "node-b", Agent: "claude", State: protocol.StateRunning}
	if err := b.add(b.ctx, sA); err != nil {
		t.Fatalf("add node-a: %v", err)
	}
	if err := b.add(b.ctx, sB); err != nil {
		t.Fatalf("add node-b: %v", err)
	}
	b.mu.Lock()
	mA := b.sessions[sessionKey{node: "node-a", id: "same"}]
	mB := b.sessions[sessionKey{node: "node-b", id: "same"}]
	b.mu.Unlock()
	if mA == nil || mB == nil {
		t.Fatalf("expected both nodes mirrored, got mA=%v mB=%v", mA, mB)
	}
	if mA.uri == mB.uri || mA.chat == mB.chat {
		t.Fatalf("expected distinct URIs on collision: A=(%s,%s) B=(%s,%s)", mA.uri, mA.chat, mB.uri, mB.chat)
	}

	// Verify NodeID scoping.
	scoped, err := New(Options{
		Dial:   func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") },
		NodeID: "node-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer scoped.Close()
	if !scoped.inScope(sA) || scoped.inScope(sB) {
		t.Fatalf("inScope mismatch: A=%v B=%v", scoped.inScope(sA), scoped.inScope(sB))
	}
}

// Each agent is listed with the one model its session runs: VS Code sends
// no message for an agent with no model to pick.
func TestAgentsListTheSessionModel(t *testing.T) {
	b, err := New(Options{Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for _, s := range []*protocol.SessionInfo{
		{Id: "a", Agent: "claude", State: protocol.StateRunning},
		{Id: "b", Agent: "codex", State: protocol.StateRunning},
		{Id: "c", Agent: "claude", State: protocol.StateRunning},
	} {
		if err := b.add(b.ctx, s); err != nil {
			t.Fatalf("add %s: %v", s.GetId(), err)
		}
	}

	agents := b.host.RootState().Agents
	if len(agents) != 2 {
		t.Fatalf("agents = %+v, want claude and codex", agents)
	}
	for _, a := range agents {
		if len(a.Models) != 1 {
			t.Fatalf("%s models = %+v, want one", a.Provider, a.Models)
		}
		m := a.Models[0]
		if m.Id != sessionModelID || m.Provider != a.Provider || m.Name == "" {
			t.Fatalf("%s model = %+v, want id %q of provider %q with a name", a.Provider, m, sessionModelID, a.Provider)
		}
	}

	raw, err := json.Marshal(b.host.RootState())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"models":[{"id":"session","provider":"claude","name":"Session model"}]`) {
		t.Fatalf("root state on the wire lacks claude's session model: %s", raw)
	}
}

// ServeDaemon exits promptly without leaking b.Run if Serve fails on startup.
func TestServeDaemonExitsCleanlyOnStartupError(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ServeDaemon(t.Context(), DaemonOptions{
			Dir: t.TempDir(),
			Run: t.TempDir(),
			Config: config.AHP{
				Listen: "0.0.0.0:8787", // refused by loopback check
			},
			Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") },
		})
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ServeDaemon hung after Serve startup failure")
	}
}

func secretAsk(id string) *protocol.Approval {
	return &protocol.Approval{
		Id: id, Tool: "request_secret", Kind: protocol.ToolSecret, Detail: "GitHub token",
		Input:     `{"name": "GitHub token", "prompt": "PROMPT-SENTINEL", "env": "GH_TOKEN", "node_name": "NODE-SENTINEL"}`,
		SecretPub: []byte("PUBKEY-SENTINEL-0123456789abcdef"),
	}
}

func secretAnswered(id, decision string) *protocol.HostEvent {
	return &protocol.HostEvent{Body: &protocol.HostEvent_ApprovalAnswered{
		ApprovalAnswered: &protocol.HostApprovalAnswered{ApprovalId: id, Decision: decision},
	}}
}

// A secret request is never an allow/deny tool call: an AHP client cannot
// seal a secret. The session shows it waits with a running notice, with
// nothing to confirm and none of the request's input, that completes as
// the request was answered in Mako or withdrawn.
func TestMirrorShowsSecretRequestAsNotice(t *testing.T) {
	if mirrorableApproval(secretAsk("x")) {
		t.Fatal("a secret request is mirrorable")
	}
	if mirrorableApproval(&protocol.Approval{Id: "x", Tool: "request_secret", SecretPub: []byte{1}}) {
		t.Fatal("an approval carrying a secret key is mirrorable")
	}

	for _, tc := range []struct {
		name, decision string
		success        bool
		past           string
	}{
		{"given", protocol.DecisionAllow, true, "Secret given in the Mako app"},
		{"declined", protocol.DecisionDeny, false, "Secret declined in the Mako app"},
		{"withdrawn", "", false, "Secret request ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := testMirror(t)
			user := &protocol.ChatMessage{Role: "user", Text: "Deploy", Id: "u1"}
			call := &protocol.ChatMessage{Role: "tool", Id: "c1", Tool: "request_secret", Detail: "GitHub token", Pending: true}
			a := secretAsk("sec1")
			m.apply(state(protocol.AgentWaiting, a, user, call))

			c, _ := b.host.ChatState(m.chat)
			calls := toolCalls(c)
			if _, found := calls[approvalPrefix+"sec1"]; found {
				t.Fatalf("the secret request was exposed as an approval: %+v", calls)
			}
			for id, v := range calls {
				if _, ok := v.(*ahptypes.ToolCallPendingConfirmationState); ok {
					t.Fatalf("tool call %s waits for a client's confirmation", id)
				}
			}
			notice, ok := calls[secretPrefix+"sec1"].(*ahptypes.ToolCallRunningState)
			if !ok {
				t.Fatalf("no running secret notice: %+v", calls)
			}
			if notice.ToolInput != nil {
				t.Fatalf("the notice carries the request's input: %+v", notice.ToolInput)
			}
			if msg := notice.InvocationMessage.Plain; msg == nil || !strings.Contains(*msg, "GitHub token") || !strings.Contains(*msg, "Mako app") {
				t.Fatalf("notice message = %+v", notice.InvocationMessage)
			}
			raw, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			for _, leak := range []string{"PROMPT-SENTINEL", "NODE-SENTINEL", "GH_TOKEN", "PUBKEY-SENTINEL"} {
				if strings.Contains(string(raw), leak) {
					t.Fatalf("the chat state carries %q of the secret request: %s", leak, raw)
				}
			}

			// Shown again unchanged, it is not started twice.
			m.apply(state(protocol.AgentWaiting, a, user, call))

			if tc.decision != "" {
				m.applyEvent(state(protocol.AgentWaiting, a, user, call), secretAnswered("sec1", tc.decision))
			}
			m.apply(state(protocol.AgentWorking, nil, user, call))
			c, _ = b.host.ChatState(m.chat)
			done, ok := toolCalls(c)[secretPrefix+"sec1"].(*ahptypes.ToolCallCompletedState)
			if !ok {
				t.Fatalf("the notice is not complete: %+v", toolCalls(c))
			}
			if done.Success != tc.success || done.PastTenseMessage.Plain == nil || *done.PastTenseMessage.Plain != tc.past {
				t.Fatalf("completed notice = success %v, %+v; want %v, %q", done.Success, done.PastTenseMessage, tc.success, tc.past)
			}
			m.mu.Lock()
			secret, approval := m.secret, m.approval
			m.mu.Unlock()
			if secret != "" || approval != "" {
				t.Fatalf("secret %q, approval %q still shown", secret, approval)
			}
		})
	}
}

// With no turn active, a secret request opens one for its notice, which
// completes with the turn; a client's confirmation of the notice, or of an
// approval ID naming the secret request, answers nothing.
func TestMirrorSecretNoticeNotAnswerable(t *testing.T) {
	b, m := testMirror(t)
	var dials atomic.Int32
	b.o.Dial = func(context.Context) (*client.Client, error) {
		dials.Add(1)
		return nil, errors.New("no daemon")
	}
	user := &protocol.ChatMessage{Role: "user", Text: "Help", Id: "u1"}
	m.apply(state(protocol.AgentIdle, nil, user))
	m.apply(state(protocol.AgentWaiting, secretAsk("sec2"), user))
	c, _ := b.host.ChatState(m.chat)
	if c.ActiveTurn == nil {
		t.Fatal("no turn shows the session waiting for a secret")
	}
	if _, ok := toolCalls(c)[secretPrefix+"sec2"].(*ahptypes.ToolCallRunningState); !ok {
		t.Fatalf("no running secret notice: %+v", toolCalls(c))
	}

	be := backend{b}
	turn := &host.Turn{Session: m.uri, Chat: m.chat, ID: c.ActiveTurn.Id}
	for _, id := range []string{secretPrefix + "sec2", approvalPrefix + "sec2"} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		be.ConfirmToolCall(ctx, turn, &ahptypes.ChatToolCallConfirmedAction{TurnId: turn.ID, ToolCallId: id, Approved: true})
		cancel()
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("a client's confirmation reached the daemon (%d dials)", n)
	}

	m.apply(state(protocol.AgentIdle, nil, user))
	c, _ = b.host.ChatState(m.chat)
	if c.ActiveTurn != nil {
		t.Fatalf("the notice's turn is still active: %+v", c.ActiveTurn)
	}
	if done, ok := toolCalls(c)[secretPrefix+"sec2"].(*ahptypes.ToolCallCompletedState); !ok || done.Success {
		t.Fatalf("the withdrawn notice = %#v, want completed unsuccessfully", toolCalls(c)[secretPrefix+"sec2"])
	}
}

// A secret request following an ordinary approval closes that approval
// and shows its notice; one ordinary approval following it completes the
// notice and waits for confirmation as ever.
func TestMirrorSecretNoticeBetweenApprovals(t *testing.T) {
	b, m := testMirror(t)
	user := &protocol.ChatMessage{Role: "user", Text: "Run", Id: "u1"}
	m.apply(state(protocol.AgentWaiting, &protocol.Approval{Id: "a1", Tool: "Bash", Detail: "ls"}, user))
	m.apply(state(protocol.AgentWaiting, secretAsk("sec3"), user))
	c, _ := b.host.ChatState(m.chat)
	calls := toolCalls(c)
	if _, ok := calls[approvalPrefix+"a1"].(*ahptypes.ToolCallCancelledState); !ok {
		t.Fatalf("the earlier approval is not closed: %+v", calls)
	}
	if _, ok := calls[secretPrefix+"sec3"].(*ahptypes.ToolCallRunningState); !ok {
		t.Fatalf("no running secret notice: %+v", calls)
	}
	m.apply(state(protocol.AgentWaiting, &protocol.Approval{Id: "a2", Tool: "Bash", Detail: "pwd"}, user))
	c, _ = b.host.ChatState(m.chat)
	calls = toolCalls(c)
	if _, ok := calls[secretPrefix+"sec3"].(*ahptypes.ToolCallCompletedState); !ok {
		t.Fatalf("the notice is not complete: %+v", calls)
	}
	if _, ok := calls[approvalPrefix+"a2"].(*ahptypes.ToolCallPendingConfirmationState); !ok {
		t.Fatalf("the next approval does not wait for confirmation: %+v", calls)
	}
}

// The events of a secret answered in a Mako window, live: the host tells
// the answer (AnswerApproval, then HostApprovalAnswered) and the info
// without the request, in either order. The notice says what the user did
// either way; with no answer told, it ends a moment after the request
// left the info.
func TestMirrorSecretNoticeLiveAnswer(t *testing.T) {
	user := &protocol.ChatMessage{Role: "user", Text: "Deploy", Id: "u1"}
	call := &protocol.ChatMessage{Role: "tool", Id: "c1", Tool: "request_secret", Detail: "GitHub token", Pending: true}
	info := func(st *protocol.HostState) *protocol.HostEvent {
		return &protocol.HostEvent{Body: &protocol.HostEvent_Info{Info: st.GetInfo()}}
	}
	notice := func(t *testing.T, b *Bridge, m *mirror) any {
		t.Helper()
		c, _ := b.host.ChatState(m.chat)
		return toolCalls(c)[secretPrefix+"sec1"]
	}
	completed := func(t *testing.T, b *Bridge, m *mirror, success bool, past string) {
		t.Helper()
		done, ok := notice(t, b, m).(*ahptypes.ToolCallCompletedState)
		if !ok {
			t.Fatalf("the notice is %#v, want completed", notice(t, b, m))
		}
		if done.Success != success || done.PastTenseMessage.Plain == nil || *done.PastTenseMessage.Plain != past {
			t.Fatalf("completed notice = success %v, %+v; want %v, %q", done.Success, done.PastTenseMessage, success, past)
		}
	}
	for _, tc := range []struct {
		name, decision string
		answerFirst    bool
		success        bool
		past           string
	}{
		{"given, answer first", protocol.DecisionAllow, true, true, "Secret given in the Mako app"},
		{"given, info first", protocol.DecisionAllow, false, true, "Secret given in the Mako app"},
		{"declined, info first", protocol.DecisionDeny, false, false, "Secret declined in the Mako app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := testMirror(t)
			m.secretAnswerWait = time.Hour // only the answer closes it
			asked := state(protocol.AgentWaiting, secretAsk("sec1"), user, call)
			m.applyEvent(asked, info(asked))
			if _, ok := notice(t, b, m).(*ahptypes.ToolCallRunningState); !ok {
				t.Fatalf("no running notice: %#v", notice(t, b, m))
			}
			gone := state(protocol.AgentWorking, nil, user, call)
			if tc.answerFirst {
				m.applyEvent(asked, secretAnswered("sec1", tc.decision))
				m.applyEvent(gone, info(gone))
			} else {
				m.applyEvent(gone, info(gone))
				if _, ok := notice(t, b, m).(*ahptypes.ToolCallRunningState); !ok {
					t.Fatalf("the notice closed before the answer was told: %#v", notice(t, b, m))
				}
				m.applyEvent(gone, secretAnswered("sec1", tc.decision))
			}
			completed(t, b, m, tc.success, tc.past)
		})
	}

	t.Run("not told", func(t *testing.T) {
		b, m := testMirror(t)
		m.secretAnswerWait = 20 * time.Millisecond
		asked := state(protocol.AgentWaiting, secretAsk("sec1"), user, call)
		m.applyEvent(asked, info(asked))
		gone := state(protocol.AgentWorking, nil, user, call)
		m.applyEvent(gone, info(gone))
		deadline := time.Now().Add(5 * time.Second)
		for {
			m.mu.Lock()
			shown := m.secret
			m.mu.Unlock()
			if shown == "" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the notice never ended")
			}
			time.Sleep(5 * time.Millisecond)
		}
		completed(t, b, m, false, "Secret request ended")
	})
}

// The bridge is shown among a session's front-ends by the names of the
// AHP clients active on it, and not at all with none.
func TestPresenceNamesTheActiveClients(t *testing.T) {
	name := func(s string) *string { return &s }
	cases := []struct {
		active []ahptypes.SessionActiveClient
		want   string
	}{
		{nil, ""},
		{[]ahptypes.SessionActiveClient{{ClientId: "a"}}, "AHP"},
		{[]ahptypes.SessionActiveClient{{ClientId: "a", DisplayName: name(" ")}}, "AHP"},
		{[]ahptypes.SessionActiveClient{{ClientId: "a", DisplayName: name("VS Code")}}, "VS Code (AHP)"},
		{[]ahptypes.SessionActiveClient{{ClientId: "a", DisplayName: name("VS Code")}, {ClientId: "b", DisplayName: name("VS Code")}, {ClientId: "c", DisplayName: name("web")}}, "VS Code, web (AHP)"},
		{[]ahptypes.SessionActiveClient{{ClientId: "c", DisplayName: name("web")}, {ClientId: "b", DisplayName: name("VS Code")}, {ClientId: "a", DisplayName: name("VS Code")}}, "VS Code, web (AHP)"},
	}
	for _, tc := range cases {
		if got := presence(tc.active); got != tc.want {
			t.Errorf("presence(%d clients) = %q, want %q", len(tc.active), got, tc.want)
		}
	}
}

func withQueue(st *protocol.HostState, items ...*protocol.HostQueued) *protocol.HostState {
	st.Queue = &protocol.HostQueue{Items: items}
	return st
}

func queuedIDs(c ahptypes.ChatState) []string {
	var out []string
	for _, q := range c.QueuedMessages {
		out = append(out, q.Id+"="+q.Message.Text)
	}
	return out
}

// The chat shows the session's queue as its queued messages, in its
// order, and follows it as prompts come and go.
func TestMirrorShowsTheSessionsQueue(t *testing.T) {
	b, m := testMirror(t)
	busy := func(items ...*protocol.HostQueued) *protocol.HostState {
		return withQueue(state(protocol.AgentWorking, nil, &protocol.ChatMessage{Role: "user", Text: "go", Id: "u1"}), items...)
	}
	m.apply(busy(&protocol.HostQueued{Id: "q1", Text: "one"}, &protocol.HostQueued{Id: "q2", Text: "two"}))
	c, _ := b.host.ChatState(m.chat)
	if got, want := queuedIDs(c), []string{"queued:q1=one", "queued:q2=two"}; !slices.Equal(got, want) {
		t.Fatalf("queued messages = %q, want %q", got, want)
	}
	m.applyEvent(busy(&protocol.HostQueued{Id: "q2", Text: "two"}, &protocol.HostQueued{Id: "q3", Text: "three"}), &protocol.HostEvent{Body: &protocol.HostEvent_Queue{}})
	c, _ = b.host.ChatState(m.chat)
	if got, want := queuedIDs(c), []string{"queued:q2=two", "queued:q3=three"}; !slices.Equal(got, want) {
		t.Fatalf("queued messages = %q, want %q", got, want)
	}

	// A prompt a client took out is not shown again while the session's
	// queue still holds it, nor is the prompt a client's turn stands for.
	if _, err := b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{Kind: ahptypes.PendingMessageKindQueued, Id: "queued:q2"}}); err != nil {
		t.Fatal(err)
	}
	if !m.dropQueued("q2") {
		t.Fatal("the prompt taken out was not shown")
	}
	m.queued("t", "q3")
	m.applyEvent(busy(&protocol.HostQueued{Id: "q2", Text: "two"}, &protocol.HostQueued{Id: "q3", Text: "three"}), &protocol.HostEvent{Body: &protocol.HostEvent_Queue{}})
	c, _ = b.host.ChatState(m.chat)
	if got := queuedIDs(c); len(got) != 0 {
		t.Fatalf("queued messages = %q, want none", got)
	}
}

// A turn go-ahp starts from a prompt of the session's queue stands for
// the prompt, which the session types itself: it is not sent again, its
// cancellation takes the prompt out of the queue, and the prompt's
// message in the log is the turn's.
func TestMirrorClaimsTheQueuedPromptATurnStartsFrom(t *testing.T) {
	b, m := testMirror(t)
	m.turnEndGrace = time.Millisecond
	m.apply(withQueue(state(protocol.AgentWorking, nil, &protocol.ChatMessage{Role: "user", Text: "go", Id: "u1"}), &protocol.HostQueued{Id: "q1", Text: "next"}))
	// The agent stops: its turn completes, and go-ahp starts the next
	// from the queued message. With no daemon, a prompt sent would fail
	// the turn.
	m.applyEvent(withQueue(state(protocol.AgentIdle, nil, &protocol.ChatMessage{Role: "user", Text: "go", Id: "u1"}), &protocol.HostQueued{Id: "q1", Text: "next"}), &protocol.HostEvent{Body: &protocol.HostEvent_Info{}})
	var turn string
	waitCond(t, 2*time.Second, "a turn started from the queued prompt", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		turn = m.queuedTurn
		return m.queuedID == "q1" && turn != ""
	})
	c, _ := b.host.ChatState(m.chat)
	if c.ActiveTurn == nil || c.ActiveTurn.Id != turn || c.ActiveTurn.Message.Text != "next" || len(c.QueuedMessages) != 0 {
		t.Fatalf("chat after the turn started: active %+v, queued %q", c.ActiveTurn, queuedIDs(c))
	}
	// The session types it, and the log shows it.
	m.applyEvent(state(protocol.AgentWorking, nil, &protocol.ChatMessage{Role: "user", Text: "go", Id: "u1"}, &protocol.ChatMessage{Role: "user", Text: "next", Id: "u2"}), &protocol.HostEvent{Body: &protocol.HostEvent_Chat{}})
	c, _ = b.host.ChatState(m.chat)
	if c.ActiveTurn == nil || c.ActiveTurn.Id != turn {
		t.Fatalf("the prompt's message started another turn: %+v", c.ActiveTurn)
	}
	for _, done := range c.Turns {
		if done.State == ahptypes.TurnStateError {
			t.Fatalf("a turn failed: %+v", done)
		}
	}
}

// A queued prompt the session delivered after go-ahp started a turn from
// it, before the turn claimed it, is still the turn's.
func TestMirrorClaimsAQueuedPromptAlreadyDelivered(t *testing.T) {
	b, m := testMirror(t)
	m.apply(withQueue(state(protocol.AgentWorking, nil), &protocol.HostQueued{Id: "q1", Text: "next"}))
	// go-ahp takes it out of the chat to start a turn...
	if _, err := b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{Kind: ahptypes.PendingMessageKindQueued, Id: "queued:q1"}}); err != nil {
		t.Fatal(err)
	}
	// ...and the session delivers it before the turn claims it.
	m.applyEvent(withQueue(state(protocol.AgentWorking, nil)), &protocol.HostEvent{Body: &protocol.HostEvent_Queue{}})
	if !m.claim(&host.Turn{ID: "t", Message: queuedMessage("q1", "next")}) {
		t.Fatal("claim = false, want a claim of a prompt no longer queued")
	}
	if m.stands("q1") {
		t.Fatal("already-delivered prompt should not stand as waiting in host queue")
	}
	if m.claim(&host.Turn{ID: "t2", Message: queuedMessage("q1", "next")}) {
		t.Fatal("a prompt was claimed twice")
	}

	// One a client took out of the chat as the session delivered it is
	// no turn's: a later turn of the same text is sent as any.
	m.apply(withQueue(state(protocol.AgentWorking, nil), &protocol.HostQueued{Id: "q2", Text: "again"}))
	if _, err := b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{Kind: ahptypes.PendingMessageKindQueued, Id: "queued:q2"}}); err != nil {
		t.Fatal(err)
	}
	m.applyEvent(withQueue(state(protocol.AgentWorking, nil)), &protocol.HostEvent{Body: &protocol.HostEvent_Queue{}})
	m.dropQueued("q2")
	if m.claim(&host.Turn{ID: "t3", Message: queuedMessage("q2", "again")}) {
		t.Fatal("a turn claimed a prompt a client took out")
	}
}
