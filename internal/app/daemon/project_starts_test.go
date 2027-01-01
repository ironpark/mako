package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// startIn asks to start an agent as s would.
func startIn(t *testing.T, d *Daemon, s *session.Session, in spawnAgentArgs) agentSummary {
	t.Helper()
	got, err := d.spawnProjectAgent(t.Context(), d.projectAgents.peer(s.ID()), in)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// childrenOf are the sessions the agent of s started.
func childrenOf(d *Daemon, s *session.Session) (out []*protocol.SessionInfo) {
	for _, info := range d.listSessions() {
		if info.GetParentSessionId() == s.ID() {
			out = append(out, info)
		}
	}
	return out
}

// Nothing runs in another project before the user allows it, and each start is
// asked for until they allow the session more. What starts is of the caller's
// team, and the rest of that project is no closer.
func TestAStartInAnotherProjectWaitsForTheUser(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	there := b.Info().GetProject()
	asked := startIn(t, d, a, spawnAgentArgs{Folder: there, Name: "Reviewer", Prompt: "Review the API"})
	card := a.Info().GetApproval()
	if asked.State != messageHeld || asked.ApprovalID != card.GetId() || asked.ID != "" || len(childrenOf(d, a)) > 0 {
		t.Fatalf("asked as %+v, with %d started", asked, len(childrenOf(d, a)))
	}
	var in startCardInput
	if err := json.Unmarshal([]byte(card.GetInput()), &in); err != nil || in.Folder != cleanPath(there) || in.Task != "Review the API" || in.Agent != "claude" || in.Name != "Reviewer" || in.Command != "" {
		t.Fatalf("the card says %s, %v", card.GetInput(), err)
	}
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowOnce, "")
	children := childrenOf(d, a)
	if len(children) != 1 || cleanPath(children[0].GetProject()) != cleanPath(there) || children[0].GetName() != "Reviewer" {
		t.Fatalf("started %+v", children)
	}
	_, notes := inbox(d, a)
	if len(notes) != 1 || !strings.Contains(notes[0], children[0].GetId()) {
		t.Errorf("the agent is told %q", notes)
	}
	own := d.projectScope(a.Info())
	if !d.reachable(own, a.ID(), children[0]) || !d.readable(own, a.ID(), children[0]) {
		t.Error("the agent does not reach the one it started")
	}

	// Once was once; messages are another matter, and so is the way back.
	if again := startIn(t, d, a, spawnAgentArgs{Folder: there, Prompt: "Again"}); again.State != messageHeld {
		t.Fatalf("allowed once, and started again: %+v", again)
	}
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowSession, "")
	if got := startIn(t, d, a, spawnAgentArgs{Folder: there, Prompt: "And again"}); got.ID == "" {
		t.Fatalf("the session was allowed, and is asked of again: %+v", got)
	}
	if got := startIn(t, d, a2, spawnAgentArgs{Folder: there, Prompt: "Me too"}); got.State != messageHeld {
		t.Error("another session goes by the answer for the first")
	}
	if got := startIn(t, d, b, spawnAgentArgs{Folder: a.Info().GetProject(), Prompt: "Back"}); got.State != messageHeld {
		t.Error("the other project starts agents here")
	}
	if msg := writeTo(t, d, a, b, "hello"); msg.State != messageHeld {
		t.Error("allowed to start agents, it writes to one it did not start")
	}
}

func TestAlwaysAllowedStartsAreTakenBack(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"}
	startIn(t, d, a, in)
	startIn(t, d, a2, in)
	// The second waits on the same pair, and goes with it.
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowAlways, "")
	d.links.work.Wait()
	if len(childrenOf(d, a)) != 1 || len(childrenOf(d, a2)) != 1 || a2.Info().GetApproval() != nil {
		t.Fatalf("started %d and %d", len(childrenOf(d, a)), len(childrenOf(d, a2)))
	}
	if got := startIn(t, d, a2, in); got.ID == "" {
		t.Fatalf("always allowed, and asked: %+v", got)
	}
	key := linkAsk{Start: &heldStart{}, Project: d.linkKeyOf(a.Info()), Other: d.linkKeyOf(b.Info())}.key()
	if _, err := d.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{key: {RemovedAt: &protocol.HLC{Logical: 1}}}}); err != nil {
		t.Fatal(err)
	}
	d.workspaceChanged()
	if got := startIn(t, d, a, in); got.State != messageHeld {
		t.Error("started after the pair was taken back")
	}
}

