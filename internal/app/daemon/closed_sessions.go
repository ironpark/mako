package daemon

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// maxClosedSessions bounds how many closed sessions can still be reopened.
const maxClosedSessions = 50

// closedSessions holds the sessions the user closed last, the latest at the
// end, for reopenSession to bring back. In memory alone, as their request
// environments are: a daemon that restarts lets go of them.
type closedSessions struct {
	mu   sync.Mutex
	list []closedSession
}

type closedSession struct {
	rec *sessionstore.Record
	env map[string]string
	ssh bool // of a direct SSH host, which peers are not to know of
	// archived is its place in the workspace's archive, nil for none.
	archived *protocol.ElementMeta
}

func (c *closedSessions) index(id string) int {
	return slices.IndexFunc(c.list, func(s closedSession) bool { return s.rec.ID == id })
}

func (c *closedSessions) add(s closedSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := c.index(s.rec.ID); i >= 0 {
		c.list = slices.Delete(c.list, i, i+1)
	}
	c.list = append(c.list, s)
	if over := len(c.list) - maxClosedSessions; over > 0 {
		c.list = slices.Delete(c.list, 0, over)
	}
}

func (c *closedSessions) get(id string) (closedSession, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := c.index(id); i >= 0 {
		return c.list[i], true
	}
	return closedSession{}, false
}

func (c *closedSessions) drop(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := c.index(id); i >= 0 {
		c.list = slices.Delete(c.list, i, i+1)
	}
}

// closedCopy is what reopenSession needs of session id, about to be deleted.
// s is its running instance, nil for none. There is none of a session with no
// request to start it by.
func (d *Daemon) closedCopy(id string, s *session.Session) (closedSession, bool) {
	rec, ok := d.storeSessions().Get(id)
	if !ok || rec.Def.Request == nil {
		return closedSession{}, false
	}
	if s != nil {
		// The record trails what a running session reports.
		info := s.Info()
		if title := info.GetTitle(); title != "" {
			rec.Meta.Title = title
		}
		if title := info.GetAutoTitle(); title != "" {
			rec.Meta.AutoTitle = title
		}
		if conversation := info.GetConversationId(); conversation != "" {
			rec.Conv.ConversationID = conversation
		}
		if transcript := s.TranscriptPath(); transcript != "" {
			rec.Conv.TranscriptPath = transcript
		}
	}
	rec.Checkpoint = nil // its git refs go with the session
	if isShellAgent(rec.Def.Request.GetAgent()) {
		rec.Def.Request.Args = nil // a command that ran once is not to run again
	}
	return closedSession{rec: rec, env: d.sessionRequestEnv(id), ssh: d.isLocalSSHSession(id), archived: d.archivedAs(id)}, true
}

// reopenSession brings back a session closed with closeReopenable, under the
// same ID. If it does not start, it is closed as before and can be asked for
// again. One that is not closed is resumed as resumeSession does.
func (d *Daemon) reopenSession(ctx context.Context, id string) (*session.Session, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseResume)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	// The session may have closed while this waited for the lease.
	if err := d.denyPeerSSHTarget(ctx, "", id); err != nil {
		return nil, err
	}
	if _, live := d.sessions.get(id); live || d.storeSessions().HasRecord(id) {
		return d.resumeSessionWithLease(ctx, lease)
	}
	closed, ok := d.closed.get(id)
	if !ok {
		return nil, &protocol.CodedError{Code: protocol.CodeNotKept, Message: fmt.Sprintf("session %q is no longer kept to reopen", id)}
	}
	if err := d.seedClosed(lease, closed); err != nil {
		return nil, err
	}
	d.hosts.reopen(id)
	s, err := d.resumeSessionWithLease(ctx, lease)
	if err != nil {
		d.unseedClosed(lease)
		return nil, err
	}
	d.closed.drop(id)
	return s, nil
}

// seedClosed puts the record and environment of a closed session back,
// stopped.
func (d *Daemon) seedClosed(lease *sessionstore.Lease, closed closedSession) error {
	rec := closed.rec.Clone()
	// A subagent whose parent was closed with it comes back on its own, as does
	// one whose lead the user put in its own team meanwhile.
	if def := &rec.Def; def.ParentID != "" && def.ParentNodeID == "" {
		if !d.storeSessions().HasRecord(def.ParentID) {
			def.ParentID, def.Joined = "", false
		} else if d.inTeamOf(def.ParentID, rec.ID) {
			def.StartedBy = def.Starter()
			def.ParentID, def.Joined = "", false
		}
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.SeedRecord(lease, *rec)
		return err
	}); err != nil {
		return err
	}
	d.setSessionRequestEnv(rec.ID, closed.env)
	d.workspace.noteReopened(rec.ID)
	if closed.archived != nil {
		asked := &protocol.HLC{Logical: 1}
		d.editArchived(rec.ID, &protocol.ElementMeta{AddedAt: asked, Rank: closed.archived.GetRank(), RankClock: asked})
	}
	return nil
}

// archivedAs is the place of session id in the workspace's archive, nil for
// none.
func (d *Daemon) archivedAs(id string) *protocol.ElementMeta {
	st := d.workspace.get(false).GetState()
	if !slices.Contains(workspace.ArchivedSessions(st), id) {
		return nil
	}
	return st.GetArchivedSessions()[id]
}

// unarchiveDeleted takes session id, deleted, out of the workspace's archive.
// Its node does, as others cannot tell it from one out of reach, and keeps it
// out if it is archived by an edit that comes later.
func (d *Daemon) unarchiveDeleted(id string) {
	changed, err := d.workspace.noteDeleted(id)
	if err != nil {
		d.log.Warn("the archive was not changed", "session", id, "err", err)
	}
	if changed {
		d.workspaceChanged()
	}
}

// editArchived edits the entry of session id in the workspace's archive.
func (d *Daemon) editArchived(id string, edit *protocol.ElementMeta) {
	changed, err := d.workspace.edit(&protocol.WorkspaceState{ArchivedSessions: map[string]*protocol.ElementMeta{id: edit}})
	if err != nil {
		d.log.Warn("the archive was not changed", "session", id, "err", err)
	}
	if changed {
		d.workspaceChanged()
	}
}

// unseedClosed undoes seedClosed, the session not having started.
func (d *Daemon) unseedClosed(lease *sessionstore.Lease) {
	id := lease.SessionID()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.DeleteSession(lease)
	}); err != nil {
		d.log.Warn("a session that could not be reopened stays listed", "session", id, "err", err)
		return
	}
	d.unarchiveDeleted(id)
	d.deleteSessionRequestEnv(id)
	d.forgetHost(id)
	d.pokeStatus()
}
