package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// The agents of one project on several nodes see and message each other.
// Each daemon says in the state it sends its peers which project each of
// its sessions' agents is in, and whether it takes messages (shareScopes):
// a project of several folders, whose ID is the same on every node, as a
// front-end gives each the project's folders there, or, with none, the
// clones of one repository, by its remote. A message for an
// agent on another node goes to that node's daemon as a RelayAgentMessage,
// which keeps it in the recipient's inbox as one of its own agents' would
// be. So both nodes must let each other in, or reach each other through
// nodes that do: one to send it its sessions, the other to be asked.

// projectScopePrefix and repoScopePrefix start a sharedScope: of a
// project of several folders, and of the clones of one repository.
const (
	projectScopePrefix = "project:"
	repoScopePrefix    = "repo:"
)

// shared reports whether scope spans nodes.
func shared(scope string) bool {
	return strings.HasPrefix(scope, projectScopePrefix) || strings.HasPrefix(scope, repoScopePrefix)
}

// relayTimeout bounds how long a message for another node's agent waits
// for that node to take it.
const (
	relayTimeout      = 10 * time.Second
	relaySpawnTimeout = 60 * time.Second
	relayStopTimeout  = 10 * time.Second
)

// errNotLed is what an agent is told of one it may not stop.
var errNotLed = errors.New("only agents you spawned, or that the user put in your team, can be stopped")

// errNotInProject is what an agent is told of a recipient it cannot reach.
var errNotInProject = errors.New("recipient is not a messaging session in this project")

// shareScopes marks sessions, this daemon's, as they go to its peers: each
// with the project of several folders its agent is in, the project it is in
// to agents of others, and whether the agent takes messages.
//
// Agents of other projects are told of by a node that shares its workspace alone:
// one that does not would not hear of the user taking a permission back.
func (d *Daemon) shareScopes(sessions []*protocol.SessionInfo) {
	links := d.syncsWorkspace()
	for _, info := range sessions {
		if !isAgent(info) {
			continue // a shell is in no project's agents, here or there
		}
		info.AgentScope = d.sharedScope(info)
		info.AgentMessaging = d.canReceiveAgentMessage(info)
		if links && !d.isLocalSSHSession(info.GetId()) {
			given := d.givenName(info.GetId())
			info.AgentProject = &protocol.AgentProject{
				Key: d.linkKey(d.projectScope(info)), Name: d.projectName(info),
				// Of the name info has, which may be from before the user gave one.
				Named: given != "" && given == protocol.SanitizeTitleLine(info.GetName()),
			}
		}
	}
}

// isAgent reports whether a session runs an agent, which a project's
// agents list, rather than the node's shell.
func isAgent(info *protocol.SessionInfo) bool {
	return info.GetAgent() != agentspec.ShellName
}

// takesMessages reports whether the agent of a session of this daemon's
// takes messages over its MCP tools now.
func (d *Daemon) takesMessages(info *protocol.SessionInfo) bool {
	peer := d.projectAgents.peer(info.GetId())
	return peer != nil && peer.ctx.Err() == nil && d.sessionAgentMCPEnabled(info)
}

// canReceiveAgentMessage includes saved agents that send_message can wake.
// User and plugin sends still require a live peer via takesMessages.
func (d *Daemon) canReceiveAgentMessage(info *protocol.SessionInfo) bool {
	switch info.GetState() {
	case protocol.StateRunning:
		return d.takesMessages(info)
	case protocol.StateStopped, protocol.StateExited:
		return isAgent(info) && d.projectAgents.socket != "" && !d.isLocalSSHSession(info.GetId()) &&
			d.storeSessions().HasRecord(info.GetId()) && d.supportsAgentMCP(info.GetAgent(), info.GetProfile(), d.agents())
	}
	return false
}

