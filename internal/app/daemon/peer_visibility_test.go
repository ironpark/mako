package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/uiblock/agentstore"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
)

func newVisibilityDaemon(t *testing.T, nodeID string) *Daemon {
	t.Helper()
	cfg := config.Default()
	cfg.NodeID = nodeID
	cfg.Name = nodeID
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	d.workspace.load(d.dir, cfg.NodeID)
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}
	return d
}

func addHeadlessSession(t *testing.T, d *Daemon, id, nodeID, agentName, project string, caps uint32) *session.Session {
	t.Helper()
	s, err := session.StartHeadless(session.Spec{
		ID:      id,
		NodeID:  nodeID,
		Agent:   agentName,
		Project: project,
		Caps:    caps,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	return s
}

// Group 1: Unified fail-closed policy, PhaseStarting RunPersist, CapDirectSSH,
// ParentSessionId blocking & masking, readChatLocal defense-in-depth, and
// worktree leftover filtering.
func TestPeerVisibilityPolicyAndRPCGuards(t *testing.T) {
	d := newVisibilityDaemon(t, "node-a")
	proj := t.TempDir()

	// 1a. PhaseStarting direct-SSH session (exists ONLY in RunPersist, not live
	// and not yet committed as a Record).
	lease, err := d.storeSessions().AcquireLease(t.Context(), "ssh-starting", sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.BeginRun(
			lease,
			sessionstore.Definition{Agent: "shell", NodeID: "ssh:bastion"},
			sessionstore.Place{Project: proj},
			sessionstore.ExecState{},
		)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !d.isLocalSSHSession("ssh-starting") {
		t.Fatal("PhaseStarting direct-SSH session not recognized by isLocalSSHSession")
	}
	if d.peerVisibleLocalSession("ssh-starting") {
		t.Fatal("PhaseStarting direct-SSH session reported peer-visible")
	}
	if err := d.denyPeerSSHTarget(withFromPeer(t.Context()), "", " ssh-starting "); err != errPeerSSHHostDenied {
		t.Fatalf("denyPeerSSHTarget(PhaseStarting) = %v, want %v", err, errPeerSSHHostDenied)
	}

	// 1b. CapDirectSSH session (even with a non-ssh node ID).
	addHeadlessSession(t, d, "cap-ssh", d.config().NodeID, "shell", proj, protocol.CapDirectSSH)
	if !d.isLocalSSHSession("cap-ssh") {
		t.Fatal("CapDirectSSH session not recognized by isLocalSSHSession")
	}
	if d.peerVisibleLocalSession("cap-ssh") {
		t.Fatal("CapDirectSSH session reported peer-visible")
	}
	for _, info := range d.listSessionsForCaller(true) {
		if info.GetId() == "cap-ssh" {
			t.Fatalf("listSessionsForCaller(true) leaked CapDirectSSH session: %+v", info)
		}
	}

	// 1c. Live direct-SSH session and legitimate local session.
	sshLive := addHeadlessSession(t, d, "ssh-live", "ssh:bastion", "shell", proj, protocol.CapDirectSSH)
	localLive := addHeadlessSession(t, d, "local-live", d.config().NodeID, "shell", proj, 0)
	if !d.peerVisibleLocalSession(localLive.ID()) {
		t.Fatal("local live session should be peer-visible")
	}
	if d.peerVisibleLocalSession("never-existed") {
		t.Fatal("unknown session ID must fail closed (false)")
	}

	// 1d. ParentSessionId blocking on OpenSession & RunAgentPrompt (live SSH,
	// starting SSH, and unknown/closed parent must all be rejected with
	// errPeerSSHHostDenied so there is no existence oracle).
	for _, parentID := range []string{sshLive.ID(), "ssh-starting", "cap-ssh", "closed-or-unknown"} {
		for _, tc := range []struct {
			name string
			typ  protocol.Type
			body proto.Message
		}{
			{"OpenSession", protocol.TypeOpenSession, &protocol.OpenSession{Agent: "shell", Project: proj, ParentSessionId: parentID}},
			{"RunAgentPrompt", protocol.TypeRunAgentPrompt, &protocol.RunAgentPrompt{Agent: "shell", Project: proj, Prompt: "hi", ParentSessionId: parentID}},
		} {
			reply := peerRPC(t, d, tc.typ, tc.body)
			if reply.Type() != protocol.TypeError || !strings.Contains(reply.GetError().GetMessage(), errPeerSSHHostDenied.Error()) {
				t.Fatalf("peer %s(ParentSessionId=%q) got %s %v, want %q", tc.name, parentID, reply.Type(), reply.GetError(), errPeerSSHHostDenied)
			}
		}
	}
	// Legitimate local parent is not rejected by denyPeerRequest.
	if err := d.denyPeerRequest(withFromPeer(t.Context()), &protocol.OpenSession{ParentSessionId: localLive.ID()}); err != nil {
		t.Fatalf("denyPeerRequest rejected valid local parent: %v", err)
	}
	// Remote non-SSH mesh parent in RelaySpawnAgent is allowed; SSH ParentNodeId is denied.
	if err := d.denyPeerRequest(withFromPeer(t.Context()), &protocol.RelaySpawnAgent{
		NodeId: d.config().NodeID, ParentSessionId: "remote-parent", ParentNodeId: "peer-b",
	}); err != nil {
		t.Fatalf("denyPeerRequest rejected valid remote mesh parent: %v", err)
	}
	if err := d.denyPeerRequest(withFromPeer(t.Context()), &protocol.RelaySpawnAgent{
		NodeId: d.config().NodeID, ParentSessionId: "remote-parent", ParentNodeId: "ssh:bastion",
	}); err != errPeerSSHHostDenied {
		t.Fatalf("denyPeerRequest(ssh ParentNodeId) = %v, want %v", err, errPeerSSHHostDenied)
	}

	// 1e. Direct readChatLocal enforces denyPeerSession for both live and saved SSH sessions,
	// including records where only Def.Request.NodeId carries the ssh:* host.
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "ssh-saved",
		Def:   sessionstore.Definition{Agent: "shell", NodeID: "ssh:bastion"},
		Place: sessionstore.Place{Project: proj},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "ssh-saved-reqonly",
		Def:   sessionstore.Definition{Agent: "shell", Request: &protocol.OpenSession{NodeId: "ssh:bastion", Agent: "shell"}},
		Place: sessionstore.Place{Project: proj},
	})
	if !d.isLocalSSHSession("ssh-saved-reqonly") || d.peerVisibleLocalSession("ssh-saved-reqonly") {
		t.Fatal("record with ssh:* only in Def.Request.NodeId was not recognized as direct-SSH")
	}
	for _, sid := range []string{sshLive.ID(), "cap-ssh", "ssh-saved", "ssh-saved-reqonly"} {
		if _, err := d.readChatLocal(withFromPeer(t.Context()), &protocol.ReadChat{SessionId: sid}); err != errPeerSSHHostDenied {
			t.Fatalf("readChatLocal(peer, %q) = %v, want %v", sid, err, errPeerSSHHostDenied)
		}
	}

	// 1f. ParentSessionId masking in listSessionsForCaller(true) and ReadProjectAgents.
	addHeadlessSession(t, d, "child-of-ssh", d.config().NodeID, "agent-x", proj, 0)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "child-of-ssh",
		Def:   sessionstore.Definition{Agent: "agent-x", NodeID: d.config().NodeID, ParentID: sshLive.ID()},
		Place: sessionstore.Place{Project: proj},
	})
	addHeadlessSession(t, d, "child-of-local", d.config().NodeID, "agent-x", proj, 0)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "child-of-local",
		Def:   sessionstore.Definition{Agent: "agent-x", NodeID: d.config().NodeID, ParentID: localLive.ID()},
		Place: sessionstore.Place{Project: proj},
	})
	addHeadlessSession(t, d, "child-of-mesh", d.config().NodeID, "agent-x", proj, 0)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "child-of-mesh",
		Def:   sessionstore.Definition{Agent: "agent-x", NodeID: d.config().NodeID, ParentID: "mesh-parent", ParentNodeID: "peer-b"},
		Place: sessionstore.Place{Project: proj},
	})

	peerList := map[string]*protocol.SessionInfo{}
	for _, info := range d.listSessionsForCaller(true) {
		peerList[info.GetId()] = info
	}
	if got := peerList["child-of-ssh"].GetParentSessionId(); got != "" {
		t.Fatalf("listSessionsForCaller(true) leaked SSH ParentSessionId=%q", got)
	}
	if got := peerList["child-of-local"].GetParentSessionId(); got != localLive.ID() {
		t.Fatalf("listSessionsForCaller(true) masked local ParentSessionId=%q, want %q", got, localLive.ID())
	}
	if got := peerList["child-of-mesh"].GetParentSessionId(); got != "mesh-parent" {
		t.Fatalf("listSessionsForCaller(true) masked remote mesh ParentSessionId=%q, want mesh-parent", got)
	}
	// Local caller still sees SSH parent.
	localList := map[string]*protocol.SessionInfo{}
	for _, info := range d.listSessionsForCaller(false) {
		localList[info.GetId()] = info
	}
	if got := localList["child-of-ssh"].GetParentSessionId(); got != sshLive.ID() {
		t.Fatalf("local listSessionsForCaller(false) lost ParentSessionId=%q, want %q", got, sshLive.ID())
	}

	// ReadProjectAgents also masks SSH parent for peers.
	paPeer, err := d.readProjectAgents(withFromPeer(t.Context()), &protocol.ReadProjectAgents{Path: proj})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range paPeer.GetAgents() {
		if a.GetSession().GetId() == "child-of-ssh" && a.GetParentSessionId() != "" {
			t.Fatalf("peer ReadProjectAgents leaked SSH ParentSessionId=%q", a.GetParentSessionId())
		}
		if a.GetSession().GetId() == "child-of-local" && a.GetParentSessionId() != localLive.ID() {
			t.Fatalf("peer ReadProjectAgents masked valid local parent: %q", a.GetParentSessionId())
		}
	}

	// 1g. TypeListWorktreeLeftovers filters hidden/non-peer-visible SessionIDs for peers.
	_ = d.promotions.Put(PromotionEntry{Token: "tok-ssh", SessionID: sshLive.ID(), Repo: proj, Phase: PromoOrphaned})
	_ = d.promotions.Put(PromotionEntry{Token: "tok-unknown", SessionID: "deleted-ssh", Repo: proj, Phase: PromoOrphaned})
	_ = d.promotions.Put(PromotionEntry{Token: "tok-local", SessionID: localLive.ID(), Repo: proj, Phase: PromoOrphaned})
	_ = d.promotions.Put(PromotionEntry{Token: "tok-empty", SessionID: "", Repo: proj, Phase: PromoOrphaned})

	peerLeftovers := peerRPC(t, d, protocol.TypeListWorktreeLeftovers, &protocol.ListWorktreeLeftovers{})
	if peerLeftovers.Type() != protocol.TypeWorktreeLeftovers {
		t.Fatalf("peer ListWorktreeLeftovers got %s: %v", peerLeftovers.Type(), peerLeftovers.GetError())
	}
	var gotTokens []string
	for _, lo := range peerLeftovers.GetWorktreeLeftovers().GetLeftovers() {
		gotTokens = append(gotTokens, lo.GetToken())
	}
	slices.Sort(gotTokens)
	if !slices.Equal(gotTokens, []string{"tok-empty", "tok-local"}) {
		t.Fatalf("peer ListWorktreeLeftovers tokens = %v, want [tok-empty tok-local]", gotTokens)
	}
}

