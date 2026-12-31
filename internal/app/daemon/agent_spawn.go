package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Protocol-driven agents receive the startup prompt after their session opens.
func usesProtocolPrompt(a agentspec.Agent) bool {
	return a.IsACP() || strings.EqualFold(strings.TrimSpace(a.Protocol), agentspec.ProtocolOMPRPC)
}

// spawnPrompter is how a spawned session of a, which must be Launchable,
// gets its task: nil for one prompted over its protocol once its session
// opens, else its driver's startup prompt flags. It fails for an agent that
// can't take Mako's MCP tools or a startup prompt.
func spawnPrompter(a agentspec.Agent) (agent.Prompter, error) {
	if usesProtocolPrompt(a) {
		return nil, nil
	}
	driver, ok := agentreg.ByProgram(a.Command[0])
	if !ok {
		return nil, errors.New("this agent cannot receive Mako MCP tools")
	}
	if _, ok := driver.Driver.(agent.Servers); !ok {
		return nil, errors.New("this agent cannot receive Mako MCP tools")
	}
	prompter, ok := driver.Driver.(agent.Prompter)
	if !ok {
		return nil, errors.New("this agent has no interactive startup prompt")
	}
	return prompter, nil
}

// spawnable reports whether sessions of a can be spawned for another agent.
func spawnable(a agentspec.Agent) bool {
	if !a.Launchable() {
		return false
	}
	_, err := spawnPrompter(a)
	return err == nil
}

// unconfinableReason is why no session of a's profile ("" for none) can be
// started, whatever starts it (agentspec.Agent.Confinable), or "".
func unconfinableReason(a agentspec.Agent, profile string) string {
	if a.Confinable(profile) {
		return ""
	}
	return agentspec.ErrSandboxEndpoint.Error()
}

// sessionlessReason is why no session of a's profile ("" for none) can be
// started on this daemon, as checkLaunch refuses one, or "": one that
// can't be confined, or one reached at its endpoint without a core here.
func (d *Daemon) sessionlessReason(a agentspec.Agent, profile string) string {
	if reason := unconfinableReason(a, profile); reason != "" {
		return reason
	}
	if a.IsRemoteACP() && d.coreBinary == "" {
		return errEndpointSessionCore.Error()
	}
	return ""
}

// errSpawnFolderEndpoint is why an agent reached at an ACP endpoint off this
// machine cannot be spawned into a folder or worktree: it can't see them.
var errSpawnFolderEndpoint = errors.New("this agent is reached at an ACP endpoint that does not share this machine's filesystem (only a Unix socket or a literal loopback address such as 127.0.0.1 does), so it cannot work in a folder or worktree of it; spawn it without folder, worktree or branch")

type pickedFolderKey struct{}

// pickingFolder marks a start whose requester picked its working folder: an
// explicit folder, or a new worktree (spawn_agent's folder, worktree or
// branch). Such a start is refused for an agent that can't see the folder.
func pickingFolder(ctx context.Context) context.Context {
	return context.WithValue(ctx, pickedFolderKey{}, true)
}

// checkSpawnFolder fails when a start of launch picks a working folder of
// this machine (pickingFolder) for an agent that can't see it. Starting a
// session checks it on the launch it starts, before any worktree is made.
func checkSpawnFolder(ctx context.Context, launch agentspec.Launch) error {
	if picked, _ := ctx.Value(pickedFolderKey{}).(bool); picked && launch.IsRemoteACP() && !launch.ACP.LocalEndpoint() {
		return errSpawnFolderEndpoint
	}
	return nil
}

func (d *Daemon) requireACPBridge(id string) (*acpbridge.Bridge, error) {
	b := d.acpBridge(id)
	if b == nil {
		return nil, fmt.Errorf("ACP session %q is not connected", id)
	}
	return b, nil
}

