//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ahpclient "github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"

	"github.com/coder/websocket"
	"github.com/gosuda/go-ahp/wstransport"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/ahp"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// ahpChat is an AHP client's copy of one chat, kept by the official
// reducers.
type ahpChat struct {
	t    *testing.T
	sub  *ahpclient.Subscription
	chat ahptypes.ChatState
}

func (a *ahpChat) until(ctx context.Context, what string, ok func(*ahptypes.ChatState) bool) {
	a.t.Helper()
	for !ok(&a.chat) {
		select {
		case ev := <-a.sub.Events():
			if act, isAct := ev.(ahpclient.SubscriptionEventAction); isAct && act.Envelope.RejectionReason == nil {
				ahpclient.ApplyActionToChat(&a.chat, act.Envelope.Action)
			}
		case <-ctx.Done():
			a.t.Fatalf("no chat with %s; turns %+v, active %+v", what, a.chat.Turns, a.chat.ActiveTurn)
		}
	}
}

func turnText(parts []ahptypes.ResponsePart) string {
	var b strings.Builder
	for _, p := range parts {
		if md, ok := p.Value.(*ahptypes.MarkdownResponsePart); ok {
			b.WriteString(md.Content)
		}
	}
	return b.String()
}

func attachAHPRunner(d *Daemon) {
	d.SetAHP(func(ctx context.Context, c AHPRunConfig) {
		ahp.ServeDaemon(ctx, ahp.DaemonOptions{
			Dir: c.Dir, Run: c.Run, Config: c.Config, NodeID: c.NodeID, Log: c.Log, DialConn: c.DialConn, OnListen: c.OnListen, OnClientDelta: c.OnClientDelta,
		})
	})
}

func startAHPDaemon(t *testing.T, name string, ahpCfg config.AHP) (*Daemon, string, string, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	dir := t.TempDir()
	run, err := config.RunDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	cfg := &config.Config{
		NodeID: name,
		Name:   name,
		P2P:    config.P2P{Disabled: true},
		AHP:    ahpCfg,
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = dir
	attachAHPRunner(d)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		defer close(done)
		runErr <- d.Run(ctx)
	}()
	select {
	case <-d.Ready():
	case <-done:
		t.Fatalf("daemon exited before ready: %v", <-runErr)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not shut down within 5s")
		}
	})
	return d, dir, run, cancel, done
}

// An AHP client sees a session's conversation as turns, its turns as the
// agent works, the draft both ways, and its own message typed into the
// session (clearing the matching shared draft) and its reply as its turn.
func TestAHPMirrorsASession(t *testing.T) {
	d := meshDaemon(t, "ahp")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	log := newClaudeLog(t, s)
	log.add("user", "Look at the build")
	log.add("assistant", "Reading the logs.")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	b, err := ahp.New(ahp.Options{Dial: func(ctx context.Context) (*client.Client, error) { return client.Dial(ctx, d.Socket()) }})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	go func() { _ = b.Run(ctx) }()
	ws, err := wstransport.NewHandler(b.ServeConn, wstransport.Options{Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ws)
	defer srv.Close()
	tr, err := ahpws.Connect(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), ahpws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ahpclient.Connect(ctx, tr, ahpclient.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if _, err := c.Initialize(ctx, "ahp-test", []string{ahptypes.ProtocolVersion}, nil); err != nil {
		t.Fatal(err)
	}

	chatURI := ahp.ChatURI("agent")
	var res *ahptypes.SubscribeResult
	var sub *ahpclient.Subscription
	waitFor(t, "the session mirrored", func() bool {
		res, sub, err = c.Subscribe(ctx, chatURI)
		return err == nil
	})
	a := &ahpChat{t: t, sub: sub, chat: *res.Snapshot.State.Chat}
	a.until(ctx, "the first turn", func(c *ahptypes.ChatState) bool {
		return len(c.Turns) == 1 && c.Turns[0].Message.Text == "Look at the build" && turnText(c.Turns[0].ResponseParts) == "Reading the logs."
	})

	// The agent works on a turn typed in its terminal.
	s.SetStatus(protocol.AgentWorking)
	log.add("user", "Fix it")
	log.add("assistant", "Fixing.")
	a.until(ctx, "the agent's turn", func(c *ahptypes.ChatState) bool {
		return c.ActiveTurn != nil && c.ActiveTurn.Message.Text == "Fix it"
	})
	s.SetStatus(protocol.AgentIdle)
	a.until(ctx, "the agent's turn done", func(c *ahptypes.ChatState) bool {
		return c.ActiveTurn == nil && len(c.Turns) == 2 && turnText(c.Turns[1].ResponseParts) == "Fixing."
	})

	// Set a matching shared draft, then start a turn from AHP: StartTurn must
	// pass ClearDraft: true and clear the draft on the host.
	act(t, dialDaemon(t, d), &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "Run the tests"}}})
	h := heldHost(t, d, s)
	waitFor(t, "draft adopted", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.state.GetDraft().GetText() == "Run the tests"
	})

	// The client's message is typed into the session, and the turn the
	// log then shows is the client's.
	if _, err := c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "mine", StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Message: ahptypes.Message{Text: "Run the tests", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the client's prompt typed and draft cleared", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.state.GetDraft().GetText() != "" {
			return false
		}
		for _, ev := range h.ring {
			if ev.GetPrompt().GetText() == "Run the tests" && ev.GetOrigin().GetClientId() == b.ClientID() {
				return true
			}
		}
		return false
	})
	s.SetStatus(protocol.AgentWorking)
	log.add("user", "Run the tests")
	log.add("assistant", "All pass.")
	a.until(ctx, "the reply in the client's turn", func(c *ahptypes.ChatState) bool {
		return c.ActiveTurn != nil && c.ActiveTurn.Id == "mine" && turnText(c.ActiveTurn.ResponseParts) == "All pass."
	})

	// The client steers the turn: the agent takes the message in while it
	// works, and the log has it as a queued command. It starts a turn of its
	// own, and the reply to it goes there.
	if _, err := c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindSteering, Id: "steer-1",
		Message: ahptypes.Message{Text: "Also lint", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the steering typed", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, ev := range h.ring {
			if ev.GetPrompt().GetText() == "Also lint" {
				return true
			}
		}
		return false
	})
	log.queue("Also lint")
	log.add("assistant", "Lint clean.")
	a.until(ctx, "the reply to the steering", func(c *ahptypes.ChatState) bool {
		return c.ActiveTurn != nil && c.ActiveTurn.Message.Text == "Also lint" && turnText(c.ActiveTurn.ResponseParts) == "Lint clean."
	})
	s.SetStatus(protocol.AgentIdle)
	a.until(ctx, "the client's turn done", func(c *ahptypes.ChatState) bool {
		return c.ActiveTurn == nil && len(c.Turns) == 4 && c.Turns[2].Id == "mine" && turnText(c.Turns[2].ResponseParts) == "All pass." &&
			c.Turns[3].Message.Text == "Also lint"
	})

	// A draft written in AHP is the session's, and one written in Mako is
	// the AHP client's.
	if _, err := c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatDraftChangedAction{
		Type: ahptypes.ActionTypeChatDraftChanged, Draft: &ahptypes.Message{Text: "from AHP", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the AHP draft in Mako", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.state.GetDraft().GetText() == "from AHP"
	})
	act(t, dialDaemon(t, d), &protocol.SessionAction{SessionId: "agent", ClientId: "desk", ClientSeq: 2, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "from Mako"}}})
	a.until(ctx, "the Mako draft in AHP", func(c *ahptypes.ChatState) bool {
		return c.Draft != nil && c.Draft.Text == "from Mako"
	})
}

