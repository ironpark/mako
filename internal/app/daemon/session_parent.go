package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// An agent leads those it spawned, and those the user put in its team
// (SetSessionParent). Who leads a session is in its record, which every reader
// asks, so that a change of it counts at once for all of them.

var (
	errLeadUserOnly = errors.New("only the user can change an agent's team, from a mako window")
	errLeadAgents   = errors.New("only an agent of this node can join another's team")
	errLeadSandbox  = errors.New("an agent cannot join the team of one in a stricter sandbox, which could not reach it")
)

// handleSetSessionParent serves the user's front-ends alone. An agent's token
// opens the agents' own sockets, which have no such request.
func (d *Daemon) handleSetSessionParent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	if isExternalFrontEnd(ctx) {
		return errLeadUserOnly // before it goes to another node, as the user's
	}
	return serve(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.SetSessionParent) (*protocol.SessionInfo, error) {
		return d.setSessionParent(strings.TrimSpace(r.GetSessionId()), strings.TrimSpace(r.GetParentSessionId()), r.FromSessionId)
	})
}

// setSessionParent puts session id in the team of session parent, or in none
// with "", and tells it, the lead it gets and the one it leaves. With from it
// does so only while that session leads it, "" for none.
func (d *Daemon) setSessionParent(id, parent string, from *string) (*protocol.SessionInfo, error) {
	ids := []string{id}
	if parent != "" {
		ids = append(ids, parent)
	}
	for _, one := range ids {
		info, ok := d.storeSessions().Info(one, nil)
		if !ok {
			return nil, fmt.Errorf("%w %q", errUnknownSession, one)
		}
		if !isAgent(info) || d.isLocalSSHSession(one) {
			return nil, errLeadAgents
		}
	}
	if parent != "" && d.inTeamOf(parent, id) {
		return nil, sessionstore.ErrOwnTeam
	}
	var prev string
	var changed bool
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) (err error) {
		for _, one := range ids {
			if tx.Closing(one) {
				return fmt.Errorf("session %q is being closed", one)
			}
		}
		if rec, ok := tx.Record(id); ok && from != nil && rec.Def.ParentID != *from {
			return &protocol.CodedError{Code: protocol.CodeChanged, Message: "the agent's team has changed since"}
		}
		if parent != "" {
			mine, known := tx.Sandbox(id)
			lead, leadKnown := tx.Sandbox(parent)
			if !known || !leadKnown || sandboxTier(lead) < sandboxTier(mine) {
				return errLeadSandbox
			}
		}
		prev, changed, err = tx.SetParent(id, parent)
		return err
	}); err != nil {
		return nil, err
	}
	info, _ := d.storeSessions().Info(id, nil)
	if info == nil {
		return nil, fmt.Errorf("%w %q", errUnknownSession, id) // deleted meanwhile
	}
	if changed {
		d.tellLead(info, prev, "The user took it out of your team.")
		d.tellLead(info, parent, "The user put it in your team. You can message it, watch it and stop it as an agent you spawned.")
		d.tellMember(info, prev, parent)
		d.leadChanged(id)
		d.pokeStatus()
	}
	return d.withHead(info), nil
}

// leadChanged has the lead session id has by now follow it, and its viewers see
// the change.
func (d *Daemon) leadChanged(id string) {
	if s, ok := d.sessions.get(id); ok {
		d.leads.move(d, s)
	}
	d.live.notifyChanged(id)
}

// leadDeleted has the agents led, those session lead led until it was deleted,
// go on in no team, and tells them so.
func (d *Daemon) leadDeleted(lead string, led []string) {
	for _, id := range led {
		d.leadChanged(id)
		info, ok := d.storeSessions().Info(id, nil)
		if !ok || info.GetParentSessionId() != "" || !isAgent(info) || !d.supportsAgentMCP(info.GetAgent(), info.GetProfile(), d.agents()) {
			continue // another leads it by now, or it reads no notes
		}
		// Kept for one not running yet, as when a restarted daemon ends a close.
		d.noteParent(&protocol.SessionInfo{Id: lead, Project: info.GetProject()}, id, "The agent that led you was closed, and you are in no team now. Report to the user from now on, not to it.")
	}
}

// tellMember leaves Mako's note to the agent info that parent leads it now, or
// with "" that prev does no more, whose instructions name the lead it had as
// it started.
func (d *Daemon) tellMember(info *protocol.SessionInfo, prev, parent string) {
	text := "The user put you in its team. It can message you, read you and stop you. Report to it from now on, and to no other parent you were told of."
	if parent == "" {
		text = "The user took you out of its team. Report to the user from now on, not to it."
	} else if d.sandboxReach(info.GetId(), parent, true) != nil {
		text = "The user put you in its team. It can message you, read you and stop you. Your sandbox keeps you from messaging it: leave your results in your replies, where it reads them."
	}
	lead, ok := d.storeSessions().Info(cmp.Or(parent, prev), nil)
	if !ok || !d.canReceiveAgentMessage(info) {
		return
	}
	d.noteParent(lead, info.GetId(), text)
}

