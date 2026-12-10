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
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	entries := ParseWorktreeList(out, MaxWorktreeList)
	var live []*protocol.GitWorktreeListEntry
	for _, e := range entries {
		if !e.GetBare() && !e.GetPrunable() && filepath.IsAbs(e.GetPath()) {
			live = append(live, e)
		}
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
	return entries, ctx.Err()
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

// registeredWorktrees lists every worktree git has registered for the
// repository at root, unbounded, for the checks that must see all of them.
func registeredWorktrees(ctx context.Context, root string) ([]*protocol.GitWorktreeListEntry, error) {
	out, err := gitOut(ctx, root, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return ParseWorktreeList(out, 0), nil
}