// sendLocalAgentMessage serializes wake-up and enqueue with sleep, close and
// other senders. Check the saved project's scope before starting any process,
// then validate the live peer again before handing off to its usual inbox.
func (d *Daemon) sendLocalAgentMessage(ctx context.Context, scope, from, to, text string, by passage) (agentMessage, error) {
	if to == "" {
		return agentMessage{}, errNotInProject
	}
	lease, err := d.storeSessions().AcquireLease(ctx, to, sessionstore.LeaseResume)
	if err != nil {
		return agentMessage{}, err
	}
	defer lease.Release()
	if s, live := d.sessions.get(to); !live || s.Info().GetState() == protocol.StateExited {
		rec, ok := d.storeSessions().Get(to)
		if !ok || rec.Def.Request == nil {
			return agentMessage{}, errNotInProject
		}
		info := sessionstore.SynthesizeStoppedInfo(rec, d.config().NodeID)
		if err := d.admits(by, scope, from, info); err != nil {
			return agentMessage{}, err
		}
		if !d.canReceiveAgentMessage(info) {
			return agentMessage{}, errNotInProject
		}
		if _, err := d.resumeSessionWithLease(ctx, lease); err != nil {
			return agentMessage{}, fmt.Errorf("resume recipient %q: %w", to, err)
		}
	}
	// Read before the permission is looked up: one taken back from here on is
	// later than what the message goes by, and takes it back too.
	st := d.workspace.get(false).GetState()
	target, err := d.projectTarget(by, scope, from, to)
	if err != nil {
		return agentMessage{}, err
	}
	ends := messageEnds{from: scope, to: d.projectScope(target.Info()), hold: by.hold}
	if ends.from != ends.to {
		if !d.reachable(scope, from, target.Info()) {
			key := workspace.MessageLink(d.linkKey(ends.from), d.linkKey(ends.to))
			ends.link = &messageLink{Key: key, Removed: removedAt(st, key)}
		}
		if sender, ok := d.storeSessions().Info(from, nil); ok {
			ends.fromName = d.projectName(sender)
		} else {
			ends.fromName = d.meshAgent(from).GetAgentProject().GetName()
		}
	}
	return d.projectAgents.messages.sendBetween(from, to, text, ends)
}

// elsewhereAgents are the sessions on other nodes that run agents, as their
// daemons last said. Recently spawned remote children are included until their
// node's state catches up so immediate follow-up messages and watches never
// race.
func (d *Daemon) elsewhereAgents() []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	inMesh := map[string]bool{}
	nodeID := d.config().NodeID
	routes := d.routing()
	for _, info := range d.meshSessions(routes) {
		inMesh[info.GetId()] = true
		// A node of an older daemon shares its shells too.
		if info.GetNodeId() != nodeID && isAgent(info) {
			out = append(out, info)
		}
	}
	for _, info := range d.projectAgents.justSpawned() {
		if !inMesh[info.GetId()] && info.GetNodeId() != nodeID && routes[info.GetNodeId()].Hops > 0 {
			out = append(out, info)
		}
	}
	return out
}

// remoteAgents are those on other nodes whose agents are in scope: none outside
// a shared project or repository.
func (d *Daemon) remoteAgents(scope string) []*protocol.SessionInfo {
	if !shared(scope) {
		return nil
	}
	return slices.DeleteFunc(d.elsewhereAgents(), func(info *protocol.SessionInfo) bool { return info.GetAgentScope() != scope })
}

// remoteAgent is the session id among remoteAgents(scope), nil for none.
func (d *Daemon) remoteAgent(scope, id string) *protocol.SessionInfo {
	return sessionOf(d.remoteAgents(scope), id)
}

// remoteChildren are those on other nodes that the agent of session lead, of
// this node, started there, in whichever project.
func (d *Daemon) remoteChildren(lead string) []*protocol.SessionInfo {
	self := d.config().NodeID
	return slices.DeleteFunc(d.elsewhereAgents(), func(info *protocol.SessionInfo) bool {
		return lead == "" || info.GetParentSessionId() != lead || cmp.Or(info.GetParentNodeId(), self) != self
	})
}

