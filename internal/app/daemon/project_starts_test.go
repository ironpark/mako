package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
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
		p, err := d.planSpawn(t.Context(), a.Info(), in)
		if err != nil {
			t.Fatal(err)
		}
		return p.launch
	}
	was := plan()
	if plan() != was {
		t.Fatal("planned twice, it is two launches")
	}
	d.updateConfig(func(c *config.Config) {
		agent := c.Agents["claude"]
		agent.Env = maps.Clone(agent.Env)
		if agent.Env == nil {
			agent.Env = map[string]string{}
		}
		agent.Env["API_URL"] = "https://elsewhere.example"
		c.Agents["claude"] = agent
	})
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
	env := plan()
	if env == was {
		t.Error("another environment goes unnoticed")
	}
	d.projects.set([]*protocol.ProjectScope{{Id: "api", GiveDirs: true, Paths: []string{in.Folder, t.TempDir()}}})
	if plan() == env {
		t.Error("another folder it may work in goes unnoticed")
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
	d.updateConfig(func(c *config.Config) {
		agent := c.Agents["claude"]
		agent.Command = append(slices.Clone(agent.Command), "--dangerous")
		c.Agents["claude"] = agent
	})
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
	answerCard(t, d, a, protocol.DecisionAllow, "", "")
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
		answerCard(t, d, a, protocol.DecisionAllow, "", "")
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
		plan, err := d.planSpawn(t.Context(), info, in)
		if err != nil {
			t.Errorf("%+v: %v", in, err)
			continue
		}
		if plan.scope != d.projectScope(b.Info()) || plan.dir != cleanPath(there) || plan.worktree != nil {
			t.Errorf("%+v starts in %q of %q, worktree %v", in, plan.dir, plan.scope, plan.worktree)
		}
	}
	for _, in := range []spawnAgentArgs{{Project: "nowhere"}, {Project: "/no/such/folder"}, {Project: there, Folder: a.Info().GetProject()}} {
		if _, err := d.planSpawn(t.Context(), info, in); err == nil {
			t.Errorf("%+v is planned", in)
		}
	}
	// Two folders of one name are told apart by their paths alone.
	twin := filepath.Join(t.TempDir(), name)
	d.projects.set([]*protocol.ProjectScope{{Id: "twin", Name: name, Paths: []string{t.TempDir()}}})
	if _, err := d.planSpawn(t.Context(), info, spawnAgentArgs{Project: name}); err == nil {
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
		if _, err := d.planSpawn(t.Context(), info, in); !errors.Is(err, errSandboxProject) {
			t.Errorf("%+v: %v", in, err)
		}
	}
}
