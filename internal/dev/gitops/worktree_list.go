package gitops

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// MaxWorktreeList caps the worktrees ListWorktrees reports of a repository.
const MaxWorktreeList = 64

// worktreeDirtyChecks bounds the git status runs ListWorktrees makes at once.
const worktreeDirtyChecks = 4

// ListWorktrees lists the worktrees git has registered for the repository at
// root, the main one first, at most MaxWorktreeList of them, each live
// non-bare one marked dirty when it has uncommitted or untracked changes.
func ListWorktrees(ctx context.Context, root string) ([]*protocol.GitWorktreeListEntry, error) {
	entries, legacy, err := worktreeListing(ctx, root, MaxWorktreeList)
	if err != nil {
		return nil, err
	}
	var live []*protocol.GitWorktreeListEntry
	kept := entries[:0]
	for _, e := range entries {
		if e.GetBare() || e.GetPrunable() || !filepath.IsAbs(e.GetPath()) {
			kept = append(kept, e)
			continue
		}
		// git's line form cannot tell a path holding a newline from more
		// records: what it lists is checked to be this repository's.
		if legacy && !isWorktreeOf(ctx, e.GetPath(), root) {
			continue
		}
		kept = append(kept, e)
		live = append(live, e)
	}
	sem := make(chan struct{}, worktreeDirtyChecks)
	var wg sync.WaitGroup
	for _, e := range live {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			e.Dirty = worktreeDirty(ctx, e.GetPath())
		})
	}
	wg.Wait()
	return kept, ctx.Err()
}

// worktreeListing reads git's list of the worktrees of the repository at
// root: NUL-separated (ParseWorktreeList) where git has it, 2.36 and on;
// else its line form (parseWorktreeLines), with legacy set, whose entries a
// caller about to act in one checks with isWorktreeOf.
func worktreeListing(ctx context.Context, root string, limit int) (list []*protocol.GitWorktreeListEntry, legacy bool, err error) {
	if out, err := gitOut(ctx, root, nil, "--no-optional-locks", "worktree", "list", "--porcelain", "-z"); err == nil {
		return ParseWorktreeList(out, limit), false, nil
	} else if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "worktree", "list", "--porcelain")
	if err != nil {
		return nil, false, err
	}
	return parseWorktreeLines(string(out), limit), true, nil
}

// isWorktreeOf reports whether path is the top of a work tree of the
// repository root is in, as git itself resolves both.
func isWorktreeOf(ctx context.Context, path, root string) bool {
	common := func(dir string) string {
		out, err := gitOut(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	top, err := gitOut(ctx, path, nil, "rev-parse", "--show-toplevel")
	if err != nil || !samePath(strings.TrimSpace(string(top)), path) {
		return false
	}
	ours, theirs := common(root), common(path)
	return ours != "" && theirs != "" && samePath(ours, theirs)
}

// worktreeDirtyTTL is how long a worktree's dirty state is kept, so that the
// panels of several worktrees of one repository refreshing together after a
// change run one git status each per worktree, not one each per panel.
const worktreeDirtyTTL = 2 * time.Second

var dirtyStates struct {
	sync.Mutex
	m map[string]dirtyState
}

type dirtyState struct {
	dirty bool
	at    time.Time
}

// worktreeDirty reports whether the work tree at path has changes, staged or
// not, or untracked files; a work tree git cannot read counts as clean.
func worktreeDirty(ctx context.Context, path string) bool {
	now := time.Now()
	dirtyStates.Lock()
	st, ok := dirtyStates.m[path]
	dirtyStates.Unlock()
	if ok && now.Sub(st.at) < worktreeDirtyTTL {
		return st.dirty
	}
	out, err := gitOut(ctx, path, nil, "--no-optional-locks", "status", "--porcelain", "-z", "--untracked-files=normal")
	if err != nil {
		return false
	}
	dirty := len(bytes.TrimSpace(out)) > 0
	dirtyStates.Lock()
	if dirtyStates.m == nil || len(dirtyStates.m) >= 4*MaxWorktreeList {
		dirtyStates.m = make(map[string]dirtyState)
	}
	dirtyStates.m[path] = dirtyState{dirty: dirty, at: now}
	dirtyStates.Unlock()
	return dirty
}

// forgetWorktreeDirty drops the dirty states kept, as an operation may have
// just changed one.
func forgetWorktreeDirty() {
	dirtyStates.Lock()
	dirtyStates.m = nil
	dirtyStates.Unlock()
}

// ParseWorktreeList reads `git worktree list --porcelain -z`: each attribute
// ends with a NUL, and an empty one ends a worktree's record, so a path may
// hold any byte but NUL, newlines among them, without being read as another
// record. The first record is the main worktree. At most limit records are
// kept, all of them for a limit of 0 or less.
func ParseWorktreeList(out []byte, limit int) []*protocol.GitWorktreeListEntry {
	var list []*protocol.GitWorktreeListEntry
	var cur *protocol.GitWorktreeListEntry
	flush := func() {
		if cur != nil && cur.Path != "" {
			cur.Main = len(list) == 0
			list = append(list, cur)
		}
		cur = nil
	}
	for field := range strings.SplitSeq(string(out), "\x00") {
		if limit > 0 && len(list) >= limit {
			break
		}
		if field == "" {
			flush()
			continue
		}
		key, value, _ := strings.Cut(field, " ")
		if key == "worktree" {
			// A record starts with its path, even one whose end was lost.
			flush()
			cur = &protocol.GitWorktreeListEntry{Path: value}
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			cur.Head = value
		case "branch":
			cur.Branch = strings.TrimPrefix(value, "refs/heads/")
		case "bare":
			cur.Bare = true
		case "locked":
			cur.Locked = true
		case "prunable":
			cur.Prunable = true
		}
	}
	if limit <= 0 || len(list) < limit {
		flush()
	}
	return list
}

// parseWorktreeLines reads `git worktree list --porcelain` without -z, as a
// git before 2.36 writes it: one attribute a line, a blank line ending a
// record. A path holding a newline reads as more than it is, so what it
// lists is only trusted once checked (isWorktreeOf).
func parseWorktreeLines(out string, limit int) []*protocol.GitWorktreeListEntry {
	var z strings.Builder
	for line := range strings.SplitSeq(out, "\n") {
		z.WriteString(strings.TrimSuffix(line, "\r"))
		z.WriteByte(0)
	}
	return ParseWorktreeList([]byte(z.String()), limit)
}