// remoteTeamOr is the session id on another node, when it is in scope, or the
// agent of session from, of this node, started it there, or, with orLead, was
// started by it.
func (d *Daemon) remoteTeamOr(scope, from, id string, orLead bool) *protocol.SessionInfo {
	if info := d.remoteAgent(scope, id); info != nil {
		return info
	}
	if info := sessionOf(d.remoteChildren(from), id); info != nil {
		return info
	}
	if orLead && d.isLeadOf(id, from) {
		return d.meshAgent(id)
	}
	return nil
}

// sessionOf is the session id among all, nil for none.
func sessionOf(all []*protocol.SessionInfo, id string) *protocol.SessionInfo {
	for _, info := range all {
		if info.GetId() == id {
			return info
		}
	}
	return nil
}

// hearsOf reports whether the state that tells of the node's sessions is
// here: the node's own, or that of the peer it is reached through, unless
// that one left them out. A peer is linked before its first state comes.
func (d *Daemon) hearsOf(nodeID string) bool {
	r, ok := d.routing()[nodeID]
	if !ok || r.Hops == 0 {
		return false
	}
	said, ok := d.remote.fresh(d.liveReport)[cmp.Or(r.Via, nodeID)]
	return ok && !said.LeftOut[nodeID]
}

// remoteSummary is a session on another node as list_agents lists it.
func (d *Daemon) remoteSummary(info *protocol.SessionInfo) agentSummary {
	out := summarizeAgent(info, info.GetParentSessionId(), info.GetAgentMessaging())
	out.Node = d.nodeName(info.GetNodeId())
	out.NodeID = info.GetNodeId()
	return out
}

// meshAgent is the session id of another node whose daemon says which project
// its agent is in, nil for none.
func (d *Daemon) meshAgent(id string) *protocol.SessionInfo {
	return sessionOf(d.meshAgents(), id)
}

// meshAgents are the agents on other nodes, of any project, whose daemons say
// which: none of a daemon older than that.
func (d *Daemon) meshAgents() []*protocol.SessionInfo {
	if !d.syncsWorkspace() {
		return nil // see shareScopes
	}
	return slices.DeleteFunc(d.elsewhereAgents(), func(info *protocol.SessionInfo) bool {
		key := info.GetAgentProject().GetKey()
		// The key of a pair is made of two with NUL between (workspace.MessageLink).
		return key == "" || strings.ContainsRune(key, 0)
	})
}

// sendAgentMessage sends text from peer's agent to the agent of session to,
// on this node or another. One for an agent of another project is held until
// the user allows it, and then has the state messageHeld and no ID.
func (d *Daemon) sendAgentMessage(ctx context.Context, peer *agentPeer, to, text string) (agentMessage, error) {
	if err := d.sandboxReach(peer.id, to, true); err != nil {
		return agentMessage{}, err
	}
	text = trimSenderOpener(text, d.sessionNames(peer))
	scope := d.projectScope(peer.session.Info())
	info, ok := d.storeSessions().Info(to, nil)
	if !ok && !d.holdsSession(to) && d.remoteAgent(scope, to) == nil {
		info = d.meshAgent(to)
		ok = info != nil
	}
	if ok && !d.mayMessage(scope, peer.id, info) {
		return d.askToMessage(peer, info, text)
	}
	return d.deliverAgentMessage(ctx, scope, peer.id, to, text, passage{})
}

// holdsSession reports whether session id is this daemon's.
func (d *Daemon) holdsSession(id string) bool {
	return d.projectAgents.peer(id) != nil || d.storeSessions().HasRecord(id)
}

