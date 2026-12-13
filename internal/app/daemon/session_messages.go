package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// handleWatchMessages follows a session's messages for a front-end, on its
// node: those after the ones it has, then each that comes or changes how
// it stands, as one delivered does, until it hangs up.
func (d *Daemon) handleWatchMessages(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) (err error) {
	req, err := protocol.Body[*protocol.WatchMessages](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), req.GetSessionId()); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
		return d.relayToPeer(ctx, protocol.TypeWatchMessages, req, stream)
	}
	id := req.GetSessionId()
	var allow func(agentMessageRecord) bool
	if isFromPeer(ctx) {
		if !d.peerVisibleLocalSession(id) {
			return fmt.Errorf("unknown session %s", id)
		}
		known := map[string]bool{}
		if s, ok := d.sessions.get(id); ok {
			for _, info := range d.remoteAgents(d.projectScope(s.Info())) {
				known[info.GetId()] = true
			}
		}
		allow = d.peerMessageAllow(known)
	}
	h := watchStreamHangup(stream, nil)
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()
	// sent is how each message stood when the front-end was last sent it,
	// or had it: those through after_id it has as they stand now.
	sent := map[uint64]string{}
	first := true
	for {
		all, changed := d.projectAgents.messages.thread(id, allow)
		var news []*protocol.AgentMessage
		for _, msg := range all {
			if first && msg.GetId() <= req.GetAfterId() {
				sent[msg.GetId()] = msg.GetState()
				continue
			}
			if state, ok := sent[msg.GetId()]; !ok || state != msg.GetState() {
				news = append(news, msg)
				sent[msg.GetId()] = msg.GetState()
			}
		}
		// The first answer says the daemon follows, though it has none.
		if len(news) > 0 || first {
			if err := stream.Send(protocol.TypeSessionMessages, env.GetId(), &protocol.SessionMessages{Messages: news}); err != nil {
				return err
			}
			first = false
		}
		select {
		case <-changed:
		case err := <-h.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (d *Daemon) handleSendAgentMessage(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAgentMessage, func(req *protocol.SendAgentMessage) (*protocol.AgentMessage, error) {
		if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), req.GetSessionId()); err != nil {
			return nil, err
		}
		return d.sendUserMessage(isFromPeer(ctx), req.GetSessionId(), req.GetText())
	})
}

// sendUserMessage leaves text from the user in the inbox of session id's
// agent, when it takes messages; a peer's front-end, only of a session
// the peer sees.
func (d *Daemon) sendUserMessage(fromPeer bool, id, text string) (*protocol.AgentMessage, error) {
	if err := checkAgentText(text); err != nil {
		return nil, err
	}
	s, ok := d.sessions.get(id)
	if !ok || (fromPeer && !d.peerVisibleLocalSession(id)) {
		return nil, fmt.Errorf("no session %q runs on this node", id)
	}
	info := s.Info()
	if fromPeer && !d.peerVisibleSessionInfo(info) {
		return nil, fmt.Errorf("no session %q runs on this node", id)
	}
	if !d.takesMessages(info) {
		return nil, errors.New("the agent of this session takes no messages")
	}
	msg, err := d.projectAgents.messages.fromUser(id, text, d.projectScope(info))
	if err != nil {
		return nil, err
	}
	return msg.proto("pending"), nil
}
