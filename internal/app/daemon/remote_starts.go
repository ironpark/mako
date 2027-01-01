package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/meshreach"
	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
)

// An agent starts one in another project on another node as it does on its own
// (project_links.go): the user is asked on the agent's node, and allows what
// the other says it would run (RelayPlanStart). That one starts it only while
// it still would run the same.

// errStartUnheard is a start another node was told of and did not answer: it
// may have been made.
var errStartUnheard = errors.New("its node did not answer")

// spawnElsewhere starts the agent in asks for on another node, in a folder or
// project that is not known to be caller's own, whose scope is given.
func (d *Daemon) spawnElsewhere(ctx context.Context, peer *agentPeer, caller *session.Session, scope string, in spawnAgentArgs) (agentSummary, error) {
	node, err := d.nodeNamed(in.Node)
	if err != nil {
		return agentSummary{}, err
	}
	name := d.nodeName(node.GetId())
	if in.Worktree || strings.TrimSpace(in.Branch) != "" {
		return agentSummary{}, errors.New("isolated worktree spawning is currently supported on the local node only")
	}
	if !d.hasRoute(node.GetId()) {
		return agentSummary{}, fmt.Errorf("node %s is not reachable; ensure both nodes trust each other", name)
	}
	in.Agent = cmp.Or(strings.TrimSpace(in.Agent), caller.Info().GetAgent())
	own, self := d.linkKey(scope), projectNode{ID: node.GetId(), Name: name, Reachable: true}
	older := node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionRemoteProjectStarts
	if older || !d.syncsWorkspace() {
		if in.Project == "" {
			return d.spawnRemoteProjectAgent(ctx, peer, caller, scope, self, node, in) // in a folder of this project, or refused
		}
		if !older {
			return agentSummary{}, errUnshared
		}
		return agentSummary{}, fmt.Errorf("node %s needs a newer Mako daemon (revision %d+) to start agents of another project", name, protocol.RevisionRemoteProjectStarts)
	}
	in.Base = "" // of a worktree, and there is none
	plan, project, err := d.askPlan(ctx, peer.id, own, in)
	if err != nil {
		return agentSummary{}, fmt.Errorf("%s does not start it: %w", name, err)
	}
	if plan.scope == own {
		return d.spawnRemoteProjectAgent(ctx, peer, caller, scope, self, node, plan.in)
	}
	for {
		if err := ctx.Err(); err != nil {
			return agentSummary{}, err
		}
		// Read before the permission is: one taken back from here on is later,
		// and the other node refuses it.
		seen := d.startRemoval(own, plan.scope)
		if d.mayStart(peer.id, own, plan.scope) {
			return d.startElsewhere(ctx, peer.id, own, seen, plan)
		}
		// Not asked, it was allowed meanwhile.
		if held, asked, err := d.askToStart(peer, own, plan, project); asked || err != nil {
			return held, err
		}
	}
}

// permanentPlanError marks a local or malformed planning failure that retrying
// in awaitStart cannot heal.
type permanentPlanError struct{ err error }

func (e permanentPlanError) Error() string { return e.err.Error() }
func (e permanentPlanError) Unwrap() error { return e.err }

// askPlan asks the node in names what it would run for the agent of session
// parent, of project own, and what its user knows the project by.
func (d *Daemon) askPlan(ctx context.Context, parent, own string, in spawnAgentArgs) (plan spawnPlan, project string, err error) {
	ctx, cancel := context.WithTimeout(ctx, relayTimeout)
	defer cancel()
	node, err := d.nodeNamed(in.Node)
	if err != nil {
		return spawnPlan{}, "", permanentPlanError{err}
	}
	planned, err := forward[*protocol.PlannedStart](ctx, d, protocol.TypeRelayPlanStart, &protocol.RelayPlanStart{
		NodeId: node.GetId(), ParentSessionId: parent, ParentNodeId: d.config().NodeID, FromProject: own,
		Project: in.Project, Folder: in.Folder, Agent: in.Agent, Profile: in.Profile,
	})
	if err != nil {
		return spawnPlan{}, "", err
	}
	plan = spawnPlan{in: in, scope: planned.GetProjectKey(), launch: launchOf(planned.GetLaunch())}
	// The key of a pair is made of two with NUL between (workspace.MessageLink).
	if plan.scope == "" || strings.ContainsRune(plan.scope, 0) || plan.launch.Folder == "" || plan.launch.Agent == "" {
		return spawnPlan{}, "", permanentPlanError{errors.New("it did not say what it would run")}
	}
	plan.in.Node, plan.in.Project, plan.in.Folder = node.GetId(), "", plan.launch.Folder
	plan.launch.Node = d.nodeName(node.GetId())
	return plan, cmp.Or(protocol.SanitizeTitleLine(planned.GetProjectName()), plan.launch.Folder), nil
}

