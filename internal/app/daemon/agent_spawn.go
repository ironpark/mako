package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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

type plannedKey struct{}

// startingAsPlanned marks a start that the user allowed as it was planned.
// check is asked once all a launch is made of was read, before its program
// runs: the settings may have changed while the launcher read them.
// It is told the folder the program runs in, which for a new worktree is not
// the one that was planned.
func startingAsPlanned(ctx context.Context, check func(dir string) error) context.Context {
	return context.WithValue(ctx, plannedKey{}, check)
}

// checkPlanned fails when the start of ctx is not what startingAsPlanned says.
func checkPlanned(ctx context.Context, dir string) error {
	if check, ok := ctx.Value(plannedKey{}).(func(string) error); ok {
		return check(dir)
	}
	return nil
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
		if err != nil && !d.sandboxed(peer.id) {
			// A node without this project may have one to start an agent in.
			if other, unknown := d.nodeNamed(in.Node); unknown == nil {
				id := other.GetId()
				pn, rawNode, err = projectNode{ID: id, Name: d.nodeName(id), Reachable: d.hasRoute(id), Available: remoteAvailableAgents(other)}, other, nil
			}
		}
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
	listed := map[string]bool{}
	for _, other := range slices.Concat(d.remoteAgents(self), d.remoteChildren(peer.id)) {
		if !listed[other.GetId()] {
			listed[other.GetId()] = true
			out.Agents = append(out.Agents, d.remoteSummary(other))
		}
	}
	out.Available = append(out.Available, d.availableAgents()...)
	if in.OtherProjects {
		out.Others = d.otherProjects(peer, self)
	}
	return out, nil
}

// check refuses what no start can be made of, and tidies the rest.
func (in *spawnAgentArgs) check() error {
	if strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > 64<<10 {
		return errors.New("prompt must be non-empty and at most 65536 bytes")
	}
	in.Name = strings.Join(strings.Fields(in.Name), " ")
	if len(in.Name) > maxSessionName {
		return fmt.Errorf("name must be at most %d bytes", maxSessionName)
	}
	in.Node, in.Project, in.Folder = strings.TrimSpace(in.Node), strings.TrimSpace(in.Project), strings.TrimSpace(in.Folder)
	return nil
}

func (d *Daemon) spawnProjectAgent(ctx context.Context, peer *agentPeer, in spawnAgentArgs) (agentSummary, error) {
	caller, err := d.projectCaller(peer)
	if err != nil {
		return agentSummary{}, err
	}
	if err := in.check(); err != nil {
		return agentSummary{}, err
	}
	info := caller.Info()
	scope := d.projectScope(info)
	if in.Node != "" {
		pn, rawNode, err := d.resolveProjectNode(scope, info.GetProject(), in.Node)
		if err == nil {
			in.Node = pn.ID // and no other that its name could mean
		}
		if err != nil || !pn.Local {
			// What is not known to be of this project is for the node to say.
			outside := in.Project != "" || in.Folder != "" && !slices.Contains(pn.Folders, in.Folder)
			if err != nil && !outside {
				return agentSummary{}, err
			}
			if d.sandboxed(peer.id) {
				return agentSummary{}, errSandboxRemote
			}
			if outside {
				return d.spawnElsewhere(ctx, peer, caller, scope, in)
			}
			return d.spawnRemoteProjectAgent(ctx, peer, caller, scope, pn, rawNode, in)
		}
	}
	plan, err := d.planSpawn(info, in)
	if err != nil {
		return agentSummary{}, err
	}
	if plan.scope != scope {
		if err := d.planLaunch(ctx, &plan); err != nil {
			return agentSummary{}, err
		}
		if !d.mayStart(peer.id, d.linkKey(scope), d.linkKey(plan.scope)) {
			if held, asked, err := d.askToStart(peer, d.linkKey(scope), plan, d.projectName(&protocol.SessionInfo{Project: plan.dir})); asked || err != nil {
				return held, err
			}
		}
		plan.still = func() error {
			if !d.mayStart(peer.id, d.linkKey(scope), d.linkKey(plan.scope)) {
				return errStartTakenBack
			}
			return nil
		}
	}
	return d.startSpawn(ctx, peer.id, plan)
}

// spawnPlan is a start on this node an agent asked for, as it would be made.
type spawnPlan struct {
	in       spawnAgentArgs
	scope    string // the project it starts in
	dir      string
	worktree *protocol.Worktree
	picked   bool // the agent picked the folder or a new worktree
	prompter agent.Prompter
	// protocolPrompt says the task goes over the agent's protocol, not its
	// command line.
	protocolPrompt bool
	launch         spawnLaunch // once planLaunch made it out
	// still says why the start is not allowed any more, nil when it is. It is
	// there when launch is.
	still func() error
}