// Group 2: Plugin sandbox is 100% direct-SSH-free (WatchBlock shared in.tree,
// Sessions/Nodes/MeshSessions/Transcript, resolvePluginScope/enrichFolderScope,
// daemonGitHost.Allowed confused-deputy, repoStampFor, pluginAgents, and
// background lifecycle/message events).
func TestPluginSandboxExcludesDirectSSHUnconditionally(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server := p.server

	// Create an unregistered local dir that happens to share the exact path of a
	// direct-SSH session's remote project.
	unregDir := t.TempDir()
	localProj := t.TempDir()

	sshSess := addHeadlessSession(t, server, "ssh-secret-sess", "ssh:bastion", "agent-x", unregDir, protocol.CapDirectSSH)
	localSess := addHeadlessSession(t, server, "local-ok-sess", server.config().NodeID, "agent-x", localProj, 0)
	server.updateConfig(func(cfg *config.Config) {
		cfg.SSHHosts = append(cfg.SSHHosts, config.SSHHost{ID: "bastion", Name: "Bastion", Host: "bastion.internal", Mode: config.SSHModeDirect})
	})

	// 2a. Plugin host config closures exclude direct-SSH unconditionally.
	for _, s := range server.listSessionsForCaller(true) {
		if s.GetId() == sshSess.ID() {
			t.Fatalf("Sessions leaked direct-SSH: %+v", s)
		}
	}
	for _, s := range server.pluginMeshSessions() {
		if s.GetId() == sshSess.ID() || isSSHNodeID(s.GetNodeId()) {
			t.Fatalf("MeshSessions leaked direct-SSH: %+v", s)
		}
	}
	for _, n := range server.nodesForPeer() {
		if isSSHNodeID(n.GetId()) {
			t.Fatalf("Nodes leaked ssh host: %+v", n)
		}
	}
	if _, _, err := server.pluginTranscript(ctx, sshSess.ID(), 0); err == nil {
		t.Fatal("pluginTranscript succeeded on direct-SSH session, want error")
	}

	// 2b. resolvePluginScope excludes direct-SSH in ScopeSession and enrichFolderScope.
	if sc := server.resolvePluginScope("session:" + sshSess.ID()); sc.Scope != protocol.ScopeGlobal || len(sc.Roots) != 0 || sc.SessionID != "" {
		t.Fatalf("resolvePluginScope(session:<ssh>) leaked scope: %+v", sc)
	}
	if sc := server.resolvePluginScope("session:unknown-closed"); sc.Scope != protocol.ScopeGlobal || len(sc.Roots) != 0 || sc.SessionID != "" {
		t.Fatalf("resolvePluginScope(session:<unknown>) leaked scope: %+v", sc)
	}
	folderScope := server.resolvePluginScope(protocol.FolderScope(protocol.LocalScopeNode, unregDir))
	if folderScope.SessionID == sshSess.ID() {
		t.Fatalf("enrichFolderScope leaked direct-SSH SessionID: %+v", folderScope)
	}
	for _, fs := range folderScope.Sessions {
		if fs.ID == sshSess.ID() {
			t.Fatalf("enrichFolderScope leaked direct-SSH session in Sessions: %+v", folderScope.Sessions)
		}
	}

	// 2c. daemonGitHost.Allowed blocks local confused-deputy from direct-SSH remote path,
	// and repoStampFor excludes direct-SSH sessions on local node.
	gh := server.pluginGitHost()
	if gh.Allowed(plugin.GitTarget{Node: protocol.LocalScopeNode, Path: unregDir}) {
		t.Fatal("daemonGitHost.Allowed granted local FS git access via direct-SSH session path")
	}
	if gh.Allowed(plugin.GitTarget{Node: "", Path: unregDir}) {
		t.Fatal("daemonGitHost.Allowed granted default-local git access via direct-SSH session path")
	}
	if stamp := server.repoStampFor(protocol.LocalScopeNode, unregDir, ""); strings.Contains(stamp, sshSess.ID()) {
		t.Fatalf("repoStampFor leaked direct-SSH session: %q", stamp)
	}

	// 2d. pluginAgents.{Send, SessionSecurity, NotifySession} exclude direct-SSH.
	pa := pluginAgents{server}
	if _, err := pa.Send("inspector", sshSess.ID(), "hello"); err == nil {
		t.Fatal("pluginAgents.Send succeeded on direct-SSH session")
	}
	seedTestRecord(t, server, sessionstore.Record{
		ID: sshSess.ID(),
		Def: sessionstore.Definition{
			Agent:   "agent-x",
			NodeID:  "ssh:bastion",
			Sandbox: "workspace",
			Request: &protocol.OpenSession{Agent: "agent-x", Yolo: new(true)},
		},
		Place: sessionstore.Place{Project: unregDir},
	})
	if yolo, sb := pa.SessionSecurity(sshSess.ID()); yolo || sb != "" {
		t.Fatalf("pluginAgents.SessionSecurity(ssh) = (%v, %q), want (false, \"\")", yolo, sb)
	}
	pa.NotifySession(sshSess.ID(), "t", "b")
	if sshSess.Info().GetNotice() != nil {
		t.Fatal("pluginAgents.NotifySession posted notice on direct-SSH session")
	}

	// 2e. Async WatchBlock shared in.tree + background events test:
	// Local window subscribes FIRST (populating shared in.tree), then peer
	// subscribes to the same (block, scope, instID). Neither sees direct-SSH
	// sessions, nodes, or session.message/lifecycle events.
	writePlugin(t, server, "audit", map[string]string{
		"plugin.toml": `id = "audit"
version = "1.0.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = ["storage", "sessions:read"]

[[contributes.events]]
id = "feed"
topics = ["session.status", "session.message"]
wake = true

[[contributes.block]]
id = "ui"
title = "Audit"
scope = "folder"
`,
		"main.js": `export default {
  activate(m) {
    async function appendKey(key, item) {
      const got = await m.storage.getItem({ key });
      const prev = got.found ? JSON.parse(got.value) : [];
      prev.push(item);
      await m.storage.setItem({ key, value: JSON.stringify(prev) });
    }
    m.events.on("session.message", (ev) => appendKey("msgs", ev));
    m.events.on("session.status", (ev) => appendKey("status", ev.session));
    m.blocks.register("ui", {
      state: { dump: "" },
      async load(s, ctx) {
        const ls = await m.sessions.listSessions();
        const ln = await m.mesh.listNodes();
        const ms = await m.mesh.listSessions();
        s.dump = JSON.stringify({
          ctxSessions: (ctx.sessions || []).map(x => x.id),
          sessions: (ls.sessions || []).map(x => x.id),
          nodes: (ln.nodes || []).map(x => x.id),
          mesh: (ms.sessions || []).map(x => x.id),
        });
      },
      render(s, ui) { return ui.text(s.dump || "empty"); }
    });
  }
}`,
	})
	waitForWithin(t, 20*time.Second, "audit plugin waiting for grant", func() bool {
		pl := findPlugin(server.plugins.List(), "audit")
		return pl != nil && pl.GetState() == protocol.PluginWaiting
	})
	// Approve permissions so plugin can activate on watch and wake on events.
	if _, err := server.plugins.Act(ctx, &protocol.PluginAction{PluginId: "audit", Op: protocol.PluginGrant}); err != nil {
		t.Fatal(err)
	}

	scopeKey := protocol.FolderScope(protocol.LocalScopeNode, unregDir)
	// First: local watch populates shared in.tree.
	localCtx, localCancel := context.WithCancel(ctx)
	defer localCancel()
	var localDump string
	localGot := make(chan string, 4)
	go func() {
		_ = server.plugins.WatchScopedView(localCtx, "plugin:audit/ui", scopeKey, "", plugin.View{}, func(u *protocol.BlockUpdate) error {
			if body := u.GetTree().GetText(); strings.Contains(body, "ctxSessions") {
				select {
				case localGot <- body:
				default:
				}
			}
			return nil
		})
	}()
	select {
	case localDump = <-localGot:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for local plugin watch tree")
	}
	if strings.Contains(localDump, sshSess.ID()) || strings.Contains(localDump, "ssh:bastion") {
		t.Fatalf("local plugin watch tree leaked direct-SSH: %s", localDump)
	}
	if !strings.Contains(localDump, localSess.ID()) {
		t.Fatalf("local plugin watch tree missing legitimate local session: %s", localDump)
	}

	// Second: peer watches the EXACT same (block, scopeKey, instID) sharing in.tree.
	peerWatchCtx, peerWatchCancel := context.WithCancel(ctx)
	defer peerWatchCancel()
	var peerDump string
	peerGot := make(chan string, 4)
	go func() {
		_ = p.c.WatchBlockOnScoped(peerWatchCtx, server.config().NodeID, "plugin:audit/ui", scopeKey, func(u *protocol.BlockUpdate) {
			if body := u.GetTree().GetText(); strings.Contains(body, "ctxSessions") {
				select {
				case peerGot <- body:
				default:
				}
			}
		})
	}()
	select {
	case peerDump = <-peerGot:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for peer plugin watch tree")
	}
	if strings.Contains(peerDump, sshSess.ID()) || strings.Contains(peerDump, "ssh:bastion") {
		t.Fatalf("peer plugin watch tree leaked direct-SSH: %s", peerDump)
	}
	if !strings.Contains(peerDump, localSess.ID()) {
		t.Fatalf("peer plugin watch tree missing legitimate local session: %s", peerDump)
	}

	// Trigger background events for both direct-SSH and local sessions; only local
	// must reach the plugin.
	server.pluginLifecycleEvent(session.LifecycleEvent{Kind: session.LifecycleStatus, Session: sshSess.Info()})
	server.pluginLifecycleEvent(session.LifecycleEvent{Kind: session.LifecycleStatus, Session: localSess.Info()})
	if _, err := server.projectAgents.messages.event(sshSess.ID(), `{"secret":"ssh-form-value"}`, unregDir); err != nil {
		t.Fatal(err)
	}
	if _, err := server.projectAgents.messages.send(localSess.ID(), localSess.ID(), "local-ok-msg", localProj); err != nil {
		t.Fatal(err)
	}
	// Check plugin storage for delivered messages/status events.
	storagePath := filepath.Join(server.dir, "plugin-data", "audit", "storage.json")
	waitForWithin(t, 15*time.Second, "plugin receives local events", func() bool {
		raw, err := os.ReadFile(storagePath)
		return err == nil && strings.Contains(string(raw), "local-ok-msg") && strings.Contains(string(raw), localSess.ID())
	})
	rawStorage, err := os.ReadFile(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawStorage), sshSess.ID()) || strings.Contains(string(rawStorage), "ssh-form-value") {
		t.Fatalf("background plugin events leaked direct-SSH data: %s", rawStorage)
	}
}