// errStartAsleep is a start allowed on another node while the agent that asked
// does not run: that node starts none for it. It waits for the agent.
var errStartAsleep = errors.New("the agent that asked does not run")

// awaitStart waits until the node of ask, a start the user allowed, would make
// it: a daemon just started has yet to hear of it, and it of this one's agents.
// It returns why it would not, as soon as waiting changes nothing.
func (d *Daemon) awaitStart(ctx context.Context, ask linkAsk) (err error) {
	if ask.Start.Args.Node == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, meshAgentWait)
	defer cancel()
	await(ctx, func() bool {
		if !d.runs(ask.Session) {
			err = errStartAsleep
			return true
		}
		if gone := d.mayStill(ask); gone != nil {
			err = gone
			return true
		}
		if !d.hasRoute(ask.Start.Args.Node) {
			err = fmt.Errorf("node %s is not reachable", ask.Start.Launch.Node)
			return false
		}
		now, _, refused := d.askPlan(ctx, ask.Session, ask.Project, ask.Start.Args)
		if refused != nil {
			if err == nil || ctx.Err() == nil { // else it says only that time ran out
				err = refused
			}
			return refusedForGood(refused)
		}
		now.launch.Node = ask.Start.Launch.Node // it may be called another by now
		err = nil
		if now.scope != ask.Other || now.launch != ask.Start.Launch {
			err = errStartChanged
		}
		return true
	})
	return err
}

// refusedForGood reports whether err is a node's answer or permanent local
// refusal that asking again in a moment does not change.
func refusedForGood(err error) bool {
	var perm permanentPlanError
	if errors.As(err, &perm) {
		return true
	}
	return meshreach.Answered(err) && !protocol.HasCode(err, protocol.CodeNodeUnreachable) && !protocol.HasCode(err, protocol.CodeCallerUnknown)
}

// runs reports whether session id runs on this node.
func (d *Daemon) runs(id string) bool {
	s, ok := d.sessions.get(id)
	return ok && s.Info().GetState() == protocol.StateRunning
}

// startRemoval is when the user last took back that agents of from start agents
// in to, as this node knows.
func (d *Daemon) startRemoval(from, to string) crdt.HLC {
	return removedAt(d.workspace.get(false).GetState(), workspace.StartLink(from, to))
}

// startElsewhere has the node of plan start what the user allowed the agent of
// session parent, of project own.
func (d *Daemon) startElsewhere(ctx context.Context, parent, own string, seen crdt.HLC, plan spawnPlan) (agentSummary, error) {
	in := plan.in
	ctx, cancel := context.WithTimeout(ctx, relaySpawnTimeout)
	defer cancel()
	child, err := forward[*protocol.SessionInfo](ctx, d, protocol.TypeRelaySpawnAgent, &protocol.RelaySpawnAgent{
		NodeId: in.Node, ParentSessionId: parent, ParentNodeId: d.config().NodeID,
		FromProject: own, Scope: plan.scope, SeenRemoval: crdtwire.FromHLC(seen), Launch: plan.launch.wire(),
		Agent: in.Agent, Profile: in.Profile, Name: in.Name, Prompt: in.Prompt, Folder: in.Folder,
	})
	if err != nil {
		if _, stage, _, ok := protocol.NodeUnreachableOf(err); ok && stage == protocol.ReachReply || !ok && !meshreach.Answered(err) {
			return agentSummary{}, fmt.Errorf("%w whether it started the agent: %w", errStartUnheard, err)
		}
		return agentSummary{}, fmt.Errorf("%s did not spawn the agent: %w", d.nodeName(in.Node), err)
	}
	return d.adoptRemoteChild(parent, in.Agent, child)
}