// spawnLaunch is what the user is told of a start, and has to be so still when
// they allow it.
type spawnLaunch struct {
	Node     string `json:"node,omitempty"` // the name of the node it is on, when that is another
	Folder   string `json:"folder"`
	Agent    string `json:"agent"`
	Profile  string `json:"profile,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Yolo     bool   `json:"yolo,omitempty"`
	Sandbox  string `json:"sandbox,omitempty"`
	Worktree bool   `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Base     string `json:"base,omitempty"`
	// Command is a digest of what is run and what it is given, which the user is
	// not shown.
	Command string `json:"command,omitempty"`
}

// maxRefName is how long a branch or what it starts from may be.
const maxRefName = 1024

// planSpawn makes out where the agent in asks for starts, for the one of
// session info: in its own project, or in another, which is for the user to
// allow. An agent of another node has neither a project nor a folder here, and
// info is nil. It starts nothing.
func (d *Daemon) planSpawn(info *protocol.SessionInfo, in spawnAgentArgs) (spawnPlan, error) {
	own := ""
	if info != nil {
		own = d.projectScope(info)
	}
	var (
		sandboxed = d.sandboxed(info.GetId())
		folder    = strings.TrimSpace(in.Folder)
		plan      = spawnPlan{scope: own, dir: info.GetProject(), worktree: info.GetWorktree()}
	)
	if folder != "" {
		if !filepath.IsAbs(folder) || !dirExists(folder) {
			return spawnPlan{}, fmt.Errorf("folder %q does not exist", folder)
		}
		folder = filepath.Clean(folder)
		plan.scope = d.folderProject(folder)
	}
	if name := strings.TrimSpace(in.Project); name != "" {
		if sandboxed {
			return spawnPlan{}, errSandboxProject
		}
		scope, dir, err := d.projectNamed(name)
		if err != nil {
			return spawnPlan{}, err
		}
		if folder == "" && (scope != own || filepath.IsAbs(name)) {
			folder, plan.scope = dir, scope
		} else if plan.scope != scope {
			return spawnPlan{}, errors.New("folder is not in that project")
		}
	}
	if plan.scope != own {
		if sandboxed {
			return spawnPlan{}, errSandboxProject
		}
		// What the user is shown is where it starts, whatever a link says later.
		folder = cleanPath(folder)
	}
	if folder != "" {
		if sandboxed {
			allowed := launchgate.Roots(plan.dir, d.projectDirs(plan.dir))
			if plan.worktree != nil {
				// A sandboxed session in a worktree cannot widen a child out of
				// that worktree (e.g. back into the main repository).
				allowed = []string{plan.dir}
			}
			if !withinAnySandboxRoot(folder, allowed) {
				return spawnPlan{}, errors.New("a sandboxed session cannot spawn an agent outside its workspace roots")
			}
			for _, childRoot := range launchgate.Roots(folder, d.projectDirs(folder)) {
				if !withinAnySandboxRoot(childRoot, allowed) {
					return spawnPlan{}, errors.New("a sandboxed session cannot spawn an agent with wider workspace roots")
				}
			}
		}
		if plan.dir == "" || cleanPath(folder) != cleanPath(plan.dir) {
			plan.dir = folder
			if !sandboxed || plan.worktree == nil {
				plan.worktree = nil
			}
		}
	}
	in.Branch, in.Base = strings.TrimSpace(in.Branch), strings.TrimSpace(in.Base)
	in.Worktree = in.Worktree || in.Branch != ""
	if !in.Worktree {
		in.Base = ""
	}
	if len(in.Branch) > maxRefName || len(in.Base) > maxRefName {
		return spawnPlan{}, fmt.Errorf("branch and base must be at most %d bytes", maxRefName)
	}
	if in.Worktree {
		if sandboxed {
			return spawnPlan{}, errSandboxWorktree
		}
		if folder == "" && info.GetWorktree().GetRepo() != "" {
			plan.dir = info.GetWorktree().GetRepo()
		}
		plan.worktree = &protocol.Worktree{Branch: in.Branch, Start: in.Base}
	}
	plan.picked = folder != "" || in.Worktree

	if in.Agent == "" {
		in.Agent = info.GetAgent()
	}
	if in.Agent == agentcli.CloudAgent && sandboxed {
		return spawnPlan{}, errors.New("a sandboxed session cannot spawn a cloud session")
	}
	configured, ok := agentspec.Lookup(in.Agent, d.agents())
	if !ok || !configured.Launchable() {
		return spawnPlan{}, errors.New("unknown agent; use list_agents for available agents")
	}
	var err error
	if plan.prompter, err = spawnPrompter(configured); err != nil {
		return spawnPlan{}, err
	}
	plan.protocolPrompt = usesProtocolPrompt(configured)
	var picks *[]string
	if in.Profile != "" {
		profile, ok := configured.Profile(in.Profile)
		if !ok {
			return spawnPlan{}, errors.New("unknown agent profile")
		}
		if !profile.EffectiveAgentAllowed(configured) {
			return spawnPlan{}, errors.New("this profile is not enabled for agent spawning")
		}
		picks = profile.ContextServers
	} else if !configured.AgentAllowed() {
		return spawnPlan{}, errors.New("this agent default configuration is not enabled for agent spawning")
	}
	if !d.agentMCPEnabled(picks) {
		return spawnPlan{}, errors.New("the mako MCP server is disabled for this profile")
	}
	plan.in = in
	if plan.scope != own {
		// Asked again once the user has answered, it is the same start.
		plan.in.Node, plan.in.Project, plan.in.Folder = "", "", folder
	}
	return plan, nil
}

