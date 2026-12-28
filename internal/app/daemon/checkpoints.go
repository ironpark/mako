package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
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

// turnCheckpointRecord remembers the outcome of a session's latest turn
// checkpoint capture. When captured is true and commit is "", the latest
// turn's capture failed or timed out so latest_turn does not silently fall
// back to a stale checkpoint from an earlier turn.
type turnCheckpointRecord struct {
	commit      string
	worktreeKey string
	createdAt   int64
	disabled    string
	captured    bool
	seq         uint64
}

// turnCheckpoints says of each session whether its turn under way has its
// checkpoint and records each session's latest turn checkpoint SHA.
type turnCheckpoints struct {
	mu      sync.Mutex
	open    map[string]openTurn             // each session's turn under way
	records map[string]turnCheckpointRecord // latest turn checkpoint record per session
	seq     uint64
}

// openTurn is a turn under way.
type openTurn struct {
	seq    int64  // the hook seq it started at
	prompt string // what it started with, "" where the agent did not say
	held   bool   // the agent has ended it but for work in the background
}

// start reports whether a turn of session id starts with a prompt event
// of hook seq seq, prompt being what the agent said of it, marking it under
// way.
func (t *turnCheckpoints) start(id string, seq int64, prompt string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.open[id]; ok && prompt == "" {
		return false
	}
	if t.open == nil {
		t.open = map[string]openTurn{}
	}
	t.open[id] = openTurn{seq: seq, prompt: prompt}
	return true
}

// hold marks session id's turn as ended at seq but for background work: the
// turn the agent takes once that ends goes on with it.
func (t *turnCheckpoints) hold(id string, seq int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if turn, ok := t.open[id]; ok && turn.seq <= seq {
		turn.held = true
		t.open[id] = turn
	}
}

// beganWith reports whether session id is on a turn that started at seq since or
// later with prompt, or with one the agent does not say.
func (t *turnCheckpoints) beganWith(id string, since int64, prompt string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	turn, ok := t.open[id]
	plain := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	return ok && turn.seq >= since && (turn.prompt == "" || strings.Contains(plain(turn.prompt), plain(prompt)))
}

// resumes reports whether a prompt event goes on with the turn held of
// session id: the agent repeats the prompt of that one.
func (t *turnCheckpoints) resumes(id, prompt string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	turn := t.open[id]
	return turn.held && turn.prompt == prompt
}

// idle is end on word that the agent idles, as it does in a turn held.
func (t *turnCheckpoints) idle(id string, seq int64) {
	t.mu.Lock()
	held := t.open[id].held
	t.mu.Unlock()
	if !held {
		t.end(id, seq)
	}
}

// record stores the latest turn checkpoint outcome for session id and returns
// the stored record for persistence.
func (t *turnCheckpoints) record(id string, entry gitops.CheckpointEntry, ok bool) turnCheckpointRecord {
	return t.recordOutcome(id, entry, ok, "")
}

func (t *turnCheckpoints) recordOutcome(id string, entry gitops.CheckpointEntry, ok bool, disabled string) turnCheckpointRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.records == nil {
		t.records = map[string]turnCheckpointRecord{}
	}
	t.seq++
	if !ok {
		rec := turnCheckpointRecord{captured: true, disabled: disabled, seq: t.seq}
		t.records[id] = rec
		return rec
	}
	rec := turnCheckpointRecord{
		commit:      entry.Commit,
		worktreeKey: entry.WorktreeKey,
		createdAt:   entry.CreatedAt,
		captured:    true,
		seq:         t.seq,
	}
	t.records[id] = rec
	return rec
}