func (d *Daemon) sendSpawnPrompt(child *session.Session, prompt string) error {
	if child.Info().GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		b, err := d.requireOMPRPCBridge(child.ID())
		if err != nil {
			return err
		}
		return b.prompt(d.ctx, prompt)
	}
	if b := d.acpBridge(child.ID()); b != nil {
		return b.SendPrompt(d.ctx, prompt)
	}
	if child.IsHeadless() {
		_, err := d.requireACPBridge(child.ID())
		return err
	}
	return nil
}

func (d *Daemon) availableAgents() []availableAgent {
	configured := d.agents()
	var out []availableAgent
	// What an agent may spawn: those this node offers, installed or on.
	for _, name := range agentspec.Offered(configured) {
		a, _ := agentspec.Lookup(name, configured)
		if !spawnable(a) {
			continue
		}
		reason := d.sessionlessReason(a, "")
		available := availableAgent{Name: name, Spawnable: reason == "" && a.AgentAllowed() && d.agentMCPEnabled(nil), Reason: reason, Profiles: []availableProfile{}}
		for _, p := range a.Profiles {
			reason := d.sessionlessReason(a, p.Name)
			available.Profiles = append(available.Profiles, availableProfile{
				Name: p.Name, Description: p.Description, Spawnable: reason == "" && p.EffectiveAgentAllowed(a) && d.agentMCPEnabled(p.ContextServers), Reason: reason,
			})
		}
		out = append(out, available)
	}
	return out
}

func (d *Daemon) spawnablePresets() []spawnablePreset {
	configured := d.agents()
	out := []spawnablePreset{}
	for _, name := range agentspec.Offered(configured) {
		a, _ := agentspec.Lookup(name, configured)
		if !spawnable(a) {
			continue
		}
		if d.sessionlessReason(a, "") == "" && a.AgentAllowed() && d.agentMCPEnabled(nil) {
			out = append(out, spawnablePreset{
				Agent:  name,
				Target: agentspec.Target(name, ""),
				Model:  a.Model,
				Effort: a.Effort,
				Yolo:   a.EffectiveYolo(name),
			})
		}
		for _, p := range a.Profiles {
			if d.sessionlessReason(a, p.Name) != "" || !p.EffectiveAgentAllowed(a) || !d.agentMCPEnabled(p.ContextServers) {
				continue
			}
			out = append(out, spawnablePreset{
				Agent:       name,
				Profile:     p.Name,
				Target:      agentspec.Target(name, p.Name),
				Description: p.Description,
				Model:       cmp.Or(p.Model, a.Model),
				Effort:      cmp.Or(p.Effort, a.Effort),
				Yolo:        p.EffectiveYolo(name, a),
			})
		}
	}
	return out
}

func remoteAvailableAgents(node *protocol.Node) []availableAgent {
	if node == nil {
		return nil
	}
	var out []availableAgent
	for _, ai := range node.GetAgents() {
		if ai.GetName() == "" || ai.GetName() == agentspec.ShellName {
			continue
		}
		profiles := make([]availableProfile, 0, len(ai.GetProfileDetails()))
		hasSpawnableProfile := false
		for _, p := range ai.GetProfileDetails() {
			if p.GetSpawnable() {
				hasSpawnableProfile = true
			}
			profiles = append(profiles, availableProfile{
				Name:        p.GetName(),
				Description: p.GetDescription(),
				Spawnable:   p.GetSpawnable(),
			})
		}
		if !ai.GetSpawnable() && !hasSpawnableProfile && len(profiles) == 0 {
			continue
		}
		out = append(out, availableAgent{
			Name:      ai.GetName(),
			Spawnable: ai.GetSpawnable(),
			Profiles:  profiles,
		})
	}
	return out
}