// A client's createSession starts a Mako session of the agent it names, in
// its working directory, mirrored as the session the client named; the
// node's agents are listed for it though none runs, and the first message
// waits in the session's queue for the agent's prompt.
// ahpCreated is a session an AHP client started as VS Code starts one.
type ahpCreated struct {
	d    *Daemon
	b    *ahp.Bridge
	c    *ahpclient.Client
	uri  string
	st   ahptypes.SessionState
	made *protocol.SessionInfo
	h    *sessionHost
	s    *session.Session
}

// ahpConnect serves a bridge of d to a new AHP client, with allowCreate.
func ahpConnect(t *testing.T, ctx context.Context, d *Daemon, allowCreate bool) (*ahp.Bridge, *ahpclient.Client) {
	t.Helper()
	b, err := ahp.New(ahp.Options{Dial: func(ctx context.Context) (*client.Client, error) { return client.Dial(ctx, d.Socket()) }, AllowCreate: allowCreate})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	go func() { _ = b.Run(ctx) }()
	ws, err := wstransport.NewHandler(b.ServeConn, wstransport.Options{Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ws)
	t.Cleanup(srv.Close)
	tr, err := ahpws.Connect(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), ahpws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ahpclient.Connect(ctx, tr, ahpclient.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Shutdown(context.Background()) })
	if _, err := c.Initialize(ctx, "ahp-test", []string{ahptypes.ProtocolVersion}, nil); err != nil {
		t.Fatal(err)
	}
	return b, c
}

// ahpCreate starts a session of agent tester, which runs cmd, from an AHP
// client, and checks that it is a Mako session in the client's folder,
// mirrored once.
func ahpCreate(t *testing.T, ctx context.Context, cmd ...string) *ahpCreated {
	t.Helper()
	d := meshDaemonWith(t, "ahp-create", func(c *config.Config) {
		c.Agents["tester"] = agentspec.Agent{Command: cmd}
	})
	project := t.TempDir()
	b, c := ahpConnect(t, ctx, d, true)

	// VS Code resolves the session's options before it creates one.
	provider := "tester"
	var cfg ahptypes.ResolveSessionConfigResult
	if err := c.Request(ctx, "resolveSessionConfig", ahptypes.ResolveSessionConfigParams{Channel: ahptypes.RootResourceURI, Provider: &provider}, &cfg); err != nil {
		t.Fatalf("resolveSessionConfig: %v", err)
	}
	if len(cfg.Schema.Properties) != 0 || len(cfg.Values) != 0 {
		t.Fatalf("resolveSessionConfig = %+v, want no options", cfg)
	}

	// Wait for the bridge to advertise tester on ahp-root:// before calling
	// createSession so fast polling cannot exhaust createBurst (3 tokens at 0.2/s).
	rootRes, rootSub, err := c.Subscribe(ctx, ahptypes.RootResourceURI)
	if err != nil {
		t.Fatal(err)
	}
	root := *rootRes.Snapshot.State.Root
	for !slices.ContainsFunc(root.Agents, func(a ahptypes.AgentInfo) bool { return a.Provider == provider }) {
		select {
		case ev := <-rootSub.Events():
			if act, ok := ev.(ahpclient.SubscriptionEventAction); ok && act.Envelope.RejectionReason == nil {
				ahpclient.ApplyActionToRoot(&root, act.Envelope.Action)
			}
		case <-ctx.Done():
			t.Fatalf("provider %q never advertised on root: %+v", provider, root.Agents)
		}
	}

	// tester has no session yet, but the node can start it.
	uri := "ahp-session:/from-vscode"
	dir := (&url.URL{Scheme: "file", Path: project}).String()
	var out json.RawMessage
	if err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: uri, Provider: &provider, WorkingDirectories: []string{dir}}, &out); err != nil {
		t.Fatalf("a session of tester created: %v", err)
	}
	res, sub, err := c.Subscribe(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	st := *res.Snapshot.State.Session
	for st.Lifecycle != ahptypes.SessionLifecycleReady {
		select {
		case ev := <-sub.Events():
			if act, ok := ev.(ahpclient.SubscriptionEventAction); ok && act.Envelope.RejectionReason == nil {
				ahpclient.ApplyActionToSession(&st, act.Envelope.Action)
			}
		case <-ctx.Done():
			t.Fatalf("the created session is not ready: %+v", st)
		}
	}
	if st.DefaultChat == nil {
		t.Fatal("the created session has no chat")
	}

	var made *protocol.SessionInfo
	waitFor(t, "the Mako session listed", func() bool {
		list, err := dialDaemon(t, d).Sessions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range list {
			if x.GetAgent() == "tester" {
				made = x
				return true
			}
		}
		return false
	})
	wantDir, _ := filepath.EvalSymlinks(project)
	if gotDir, _ := filepath.EvalSymlinks(made.GetProject()); gotDir != wantDir {
		t.Fatalf("the session's project = %q, want %q", made.GetProject(), project)
	}
	waitFor(t, "the session titled as the Mako session", func() bool {
		var list ahptypes.ListSessionsResult
		if err := c.Request(ctx, "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &list); err != nil {
			t.Fatal(err)
		}
		var mine int
		for _, x := range list.Items {
			if x.Provider == "tester" {
				mine++
				if x.Resource != uri || x.Title == "" {
					return false
				}
			}
		}
		return mine == 1
	})
	s, ok := d.sessions.get(made.GetId())
	if !ok {
		t.Fatal("no session")
	}
	return &ahpCreated{d: d, b: b, c: c, uri: uri, st: st, made: made, h: heldHost(t, d, s), s: s}
}

