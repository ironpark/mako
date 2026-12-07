package daemon

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"

	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
)

// sessionMutex is the daemon's sessionMu: it guards the saved launches,
// and journals them to sessions.json. A critical section that changes
// d.saved either
//
//   - stages a snapshot of it (journalSessionsLocked), which its Unlock
//     writes once it has released the mutex, so a slow disk's fsync never
//     holds up the session lookups, hooks and mesh broadcasts that take
//     sessionMu; or
//   - writes it under the lock (saveSessionsLocked), when it must undo its
//     change, still holding the lock, should the write fail.
//
// A staged write still happens on the goroutine that staged it, before its
// Unlock returns: what a critical section journals is on disk once it has
// left the lock. A staged write that fails is logged and stays pending;
// flushSessions retries it and reports its error, which a launch must
// check before it acts on what it journaled.
type sessionMutex struct {
	mu      sync.Mutex
	journal sessionJournal
}

func (m *sessionMutex) Lock()         { m.mu.Lock() }
func (m *sessionMutex) TryLock() bool { return m.mu.TryLock() }

// Unlock releases the mutex, then writes what the critical section staged.
func (m *sessionMutex) Unlock() {
	j := &m.journal
	staged := j.stagedLocked
	j.stagedLocked = 0
	m.mu.Unlock()
	if staged == 0 {
		return
	}
	if err := j.flush(staged); err != nil {
		j.logger().Warn("sessions: launch history not saved", "path", j.lastPath(), "err", err)
	}
}

// sessionJournal writes the snapshots of d.saved that critical sections
// of sessionMu stage or commit, one at a time and the latest only: a write
// never replaces a newer generation with an older one.
//
// Lock order: sessionMutex.mu -> writeMu -> mu. A staged write takes
// writeMu without sessionMutex.mu, and never takes sessionMutex.mu.
type sessionJournal struct {
	// stagedLocked is the generation the current critical section staged,
	// 0 when none. Guarded by sessionMutex.mu.
	stagedLocked uint64

	// writeMu has one write at a time.
	writeMu sync.Mutex

	mu      sync.Mutex
	gen     uint64           // the latest generation staged
	written uint64           // the latest generation on disk
	pending *sessionSnapshot // the latest staged, nil once written

	log *slog.Logger
	// write replaces path's contents atomically; fsutil.Write when nil.
	// Tests' stand-in.
	write func(path string, data []byte) error
}

// sessionSnapshot is d.saved as a critical section left it: deep copies
// of its entries, which the marshaling off the lock may read while
// sessionMu's holders change the originals.
type sessionSnapshot struct {
	gen      uint64
	path     string
	nodeID   string
	sessions map[string]savedSession
}

// stage records sessions as the next generation to write; the caller
// holds sessionMutex.mu. The Unlock that ends its critical section
// writes it.
func (j *sessionJournal) stage(path, nodeID string, saved map[string]savedSession) {
	snap := &sessionSnapshot{path: path, nodeID: nodeID, sessions: make(map[string]savedSession, len(saved))}
	for id, entry := range saved {
		snap.sessions[id] = entry.clone()
	}
	j.mu.Lock()
	j.gen++
	snap.gen = j.gen
	j.pending = snap
	j.mu.Unlock()
	j.stagedLocked = snap.gen
}

// commit writes saved as the next generation, under the caller's
// sessionMutex.mu, which keeps saved from changing while it is marshaled.
// A generation staged before it is written with it. Should it fail,
// nothing pending changes: its caller undoes what it wrote.
func (j *sessionJournal) commit(path, nodeID string, saved map[string]savedSession) error {
	j.writeMu.Lock()
	defer j.writeMu.Unlock()
	j.mu.Lock()
	j.gen++
	gen := j.gen
	j.mu.Unlock()
	data, err := json.MarshalIndent(sessionFile{NodeID: nodeID, Sessions: saved}, "", "  ")
	if err == nil {
		err = j.writeFile(path, data)
	}
	if err != nil {
		return err
	}
	j.mu.Lock()
	j.written = gen
	if j.pending != nil && j.pending.gen < gen {
		j.pending = nil
	}
	j.mu.Unlock()
	return nil
}

// flush makes generation target durable: it returns once a write of it or
// of a later generation succeeded, or with the error of its own write.
func (j *sessionJournal) flush(target uint64) error {
	j.writeMu.Lock()
	defer j.writeMu.Unlock()
	j.mu.Lock()
	snap, written := j.pending, j.written
	j.mu.Unlock()
	if written >= target || snap == nil {
		return nil
	}
	data, err := json.MarshalIndent(sessionFile{NodeID: snap.nodeID, Sessions: snap.sessions}, "", "  ")
	if err == nil {
		err = j.writeFile(snap.path, data)
	}
	if err != nil {
		return err
	}
	j.mu.Lock()
	j.written = snap.gen
	if j.pending == snap {
		j.pending = nil
	}
	j.mu.Unlock()
	return nil
}

func (j *sessionJournal) writeFile(path string, data []byte) error {
	if j.write != nil {
		return j.write(path, data)
	}
	return fsutil.Write(path, data)
}

// flushAll makes every generation staged so far durable.
func (j *sessionJournal) flushAll() error {
	j.mu.Lock()
	target := j.gen
	j.mu.Unlock()
	return j.flush(target)
}

func (j *sessionJournal) lastPath() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pending != nil {
		return j.pending.path
	}
	return ""
}

func (j *sessionJournal) logger() *slog.Logger {
	if j.log != nil {
		return j.log
	}
	return slog.Default()
}

// flushSessions makes every change journaled so far durable, retrying a
// write that failed, and reports why it could not. The caller must not
// hold sessionMu.
func (d *Daemon) flushSessions() error { return d.sessionMu.journal.flushAll() }

// clone is a deep copy of e: one that shares no message, slice or pointer
// with it.
func (e savedSession) clone() savedSession {
	e.Info = proto.CloneOf(e.Info)
	e.Request = proto.CloneOf(e.Request)
	if e.ACP != nil {
		acp := *e.ACP
		e.ACP = &acp
	}
	e.ACPInit = bytes.Clone(e.ACPInit)
	e.PinnedRepo = cloneStringPtr(e.PinnedRepo)
	e.PinnedRemote = cloneStringPtr(e.PinnedRemote)
	e.Segments = slices.Clone(e.Segments)
	if e.PendingPromotion != nil {
		p := *e.PendingPromotion
		e.PendingPromotion = &p
	}
	if e.TurnCheckpoint != nil {
		c := *e.TurnCheckpoint
		e.TurnCheckpoint = &c
	}
	e.ResumeHint = e.ResumeHint.Clone()
	e.ExemptADBPorts = slices.Clone(e.ExemptADBPorts)
	return e
}
