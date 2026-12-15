package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDaemonCustomActionsCrossDeviceMeshPrompts(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	server := p.server
	serverID := server.config().NodeID
	cServer := dialDaemon(t, server)
	cPhone := p.c

	proj := t.TempDir()
	sshSess := addHeadlessSession(t, server, "ssh-ca-secret", "ssh:bastion", "shell", proj, protocol.CapDirectSSH)
	localSess := addHeadlessSession(t, server, "local-ca-sess", serverID, "shell", proj, 0)

	actionsJS := `
let statusEvents = [];

mako.on("session.status", (ev) => {
  statusEvents.push(ev.sessionId);
});

mako.action("inspect-events", () => statusEvents);

mako.action("deploy", {
  title: "Deploy Service",
  description: "Cross-device deploy prompt",
  shortcut: "Cmd+Shift+Y",
}, async () => {
  const env = await mako.pick("Choose environment", [
    { id: "staging", label: "Staging" },
    { id: "prod", label: "Production" },
  ]);
  const tag = await mako.input("Release tag?", { defaultValue: "v1.0.0" });
  const list = await mako.sessions.list();
  const ids = list.map((s) => s.id);
  await mako.sessions.rename("` + localSess.ID() + `", env + "-" + tag);
  return { env, tag, ids };
});
`
	if err := os.WriteFile(filepath.Join(server.dir, "actions.js"), []byte(actionsJS), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reload & list from remote peer (phone -> server)
	listed, err := cPhone.ListCustomActions(ctx, &protocol.ListCustomActions{NodeId: serverID, Reload: true})
	if err != nil {
		t.Fatalf("remote ListCustomActions: %v", err)
	}
	if !listed.GetPresent() || listed.GetLoadError() != "" || len(listed.GetActions()) != 2 {
		t.Fatalf("unexpected remote ListCustomActions: %+v", listed)
	}

	// Peer stream must not be permitted to run check_only with arbitrary JS source.
	peerCheck := peerRPC(t, server, protocol.TypeListCustomActions, &protocol.ListCustomActions{
		CheckOnly:   true,
		CheckSource: []byte(`mako.action("x", () => 1)`),
	})
	if peerCheck.Type() != protocol.TypeError || !strings.Contains(peerCheck.GetError().GetMessage(), "check_only") {
		t.Fatalf("expected peer check_only rejection, got %s: %v", peerCheck.Type(), peerCheck.GetError())
	}

	// Local check_only succeeds without disturbing active runtime.
	localCheck, err := cServer.ListCustomActions(ctx, &protocol.ListCustomActions{
		CheckOnly:   true,
		CheckSource: []byte(`mako.action("dry", () => 42)`),
	})
	if err != nil || localCheck.GetLoadError() != "" || len(localCheck.GetActions()) != 1 {
		t.Fatalf("local check_only = (%+v, %v)", localCheck, err)
	}

	// Emit lifecycle events for direct-SSH and local sessions; only local may reach actions.js.
	server.pluginLifecycleEvent(session.LifecycleEvent{Kind: session.LifecycleStatus, Session: sshSess.Info()})
	server.pluginLifecycleEvent(session.LifecycleEvent{Kind: session.LifecycleStatus, Session: localSess.Info()})

	waitForWithin(t, 10*time.Second, "actions.js receives local session.status only", func() bool {
		res, rerr := cServer.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "inspect-events"})
		return rerr == nil && res.GetValueJson() == `["`+localSess.ID()+`"]`
	})

	// Subscribe to WatchActionPrompts from BOTH local desktop (cServer) and remote mesh peer (cPhone, empty NodeId!).
	serverEvents := make(chan *protocol.ActionPromptEvent, 32)
	phoneEvents := make(chan *protocol.ActionPromptEvent, 32)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()

	go func() {
		_ = cServer.WatchActionPrompts(wctx, nil, func(ev *protocol.ActionPromptEvent) {
			serverEvents <- ev
		})
	}()
	go func() {
		_ = cPhone.WatchActionPrompts(wctx, nil, func(ev *protocol.ActionPromptEvent) {
			phoneEvents <- ev
		})
	}()

	// Give mesh peer prompt watcher a brief moment to establish follow stream,
	// or rely on WatchPrompts initial snapshot if action starts first!
	time.Sleep(80 * time.Millisecond)

	type runOutcome struct {
		res *protocol.CustomActionResult
		err error
	}
	runDone := make(chan runOutcome, 1)
	go func() {
		res, rerr := cServer.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "deploy"})
		runDone <- runOutcome{res: res, err: rerr}
	}()

	nextMatching := func(ch <-chan *protocol.ActionPromptEvent, match func(*protocol.ActionPromptEvent) bool) *protocol.ActionPromptEvent {
		t.Helper()
		for {
			select {
			case ev := <-ch:
				if match(ev) {
					return ev
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for matching ActionPromptEvent")
				return nil
			}
		}
	}

	// Both devices receive the opened pick prompt!
	pickServer := nextMatching(serverEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetOpened() && ev.GetPrompt().GetKind() == protocol.ActionPromptKindPick
	})
	pickPhone := nextMatching(phoneEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetOpened() && ev.GetPromptId() == pickServer.GetPromptId()
	})
	if pickPhone.GetNodeId() != serverID {
		t.Fatalf("phone event NodeId = %q, want %q", pickPhone.GetNodeId(), serverID)
	}

	// Phone answers first across the mesh!
	ansPhone, err := cPhone.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		NodeId:   pickPhone.GetNodeId(),
		PromptId: pickPhone.GetPromptId(),
		Value:    "prod",
	})
	if err != nil {
		t.Fatalf("phone AnswerActionPrompt: %v", err)
	}
	if !ansPhone.GetAccepted() || ansPhone.GetAlreadyAnswered() {
		t.Fatalf("phone answer = %+v, want accepted=true", ansPhone)
	}

	// Server client answers late -> Accepted=false, AlreadyAnswered=true.
	ansLate, err := cServer.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		PromptId: pickServer.GetPromptId(),
		Value:    "staging",
	})
	if err != nil {
		t.Fatalf("server late AnswerActionPrompt: %v", err)
	}
	if ansLate.GetAccepted() || !ansLate.GetAlreadyAnswered() {
		t.Fatalf("server late answer = %+v, want accepted=false already_answered=true", ansLate)
	}

	// Both devices receive the closed event for the pick prompt.
	_ = nextMatching(serverEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetClosed() && ev.GetPromptId() == pickServer.GetPromptId()
	})
	_ = nextMatching(phoneEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetClosed() && ev.GetPromptId() == pickServer.GetPromptId()
	})

	// Next, both devices receive the input prompt; server answers it, phone sees closed!
	inServer := nextMatching(serverEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetOpened() && ev.GetPrompt().GetKind() == protocol.ActionPromptKindInput
	})
	_ = nextMatching(phoneEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetOpened() && ev.GetPromptId() == inServer.GetPromptId()
	})

	ansIn, err := cServer.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		PromptId: inServer.GetPromptId(),
		Value:    "v2.1.0",
	})
	if err != nil || !ansIn.GetAccepted() {
		t.Fatalf("server AnswerActionPrompt(input) = (%+v, %v)", ansIn, err)
	}
	_ = nextMatching(phoneEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetClosed() && ev.GetPromptId() == inServer.GetPromptId()
	})

	out := <-runDone
	if out.err != nil {
		t.Fatalf("RunCustomAction(deploy): %v", out.err)
	}
	var payload struct {
		Env string   `json:"env"`
		Tag string   `json:"tag"`
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal([]byte(out.res.GetValueJson()), &payload); err != nil {
		t.Fatalf("unmarshal deploy result %q: %v", out.res.GetValueJson(), err)
	}
	if payload.Env != "prod" || payload.Tag != "v2.1.0" {
		t.Fatalf("unexpected deploy payload: %+v", payload)
	}
	for _, id := range payload.IDs {
		if id == sshSess.ID() {
			t.Fatalf("mako.sessions.list leaked direct-SSH session %q", id)
		}
	}
	if got := localSess.Info().GetName(); got != "prod-v2.1.0" {
		t.Fatalf("localSess name = %q, want prod-v2.1.0", got)
	}
}