// restore loads a persisted turn checkpoint record on daemon startup without
// clobbering any newer in-memory capture.
func (t *turnCheckpoints) restore(id string, rec turnCheckpointRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.records == nil {
		t.records = map[string]turnCheckpointRecord{}
	}
	if _, exists := t.records[id]; !exists {
		t.seq++
		rec.seq = t.seq
		t.records[id] = rec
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
	if turn, ok := t.open[id]; ok && turn.seq <= seq {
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

// snapshotTreeCache caches temporary worktree snapshot trees T per canonical
// worktree top, gated by both git stamp and a monotonic worktree generation
// bumped on every watch/mutation invalidation so edits in open tabs are never
// hidden and in-flight snapshots built before an invalidation are never stored.
type snapshotTreeCache struct {
	mu      sync.Mutex
	entries map[string]snapshotTreeEntry
	gen     map[string]uint64
	allGen  uint64
}

type snapshotTreeEntry struct {
	stamp string
	tree  string
	gen   uint64
	at    time.Time
}

const snapshotTreeMaxAge = 2 * time.Second

func canonicalSnapKey(root string) string {
	if root == "" {
		return ""
	}
	if top := gitops.WorkTreeRoot(root); top != "" {
		return realPath(top)
	}
	return realPath(root)
}

func (c *snapshotTreeCache) currentGenLocked(key string) uint64 {
	return c.allGen + c.gen[key]
}

// begin snapshots the canonical key and current generation for root before
// computing WorktreeSnapshotTree, so put can refuse stale results if an
// invalidation occurred while the snapshot was being built.
func (c *snapshotTreeCache) begin(root string) (string, uint64) {
	key := canonicalSnapKey(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	return key, c.currentGenLocked(key)
}

func (c *snapshotTreeCache) get(key, stamp string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.stamp != stamp || e.gen != c.currentGenLocked(key) || time.Since(e.at) > snapshotTreeMaxAge {
		return "", false
	}
	return e.tree, true
}

func (c *snapshotTreeCache) put(key string, gen uint64, stamp, tree string) {
	if key == "" || tree == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.currentGenLocked(key) != gen {
		// Worktree was invalidated while this snapshot was being computed;
		// refuse to store it so subsequent reads do not see stale contents.
		return
	}
	if c.entries == nil || len(c.entries) >= 64 {
		c.entries = map[string]snapshotTreeEntry{}
	}
	c.entries[key] = snapshotTreeEntry{stamp: stamp, tree: tree, gen: gen, at: time.Now()}
}

func (c *snapshotTreeCache) invalidate(root string) {
	if root == "" {
		c.mu.Lock()
		c.allGen++
		c.entries = nil
		c.mu.Unlock()
		return
	}
	key := canonicalSnapKey(root)
	raw := realPath(root)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen == nil {
		c.gen = map[string]uint64{}
	}
	bump := func(k string) {
		if k == "" {
			return
		}
		c.gen[k]++
		delete(c.entries, k)
	}
	bump(key)
	if raw != key {
		bump(raw)
	}
	sep := string(filepath.Separator)
	for k := range c.entries {
		if k == key || k == raw ||
			strings.HasPrefix(k, key+sep) || strings.HasPrefix(key, k+sep) ||
			strings.HasPrefix(k, raw+sep) || strings.HasPrefix(raw, k+sep) {
			bump(k)
		}
	}
	for k := range c.gen {
		if k != key && k != raw &&
			(strings.HasPrefix(k, key+sep) || strings.HasPrefix(key, k+sep) ||
				strings.HasPrefix(k, raw+sep) || strings.HasPrefix(raw, k+sep)) {
			c.gen[k]++
		}
	}
}

// checkpointTurn captures the checkpoint of the turn ev, of hook seq seq,
// starts, if it starts one, within checkpointTimeout of ctx, the daemon's.
func (d *Daemon) checkpointTurn(ctx context.Context, s *session.Session, seq int64, ev agent.Event) {
	root := s.Info().GetProject()
	if root == "" || !d.turns.start(s.ID(), seq, ev.Prompt) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkpointTimeout)
	defer cancel()
	cp := gitops.Checkpoint{Kind: gitops.CheckpointTurn, Session: s.ID(), Prompt: gitops.PromptKey(ev.Prompt)}
	entry, err := gitops.CaptureSnapshot(ctx, root, cp)
	switch {
	case err == nil:
		rec := d.turns.record(s.ID(), entry, true)
		go d.persistTurnCheckpoint(s.ID(), rec)
		d.heads.invalidate(root)
		d.snapCache.invalidate(root)
		d.pokeStatus()
	case errors.Is(err, gitops.ErrNoWorkTree):
		// Record the no-worktree outcome so latest_turn does not fall back to
		// any stale checkpoint from an earlier turn or worktree.
		rec := d.turns.recordOutcome(s.ID(), gitops.CheckpointEntry{}, false, "Not a git repository.")
		go d.persistTurnCheckpoint(s.ID(), rec)
		d.heads.invalidate(root)
		d.snapCache.invalidate(root)
		d.pokeStatus()
	default:
		// Capture timed out or failed: explicitly record "" so latest_turn
		// does not silently diff against an older turn's checkpoint.
		rec := d.turns.recordOutcome(s.ID(), gitops.CheckpointEntry{}, false, "No checkpoint was captured for the current turn.")
		go d.persistTurnCheckpoint(s.ID(), rec)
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