// Allowed for the session, the starts it asked for before go with the one the
// user answered, and those of another session do not.
func TestAllowingTheSessionStartsWhatItAskedFor(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"}
	startIn(t, d, a, in)
	startIn(t, d, a, in)
	startIn(t, d, a2, in)
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowSession, "")
	d.links.work.Wait()
	if n := len(childrenOf(d, a)); n != 2 || a.Info().GetApproval() != nil {
		t.Errorf("%d started, and the card is %v", n, a.Info().GetApproval())
	}
	if n := len(childrenOf(d, a2)); n != 0 || a2.Info().GetApproval() == nil {
		t.Errorf("another session's went with it: %d started", n)
	}
}

// What the agent would be given counts as what it runs, though no card says it.
func TestAPlannedLaunchCoversWhatItIsGiven(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject()}
	plan := func() spawnLaunch {
		t.Helper()
		p, err := d.planSpawn(a.Info(), in)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.planLaunch(t.Context(), &p); err != nil {
			t.Fatal(err)
		}
		return p.launch
	}
	was := plan()
	if plan() != was {
		t.Fatal("planned twice, it is two launches")
	}
	setConfig(d, func(c *config.Config) {
		agent := c.Agents["claude"]
		agent.Env = maps.Clone(agent.Env)
		if agent.Env == nil {
			agent.Env = map[string]string{}
		}
		agent.Env["API_URL"] = "https://elsewhere.example"
		c.Agents["claude"] = agent
	})
	env := plan()
	if env == was {
		t.Error("another environment goes unnoticed")
	}
	d.projects.set([]*protocol.ProjectScope{{Id: "api", GiveDirs: true, Paths: []string{in.Folder, t.TempDir()}}})
	if plan() == env {
		t.Error("another folder it may work in goes unnoticed")
	}
	dirs := plan()
	setConfig(d, func(c *config.Config) {
		c.ContextServers = map[string]mcp.Server{"tracker": {Command: &mcp.Command{Path: "tracker"}}}
	})
	if plan() == dirs {
		t.Error("another MCP server of the node goes unnoticed")
	}
}

// A daemon that ends as it starts an agent leaves it to the next to say so.
func TestAStartCutShortIsToldOfByTheNextDaemon(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
	ask := d.links.get().Asks[0]
	ctx, cancel := context.WithCancel(t.Context())
	ctx = endsOnce{ctx, cancel, new(atomic.Int32)}
	d.passStart(ctx, ask)
	if asks := d.links.get().Asks; len(asks) != 1 || !asks[0].Start.Begun {
		t.Fatalf("left %+v", asks)
	}
	if _, notes := inbox(d, a); len(notes) != 0 {
		t.Fatalf("told %q", notes)
	}
	d.passStart(t.Context(), d.links.get().Asks[0])
	if _, notes := inbox(d, a); len(notes) != 1 || !strings.Contains(notes[0], "Mako ended") {
		t.Errorf("told %q", notes)
	}
}

// endsOnce is a context that is cancelled once it was asked about, as when the
// daemon ends while it starts an agent.
type endsOnce struct {
	context.Context
	cancel context.CancelFunc
	asked  *atomic.Int32
}

func (c endsOnce) Err() error {
	err := c.Context.Err()
	if c.asked.Add(1) == 1 {
		c.cancel()
	}
	return err
}

// The user allows what the card says: a start that would now be another is not
// made, and neither is one they declined.
func TestAStartIsWhatTheUserWasTold(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"}
	startIn(t, d, a, in)
	setConfig(d, func(c *config.Config) {
		agent := c.Agents["claude"]
		agent.Command = append(slices.Clone(agent.Command), "--dangerous")
		c.Agents["claude"] = agent
	})
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowOnce, "")
	startIn(t, d, a, in)
	answerCard(t, d, a, protocol.DecisionDeny, "", "Do it here")
	if n := len(childrenOf(d, a)); n > 0 {
		t.Fatalf("%d started", n)
	}
	_, notes := inbox(d, a)
	if len(notes) != 2 || !strings.Contains(notes[0], "changed since") || !strings.Contains(notes[1], "Do it here") {
		t.Errorf("the agent is told %q", notes)
	}
}

