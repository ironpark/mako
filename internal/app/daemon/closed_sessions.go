package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/fsutil"
)

// maxClosedSessions bounds how many closed sessions can still be reopened.
const maxClosedSessions = 50

// closedSessions holds the sessions closed last, the latest at the end, for
// reopenSession to bring back. Those the user closed are in memory alone, as
// the request environments of all are: a daemon that restarts lets go of them.
// The chats of the user's that a lead closed (closedSession.stoppedBy) are in
// the file path as well, for they may not have heard of it yet.
type closedSessions struct {
	mu   sync.Mutex
	list []closedSession
	path string // "" to save none
}

type closedSession struct {
	rec *sessionstore.Record
	env map[string]string
	ssh bool // of a direct SSH host, which peers are not to know of
	// archived is its place in the workspace's archive, nil for none.
	archived *protocol.ElementMeta
	// stoppedBy names the lead that closed it, a chat the user had put in its
	// team, nil for one the user closed. told is whether a window has said so.
	stoppedBy *protocol.SessionInfo
	told      bool
}

// stoppedChat is a closedSession with a stoppedBy as saved.
type stoppedChat struct {
	Record    *sessionstore.Record  `json:"record"`
	Archived  *protocol.ElementMeta `json:"archived,omitempty"`
	StoppedBy *protocol.SessionInfo `json:"stopped_by"`
	Told      bool                  `json:"told,omitempty"`
}

// load reads the chats saved at path, and saves them there from then on.
func (c *closedSessions) load(path string) (aside string, err error) {
	var saved []stoppedChat
	aside, err = loadKept(path, func(data []byte) error { return json.Unmarshal(data, &saved) })
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path = path
	for _, s := range saved {
		if s.Record != nil && s.Record.ID != "" && s.StoppedBy != nil {
			c.list = append(c.list, closedSession{rec: s.Record, archived: s.Archived, stoppedBy: s.StoppedBy, told: s.Told})
		}
	}
	return aside, nil
}

// saveLocked saves the chats that leads closed.
func (c *closedSessions) saveLocked() error {
	if c.path == "" {
		return nil
	}
	saved := []stoppedChat{}
	for _, s := range c.list {
		if s.stoppedBy != nil {
			saved = append(saved, stoppedChat{Record: s.rec, Archived: s.archived, StoppedBy: s.stoppedBy, Told: s.told})
		}
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return fsutil.Write(c.path, data)
}

// edit changes the list, and saves it if that changes what is saved.
func (c *closedSessions) edit(change func([]closedSession) []closedSession) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	type entry struct {
		rec  *sessionstore.Record
		told bool
	}
	saved := func() (entries []entry) {
		for _, s := range c.list {
			if s.stoppedBy != nil {
				entries = append(entries, entry{s.rec, s.told})
			}
		}
		return entries
	}
	before := saved()
	if c.list = change(c.list); slices.Equal(saved(), before) {
		return nil
	}
	return c.saveLocked()
}

// untold is how many chats leads closed that no window has told of.
func (c *closedSessions) untold() (n uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.list {
		if s.stoppedBy != nil && !s.told {
			n++
		}
	}
	return n
}

// tell are the chats untold counts, told from now on.
func (c *closedSessions) tell() (chats []closedSession, err error) {
	err = c.edit(func(list []closedSession) []closedSession {
		for i := range list {
			if s := &list[i]; s.stoppedBy != nil && !s.told {
				s.told = true
				chats = append(chats, *s)
			}
		}
		return list
	})
	return chats, err
}

func (c *closedSessions) index(id string) int {
	return slices.IndexFunc(c.list, func(s closedSession) bool { return s.rec.ID == id })
}

func (c *closedSessions) add(s closedSession) error {
	return c.edit(func(list []closedSession) []closedSession {
		list = append(withoutClosed(list, s.rec.ID), s)
		return slices.Delete(list, 0, max(len(list)-maxClosedSessions, 0))
	})
}