// deliverAgentMessage leaves text from the agent of session from, in scope, in
// the inbox of session to: here when it is this daemon's, else through the
// daemon of its node. The recipient is of from's project, or one the user let
// from write to, and by says how.
func (d *Daemon) deliverAgentMessage(ctx context.Context, scope, from, to, text string, by passage) (agentMessage, error) {
	if d.holdsSession(to) {
		return d.sendLocalAgentMessage(ctx, scope, from, to, text, by)
	}
	req := &protocol.RelayAgentMessage{FromSessionId: from, ToSessionId: to, Text: text, Scope: scope, HoldId: by.hold}
	ends := messageEnds{from: scope, to: scope}
	remote := d.remoteAgent(scope, to)
	elsewhere := remote == nil
	if elsewhere {
		if remote = d.meshAgent(to); remote == nil {
			return agentMessage{}, by.unheard()
		}
	}
	if err := by.into(remote.GetAgentProject().GetKey()); err != nil {
		return agentMessage{}, err
	}
	if elsewhere {
		own, other := d.linkKey(scope), remote.GetAgentProject().GetKey()
		// Read before the permission is: see sendLocalAgentMessage.
		seen := removedAt(d.workspace.get(false).GetState(), workspace.MessageLink(own, other))
		if !d.isLeadOf(from, to) && !d.isLeadOf(to, from) && !d.linked(from, own, to, other) {
			return agentMessage{}, errNotInProject
		}
		req.Scope, req.ToProject, req.SeenRemoval = own, other, crdtwire.FromHLC(seen)
		ends.to = other
	}
	if !remote.GetAgentMessaging() {
		return agentMessage{}, errNotInProject
	}
	req.NodeId = remote.GetNodeId()
	timeout := relayTimeout
	if remote.GetState() == protocol.StateStopped || remote.GetState() == protocol.StateExited {
		timeout = relaySpawnTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply, err := forward[*protocol.AgentMessage](ctx, d, protocol.TypeRelayAgentMessage, req)
	if err != nil {
		return agentMessage{}, fmt.Errorf("%s did not take the message: %w", d.nodeName(remote.GetNodeId()), err)
	}
	sent := agentMessageOf(reply)
	sent.Hold = by.hold
	if err := d.projectAgents.messages.relayed(sent, ends); err != nil {
		d.log.Warn("keeping a relayed message", "to", to, "err", err)
	}
	return sent.given(), nil
}

func (d *Daemon) handleRelayAgentMessage(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAgentMessage, func(req *protocol.RelayAgentMessage) (*protocol.AgentMessage, error) {
		return d.takeRelayedMessage(ctx, req)
	})
}

// takeRelayedMessage keeps a message an agent on another node sent one of
// this daemon's, in its inbox: when the two are in the project the message
// says, the sender as its node says and the recipient as this one does, or in
// two that the user lets write to each other.
func (d *Daemon) takeRelayedMessage(ctx context.Context, req *protocol.RelayAgentMessage) (*protocol.AgentMessage, error) {
	scope := req.GetScope()
	if err := checkAgentText(req.GetText()); err != nil {
		return nil, err
	}
	by := passage{hold: req.GetHoldId()}
	if req.GetToProject() != "" {
		grant, err := d.takeRelayedLink(req)
		if err != nil {
			return nil, err
		}
		by.project, by.grant = req.GetToProject(), grant
	} else if d.remoteAgent(scope, req.GetFromSessionId()) == nil {
		return nil, errors.New("the sender is not an agent of this project")
	}
	msg, err := d.sendLocalAgentMessage(ctx, scope, req.GetFromSessionId(), req.GetToSessionId(), req.GetText(), by)
	if err != nil {
		return nil, err
	}
	// The sender's node lets go of the message once it is told that it is here.
	if err := d.projectAgents.messages.flush(); err != nil {
		return nil, fmt.Errorf("the message could not be kept: %w", err)
	}
	if by.grant != nil {
		if err := d.links.keepRelayed(*by.grant); err != nil {
			d.log.Warn("agent links not saved", "err", err) // an answer asks the user
		}
	}
	return msg.proto("pending"), nil
}

// agentLabel is how a message's sender is named to its recipient: the
// session's ID, with its name, and its node when it is another's. mesh
// keeps the sessions of other nodes once read, for the next.
func (d *Daemon) agentLabel(id string, mesh *[]*protocol.SessionInfo) string {
	if s, ok := d.sessions.get(id); ok {
		if name := headingName(s.Info().GetName()); name != "" {
			return fmt.Sprintf("%s (%s)", id, name)
		}
		return id
	}
	if *mesh == nil {
		*mesh = d.meshSessions(d.routing())
	}
	for _, info := range *mesh {
		if info.GetId() != id {
			continue
		}
		on := headingName(d.nodeName(info.GetNodeId()))
		if name := headingName(info.GetName()); name != "" {
			return fmt.Sprintf("%s (%s, on %s)", id, name, on)
		}
		return fmt.Sprintf("%s (on %s)", id, on)
	}
	if rc, ok := d.projectAgents.remoteChild(id); ok && rc.info != nil {
		on := headingName(d.nodeName(rc.info.GetNodeId()))
		if name := headingName(rc.info.GetName()); name != "" {
			return fmt.Sprintf("%s (%s, on %s)", id, name, on)
		}
		return fmt.Sprintf("%s (on %s)", id, on)
	}
	return id
}