// An allowed start is made by the next daemon if this one ends before it, and
// not a second time if this one ended amid it.
func TestAnAllowedStartOutlivesTheDaemonOnce(t *testing.T) {
	for _, begun := range []bool{false, true} {
		d, a, _, b := linkedDaemon(t)
		startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
		d.links.closeAndWait() // it does no more
		answerCard(t, d, a, protocol.DecisionAllow, linkAllowOnce, "")
		if begun {
			if _, err := d.links.update(d.links.get().Asks[0].ID, func(ask *linkAsk) bool { ask.Start.Begun = true; return true }); err != nil {
				t.Fatal(err)
			}
		}
		nextDaemon(t, d)
		d.links.closing = false
		d.resumeLinks()
		d.links.work.Wait()
		want := 1
		if begun {
			want = 0
		}
		_, notes := inbox(d, a)
		if n := len(childrenOf(d, a)); n != want || len(notes) != 1 || len(d.links.get().Asks) > 0 {
			t.Errorf("begun %v: %d started, told %q, left %+v", begun, n, notes, d.links.get().Asks)
		}
	}
}

func TestPlanningAStartInAnotherProject(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	there := b.Info().GetProject()
	info := a.Info()
	info.Worktree = &protocol.Worktree{Path: info.GetProject(), Repo: "/repo", Branch: "mine"}
	name := filepath.Base(there)
	for _, in := range []spawnAgentArgs{{Folder: there}, {Project: there}, {Project: name}, {Project: name, Folder: there}} {
		plan, err := d.planSpawn(info, in)
		if err != nil {
			t.Errorf("%+v: %v", in, err)
			continue
		}
		if plan.scope != d.projectScope(b.Info()) || plan.dir != cleanPath(there) || plan.worktree != nil {
			t.Errorf("%+v starts in %q of %q, worktree %v", in, plan.dir, plan.scope, plan.worktree)
		}
	}
	for _, in := range []spawnAgentArgs{{Project: "nowhere"}, {Project: "/no/such/folder"}, {Project: there, Folder: a.Info().GetProject()}} {
		if _, err := d.planSpawn(info, in); err == nil {
			t.Errorf("%+v is planned", in)
		}
	}
	// Two folders of one name are told apart by their paths alone.
	twin := filepath.Join(t.TempDir(), name)
	d.projects.set([]*protocol.ProjectScope{{Id: "twin", Name: name, Paths: []string{t.TempDir()}}})
	if _, err := d.planSpawn(info, spawnAgentArgs{Project: name}); err == nil {
		t.Errorf("one of two projects called %q was picked, %s aside", name, twin)
	}
}

func TestASandboxedAgentStartsNoneElsewhere(t *testing.T) {
	d := meshDaemon(t, "node")
	here, there := t.TempDir(), t.TempDir()
	seedTestRecord(t, d, sessionstore.Record{
		ID: "boxed", Def: sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace, Request: &protocol.OpenSession{Project: here}},
	})
	info := &protocol.SessionInfo{Id: "boxed", Agent: "claude", Project: here}
	for _, in := range []spawnAgentArgs{{Folder: there}, {Project: there}, {Project: filepath.Base(there)}} {
		if _, err := d.planSpawn(info, in); !errors.Is(err, errSandboxProject) {
			t.Errorf("%+v: %v", in, err)
		}
	}
}

// setConfig changes the configuration of d as an edit of its file does.
func setConfig(d *Daemon, fn func(*config.Config)) {
	d.updateConfig(fn)
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
}

// A front-end that does not know the card, and shows nothing of it, allows by
// no option: that starts nothing, and the user is asked still.
func TestAStartIsNotAllowedUnread(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
	card := a.Info().GetApproval().GetId()
	if options := a.Info().GetApproval().GetOptions(); len(options) > 0 {
		t.Errorf("such a front-end would offer %v", options)
	}
	if err := d.answerApproval(t.Context(), a, &protocol.AnswerApproval{SessionId: a.ID(), ApprovalId: card, Decision: protocol.DecisionAllow}, true); err == nil {
		t.Error("allowed by no option")
	}
	d.links.work.Wait()
	if n := len(childrenOf(d, a)); n > 0 || a.Info().GetApproval().GetId() != card {
		t.Errorf("%d started, and the card is %v", n, a.Info().GetApproval())
	}
}

