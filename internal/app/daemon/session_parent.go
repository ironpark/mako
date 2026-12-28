package daemon

import (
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
	return serve(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.SetSessionParent) (*protocol.SessionInfo, error) {
		if isExternalFrontEnd(ctx) {
			return nil, errLeadUserOnly
		}
		return d.setSessionParent(strings.TrimSpace(r.GetSessionId()), strings.TrimSpace(r.GetParentSessionId()))
	})
}

// setSessionParent puts session id in the team of session parent, or in none
// with "", and tells the lead it gets and the one it leaves.
func (d *Daemon) setSessionParent(id, parent string) (*protocol.SessionInfo, error) {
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
	if parent != "" {
		if d.inTeamOf(parent, id) {
			return nil, sessionstore.ErrOwnTeam
		}
		mine, _ := d.storeSessions().Sandbox(id)
		if lead, _ := d.storeSessions().Sandbox(parent); sandboxTier(lead) < sandboxTier(mine) {
			return nil, errLeadSandbox
		}
	}
	var prev string
	var changed bool
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) (err error) {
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
		if s, ok := d.sessions.get(id); ok {
			d.leads.follow(d, s)
		}
		d.tellLead(info, prev, "The user took it out of your team.")
		d.tellLead(info, parent, "The user put it in your team. You can message it, watch it and stop it as an agent you spawned.")
		d.live.notifyChanged(id)
		d.pokeStatus()
	}
	return d.withHead(info), nil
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

// outlivesLead reports whether the user put the session of rec in the team of
// one that is deleted by now. It is back in that team if that is brought back.
func (d *Daemon) outlivesLead(rec *sessionstore.Record) bool {
	return rec.Def.Joined && !d.storeSessions().HasRecord(rec.Def.ParentID)
}

// leadOf is the session that leads peer's, and its node when another; "" for
// none, or one deleted by now.
func (d *Daemon) leadOf(peer *agentPeer) (id, node string) {
	if rec, ok := d.savedRecord(peer.id); ok {
		if d.outlivesLead(rec) {
			return "", ""
		}
		return rec.Def.ParentID, rec.Def.ParentNodeID
	}
	return peer.parent, peer.parentNode
}

// reachable reports whether the agent of session from, in scope, may message,
// read and watch the one of info: it is of the same project, or the two are a
// lead and one of its team, whose projects may differ.
func (d *Daemon) reachable(scope, from string, info *protocol.SessionInfo) bool {
	return d.inProject(scope, info) || isAgent(info) && (d.leadsHere(from, info.GetId()) || d.leadsHere(info.GetId(), from))
}

// leadsHere reports whether session lead leads session id, both this node's.
func (d *Daemon) leadsHere(lead, id string) bool {
	rec, ok := d.savedRecord(id)
	return ok && lead != "" && rec.Def.ParentID == lead && rec.Def.ParentNodeID == ""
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

// follow follows s for its lead as its record has it, in place of the one it
// was followed for, which no longer counts it as at work for it.
func (l *leadFollows) follow(d *Daemon, s *session.Session) {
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
	if lead == "" {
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