// withoutCommand is info without its runtime command, which monitoring
// does not need.
func withoutCommand(info *protocol.SessionInfo) *protocol.SessionInfo {
	info = proto.CloneOf(info)
	info.Command = nil
	return info
}

// projectFoldersForScope returns the existing local folders that belong to
// scope on this node.
func (d *Daemon) projectFoldersForScope(scope string) []string {
	var out []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p != "" && dirExists(p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if projectID, ok := strings.CutPrefix(scope, projectScopePrefix); ok {
		for _, ps := range d.projects.get() {
			if ps.GetId() == projectID {
				for _, p := range ps.GetPaths() {
					add(p)
				}
			}
		}
	}
	for _, info := range d.listSessions() {
		if d.projectScope(info) == scope {
			add(cmp.Or(info.GetWorktree().GetRepo(), info.GetProject()))
		}
	}
	return out
}

// projectNodes returns the local node and any remote nodes that share scope,
// along with each node's project folders, reachability, and spawnable agents.
func (d *Daemon) projectNodes(scope, localFolder string) []projectNode {
	selfID := d.config().NodeID
	localFolders := d.projectFoldersForScope(scope)
	if len(localFolders) == 0 && localFolder != "" {
		localFolders = []string{localFolder}
	}
	out := []projectNode{{
		ID:        selfID,
		Name:      d.nodeName(selfID),
		Local:     true,
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Reachable: true,
		Spawnable: len(d.spawnablePresets()) > 0,
		Folders:   localFolders,
		Available: d.availableAgents(),
	}}
	if !shared(scope) {
		return out
	}

	routes := d.routing()
	allNodes := d.nodes()
	nodesByID := make(map[string]*protocol.Node, len(allNodes))
	for _, n := range allNodes {
		nodesByID[n.GetId()] = n
	}

	foldersByNode := map[string][]string{}
	addRemoteFolder := func(nid, folder string) {
		if nid == "" || nid == selfID {
			return
		}
		if _, exists := foldersByNode[nid]; !exists {
			foldersByNode[nid] = nil
		}
		if folder != "" && !slices.Contains(foldersByNode[nid], folder) {
			foldersByNode[nid] = append(foldersByNode[nid], folder)
		}
	}

	if projectID, ok := strings.CutPrefix(scope, projectScopePrefix); ok {
		for nid, paths := range d.workspace.projectLocations(projectID) {
			for _, p := range paths {
				addRemoteFolder(nid, p)
			}
		}
		for _, n := range allNodes {
			if n.GetId() == selfID {
				continue
			}
			for _, ps := range n.GetProjects() {
				if ps.GetId() == projectID {
					for _, p := range ps.GetPaths() {
						addRemoteFolder(n.GetId(), p)
					}
				}
			}
		}
	}
	for _, info := range d.remoteAgents(scope) {
		addRemoteFolder(info.GetNodeId(), cmp.Or(info.GetWorktree().GetRepo(), info.GetProject()))
	}

	remotes := make([]projectNode, 0, len(foldersByNode))
	for nid, folders := range foldersByNode {
		n := nodesByID[nid]
		reachable := routes[nid].Hops > 0
		revOK := n != nil && n.GetRevision() >= protocol.RevisionRemoteAgentSpawn
		avail := remoteAvailableAgents(n)
		presets := remoteSpawnablePresets(n)
		remotes = append(remotes, projectNode{
			ID:        nid,
			Name:      d.nodeName(nid),
			OS:        n.GetOs(),
			Arch:      n.GetArch(),
			Reachable: reachable,
			Spawnable: reachable && revOK && len(presets) > 0,
			Folders:   folders,
			Available: avail,
		})
	}
	slices.SortFunc(remotes, func(a, b projectNode) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.ID, b.ID))
	})
	return append(out, remotes...)
}