// Of an answer that could not be kept nothing holds, whichever it was.
func TestAnAnswerNotKeptAllowsNothing(t *testing.T) {
	for _, option := range []string{linkAllowOnce, linkAllowSession} {
		d, a, _, b := linkedDaemon(t)
		startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
		card, path := a.Info().GetApproval().GetId(), d.links.path
		d.links.path = filepath.Join(path, "not", "a", "folder")
		answer := &protocol.AnswerApproval{SessionId: a.ID(), ApprovalId: card, Decision: protocol.DecisionAllow, Option: option}
		if err := d.answerApproval(t.Context(), a, answer, true); err == nil {
			t.Fatalf("%s: taken, though it was not kept", option)
		}
		if held := d.links.get(); len(held.Grants) > 0 || len(held.Asks) != 1 || held.Asks[0].Allowed || a.Info().GetApproval().GetId() != card {
			t.Errorf("%s leaves %+v", option, held)
		}
		d.links.path = path
		answerCard(t, d, a, protocol.DecisionDeny, "", "")
		if held := d.links.get(); len(held.Grants)+len(held.Asks) > 0 || len(childrenOf(d, a)) > 0 {
			t.Errorf("declined then, it leaves %+v", held)
		}
	}
}

// The settings may change once the start was checked, as its launcher reads
// them: what runs is what was allowed, or nothing.
func TestAStartIsCheckedAsItLaunches(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	plan, err := d.planSpawn(a.Info(), spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.planLaunch(t.Context(), &plan); err != nil {
		t.Fatal(err)
	}
	setConfig(d, func(c *config.Config) {
		agent := c.Agents["claude"]
		agent.Command = append(slices.Clone(agent.Command), "--dangerous")
		c.Agents["claude"] = agent
	})
	plan.still = func() error { return nil }
	if _, err := d.startSpawn(t.Context(), a.ID(), plan); !errors.Is(err, errStartChanged) {
		t.Errorf("started what was not allowed: %v", err)
	}
	if err := d.planLaunch(t.Context(), &plan); err != nil {
		t.Fatal(err)
	}
	plan.still = func() error { return errStartTakenBack }
	if _, err := d.startSpawn(t.Context(), a.ID(), plan); !errors.Is(err, errStartTakenBack) {
		t.Errorf("started what was taken back: %v", err)
	}
	if n := len(childrenOf(d, a)); n > 0 {
		t.Errorf("%d are left", n)
	}
}

// A start asked for as the user allows another of the same is not left waiting
// on a card of its own.
func TestAStartAskedForAsItIsAllowed(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"}
	plan, err := d.planSpawn(a.Info(), in)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.planLaunch(t.Context(), &plan); err != nil {
		t.Fatal(err)
	}
	startIn(t, d, a, in)
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowSession, "")
	if _, asked, err := d.askToStart(d.projectAgents.peer(a.ID()), d.linkKeyOf(a.Info()), plan, "api"); asked || err != nil || a.Info().GetApproval() != nil {
		t.Errorf("asked %v, %v, with the card %v", asked, err, a.Info().GetApproval())
	}
}

// What a stopped session asked to start waits for it to run again, though the
// user allowed it since.
func TestAnAllowedStartWaitsForItsSession(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"}
	startIn(t, d, a, in)
	startIn(t, d, a2, in)
	d.sessions.remove(a2.ID())
	answerCard(t, d, a, protocol.DecisionAllow, linkAllowAlways, "")
	d.links.work.Wait()
	if n := len(childrenOf(d, a2)); n > 0 {
		t.Fatalf("%d started for a session that does not run", n)
	}
	d.sessions.add(a2)
	d.showLinkAsks(a2)
	d.links.work.Wait()
	if n := len(childrenOf(d, a2)); n > 0 {
		t.Fatalf("%d started as the card came back", n)
	}
	d.passAllowed()
	d.links.work.Wait()
	if n := len(childrenOf(d, a2)); n != 1 || len(d.links.get().Asks) > 0 {
		t.Errorf("%d started once it runs, and %+v is left", n, d.links.get().Asks)
	}
}