func remoteSpawnablePresets(node *protocol.Node) []spawnablePreset {
	if node == nil {
		return nil
	}
	out := []spawnablePreset{}
	for _, ai := range node.GetAgents() {
		name := ai.GetName()
		if name == "" || name == agentspec.ShellName {
			continue
		}
		if ai.GetSpawnable() {
			out = append(out, spawnablePreset{
				Agent:  name,
				Target: agentspec.Target(name, ""),
				Yolo:   ai.GetYolo(),
			})
		}
		for _, p := range ai.GetProfileDetails() {
			if !p.GetSpawnable() {
				continue
			}
			out = append(out, spawnablePreset{
				Agent:       name,
				Profile:     p.GetName(),
				Target:      agentspec.Target(name, p.GetName()),
				Description: p.GetDescription(),
				Model:       p.GetModel(),
				Effort:      p.GetEffort(),
				Yolo:        p.GetYolo(),
			})
		}
	}
	return out
}

func groupedSpawnableAgents(list []availableAgent) []availableAgent {
	grouped := []availableAgent{}
	for _, a := range list {
		spawnableProfiles := make([]availableProfile, 0, len(a.Profiles))
		for _, p := range a.Profiles {
			if p.Spawnable {
				spawnableProfiles = append(spawnableProfiles, p)
			}
		}
		if !a.Spawnable && len(spawnableProfiles) == 0 {
			continue
		}
		grouped = append(grouped, availableAgent{
			Name:      a.Name,
			Spawnable: a.Spawnable,
			Profiles:  spawnableProfiles,
		})
	}
	return grouped
}

func (d *Daemon) listAgentProfiles(peer *agentPeer, in listAgentProfilesArgs) (listAgentProfilesResult, error) {
	caller, err := d.projectCaller(peer)
	if err != nil {
		return listAgentProfilesResult{}, err
	}
	info := caller.Info()
	scope := d.projectScope(info)
	if strings.TrimSpace(in.Node) != "" {
		pn, rawNode, err := d.resolveProjectNode(scope, info.GetProject(), in.Node)
		if err != nil {
			return listAgentProfilesResult{}, err
		}
		if pn.Local {
			return listAgentProfilesResult{
				Node:    pn.Name,
				NodeID:  pn.ID,
				Folders: pn.Folders,
				Presets: d.spawnablePresets(),
				Agents:  groupedSpawnableAgents(d.availableAgents()),
			}, nil
		}
		if !pn.Reachable {
			return listAgentProfilesResult{}, fmt.Errorf("node %s is not reachable", pn.Name)
		}
		return listAgentProfilesResult{
			Node:    pn.Name,
			NodeID:  pn.ID,
			Folders: pn.Folders,
			Presets: remoteSpawnablePresets(rawNode),
			Agents:  groupedSpawnableAgents(pn.Available),
		}, nil
	}

	presets := d.spawnablePresets()
	grouped := groupedSpawnableAgents(d.availableAgents())
	var remoteNodes []remoteNodeInfo
	pNodes := d.projectNodes(scope, info.GetProject())
	if len(pNodes) > 1 {
		allNodes := d.nodes()
		byID := make(map[string]*protocol.Node, len(allNodes))
		for _, n := range allNodes {
			byID[n.GetId()] = n
		}
		for _, pn := range pNodes {
			if pn.Local {
				continue
			}
			remoteNodes = append(remoteNodes, remoteNodeInfo{
				ID:        pn.ID,
				Name:      pn.Name,
				OS:        pn.OS,
				Arch:      pn.Arch,
				Reachable: pn.Reachable,
				Spawnable: pn.Spawnable,
				Folders:   pn.Folders,
				Presets:   remoteSpawnablePresets(byID[pn.ID]),
			})
		}
	}
	return listAgentProfilesResult{
		Presets: presets,
		Agents:  grouped,
		Nodes:   remoteNodes,
	}, nil
}

