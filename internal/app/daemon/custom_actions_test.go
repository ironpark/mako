package daemon

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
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

	// check_source without check_only must be rejected rather than silently ignored.
	if _, err := cServer.ListCustomActions(ctx, &protocol.ListCustomActions{
		CheckSource: []byte(`mako.action("ignored", () => 1)`),
	}); err == nil || !strings.Contains(err.Error(), "check_only") {
		t.Fatalf("expected check_source without check_only error, got %v", err)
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

	// Invalid pick option across the wire is rejected without closing the prompt.
	if _, err := cPhone.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		NodeId:   pickPhone.GetNodeId(),
		PromptId: pickPhone.GetPromptId(),
		Value:    "invalid-choice",
	}); err == nil {
		t.Fatal("expected invalid pick choice to return error")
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

	_ = nextMatching(serverEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetClosed() && ev.GetPromptId() == pickServer.GetPromptId()
	})
	_ = nextMatching(phoneEvents, func(ev *protocol.ActionPromptEvent) bool {
		return ev.GetClosed() && ev.GetPromptId() == pickServer.GetPromptId()
	})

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

func TestDaemonCustomActionsAHPScopeAllowCreateAndTunnelNoCascade(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Also let phone trust server so both sides are mutually trusted.
	letIn(t, p.phone, p.server)
	waitFor(t, "mutual trust between phone and server", func() bool {
		return trustedBy(p.server, p.phone) && trustedBy(p.phone, p.server)
	})

	phone := p.phone
	server := p.server
	serverID := server.config().NodeID

	// Install actions.js on BOTH phone (local) and server (remote peer).
	localActions := `
mako.action("ping", () => "pong");
mako.action("spawn-shell", async (ctx) => {
  return await mako.sessions.open("shell", { project: ctx.project, name: "from-action" });
});
`
	if err := os.WriteFile(filepath.Join(phone.dir, "actions.js"), []byte(localActions), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteActions := `
mako.action("remote-ask", async () => {
  return await mako.input("Remote question?");
});
`
	if err := os.WriteFile(filepath.Join(server.dir, "actions.js"), []byte(remoteActions), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. External AHP connection with localOnly == true (ahp.scope = "local") and allow_create == false:
	ahpLocalCli, err := client.DialFunc(ctx, func(dctx context.Context) (net.Conn, error) {
		return phone.DialAHPConn(dctx, true)
	})
	if err != nil {
		t.Fatalf("DialAHPConn(localOnly=true): %v", err)
	}
	defer ahpLocalCli.Close()

	// check_only / check_source must be rejected on external AHP streams!
	if _, err := ahpLocalCli.ListCustomActions(ctx, &protocol.ListCustomActions{
		CheckOnly:   true,
		CheckSource: []byte(`mako.action("x", () => 1)`),
	}); err == nil || !strings.Contains(err.Error(), "check_only") {
		t.Fatalf("expected external AHP check_only rejection, got %v", err)
	}

	// Local read-only custom action succeeds on AHP local stream, while mako.sessions.open is blocked when AllowCreate == false!
	if res, err := ahpLocalCli.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "ping"}); err != nil || res.GetValueJson() != `"pong"` {
		t.Fatalf("AHP local RunCustomAction(ping) = (%+v, %v)", res, err)
	}
	if _, err := ahpLocalCli.RunCustomAction(ctx, &protocol.RunCustomAction{
		ActionId: "spawn-shell",
		Project:  t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "ahp.allow_create") {
		t.Fatalf("expected AHP allow_create=false to block mako.sessions.open, got %v", err)
	}

	// All 4 forwarded custom-action RPCs must be rejected when ahp.scope = "local"!
	if _, err := ahpLocalCli.ListCustomActions(ctx, &protocol.ListCustomActions{NodeId: serverID}); err == nil || !strings.Contains(err.Error(), "ahp scope is local") {
		t.Fatalf("expected local AHP ListCustomActions remote refusal, got %v", err)
	}
	if _, err := ahpLocalCli.RunCustomAction(ctx, &protocol.RunCustomAction{NodeId: serverID, ActionId: "remote-ask"}); err == nil || !strings.Contains(err.Error(), "ahp scope is local") {
		t.Fatalf("expected local AHP RunCustomAction remote refusal, got %v", err)
	}
	if _, err := ahpLocalCli.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{NodeId: serverID, PromptId: "p-1", Cancelled: true}); err == nil || !strings.Contains(err.Error(), "ahp scope is local") {
		t.Fatalf("expected local AHP AnswerActionPrompt remote refusal, got %v", err)
	}
	if err := ahpLocalCli.WatchActionPrompts(ctx, &protocol.WatchActionPrompts{NodeId: serverID}, func(*protocol.ActionPromptEvent) {}); err == nil || !strings.Contains(err.Error(), "ahp scope is local") {
		t.Fatalf("expected local AHP WatchActionPrompts remote refusal, got %v", err)
	}

	// Even with ahp.scope = "mesh" (localOnly=false), remote RunCustomAction is blocked when allow_create == false!
	ahpMeshNoCreate, err := client.DialFunc(ctx, func(dctx context.Context) (net.Conn, error) {
		return phone.DialAHPConn(dctx, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ahpMeshNoCreate.Close()
	if _, err := ahpMeshNoCreate.RunCustomAction(ctx, &protocol.RunCustomAction{NodeId: serverID, ActionId: "remote-ask"}); err == nil || !strings.Contains(err.Error(), "ahp.allow_create") {
		t.Fatalf("expected mesh AHP allow_create=false to block remote RunCustomAction, got %v", err)
	}

	// 2. SSH daemon-tunnel prepareDaemonRequest preserves LocalOnly: true and LocalOnly watch never cascades peer prompts!
	sshMgr := newSSHManager(nil)
	sshMgr.entries["ssh:tun"] = &sshEntry{
		host:  config.SSHHost{ID: "tun", Host: "tun.local"},
		probe: sshremote.ProbeResult{Home: "/home/tun"},
	}
	tunWatch := sshMgr.prepareDaemonRequest("ssh:tun", &protocol.WatchActionPrompts{
		NodeId:    "ssh:tun",
		LocalOnly: true,
	}).(*protocol.WatchActionPrompts)
	if tunWatch.GetNodeId() != "" || !tunWatch.GetLocalOnly() {
		t.Fatalf("prepareDaemonRequest(WatchActionPrompts) = %+v, want empty NodeId and LocalOnly=true", tunWatch)
	}
	tunRun := sshMgr.prepareDaemonRequest("ssh:tun", &protocol.RunCustomAction{
		NodeId:   "ssh:tun",
		ActionId: "ping",
		Project:  "~/repo",
	}).(*protocol.RunCustomAction)
	if tunRun.GetNodeId() != "" || tunRun.GetProject() != "/home/tun/repo" {
		t.Fatalf("prepareDaemonRequest(RunCustomAction) = %+v, want expanded /home/tun/repo", tunRun)
	}

	// Open a prompt on server, and connect to phone's local Unix socket with LocalOnly: true
	// (simulating an incoming SSH daemon-tunnel peer watcher!). Phone must NOT forward server's prompt!
	cServer := dialDaemon(t, server)
	cPhoneLocal := dialDaemon(t, phone)

	tunEvents := make(chan *protocol.ActionPromptEvent, 16)
	fullEvents := make(chan *protocol.ActionPromptEvent, 16)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()

	go func() {
		_ = cPhoneLocal.WatchActionPrompts(wctx, &protocol.WatchActionPrompts{LocalOnly: true}, func(ev *protocol.ActionPromptEvent) {
			tunEvents <- ev
		})
	}()
	go func() {
		_ = cPhoneLocal.WatchActionPrompts(wctx, nil, func(ev *protocol.ActionPromptEvent) {
			fullEvents <- ev
		})
	}()
	// Mutual watcher from server side at the same time to prove zero loop/echo!
	serverSideEvents := make(chan *protocol.ActionPromptEvent, 16)
	go func() {
		_ = cServer.WatchActionPrompts(wctx, nil, func(ev *protocol.ActionPromptEvent) {
			serverSideEvents <- ev
		})
	}()
	time.Sleep(100 * time.Millisecond)

	remoteDone := make(chan error, 1)
	go func() {
		_, rerr := cServer.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "remote-ask"})
		remoteDone <- rerr
	}()

	// fullEvents (normal GUI on phone) sees server's prompt once; tunEvents (LocalOnly: true) MUST NOT see server's prompt!
	var remotePromptID string
	select {
	case ev := <-fullEvents:
		if !ev.GetOpened() || ev.GetNodeId() != serverID {
			t.Fatalf("unexpected fullEvents prompt: %+v", ev)
		}
		remotePromptID = ev.GetPromptId()
	case <-ctx.Done():
		t.Fatal("timed out waiting for server prompt on fullEvents")
	}

	time.Sleep(120 * time.Millisecond)
	select {
	case leaked := <-tunEvents:
		t.Fatalf("LocalOnly (SSH tunnel) WatchActionPrompts cascaded remote peer prompt: %+v", leaked)
	default:
	}

	// Server side watcher must only have received its own single open event (no mutual echo loop!).
	openCount := 0
drainLoop:
	for {
		select {
		case ev := <-serverSideEvents:
			if ev.GetOpened() {
				openCount++
			}
		default:
			break drainLoop
		}
	}
	if openCount != 1 {
		t.Fatalf("mutual WatchActionPrompts echoed prompt %d times, want 1", openCount)
	}

	if _, err := cPhoneLocal.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		NodeId:    serverID,
		PromptId:  remotePromptID,
		Cancelled: true,
	}); err != nil {
		t.Fatalf("AnswerActionPrompt cancel: %v", err)
	}
	<-remoteDone

	// 3. Revision gate in streamFor: downgrading server's known revision below RevisionCustomActions returns CodeUnsupported!
	phone.peers.mu.Lock()
	serverNode := phone.peers.nodes[serverID]
	var origRev int64
	if serverNode != nil {
		origRev = serverNode.GetRevision()
		serverNode.Revision = protocol.RevisionCustomActions - 1
	}
	phone.peers.mu.Unlock()
	if serverNode != nil {
		t.Cleanup(func() {
			phone.peers.mu.Lock()
			serverNode.Revision = origRev
			phone.peers.mu.Unlock()
		})
		_, revErr := cPhoneLocal.ListCustomActions(ctx, &protocol.ListCustomActions{NodeId: serverID})
		if !protocol.HasCode(revErr, protocol.CodeUnsupported) {
			t.Fatalf("expected CodeUnsupported for Revision < RevisionCustomActions, got %v", revErr)
		}
	}

	// 4. SandboxOrigin check on mako.sessions.open: passing an unknown invoking
	// SessionId fails closed rather than spawning an unsandboxed child session!
	if _, err := cPhoneLocal.RunCustomAction(ctx, &protocol.RunCustomAction{
		ActionId:  "spawn-shell",
		SessionId: "untracked-sandbox-session",
		Project:   t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "cannot determine sandbox") {
		t.Fatalf("expected unknown invoking SessionId to fail closed on mako.sessions.open, got %v", err)
	}
}