// tellLead leaves Mako's note about the agent info to lead, unless that is no
// agent that takes messages.
func (d *Daemon) tellLead(info *protocol.SessionInfo, lead, text string) {
	to, ok := d.storeSessions().Info(lead, nil)
	if lead == "" || !ok || !d.canReceiveAgentMessage(to) {
		return
	}
	d.noteParent(info, lead, text)
}

// leadOf is the session that leads peer's, and its node when another.
func (d *Daemon) leadOf(peer *agentPeer) (id, node string) {
	if rec, ok := d.savedRecord(peer.id); ok {
		return rec.Def.ParentID, rec.Def.ParentNodeID
	}
	return peer.parent, peer.parentNode
}

// reachable reports whether the agent of session from, in scope, may message
// and watch the one of info: it is of the same project, or the two are a lead
// and one of its team, whose projects may differ.
func (d *Daemon) reachable(scope, from string, info *protocol.SessionInfo) bool {
	return d.inProject(scope, info) || isAgent(info) && (d.isLeadOf(from, info.GetId()) || d.isLeadOf(info.GetId(), from))
}

// readable is reachable for what the agent of info says and prints, which one
// of its team does not read from another project: reporting takes messages alone.
func (d *Daemon) readable(scope, from string, info *protocol.SessionInfo) bool {
	return d.inProject(scope, info) || isAgent(info) && d.leadsHere(from, info.GetId())
}

// leadsHere reports whether session lead leads session id, both this node's.
func (d *Daemon) leadsHere(lead, id string) bool {
	rec, ok := d.savedRecord(id)
	return ok && lead != "" && rec.Def.ParentID == lead && rec.Def.ParentNodeID == ""
}

// isLeadOf is leadsHere for two of which one may be another node's: one that an
// agent here started there, or one there that started an agent here.
func (d *Daemon) isLeadOf(lead, id string) bool {
	if d.leadsHere(lead, id) {
		return true
	}
	if rec, ok := d.savedRecord(id); ok {
		node := rec.Def.ParentNodeID
		return lead != "" && rec.Def.ParentID == lead && node != "" && sessionOf(d.elsewhereAgents(), lead).GetNodeId() == node
	}
	return sessionOf(d.remoteChildren(lead), id) != nil
}

// leadFollows has each running agent followed for the one that leads it now.
type leadFollows struct {
	mu   sync.Mutex
	runs map[*session.Session]leadFollow
}

type leadFollow struct {
	lead string
	stop context.CancelFunc
	done chan struct{}
}

// follow follows s, which just started, for its lead. One that has exited by
// now is told of too.
func (l *leadFollows) follow(d *Daemon, s *session.Session) { l.set(d, s, true) }

// move follows s for the lead it has now. Its new lead is not told of an exit
// from before.
func (l *leadFollows) move(d *Daemon, s *session.Session) { l.set(d, s, false) }

// set follows s for its lead as its record has it, in place of the one it
// was followed for, which no longer counts it as at work for it.
func (l *leadFollows) set(d *Daemon, s *session.Session, exited bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lead := ""
	if rec, ok := d.savedRecord(s.ID()); ok && rec.Def.ParentNodeID == "" {
		lead = rec.Def.ParentID
	}
	was, followed := l.runs[s]
	if followed && was.lead == lead {
		return
	}
	if followed {
		was.stop()
		<-was.done
		delete(l.runs, s)
		if old, ok := d.sessions.get(was.lead); ok {
			old.ReportSubagent("", s.ID(), false, time.Now().UnixNano())
		}
	}
	if lead == "" || !exited && s.Info().GetState() == protocol.StateExited {
		return
	}
	d.reportProjectAgent(s, lead)
	ctx, stop := context.WithCancel(d.ctx)
	run := leadFollow{lead: lead, stop: stop, done: make(chan struct{})}
	if l.runs == nil {
		l.runs = map[*session.Session]leadFollow{}
	}
	l.runs[s] = run
	go func() {
		defer stop()
		d.followProjectAgent(ctx, s, lead)
		close(run.done)
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.runs[s].done == run.done {
			delete(l.runs, s)
		}
	}()
}

// inTeamOf reports whether session id of this node is session top, or in its
// team at any depth, by way of other nodes too.
func (d *Daemon) inTeamOf(id, top string) bool {
	self := d.config().NodeID
	parents := workspace.ParentsOf(d.allSessions())
	key, goal := workspace.SessionKey(self, id), workspace.SessionKey(self, top)
	for seen := map[string]bool{}; key != "" && !seen[key]; key = parents[key] {
		if key == goal {
			return true
		}
		seen[key] = true
	}
	return false
}