// withPlannedHome overlays the isolated or sandbox home env that launching
// agentName would use without creating directories on disk, so RunsUnasked
// inspects the same settings files the child process will read.
func (d *Daemon) withPlannedHome(agentName string, launch *agentspec.Launch) {
	if launch.IsRemoteACP() {
		return
	}
	var env map[string]string
	if launch.Sandbox == "" {
		if !d.isolateHome() {
			return
		}
		env = agentspec.IsolatedHomeEnvPeek(agentName, launch.Env)
	} else {
		env, _, _ = agentspec.SandboxHomeEnv(agentName)
	}
	for k, v := range env {
		if launch.Env[k] == "" {
			launch.SetEnv(k, v)
		}
	}
}

// planLaunch makes out what plan runs, which the user is told of before it
// starts in another project.
func (d *Daemon) planLaunch(ctx context.Context, plan *spawnPlan) error {
	in := plan.in
	launch, err := resolveOpenLaunch(plan.request(), nil, d.agents())
	if err != nil {
		return err
	}
	// The user is not asked for what would fail once they allow it.
	if plan.picked {
		ctx = pickingFolder(ctx)
	}
	if err := d.checkLaunch(ctx, agentspec.Target(in.Agent, in.Profile), launch); err != nil {
		return err
	}
	d.withPlannedHome(in.Agent, &launch)
	command, err := json.Marshal([]any{
		launch.Command, launch.Protocol, launch.ACP, launch.Env, launch.Permission, d.pickedServers(launch.ContextServers), d.projectDirs(plan.dir),
	})
	if err != nil {
		return err
	}
	plan.launch = spawnLaunch{
		Folder: plan.dir, Agent: in.Agent, Profile: in.Profile, Model: launch.Model, Effort: launch.Effort, Yolo: launch.RunsUnasked(in.Agent),
		Sandbox: launch.Sandbox, Worktree: in.Worktree, Branch: in.Branch, Base: in.Base,
		Command: fmt.Sprintf("%x", sha256.Sum256(command)),
	}
	return nil
}

// Why a start the user allowed is not made.
var (
	errStartChanged   = errors.New("the project or the agent's settings changed since the user was asked; ask again")
	errStartTakenBack = errors.New("the user took back since that you start agents there")
)

// errStartUnasked is why a start in a new worktree is not made.
var errStartUnasked = errors.New("what it starts from has settings by which the agent runs without asking the user, and they were not told; tell them, or start from another base")

// checkUnchanged fails when plan, started in dir, would not run what planLaunch
// made out, or the user takes it back.
func (d *Daemon) checkUnchanged(ctx context.Context, plan spawnPlan, dir string) error {
	if err := plan.still(); err != nil {
		return err
	}
	now := plan
	if err := d.planLaunch(ctx, &now); err != nil {
		return err
	}
	if now.launch != plan.launch {
		return errStartChanged
	}
	if dir == plan.dir || plan.launch.Yolo {
		return nil
	}
	// A new worktree: its settings are those of what it was made from.
	now.dir = dir
	launch, err := resolveOpenLaunch(now.request(), nil, d.agents())
	if err != nil {
		return err
	}
	d.withPlannedHome(plan.in.Agent, &launch)
	if launch.RunsUnasked(plan.in.Agent) {
		return errStartUnasked
	}
	return nil
}

// request is the start of p, its task left out.
func (p spawnPlan) request() *protocol.OpenSession {
	return &protocol.OpenSession{Agent: p.in.Agent, Profile: p.in.Profile, Project: p.dir, Worktree: p.worktree}
}

// folderProject is the scope of the project folder is in.
func (d *Daemon) folderProject(folder string) string {
	return d.projectScope(&protocol.SessionInfo{Project: folder})
}