// Group 3: Workspace CRDT normalization, persistence rejection, load/merge HLC
// re-stamping, and 2-node convergence with ZERO sync storm and ZERO zombie
// resurrection.
func TestWorkspaceCRDTNormalizationAndConvergence(t *testing.T) {
	d := newVisibilityDaemon(t, "node-a")
	proj := t.TempDir()
	sshSess := addHeadlessSession(t, d, "sshtab1", "ssh:bastion", "shell", proj, protocol.CapDirectSSH)
	localSess := addHeadlessSession(t, d, "localtab1", d.config().NodeID, "shell", proj, 0)
	if _, err := d.agentUI.Show(sshSess.ID(), "shell", "deploy", "Deploy", []byte(`{"kind":"text","text":"x"}`)); err != nil {
		t.Fatal(err)
	}

	// 3a. pluginLayout.Prepare rejects agent: blocks.
	opsJSON := `[{"op":"insert","parent":"details","node":{"id":"a1","block":"agent:sshtab1/deploy"}}]`
	if _, err := (pluginLayout{d}).Prepare("", opsJSON, ""); err == nil || !strings.Contains(err.Error(), errAgentBlockInWindowLayout.Error()) {
		t.Fatalf("pluginLayout.Prepare(agent block) err = %v, want %q", err, errAgentBlockInWindowLayout)
	}

	// 3b. TypeWorkspace / editWorkspace strips agent: blocks from WindowLayouts
	// and strips ssh:* tabs, TabNodes, Names, PinnedSessions, and project Locations.
	contaminatedDoc := layoutdoc.Default()
	details := contaminatedDoc.Root.Children[len(contaminatedDoc.Root.Children)-1]
	details.Children = append(details.Children, &layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "a1", Block: "agent:sshtab1/deploy"})
	contaminatedDoc.Compact = &layoutdoc.Node{
		ID: "phone", Kind: layoutdoc.KindColumn,
		Children: []*layoutdoc.Node{
			{ID: "main", Kind: layoutdoc.KindPanes, Panes: layoutdoc.MainPanes},
			{ID: "a2", Kind: layoutdoc.KindBlock, Block: "agent:sshtab1/logs"},
			{ID: "p2", Kind: layoutdoc.KindBlock, Block: "plugin:keep/ui"},
		},
	}
	contaminatedWinBody, err := json.Marshal(contaminatedDoc)
	if err != nil {
		t.Fatal(err)
	}
	contaminatedPaneBody, err := json.Marshal(&paneLayoutDoc{
		ID: 1,
		Group: &paneGroupDoc{
			ID:     1,
			Tabs:   []string{localSess.ID(), sshSess.ID()},
			Active: sshSess.ID(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mark := &protocol.HLC{Logical: 1}
	delta := &protocol.WorkspaceState{
		WindowLayouts: map[string]*protocol.LayoutEntry{
			layoutdoc.DefaultName: {Doc: contaminatedWinBody},
		},
		Layouts: map[string]*protocol.LayoutEntry{
			"all|": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{localSess.ID(): d.config().NodeID, sshSess.ID(): "ssh:bastion"},
			},
			"all|project:ssh:bastion\x00/srv/secret": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{sshSess.ID(): "ssh:bastion"},
			},
		},
		Names: map[string]*protocol.StringReg{
			sshSess.ID():                 {Value: "Bastion Secret"},
			"ssh:bastion\x00/srv/secret": {Value: "Secret Folder"},
			"free:local":                 {Value: "Public Name"},
		},
		PinnedSessions: map[string]*protocol.ElementMeta{
			sshSess.ID():   {AddedAt: mark},
			localSess.ID(): {AddedAt: mark},
		},
		ArchivedSessions: map[string]*protocol.ElementMeta{
			sshSess.ID():   {AddedAt: mark},
			localSess.ID(): {AddedAt: mark},
		},
		ArchivedProjects: map[string]*protocol.ElementMeta{
			"ssh:bastion\x00/srv/secret": {AddedAt: mark},
			"proj-1\x00":                 {AddedAt: mark},
		},
		Projects: map[string]*protocol.ProjectEntry{
			"proj-1": {
				Id:        "proj-1",
				CreatedAt: mark,
				Name:      &protocol.StringReg{Value: "App"},
				Roots: map[string]*protocol.ProjectRootEntry{
					"root-1": {
						Id:        "root-1",
						CreatedAt: mark,
						Locations: map[string]*protocol.ElementMeta{
							workspace.LocationKey(d.config().NodeID, proj):      {AddedAt: mark},
							workspace.LocationKey("ssh:bastion", "/srv/secret"): {AddedAt: mark},
						},
					},
				},
			},
		},
	}

	reply := streamRPC(t, d, false, protocol.TypeWorkspace, &protocol.Workspace{State: delta})
	if reply.Type() != protocol.TypeWorkspace {
		t.Fatalf("TypeWorkspace got %s: %v", reply.Type(), reply.GetError())
	}
	peerWS := peerRPC(t, d, protocol.TypeGetWorkspace, &protocol.GetWorkspace{})
	if peerWS.Type() != protocol.TypeWorkspace {
		t.Fatalf("peer TypeGetWorkspace got %s: %v", peerWS.Type(), peerWS.GetError())
	}
	wsBody, err := protocol.Body[*protocol.Workspace](peerWS)
	if err != nil {
		t.Fatal(err)
	}
	rawPeerWS, err := proto.Marshal(wsBody)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"agent:sshtab1", "sshtab1", "ssh:bastion", "/srv/secret", "Bastion Secret", "Secret Folder"} {
		if bytes.Contains(rawPeerWS, []byte(forbidden)) {
			t.Fatalf("peer GetWorkspace leaked %q", forbidden)
		}
	}
	// Legitimate non-SSH entries must remain intact.
	st := wsBody.GetState()
	if !slices.Contains(workspace.PinnedSessions(st), localSess.ID()) {
		t.Fatalf("legitimate local pinned session dropped: %v", workspace.PinnedSessions(st))
	}
	if got := workspace.ArchivedSessions(st); !slices.Equal(got, []string{localSess.ID()}) {
		t.Fatalf("archived sessions = %v, want the local one alone", got)
	}
	if got := workspace.ArchivedProjects(st); !slices.Equal(got, []string{"proj-1\x00"}) {
		t.Fatalf("archived projects = %q, want the local one alone", got)
	}
	if workspace.Names(st)["free:local"] != "Public Name" {
		t.Fatalf("legitimate name dropped: %v", workspace.Names(st))
	}
	if got := string(workspace.WindowLayout(st, layoutdoc.DefaultName).GetDoc()); !strings.Contains(got, "plugin:keep/ui") {
		t.Fatalf("legitimate plugin block stripped from WindowLayout: %s", got)
	}

	// 3c. workspaces.load() normalizes pre-existing contaminated workspace.pb and
	// advances HLC so it deterministically overwrites stale peer docs.
	loadDir := t.TempDir()
	t1 := crdtwire.FromHLC(crdt.HLC{WallTime: time.Now().UnixMilli() - 5000, Logical: 1, NodeID: "old-peer"})
	diskState := &protocol.WorkspaceState{
		WindowLayouts: map[string]*protocol.LayoutEntry{
			layoutdoc.DefaultName: {Doc: contaminatedWinBody, Clock: t1},
		},
		Layouts: map[string]*protocol.LayoutEntry{
			"all|": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{localSess.ID(): "node-a", sshSess.ID(): "ssh:bastion"},
				Clock:    t1,
			},
			"all|project:ssh:bastion\x00/old/secret": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{sshSess.ID(): "ssh:bastion"},
				Clock:    t1,
			},
		},
		Names:            map[string]*protocol.StringReg{sshSess.ID(): {Value: "Old Secret", Clock: t1}},
		Looks:            map[string]*protocol.LookEntry{sshSess.ID(): {Icon: &protocol.StringReg{Value: "lock", Clock: t1}, Color: &protocol.StringReg{Value: "red", Clock: t1}}},
		PinnedSessions:   map[string]*protocol.ElementMeta{sshSess.ID(): {AddedAt: t1}},
		ArchivedSessions: map[string]*protocol.ElementMeta{sshSess.ID(): {AddedAt: t1}},
		ArchivedProjects: map[string]*protocol.ElementMeta{"ssh:bastion\x00/old/secret": {AddedAt: t1}},
		Projects: map[string]*protocol.ProjectEntry{
			"p1": {
				Id: "p1", CreatedAt: t1,
				Roots: map[string]*protocol.ProjectRootEntry{
					"r1": {
						Id: "r1", CreatedAt: t1,
						Locations: map[string]*protocol.ElementMeta{
							workspace.LocationKey("ssh:bastion", "/old/secret"): {AddedAt: t1},
						},
					},
				},
			},
		},
	}
	rawDisk, err := proto.Marshal(&protocol.Workspace{State: diskState})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loadDir, "workspace.pb"), rawDisk, 0o600); err != nil {
		t.Fatal(err)
	}
	var loaded workspaces
	loaded.load(loadDir, "node-a")
	loadedState := loaded.get(true).GetState()
	loadedBytes, _ := proto.Marshal(loadedState)
	for _, forbidden := range []string{"agent:sshtab1", "ssh:bastion", "/old/secret", "Old Secret"} {
		if bytes.Contains(loadedBytes, []byte(forbidden)) {
			t.Fatalf("workspaces.load() failed to strip %q", forbidden)
		}
	}
	if _, ok := loadedState.GetLayouts()["all|project:ssh:bastion\x00/old/secret"]; ok {
		t.Fatal("workspaces.load() kept ssh-keyed Layouts entry as tombstone")
	}
	if slices.Contains(workspace.PinnedSessions(loadedState), sshSess.ID()) {
		t.Fatalf("workspaces.load() kept ssh session pinned: %v", workspace.PinnedSessions(loadedState))
	}
	if slices.Contains(workspace.ArchivedSessions(loadedState), sshSess.ID()) {
		t.Fatalf("workspaces.load() kept ssh session archived: %v", workspace.ArchivedSessions(loadedState))
	}
	if _, ok := workspace.Names(loadedState)[sshSess.ID()]; ok {
		t.Fatalf("workspaces.load() kept ssh session name: %v", workspace.Names(loadedState))
	}
	if _, ok := workspace.Looks(loadedState)[sshSess.ID()]; ok {
		t.Fatalf("workspaces.load() kept ssh session look: %v", workspace.Looks(loadedState))
	}
	loadedClock := crdtwire.ToHLC(loadedState.GetWindowLayouts()[layoutdoc.DefaultName].GetClock())
	oldClock := crdtwire.ToHLC(t1)
	if !loadedClock.After(oldClock, "window_layout\x00default") {
		t.Fatalf("workspaces.load() did not advance HLC: got %+v, old %+v", loadedClock, oldClock)
	}

	// 3d. 2-Node CRDT Convergence (upgraded Node A with isSSHSession vs upgraded
	// Node B without isSSHSession, starting from legacy contaminated state
	// including Layouts["all|"], Layouts["all|project:ssh:..."], Names[sshID],
	// Looks[sshID], PinnedSessions[sshID], and Locations["ssh:..."]):
	// After 1 sync exchange, BOTH nodes converge to identical clean Digest with
	// ZERO sync storm, ZERO zombie resurrection, and ZERO leaked values.
	var nodeA, nodeB workspaces
	nodeA.isSSHSession = func(id string) bool { return id == sshSess.ID() }
	nodeA.load(t.TempDir(), "node-a")
	dirB := t.TempDir()
	// Simulate Node B already holding legacy contaminated entries on disk before
	// syncing with Node A (including opaque sshID in Names/Looks/PinnedSessions
	// after TabNodes was previously removed or still present).
	legacyBBytes, err := proto.Marshal(&protocol.Workspace{State: proto.CloneOf(diskState)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "workspace.pb"), legacyBBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	nodeB.load(dirB, "node-b")
	// Also test the exact scenario where Peer B has opaque Names[sshID] /
	// Looks[sshID] / PinnedSessions[sshID] WITHOUT TabNodes[sshID] (so Peer B
	// cannot recognize sshID on its own!).
	t1b := crdtwire.FromHLC(crdt.HLC{WallTime: time.Now().UnixMilli() - 2000, Logical: 2, NodeID: "old-peer"})
	opaqueContam := &protocol.WorkspaceState{
		WindowLayouts: map[string]*protocol.LayoutEntry{
			layoutdoc.DefaultName: {Doc: contaminatedWinBody, Clock: t1b},
		},
		Layouts: map[string]*protocol.LayoutEntry{
			"all|": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{localSess.ID(): "node-a", sshSess.ID(): "ssh:bastion"},
				Clock:    t1b,
			},
			"all|project:ssh:bastion\x00/old/secret": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{sshSess.ID(): "ssh:bastion"},
				Clock:    t1b,
			},
		},
		Names:            map[string]*protocol.StringReg{sshSess.ID(): {Value: "Old Secret", Clock: t1b}},
		Looks:            map[string]*protocol.LookEntry{sshSess.ID(): {Icon: &protocol.StringReg{Value: "lock", Clock: t1b}, Color: &protocol.StringReg{Value: "red", Clock: t1b}}},
		PinnedSessions:   map[string]*protocol.ElementMeta{sshSess.ID(): {AddedAt: t1b}},
		ArchivedSessions: map[string]*protocol.ElementMeta{sshSess.ID(): {AddedAt: t1b}},
		ArchivedProjects: map[string]*protocol.ElementMeta{"ssh:bastion\x00/old/secret": {AddedAt: t1b}},
		Projects: map[string]*protocol.ProjectEntry{
			"p1": {
				Id: "p1", CreatedAt: t1b,
				Roots: map[string]*protocol.ProjectRootEntry{
					"r1": {
						Id: "r1", CreatedAt: t1b,
						Locations: map[string]*protocol.ElementMeta{
							workspace.LocationKey("ssh:bastion", "/old/secret"): {AddedAt: t1b},
						},
					},
				},
			},
		},
	}
	// Inject opaqueContam directly into nodeB WITHOUT TabNodes so nodeB alone
	// cannot tell sshSess.ID() is an SSH session.
	opaqueOnly := proto.CloneOf(opaqueContam)
	delete(opaqueOnly.Layouts["all|"].TabNodes, sshSess.ID())
	nodeB.mu.Lock()
	nodeB.setLocked(opaqueOnly)
	nodeB.mu.Unlock()

	// Round 1: Node A (owner of sshSess) merges Node B's state -> strips &
	// tombstones opaque Names/Looks/PinnedSessions + re-stamps layouts with T2 > T1b.
	if changed, err := nodeA.merge(nodeB.shared()); err != nil || !changed {
		t.Fatal("nodeA.merge(nodeB) returned changed=false, want true")
	}
	// Round 2: Node B (isSSHSession == nil) merges Node A's state -> accepts
	// tombstones & clean layouts and deletes ssh-keyed entries!
	if changed, err := nodeB.merge(nodeA.shared()); err != nil || !changed {
		t.Fatal("nodeB.merge(nodeA) returned changed=false, want true")
	}
	for label, ws := range map[string]*protocol.Workspace{"nodeA": nodeA.shared(), "nodeB": nodeB.shared()} {
		raw, err := proto.Marshal(ws)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"Old Secret", "agent:", "ssh:bastion", "/old/secret"} {
			if bytes.Contains(raw, []byte(forbidden)) {
				t.Fatalf("%s retained %q after 2-node convergence", label, forbidden)
			}
		}
		st := ws.GetState()
		if slices.Contains(workspace.PinnedSessions(st), sshSess.ID()) {
			t.Fatalf("%s still lists %q in PinnedSessions", label, sshSess.ID())
		}
		if slices.Contains(workspace.ArchivedSessions(st), sshSess.ID()) {
			t.Fatalf("%s still lists %q in ArchivedSessions", label, sshSess.ID())
		}
		if _, ok := workspace.Names(st)[sshSess.ID()]; ok {
			t.Fatalf("%s still lists %q in Names", label, sshSess.ID())
		}
		if _, ok := workspace.Looks(st)[sshSess.ID()]; ok {
			t.Fatalf("%s still lists %q in Looks", label, sshSess.ID())
		}
	}
	digestA := nodeA.currentDigest()
	digestB := nodeB.currentDigest()
	if !bytes.Equal(digestA, digestB) {
		t.Fatalf("upgraded 2-node digests diverged after convergence: A=%x B=%x", digestA, digestB)
	}
	// Re-merging in either direction MUST be a no-op (ZERO sync storm, ZERO zombie resurrection).
	if changed, err := nodeA.merge(nodeB.shared()); err != nil || changed {
		t.Fatal("sync storm: nodeA changed on redundant merge after convergence")
	}
	if changed, err := nodeB.merge(nodeA.shared()); err != nil || changed {
		t.Fatal("sync storm: nodeB changed on redundant merge after convergence")
	}

	// Also verify convergence with an UNPATCHED peer running raw workspace.Merge
	// on contaminated WindowLayouts + Layouts["all|"].
	var nodeClean workspaces
	nodeClean.load(t.TempDir(), "node-clean")
	unpatchedState := &protocol.WorkspaceState{
		WindowLayouts: map[string]*protocol.LayoutEntry{
			layoutdoc.DefaultName: {Doc: contaminatedWinBody, Clock: t1},
		},
		Layouts: map[string]*protocol.LayoutEntry{
			"all|": {
				Doc:      contaminatedPaneBody,
				TabNodes: map[string]string{localSess.ID(): "node-a", sshSess.ID(): "ssh:bastion"},
				Clock:    t1,
			},
		},
	}
	unpatchedClock := crdt.NewClock("old-peer", true)
	now := physNow()
	workspace.Observe(unpatchedState, unpatchedClock, now)
	if changed, err := nodeClean.merge(&protocol.Workspace{State: unpatchedState, Digest: workspace.Digest(unpatchedState)}); err != nil || !changed {
		t.Fatal("nodeClean.merge(unpatched) returned changed=false, want true")
	}
	if !workspace.Merge(unpatchedState, nodeClean.shared().GetState(), unpatchedClock, now) {
		t.Fatal("unpatched peer did not accept nodeClean's re-stamped clean layout")
	}
	if !bytes.Equal(nodeClean.currentDigest(), workspace.Digest(unpatchedState)) {
		t.Fatalf("unpatched peer digest diverged: clean=%x unpatched=%x", nodeClean.currentDigest(), workspace.Digest(unpatchedState))
	}
	if changed, err := nodeClean.merge(&protocol.Workspace{State: unpatchedState, Digest: workspace.Digest(unpatchedState)}); err != nil || changed {
		t.Fatal("sync storm: nodeClean changed on redundant merge with unpatched peer")
	}
	if workspace.Merge(unpatchedState, nodeClean.shared().GetState(), unpatchedClock, now) {
		t.Fatal("sync storm: unpatched peer changed on redundant merge with nodeClean")
	}
}