func (a *ahpCreated) startTurn(t *testing.T, ctx context.Context, id, text string) {
	t.Helper()
	if _, err := a.c.Dispatch(ctx, *a.st.DefaultChat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		Type: ahptypes.ActionTypeChatTurnStarted, TurnId: id, StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Message: ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}}); err != nil {
		t.Fatal(err)
	}
}

// queued reports whether text waits in the session's queue, as the
// bridge's.
func (a *ahpCreated) queued(text string) bool {
	a.h.mu.Lock()
	defer a.h.mu.Unlock()
	for _, q := range a.h.queue {
		if q.item.GetText() == text && q.item.GetOrigin().GetClientId() == a.b.ClientID() {
			return true
		}
	}
	return false
}

// A client starts a session of an agent with no session yet. Its first
// message waits in the session's queue until the agent is ready, and then
// goes to it: here an agent that does not say when it is at its prompt.
func TestAHPCreatesASession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	a := ahpCreate(t, ctx, "sh", "-c", "echo ready; exec cat")

	a.startTurn(t, ctx, "first", "Look at the build")
	waitForWithin(t, 15*time.Second, "the first message typed into the agent", func() bool {
		screen, _, ok := a.s.ScreenState()
		return ok && strings.Contains(screen, "Look at the build") && !a.queued("Look at the build")
	})
}

// A turn cancelled while its message waits in the session's queue takes
// the message out of the queue: the agent never gets it.
func TestAHPCancelsAQueuedFirstMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// An agent that is never quiet is never ready for its first message.
	a := ahpCreate(t, ctx, "sh", "-c", "while :; do echo busy; sleep 0.2; done")

	a.startTurn(t, ctx, "first", "Do not run this")
	waitFor(t, "the first message queued", func() bool { return a.queued("Do not run this") })
	if _, err := a.c.Dispatch(ctx, *a.st.DefaultChat, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
		Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "first",
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the message taken out of the queue", func() bool { return !a.queued("Do not run this") })
	if screen, _, _ := a.s.ScreenState(); strings.Contains(screen, "Do not run this") {
		t.Fatalf("the cancelled message reached the agent:\n%s", screen)
	}
}

// An AHP client and the session's other front-ends share one queue: what
// the client queues waits in the session's queue, and what another
// front-end queues shows in the chat as a queued message; either takes
// out what the other queued.
func TestAHPSharesTheSessionsQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// An agent that is never quiet is never ready for a queued prompt.
	a := ahpCreate(t, ctx, "sh", "-c", "while :; do echo busy; sleep 0.2; done")
	a.startTurn(t, ctx, "first", "Look at the build")
	waitFor(t, "the first message queued", func() bool { return a.queued("Look at the build") })

	chatURI := *a.st.DefaultChat
	res, sub, err := a.c.Subscribe(ctx, chatURI)
	if err != nil {
		t.Fatal(err)
	}
	chat := &ahpChat{t: t, sub: sub, chat: *res.Snapshot.State.Chat}
	queuedTexts := func(c *ahptypes.ChatState) []string {
		var out []string
		for _, q := range c.QueuedMessages {
			if q.Kind == nil || *q.Kind == ahptypes.PendingMessageKindQueued {
				out = append(out, q.Message.Text)
			}
		}
		return out
	}

	// The client queues a message while its turn is active: it goes to
	// the session's queue, which the chat shows. The turn's own message,
	// queued too, is not shown again.
	if _, err := a.c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindQueued, Id: "later",
		Message: ahptypes.Message{Text: "Then run the tests", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the client's message in the session's queue", func() bool { return a.queued("Then run the tests") })
	chat.until(ctx, "the session's queue shown", func(c *ahptypes.ChatState) bool {
		return slices.Equal(queuedTexts(c), []string{"Then run the tests"}) && strings.HasPrefix(c.QueuedMessages[0].Id, "queued:")
	})

	// Another front-end queues a prompt: the chat shows it after the
	// client's.
	phone := dialDaemon(t, a.d)
	act(t, phone, &protocol.SessionAction{SessionId: a.made.GetId(), ClientId: "phone", ClientSeq: 1, Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: "And commit", Queue: true}}})
	chat.until(ctx, "the phone's prompt shown", func(c *ahptypes.ChatState) bool {
		return slices.Equal(queuedTexts(c), []string{"Then run the tests", "And commit"})
	})

	// The client takes the phone's prompt out, and the phone the client's.
	phoneID := chat.chat.QueuedMessages[1].Id
	if _, err := a.c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Type: ahptypes.ActionTypeChatPendingMessageRemoved, Kind: ahptypes.PendingMessageKindQueued, Id: phoneID,
	}}); err != nil {
		t.Fatal(err)
	}
	queue := func() []string {
		a.h.mu.Lock()
		defer a.h.mu.Unlock()
		var out []string
		for _, q := range a.h.queue {
			out = append(out, q.item.GetText())
		}
		return out
	}
	waitFor(t, "the phone's prompt out of the session's queue", func() bool {
		return slices.Equal(queue(), []string{"Look at the build", "Then run the tests"})
	})
	var mine string
	a.h.mu.Lock()
	for _, q := range a.h.queue {
		if q.item.GetText() == "Then run the tests" {
			mine = q.item.GetId()
		}
	}
	a.h.mu.Unlock()
	act(t, phone, &protocol.SessionAction{SessionId: a.made.GetId(), ClientId: "phone", ClientSeq: 2, Action: &protocol.SessionAction_CancelQueued{CancelQueued: &protocol.HostCancelQueued{Id: mine}}})
	chat.until(ctx, "the chat's queue emptied", func(c *ahptypes.ChatState) bool { return len(queuedTexts(c)) == 0 })
	if got := queue(); !slices.Equal(got, []string{"Look at the build"}) {
		t.Fatalf("the session's queue = %q, want the turn's message alone", got)
	}
}