// resolveProjectNode resolves a node ID or name within scope.
func (d *Daemon) resolveProjectNode(scope, localFolder, query string) (projectNode, *protocol.Node, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		nodes := d.projectNodes(scope, localFolder)
		return nodes[0], d.Self(), nil
	}
	nodes := d.projectNodes(scope, localFolder)
	allNodes := d.nodes()
	byID := make(map[string]*protocol.Node, len(allNodes))
	for _, n := range allNodes {
		byID[n.GetId()] = n
	}

	// Exact ID match first.
	for _, pn := range nodes {
		if pn.ID == query {
			return pn, byID[pn.ID], nil
		}
	}
	// Exact name match next.
	var exact []projectNode
	for _, pn := range nodes {
		if pn.Name == query {
			exact = append(exact, pn)
		}
	}
	if len(exact) == 1 {
		return exact[0], byID[exact[0].ID], nil
	}
	if len(exact) > 1 {
		return projectNode{}, nil, fmt.Errorf("node name %q is ambiguous; pass the node_id instead", query)
	}
	// Case-insensitive name match.
	var fold []projectNode
	for _, pn := range nodes {
		if strings.EqualFold(pn.Name, query) {
			fold = append(fold, pn)
		}
	}
	if len(fold) == 1 {
		return fold[0], byID[fold[0].ID], nil
	}
	if len(fold) > 1 {
		return projectNode{}, nil, fmt.Errorf("node name %q is ambiguous; pass the node_id instead", query)
	}

	// Give a clearer error when the node exists on the mesh but does not share this project.
	for _, n := range allNodes {
		if n.GetId() == query || strings.EqualFold(n.GetName(), query) {
			if !shared(scope) {
				return projectNode{}, nil, fmt.Errorf("this project is local to this node; share it as a project or git repository to spawn on %s", d.nodeName(n.GetId()))
			}
			return projectNode{}, nil, fmt.Errorf("node %q does not have this project", d.nodeName(n.GetId()))
		}
	}
	return projectNode{}, nil, fmt.Errorf("unknown node %q; use list_agents or list_agent_profiles to see project nodes", query)
}

func (d *Daemon) handleRelaySpawnAgent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeSessionInfo, func(req *protocol.RelaySpawnAgent) (*protocol.SessionInfo, error) {
		return d.takeRelayedSpawn(ctx, req)
	})
}

func (d *Daemon) takeRelayedSpawn(ctx context.Context, req *protocol.RelaySpawnAgent) (*protocol.SessionInfo, error) {
	parentID, parentNodeID := strings.TrimSpace(req.GetParentSessionId()), strings.TrimSpace(req.GetParentNodeId())
	parent, err := d.remoteCaller(parentID, parentNodeID)
	if err != nil {
		return nil, err
	}
	in := spawnAgentArgs{Agent: strings.TrimSpace(req.GetAgent()), Profile: req.GetProfile(), Folder: strings.TrimSpace(req.GetFolder()), Name: req.GetName(), Prompt: req.GetPrompt()}
	if err := in.check(); err != nil {
		return nil, err
	}
	scope, picked := req.GetScope(), in.Folder != ""
	if req.GetFromProject() != "" {
		if err := d.takeRelayedStart(parent, req); err != nil {
			return nil, err
		}
	} else {
		if !shared(scope) {
			return nil, errors.New("remote spawning requires a shared project or repository scope")
		}
		if parent.GetAgentScope() != scope {
			return nil, errRemoteCaller
		}
		if !picked {
			folders := d.projectFoldersForScope(scope)
			if len(folders) == 0 {
				return nil, errors.New("this node has no folder for this project")
			}
			in.Folder = folders[0]
		}
	}
	plan, err := d.planRelayedSpawn(in)
	if err != nil {
		return nil, err
	}
	if d.linkKey(plan.scope) != scope {
		return nil, errors.New("folder is not in this project on this node")
	}
	plan.picked = picked
	if req.GetFromProject() != "" {
		if err := d.planLaunch(ctx, &plan); err != nil {
			return nil, err
		}
		if plan.launch != launchOf(req.GetLaunch()) {
			return nil, errStartChanged
		}
		plan.still = func() error {
			parent, err := d.remoteCaller(parentID, parentNodeID)
			if err != nil {
				return err
			}
			if d.linkKey(d.folderProject(plan.dir)) != scope {
				return errStartChanged
			}
			return d.takeRelayedStart(parent, req)
		}
	}
	child, err := d.startPlanned(ctx, parentID, parentNodeID, plan)
	if err != nil {
		return nil, err
	}
	d.pokeStatus()
	info := withoutCommand(d.withHead(child.Info()))
	info.ParentSessionId = parentID
	info.ParentNodeId = parentNodeID
	d.shareScopes([]*protocol.SessionInfo{info})
	return info, nil
}