// Group 4: ReadProjectAgents history filtering (active SSH form input, closed
// SSH send/note/event, legacy v1 unstamped closed SSH records, v2 normal closed
// session preservation, and filtering before limit).
func TestReadProjectAgentsHistoryPeerIsolation(t *testing.T) {
	d := newVisibilityDaemon(t, "node-a")
	proj := t.TempDir()

	// Seed a legacy v1 agent-messages.json BEFORE opening sessions (no version,
	// no stamped, no local_only), containing a closed SSH session's send/note/event
	// and a message between currently active local sessions.
	localAlive := addHeadlessSession(t, d, "local-alive", d.config().NodeID, "agent-x", proj, 0)
	localClosed := addHeadlessSession(t, d, "local-will-close", d.config().NodeID, "agent-x", proj, 0)
	sshSess := addHeadlessSession(t, d, "ssh-active", "ssh:bastion", "agent-x", proj, protocol.CapDirectSSH)
	scope := d.projectScope(localAlive.Info())

	legacy := messageFile{
		Next:    4,
		Inboxes: map[string][]agentMessage{},
		History: []agentMessageRecord{
			{Message: agentMessage{ID: 1, From: "legacy-closed-ssh", To: localAlive.ID(), Text: "legacy-ssh-send"}, Project: scope, State: "acknowledged"},
			{Message: agentMessage{ID: 2, From: "legacy-closed-ssh", To: localAlive.ID(), Text: "legacy-ssh-note", Note: true}, Project: scope, State: "acknowledged"},
			{Message: agentMessage{ID: 3, From: windowSender, To: "legacy-closed-ssh", Text: `{"secret":"legacy-form"}`, Event: true}, Project: scope, State: "acknowledged"},
			{Message: agentMessage{ID: 4, From: localAlive.ID(), To: localAlive.ID(), Text: "legacy-known-local"}, Project: scope, State: "acknowledged"},
		},
	}
	legacyBytes, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.dir, "agent-messages.json"), legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}

	// Add v2 stamped records: normal message from localClosed (which we'll close),
	// active SSH send/note/event (which we'll also close), plus many SSH events
	// to test filtering BEFORE limit.
	if _, err := d.projectAgents.messages.send(localClosed.ID(), localAlive.ID(), "v2-normal-from-closed", scope); err != nil {
		t.Fatal(err)
	}
	if _, err := d.projectAgents.messages.send(sshSess.ID(), localAlive.ID(), "v2-ssh-send", scope); err != nil {
		t.Fatal(err)
	}
	if _, err := d.projectAgents.messages.note(sshSess.ID(), localAlive.ID(), "v2-ssh-note", scope); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if _, err := d.projectAgents.messages.event(sshSess.ID(), `{"password":"ssh-secret-form-`+string(rune('a'+i))+`"}`, scope); err != nil {
			t.Fatal(err)
		}
	}

	// Verify active SSH records are visible to local caller, hidden from peer.
	localRes, err := d.readProjectAgents(t.Context(), &protocol.ReadProjectAgents{Path: proj, MessageLimit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var localTexts []string
	for _, m := range localRes.GetMessages() {
		localTexts = append(localTexts, m.GetText())
	}
	if !slices.Contains(localTexts, `{"password":"ssh-secret-form-a"}`) {
		t.Fatalf("local ReadProjectAgents missing SSH form event: %v", localTexts)
	}

	// Close BOTH the SSH session and localClosed session.
	d.sessions.remove(sshSess.ID())
	d.sessions.remove(localClosed.ID())

	// Request with small MessageLimit=2 to verify hidden SSH events do NOT evict
	// legitimate peer-visible records from the limit window!
	peerRes, err := d.readProjectAgents(withFromPeer(t.Context()), &protocol.ReadProjectAgents{Path: proj, MessageLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	var peerTexts []string
	for _, m := range peerRes.GetMessages() {
		peerTexts = append(peerTexts, m.GetText())
	}
	wantPeer := []string{"legacy-known-local", "v2-normal-from-closed"}
	if !slices.Equal(peerTexts, wantPeer) {
		t.Fatalf("peer ReadProjectAgents messages = %v, want %v", peerTexts, wantPeer)
	}
	joined := strings.Join(peerTexts, "\n")
	for _, forbidden := range []string{"legacy-ssh-send", "legacy-ssh-note", "legacy-form", "v2-ssh-send", "v2-ssh-note", "ssh-secret-form"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("peer ReadProjectAgents leaked %q", forbidden)
		}
	}
}

// Group 5: Close/Sleep/Transition synchronous agentUI.CloseSession + fail-closed
// behavior when a dangling agent block outlives its session.
func TestCloseSleepTransitionRaceAndFailClosedAgentBlocks(t *testing.T) {
	d := newVisibilityDaemon(t, "node-a")
	proj := t.TempDir()

	// 5a. closeSession closes agentUI synchronously before deleting record/session.
	sClose := addHeadlessSession(t, d, "sshclose", "ssh:bastion", "shell", proj, protocol.CapDirectSSH)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    sClose.ID(),
		Def:   sessionstore.Definition{Agent: "shell", NodeID: "ssh:bastion"},
		Place: sessionstore.Place{Project: proj},
	})
	if _, err := d.agentUI.Show(sClose.ID(), "shell", "ui1", "Close UI", []byte(`{"kind":"text","text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession(sClose.ID()); err != nil {
		t.Fatal(err)
	}
	for _, b := range d.agentUI.List() {
		if b.GetSessionId() == sClose.ID() {
			t.Fatalf("closeSession left agentUI block behind: %+v", b)
		}
	}

	// 5b. stopLiveSessionForTransition closes agentUI synchronously.
	sTrans := addHeadlessSession(t, d, "sshtrans", "ssh:bastion", "shell", proj, protocol.CapDirectSSH)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    sTrans.ID(),
		Def:   sessionstore.Definition{Agent: "shell", NodeID: "ssh:bastion"},
		Place: sessionstore.Place{Project: proj},
	})
	if _, err := d.agentUI.Show(sTrans.ID(), "shell", "ui2", "Trans UI", []byte(`{"kind":"text","text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	transLease, err := d.storeSessions().AcquireLease(t.Context(), sTrans.ID(), sessionstore.LeaseSwitch)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.BeginRun(
			transLease,
			sessionstore.Definition{Agent: "shell", NodeID: "ssh:bastion"},
			sessionstore.Place{Project: proj},
			sessionstore.ExecState{},
		)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	endSwitch, err := d.stopLiveSessionForTransition(transLease, sTrans)
	transLease.Release()
	if err != nil {
		t.Fatal(err)
	}
	endSwitch()
	for _, b := range d.agentUI.List() {
		if b.GetSessionId() == sTrans.ID() {
			t.Fatalf("stopLiveSessionForTransition left agentUI block behind: %+v", b)
		}
	}

	// 5c. Even if a dangling agent block remains for a deleted/unknown session,
	// peers fail closed on list_agent_blocks, list_panels, watch_block, and block_event.
	danglingBlock := agentstore.Name("ghostssh", "secret")
	if _, err := d.agentUI.Show("ghostssh", "shell", "secret", "Ghost", []byte(`{"kind":"text","text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if got := listAgentBlocks(t, d, true); slices.Contains(got, danglingBlock) {
		t.Fatalf("peer list_agent_blocks leaked dangling block %q: %v", danglingBlock, got)
	}
	if got := listPanels(t, d, true); strings.Contains(got, "ghostssh") {
		t.Fatalf("peer list_panels leaked dangling block: %s", got)
	}
	if reply := peerRPC(t, d, protocol.TypeWatchBlock, &protocol.WatchBlock{Block: danglingBlock}); reply.Type() != protocol.TypeError || !strings.Contains(reply.GetError().GetMessage(), errPeerSSHHostDenied.Error()) {
		t.Fatalf("peer WatchBlock(dangling) got %s %v, want %q", reply.Type(), reply.GetError(), errPeerSSHHostDenied)
	}
	if reply := peerRPC(t, d, protocol.TypeBlockEvent, &protocol.BlockEvent{Block: danglingBlock, Kind: "tap"}); reply.Type() != protocol.TypeError || !strings.Contains(reply.GetError().GetMessage(), errPeerSSHHostDenied.Error()) {
		t.Fatalf("peer BlockEvent(dangling) got %s %v, want %q", reply.Type(), reply.GetError(), errPeerSSHHostDenied)
	}
}

// Group 6: Exhaustive table-driven audit of EVERY peer-allowed protocol.Type in
// daemon.go. If a new peer-allowed message type is added in the future without
// adding an audit entry here, this test fails immediately.
func TestPeerAllowedRPCsNeverLeakDirectSSH(t *testing.T) {
	d := newVisibilityDaemon(t, "node-a")
	proj := t.TempDir()
	sshNode := "ssh:bastion"
	sshID := "sshauditsess"
	localID := "localauditsess"
	secretMarker := "SSH_SECRET_MARKER_98765"

	d.updateConfig(func(cfg *config.Config) {
		cfg.SSHHosts = []config.SSHHost{{ID: "bastion", Name: "Bastion", Host: "bastion.internal", Mode: config.SSHModeDirect}}
	})
	addHeadlessSession(t, d, sshID, sshNode, "agent-x", proj, protocol.CapDirectSSH)
	addHeadlessSession(t, d, localID, d.config().NodeID, "agent-x", proj, 0)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    sshID,
		Def:   sessionstore.Definition{Agent: "agent-x", NodeID: sshNode},
		Place: sessionstore.Place{Project: proj},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID:    localID,
		Def:   sessionstore.Definition{Agent: "agent-x", NodeID: d.config().NodeID, ParentID: sshID},
		Place: sessionstore.Place{Project: proj},
	})
	if _, err := d.agentUI.Show(sshID, "agent-x", "panel", secretMarker, []byte(`{"kind":"text","text":"`+secretMarker+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.projectAgents.messages.event(sshID, `{"secret":"`+secretMarker+`"}`, d.projectScope(&protocol.SessionInfo{Project: proj})); err != nil {
		t.Fatal(err)
	}
	_ = d.promotions.Put(PromotionEntry{Token: "tok-ssh-audit", SessionID: sshID, Repo: proj, Phase: PromoOrphaned})
	clientEntry, _, _ := d.clientActions.register(d.config().NodeID, &protocol.ConnectedClientInfo{
		ClientId:             "audit-gui",
		ClientName:           "mako-gui",
		Kind:                 protocol.ClientKindDesktop,
		Hostname:             secretMarker,
		Pid:                  42424,
		RemoteControlEnabled: true,
		ActiveSpace:          secretMarker,
		ActiveSessionId:      sshID,
	})
	t.Cleanup(func() { d.clientActions.unregister(clientEntry) })

	type rpcCase struct {
		body       proto.Message
		expectDeny bool // true: must return TypeError with errPeerSSHHostDenied; false: listing/read/sync must never leak sshID/sshNode/secretMarker
		skipStream bool // true: streaming/protocol-switched/no-op RPC verified via non-leak or target-deny check
	}

	cases := map[protocol.Type]rpcCase{
		// Listings / state reads (must never leak sshID, sshNode, or secretMarker)
		protocol.TypeListNodes:                {body: &protocol.ListNodes{}},
		protocol.TypeGetWorkspace:             {body: &protocol.GetWorkspace{}},
		protocol.TypeWorkspace:                {body: &protocol.Workspace{State: &protocol.WorkspaceState{PinnedSessions: map[string]*protocol.ElementMeta{sshID: {AddedAt: &protocol.HLC{Logical: 1}}}}}},
		protocol.TypeListSess:                 {body: &protocol.ListSessions{}},
		protocol.TypeReadProjectAgents:        {body: &protocol.ReadProjectAgents{Path: proj}},
		protocol.TypeListAgentBlocks:          {body: &protocol.ListAgentBlocks{}},
		protocol.TypeListPanels:               {body: &protocol.ListPanels{}},
		protocol.TypeListConnectedClients:     {body: &protocol.ListConnectedClients{}},
		protocol.TypeListWorktreeLeftovers:    {body: &protocol.ListWorktreeLeftovers{}},
		protocol.TypeListDevices:              {body: &protocol.ListDevices{}},
		protocol.TypeListLeases:               {body: &protocol.ListLeases{}},
		protocol.TypeListRoutines:             {body: &protocol.ListRoutines{}},
		protocol.TypeListCommands:             {body: &protocol.ListCommands{}},
		protocol.TypeListAgentModels:          {body: &protocol.ListAgentModels{}},
		protocol.TypeListExternalACPSessions:  {body: &protocol.ListExternalACPSessions{NodeId: sshNode, Agent: "agent-x"}, expectDeny: true},
		protocol.TypeImportExternalACPSession: {body: &protocol.ImportExternalACPSession{NodeId: sshNode, Agent: "agent-x", AcpSessionId: "ext-1"}, expectDeny: true},
		protocol.TypeReadAccountUsage:         {body: &protocol.ReadAccountUsage{NodeId: sshNode}, expectDeny: true},
		protocol.TypeReadUsageAnalytics:       {body: &protocol.ReadUsageAnalytics{NodeId: sshNode}, expectDeny: true},
		protocol.TypeListCoreProcesses:        {body: &protocol.ListCoreProcesses{NodeId: sshNode}, expectDeny: true},
		protocol.TypeListSessionProcesses:     {body: &protocol.ListSessionProcesses{NodeId: sshNode, SessionIds: []string{sshID}}, expectDeny: true},
		protocol.TypeKillSessionProcess:       {body: &protocol.KillSessionProcess{NodeId: sshNode, SessionId: sshID, Pid: 2}, expectDeny: true},
		protocol.TypeKillCoreProcess:          {body: &protocol.KillCoreProcess{NodeId: sshNode}, expectDeny: true},
		protocol.TypeSearch:                   {body: &protocol.Search{Root: proj, Query: secretMarker}},
		protocol.TypeSetProjects:              {body: &protocol.SetProjects{}},
		protocol.TypeSyncPluginDB:             {body: &protocol.SyncPluginDB{}},
		protocol.TypeSyncPluginConfig:         {body: &protocol.SyncPluginConfig{}},
		protocol.TypeSyncAgentConfig:          {body: &protocol.SyncAgentConfig{}},
		protocol.TypeWatch:                    {skipStream: true}, // sends bare bool Changed flags only; no session payload

		// Direct-SSH node/session targeted RPCs (must fail with errPeerSSHHostDenied)
		protocol.TypeRelayAgentMessage:       {body: &protocol.RelayAgentMessage{ToSessionId: sshID, Text: "x"}, expectDeny: true},
		protocol.TypeRelaySpawnAgent:         {body: &protocol.RelaySpawnAgent{ParentSessionId: sshID, ParentNodeId: sshNode}, expectDeny: true},
		protocol.TypeRelayPlanStart:          {body: &protocol.RelayPlanStart{ParentSessionId: sshID, ParentNodeId: sshNode}, expectDeny: true},
		protocol.TypeRelayStopAgent:          {body: &protocol.RelayStopAgent{SessionId: sshID, ParentNodeId: sshNode}, expectDeny: true},
		protocol.TypeWatchChat:               {body: &protocol.WatchChat{SessionId: sshID}, expectDeny: true},
		protocol.TypeWatchMessages:           {body: &protocol.WatchMessages{SessionId: sshID}, expectDeny: true},
		protocol.TypeSendAgentMessage:        {body: &protocol.SendAgentMessage{SessionId: sshID, Text: "x"}, expectDeny: true},
		protocol.TypeOpenSession:             {body: &protocol.OpenSession{NodeId: sshNode, Agent: "shell", Project: proj}, expectDeny: true},
		protocol.TypeCloseSess:               {body: &protocol.CloseSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeRenameSess:              {body: &protocol.RenameSession{SessionId: sshID, Name: "x"}, expectDeny: true},
		protocol.TypeAttach:                  {body: &protocol.Attach{SessionId: sshID}, expectDeny: true},
		protocol.TypeWatchFiles:              {body: &protocol.WatchFiles{NodeId: sshNode, Paths: []string{proj}}, expectDeny: true},
		protocol.TypeListDir:                 {body: &protocol.ListDir{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeReadFile:                {body: &protocol.ReadFile{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeWriteFile:               {body: &protocol.WriteFile{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeStageFile:               {body: &protocol.StageFile{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeTunnel:                  {body: &protocol.Tunnel{NodeId: sshNode, Port: 80}, expectDeny: true},
		protocol.TypeOpenTarget:              {body: &protocol.OpenTarget{SessionId: sshID, Kind: protocol.OpenKindURL, Target: "https://example.com"}, expectDeny: true},
		protocol.TypeWatchOpenTargets:        {body: &protocol.WatchOpenTargets{SessionId: sshID}, expectDeny: true},
		protocol.TypeForwardDial:             {body: &protocol.ForwardDial{NodeId: sshNode, Port: 80}, expectDeny: true},
		protocol.TypeRemoteForwardListen:     {body: &protocol.RemoteForwardListen{NodeId: sshNode, BindPort: 8080}, expectDeny: true},
		protocol.TypeRemoteForwardAccept:     {body: &protocol.RemoteForwardAccept{NodeId: sshNode, AcceptId: "a1"}, expectDeny: true},
		protocol.TypeDetectSessionPorts:      {body: &protocol.DetectSessionPorts{SessionId: sshID}, expectDeny: true},
		protocol.TypeForwardSSHAgent:         {body: &protocol.ForwardSSHAgent{SessionId: sshID}, expectDeny: true},
		protocol.TypeBorrow:                  {body: &protocol.Borrow{NodeId: sshNode}, expectDeny: true},
		protocol.TypeGiveBack:                {body: &protocol.GiveBack{NodeId: sshNode}, expectDeny: true},
		protocol.TypeClaim:                   {body: &protocol.Claim{NodeId: sshNode}, expectDeny: true},
		protocol.TypeDeviceConn:              {body: &protocol.DeviceConn{NodeId: sshNode}, expectDeny: true},
		protocol.TypeDeviceListen:            {body: &protocol.DeviceListen{NodeId: sshNode}, expectDeny: true},
		protocol.TypeDeviceAccept:            {body: &protocol.DeviceAccept{NodeId: sshNode}, expectDeny: true},
		protocol.TypeGitStatus:               {body: &protocol.GitStatus{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeGitDiff:                 {body: &protocol.GitDiff{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeFileOp:                  {body: &protocol.FileOp{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeGitLog:                  {body: &protocol.GitLog{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeGitShow:                 {body: &protocol.GitShow{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeGitRun:                  {body: &protocol.GitRun{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeGitScopedChanges:        {body: &protocol.GitScopedChanges{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeGitDiffSearch:           {body: &protocol.GitDiffSearch{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeGitSnapshot:             {body: &protocol.GitSnapshot{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeRepoTrust:               {body: &protocol.RepoTrust{NodeId: sshNode, Path: proj}, expectDeny: true},
		protocol.TypeForgeList:               {body: &protocol.ForgeList{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeForgeView:               {body: &protocol.ForgeView{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeForgeRun:                {body: &protocol.ForgeRun{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeForgeBranchStatus:       {body: &protocol.ForgeBranchStatus{NodeId: sshNode, Root: proj}, expectDeny: true},
		protocol.TypeReadChat:                {body: &protocol.ReadChat{SessionId: sshID}, expectDeny: true},
		protocol.TypeAnswerApproval:          {body: &protocol.AnswerApproval{SessionId: sshID}, expectDeny: true},
		protocol.TypeSend:                    {body: &protocol.Send{SessionId: sshID, Text: "hi"}, expectDeny: true},
		protocol.TypeCaptureSession:          {body: &protocol.CaptureSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeWaitSession:             {body: &protocol.WaitSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeAnswerQuestion:          {body: &protocol.AnswerQuestion{SessionId: sshID}, expectDeny: true},
		protocol.TypeAnswerDialog:            {body: &protocol.AnswerDialog{SessionId: sshID}, expectDeny: true},
		protocol.TypeSeeSession:              {body: &protocol.SeeSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeConfigureAgent:          {body: &protocol.ConfigureAgent{SessionId: sshID}, expectDeny: true},
		protocol.TypeSleepSession:            {body: &protocol.SleepSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeResumeSession:           {body: &protocol.ResumeSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeRewindSession:           {body: &protocol.RewindSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeGoalAction:              {body: &protocol.GoalAction{SessionId: sshID}, expectDeny: true},
		protocol.TypeAskSideQuestion:         {body: &protocol.AskSideQuestion{SessionId: sshID, Question: "q"}, expectDeny: true},
		protocol.TypeOMPAction:               {body: &protocol.OMPAction{SessionId: sshID, Command: "queue.steer"}, expectDeny: true},
		protocol.TypeSetSessionParent:        {body: &protocol.SetSessionParent{SessionId: sshID}, expectDeny: true},
		protocol.TypeSwitchSessionAgent:      {body: &protocol.SwitchSessionAgent{SessionId: sshID}, expectDeny: true},
		protocol.TypeBranchSessionFromTurn:   {body: &protocol.BranchSessionFromTurn{SourceSessionId: sshID}, expectDeny: true},
		protocol.TypePromoteToWorktree:       {body: &protocol.PromoteToWorktree{SessionId: sshID}, expectDeny: true},
		protocol.TypeResolveWorktreeLeftover: {body: &protocol.ResolveWorktreeLeftover{NodeId: sshNode, Token: "tok-ssh-audit"}, expectDeny: true},
		protocol.TypeRoutineAction:           {body: &protocol.RoutineAction{NodeId: sshNode}, expectDeny: true},
		protocol.TypeSubscribeSession:        {body: &protocol.SubscribeSession{SessionId: sshID}, expectDeny: true},
		protocol.TypeSessionAction:           {body: &protocol.SessionAction{SessionId: sshID}, expectDeny: true},
		protocol.TypeRunAgentPrompt:          {body: &protocol.RunAgentPrompt{ParentSessionId: sshID, Agent: "shell", Project: proj, Prompt: "hi"}, expectDeny: true},
		protocol.TypeListMetaPrompts:         {body: &protocol.ListMetaPrompts{NodeId: sshNode}, expectDeny: true},
		protocol.TypeSaveMetaPrompt:          {body: &protocol.SaveMetaPrompt{NodeId: sshNode}, expectDeny: true},
		protocol.TypeDeleteMetaPrompt:        {body: &protocol.DeleteMetaPrompt{NodeId: sshNode}, expectDeny: true},
		protocol.TypeRunMetaPrompt:           {body: &protocol.RunMetaPrompt{SessionId: " " + sshID + " "}, expectDeny: true},
		protocol.TypeListInstructions:        {body: &protocol.ListInstructions{NodeId: sshNode}, expectDeny: true},
		protocol.TypeSaveInstruction:         {body: &protocol.SaveInstruction{NodeId: sshNode}, expectDeny: true},
		protocol.TypeDeleteInstruction:       {body: &protocol.DeleteInstruction{NodeId: sshNode}, expectDeny: true},
		protocol.TypePreviewInstructions:     {body: &protocol.PreviewInstructions{NodeId: sshNode}, expectDeny: true},
		protocol.TypeListCustomActions:       {body: &protocol.ListCustomActions{NodeId: sshNode}, expectDeny: true},
		protocol.TypeRunCustomAction:         {body: &protocol.RunCustomAction{SessionId: " " + sshID + " ", ActionId: "x"}, expectDeny: true},
		protocol.TypeWatchActionPrompts:      {body: &protocol.WatchActionPrompts{NodeId: sshNode}, expectDeny: true},
		protocol.TypeAnswerActionPrompt:      {body: &protocol.AnswerActionPrompt{NodeId: sshNode, PromptId: "p"}, expectDeny: true},
		protocol.TypeWatchBlock:              {body: &protocol.WatchBlock{Block: agentstore.Name(sshID, "panel")}, expectDeny: true},
		protocol.TypeBlockEvent:              {body: &protocol.BlockEvent{Block: agentstore.Name(sshID, "panel"), Kind: "tap"}, expectDeny: true},
		protocol.TypeTriggerClientAction:     {body: &protocol.TriggerClientAction{NodeId: sshNode, Action: protocol.ClientActionFocusWindow}, expectDeny: true},
		protocol.TypeResize:                  {body: &protocol.Resize{SessionId: sshID, Cols: 80, Rows: 24}, expectDeny: true},
		protocol.TypeInput:                   {body: &protocol.Input{SessionId: sshID, Data: []byte("ls\n")}, expectDeny: true},
	}

	// Completeness gate: reflect every message type in protocol.Envelope's body
	// oneof and require every peerAllowedMessageType(t) to be covered above.
	fields := (&protocol.Envelope{}).ProtoReflect().Descriptor().Oneofs().ByName("body").Fields()
	var peerAllowed []protocol.Type
	for i := range fields.Len() {
		typ := protocol.Type(fields.Get(i).Name())
		if peerAllowedMessageType(typ) {
			peerAllowed = append(peerAllowed, typ)
			if _, ok := cases[typ]; !ok {
				t.Errorf("peer-allowed RPC %q has no entry in TestPeerAllowedRPCsNeverLeakDirectSSH", typ)
			}
		}
	}
	if len(peerAllowed) == 0 {
		t.Fatal("failed to discover peer-allowed message types from protocol.Envelope")
	}

	for _, typ := range peerAllowed {
		tc, ok := cases[typ]
		if !ok || tc.skipStream {
			continue
		}
		t.Run(string(typ), func(t *testing.T) {
			reply := peerRPC(t, d, typ, tc.body)
			if tc.expectDeny {
				if err := d.denyPeerRequest(withFromPeer(t.Context()), tc.body); typ != protocol.TypeWatchBlock && typ != protocol.TypeBlockEvent && err != errPeerSSHHostDenied {
					t.Fatalf("denyPeerRequest(%s) = %v, want %v", typ, err, errPeerSSHHostDenied)
				}
				msg := reply.GetError().GetMessage()
				if reply.Type() != protocol.TypeError || (!strings.Contains(msg, errPeerSSHHostDenied.Error()) && !strings.Contains(msg, errMetaPromptPeer.Error()) && !strings.Contains(msg, errInstructionPeer.Error())) {
					t.Fatalf("peer %s got %s (%v), want TypeError containing %q", typ, reply.Type(), reply.GetError(), errPeerSSHHostDenied)
				}
				return
			}
			raw, err := proto.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{sshID, sshNode, secretMarker, "tok-ssh-audit"} {
				if bytes.Contains(raw, []byte(forbidden)) {
					t.Fatalf("peer %s reply leaked %q", typ, forbidden)
				}
			}
		})
	}
}

// A direct-SSH session the user closed stays hidden from peers: one asking to
// reopen it is refused, and nothing of it comes back.
func TestPeerCannotReopenClosedDirectSSHSession(t *testing.T) {
	d := newVisibilityDaemon(t, "closed-ssh-node")
	const id, sshNode = "ssh-closed", "ssh:bastion"
	seedTestRecord(t, d, sessionstore.Record{
		ID:    id,
		Def:   sessionstore.Definition{Agent: "shell", NodeID: sshNode, Request: &protocol.OpenSession{NodeId: sshNode, Agent: "shell"}},
		Place: sessionstore.Place{Project: t.TempDir()},
	})
	d.setSessionRequestEnv(id, map[string]string{"TOKEN": "secret"})
	if err := d.closeReopenable(id); err != nil {
		t.Fatal(err)
	}
	if !d.isLocalSSHSession(id) || d.peerVisibleLocalSession(id) {
		t.Fatal("the closed session is not hidden from peers")
	}
	for _, body := range []*protocol.ResumeSession{
		{SessionId: id},
		{SessionId: id, Reopen: true},
		{SessionId: " " + id + " ", Reopen: true},
	} {
		reply := peerRPC(t, d, protocol.TypeResumeSession, body)
		if !strings.Contains(reply.GetError().GetMessage(), errPeerSSHHostDenied.Error()) {
			t.Fatalf("peer %v got %v", body, reply)
		}
	}
	// As a request let through before the close, which waited for it.
	if _, err := d.reopenSession(withFromPeer(t.Context()), id); err != errPeerSSHHostDenied {
		t.Fatalf("reopen for a peer = %v", err)
	}
	if d.storeSessions().HasRecord(id) || d.sessionRequestEnv(id) != nil {
		t.Fatal("a refused peer brought the record or its environment back")
	}
	if _, ok := d.closed.get(id); !ok {
		t.Fatal("the user can no longer reopen the session")
	}
}

// TestPeerAndPluginNeverSeeAgentSyncConflicts verifies Carbon 2nd-review
// P1-PeerIsolation: local callers (!fromPeer Welcome, d.nodes(), d.Self()) see
// Node.agent_sync_conflicts and AgentInfo.sync_conflict, while ALL peer and
// plugin paths (fromPeer Welcome, TypeListNodes/d.nodesForPeer(), plugin
// Nodes host callback, d.state(), and d.publicSelf()) strip them completely.
func TestPeerAndPluginNeverSeeAgentSyncConflicts(t *testing.T) {
	d := newVisibilityDaemon(t, "conflict-vis-node")
	off := false
	d.updateConfig(func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"offered-bot": {
				Protocol: agentspec.ProtocolACP,
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportHTTP,
					Endpoint:  "http://127.0.0.1:41990/acp",
				},
			},
			"disabled-bot": {
				Enabled:  &off,
				Protocol: agentspec.ProtocolACP,
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportHTTP,
				},
			},
		}
	})
	conflictSummaryA := "Peer uses pty while this node uses acp; keeping local configuration."
	conflictSummaryB := "Peer configured this agent as endpoint-only ACP (http), which needs a local endpoint on this node; keeping local configuration."
	d.agentSync.mu.Lock()
	d.agentSync.setConflictLocked("offered-bot", syncstate.AgentSyncConflict{
		Agent:   "offered-bot",
		Kind:    syncstate.ConflictProtocol,
		Summary: conflictSummaryA,
	})
	d.agentSync.setConflictLocked("disabled-bot", syncstate.AgentSyncConflict{
		Agent:   "disabled-bot",
		Kind:    syncstate.ConflictMissingEndpoint,
		Summary: conflictSummaryB,
	})
	d.agentSync.mu.Unlock()

	assertNoConflicts := func(label string, n *protocol.Node) {
		t.Helper()
		if len(n.GetAgentSyncConflicts()) != 0 {
			t.Fatalf("%s leaked AgentSyncConflicts: %+v", label, n.GetAgentSyncConflicts())
		}
		for _, ag := range n.GetAgents() {
			if ag.GetSyncConflict() != "" {
				t.Fatalf("%s leaked AgentInfo.SyncConflict on %s: %q", label, ag.GetName(), ag.GetSyncConflict())
			}
		}
		raw, err := proto.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{conflictSummaryA, conflictSummaryB} {
			if bytes.Contains(raw, []byte(s)) {
				t.Fatalf("%s protobuf bytes leaked conflict summary %q", label, s)
			}
		}
	}

	// Local callers MUST see both offered and non-offered conflicts.
	localNodes := d.nodes()
	if len(localNodes) == 0 {
		t.Fatal("d.nodes() returned empty")
	}
	if got := localNodes[0].GetAgentSyncConflicts(); got["offered-bot"] != conflictSummaryA || got["disabled-bot"] != conflictSummaryB {
		t.Fatalf("local d.nodes() AgentSyncConflicts = %+v", got)
	}
	foundOffered := false
	for _, ag := range localNodes[0].GetAgents() {
		if ag.GetName() == "offered-bot" && ag.GetSyncConflict() == conflictSummaryA {
			foundOffered = true
		}
	}
	if !foundOffered {
		t.Fatal("local d.nodes() missing AgentInfo.SyncConflict for offered-bot")
	}

	// Helper to perform a Hello -> Welcome handshake over net.Pipe.
	handshakeWelcome := func(fromPeer bool) *protocol.Node {
		t.Helper()
		c1, c2 := net.Pipe()
		t.Cleanup(func() {
			_ = c1.Close()
			_ = c2.Close()
		})
		srvStream := transport.NewStream(c1)
		cliStream := transport.NewStream(c2)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = d.serveStream(t.Context(), srvStream, fromPeer)
		}()
		if err := cliStream.Send(protocol.TypeHello, "h1", &protocol.Hello{Name: "test", Version: "dev"}); err != nil {
			t.Fatal(err)
		}
		env, err := cliStream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		welcome, err := protocol.Body[*protocol.Welcome](env)
		if err != nil {
			t.Fatal(err)
		}
		_ = c2.Close()
		<-done
		return welcome.GetNode()
	}

	// Local (!fromPeer) Welcome sees conflicts.
	localWelcome := handshakeWelcome(false)
	if localWelcome.GetAgentSyncConflicts()["offered-bot"] != conflictSummaryA || localWelcome.GetAgentSyncConflicts()["disabled-bot"] != conflictSummaryB {
		t.Fatalf("local Welcome AgentSyncConflicts = %+v", localWelcome.GetAgentSyncConflicts())
	}

	// Peer (fromPeer=true) Welcome must NOT see conflicts.
	assertNoConflicts("peer Welcome", handshakeWelcome(true))

	// Peer TypeListNodes RPC must NOT see conflicts.
	listReply := peerRPC(t, d, protocol.TypeListNodes, &protocol.ListNodes{})
	nodesBody, err := protocol.Body[*protocol.Nodes](listReply)
	if err != nil {
		t.Fatalf("peer TypeListNodes body: %v", err)
	}
	for _, n := range nodesBody.GetNodes() {
		assertNoConflicts("peer TypeListNodes", n)
	}

	// Plugin Nodes host callback (d.nodesForPeer) must NOT see conflicts.
	for _, n := range d.nodesForPeer() {
		assertNoConflicts("d.nodesForPeer/plugin", n)
	}

	// NodeState (d.state()) must NOT see conflicts.
	assertNoConflicts("d.state().Node", d.state().GetNode())

	// d.publicSelf() must NOT see conflicts.
	assertNoConflicts("d.publicSelf()", d.publicSelf())
}