// projectNamed finds the project an agent names, by the path of a folder of
// it, or by its name or ID as the user knows it, and a folder to start in.
func (d *Daemon) projectNamed(name string) (scope, dir string, err error) {
	if filepath.IsAbs(name) {
		if !dirExists(name) {
			return "", "", fmt.Errorf("folder %q does not exist", name)
		}
		return d.folderProject(name), filepath.Clean(name), nil
	}
	found := map[string]string{}
	add := func(folder string) {
		if folder != "" && dirExists(folder) {
			if scope := d.folderProject(folder); found[scope] == "" {
				found[scope] = folder
			}
		}
	}
	for _, p := range d.projects.get() {
		if p.GetId() == name || p.GetName() == name {
			for _, folder := range p.GetPaths() {
				add(folder)
			}
		}
	}
	for _, info := range d.listSessions() {
		if !d.isLocalSSHSession(info.GetId()) && d.projectName(info) == name {
			add(cmp.Or(info.GetWorktree().GetRepo(), info.GetProject()))
		}
	}
	switch len(found) {
	case 0:
		return "", "", fmt.Errorf("no project of this node is called %q; give the path of a folder of it", name)
	case 1:
		for scope, dir := range found {
			return scope, dir, nil
		}
	}
	return "", "", fmt.Errorf("several projects of this node are called %q; give the path of a folder of the one you mean", name)
}

// startPlanned starts the agent plan is of, in the team of session parent, of
// this node or of parentNode.
func (d *Daemon) startPlanned(ctx context.Context, parent, parentNode string, plan spawnPlan) (*session.Session, error) {
	in := plan.in
	if plan.picked {
		ctx = pickingFolder(ctx) // checked on the launch the start resolves
	}
	if plan.launch != (spawnLaunch{}) {
		ctx = startingAsPlanned(ctx, func(dir string) error { return d.checkUnchanged(ctx, plan, dir) })
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parentNodeName := ""
	if parentNode != "" {
		parentNodeName = d.nodeName(parentNode)
	}
	prompt := spawnTask(in.Agent, parent, parentNodeName, in.Prompt)
	openReq := plan.request()
	if !plan.protocolPrompt {
		openReq.Args = plan.prompter.PromptArgs(prompt)
	}
	child, err := d.startSessionWithParent(ctx, newSessionID(), openReq, parent, parentNode)
	if err != nil {
		return nil, err
	}
	if plan.protocolPrompt {
		if err := d.sendSpawnPrompt(child, prompt); err != nil {
			_ = d.closeSession(child.ID())
			return nil, err
		}
	}
	if d.projectAgents.peer(child.ID()) == nil {
		_ = d.closeSession(child.ID())
		return nil, errors.New("the new agent could not be configured with MCP")
	}
	if in.Name != "" {
		if _, err := d.renameSession(child.ID(), in.Name); err != nil {
			// It runs, and the caller must not start it once more.
			d.log.Warn("the new agent could not be named", "session", child.ID(), "err", err)
		}
	}
	return child, nil
}

// startSpawn starts the agent plan is of, in the team of session parent.
func (d *Daemon) startSpawn(ctx context.Context, parent string, plan spawnPlan) (agentSummary, error) {
	in := plan.in
	child, err := d.startPlanned(ctx, parent, "", plan)
	if err != nil {
		return agentSummary{}, err
	}
	info := child.Info()
	summary := summarizeAgent(info, parent, d.takesMessages(info))
	summary.Hint = spawnHint(in.Agent, "Spawned asynchronously. Continue other work or end your turn—Mako will push its reply automatically (or use non-blocking watch_agent to get a note when its turn ends).")
	if in.Name != "" && info.GetName() != in.Name {
		summary.Hint += " It could not be given its name."
	}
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
	return d.adoptRemoteChild(peer.id, agentName, childInfo)
}

// adoptRemoteChild takes child, which another node started for the agent of
// session parent, into that one's team.
func (d *Daemon) adoptRemoteChild(parent, agentName string, child *protocol.SessionInfo) (agentSummary, error) {
	child.ParentSessionId = cmp.Or(child.GetParentSessionId(), parent)
	child.ParentNodeId = cmp.Or(child.GetParentNodeId(), d.config().NodeID)
	d.projectAgents.recordRemoteChild(child, parent)
	caller, live := d.sessions.get(parent)
	if d.storeSessions().ClosingOrGone(parent) || live && d.parentEndedDuringSpawn(caller) {
		return agentSummary{}, errors.Join(errors.New("parent session exited during launch"), d.stopRemoteChild(d.ctx, parent, child))
	}
	if live { // one asleep follows it once it runs (followRemoteChildren)
		running := child.GetState() == protocol.StateRunning && child.GetStatus() != protocol.AgentDone && child.GetStatus() != protocol.AgentIdle && child.GetStatus() != protocol.AgentError
		caller.ReportSubagent("", child.GetId(), running, time.Now().UnixNano())
		d.followRemoteChild(caller, child)
	}

	summary := d.remoteSummary(child)
	summary.ParentID = parent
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
