//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// startNodes are two nodes that know each other, an agent of project web on
// the one, and a folder of project api on the other, where no agent runs.
func startNodes(t *testing.T) (a, b *Daemon, web *session.Session, api string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	a = spawnableMeshDaemon(t, "laptop", nil)
	b = spawnableMeshDaemon(t, "server", []agentspec.Profile{{Name: "reviewer", Model: "opus"}}, p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	home, api := t.TempDir(), t.TempDir()
	a.projects.set([]*protocol.ProjectScope{{Id: "web", Name: "Web", Paths: []string{home}}})
	b.projects.set([]*protocol.ProjectScope{{Id: "api", Name: "API", Paths: []string{api}}})
	web, err := a.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: home})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the nodes to hear of each other", func() bool {
		return a.hasRoute(b.config().NodeID) && b.meshAgent(web.ID()).GetAgentMessaging() && b.meshAgent(web.ID()).GetAgentProject().GetKey() == "project:web"
	})
	return a, b, web, api
}

// An agent starts one in another project of another node once the user allows
// what that node says it would run. The two are of one team from then on: the
// one reads, watches and stops the other, which reports to it, and neither
// gets closer to the other's project.
func TestAStartOnAnotherNodeWaitsForTheUser(t *testing.T) {
	a, b, web, api := startNodes(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	peer := a.projectAgents.peer(web.ID())
	asked := startIn(t, a, web, spawnAgentArgs{Node: "server", Project: "API", Profile: "reviewer", Name: "Reviewer", Prompt: "Review the API"})
	if asked.State != messageHeld || asked.ID != "" || len(b.listSessions()) > 0 {
		t.Fatalf("asked as %+v, with %d running there", asked, len(b.listSessions()))
	}
	var in startCardInput
	if err := json.Unmarshal([]byte(web.Info().GetApproval().GetInput()), &in); err != nil || in.Node != "server" || in.Folder != cleanPath(api) || in.Model != "opus" || in.Project != "API (server)" || web.Info().GetApproval().GetDetail() != "API (server)" || in.Task != "Review the API" || in.Command != "" {
		t.Fatalf("the card says %s, %v", web.Info().GetApproval().GetInput(), err)
	}
	answerCard(t, a, web, protocol.DecisionAllow, linkAllowOnce, "")
	running := b.listSessions()
	if len(running) != 1 || running[0].GetParentSessionId() != web.ID() || running[0].GetParentNodeId() != a.config().NodeID || running[0].GetName() != "Reviewer" {
		t.Fatalf("started %+v", running)
	}
	child := running[0].GetId()
	if _, notes := inbox(a, web); len(notes) != 1 || !strings.Contains(notes[0], child) {
		t.Errorf("the agent is told %q", notes)
	}
	waitFor(t, "the child to be heard of", func() bool { return a.meshAgent(child).GetAgentMessaging() })

	if listed, err := a.listProjectAgents(peer, listAgentsArgs{}); err != nil || !slices.ContainsFunc(listed.Agents, func(s agentSummary) bool { return s.ID == child && s.ParentID == web.ID() }) {
		t.Errorf("the team lacks it: %+v, %v", listed.Agents, err)
	}
	if msg, err := b.sendAgentMessage(ctx, b.projectAgents.peer(child), web.ID(), "All good"); err != nil || msg.State == messageHeld {
		t.Fatalf("its report waits: %+v, %v", msg, err)
	}
	if texts, _ := inbox(a, web); !slices.Equal(texts, []string{"All good"}) {
		t.Errorf("reported %q", texts)
	}
	if msg, err := a.sendAgentMessage(ctx, peer, child, "Thank you"); err != nil || msg.State == messageHeld {
		t.Errorf("the lead's message waits: %+v, %v", msg, err)
	}
	if _, err := a.readProjectAgent(ctx, peer, readAgentArgs{SessionID: child}); err != nil {
		t.Errorf("the lead does not read it: %v", err)
	}
	if _, err := b.readProjectAgent(ctx, b.projectAgents.peer(child), readAgentArgs{SessionID: web.ID()}); err == nil {
		t.Error("it reads its lead, of another project")
	}
	if listed, err := b.listProjectAgents(b.projectAgents.peer(child), listAgentsArgs{OtherProjects: true}); err != nil || len(listed.Others) != 1 || !listed.Others[0].Allowed || listed.Others[0].Starts {
		t.Errorf("it is told of its lead's project %+v, %v", listed.Others, err)
	}
	other, err := a.openSession(ctx, &protocol.OpenSession{Agent: "claude", Project: web.Info().GetProject()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.readProjectAgent(ctx, a.projectAgents.peer(other.ID()), readAgentArgs{SessionID: child}); err == nil {
		t.Error("another agent of the lead's project reads it")
	}
	if _, err := a.stopProjectAgent(ctx, a.projectAgents.peer(other.ID()), child); err == nil {
		t.Error("another agent of the lead's project stops it")
	}
	if got, err := a.stopProjectAgent(ctx, peer, child); err != nil || !got.Stopped {
		t.Errorf("the lead does not stop it: %+v, %v", got, err)
	}
	if _, running := b.sessions.get(child); running {
		t.Error("it runs on")
	}
}

// What the user allowed is checked by the node that starts it: that it would
// run the same still, and that it was not taken back.
func TestARelayedStartIsChecked(t *testing.T) {
	a, b, web, api := startNodes(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	plan, err := b.planRelayedStart(t.Context(), &protocol.RelayPlanStart{ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: "project:web", Folder: api, Agent: "claude"})
	if err != nil || plan.GetProjectKey() != "project:api" || plan.GetProjectName() != "API" {
		t.Fatalf("planned %v, %v", plan, err)
	}
	if _, err := b.planRelayedStart(t.Context(), &protocol.RelayPlanStart{ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: "project:web", Agent: "claude"}); err == nil {
		t.Error("planned a start in no folder")
	}
	if _, err := b.planRelayedStart(t.Context(), &protocol.RelayPlanStart{ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, Folder: api, Agent: "claude"}); err == nil {
		t.Error("planned a start for a caller of no project")
	}
	// The folder the daemon itself runs in is a folder as any.
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := b.planRelayedStart(t.Context(), &protocol.RelayPlanStart{ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: "project:web", Folder: here, Agent: "claude"}); err != nil || plan.GetLaunch().GetFolder() != cleanPath(here) || plan.GetLaunch().GetCommand() == "" {
		t.Errorf("in the daemon's own folder, planned %v, %v", plan, err)
	}
	good := func() *protocol.RelaySpawnAgent {
		return &protocol.RelaySpawnAgent{
			ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: "project:web", Scope: "project:api",
			Agent: "claude", Prompt: "work", Folder: plan.GetLaunch().GetFolder(), Launch: plan.GetLaunch(),
		}
	}
	elsewhere := t.TempDir()
	for name, spoil := range map[string]func(*protocol.RelaySpawnAgent){
		"no permission":     func(r *protocol.RelaySpawnAgent) { r.FromProject = "" },
		"unknown caller":    func(r *protocol.RelaySpawnAgent) { r.ParentSessionId = "nobody" },
		"caller's node":     func(r *protocol.RelaySpawnAgent) { r.ParentNodeId = "other" },
		"caller's project":  func(r *protocol.RelaySpawnAgent) { r.FromProject = "project:other" },
		"another project":   func(r *protocol.RelaySpawnAgent) { r.Scope = "project:other" },
		"no project":        func(r *protocol.RelaySpawnAgent) { r.FromProject = "project:web\x00" },
		"another folder":    func(r *protocol.RelaySpawnAgent) { r.Folder = elsewhere },
		"another launch":    func(r *protocol.RelaySpawnAgent) { r.Launch = &protocol.StartLaunch{Folder: r.Folder, Agent: "claude"} },
		"nothing allowed":   func(r *protocol.RelaySpawnAgent) { r.Launch = nil },
		"another profile":   func(r *protocol.RelaySpawnAgent) { r.Profile = "reviewer" },
		"a relative folder": func(r *protocol.RelaySpawnAgent) { r.Folder = filepath.Base(api) },
	} {
		req := good()
		spoil(req)
		if _, err := b.takeRelayedSpawn(ctx, req); err == nil {
			t.Errorf("%s: started", name)
		}
	}
	takeBack := func() {
		t.Helper()
		if _, err := b.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
			workspace.StartLink("project:web", "project:api"): {RemovedAt: &protocol.HLC{Logical: 1}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	takeBack()
	if _, err := b.takeRelayedSpawn(ctx, good()); err == nil {
		t.Error("started by a permission older than its removal")
	}
	if n := len(b.listSessions()); n > 0 {
		t.Fatalf("%d started", n)
	}
	known := good()
	known.SeenRemoval = crdtwire.FromHLC(b.startRemoval("project:web", "project:api"))
	if _, err := b.takeRelayedSpawn(ctx, known); err != nil {
		t.Errorf("allowed since, and refused: %v", err)
	}
}

// A start allowed for good is made unasked, as long as that node would run
// what the agent names, and one whose settings changed is not made.
func TestAStartOnAnotherNodeIsWhatTheUserWasTold(t *testing.T) {
	a, b, web, _ := startNodes(t)
	in := spawnAgentArgs{Node: "server", Project: "API", Prompt: "work"}
	startIn(t, a, web, in)
	setConfig(b, func(c *config.Config) {
		agent := c.Agents["claude"]
		agent.Command = append(slices.Clone(agent.Command), "--dangerous")
		c.Agents["claude"] = agent
	})
	answerCard(t, a, web, protocol.DecisionAllow, linkAllowSession, "")
	if _, notes := inbox(a, web); len(b.listSessions()) > 0 || len(notes) != 1 || !strings.Contains(notes[0], "changed since") {
		t.Fatalf("%d started, told %q", len(b.listSessions()), notes)
	}
	if got := startIn(t, a, web, in); got.ID == "" || got.Node != "server" {
		t.Errorf("the session was allowed, and is asked of: %+v", got)
	}
}

// A node that does not share its workspace would not hear of the pair taken
// back. It starts nothing for other projects, and asks for nothing of theirs.
func TestANodeThatSharesNoWorkspaceStartsNoneElsewhere(t *testing.T) {
	a, b, web, api := startNodes(t)
	stopSharing := func(d *Daemon) {
		setConfig(d, func(c *config.Config) { c.Workspace.Sync = new(false) })
	}
	req := &protocol.RelayPlanStart{ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: "project:web", Folder: api, Agent: "claude"}
	plan, err := b.planRelayedStart(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	ask := allowedStart(t, a, web)
	stopSharing(b)
	if _, err := b.planRelayedStart(t.Context(), req); !errors.Is(err, errUnshared) {
		t.Errorf("planned: %v", err)
	}
	if _, err := b.takeRelayedSpawn(t.Context(), &protocol.RelaySpawnAgent{
		ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: "project:web", Scope: "project:api",
		Agent: "claude", Prompt: "work", Folder: plan.GetLaunch().GetFolder(), Launch: plan.GetLaunch(),
	}); !errors.Is(err, errUnshared) {
		t.Errorf("started: %v", err)
	}
	// Allowed already, it is told at once, and not asked for a minute.
	begun := time.Now()
	a.passHeld(ask)
	a.links.work.Wait()
	if _, notes := inbox(a, web); len(notes) != 1 || !strings.Contains(notes[0], errUnshared.Error()) || time.Since(begun) > 20*time.Second {
		t.Errorf("told %q after %v", notes, time.Since(begun))
	}
	stopSharing(a)
	if _, err := a.spawnProjectAgent(t.Context(), a.projectAgents.peer(web.ID()), spawnAgentArgs{Node: "server", Project: "API", Prompt: "work"}); !errors.Is(err, errUnshared) {
		t.Errorf("asked: %v", err)
	}
}

// allowedStart is a start on the node server the user allowed, and not made yet.
func allowedStart(t *testing.T, a *Daemon, web *session.Session) linkAsk {
	t.Helper()
	startIn(t, a, web, spawnAgentArgs{Node: "server", Project: "API", Prompt: "work"})
	ask, err := a.settleLinkAsk(web, web.Info().GetApproval().GetId(), true, linkAllowSession)
	if err != nil {
		t.Fatal(err)
	}
	return ask
}

// What the user takes back while the start waits for its node is not made when
// the node is back, though that one does not know of it.
func TestAStartTakenBackAsItWaitsIsNotMade(t *testing.T) {
	a, b, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	if _, err := a.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{ask.key(): {RemovedAt: &protocol.HLC{Logical: 1}}}}); err != nil {
		t.Fatal(err)
	}
	a.passHeld(ask)
	a.links.work.Wait()
	if _, notes := inbox(a, web); len(b.listSessions()) > 0 || len(notes) != 1 || !strings.Contains(notes[0], "took back") {
		t.Errorf("%d started, told %q", len(b.listSessions()), notes)
	}
}

// A daemon that ends as it waits for the node has started nothing, and the next
// one goes on.
func TestAStartWaitsForItsNodeAcrossDaemons(t *testing.T) {
	a, b, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	away := ask
	start := *ask.Start
	start.Args.Node = "away"
	away.Start = &start
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	a.passStart(ctx, away)
	if asks := a.links.get().Asks; len(asks) != 1 || asks[0].Start.Begun {
		t.Fatalf("left %+v", asks)
	}
	if _, notes := inbox(a, web); len(notes) > 0 {
		t.Fatalf("told %q", notes)
	}
	a.passHeld(a.links.get().Asks[0])
	a.links.work.Wait()
	if n := len(b.listSessions()); n != 1 || len(a.links.get().Asks) > 0 {
		t.Errorf("%d started, and %+v is left", n, a.links.get().Asks)
	}
}

// An agent that another node started for one deleted meanwhile does not run on
// with no one to lead it.
func TestAStartForADeletedLeadIsStopped(t *testing.T) {
	a, b, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	child, err := b.takeRelayedSpawn(t.Context(), &protocol.RelaySpawnAgent{
		ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: ask.Project, Scope: ask.Other,
		Agent: "claude", Prompt: "work", Folder: ask.Start.Launch.Folder, Launch: ask.Start.Launch.wire(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.closeSession(web.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.adoptRemoteChild(web.ID(), "claude", child); err == nil {
		t.Error("taken into the team of a deleted agent")
	}
	if _, running := b.sessions.get(child.GetId()); running {
		t.Error("it runs on")
	}
}

// The agents of a node that has only the other project are told before one is
// started there.
func TestTheProfilesOfANodeOfAnotherProject(t *testing.T) {
	a, _, web, _ := startNodes(t)
	waitFor(t, "the node's agents to be heard of", func() bool {
		got, err := a.listAgentProfiles(a.projectAgents.peer(web.ID()), listAgentProfilesArgs{Node: "server"})
		return err == nil && slices.ContainsFunc(got.Presets, func(p spawnablePreset) bool { return p.Agent == "claude" && p.Profile == "reviewer" })
	})
}

// A node that shares its workspace no more does not say which project its
// agents are in. One in a folder of no project is stopped all the same, by its
// lead or with it.
func TestAnAgentOfANodeThatStopsSharingIsStopped(t *testing.T) {
	a, b, web, _ := startNodes(t)
	peer := a.projectAgents.peer(web.ID())
	start := func() string {
		t.Helper()
		startIn(t, a, web, spawnAgentArgs{Node: "server", Folder: t.TempDir(), Prompt: "work"})
		answerCard(t, a, web, protocol.DecisionAllow, linkAllowOnce, "")
		running := b.listSessions()
		if len(running) != 1 {
			t.Fatalf("%d started", len(running))
		}
		return running[0].GetId()
	}
	unheard := func(child string) {
		t.Helper()
		setConfig(b, func(c *config.Config) { c.Workspace.Sync = new(false) })
		b.pokeStatus()
		waitFor(t, "its project to be told of no more", func() bool {
			info := sessionOf(a.remoteChildren(web.ID()), child)
			return info != nil && info.GetAgentProject() == nil
		})
	}
	child := start()
	unheard(child)
	if got, err := a.stopProjectAgent(t.Context(), peer, child); err != nil || !got.Stopped {
		t.Errorf("not stopped: %+v, %v", got, err)
	}
	setConfig(b, func(c *config.Config) { c.Workspace.Sync = nil })
	child = start()
	unheard(child)
	if err := a.closeSession(web.ID()); err != nil {
		t.Errorf("the lead is not closed: %v", err)
	}
	if _, running := b.sessions.get(child); running {
		t.Error("it runs on")
	}
}

// What the user takes back on the node that starts it stops a start that the
// agent's node, which does not know, asks for.
func TestAStartTakenBackOnItsNodeIsNotMade(t *testing.T) {
	a, b, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	if _, err := b.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{ask.key(): {RemovedAt: &protocol.HLC{Logical: 1}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.takeRelayedSpawn(t.Context(), &protocol.RelaySpawnAgent{
		ParentSessionId: web.ID(), ParentNodeId: a.config().NodeID, FromProject: ask.Project, Scope: ask.Other, SeenRemoval: crdtwire.FromHLC(ask.Removed),
		Agent: "claude", Prompt: "work", Folder: ask.Start.Launch.Folder, Launch: ask.Start.Launch.wire(),
	}); err == nil || !strings.Contains(err.Error(), "no longer allows") || len(b.listSessions()) > 0 {
		t.Errorf("%d started, %v", len(b.listSessions()), err)
	}
}

// A start allowed while the agent that asked does not run waits for it: the
// other node starts none for an agent that is not there.
func TestAStartOnAnotherNodeWaitsForItsAgent(t *testing.T) {
	a, b, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	a.sessions.remove(web.ID())
	a.passHeld(ask)
	a.passAllowed()
	a.links.work.Wait()
	if _, notes := inbox(a, web); len(notes) > 0 || len(a.links.get().Asks) != 1 || len(b.listSessions()) > 0 {
		t.Fatalf("told %q, %d started", notes, len(b.listSessions()))
	}
	a.sessions.add(web)
	a.passAllowed()
	a.links.work.Wait()
	if n := len(b.listSessions()); n != 1 || len(a.links.get().Asks) > 0 {
		t.Errorf("%d started, and %+v is left", n, a.links.get().Asks)
	}
}

// What another node answers is final, but for what it may hear of in a moment.
func TestRefusedForGood(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&protocol.CodedError{Message: "remote: unknown agent profile"}, true},
		{permanentPlanError{errors.New("it did not say what it would run")}, true},
		{errRemoteCaller, false},
		{protocol.NodeUnreachable("server", protocol.ReachReply, context.DeadlineExceeded), false},
		{context.DeadlineExceeded, false},
	} {
		if got := refusedForGood(c.err); got != c.want {
			t.Errorf("%v: %v", c.err, got)
		}
	}
}

// A node too old to say what it would run is not asked, and the user neither.
func TestAnOlderNodeStartsNoneOfAnotherProject(t *testing.T) {
	a, _, web, _ := startNodes(t)
	node, err := a.nodeNamed(" server ")
	if err != nil {
		t.Fatal(err)
	}
	node = proto.CloneOf(node)
	node.Revision = protocol.RevisionRemoteProjectStarts - 1
	a.peers.upsert(node)
	_, err = a.spawnProjectAgent(t.Context(), a.projectAgents.peer(web.ID()), spawnAgentArgs{Node: "server", Project: "API", Prompt: "work"})
	if err == nil || !strings.Contains(err.Error(), "newer Mako") || web.Info().GetApproval() != nil {
		t.Errorf("asked: %v", err)
	}
}

// A sandboxed agent, which starts none in another project, is not told of the
// agents there.
func TestASandboxedAgentIsToldNoProfilesElsewhere(t *testing.T) {
	a, _, web, _ := startNodes(t)
	rec, _ := a.savedRecord(web.ID())
	rec.Def.Sandbox = agentspec.SandboxWorkspace
	seedTestRecordWithRun(t, a, *rec, sessionstore.PhaseLive, sessionstore.ExecState{})
	if !a.sandboxed(web.ID()) {
		t.Fatal("not sandboxed")
	}
	if got, err := a.listAgentProfiles(a.projectAgents.peer(web.ID()), listAgentProfilesArgs{Node: "server"}); err == nil {
		t.Errorf("told of %+v", got)
	}
}

// Disabling workspace sync on the caller's node after a remote start was
// approved refuses the start instead of forwarding without revocation tracking.
func TestQueuedRemoteStartRefusedAfterDisablingWorkspaceSync(t *testing.T) {
	a, b, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	setConfig(a, func(c *config.Config) { c.Workspace.Sync = new(false) })
	a.passHeld(ask)
	a.links.work.Wait()
	if n := len(b.listSessions()); n != 0 {
		t.Fatalf("remote start ran after caller disabled workspace sync: %d sessions", n)
	}
	_, notes := inbox(a, web)
	if len(notes) != 1 || !strings.Contains(notes[0], errUnshared.Error()) {
		t.Fatalf("expected unshared note, got %q", notes)
	}
}

// askToStart rejects a mismatched source project key rather than returning
// (zero, false, nil) and looping when the caller moved projects mid-plan.
func TestAskToStartRejectsMismatchedSourceProject(t *testing.T) {
	a, b, web, _ := startNodes(t)
	peer := a.projectAgents.peer(web.ID())
	plan := spawnPlan{
		scope:  b.linkKey(b.folderProject(b.dir)),
		launch: spawnLaunch{Folder: b.dir, Agent: "claude", Node: "server"},
		in:     spawnAgentArgs{Node: b.config().NodeID, Folder: b.dir, Agent: "claude", Prompt: "work"},
	}
	if _, asked, err := a.askToStart(peer, "project:stale-other", plan, "API"); err == nil || asked {
		t.Fatalf("expected error on mismatched source key, got asked=%v err=%v", asked, err)
	}
}

// A wake-up arriving while a pass worker is unwinding (for example after
// errStartAsleep) queues a rerun instead of being silently dropped.
func TestAgentLinksPassRerunsConcurrentWakeup(t *testing.T) {
	a, _, web, _ := startNodes(t)
	ask := allowedStart(t, a, web)
	entered := make(chan struct{})
	release := make(chan struct{})
	runs := 0
	a.links.pass(ask.ID, func(linkAsk) {
		runs++
		if runs == 1 {
			close(entered)
			<-release
		}
	})
	<-entered
	// Simulate launcher.go:601 calling passAllowed while pass #1 is still unwinding.
	a.links.pass(ask.ID, func(linkAsk) {})
	close(release)
	a.links.work.Wait()
	if runs != 2 {
		t.Fatalf("expected queued rerun to execute twice, got %d", runs)
	}
}

// nodeNamed excludes the local node and direct-SSH hosts.
func TestNodeNamedSkipsSelf(t *testing.T) {
	a, _, _, _ := startNodes(t)
	if n, err := a.nodeNamed(a.config().NodeID); err == nil {
		t.Fatalf("nodeNamed matched local node: %+v", n)
	}
}