// nodeNamed is the other mesh node an agent names, by its ID or name.
func (d *Daemon) nodeNamed(query string) (*protocol.Node, error) {
	query = strings.TrimSpace(query)
	selfID := d.config().NodeID
	var found []*protocol.Node
	for _, n := range d.nodesForPeer() {
		if n.GetId() == selfID || isSSHNodeID(n.GetId()) {
			continue
		}
		if n.GetId() == query {
			return n, nil
		}
		if strings.EqualFold(n.GetName(), query) {
			found = append(found, n)
		}
	}
	if exact := slices.DeleteFunc(slices.Clone(found), func(n *protocol.Node) bool { return n.GetName() != query }); len(exact) == 1 {
		found = exact
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("unknown node %q; use list_agents to see other nodes", query)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("node name %q is ambiguous; pass the node_id instead", query)
}

func (d *Daemon) hasRoute(node string) bool { return d.routing()[node].Hops > 0 }

// launchOf and wire are a spawnLaunch as another node is told of it, but for
// the worktree, which is made on the agent's own node alone.
func launchOf(l *protocol.StartLaunch) spawnLaunch {
	return spawnLaunch{
		Folder: l.GetFolder(), Agent: l.GetAgent(), Profile: l.GetProfile(), Model: l.GetModel(), Effort: l.GetEffort(),
		Yolo: l.GetYolo(), Sandbox: l.GetSandbox(), Command: l.GetCommand(),
	}
}

func (l spawnLaunch) wire() *protocol.StartLaunch {
	return &protocol.StartLaunch{
		Folder: l.Folder, Agent: l.Agent, Profile: l.Profile, Model: l.Model, Effort: l.Effort,
		Yolo: l.Yolo, Sandbox: l.Sandbox, Command: l.Command,
	}
}

func (d *Daemon) handleRelayPlanStart(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypePlannedStart, func(req *protocol.RelayPlanStart) (*protocol.PlannedStart, error) {
		return d.planRelayedStart(ctx, req)
	})
}

// planRelayedStart tells another node what its agent would start here. It
// starts nothing.
func (d *Daemon) planRelayedStart(ctx context.Context, req *protocol.RelayPlanStart) (*protocol.PlannedStart, error) {
	parent, err := d.remoteCaller(strings.TrimSpace(req.GetParentSessionId()), strings.TrimSpace(req.GetParentNodeId()))
	if err != nil {
		return nil, err
	}
	if err := checkFromProject(parent, req.GetFromProject()); err != nil {
		return nil, err
	}
	plan, err := d.planRelayedSpawn(spawnAgentArgs{
		Project: strings.TrimSpace(req.GetProject()), Folder: strings.TrimSpace(req.GetFolder()), Agent: strings.TrimSpace(req.GetAgent()), Profile: req.GetProfile(),
	})
	if err != nil {
		return nil, err
	}
	key := d.linkKey(plan.scope)
	if key != req.GetFromProject() && !d.syncsWorkspace() {
		return nil, errUnshared
	}
	if err := d.planLaunch(ctx, &plan); err != nil {
		return nil, err
	}
	return &protocol.PlannedStart{
		ProjectKey: key, ProjectName: d.projectName(&protocol.SessionInfo{Project: plan.dir}), Launch: plan.launch.wire(),
	}, nil
}

// checkFromProject refuses a start for parent, an agent of another node, that is
// not said to be in project from.
func checkFromProject(parent *protocol.SessionInfo, from string) error {
	// The key of a pair is made of two with NUL between (workspace.MessageLink).
	if from == "" || strings.ContainsRune(from, 0) || parent.GetAgentProject().GetKey() != from {
		return errRemoteCaller
	}
	return nil
}

// takeRelayedStart takes the word of the node of parent that the user lets it
// start an agent here, of another project, unless that was taken back since as
// far as that node knew.
func (d *Daemon) takeRelayedStart(parent *protocol.SessionInfo, req *protocol.RelaySpawnAgent) error {
	if !d.syncsWorkspace() {
		return errUnshared
	}
	from, to := req.GetFromProject(), req.GetScope()
	if err := checkFromProject(parent, from); err != nil {
		return err
	}
	if from == to || strings.ContainsRune(to, 0) {
		return errors.New("not another project")
	}
	if d.startRemoval(from, to).After(crdtwire.ToHLC(req.GetSeenRemoval()), workspace.StartLink(from, to)) {
		return errors.New("the user no longer allows agents of that project to be started from there")
	}
	return nil
}
