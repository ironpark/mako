package daemon

import (
	"context"

	"github.com/ironpark/mako/internal/wire/config"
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
	d.sessionMu.Lock()
	parents := map[string]string{}
	for id, saved := range d.saved {
		parents[id] = saved.ParentID
	}
	d.sessionMu.Unlock()
	out := &protocol.ProjectAgents{Project: scope}
	members := map[string]bool{}
	for i, info := range all {
		if scopes[i] != scope || !isAgent(info) {
			continue
		}
		out.Agents = append(out.Agents, &protocol.ProjectAgent{Session: withoutCommand(info), ParentSessionId: parents[info.GetId()], Messaging: d.takesMessages(info)})
		members[info.GetId()] = true
	}
	// The project's agents on other nodes, whose inboxes are theirs.
	for _, info := range d.remoteAgents(scope) {
		if fromPeer && config.IsSSHNodeID(info.GetNodeId()) {
			continue
		}
		out.Agents = append(out.Agents, &protocol.ProjectAgent{Session: withoutCommand(info), ParentSessionId: info.GetParentSessionId(), Messaging: info.GetAgentMessaging()})
	}
	limit := int(min(req.GetMessageLimit(), 100))
	if limit == 0 {
		limit = 50
	}
	pending, messages := d.projectAgents.messages.monitor(scope, members, limit)
	out.Messages = messages
	for _, agent := range out.Agents {
		agent.PendingMessages = pending[agent.GetSession().GetId()]
	}
	return out, nil
}