func TestDaemonCustomActionsMultiHopViaPromptRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 3-node chain: nodeA -> nodeB (via) -> nodeC (far target).
	// nodeB lets nodeA in, and nodeC lets nodeB in (nodeC does NOT directly let nodeA in).
	nodeA := meshDaemon(t, "hop-a")
	nodeB := meshDaemon(t, "hop-b", p2pAddr(nodeA))
	nodeC := meshDaemon(t, "hop-c", p2pAddr(nodeB))
	letIn(t, nodeB, nodeA)
	letIn(t, nodeC, nodeB)

	nodeBID := nodeB.config().NodeID
	nodeCID := nodeC.config().NodeID
	waitFor(t, "nodeA discovers multi-hop route to nodeC via nodeB", func() bool {
		_, ok := nodeA.routing()[nodeCID]
		return ok
	})

	// Install distinct prompt actions on nodeB (via) and nodeC (far target).
	if err := os.WriteFile(filepath.Join(nodeB.dir, "actions.js"), []byte(`
mako.action("ask-b", async () => await mako.input("Prompt from B"));
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeC.dir, "actions.js"), []byte(`
mako.action("ask-c", async () => await mako.input("Prompt from C"));
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cA := dialDaemon(t, nodeA)
	cB := dialDaemon(t, nodeB)
	cC := dialDaemon(t, nodeC)

	aEvents := make(chan *protocol.ActionPromptEvent, 32)
	cTargetedEvents := make(chan *protocol.ActionPromptEvent, 32)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go func() {
		_ = cA.WatchActionPrompts(wctx, nil, func(ev *protocol.ActionPromptEvent) {
			aEvents <- ev
		})
	}()
	// Also open a direct targeted multi-hop WatchActionPrompts{NodeId: nodeCID} from nodeA!
	targetedErrCh := make(chan error, 1)
	go func() {
		werr := cA.WatchActionPrompts(wctx, &protocol.WatchActionPrompts{NodeId: nodeCID}, func(ev *protocol.ActionPromptEvent) {
			cTargetedEvents <- ev
		})
		if wctx.Err() == nil && werr != nil {
			targetedErrCh <- werr
		}
	}()
	time.Sleep(150 * time.Millisecond)

	type outcome struct {
		res *protocol.CustomActionResult
		err error
	}
	bDone := make(chan outcome, 1)
	go func() {
		res, err := cB.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "ask-b"})
		bDone <- outcome{res: res, err: err}
	}()
	cDone := make(chan outcome, 1)
	go func() {
		res, err := cC.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "ask-c"})
		cDone <- outcome{res: res, err: err}
	}()

	// nodeA must receive BOTH nodeB's prompt stamped with nodeBID and nodeC's
	// prompt stamped with nodeCID, without cross-stamping!
	var gotB, gotC *protocol.ActionPromptEvent
	for gotB == nil || gotC == nil {
		select {
		case ev := <-aEvents:
			if !ev.GetOpened() {
				continue
			}
			switch ev.GetPrompt().GetActionId() {
			case "ask-b":
				gotB = ev
			case "ask-c":
				gotC = ev
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for multi-hop prompts on nodeA (gotB=%v, gotC=%v)", gotB != nil, gotC != nil)
		}
	}
	if gotB.GetNodeId() != nodeBID {
		t.Fatalf("via-node prompt NodeId = %q, want %q", gotB.GetNodeId(), nodeBID)
	}
	if gotC.GetNodeId() != nodeCID {
		t.Fatalf("multi-hop prompt NodeId = %q, want %q", gotC.GetNodeId(), nodeCID)
	}

	// Targeted WatchActionPrompts{NodeId: nodeCID} must ONLY receive ask-c (never ask-b).
	var gotTargetedC *protocol.ActionPromptEvent
	for gotTargetedC == nil {
		select {
		case ev := <-cTargetedEvents:
			if !ev.GetOpened() {
				continue
			}
			if ev.GetPrompt().GetActionId() == "ask-b" {
				t.Fatalf("targeted WatchActionPrompts{NodeId: nodeC} leaked via-node B prompt: %+v", ev)
			}
			if ev.GetPrompt().GetActionId() == "ask-c" {
				gotTargetedC = ev
			}
		case werr := <-targetedErrCh:
			t.Fatalf("targeted multi-hop WatchActionPrompts failed: %v", werr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for targeted multi-hop prompt from nodeC")
		}
	}

	ansB, err := cA.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		NodeId:   gotB.GetNodeId(),
		PromptId: gotB.GetPromptId(),
		Value:    "answered-b-from-a",
	})
	if err != nil || !ansB.GetAccepted() {
		t.Fatalf("AnswerActionPrompt(nodeB) = (%+v, %v), want accepted=true", ansB, err)
	}

	ansC, err := cA.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		NodeId:   gotC.GetNodeId(),
		PromptId: gotC.GetPromptId(),
		Value:    "answered-from-hop-a",
	})
	if err != nil || !ansC.GetAccepted() {
		t.Fatalf("multi-hop AnswerActionPrompt = (%+v, %v), want accepted=true", ansC, err)
	}

	outB := <-bDone
	if outB.err != nil || outB.res.GetValueJson() != `"answered-b-from-a"` {
		t.Fatalf("nodeB RunCustomAction outcome = (%+v, %v)", outB.res, outB.err)
	}
	outC := <-cDone
	if outC.err != nil || outC.res.GetValueJson() != `"answered-from-hop-a"` {
		t.Fatalf("nodeC RunCustomAction outcome = (%+v, %v)", outC.res, outC.err)
	}
}