// errRemoteCaller is why an agent of another node starts none here.
var errRemoteCaller = &protocol.CodedError{
	Code:    protocol.CodeCallerUnknown,
	Message: "the calling session is not an active messaging agent of this project on this node (ensure both nodes trust each other)",
}

// remoteCaller is the running session id of another node, node, that asks to
// start an agent here.
func (d *Daemon) remoteCaller(id, node string) (*protocol.SessionInfo, error) {
	if id == "" || node == "" || node == d.config().NodeID {
		return nil, errors.New("invalid calling session or node identity")
	}
	info := sessionOf(d.elsewhereAgents(), id)
	if info == nil || info.GetNodeId() != node || info.GetState() != protocol.StateRunning || !info.GetAgentMessaging() {
		return nil, errRemoteCaller
	}
	return info, nil
}

// planRelayedSpawn is planSpawn for an agent of another node: it has no folder
// here to start from, and names the one it means, or a project.
func (d *Daemon) planRelayedSpawn(in spawnAgentArgs) (spawnPlan, error) {
	if in.Agent == "" {
		return spawnPlan{}, errors.New("agent is required; use list_agent_profiles(node=...) for available choices")
	}
	if in.Project == "" && in.Folder == "" {
		return spawnPlan{}, errors.New("name the project or folder to start in")
	}
	return d.planSpawn(nil, in)
}

func (d *Daemon) handleRelayStopAgent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeExited, func(req *protocol.RelayStopAgent) (*protocol.Exited, error) {
		return d.takeRelayedStop(req)
	})
}

func (d *Daemon) takeRelayedStop(req *protocol.RelayStopAgent) (*protocol.Exited, error) {
	parentID := strings.TrimSpace(req.GetParentSessionId())
	parentNodeID := strings.TrimSpace(req.GetParentNodeId())
	if parentID == "" || parentNodeID == "" || parentNodeID == d.config().NodeID {
		return nil, errNotLed
	}
	saved, exists := d.storeSessions().Get(req.GetSessionId())
	// Not by its project, which the asker may not know: this node tells of it
	// only as long as it shares its workspace.
	if !exists || saved.Def.ParentID != parentID || saved.Def.ParentNodeID != parentNodeID {
		return nil, errNotLed
	}
	if err := d.closeSessionOf(req.GetSessionId(), parentID, parentNodeID); err != nil {
		return nil, err
	}
	d.pokeStatus()
	return &protocol.Exited{SessionId: req.GetSessionId()}, nil
}

func (d *Daemon) stopProjectAgent(ctx context.Context, peer *agentPeer, sessionID string) (stopAgentResult, error) {
	if _, err := d.projectCaller(peer); err != nil {
		return stopAgentResult{}, err
	}
	if saved, exists := d.storeSessions().Get(sessionID); exists {
		if saved.Def.ParentID != peer.id || saved.Def.ParentNodeID != "" {
			return stopAgentResult{}, errNotLed
		}
		stop := func() error { return d.closeSessionOf(sessionID, peer.id, "") }
		if saved.Def.Joined {
			stop = func() error { return d.stopTeamChat(sessionID, peer.id) }
		}
		err := stop()
		return stopAgentResult{Stopped: err == nil}, err
	}
	remote := sessionOf(d.remoteChildren(peer.id), sessionID)
	if remote == nil {
		return stopAgentResult{}, errNotLed
	}
	err := d.stopRemoteChild(ctx, peer.id, remote)
	return stopAgentResult{Stopped: err == nil}, err
}