func (c *closedSessions) get(id string) (closedSession, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := c.index(id); i >= 0 {
		return c.list[i], true
	}
	return closedSession{}, false
}

func (c *closedSessions) drop(id string) error {
	return c.edit(func(list []closedSession) []closedSession { return withoutClosed(list, id) })
}

func withoutClosed(list []closedSession, id string) []closedSession {
	return slices.DeleteFunc(list, func(s closedSession) bool { return s.rec.ID == id })
}

// keepClosed keeps the session closed for reopenSession, and has the windows
// hear of a chat its lead closed.
func (d *Daemon) keepClosed(closed closedSession) {
	d.closedSaved(d.closed.add(closed))
	if closed.stoppedBy != nil {
		d.pokeStatus()
	}
}

// closedSaved logs that the chats leads closed could not be saved, if they
// could not. They are kept in memory still.
func (d *Daemon) closedSaved(err error) {
	if err != nil {
		d.log.Warn("the chats that leads closed were not saved", "err", err)
	}
}

// nameOnly is what a window calls session id by, nil for "".
func (d *Daemon) nameOnly(id string) *protocol.SessionInfo {
	if id == "" {
		return nil
	}
	info, _ := d.storeSessions().Info(id, nil)
	return &protocol.SessionInfo{
		Id: id, NodeId: d.config().NodeID, Agent: info.GetAgent(), Profile: info.GetProfile(),
		Name: info.GetName(), AutoTitle: info.GetAutoTitle(), Title: info.GetTitle(),
	}
}

// handleTakeStoppedChats serves the user's front-ends alone, as an agent that
// took a notice would keep it from them.
func (d *Daemon) handleTakeStoppedChats(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	if isExternalFrontEnd(ctx) {
		return errLeadUserOnly
	}
	return serve(d, ctx, stream, env, protocol.TypeStoppedChats, func(*protocol.TakeStoppedChats) (*protocol.StoppedChats, error) {
		return d.takeStoppedChats(), nil
	})
}

// takeStoppedChats are the chats leads closed that no window has told of. The
// one that asks does.
func (d *Daemon) takeStoppedChats() *protocol.StoppedChats {
	chats, err := d.closed.tell()
	d.closedSaved(err)
	out := &protocol.StoppedChats{}
	for _, c := range chats {
		rec := c.rec.Clone()
		leaveTeam(&rec.Def)
		out.Chats = append(out.Chats, &protocol.StoppedChat{Session: d.synthesizeStoppedInfo(rec, d.agents()), Lead: c.stoppedBy})
	}
	if len(chats) > 0 {
		d.pokeStatus()
	}
	return out
}

// leaveTeam has a closed session led by none. Who started it stays as it was.
func leaveTeam(def *sessionstore.Definition) {
	def.ParentID, def.Joined = "", false
}

// closedCopy is what reopenSession needs of session id, about to be deleted.
// s is its running instance, nil for none. There is none of a session with no
// request to start it by.
func (d *Daemon) closedCopy(id string, s *session.Session) (closedSession, bool) {
	rec, ok := d.storeSessions().Get(id)
	if !ok || rec.Def.Request == nil {
		return closedSession{}, false
	}
	rec = rec.Clone()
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
	d.closedSaved(d.closed.drop(id))
	return s, nil
}

// seedClosed puts the record and environment of a closed session back,
// stopped.
func (d *Daemon) seedClosed(lease *sessionstore.Lease, closed closedSession) error {
	rec := closed.rec.Clone()
	// A subagent whose parent was closed with it comes back on its own, and a
	// chat of the user's not to the lead that closed it.
	if def := &rec.Def; closed.stoppedBy != nil || def.ParentID != "" && def.ParentNodeID == "" && !d.storeSessions().HasRecord(def.ParentID) {
		leaveTeam(def)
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