// Without ahp.allow_create, createSession is refused before a session is
// made.
func TestAHPRefusesCreateUnlessAllowed(t *testing.T) {
	d := meshDaemonWith(t, "ahp-no-create", func(c *config.Config) {
		c.Agents["tester"] = agentspec.Agent{Command: []string{"sh", "-c", "exec cat"}}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, c := ahpConnect(t, ctx, d, false)

	provider := "tester"
	uri := "ahp-session:/refused"
	var out json.RawMessage
	err := c.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: uri, Provider: &provider, WorkingDirectories: []string{"file:///tmp"}}, &out)
	if err == nil || !strings.Contains(err.Error(), "allow_create") {
		t.Fatalf("createSession = %v, want a refusal that names ahp.allow_create", err)
	}
	if _, _, err := c.Subscribe(ctx, uri); err == nil {
		t.Fatal("a refused createSession left a session")
	}
}

// While an AHP client is active on a session, its tool approvals wait for an
// answer rather than going to the agent's terminal; structured questions are
// not held when only AHP (no Mako window) is watching.
func TestAHPHoldsApprovalsForAnActiveClient(t *testing.T) {
	d := meshDaemon(t, "ahp-approvals")
	addSessionOf(t, d, "agent", "claude")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	b, err := ahp.New(ahp.Options{Dial: func(cctx context.Context) (*client.Client, error) {
		return client.DialFunc(cctx, func(dctx context.Context) (net.Conn, error) {
			return d.DialAHPConn(dctx, true)
		})
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	go func() { _ = b.Run(ctx) }()
	ws, err := wstransport.NewHandler(b.ServeConn, wstransport.Options{Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ws)
	defer srv.Close()
	tr, err := ahpws.Connect(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), ahpws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ahpclient.Connect(ctx, tr, ahpclient.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if _, err := c.Initialize(ctx, "phone", []string{ahptypes.ProtocolVersion}, nil); err != nil {
		t.Fatal(err)
	}
	session := ahp.SessionURI("agent")
	waitFor(t, "the session mirrored", func() bool {
		_, _, err := c.Subscribe(ctx, session)
		return err == nil
	})
	time.Sleep(2500 * time.Millisecond) // a listing of the bridge's
	if d.approvals.watchingSession("agent") {
		t.Fatal("approvals wait with no AHP client active")
	}
	// The bridge follows the session for its clients, but with none
	// active on it, it is not one of the session's front-ends.
	s, _ := d.sessions.get("agent")
	h := heldHost(t, d, s)
	clients := func() []string {
		var out []string
		for _, c := range h.snapshot().GetClients().GetClients() {
			out = append(out, c.GetName())
		}
		return out
	}
	if got := clients(); len(got) != 0 {
		t.Fatalf("with no AHP client active, the session's front-ends are %q", got)
	}
	name := "VS Code"
	if _, err := c.Dispatch(ctx, session, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientSetAction{
		Type: ahptypes.ActionTypeSessionActiveClientSet, ActiveClient: ahptypes.SessionActiveClient{ClientId: "phone", DisplayName: &name, Tools: []ahptypes.ToolDefinition{}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 10*time.Second, "approvals held for the active client", func() bool { return d.approvals.watchingSession("agent") })
	waitFor(t, "the bridge shown as the active client", func() bool { return slices.Equal(clients(), []string{"VS Code (AHP)"}) })
	if d.approvals.watchingQuestions("agent") {
		t.Fatal("AHP-only client should not hold structured question approvals")
	}

	// Once the active client leaves, the bridge switches back to an observer
	// and the session's approvals are released immediately rather than waiting
	// out hostApprovalGrace.
	if _, err := c.Dispatch(ctx, session, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientRemovedAction{
		Type: ahptypes.ActionTypeSessionActiveClientRemoved, ClientId: "phone",
	}}); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 10*time.Second, "approvals released after active client leaves", func() bool {
		return !d.approvals.watchingSession("agent")
	})
	waitFor(t, "the bridge no longer shown as a front-end", func() bool {
		return len(clients()) == 0
	})
}

// End-to-end test over real ahp.Serve (loopback TCP + ahp.sock): auth/origin
// enforcement, CancelTurn, ConfirmToolCall (allow + deny), Steer, Info-before-
// Chat final reply preservation, and fast shutdown.
func TestAHPServeEndToEndActionsAndOrdering(t *testing.T) {
	d, dir, run, cancelDaemon, daemonDone := startAHPDaemon(t, "ahp-e2e", config.AHP{
		Listen:  "127.0.0.1:0",
		Origins: []string{"https://console.example"},
	})
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	log := newClaudeLog(t, s)

	waitForWithin(t, 10*time.Second, "AHP listening", func() bool { return d.AHPAddr() != "" })
	addr := d.AHPAddr()
	tokenPath := filepath.Join(dir, "ahp-token")
	tok, err := ahp.Token(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(run, "ahp.sock")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Auth/origin rejections on real ahp.Serve.
	wsURL := "ws://" + addr + ahp.Path
	if _, resp, err := websocket.Dial(ctx, wsURL+"?token="+tok, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("?token= must be rejected: err=%v resp=%v", err, resp)
	}
	if _, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}, "Origin": {"http://console.example"}},
	}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong origin scheme must be rejected: err=%v resp=%v", err, resp)
	}

	// Connect one client via ahp.sock (no token required) and verify handshake.
	unixHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(dctx, "unix", sockPath)
			},
		},
	}
	uConn, _, err := websocket.Dial(ctx, "ws://localhost"+ahp.Path, &websocket.DialOptions{HTTPClient: unixHTTP})
	if err != nil {
		t.Fatalf("connect ahp.sock: %v", err)
	}
	_ = uConn.Close(websocket.StatusNormalClosure, "")

	// Connect AHP client over loopback TCP with Bearer header + allowed Origin.
	tr, err := ahpws.Connect(ctx, wsURL, ahpws.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + tok},
			"Origin":        {"https://console.example"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ahpclient.Connect(ctx, tr, ahpclient.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if _, err := c.Initialize(ctx, "e2e-client", []string{ahptypes.ProtocolVersion}, nil); err != nil {
		t.Fatal(err)
	}

	sessURI := ahp.SessionURI("agent")
	chatURI := ahp.ChatURI("agent")
	var res *ahptypes.SubscribeResult
	var sub *ahpclient.Subscription
	waitFor(t, "session mirrored", func() bool {
		if _, _, err := c.Subscribe(ctx, sessURI); err != nil {
			return false
		}
		res, sub, err = c.Subscribe(ctx, chatURI)
		return err == nil
	})
	a := &ahpChat{t: t, sub: sub, chat: *res.Snapshot.State.Chat}

	// Make client active so approvals are held.
	if _, err := c.Dispatch(ctx, sessURI, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientSetAction{
		Type: ahptypes.ActionTypeSessionActiveClientSet, ActiveClient: ahptypes.SessionActiveClient{ClientId: "e2e-client", Tools: []ahptypes.ToolDefinition{}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitForWithin(t, 10*time.Second, "approvals held", func() bool { return d.approvals.watchingSession("agent") })

	// 1. Info-before-Chat ordering: write final reply right before transitioning
	// status from working -> done; final reply must appear in completed turn.
	s.SetStatus(protocol.AgentWorking)
	log.add("user", "Build project")
	a.until(ctx, "turn started", func(st *ahptypes.ChatState) bool {
		return st.ActiveTurn != nil && st.ActiveTurn.Message.Text == "Build project"
	})
	log.add("assistant", "Build succeeded cleanly.")
	s.SetStatus(protocol.AgentDone)
	a.until(ctx, "turn completed with final assistant reply", func(st *ahptypes.ChatState) bool {
		return st.ActiveTurn == nil && len(st.Turns) == 1 && turnText(st.Turns[0].ResponseParts) == "Build succeeded cleanly."
	})

	// 2. Steer + CancelTurn during an active turn.
	s.SetStatus(protocol.AgentWorking)
	log.add("user", "Long task")
	a.until(ctx, "second turn active", func(st *ahptypes.ChatState) bool {
		return st.ActiveTurn != nil && st.ActiveTurn.Message.Text == "Long task"
	})
	activeTurnID := a.chat.ActiveTurn.Id

	// Steer sends steering text to session host and removes pending steering message.
	if _, err := c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
		Type: ahptypes.ActionTypeChatPendingMessageSet,
		Kind: ahptypes.PendingMessageKindSteering,
		Id:   "steer-1",
		Message: ahptypes.Message{
			Text:   "focus on tests",
			Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	h := heldHost(t, d, s)
	waitFor(t, "steering prompt delivered", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, ev := range h.ring {
			if ev.GetPrompt().GetText() == "focus on tests" {
				return true
			}
		}
		return false
	})

	// 3. ConfirmToolCall: trigger real agent approvals, confirm one with
	// Approved: false (deny) and one with Approved: true (allow), and verify
	// the daemon's PermissionRequest hook receives the exact decisions and the
	// AHP client sees Cancelled vs Completed states respectively.
	seenApprovals := map[string]bool{}
	for _, tc := range []struct {
		name     string
		approved bool
		want     string
	}{
		{name: "deny", approved: false, want: protocol.DecisionDeny},
		{name: "allow", approved: true, want: protocol.DecisionAllow},
	} {
		hookSeq := time.Now().UnixNano() + int64(time.Second)
		s.ReportStatus(protocol.AgentWaiting, hookSeq)
		replyCh := make(chan hookReply, 1)
		go func() {
			replyCh <- d.approvals.ask(ctx, s, "claude", agent.Event{
				Tool:  "Bash",
				Input: json.RawMessage(`{"command":"echo ` + tc.name + `"}`),
			}, hookSeq)
		}()
		var approvalCallID string
		a.until(ctx, "approval tool call pending ("+tc.name+")", func(st *ahptypes.ChatState) bool {
			if st.ActiveTurn == nil {
				return false
			}
			for _, p := range st.ActiveTurn.ResponseParts {
				if tp, ok := p.Value.(*ahptypes.ToolCallResponsePart); ok {
					if pend, ok := tp.ToolCall.Value.(*ahptypes.ToolCallPendingConfirmationState); ok && strings.HasPrefix(pend.ToolCallId, "approval:") && !seenApprovals[pend.ToolCallId] {
						approvalCallID = pend.ToolCallId
						return true
					}
				}
			}
			return false
		})
		seenApprovals[approvalCallID] = true
		actConfirm := &ahptypes.ChatToolCallConfirmedAction{
			Type:       ahptypes.ActionTypeChatToolCallConfirmed,
			TurnId:     activeTurnID,
			ToolCallId: approvalCallID,
			Approved:   tc.approved,
		}
		if tc.approved {
			reason := ahptypes.ToolCallConfirmationReasonUserAction
			actConfirm.Confirmed = &reason
		} else {
			reason := ahptypes.ToolCallCancellationReasonDenied
			actConfirm.Reason = &reason
		}
		if _, err := c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: actConfirm}); err != nil {
			t.Fatal(err)
		}
		select {
		case hr := <-replyCh:
			if hr.Decision != tc.want {
				t.Fatalf("approval (%s) decision = %q, want %q", tc.name, hr.Decision, tc.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s approval reply", tc.name)
		}
		a.until(ctx, "approval closed ("+tc.name+")", func(st *ahptypes.ChatState) bool {
			if st.ActiveTurn == nil {
				return false
			}
			for _, p := range st.ActiveTurn.ResponseParts {
				if tp, ok := p.Value.(*ahptypes.ToolCallResponsePart); ok {
					if tc.approved {
						if done, ok := tp.ToolCall.Value.(*ahptypes.ToolCallCompletedState); ok && done.ToolCallId == approvalCallID {
							return true
						}
					} else {
						if canc, ok := tp.ToolCall.Value.(*ahptypes.ToolCallCancelledState); ok && canc.ToolCallId == approvalCallID {
							return true
						}
					}
				}
			}
			return false
		})
	}

	// 4. CancelTurn sends Escape (0x1b) to the session.
	rawOut := s.Subscribe()
	defer rawOut.Close()
	if _, err := c.Dispatch(ctx, chatURI, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{
		Type:   ahptypes.ActionTypeChatTurnCancelled,
		TurnId: activeTurnID,
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "CancelTurn delivered Escape prompt event", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		// CancelTurn sends SendPrompt{Keys: []byte{0x1b}} -> emits HostEvent_Prompt with empty text.
		for _, v := range slices.Backward(h.ring) {
			if p := v.GetPrompt(); p != nil && p.GetText() == "" {
				return true
			}
		}
		return false
	})

	// 5. Daemon shuts down cleanly and promptly (no 30s action retry hang).
	start := time.Now()
	cancelDaemon()
	select {
	case <-daemonDone:
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("daemon shutdown took %v, expected < 5s", elapsed)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("daemon hung on shutdown with active AHP connections")
	}
}

// VS Code connects to a remote agent host as its desktop renderer does: the
// token in the tkn query parameter, Origin vscode-file://vscode-app, no
// Authorization header and no subprotocol. It offers the protocol versions of
// VS Code 1.148, then lists the sessions for its Agent Sessions view.
func TestAHPServesVSCode(t *testing.T) {
	d, dir, _, _, _ := startAHPDaemon(t, "ahp-vscode", config.AHP{Listen: "127.0.0.1:0"})
	addSessionOf(t, d, "agent", "claude")
	waitForWithin(t, 10*time.Second, "AHP listening", func() bool { return d.AHPAddr() != "" })
	tok, err := ahp.Token(filepath.Join(dir, "ahp-token"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	wsURL := "ws://" + d.AHPAddr() + ahp.Path
	vscode := http.Header{"Origin": {"vscode-file://vscode-app"}}
	if _, resp, err := websocket.Dial(ctx, wsURL+"?tkn=wrong", &websocket.DialOptions{HTTPHeader: vscode}); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong tkn must be refused: err=%v resp=%v", err, resp)
	}
	tr, err := ahpws.Connect(ctx, wsURL+"?tkn="+tok, ahpws.DialOptions{HTTPHeader: vscode})
	if err != nil {
		t.Fatalf("VS Code handshake refused: %v", err)
	}
	c, err := ahpclient.Connect(ctx, tr, ahpclient.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	initRes, err := c.Initialize(ctx, "vscode", []string{"1.0.0", "0.10.0", "0.9.0"}, []string{ahptypes.RootResourceURI})
	if err != nil {
		t.Fatal(err)
	}
	if initRes.ProtocolVersion != "1.0.0" {
		t.Fatalf("negotiated protocolVersion = %q, want %q", initRes.ProtocolVersion, "1.0.0")
	}
	waitFor(t, "the session listed", func() bool {
		var res ahptypes.ListSessionsResult
		if err := c.Request(ctx, "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI}, &res); err != nil {
			t.Fatal(err)
		}
		for _, s := range res.Items {
			if s.Resource == ahp.SessionURI("agent") && s.Provider == "claude" {
				return true
			}
		}
		return false
	})
}

// External (AHP) daemon streams cannot approve local-window-only layout,
// template, or structured question approvals, and local scope blocks remote
// mesh nodes.
func TestAHPExternalStreamRefusesLocalOnlyApprovalsAndRemoteNodes(t *testing.T) {
	d := meshDaemon(t, "local-node")
	addSessionOf(t, d, "s1", "claude")
	s, _ := d.sessions.get("s1")

	ahpClient, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) {
		return d.DialAHPConn(ctx, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ahpClient.Close()

	// Stage a layout approval owned by d.layouts.
	staged, err := d.layouts.begin(&protocol.LayoutStage{Id: "lay-1", SessionId: "s1", Phase: protocol.LayoutApprove})
	if err != nil {
		t.Fatal(err)
	}
	defer d.layouts.end(staged)
	if _, err := ahpClient.SessionAction(t.Context(), &protocol.SessionAction{
		SessionId: "s1", ClientId: "ahp-test", ClientSeq: 1,
		Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: &protocol.AnswerApproval{
			SessionId: "s1", ApprovalId: "lay-1", Decision: protocol.DecisionAllow,
		}},
	}); err == nil {
		t.Fatal("AHP stream was allowed to answer a local-only layout approval")
	}

	// Open a meta prompt approval owned by d.metaPromptAsks.
	_ = d.metaPromptAsks.open("mp-1", "s1")
	defer d.metaPromptAsks.close("mp-1")
	if _, err := ahpClient.SessionAction(t.Context(), &protocol.SessionAction{
		SessionId: "s1", ClientId: "ahp-test", ClientSeq: 2,
		Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: &protocol.AnswerApproval{
			SessionId: "s1", ApprovalId: "mp-1", Decision: protocol.DecisionAllow,
		}},
	}); err == nil {
		t.Fatal("AHP stream was allowed to answer a meta prompt approval")
	}

	// Open a structured question approval in d.approvals.
	d.approvals.mu.Lock()
	if d.approvals.pending == nil {
		d.approvals.pending = map[string]*pendingApproval{}
	}
	d.approvals.pending["q-1"] = &pendingApproval{session: s, reply: make(chan *protocol.AnswerApproval, 1), hasQuestions: true}
	d.approvals.mu.Unlock()
	defer func() {
		d.approvals.mu.Lock()
		delete(d.approvals.pending, "q-1")
		d.approvals.mu.Unlock()
	}()
	if _, err := ahpClient.SessionAction(t.Context(), &protocol.SessionAction{
		SessionId: "s1", ClientId: "ahp-test", ClientSeq: 3,
		Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: &protocol.AnswerApproval{
			SessionId: "s1", ApprovalId: "q-1", Decision: protocol.DecisionAllow,
		}},
	}); err == nil {
		t.Fatal("AHP stream was allowed to answer a structured question approval")
	}

	// Local-scoped AHP refuses remote-node SessionAction and SubscribeSession.
	if _, err := ahpClient.SessionAction(t.Context(), &protocol.SessionAction{
		NodeId: "other-node", SessionId: "remote-1", ClientId: "ahp-test", ClientSeq: 4,
		Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "hi"}},
	}); err == nil {
		t.Fatal("local-scoped AHP allowed SessionAction on remote node")
	}
	if err := ahpClient.SubscribeSession(t.Context(), &protocol.SubscribeSession{
		NodeId: "other-node", SessionId: "remote-1", ClientId: "ahp-test",
	}, func(*protocol.HostSubscribed, *protocol.HostEvent) error { return nil }); err == nil {
		t.Fatal("local-scoped AHP allowed SubscribeSession on remote node")
	}
}

// An endpoint that listens on an address that is not loopback has its port
// closed to workspace sandboxes on every host; a loopback one only on
// loopback. An address that the endpoint refuses closes no port on every
// host, since nothing listens there.
func TestAHPRemoteListenDeniesPortOnAnyHost(t *testing.T) {
	for _, tc := range []struct {
		ahp  config.AHP
		want []int
	}{
		{config.AHP{Listen: "127.0.0.1:8788"}, nil},
		{config.AHP{Listen: "127.0.0.1:8788", AllowRemote: true}, nil},
		{config.AHP{Listen: "localhost:8788", AllowRemote: true}, nil},
		{config.AHP{Listen: "100.65.234.119:8788"}, nil},
		{config.AHP{Listen: "100.65.234.119:8788", AllowRemote: true}, []int{8788}},
		{config.AHP{Listen: "[fd7a:115c:a1e0::1]:8788", AllowRemote: true}, []int{8788}},
		{config.AHP{Listen: "100.65.234.119:0", AllowRemote: true}, nil},
		{config.AHP{Listen: "0.0.0.0:443", AllowRemote: true}, nil},
		{config.AHP{Listen: "[::]:443", AllowRemote: true}, nil},
		{config.AHP{Listen: "studio.ts.net:443", AllowRemote: true}, nil},
		{config.AHP{Listen: "224.0.0.1:8788", AllowRemote: true}, nil},
	} {
		d := New(&config.Config{NodeID: "n", AHP: tc.ahp}, slog.New(slog.DiscardHandler))
		if got := d.ahpDenyAnyHostPorts(); !slices.Equal(got, tc.want) {
			t.Errorf("%+v: ahpDenyAnyHostPorts = %v, want %v", tc.ahp, got, tc.want)
		}
		if _, port, _ := net.SplitHostPort(tc.ahp.Listen); port == "8788" {
			if got := d.ahpDenyPorts(); !slices.Contains(got, 8788) {
				t.Errorf("%+v: ahpDenyPorts = %v, want 8788 on loopback", tc.ahp, got)
			}
		}
	}
}

// While the endpoint listens, the port closed on every host is that of the
// address it bound. Once it stopped, or failed to start, no port is closed
// on every host.
func TestAHPDenyAnyHostPortsFollowsEndpoint(t *testing.T) {
	remote := config.AHP{Listen: "100.65.234.119:8788", AllowRemote: true}
	for _, listens := range []bool{true, false} {
		d := New(&config.Config{NodeID: "n", AHP: remote}, slog.New(slog.DiscardHandler))
		d.SetAHP(func(_ context.Context, c AHPRunConfig) {
			if !listens {
				return
			}
			c.OnListen("100.65.234.119:8788")
			if got := d.ahpDenyAnyHostPorts(); !slices.Equal(got, []int{8788}) {
				t.Errorf("while listening: ahpDenyAnyHostPorts = %v, want [8788]", got)
			}
		})
		d.serveAHP(t.Context(), t.TempDir(), t.TempDir(), remote)
		if got := d.ahpDenyAnyHostPorts(); got != nil {
			t.Errorf("listened %v, then stopped: ahpDenyAnyHostPorts = %v, want none", listens, got)
		}
	}
}

// A Seatbelt-sandboxed agent cannot read ahp-token, cannot connect to ahp.sock,
// and cannot connect to the AHP loopback TCP listen port.
func TestAHPSeatbeltSandboxIsolation(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skip(err)
	}
	if exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		t.Skip("sandbox-exec cannot apply a profile here, as inside another sandbox")
	}

	home, makoHome := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	d, dir, run, _, _ := startAHPDaemon(t, "ahp-sbx", config.AHP{Listen: "127.0.0.1:0"})
	waitForWithin(t, 10*time.Second, "AHP listening", func() bool { return d.AHPAddr() != "" })

	project := t.TempDir()
	sbxHome := filepath.Join(makoHome, "sandbox", "claude")
	if err := os.MkdirAll(sbxHome, 0o700); err != nil {
		t.Fatal(err)
	}
	spec, err := d.sandboxSpec("sbx-1", "claude", agentspec.SandboxWorkspace, []string{project}, sbxHome)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(os.TempDir(), "mako-sbx-ahp-test")
	if err := os.MkdirAll(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temp) })
	spec.Temp = temp

	if len(spec.DenyLoopbackPorts) == 0 {
		t.Fatalf("expected sandboxSpec to deny AHP loopback port for %s", d.AHPAddr())
	}

	// Start an unrelated loopback listener to prove only AHP's port is blocked.
	otherLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer otherLn.Close()
	go func() {
		for {
			c, err := otherLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available for sandbox socket probe")
	}
	probe := `
import socket, sys
ahp_host, ahp_port = sys.argv[1].rsplit(":", 1)
ok_host, ok_port = sys.argv[2].rsplit(":", 1)
tok_path, sock_path = sys.argv[3], sys.argv[4]

try:
    open(tok_path).read()
    print("token=yes")
except OSError:
    print("token=no")

try:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.connect(sock_path)
    s.close()
    print("unix=yes")
except OSError:
    print("unix=no")

try:
    c = socket.create_connection((ahp_host, int(ahp_port)), timeout=2)
    c.close()
    print("tcp_ahp=yes")
except OSError:
    print("tcp_ahp=no")

try:
    c = socket.create_connection((ok_host, int(ok_port)), timeout=2)
    c.close()
    print("tcp_other=yes")
except OSError:
    print("tcp_other=no")
`
	argv, err := sandbox.Command(*spec, []string{
		python, "-c", probe,
		d.AHPAddr(), otherLn.Addr().String(),
		filepath.Join(dir, "ahp-token"), filepath.Join(run, "ahp.sock"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = project
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("sandbox probe failed: %v\n%s", err, out.String())
	}
	got := map[string]string{}
	for line := range strings.Lines(out.String()) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			got[k] = v
		}
	}
	want := map[string]string{
		"token":     "no",
		"unix":      "no",
		"tcp_ahp":   "no",
		"tcp_other": "yes",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("sandbox probe %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// An AHP client's answer to a peer's session goes on marked external, as
// an AnswerApproval and in a SessionAction: the session's node refuses it
// for structured questions as it does one of its own AHP clients, and
// takes a Mako window's answer through the same node.
func TestAHPMeshScopeMarksForwardedAnswerExternal(t *testing.T) {
	a := meshDaemon(t, "ahp-answer-a")
	b := meshDaemon(t, "ahp-answer-b", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	addSessionOf(t, b, "agent", "claude")
	waitFor(t, "peer session visible", func() bool { return lists(t.Context(), dialDaemon(t, a), "agent") })
	s, _ := b.sessions.get("agent")
	reply := make(chan *protocol.AnswerApproval, 1)
	b.approvals.mu.Lock()
	if b.approvals.pending == nil {
		b.approvals.pending = map[string]*pendingApproval{}
	}
	b.approvals.pending["q1"] = &pendingApproval{session: s, reply: reply, hasQuestions: true}
	b.approvals.mu.Unlock()

	ahpClient, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) {
		return a.DialAHPConn(ctx, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ahpClient.Close()
	node := b.config().NodeID
	answer := func() *protocol.AnswerApproval {
		return &protocol.AnswerApproval{NodeId: node, SessionId: "agent", ApprovalId: "q1", Decision: protocol.DecisionAllow}
	}
	if _, err := ahpClient.AnswerApproval(t.Context(), answer()); err == nil || !strings.Contains(err.Error(), "questions are answered in Mako") {
		t.Fatalf("an AHP client's AnswerApproval through a peer: %v", err)
	}
	if _, err := ahpClient.SessionAction(t.Context(), &protocol.SessionAction{
		NodeId: node, SessionId: "agent", ClientId: "ahp-answer", ClientSeq: 1,
		Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: answer()},
	}); err == nil || !strings.Contains(err.Error(), "questions are answered in Mako") {
		t.Fatalf("an AHP client's SessionAction through a peer: %v", err)
	}
	select {
	case r := <-reply:
		t.Fatalf("the question was answered: %v", r)
	default:
	}

	if _, err := dialDaemon(t, a).AnswerApproval(t.Context(), answer()); err != nil {
		t.Fatalf("a window's answer through a peer: %v", err)
	}
	select {
	case r := <-reply:
		if r.GetExternal() {
			t.Fatalf("a window's answer arrived marked external: %v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a window's answer did not arrive")
	}
}

// In mesh scope, an AHP client subscribing to a remote peer's session relays
// External=true so the remote daemon holds tool approvals without holding
// structured questions off the agent's terminal.
func TestAHPMeshScopeMarksRelayedSubscriptionExternal(t *testing.T) {
	a := meshDaemon(t, "ahp-mesh-a")
	b := meshDaemon(t, "ahp-mesh-b", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	addSessionOf(t, b, "agent", "claude")
	waitFor(t, "peer session visible", func() bool { return lists(t.Context(), dialDaemon(t, a), "agent") })

	ahpClient, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) {
		return a.DialAHPConn(ctx, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ahpClient.Close()

	subCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	subscribed := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- ahpClient.SubscribeSession(subCtx, &protocol.SubscribeSession{
			NodeId:     b.config().NodeID,
			SessionId:  "agent",
			ClientId:   "ahp-mesh-client",
			ClientName: "AHP",
			Approvals:  true,
		}, func(first *protocol.HostSubscribed, _ *protocol.HostEvent) error {
			if first != nil {
				select {
				case subscribed <- struct{}{}:
				default:
				}
			}
			return nil
		})
	}()

	select {
	case <-subscribed:
	case err := <-done:
		t.Fatalf("SubscribeSession ended early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for relayed AHP SubscribeSession")
	}

	waitFor(t, "remote peer holds tool approvals for mesh AHP", func() bool {
		return b.approvals.watchingSession("agent")
	})
	if b.approvals.watchingQuestions("agent") {
		t.Fatal("remote peer held structured questions for an external (AHP) mesh subscriber")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SubscribeSession did not stop after cancel")
	}
}

// Local-scoped AHP omits direct-SSH sessions stored locally in d.sessions from
// ListSessions and refuses SubscribeSession, SessionAction, and AnswerApproval
// targeting them even if NodeId is omitted.
func TestAHPLocalScopeBlocksDirectSSHSessions(t *testing.T) {
	d := meshDaemon(t, "ahp-local-ssh")
	addSessionOf(t, d, "local-1", "claude")

	sshSess, err := session.Start(session.Spec{
		ID: "ssh-1", NodeID: "ssh:box1", Agent: "claude", Project: t.TempDir(),
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sshSess.Close() })
	d.sessions.add(sshSess)

	ahpClient, err := client.DialFunc(t.Context(), func(ctx context.Context) (net.Conn, error) {
		return d.DialAHPConn(ctx, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ahpClient.Close()

	list, err := ahpClient.ListSessions(t.Context(), &protocol.ListSessions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].GetId() != "local-1" {
		t.Fatalf("local-scoped AHP ListSessions = %v, want only [local-1]", list)
	}

	if err := ahpClient.SubscribeSession(t.Context(), &protocol.SubscribeSession{
		SessionId: "ssh-1", ClientId: "ahp-local",
	}, func(*protocol.HostSubscribed, *protocol.HostEvent) error { return nil }); err == nil {
		t.Fatal("local-scoped AHP allowed SubscribeSession on direct-SSH session with empty NodeId")
	}
	if _, err := ahpClient.SessionAction(t.Context(), &protocol.SessionAction{
		SessionId: "ssh-1", ClientId: "ahp-local", ClientSeq: 1,
		Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "hi"}},
	}); err == nil {
		t.Fatal("local-scoped AHP allowed SessionAction on direct-SSH session with empty NodeId")
	}
	if _, err := ahpClient.AnswerApproval(t.Context(), &protocol.AnswerApproval{
		SessionId: "ssh-1", ApprovalId: "a1", Decision: protocol.DecisionAllow,
	}); err == nil {
		t.Fatal("local-scoped AHP allowed AnswerApproval on direct-SSH session with empty NodeId")
	}
}
