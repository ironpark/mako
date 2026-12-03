package gitops

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// BaseResolution describes the resolved base branch for branch-scoped diffs
// and commit history.
type BaseResolution struct {
	Base           string // display / protocol base ref (e.g. "origin/main", "main", or worktreeBase)
	CompareRef     string // ref passed to merge-base (upstream when on base branch & ahead > 0)
	OnBaseBranch   bool
	Upstream       string
	Ahead          int64
	Behind         int64
	DisabledReason string
}

// upstreamCounts reads the current branch's upstream and ahead/behind counts
// cheaply via rev-parse and rev-list.
func upstreamCounts(ctx context.Context, root string) (upstream string, ahead, behind int64) {
	upBytes, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	if err != nil {
		return "", 0, 0
	}
	upstream = strings.TrimSpace(string(upBytes))
	if upstream == "" {
		return "", 0, 0
	}
	abBytes, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-list", "--left-right", "--count", "@{u}...HEAD")
	if err != nil {
		return upstream, 0, 0
	}
	fields := strings.Fields(string(abBytes))
	if len(fields) >= 2 {
		behind, _ = strconv.ParseInt(fields[0], 10, 64)
		ahead, _ = strconv.ParseInt(fields[1], 10, 64)
	}
	return upstream, ahead, behind
}

// ResolveExplicitBase validates an explicit user/caller-supplied base ref.
func ResolveExplicitBase(ctx context.Context, root, base string) BaseResolution {
	base = strings.TrimSpace(base)
	if base == "" || strings.HasPrefix(base, "-") {
		return BaseResolution{DisabledReason: fmt.Sprintf("%q is not a valid base branch.", base)}
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return BaseResolution{DisabledReason: "Not a git repository."}
	}
	up, ahead, behind := upstreamCounts(ctx, top)
	curBranch := ""
	if b, err := gitOut(ctx, top, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		curBranch = strings.TrimSpace(string(b))
	}
	if _, err := mergeBase(ctx, top, base); err != nil {
		if isShallowRepo(ctx, top) {
			return BaseResolution{Upstream: up, Ahead: ahead, Behind: behind, DisabledReason: "Shallow clone has no merge-base with " + base + "."}
		}
		return BaseResolution{Upstream: up, Ahead: ahead, Behind: behind, DisabledReason: fmt.Sprintf("Cannot resolve base branch %q.", base)}
	}
	remote := remoteFromUpstream(up)
	onBase := isSameBranchRef(curBranch, base, remote, up)
	compareRef := base
	resolved := base
	if onBase && up != "" && ahead > 0 {
		compareRef = up
		resolved = up
	}
	return BaseResolution{
		Base:         resolved,
		CompareRef:   compareRef,
		OnBaseBranch: onBase,
		Upstream:     up,
		Ahead:        ahead,
		Behind:       behind,
	}
}