func TestDaemonCustomActionsSandboxFloorInheritanceAndRemoteRefusal(t *testing.T) {
	lead := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"lead": lead.agent()})
	t.Cleanup(d.closeCustomActions)

	actionsJS := `
mako.action("spawn-lead", async (ctx) => {
  return await mako.sessions.open("lead", { project: ctx.project, name: "child-lead" });
});
`
	if err := os.WriteFile(filepath.Join(d.customActionsDir(), "actions.js"), []byte(actionsJS), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Sessionless custom action has no sandbox floor, so spawning an endpoint ACP child succeeds.
	okEnv := streamRPC(t, d, false, protocol.TypeRunCustomAction, &protocol.RunCustomAction{
		ActionId: "spawn-lead",
		Project:  project,
	})
	if okEnv.Type() != protocol.TypeCustomActionResult {
		t.Fatalf("sessionless RunCustomAction(spawn-lead) = %s: %v", okEnv.Type(), okEnv.GetError())
	}

	// Open a parent session and mark it sandboxed.
	parent, err := d.openSession(ctx, &protocol.OpenSession{Agent: "lead", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	sandboxSession(d, parent.ID())

	// 1. Local custom action invoked in the context of the sandboxed parent
	// inherits parent's SandboxOrigin & SandboxFloor, so spawning an unconfined
	// endpoint-only ACP child is refused with errSandboxEndpoint!
	localBoxEnv := streamRPC(t, d, false, protocol.TypeRunCustomAction, &protocol.RunCustomAction{
		ActionId:  "spawn-lead",
		SessionId: parent.ID(),
		Project:   project,
	})
	if localBoxEnv.Type() != protocol.TypeError || !strings.Contains(localBoxEnv.GetError().GetMessage(), errSandboxEndpoint.Error()) {
		t.Fatalf("expected sandboxed parent floor to refuse unconfined child with errSandboxEndpoint, got %s: %v", localBoxEnv.Type(), localBoxEnv.GetError())
	}

	// 2. Remote RunCustomAction invoked in the context of the sandboxed parent
	// is refused by refuseRemoteFromSandbox before touching any peer!
	remoteBoxEnv := streamRPC(t, d, false, protocol.TypeRunCustomAction, &protocol.RunCustomAction{
		NodeId:    "remote-peer-node",
		ActionId:  "spawn-lead",
		SessionId: parent.ID(),
		Project:   project,
	})
	if remoteBoxEnv.Type() != protocol.TypeError || !strings.Contains(remoteBoxEnv.GetError().GetMessage(), errSandboxRemote.Error()) {
		t.Fatalf("expected remote RunCustomAction from sandboxed session to fail with errSandboxRemote, got %s: %v", remoteBoxEnv.Type(), remoteBoxEnv.GetError())
	}
}