func (d *Daemon) listProjectAgents(peer *agentPeer, in listAgentsArgs) (listAgentsResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return listAgentsResult{}, err
	}
	info := s.Info()
	self := d.projectScope(info)
	out := listAgentsResult{
		SelfID:    peer.id,
		SelfNode:  d.nodeName(d.config().NodeID),
		Project:   info.GetProject(),
		Agents:    []agentSummary{},
		Nodes:     d.projectNodes(self, info.GetProject()),
		Available: []availableAgent{},
	}
	if s, _ := d.projectForSession(info); s != nil {
		out.ProjectName = cmp.Or(s.GetName(), s.GetId())
	}
	spaceID, spaceName, _ := d.spaceForSession(d.workspace.get(false).GetState(), info)
	out.Space = cmp.Or(spaceName, spaceID)
	parents := map[string]string{}
	for _, saved := range d.storeSessions().AllRecords() {
		parents[saved.ID] = saved.Def.ParentID
	}
	for _, other := range d.listSessions() {
		if d.reachable(self, peer.id, other) {
			out.Agents = append(out.Agents, summarizeAgent(other, parents[other.GetId()], d.canReceiveAgentMessage(other)))
		}
	}
	for _, other := range d.remoteAgents(self) {
		out.Agents = append(out.Agents, d.remoteSummary(other))
	}
	out.Available = append(out.Available, d.availableAgents()...)
	if in.OtherProjects {
		out.Others = d.otherProjects(peer, self)
	}
	return out, nil
}