// ResolveBaseBranch resolves the comparison base branch for root using:
//  1. Explicit worktreeBase (for session worktrees).
//  2. <remote>/<default> from refs/remotes/<remote>/HEAD (preferred over stale local main).
//  3. Fallback to local default branch, then local main / master.
//  4. Clean DisabledReason when unresolvable (unborn HEAD, detached HEAD, shallow clone, no remote/default).
func ResolveBaseBranch(ctx context.Context, root, worktreeBase string) BaseResolution {
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return BaseResolution{DisabledReason: "Not a git repository."}
	}
	hasHead, err := repoHasHead(ctx, top)
	if err != nil || !hasHead {
		return BaseResolution{DisabledReason: "No commits yet."}
	}
	up, ahead, behind := upstreamCounts(ctx, top)
	curBranch := ""
	if b, err := gitOut(ctx, top, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		curBranch = strings.TrimSpace(string(b))
	}
	worktreeBase = strings.TrimSpace(worktreeBase)
	if curBranch == "" && worktreeBase == "" {
		return BaseResolution{Upstream: up, Ahead: ahead, Behind: behind, DisabledReason: "HEAD is detached."}
	}

	remote := remoteFromUpstream(up)
	var candidates []string
	addCandidate := func(c string) {
		c = strings.TrimSpace(c)
		if c == "" || strings.HasPrefix(c, "-") {
			return
		}
		for _, existing := range candidates {
			if existing == c {
				return
			}
		}
		candidates = append(candidates, c)
	}

	// 1. Explicit worktree base (prefer remote tracking ref if worktreeBase is bare?
	// No: session worktrees explicitly record the local/start branch they branched from;
	// verify worktreeBase first, then remote/<worktreeBase>).
	if worktreeBase != "" {
		addCandidate(worktreeBase)
		if !strings.Contains(worktreeBase, "/") {
			addCandidate(remote + "/" + worktreeBase)
		}
	}

	// 2. Remote default branch (origin/<default>) preferred over stale local default.
	if def := RemoteDefaultBranch(top, remote); def != "" {
		addCandidate(remote + "/" + def)
		addCandidate(def)
	} else {
		// Common remote tracking refs when remote HEAD symbolic ref wasn't fetched.
		addCandidate(remote + "/main")
		addCandidate(remote + "/master")
	}

	// 3. Fallback to local main / master.
	addCandidate("main")
	addCandidate("master")

	var sawShallow bool
	for _, cand := range candidates {
		if !refExists(ctx, top, cand) {
			continue
		}
		if _, err := mergeBase(ctx, top, cand); err != nil {
			if isShallowRepo(ctx, top) {
				sawShallow = true
			}
			continue
		}
		onBase := isSameBranchRef(curBranch, cand, remote, up)
		compareRef := cand
		resolved := cand
		if onBase && up != "" && ahead > 0 {
			compareRef = up
			resolved = up
		}
		return BaseResolution{
			Base:         resolved,
			CompareRef:   compareRef,
			OnBaseBranch: onBase,
			Upstream:     up,
			Ahead:        ahead,
			Behind:       behind,
		}
	}

	if sawShallow || isShallowRepo(ctx, top) {
		return BaseResolution{
			Upstream:       up,
			Ahead:          ahead,
			Behind:         behind,
			DisabledReason: "Shallow clone has no merge-base with base branch.",
		}
	}
	return BaseResolution{
		Upstream:       up,
		Ahead:          ahead,
		Behind:         behind,
		DisabledReason: "No base branch found (set origin/HEAD or branch from main/master).",
	}
}

func remoteFromUpstream(up string) string {
	if r, _, ok := strings.Cut(up, "/"); ok && r != "" {
		return r
	}
	return "origin"
}

func isSameBranchRef(curBranch, ref, remote, _ string) bool {
	if curBranch == "" || ref == "" {
		return false
	}
	return ref == curBranch || ref == remote+"/"+curBranch
}

func refExists(ctx context.Context, root, ref string) bool {
	if _, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", "refs/remotes/"+ref); err == nil {
		return true
	}
	if _, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", "refs/heads/"+ref); err == nil {
		return true
	}
	if _, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", ref+"^{commit}"); err == nil {
		return true
	}
	return false
}

func isShallowRepo(ctx context.Context, root string) bool {
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--is-shallow-repository")
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// BranchScopedChanges computes changed files for the "branch" diff scope,
// resolving the base branch automatically when requestedBase is "" or "auto".
func BranchScopedChanges(ctx context.Context, root, worktreeBase, requestedBase string) (*protocol.GitScopedChangesResult, error) {
	return BranchScopedChangesIn(ctx, root, worktreeBase, requestedBase, "")
}

// BranchScopedChangesIn is BranchScopedChanges optionally restricted to a
// literal repo-relative subfolder prefix (returned paths remain repo-relative).
func BranchScopedChangesIn(ctx context.Context, root, worktreeBase, requestedBase, pathPrefix string) (*protocol.GitScopedChangesResult, error) {
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}
	curBranch := Branch(top)
	var res BaseResolution
	if b := strings.TrimSpace(requestedBase); b != "" && b != "auto" {
		res = ResolveExplicitBase(ctx, top, b)
	} else {
		res = ResolveBaseBranch(ctx, top, worktreeBase)
	}
	out := &protocol.GitScopedChangesResult{
		Root:           top,
		Branch:         curBranch,
		DiffScope:      protocol.DiffScopeBranch,
		ResolvedBase:   res.Base,
		Upstream:       res.Upstream,
		Ahead:          res.Ahead,
		Behind:         res.Behind,
		OnBaseBranch:   res.OnBaseBranch,
		DisabledReason: res.DisabledReason,
	}
	if res.DisabledReason != "" {
		return out, nil
	}
	ch, err := BaseStatusIn(ctx, top, res.CompareRef, pathPrefix)
	if err != nil {
		out.DisabledReason = err.Error()
		return out, nil
	}
	out.Files = ch.GetFiles()
	return out, nil
}
