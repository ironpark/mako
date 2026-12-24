package daemon

import (
	"slices"
	"sync"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// maxClosedSessions bounds how many closed sessions can still be reopened.
const maxClosedSessions = 50

// closedSessions holds the sessions closed last, the latest at the end, so
// that ResumeSession can bring one back. In memory alone, as their request
// environments are: a daemon that restarts lets go of them.
type closedSessions struct {
	mu   sync.Mutex
	list []closedSession
}

type closedSession struct {
	rec *sessionstore.Record
	env map[string]string
}

func (c *closedSessions) add(s closedSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, s)
	if over := len(c.list) - maxClosedSessions; over > 0 {
		c.list = slices.Delete(c.list, 0, over)
	}
}

// take removes and returns the closed session id.
func (c *closedSessions) take(id string) (closedSession, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.list, func(s closedSession) bool { return s.rec.ID == id })
	if i < 0 {
		return closedSession{}, false
	}
	s := c.list[i]
	c.list = slices.Delete(c.list, i, i+1)
	return s, true
}

// keepClosed keeps session id, about to be deleted, for reopenClosed. info is
// what its program last reported, nil when it was not running.
func (d *Daemon) keepClosed(id string, info *protocol.SessionInfo, transcript string) {
	rec, ok := d.storeSessions().Get(id)
	if !ok {
		return
	}
	// The record trails what a running session reports.
	if title := info.GetTitle(); title != "" {
		rec.Meta.Title = title
	}
	if title := info.GetAutoTitle(); title != "" {
		rec.Meta.AutoTitle = title
	}
	if conversation := info.GetConversationId(); conversation != "" {
		rec.Conv.ConversationID = conversation
	}
	if transcript != "" {
		rec.Conv.TranscriptPath = transcript
	}
	rec.Checkpoint = nil // its git refs go with the session
	d.closed.add(closedSession{rec: rec, env: d.sessionRequestEnv(id)})
}

// reopenClosed puts the record of a session closed lately back in the store,
// stopped, for a resume under lease to start. It does nothing for a session
// that is still kept, or that was never closed here.
func (d *Daemon) reopenClosed(lease *sessionstore.Lease) error {
	id := lease.SessionID()
	if d.storeSessions().HasRecord(id) {
		return nil
	}
	s, ok := d.closed.take(id)
	if !ok {
		return nil
	}
	// A subagent whose parent was closed with it comes back on its own.
	if def := &s.rec.Def; def.ParentID != "" && def.ParentNodeID == "" && !d.storeSessions().HasRecord(def.ParentID) {
		def.ParentID = ""
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.SeedRecord(lease, *s.rec)
		return err
	}); err != nil {
		d.closed.add(s)
		return err
	}
	d.setSessionRequestEnv(id, s.env)
	return nil
}