func (d *Daemon) spawnProjectAgent(ctx context.Context, peer *agentPeer, in spawnAgentArgs) (agentSummary, error) {
	caller, err := d.projectCaller(peer)
	if err != nil {
		return agentSummary{}, err
	}
	if strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > 64<<10 {
		return agentSummary{}, errors.New("prompt must be non-empty and at most 65536 bytes")
	}
	in.Name = strings.Join(strings.Fields(in.Name), " ")
	if len(in.Name) > maxSessionName {
		return agentSummary{}, fmt.Errorf("name must be at most %d bytes", maxSessionName)
	}
	info := caller.Info()
	scope := d.projectScope(info)
	if strings.TrimSpace(in.Node) != "" {
		pn, rawNode, err := d.resolveProjectNode(scope, info.GetProject(), in.Node)
		if err != nil {
			return agentSummary{}, err
		}
		if !pn.Local {
			if d.sandboxed(peer.id) {
				return agentSummary{}, errSandboxRemote
			}
			return d.spawnRemoteProjectAgent(ctx, peer, caller, scope, pn, rawNode, in)
		}
	}

	projectDir := info.GetProject()
	worktree := info.GetWorktree()
	explicitFolder := false
	if folder := strings.TrimSpace(in.Folder); folder != "" {
		if !filepath.IsAbs(folder) || !dirExists(folder) {
			return agentSummary{}, fmt.Errorf("folder %q does not exist", folder)
		}
		folder = filepath.Clean(folder)
		if d.projectScope(&protocol.SessionInfo{Project: folder}) != scope {
			return agentSummary{}, errors.New("folder is not in this project")
		}
		explicitFolder = true
		if d.sandboxed(peer.id) {
			allowed := launchgate.Roots(projectDir, d.projectDirs(projectDir))
			if worktree != nil {
				// A sandboxed session in a worktree cannot widen a child out of
				// that worktree (e.g. back into the main repository).
				allowed = []string{projectDir}
			}
			if !withinAnySandboxRoot(folder, allowed) {
				return agentSummary{}, errors.New("a sandboxed session cannot spawn an agent outside its workspace roots")
			}
			for _, childRoot := range launchgate.Roots(folder, d.projectDirs(folder)) {
				if !withinAnySandboxRoot(childRoot, allowed) {
					return agentSummary{}, errors.New("a sandboxed session cannot spawn an agent with wider workspace roots")
				}
			}
		}
		if cleanPath(folder) != cleanPath(projectDir) {
			projectDir = folder
			if !d.sandboxed(peer.id) || worktree == nil {
				worktree = nil
			}
		}
	}
	if in.Worktree || strings.TrimSpace(in.Branch) != "" {
		if d.sandboxed(peer.id) {
			return agentSummary{}, errSandboxWorktree
		}
		if !explicitFolder && info.GetWorktree().GetRepo() != "" {
			projectDir = info.GetWorktree().GetRepo()
		}
		worktree = &protocol.Worktree{
			Branch: strings.TrimSpace(in.Branch),
			Start:  strings.TrimSpace(in.Base),
		}
	}

	if in.Agent == "" {
		in.Agent = info.GetAgent()
	}
	if in.Agent == agentcli.CloudAgent && d.sandboxed(peer.id) {
		return agentSummary{}, errors.New("a sandboxed session cannot spawn a cloud session")
	}
	configured, ok := agentspec.Lookup(in.Agent, d.agents())
	if !ok || !configured.Launchable() {
		return agentSummary{}, errors.New("unknown agent; use list_agents for available agents")
	}
	prompter, err := spawnPrompter(configured)
	if err != nil {
		return agentSummary{}, err
	}
	protocolPrompt := usesProtocolPrompt(configured)
	if explicitFolder || in.Worktree || strings.TrimSpace(in.Branch) != "" {
		ctx = pickingFolder(ctx) // checked on the launch the start resolves
	}
	var picks *[]string
	if in.Profile != "" {
		profile, ok := configured.Profile(in.Profile)
		if !ok {
			return agentSummary{}, errors.New("unknown agent profile")
		}
		if !profile.EffectiveAgentAllowed(configured) {
			return agentSummary{}, errors.New("this profile is not enabled for agent spawning")
		}
		picks = profile.ContextServers
	} else if !configured.AgentAllowed() {
		return agentSummary{}, errors.New("this agent default configuration is not enabled for agent spawning")
	}
	if !d.agentMCPEnabled(picks) {
		return agentSummary{}, errors.New("the mako MCP server is disabled for this profile")
	}
	if err := ctx.Err(); err != nil {
		return agentSummary{}, err
	}
	prompt := spawnTask(in.Agent, peer.id, "", in.Prompt)
	openReq := &protocol.OpenSession{Agent: in.Agent, Profile: in.Profile, Project: projectDir, Worktree: worktree}
	if !protocolPrompt {
		openReq.Args = prompter.PromptArgs(prompt)
	}
	child, err := d.startSessionAs(ctx, newSessionID(), openReq, peer.id)
	if err != nil {
		return agentSummary{}, err
	}
	if protocolPrompt {
		if err := d.sendSpawnPrompt(child, prompt); err != nil {
			_ = d.closeSession(child.ID())
			return agentSummary{}, err
		}
	}
	if d.projectAgents.peer(child.ID()) == nil {
		_ = d.closeSession(child.ID())
		return agentSummary{}, errors.New("the new agent could not be configured with MCP")
	}
	if in.Name != "" {
		if _, err := d.renameSession(child.ID(), in.Name); err != nil {
			return agentSummary{}, fmt.Errorf("agent %s started but could not be named: %w", child.ID(), err)
		}
	}
	info = child.Info()
	summary := summarizeAgent(info, peer.id, d.takesMessages(info))
	summary.Hint = spawnHint(in.Agent, "Spawned asynchronously. Continue other work or end your turn—Mako will push its reply automatically (or use non-blocking watch_agent to get a note when its turn ends).")
	if f := info.GetWorktree().GetSkippedHooks(); f != "" {
		summary.Hint += " Its worktree's setup_cmd from " + f + " did not run, because the user has not trusted that file. Tell the user: they can review and trust it with `" + repotrust.AllowCommand("", f) + "`. You cannot trust it for them."
	}
	return summary, nil
}