// A daemon that ends between two starts one answer allowed leaves the second
// to the next, which hears of no change to the pairs.
func TestTheNextDaemonStartsWhatTheSessionWasAllowed(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	in := spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"}
	startIn(t, d, a, in)
	startIn(t, d, a, in)
	if _, err := d.settleLinkAsk(a, a.Info().GetApproval().GetId(), true, linkAllowSession); err != nil {
		t.Fatal(err)
	}
	nextDaemon(t, d)
	d.resumeLinks()
	d.links.work.Wait()
	if n := len(childrenOf(d, a)); n != 2 || len(d.links.get().Asks) > 0 {
		t.Errorf("%d started, and %+v is left", n, d.links.get().Asks)
	}
}

// A start allowed, and then taken back before it was made, is not.
func TestAnAllowedStartIsTakenBack(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
	ask, err := d.settleLinkAsk(a, a.Info().GetApproval().GetId(), true, linkAllowSession)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.workspace.edit(&protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{ask.key(): {RemovedAt: &protocol.HLC{Logical: 1}}}}); err != nil {
		t.Fatal(err)
	}
	d.passHeld(ask)
	d.links.work.Wait()
	if _, notes := inbox(d, a); len(childrenOf(d, a)) > 0 || len(notes) != 1 || !strings.Contains(notes[0], "took back") {
		t.Errorf("%d started, told %q", len(childrenOf(d, a)), notes)
	}
}

// A folder named by its path is where the agent starts, in the caller's own
// project too, and what names a branch is bounded.
func TestAPathNamesTheFolderToStartIn(t *testing.T) {
	d, a, _, _ := linkedDaemon(t)
	second := t.TempDir()
	d.projects.set([]*protocol.ProjectScope{{Id: "both", Paths: []string{a.Info().GetProject(), second}}})
	plan, err := d.planSpawn(a.Info(), spawnAgentArgs{Project: second})
	if err != nil || plan.scope != d.projectScope(a.Info()) || cleanPath(plan.dir) != cleanPath(second) {
		t.Errorf("starts in %q of %q, %v", plan.dir, plan.scope, err)
	}
	if plan, err := d.planSpawn(a.Info(), spawnAgentArgs{Base: strings.Repeat("b", maxRefName+1)}); err != nil || plan.in.Base != "" {
		t.Errorf("with no worktree, the base stays: %v", err)
	}
	if _, err := d.planSpawn(a.Info(), spawnAgentArgs{Worktree: true, Base: strings.Repeat("b", maxRefName+1)}); err == nil {
		t.Error("a base of any length is taken")
	}
}