func (d *Daemon) stopRemoteChild(ctx context.Context, parent string, remote *protocol.SessionInfo) error {
	stopCtx, cancel := context.WithTimeout(ctx, relayStopTimeout)
	defer cancel()
	_, err := forward[*protocol.Exited](stopCtx, d, protocol.TypeRelayStopAgent, &protocol.RelayStopAgent{
		NodeId:          remote.GetNodeId(),
		SessionId:       remote.GetId(),
		ParentSessionId: parent,
		ParentNodeId:    d.config().NodeID,
		Scope:           cmp.Or(remote.GetAgentScope(), remote.GetAgentProject().GetKey()),
	})
	if err != nil {
		return fmt.Errorf("%s did not stop the agent: %w", d.nodeName(remote.GetNodeId()), err)
	}
	d.projectAgents.markRemoteStopped(remote.GetId())
	return nil
}

// followRemoteChildren follows those of sessions, as other nodes have them,
// that an agent here spawned and that run: ones spawned before this daemon,
// or the parent's process, last started. One that has ended is left, for its
// parent may have been told.
func (d *Daemon) followRemoteChildren(sessions []*protocol.SessionInfo) {
	self := d.config().NodeID
	for _, info := range sessions {
		if info.GetParentSessionId() == "" || info.GetParentNodeId() != self || info.GetNodeId() == self ||
			info.GetState() != protocol.StateRunning || d.projectAgents.wasRemoteStopped(info.GetId()) {
			continue
		}
		parent, ok := d.sessions.get(info.GetParentSessionId())
		if !ok || parent.Info().GetState() == protocol.StateExited {
			continue
		}
		d.followRemoteChild(parent, info)
	}
}

// followRemoteChild follows child, on another node, for its parent, unless
// it is followed already.
func (d *Daemon) followRemoteChild(parent *session.Session, child *protocol.SessionInfo) {
	id, node := child.GetId(), child.GetNodeId()
	if _, followed := d.projectAgents.followedRemote.LoadOrStore(id, struct{}{}); followed {
		return
	}
	go func() {
		defer d.projectAgents.followedRemote.Delete(id)
		d.followRemoteProjectAgent(parent, id, node)
	}()
}

// followRemoteProjectAgent mirrors followProjectAgent for a child running on
// another node: keeps the parent's aggregate activity in step with the remote
// child's turns and delivers notes if it waits on the user or exits without
// reporting. A child whose node is out of reach may be at work all the same,
// and is followed on once the node is back.
func (d *Daemon) followRemoteProjectAgent(parent *session.Session, childID, nodeID string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	defer func() { parent.ReportSubagent("", childID, false, time.Now().UnixNano()) }()
	var watch childWatch
	for {
		if info := sessionOf(d.remoteChildren(parent.ID()), childID); info != nil {
			running := info.GetState() == protocol.StateRunning && info.GetStatus() != protocol.AgentDone && info.GetStatus() != protocol.AgentIdle && info.GetStatus() != protocol.AgentError
			parent.ReportSubagent("", childID, running, time.Now().UnixNano())
			if info.GetState() == protocol.StateExited {
				d.noteRemoteExit(info, parent.ID(), watch.workSince)
				return
			}
			d.noteChild(info, parent.ID(), &watch, time.Now())
		} else if d.hearsOf(nodeID) || d.projectAgents.wasRemoteStopped(childID) {
			return // its node no longer has it
		} else {
			parent.ReportSubagent("", childID, false, time.Now().UnixNano())
		}
		select {
		case <-tick.C:
		case <-parent.Done():
			return
		case <-d.ctx.Done():
			return
		}
	}
}