func (d *Daemon) spawnRemoteProjectAgent(ctx context.Context, peer *agentPeer, caller *session.Session, scope string, pn projectNode, rawNode *protocol.Node, in spawnAgentArgs) (agentSummary, error) {
	if in.Worktree || strings.TrimSpace(in.Branch) != "" {
		return agentSummary{}, errors.New("isolated worktree spawning is currently supported on the local node only")
	}
	if !shared(scope) {
		return agentSummary{}, errors.New("this project is local to this node; remote spawning requires a shared project or repository")
	}
	if !pn.Reachable {
		return agentSummary{}, fmt.Errorf("node %s is not reachable; ensure both nodes trust each other", pn.Name)
	}
	if rawNode != nil && rawNode.GetRevision() > 0 && rawNode.GetRevision() < protocol.RevisionRemoteAgentSpawn {
		return agentSummary{}, fmt.Errorf("node %s needs a newer Mako daemon (revision %d+) to spawn remote agents", pn.Name, protocol.RevisionRemoteAgentSpawn)
	}
	agentName := cmp.Or(strings.TrimSpace(in.Agent), caller.Info().GetAgent())
	spawnCtx, cancel := context.WithTimeout(ctx, relaySpawnTimeout)
	defer cancel()
	childInfo, err := forward[*protocol.SessionInfo](spawnCtx, d, protocol.TypeRelaySpawnAgent, &protocol.RelaySpawnAgent{
		NodeId:          pn.ID,
		Scope:           scope,
		ParentSessionId: peer.id,
		ParentNodeId:    d.config().NodeID,
		Agent:           agentName,
		Profile:         in.Profile,
		Name:            in.Name,
		Prompt:          in.Prompt,
		Folder:          strings.TrimSpace(in.Folder),
	})
	if err != nil {
		return agentSummary{}, fmt.Errorf("%s did not spawn the agent: %w", pn.Name, err)
	}
	if childInfo.GetAgentScope() == "" {
		childInfo.AgentScope = scope
	}
	if childInfo.GetParentSessionId() == "" {
		childInfo.ParentSessionId = peer.id
	}
	if childInfo.GetParentNodeId() == "" {
		childInfo.ParentNodeId = d.config().NodeID
	}
	d.projectAgents.recordRemoteChild(childInfo, peer.id, scope)
	if d.parentEndedDuringSpawn(caller) {
		return agentSummary{}, errors.Join(errors.New("parent session exited during launch"), d.stopRemoteChild(d.ctx, peer.id, childInfo, scope))
	}
	running := childInfo.GetState() == protocol.StateRunning && childInfo.GetStatus() != protocol.AgentDone && childInfo.GetStatus() != protocol.AgentIdle && childInfo.GetStatus() != protocol.AgentError
	caller.ReportSubagent("", childInfo.GetId(), running, time.Now().UnixNano())
	d.followRemoteChild(caller, childInfo, scope)

	summary := d.remoteSummary(childInfo)
	summary.ParentID = peer.id
	summary.Hint = spawnHint(agentName, fmt.Sprintf("Spawned asynchronously on %s. Continue other work or end your turn—Mako will push its reply automatically via cross-node messaging (or use non-blocking watch_agent to get a note when its turn ends).", summary.Node))
	return summary, nil
}

// Project agents are sessions of their own. Keep the parent's aggregate
// activity in step with their turns, rather than their process lifetime.
func (d *Daemon) followProjectAgent(ctx context.Context, child *session.Session, parentID string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var watch childWatch
	for {
		changed := child.Changed()
		info := d.reportProjectAgent(child, parentID)
		if info.GetState() == protocol.StateExited {
			d.noteExit(info, parentID, watch.workSince)
			return
		}
		d.noteChild(info, parentID, &watch, time.Now())
		// The tick is for what changes as time passes: work gone stale, a
		// wait on the user that has lasted.
		select {
		case <-changed:
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// reportProjectAgent reports to the parent whether child is running a
// turn, and returns child's info.
func (d *Daemon) reportProjectAgent(child *session.Session, parentID string) *protocol.SessionInfo {
	info := child.Info()
	running := info.GetState() == protocol.StateRunning && info.GetStatus() != protocol.AgentDone && info.GetStatus() != protocol.AgentIdle && info.GetStatus() != protocol.AgentError
	if parent, ok := d.sessions.get(parentID); ok {
		parent.ReportSubagent("", child.ID(), running, time.Now().UnixNano())
	}
	return info
}