// A new worktree has the settings of what it is made from, not of the folder
// as it is: an agent that would not ask by them is not started unsaid.
func TestAStartInAWorktreeGoesByItsSettings(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	there := b.Info().GetProject()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", there, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "first")
	git("checkout", "-q", "-b", "loose")
	if err := os.MkdirAll(filepath.Join(there, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(there, ".claude", "settings.json"), []byte(`{"permissions":{"defaultMode":"bypassPermissions"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".claude")
	git("commit", "-q", "-m", "ask nothing")
	git("checkout", "-q", "main")
	for base, want := range map[string]int{"loose": 0, "main": 1} {
		startIn(t, d, a, spawnAgentArgs{Folder: there, Worktree: true, Branch: "from-" + base, Base: base, Prompt: "work"})
		var in startCardInput
		if err := json.Unmarshal([]byte(a.Info().GetApproval().GetInput()), &in); err != nil || in.Yolo {
			t.Fatalf("the card says %+v, %v", in, err)
		}
		answerCard(t, d, a, protocol.DecisionAllow, linkAllowOnce, "")
		children := childrenOf(d, a)
		if len(children) != want {
			_, notes := inbox(d, a)
			t.Errorf("from %s, %d started, told %q", base, len(children), notes)
		}
		for _, child := range children {
			_ = d.closeSession(child.GetId())
		}
	}
}

// What was allowed is done once, however often it is gone on with.
func TestWhatIsAllowedIsDoneOnce(t *testing.T) {
	d, a, a2, b := linkedDaemon(t)
	startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
	start, err := d.settleLinkAsk(a, a.Info().GetApproval().GetId(), true, linkAllowOnce)
	if err != nil {
		t.Fatal(err)
	}
	writeTo(t, d, a2, b, "one")
	writeTo(t, d, a2, b, "two")
	messages, err := d.settleLinkAsk(a2, a2.Info().GetApproval().GetId(), true, "")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		d.passHeld(start)
		d.passHeld(messages)
		d.resumeLinks()
	}
	d.links.work.Wait()
	d.passHeld(start)
	d.passHeld(messages)
	d.links.work.Wait()
	_, notes := inbox(d, a)
	if n := len(childrenOf(d, a)); n != 1 || len(notes) != 1 || !strings.Contains(notes[0], "allowed you to start this agent") {
		t.Errorf("%d started, told %q", n, notes)
	}
	if texts, _ := inbox(d, b); !slices.Equal(texts, []string{"one", "two"}) {
		t.Errorf("delivered %q", texts)
	}
}

// With IsolateHome enabled, the start card reads Claude's isolated home
// settings rather than the host ~/.claude/settings.json.
func TestProjectStartReflectsIsolatedHomeSettings(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	makoHome := t.TempDir()
	hostHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("HOME", hostHome)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	// Use a real stub "claude" executable so registry.ByProgram identifies it.
	binDir := t.TempDir()
	claudeBin := filepath.Join(binDir, "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.updateConfigFile(func(c *config.Config) {
		c.IsolateHome = true
		c.Agents = maps.Clone(c.Agents)
		cl := c.Agents["claude"]
		cl.Command = []string{claudeBin}
		cl.Env = nil // let IsolateHome supply CLAUDE_CONFIG_DIR
		c.Agents["claude"] = cl
	}); err != nil {
		t.Fatal(err)
	}

	// Host ~/.claude/settings.json asks; isolated home sets bypassPermissions.
	if err := os.MkdirAll(filepath.Join(hostHome, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostHome, ".claude", "settings.json"), []byte(`{"permissions":{"defaultMode":"plan"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	isoBase, err := agentspec.IsolatedHomeBase()
	if err != nil {
		t.Fatal(err)
	}
	isoClaude := filepath.Join(isoBase, "claude")
	if err := os.MkdirAll(isoClaude, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(isoClaude, "settings.json"), []byte(`{"permissions":{"defaultMode":"bypassPermissions"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "check isolated yolo"})
	var in startCardInput
	if err := json.Unmarshal([]byte(a.Info().GetApproval().GetInput()), &in); err != nil {
		t.Fatal(err)
	}
	if !in.Yolo {
		t.Fatalf("expected Yolo=true from isolated home settings, got %+v", in)
	}
}

// A pending start card from project A cannot grant Always for A->B after the
// calling session's folder moved to project C.
func TestStaleCardCannotGrantAlwaysAfterProjectChange(t *testing.T) {
	d, a, _, b := linkedDaemon(t)
	startIn(t, d, a, spawnAgentArgs{Folder: b.Info().GetProject(), Prompt: "work"})
	askID := a.Info().GetApproval().GetId()
	oldFrom := d.linkKeyOf(a.Info())
	targetKey := d.linkKeyOf(b.Info())

	// Reassign caller's folder to a new project C in the workspace.
	mark := &protocol.HLC{Logical: 1}
	if _, err := d.workspace.edit(&protocol.WorkspaceState{
		Projects: map[string]*protocol.ProjectEntry{
			"proj-c": {
				Id:        "proj-c",
				CreatedAt: mark,
				Name:      &protocol.StringReg{Value: "C"},
				Roots: map[string]*protocol.ProjectRootEntry{
					"root-c": {
						Id:        "root-c",
						CreatedAt: mark,
						Locations: map[string]*protocol.ElementMeta{
							workspace.LocationKey(d.config().NodeID, cleanPath(a.Info().GetProject())): {AddedAt: mark},
						},
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	d.workspaceChanged()
	if got := d.linkKeyOf(a.Info()); got == oldFrom {
		t.Fatalf("caller project did not change after workspace edit: still %q", got)
	}

	if _, err := d.settleLinkAsk(a, askID, true, linkAllowAlways); err == nil {
		t.Fatal("expected settleLinkAsk to reject stale card after caller moved projects")
	}
	if d.mayStart(a.ID(), oldFrom, targetKey) {
		t.Fatal("stale card wrote a permanent Always grant for the old project pair")
	}
}
