package daemon

import (
	"context"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) handleReadProjectAgents(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeProjectAgents, func(req *protocol.ReadProjectAgents) (*protocol.ProjectAgents, error) {
		return d.readProjectAgents(ctx, req)
	})
}

func (d *Daemon) readProjectAgents(ctx context.Context, req *protocol.ReadProjectAgents) (*protocol.ProjectAgents, error) {
	if err := absolute(req.GetPath()); err != nil {
		return nil, err
	}
	fromPeer := isFromPeer(ctx)
	all := d.listSessionsForCaller(fromPeer)
	// Each session's project, worked out once: it reads the folders.
	scopes := make([]string, len(all))
	for i, info := range all {
		scopes[i] = d.projectScope(info)
	}
	// The folder's project, or the project of a session working in it, as
	// a worktree's is its repository's.
	scope := d.projectScope(&protocol.SessionInfo{Project: req.GetPath()})
	path := cleanPath(req.GetPath())
	for i, info := range all {
		if cleanPath(info.GetProject()) == path {
			scope = scopes[i]
			break
		}
	}
	parents := map[string]string{}
	for _, saved := range d.storeSessions().AllRecords() {
		parentID := saved.Def.ParentID
		if fromPeer {
			parentID, _ = d.maskPeerParent(saved.Def.ParentID, saved.Def.ParentNodeID)
		}
		parents[saved.ID] = parentID
	}
	out := &protocol.ProjectAgents{Project: scope}
	members := map[string]bool{}
	for i, info := range all {
		if scopes[i] != scope || !isAgent(info) {
			continue
		}
		out.Agents = append(out.Agents, &protocol.ProjectAgent{Session: withoutCommand(info), ParentSessionId: parents[info.GetId()], Messaging: d.canReceiveAgentMessage(info)})
		members[info.GetId()] = true
	}
	// The project's agents on other nodes, whose inboxes are theirs.
	knownRemote := map[string]bool{}
	for _, info := range d.remoteAgents(scope) {
		if fromPeer && !d.peerVisibleSessionInfo(info) {
			continue
		}
		knownRemote[info.GetId()] = true
		parentID := info.GetParentSessionId()
		if fromPeer && !d.peerVisibleNode(info.GetParentNodeId()) {
			parentID = ""
		}
		out.Agents = append(out.Agents, &protocol.ProjectAgent{Session: withoutCommand(info), ParentSessionId: parentID, Messaging: info.GetAgentMessaging()})
	}
	limit := int(min(req.GetMessageLimit(), 100))
	if limit == 0 {
		limit = 50
	}
	var allow func(agentMessageRecord) bool
	if fromPeer {
		allow = d.peerMessageAllow(knownRemote)
	}
	pending, messages := d.projectAgents.messages.monitorFiltered(scope, members, limit, allow)
	out.Messages = messages
	for _, agent := range out.Agents {
		agent.PendingMessages = pending[agent.GetSession().GetId()]
	}
	return out, nil
}

// peerMessageAllow is which of this node's messages a peer may read:
// none of a session reached over direct SSH, an event only to a session
// it sees, and of a message kept before records were stamped, only one
// between sessions it sees here or knows on other nodes (knownRemote).
func (d *Daemon) peerMessageAllow(knownRemote map[string]bool) func(agentMessageRecord) bool {
	return func(rec agentMessageRecord) bool {
		if rec.LocalOnly {
			return false
		}
		msg := rec.Message
		if d.isLocalSSHSession(msg.From) || d.isLocalSSHSession(msg.To) {
			return false
		}
		if msg.Event || msg.From == windowSender {
			return d.peerVisibleLocalSession(msg.To)
		}
		if !rec.Stamped {
			for _, id := range []string{msg.From, msg.To} {
				id = strings.TrimSpace(id)
				if id == "" || id == windowSender || id == userSender {
					continue
				}
				if !d.peerVisibleLocalSession(id) && !knownRemote[id] {
					return false
				}
			}
		}
		return true
	}
}
