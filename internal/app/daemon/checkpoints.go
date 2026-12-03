package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
)

// A turn's checkpoint is its session's work tree as the turn finds it, for
// the rewind dialog to restore and the Latest Turn diff scope to diff from.
// It is captured here alone, as the agent's prompt hook runs: the hook waits
// for it, and the agent for the hook, so the turn edits nothing before it is
// taken.

// checkpointTimeout bounds a capture, which the turn waits on: a work tree
// too big to capture in it goes without.
const checkpointTimeout = 4 * time.Second

// turnWait is how long a turn's hook waits on its checkpoint, within the
// agents' own wait on a hook (agent.HookTimeout).
const turnWait = checkpointTimeout + time.Second

// turnHooks are the hook events a turn starts with, by the names the
// agents give them: their hook waits for the daemon to hang up.
var turnHooks = []string{"UserPromptSubmit", "PreInvocation"}

// startsTurn reports whether a hook's event starts a turn.
func startsTurn(event string) bool { return slices.Contains(turnHooks, event) }

// turnCheckpointRecord remembers the outcome of a session's latest turn
// checkpoint capture. When captured is true and commit is "", the latest
// turn's capture failed or timed out so latest_turn does not silently fall
// back to a stale checkpoint from an earlier turn.
type turnCheckpointRecord struct {
	commit      string
	worktreeKey string
	createdAt   int64
	captured    bool
	seq         uint64
}

// turnCheckpoints says of each session whether its turn under way has its
// checkpoint and records each session's latest turn checkpoint SHA.
type turnCheckpoints struct {
	mu      sync.Mutex
	open    map[string]int64                // the hook seq each session's turn under way started at
	records map[string]turnCheckpointRecord // latest turn checkpoint record per session
	seq     uint64
}

// start reports whether a turn of session id starts with a prompt event
// of hook seq seq, one the agent said the prompt of, or not, marking it
// under way.
func (t *turnCheckpoints) start(id string, seq int64, prompted bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.open[id]; ok && !prompted {
		return false
	}
	if t.open == nil {
		t.open = map[string]int64{}
	}
	t.open[id] = seq
	return true
}

// record stores the latest turn checkpoint outcome for session id.
func (t *turnCheckpoints) record(id string, entry gitops.CheckpointEntry, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.records == nil {
		t.records = map[string]turnCheckpointRecord{}
	}
	t.seq++
	if !ok {
		t.records[id] = turnCheckpointRecord{captured: true, seq: t.seq}
		return
	}
	t.records[id] = turnCheckpointRecord{
		commit:      entry.Commit,
		worktreeKey: entry.WorktreeKey,
		createdAt:   entry.CreatedAt,
		captured:    true,
		seq:         t.seq,
	}
}

// latest returns the recorded latest turn checkpoint for session id.
func (t *turnCheckpoints) latest(id string) (turnCheckpointRecord, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[id]
	return rec, ok
}

// hasCheckpoint reports whether session id currently has a recorded turn checkpoint SHA.
func (t *turnCheckpoints) hasCheckpoint(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[id]
	return ok && rec.commit != ""
}

// stampPart returns a short token folded into SessionInfo.GitStamp so
// followDiffChanges and mako-git automatically invalidate when a new turn
// checkpoint is captured (or fails).
func (t *turnCheckpoints) stampPart(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[id]
	if !ok || !rec.captured {
		return ""
	}
	if rec.commit == "" {
		return "none"
	}
	return rec.commit[:min(len(rec.commit), 12)]
}

// end marks session id's turn over, on an event of hook seq seq: one the
// agent ran before the turn started, and the daemon reads late, ends an
// earlier turn.
func (t *turnCheckpoints) end(id string, seq int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if started, ok := t.open[id]; ok && started <= seq {
		delete(t.open, id)
	}
}

// drop forgets session id, closed for good.
func (t *turnCheckpoints) drop(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.open, id)
	delete(t.records, id)
}

// snapshotTreeCache caches temporary worktree snapshot trees T per
// (canonical worktree root, stamp) for latest_turn queries, computed strictly
// on-demand and invalidated on git mutations or short TTL.
type snapshotTreeCache struct {
	mu      sync.Mutex
	entries map[string]snapshotTreeEntry
}

type snapshotTreeEntry struct {
	stamp string
	tree  string
	at    time.Time
}

const snapshotTreeMaxAge = 2 * time.Second

func (c *snapshotTreeCache) get(root, stamp string) (string, bool) {
	key := cleanPath(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.stamp != stamp || time.Since(e.at) > snapshotTreeMaxAge {
		return "", false
	}
	return e.tree, true
}

func (c *snapshotTreeCache) put(root, stamp, tree string) {
	if tree == "" {
		return
	}
	key := cleanPath(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= 64 {
		c.entries = map[string]snapshotTreeEntry{}
	}
	c.entries[key] = snapshotTreeEntry{stamp: stamp, tree: tree, at: time.Now()}
}

func (c *snapshotTreeCache) invalidate(root string) {
	key := cleanPath(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if root == "" {
		c.entries = nil
		return
	}
	delete(c.entries, key)
	// Also clear entries sharing the same prefix when root is a subfolder or parent.
	for k := range c.entries {
		if k == key || filepath.Dir(k) == key {
			delete(c.entries, k)
		}
	}
}

// checkpointTurn captures the checkpoint of the turn ev, of hook seq seq,
// starts, if it starts one, within checkpointTimeout of ctx, the daemon's.
func (d *Daemon) checkpointTurn(ctx context.Context, s *session.Session, seq int64, ev agent.Event) {
	root := s.Info().GetProject()
	if root == "" || !d.turns.start(s.ID(), seq, ev.Prompt != "") {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointTimeout)
	defer cancel()
	cp := gitops.Checkpoint{Kind: gitops.CheckpointTurn, Session: s.ID(), Prompt: gitops.PromptKey(ev.Prompt)}
	entry, err := gitops.CaptureSnapshot(ctx, root, cp)
	switch {
	case err == nil:
		d.turns.record(s.ID(), entry, true)
		d.heads.invalidate(root)
		d.snapCache.invalidate(root)
		d.pokeStatus()
	case errors.Is(err, gitops.ErrNoWorkTree):
		// Not a git work tree: leave no checkpoint recorded.
	default:
		// Capture timed out or failed: explicitly record "" so latest_turn
		// does not silently diff against an older turn's checkpoint.
		d.turns.record(s.ID(), gitops.CheckpointEntry{}, false)
		d.heads.invalidate(root)
		d.snapCache.invalidate(root)
		d.pokeStatus()
		d.log.Warn("checkpoint not captured", "session", s.ID(), "err", err)
	}
}

// dropCheckpoints drops the turn checkpoints of session id, closed for
// good, in its project at root (falling back to repo if root was a
// worktree that has already been removed).
func (d *Daemon) dropCheckpoints(id, root, repo string) {
	d.turns.drop(id)
	target := root
	if target == "" {
		target = repo
	}
	if target == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, time.Minute)
		defer cancel()
		err := gitops.DeleteCheckpoints(ctx, target, id)
		if err != nil && repo != "" && repo != target {
			err = gitops.DeleteCheckpoints(ctx, repo, id)
		}
		if err != nil {
			d.log.Debug("checkpoints not dropped", "session", id, "err", err)
		}
	}()
}
