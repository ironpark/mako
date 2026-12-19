package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	gitReadsPerMin   = 120
	gitRunsPerMin    = 30
	forgeReadsPerMin = 30
	maxGitWatches    = 16
	maxGitHistory    = 500
	maxGitOutput     = 64 << 10
	gitRunTimeout    = 2 * time.Minute
	// stackRunTimeout bounds what moves a stack of branches or pull
	// requests, one after another: a restack, a stack_merge. A little more
	// than the daemon gives it, so that its error, saying what was done,
	// comes back first.
	stackRunTimeout = gitops.StackTimeout + 15*time.Second
	// maxStackBranches bounds a stack's branches or pull requests.
	maxStackBranches          = 16
	maxConcurrentForgeCalls   = 4
	maxConcurrentGitReadCalls = 8
)

// gitWatchDebounce coalesces rapid filesystem notifications before reloading a
// watched block instance. It is a var so unit tests can use a short window.
var gitWatchDebounce = 300 * time.Millisecond

// gitReadCallTimeout bounds a single git read host call (status, history,
// scoped changes, show commit) so a stalled remote peer or slow repository
// returns a clean timeout error before Limits.Wall kills the plugin.
var gitReadCallTimeout = 15 * time.Second

// bgGitReadCallTimeout bounds a single git read host call during background ticks.
var bgGitReadCallTimeout = 6 * time.Second

// forgeCallTimeout bounds a single forge host call so a stalled forge cannot
// hang a plugin or block daemon shutdown. It is a var so tests can adjust it.
var forgeCallTimeout = 20 * time.Second

// bgForgeCallTimeout bounds a single forge host call during background ticks
// so one slow forge call cannot exhaust Limits.Wall.
var bgForgeCallTimeout = 6 * time.Second

// callForgeWithCancel runs fn under a bounded timeout linked to ctx and stops
// waiting immediately when ctx cancels (for example on daemon shutdown), even
// if the underlying ForgeHost ignores context cancellation.
func callForgeWithCancel[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	return callForgeBounded(ctx, nil, false, fn)
}

func callPluginForge[T any](ctx context.Context, p *plugin, fn func(context.Context) (T, error)) (T, error) {
	inv, err := p.hostInvocation(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return callForgeBounded(ctx, p.forgeSem, inv.Background, fn)
}

func callPluginGitRead[T any](ctx context.Context, p *plugin, fn func(context.Context) (T, error)) (T, error) {
	inv, err := p.hostInvocation(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	timeout := gitReadCallTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if inv.Background && bgGitReadCallTimeout > 0 && timeout > bgGitReadCallTimeout {
		timeout = bgGitReadCallTimeout
	}
	return callBounded(ctx, p.gitSem, "git: too many stalled requests in flight", timeout, fn)
}

func callForgeBounded[T any](ctx context.Context, sem chan struct{}, background bool, fn func(context.Context) (T, error)) (T, error) {
	timeout := forgeCallTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if background && bgForgeCallTimeout > 0 && timeout > bgForgeCallTimeout {
		timeout = bgForgeCallTimeout
	}
	v, err := callBounded(ctx, sem, "forge: too many stalled requests in flight", timeout, fn)
	if err != nil {
		var zero T
		return zero, forgeHostError(err)
	}
	return v, nil
}

func callBounded[T any](ctx context.Context, sem chan struct{}, busyMsg string, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	callCtx, cancel, err := withBudgetCallTimeout(ctx, timeout)
	if err != nil {
		return zero, err
	}
	defer cancel()
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			wait := 50 * time.Millisecond
			if dl, ok := callCtx.Deadline(); ok {
				if left := time.Until(dl); left < wait {
					wait = max(left, time.Millisecond)
				}
			}
			timer := time.NewTimer(wait)
			select {
			case sem <- struct{}{}:
				timer.Stop()
			case <-callCtx.Done():
				timer.Stop()
				return zero, callCtx.Err()
			case <-timer.C:
				return zero, hostErrorf(ErrQuotaExceeded, "%s", busyMsg)
			}
		}
	}
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		if token := tokenFromContext(callCtx); token != nil {
			if _, live := invocationFromContext(callCtx); !live {
				ch <- result{err: context.Canceled}
				return
			}
		}
		v, err := fn(callCtx)
		ch <- result{val: v, err: err}
	}()
	select {
	case res := <-ch:
		return res.val, res.err
	case <-callCtx.Done():
		return zero, callCtx.Err()
	}
}

// allowedGitOps lists every mutating operation GitService.Run accepts.
// protocol.GitOpDiscard ("discard_hunk") is intentionally omitted (handled by
// the native diff tab).
var allowedGitOps = map[string]bool{
	protocol.GitOpCommit:          true,
	protocol.GitOpPush:            true,
	protocol.GitOpPull:            true,
	protocol.GitOpFetch:           true,
	protocol.GitOpCheckout:        true,
	protocol.GitOpBranch:          true,
	protocol.GitOpMerge:           true,
	protocol.GitOpPR:              true,
	protocol.GitOpRemoveWT:        true,
	protocol.GitOpDiscardFiles:    true,
	protocol.GitOpIgnore:          true,
	protocol.GitOpStash:           true,
	protocol.GitOpStashApply:      true,
	protocol.GitOpStashPop:        true,
	protocol.GitOpStashDrop:       true,
	protocol.GitOpTrack:           true,
	protocol.GitOpDeleteBranch:    true,
	protocol.GitOpMergeBranch:     true,
	protocol.GitOpRebase:          true,
	protocol.GitOpRestack:         true,
	protocol.GitOpDetach:          true,
	protocol.GitOpCherryPick:      true,
	protocol.GitOpRevert:          true,
	protocol.GitOpTag:             true,
	protocol.GitOpContinue:        true,
	protocol.GitOpAbort:           true,
	protocol.GitOpReset:           true,
	protocol.GitOpResolveConflict: true,
}

type gitWatchKey struct {
	instanceKey string
	node        string
	path        string
}

func canonicalNode(node string) string {
	if node == "" {
		return protocol.LocalScopeNode
	}
	return node
}

func gitHostNode(node string) string {
	if node == protocol.LocalScopeNode {
		return ""
	}
	return node
}

func sameGitNode(a, b string) bool {
	return canonicalNode(a) == canonicalNode(b)
}

func hasDotDotSegment(p string) bool {
	for seg := range strings.SplitSeq(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func cleanSlashPath(p string) string {
	s := strings.ReplaceAll(p, "\\", "/")
	s = path.Clean(s)
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}

func pathWithinOrEqual(p, base string) bool {
	if p == "" || base == "" || hasDotDotSegment(p) || hasDotDotSegment(base) {
		return false
	}
	cp, cb := cleanSlashPath(p), cleanSlashPath(base)
	if cp == cb {
		return true
	}
	if cb == "/" {
		return strings.HasPrefix(cp, "/")
	}
	return strings.HasPrefix(cp, cb+"/")
}

func (p *plugin) hasWatchedFolder(node, folder string) bool {
	wantFolder := cleanSlashPath(folder)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, in := range p.inst {
		if in.subs <= 0 {
			continue
		}
		n, f, ok := protocol.ParseFolderScope(in.scopeKey)
		if ok && sameGitNode(n, node) && cleanSlashPath(f) == wantFolder {
			return true
		}
	}
	return false
}

func (p *plugin) hasWatchedFolderContaining(node, targetPath string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, in := range p.inst {
		if in.subs <= 0 {
			continue
		}
		n, f, ok := protocol.ParseFolderScope(in.scopeKey)
		if ok && sameGitNode(n, node) && pathWithinOrEqual(targetPath, f) {
			return true
		}
	}
	return false
}

// resolveGitTarget validates and authorizes a GitTarget. A scope target must
// be a canonical folder scope matching an actively watched folder instance of
// this plugin; an explicit node/path target must be permitted by gh.Allowed.
func (h *host) resolveGitTarget(target *hostapi.GitTarget, gh GitHost) (GitTarget, string, error) {
	if target == nil {
		return GitTarget{}, "", hostErrorf(ErrInvalidArgument, "missing git target")
	}
	scope := target.GetScope()
	node, folder := target.GetNode(), target.GetPath()
	if scope != "" {
		var ok bool
		node, folder, ok = protocol.ParseFolderScope(scope)
		if !ok || target.Path != "" || target.Node != "" {
			return GitTarget{}, "", hostErrorf(ErrInvalidArgument, "git target requires one valid folder scope or path")
		}
	}
	canonical := protocol.FolderScope(node, folder)
	if canonical == "" || hasDotDotSegment(folder) || (sameGitNode(node, protocol.LocalScopeNode) && !filepath.IsAbs(folder)) {
		return GitTarget{}, "", hostErrorf(ErrInvalidArgument, "invalid git target path %q or node %q", folder, node)
	}
	t := GitTarget{Node: gitHostNode(node), Path: folder}
	if scope != "" && !h.p.hasWatchedFolder(node, folder) {
		if !h.p.bundled || h.p.bg == nil || !h.p.bg.hasFolder(node, folder) {
			return GitTarget{}, "", hostErrorf(ErrPermissionDenied, "git target scope %q is not an actively watched folder of this plugin", scope)
		}
	} else if scope != "" {
		return checkedGitFolder(gh, t, canonical)
	}
	if gh == nil || !gh.Allowed(t) {
		return GitTarget{}, "", hostErrorf(ErrPermissionDenied, "git target %q on node %q is not allowed", folder, canonicalNode(node))
	}
	return checkedGitFolder(gh, t, canonical)
}

// A backend may serve virtual or remote paths. Only their owner can check
// existence, and only after the caller has authority over the target.
func checkedGitFolder(gh GitHost, t GitTarget, scope string) (GitTarget, string, error) {
	if checker, ok := gh.(interface{ CheckFolder(GitTarget) error }); ok {
		if err := checker.CheckFolder(t); err != nil {
			return GitTarget{}, "", err
		}
	}
	return t, scope, nil
}

func clampInt32(n int64) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

func formatProtoTime(ts *timestamppb.Timestamp) string {
	if ts == nil || !ts.IsValid() {
		return ""
	}
	t := ts.AsTime()
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func toHostFile(f *protocol.GitFile) *hostapi.GitFileEntry {
	if f == nil {
		return nil
	}
	return &hostapi.GitFileEntry{
		Path:    f.GetPath(),
		From:    f.GetFrom(),
		Status:  hostapi.GitFileStatus(hostapi.GitFileStatus_value["GIT_FILE_STATUS_"+strings.ToUpper(f.GetStatus())]),
		Added:   clampInt32(f.GetAdded()),
		Removed: clampInt32(f.GetRemoved()),
		Binary:  f.GetBinary(),
		Viewed:  optionalEnum[hostapi.FileViewState](hostapi.FileViewState_value, "FILE_VIEW_STATE_", f.GetViewed()),
	}
}

func toHostCommit(c *protocol.GitCommit) *hostapi.GitCommitEntry {
	if c == nil {
		return nil
	}
	return &hostapi.GitCommitEntry{
		Hash:    c.GetHash(),
		Parents: slices.Clone(c.GetParents()),
		Author:  c.GetAuthor(),
		Time:    formatProtoTime(c.GetTime()),
		Subject: c.GetSubject(),
		Refs:    slices.Clone(c.GetRefs()),
	}
}

func toHostGitStatusResponse(t GitTarget, base string, ch *protocol.GitChanges) *hostapi.GitServiceStatusResponse {
	if ch == nil {
		return nil
	}
	resp := &hostapi.GitServiceStatusResponse{
		Root:           ch.GetRoot(),
		Node:           canonicalNode(t.Node),
		Branch:         ch.GetBranch(),
		NotRepo:        ch.GetNotRepo(),
		Upstream:       ch.GetUpstream(),
		Ahead:          clampInt32(ch.GetAhead()),
		Behind:         clampInt32(ch.GetBehind()),
		Branches:       slices.Clone(ch.GetBranches()),
		RemoteBranches: slices.Clone(ch.GetRemoteBranches()),
		Operation:      ch.GetOperation(),
		Base:           base,
		DefaultBranch:  ch.GetDefaultBranch(),
	}
	for _, f := range ch.GetFiles() {
		resp.Files = append(resp.Files, toHostFile(f))
	}
	for _, st := range ch.GetStashes() {
		resp.Stashes = append(resp.Stashes, &hostapi.GitStashEntry{
			Index:   clampInt32(st.GetIndex()),
			Message: st.GetMessage(),
			Time:    formatProtoTime(st.GetTime()),
		})
	}
	if wt := ch.GetWorktree(); wt != nil {
		resp.Worktree = &hostapi.GitWorktreeInfo{
			Repo:   wt.GetRepo(),
			Path:   wt.GetPath(),
			Branch: wt.GetBranch(),
			Base:   wt.GetBase(),
			Start:  wt.GetStart(),
		}
	}
	for i, wt := range ch.GetWorktrees() {
		if i == gitops.MaxWorktreeList {
			break
		}
		resp.Worktrees = append(resp.Worktrees, &hostapi.GitWorktreeListEntry{
			Path:     wt.GetPath(),
			Branch:   wt.GetBranch(),
			Head:     wt.GetHead(),
			Bare:     wt.GetBare(),
			Main:     wt.GetMain(),
			Locked:   wt.GetLocked(),
			Prunable: wt.GetPrunable(),
			Dirty:    wt.GetDirty(),
		})
	}
	return resp
}

func toHostGitScopedResponse(diffScope hostapi.DiffScope, res *protocol.GitScopedChangesResult) *hostapi.GitServiceScopedChangesResponse {
	if res == nil {
		return nil
	}
	resp := &hostapi.GitServiceScopedChangesResponse{
		Root:              res.GetRoot(),
		Branch:            res.GetBranch(),
		DiffScope:         diffScope,
		ResolvedBase:      res.GetResolvedBase(),
		Checkpoint:        res.GetCheckpoint(),
		CheckpointTime:    formatProtoTime(res.GetCheckpointTime()),
		ScopeWarning:      res.GetScopeWarning(),
		DisabledReason:    res.GetDisabledReason(),
		HasTurnCheckpoint: res.GetHasTurnCheckpoint(),
		Upstream:          res.GetUpstream(),
		Ahead:             clampInt32(res.GetAhead()),
		Behind:            clampInt32(res.GetBehind()),
		OnBaseBranch:      res.GetOnBaseBranch(),
	}
	for _, f := range res.GetFiles() {
		resp.Files = append(resp.Files, toHostFile(f))
	}
	return resp
}

func toHostGitHistoryResponse(hist *protocol.GitHistory) *hostapi.GitServiceHistoryResponse {
	if hist == nil {
		return nil
	}
	resp := &hostapi.GitServiceHistoryResponse{
		Current:        hist.GetCurrent(),
		More:           hist.GetMore(),
		Fingerprint:    hist.GetFingerprint(),
		Unchanged:      hist.GetUnchanged(),
		ResolvedBase:   hist.GetResolvedBase(),
		OnBaseBranch:   hist.GetOnBaseBranch(),
		DisabledReason: hist.GetDisabledReason(),
	}
	for _, c := range hist.GetCommits() {
		resp.Commits = append(resp.Commits, toHostCommit(c))
	}
	return resp
}

func (h *host) GitStatus(ctx context.Context, req *hostapi.GitServiceStatusRequest) (*hostapi.GitServiceStatusResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if ok, retry := h.p.gitReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called git reads more than %d times a minute", gitReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	key := gitStatusKey{repo: cacheRepo(t), base: req.GetBase()}
	inv, err := h.p.hostInvocation(ctx)
	if err != nil {
		return nil, err
	}
	if !req.GetFresh() && !inv.Background {
		if resp := h.p.gitCache.getStatus(key, h.p.watchedSince(key.repo)); resp != nil {
			return resp, nil
		}
	}
	stamp := h.p.gitCache.stamp(key.repo)
	ch, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitChanges, error) {
		return gh.Status(gctx, t, req.GetBase())
	})
	if err != nil {
		return nil, err
	}
	resp := toHostGitStatusResponse(t, req.GetBase(), ch)
	h.p.gitCache.putStatus(key, stamp, resp)
	return resp, nil
}

func (h *host) GitSnapshot(ctx context.Context, req *hostapi.GitServiceSnapshotRequest) (*hostapi.GitServiceSnapshotResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if ok, retry := h.p.gitReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called git reads more than %d times a minute", gitReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	inv, err := h.p.hostInvocation(ctx)
	if err != nil {
		return nil, err
	}

	var diffScope string
	var diffScopeEnum hostapi.DiffScope
	if req.DiffScope != nil {
		diffScopeEnum = req.GetDiffScope()
		diffScope = enumText(diffScopeEnum, "DIFF_SCOPE_")
		switch diffScope {
		case protocol.DiffScopeLatestTurn:
			if strings.TrimSpace(req.GetScopeBase()) != "" {
				return nil, hostErrorf(ErrInvalidArgument, "conflicting selectors: scope_base cannot be combined with latest_turn")
			}
		case protocol.DiffScopeBranch:
			if strings.TrimSpace(req.GetCheckpoint()) != "" || strings.TrimSpace(req.GetSessionId()) != "" {
				return nil, hostErrorf(ErrInvalidArgument, "conflicting selectors: checkpoint/session_id cannot be combined with branch")
			}
		default:
			return nil, hostErrorf(ErrInvalidArgument, "unknown diff_scope %q (want %q or %q)", diffScope, protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch)
		}
	}

	histMax := int(req.GetHistoryMax())
	if histMax <= 0 || histMax > maxGitHistory {
		histMax = maxGitHistory
	}
	bcMax := int(req.GetBranchCommitsMax())
	if bcMax <= 0 || bcMax > maxGitHistory {
		bcMax = 100
	}

	repo := cacheRepo(t)
	watchedSince := h.p.watchedSince(repo)
	statusKey := gitStatusKey{repo: repo, base: req.GetBase()}
	scopedKey := gitScopedKey{
		repo:       repo,
		diffScope:  diffScope,
		base:       req.GetScopeBase(),
		checkpoint: req.GetCheckpoint(),
		sessionID:  req.GetSessionId(),
	}

	out := &hostapi.GitServiceSnapshotResponse{}
	needStatus := true
	if !req.GetFresh() && !inv.Background {
		if cached := h.p.gitCache.getStatus(statusKey, watchedSince); cached != nil {
			out.Status = cached
			needStatus = false
		}
	}
	needHistory := req.GetIncludeHistory()
	if needHistory {
		if cached := h.p.gitCache.unchangedHistory(repo, "", req.GetHistoryKnown(), watchedSince); cached != nil {
			out.History = cached
			needHistory = false
		}
	}
	needScoped := diffScope != ""
	if needScoped && !req.GetFresh() && !inv.Background {
		if cached := h.p.gitCache.getScoped(scopedKey, watchedSince); cached != nil {
			out.Scoped = cached
			needScoped = false
		}
	}
	needBranchCommits := req.GetIncludeBranchCommits()

	if !needStatus && !needHistory && !needScoped && !needBranchCommits {
		return out, nil
	}

	stamp := h.p.gitCache.stamp(repo)

	// Fast single-round-trip path when the backend supports GitSnapshotHost
	// and status needs to be fetched (wire GitSnapshot carries one diff_scope).
	if snapHost, ok := gh.(GitSnapshotHost); ok && needStatus && !(needScoped && needBranchCommits) {
		protoScope := diffScope
		if protoScope == "" && needBranchCommits {
			protoScope = "commits"
		}
		var scopeBase string
		if protoScope == protocol.DiffScopeBranch || protoScope == "commits" {
			scopeBase = cmp.Or(req.GetScopeBase(), "auto")
		}
		protoReq := &protocol.GitSnapshot{
			Path:             t.Path,
			Base:             req.GetBase(),
			Worktrees:        true,
			IncludeHistory:   needHistory,
			HistoryMax:       int64(histMax),
			HistoryKnown:     req.GetHistoryKnown(),
			DiffScope:        protoScope,
			ScopeBase:        scopeBase,
			SessionId:        req.GetSessionId(),
			Checkpoint:       req.GetCheckpoint(),
			BranchCommitsMax: int64(bcMax),
		}
		snap, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitSnapshotResult, error) {
			return snapHost.Snapshot(gctx, t, protoReq)
		})
		if err != nil {
			return nil, err
		}
		if snap.GetStatusError() != "" {
			out.StatusError = snap.GetStatusError()
		} else if snap.GetStatus() != nil {
			out.Status = toHostGitStatusResponse(t, req.GetBase(), snap.GetStatus())
			h.p.gitCache.putStatus(statusKey, stamp, out.Status)
		}
		if needHistory {
			if snap.GetHistoryError() != "" {
				out.HistoryError = snap.GetHistoryError()
			} else if snap.GetHistory() != nil {
				hist := snap.GetHistory()
				h.p.gitCache.putHistory(repo, "", stamp, hist.GetFingerprint(), hist.GetCurrent(), hist.GetResolvedBase(), hist.GetOnBaseBranch(), hist.GetDisabledReason())
				out.History = toHostGitHistoryResponse(hist)
			}
		}
		if needScoped {
			if snap.GetScopedError() != "" {
				out.ScopedError = snap.GetScopedError()
			} else if snap.GetScoped() != nil {
				out.Scoped = toHostGitScopedResponse(diffScopeEnum, snap.GetScoped())
				h.p.gitCache.putScoped(scopedKey, stamp, out.Scoped)
			}
		}
		if needBranchCommits {
			if snap.GetBranchCommitsError() != "" {
				out.BranchCommitsError = snap.GetBranchCommitsError()
			} else if snap.GetBranchCommits() != nil {
				out.BranchCommits = toHostGitHistoryResponse(snap.GetBranchCommits())
			}
		}
		return out, nil
	}

	// Parallel fallback for cached-status partial reads or GitHost backends
	// that do not implement GitSnapshotHost (such as test fakes).
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	if needStatus {
		wg.Go(func() {
			ch, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitChanges, error) {
				return gh.Status(gctx, t, req.GetBase())
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out.StatusError = err.Error()
				return
			}
			out.Status = toHostGitStatusResponse(t, req.GetBase(), ch)
			h.p.gitCache.putStatus(statusKey, stamp, out.Status)
		})
	}
	if needHistory {
		wg.Go(func() {
			hist, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitHistory, error) {
				return gh.Log(gctx, t, histMax, req.GetHistoryKnown())
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out.HistoryError = err.Error()
				return
			}
			h.p.gitCache.putHistory(repo, "", stamp, hist.GetFingerprint(), hist.GetCurrent(), hist.GetResolvedBase(), hist.GetOnBaseBranch(), hist.GetDisabledReason())
			out.History = toHostGitHistoryResponse(hist)
		})
	}
	if needScoped {
		wg.Go(func() {
			sh, ok := gh.(GitScopedHost)
			if !ok {
				mu.Lock()
				out.Scoped = &hostapi.GitServiceScopedChangesResponse{
					DiffScope:      diffScopeEnum,
					DisabledReason: "Scoped diffs are not supported on this host.",
				}
				mu.Unlock()
				return
			}
			res, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitScopedChangesResult, error) {
				return sh.ScopedChanges(gctx, t, &protocol.GitScopedChanges{
					Path:       t.Path,
					DiffScope:  diffScope,
					Base:       req.GetScopeBase(),
					SessionId:  req.GetSessionId(),
					Checkpoint: req.GetCheckpoint(),
				})
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out.ScopedError = err.Error()
				return
			}
			out.Scoped = toHostGitScopedResponse(diffScopeEnum, res)
			h.p.gitCache.putScoped(scopedKey, stamp, out.Scoped)
		})
	}
	if needBranchCommits {
		wg.Go(func() {
			sh, ok := gh.(GitScopedHost)
			if !ok {
				mu.Lock()
				out.BranchCommits = &hostapi.GitServiceHistoryResponse{
					DisabledReason: "Scoped history is not supported on this host.",
				}
				mu.Unlock()
				return
			}
			hist, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitHistory, error) {
				return sh.LogWithBase(gctx, t, bcMax, "", cmp.Or(strings.TrimSpace(req.GetScopeBase()), "auto"))
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out.BranchCommitsError = err.Error()
				return
			}
			out.BranchCommits = toHostGitHistoryResponse(hist)
		})
	}
	wg.Wait()
	return out, nil
}

func (h *host) GitScopedChanges(ctx context.Context, req *hostapi.GitServiceScopedChangesRequest) (*hostapi.GitServiceScopedChangesResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if ok, retry := h.p.gitReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called git reads more than %d times a minute", gitReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	diffScope := enumText(req.GetDiffScope(), "DIFF_SCOPE_")
	switch diffScope {
	case protocol.DiffScopeLatestTurn:
		if strings.TrimSpace(req.GetBase()) != "" {
			return nil, hostErrorf(ErrInvalidArgument, "conflicting selectors: base cannot be combined with latest_turn")
		}
	case protocol.DiffScopeBranch:
		if strings.TrimSpace(req.GetCheckpoint()) != "" || strings.TrimSpace(req.GetSessionId()) != "" {
			return nil, hostErrorf(ErrInvalidArgument, "conflicting selectors: checkpoint/session_id cannot be combined with branch")
		}
	default:
		return nil, hostErrorf(ErrInvalidArgument, "unknown diff_scope %q (want %q or %q)", diffScope, protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch)
	}
	key := gitScopedKey{
		repo:       cacheRepo(t),
		diffScope:  diffScope,
		base:       req.GetBase(),
		checkpoint: req.GetCheckpoint(),
		sessionID:  req.GetSessionId(),
	}
	inv, err := h.p.hostInvocation(ctx)
	if err != nil {
		return nil, err
	}
	if !req.GetFresh() && !inv.Background {
		if resp := h.p.gitCache.getScoped(key, h.p.watchedSince(key.repo)); resp != nil {
			return resp, nil
		}
	}
	stamp := h.p.gitCache.stamp(key.repo)
	sh, ok := gh.(GitScopedHost)
	if !ok {
		return &hostapi.GitServiceScopedChangesResponse{
			DiffScope:      req.GetDiffScope(),
			DisabledReason: "Scoped diffs are not supported on this host.",
		}, nil
	}
	res, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitScopedChangesResult, error) {
		return sh.ScopedChanges(gctx, t, &protocol.GitScopedChanges{
			Path:       t.Path,
			DiffScope:  diffScope,
			Base:       req.GetBase(),
			SessionId:  req.GetSessionId(),
			Checkpoint: req.GetCheckpoint(),
		})
	})
	if err != nil {
		return nil, err
	}
	resp := toHostGitScopedResponse(req.GetDiffScope(), res)
	h.p.gitCache.putScoped(key, stamp, resp)
	return resp, nil
}

func (h *host) GitHistory(ctx context.Context, req *hostapi.GitServiceHistoryRequest) (*hostapi.GitServiceHistoryResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if ok, retry := h.p.gitReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called git reads more than %d times a minute", gitReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	maxCommits := int(req.GetMax())
	if maxCommits <= 0 || maxCommits > maxGitHistory {
		maxCommits = maxGitHistory
	}
	base := strings.TrimSpace(req.GetBase())
	repo := cacheRepo(t)
	if resp := h.p.gitCache.unchangedHistory(repo, base, req.GetKnown(), h.p.watchedSince(repo)); resp != nil {
		return resp, nil
	}
	stamp := h.p.gitCache.stamp(repo)
	var hist *protocol.GitHistory
	if base != "" {
		sh, ok := gh.(GitScopedHost)
		if !ok {
			return &hostapi.GitServiceHistoryResponse{
				DisabledReason: "Scoped history is not supported on this host.",
			}, nil
		}
		hist, err = callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitHistory, error) {
			return sh.LogWithBase(gctx, t, maxCommits, req.GetKnown(), base)
		})
	} else {
		hist, err = callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitHistory, error) {
			return gh.Log(gctx, t, maxCommits, req.GetKnown())
		})
	}
	if err != nil {
		return nil, err
	}
	h.p.gitCache.putHistory(repo, base, stamp, hist.GetFingerprint(), hist.GetCurrent(), hist.GetResolvedBase(), hist.GetOnBaseBranch(), hist.GetDisabledReason())
	return toHostGitHistoryResponse(hist), nil
}

func (h *host) GitShowCommit(ctx context.Context, req *hostapi.GitServiceShowCommitRequest) (*hostapi.GitServiceShowCommitResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if ok, retry := h.p.gitReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called git reads more than %d times a minute", gitReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	if req.GetHash() == "" {
		return nil, hostErrorf(ErrInvalidArgument, "commit hash is required")
	}
	info, err := callPluginGitRead(ctx, h.p, func(gctx context.Context) (*protocol.GitCommitInfo, error) {
		return gh.Show(gctx, t, req.GetHash())
	})
	if err != nil {
		return nil, err
	}
	resp := &hostapi.GitServiceShowCommitResponse{
		Commit: toHostCommit(info.GetCommit()),
		Email:  info.GetEmail(),
		Body:   info.GetBody(),
	}
	for _, f := range info.GetFiles() {
		resp.Files = append(resp.Files, toHostFile(f))
	}
	return resp, nil
}

// draftTextCallTimeout bounds GitService.DraftText strictly inside Limits.Wall
// so a slow model never trips errWall and kills the plugin.
var draftTextCallTimeout = 24 * time.Second

func (h *host) GitDraftText(ctx context.Context, req *hostapi.GitServiceDraftTextRequest) (*hostapi.GitServiceDraftTextResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if err := checkGesture(ctx, GestureLocal); err != nil {
		return nil, fmt.Errorf("git.draftText %w", err)
	}
	if ok, retry := h.p.gitReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called git reads more than %d times a minute", gitReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(enumText(req.GetKind(), "DRAFT_KIND_"))
	if kind != "commit" && kind != "pr" {
		return &hostapi.GitServiceDraftTextResponse{
			Available: false,
			Error:     fmt.Sprintf("unsupported draft kind %q", req.GetKind()),
		}, nil
	}
	drafter, ok := gh.(GitDrafter)
	if !ok {
		return &hostapi.GitServiceDraftTextResponse{
			Available: false,
			Error:     "lightweight text model is unavailable",
		}, nil
	}
	paths := make([]string, 0, len(req.GetPaths()))
	for _, p := range req.GetPaths() {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	res, err := callBounded(ctx, nil, "", draftTextCallTimeout, func(callCtx context.Context) (*GitDraftResult, error) {
		return drafter.DraftText(callCtx, t, GitDraftRequest{
			Kind:  kind,
			Base:  strings.TrimSpace(req.GetBase()),
			Paths: paths,
			Amend: req.GetAmend(),
		})
	})
	if err != nil {
		return &hostapi.GitServiceDraftTextResponse{
			Available: true,
			Error:     err.Error(),
		}, nil
	}
	if res == nil {
		return &hostapi.GitServiceDraftTextResponse{
			Available: false,
			Error:     "lightweight text model returned no result",
		}, nil
	}
	return &hostapi.GitServiceDraftTextResponse{
		Title:        res.Title,
		Body:         res.Body,
		Model:        res.Model,
		Available:    res.Available,
		Error:        res.Error,
		ResolvedBase: res.ResolvedBase,
	}, nil
}

func (h *host) GitRun(ctx context.Context, req *hostapi.GitServiceRunRequest) (*hostapi.GitServiceRunResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, fmt.Errorf("git.run %w", err)
	}
	tag := req.GetTag()
	if err := validateJobTag(tag); err != nil {
		return nil, err
	}
	if ok, retry := h.p.gitRunRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin ran git operations more than %d times a minute", gitRunsPerMin))
	}
	op := enumText(req.GetOp(), "GIT_OPERATION_")
	if !allowedGitOps[op] {
		return nil, hostErrorf(ErrPermissionDenied, "git operation %q is not allowed", op)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	runReq := &protocol.GitRun{
		NodeId:       t.Node,
		Root:         t.Path,
		Op:           op,
		Message:      req.GetCommitMessage(),
		Paths:        slices.Clone(req.GetPaths()),
		Amend:        req.GetAmend(),
		Branch:       req.GetBranch(),
		Commit:       req.GetCommit(),
		Stash:        int64(req.GetStash()),
		Rebase:       req.GetRebase(),
		Force:        req.GetForce(),
		Tag:          req.GetGitTag(),
		ResetMode:    enumText(req.GetResetMode(), "GIT_RESET_MODE_"),
		ConflictSide: enumText(req.GetConflictSide(), "GIT_CONFLICT_SIDE_"),
	}
	if op == protocol.GitOpReset {
		if runReq.ResetMode != protocol.GitResetSoft && runReq.ResetMode != protocol.GitResetMixed {
			return nil, hostErrorf(ErrInvalidArgument, "reset requires reset_mode \"soft\" or \"mixed\"")
		}
		target := strings.TrimSpace(runReq.Commit)
		if target != "HEAD~1" && !commitPattern.MatchString(target) {
			return nil, hostErrorf(ErrInvalidArgument, "%q is not a valid reset target", runReq.Commit)
		}
		runReq.Commit = target
	}
	if op == protocol.GitOpResolveConflict {
		if runReq.ConflictSide != protocol.GitConflictOurs && runReq.ConflictSide != protocol.GitConflictTheirs {
			return nil, hostErrorf(ErrInvalidArgument, "resolve_conflict requires conflict_side \"ours\" or \"theirs\"")
		}
		if len(runReq.Paths) == 0 {
			return nil, hostErrorf(ErrInvalidArgument, "resolve_conflict requires at least one path")
		}
	}
	if op == protocol.GitOpRestack {
		if n := len(req.GetBranches()); n == 0 || n > maxStackBranches {
			return nil, hostErrorf(ErrInvalidArgument, "a restack is of 1 to %d branches", maxStackBranches)
		}
		for _, b := range req.GetBranches() {
			if len(b) > maxForgeBranch || b == "" || strings.HasPrefix(b, "-") || strings.ContainsRune(b, 0) {
				return nil, hostErrorf(ErrInvalidArgument, "%q is not a branch name", b)
			}
		}
		runReq.Branches = slices.Clone(req.GetBranches())
	}
	if op == protocol.GitOpRemoveWT {
		// A forced removal deletes a worktree's changes and its unmerged
		// branch, which only the user, asked in Mako's own window, may let
		// go: a plugin removes a worktree only once nothing is left in it.
		runReq.Force = false
	}
	switch op {
	case protocol.GitOpStash:
		runReq.Message = req.GetStashMessage()
	case protocol.GitOpTag:
		runReq.Message = req.GetTagAnnotation()
	}
	jobID := "g" + nonce()
	timeout := gitRunTimeout
	if op == protocol.GitOpRestack {
		timeout = stackRunTimeout
	}
	if op == protocol.GitOpRemoveWT {
		// The repository's teardown_cmd has time of its own in it.
		timeout = max(timeout, gitops.RemoveWorktreeTimeout)
	}
	jobCtx, cancel := context.WithTimeout(h.p.m.ctx, timeout)
	if err := jobRegistryFor(h.p).admit(ctx, jobID, JobKindGit, JobRunning, tag, cancel); err != nil {
		cancel()
		return nil, err
	}

	go h.p.runGitJob(jobID, t, runReq, req.GetWorktree(), jobCtx, cancel)
	return &hostapi.GitServiceRunResponse{JobId: jobID}, nil
}

func (h *host) ForgeBranchStatus(ctx context.Context, req *hostapi.ForgeServiceBranchStatusRequest) (*hostapi.ForgeServiceBranchStatusResponse, error) {
	fh := h.p.m.cfg.Forge
	if fh == nil {
		return nil, ErrForgeUnavailable
	}
	if ok, retry := h.p.forgeReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called forge more than %d times a minute", forgeReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	fb, err := callPluginForge(ctx, h.p, func(fctx context.Context) (*ForgeBranch, error) {
		return fh.BranchStatus(fctx, t, req.GetBranch())
	})
	if err != nil {
		return nil, err
	}
	if fb == nil {
		return &hostapi.ForgeServiceBranchStatusResponse{}, nil
	}
	res := &hostapi.ForgeServiceBranchStatusResponse{
		Forge:         optionalEnum[hostapi.ForgeProvider](hostapi.ForgeProvider_value, "FORGE_PROVIDER_", fb.Forge),
		HasPr:         fb.HasPR,
		PrNumber:      fb.PRNumber,
		PrTitle:       fb.PRTitle,
		PrState:       optionalEnum[hostapi.PullRequestState](hostapi.PullRequestState_value, "PULL_REQUEST_STATE_", fb.PRState),
		PrChecks:      fb.PRChecks,
		PrAuthor:      fb.PRAuthor,
		PrFork:        fb.PRFork,
		PrAssociation: fb.PRAssociation,
		Runs:          fb.Runs,
		RunsState:     fb.RunsState,

		RunHead: fb.RunHead,
		RunId:   formatRunID(fb.RunID),
		Url:     fb.URL,
	}
	for _, pr := range fb.PRs {
		res.Prs = append(res.Prs, &hostapi.ForgeBranchPullRequest{
			Number: pr.Number, Title: pr.Title, State: optionalEnum[hostapi.PullRequestState](hostapi.PullRequestState_value, "PULL_REQUEST_STATE_", pr.State), Checks: pr.Checks, Draft: pr.Draft,
			Base: pr.Base, Head: pr.Head, Author: pr.Author, Fork: pr.Fork, HeadOwner: pr.HeadOwner,
			Url: pr.URL, Review: optionalEnum[hostapi.ReviewDecision](hostapi.ReviewDecision_value, "REVIEW_DECISION_", pr.Review), Association: pr.Association,
		})
	}
	// A host that lists none still names the one it picked.
	if len(res.Prs) == 0 && fb.HasPR && fb.PRNumber > 0 {
		res.Prs = []*hostapi.ForgeBranchPullRequest{{
			Number: fb.PRNumber, Title: fb.PRTitle, State: optionalEnum[hostapi.PullRequestState](hostapi.PullRequestState_value, "PULL_REQUEST_STATE_", fb.PRState), Checks: fb.PRChecks,
			Author: fb.PRAuthor, Fork: fb.PRFork, Association: fb.PRAssociation,
		}}
	}
	return res, nil
}

// What of a pull request's comments PullRequestDetail answers with: the
// latest maxForgeComments, each body at most maxForgeComment bytes, and
// their bodies maxForgeCommentBytes in all.
const (
	maxForgeComments     = 300
	maxForgeComment      = 8 << 10
	maxForgeCommentBytes = 256 << 10
)

// maxForgeSteps is how many of a run's job's steps a view answers with;
// GitHub caps a job at 1000.
const maxForgeSteps = 100

func (h *host) ForgePullRequestDetail(ctx context.Context, req *hostapi.ForgeServicePullRequestDetailRequest) (*hostapi.ForgeServicePullRequestDetailResponse, error) {
	fh := h.p.m.cfg.Forge
	if fh == nil {
		return nil, ErrForgeUnavailable
	}
	if ok, retry := h.p.forgeReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called forge more than %d times a minute", forgeReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	if req.GetNumber() < 0 {
		return nil, hostErrorf(ErrInvalidArgument, "pull request number must be >= 0")
	}
	detail, err := callPluginForge(ctx, h.p, func(fctx context.Context) (*ForgePRDetail, error) {
		return fh.PullRequestDetail(fctx, t, req.GetNumber())
	})
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return &hostapi.ForgeServicePullRequestDetailResponse{}, nil
	}
	body, _ := cut(detail.Body, maxGitOutput)
	resp := &hostapi.ForgeServicePullRequestDetailResponse{
		Forge:       optionalEnum[hostapi.ForgeProvider](hostapi.ForgeProvider_value, "FORGE_PROVIDER_", detail.Forge),
		Number:      detail.Number,
		Title:       detail.Title,
		State:       optionalEnum[hostapi.PullRequestState](hostapi.PullRequestState_value, "PULL_REQUEST_STATE_", detail.State),
		Url:         detail.URL,
		Head:        detail.Head,
		Base:        detail.Base,
		HeadOid:     detail.HeadOID,
		Checks:      detail.Checks,
		Body:        body,
		Viewer:      detail.Viewer,
		Author:      detail.Author,
		Fork:        detail.Fork,
		Association: detail.Association,
	}
	for _, c := range detail.CheckItems {
		resp.CheckItems = append(resp.CheckItems, &hostapi.ForgeCheckEntry{
			Name:       c.Name,
			Workflow:   c.Workflow,
			Status:     c.Status,
			Conclusion: c.Conclusion,
			Url:        c.URL,
		})
	}
	// The latest comments, as many as the bounds hold, oldest first.
	budget := maxForgeCommentBytes
	var latest []*hostapi.ForgeCommentEntry
	for _, c := range slices.Backward(detail.Comments) {
		cBody, _ := cut(c.Body, maxForgeComment)
		if len(latest) == maxForgeComments || len(cBody) > budget {
			break
		}
		budget -= len(cBody)
		latest = append(latest, &hostapi.ForgeCommentEntry{
			Author:      c.Author,
			Body:        cBody,
			Time:        c.Time,
			Review:      c.Review,
			Path:        c.Path,
			Line:        c.Line,
			Association: c.Association,
			Bot:         c.Bot,
		})
	}
	slices.Reverse(latest)
	resp.Comments = latest
	return resp, nil
}

func (h *host) ForgeFailedLogs(ctx context.Context, req *hostapi.ForgeServiceFailedLogsRequest) (*hostapi.ForgeServiceFailedLogsResponse, error) {
	fh := h.p.m.cfg.Forge
	if fh == nil {
		return nil, ErrForgeUnavailable
	}
	if ok, retry := h.p.forgeReadRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin called forge more than %d times a minute", forgeReadsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	runID, err := parseRunID(req.RunId)
	if err != nil {
		return nil, hostErrorf(ErrInvalidArgument, "run_id must be a whole number above 0")
	}
	maxLines := req.GetMaxLines()
	if maxLines <= 0 {
		maxLines = 250
	}
	if maxLines > 400 {
		maxLines = 400
	}
	fl, err := callPluginForge(ctx, h.p, func(fctx context.Context) (*ForgeFailedLogs, error) {
		return fh.FailedLogs(fctx, t, int64(runID), maxLines)
	})
	if err != nil {
		return nil, err
	}
	if fl == nil {
		return &hostapi.ForgeServiceFailedLogsResponse{}, nil
	}
	// A failure says why at the end of its log: keep that.
	trimmed, cutTrunc := cutTail(fl.Logs, maxGitOutput)
	return &hostapi.ForgeServiceFailedLogsResponse{
		Logs:      trimmed,
		Truncated: fl.Truncated || cutTrunc,
		Workflow:  fl.Workflow,
		Head:      fl.Head,
		Url:       fl.URL,
	}, nil
}

// cutTail is the end of s, at most n bytes of whole runes and, when it is
// cut, whole lines, and whether it was cut.
func cutTail(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	start := len(s) - max(n, 0)
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	if i := strings.IndexByte(s[start:], '\n'); i >= 0 && i+1 < len(s)-start {
		start += i + 1
	}
	return s[start:], true
}

func (p *plugin) runGitJob(jobID string, t GitTarget, runReq *protocol.GitRun, worktree bool, ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	select {
	case <-p.done:
		return
	default:
	}
	out, err := p.m.cfg.Git.Run(ctx, t, runReq, worktree)
	p.gitCache.jobEnded()
	trimmed, _ := cut(out, maxGitOutput)
	result := &hostapi.GitResult{Output: trimmed}
	p.finishJob(jobID, result, ClassifyHostError(err))
}

func (p *plugin) reloadInstance(instKey string) {
	p.mu.Lock()
	in, ok := p.inst[instKey]
	if !ok || in.subs <= 0 || !in.dirty {
		p.mu.Unlock()
		return
	}
	in.dirty = false
	p.mu.Unlock()
	if err := p.ensure(); err != nil {
		return
	}
	p.load(in)
	if p.rt != nil {
		p.render(instKey)
	}
}

func (p *plugin) stopGitWatchesForInstance(instKey string) bool {
	return p.m.watcherRegistry().ReleaseInstance(p.id, instKey)
}

func (p *plugin) stopAllGitWatches() {
	p.m.watcherRegistry().ReleasePlugin(p.id)
}

func (h *host) GitAuthenticate(ctx context.Context, q *hostapi.AuthenticateRequest) (*hostapi.AuthenticateResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if err := checkGesture(ctx, GestureLocal); err != nil {
		return nil, err
	}
	if ok, retry := h.p.gitRunRate.takeWithRetry(); !ok {
		return nil, rateLimited(retry, "git operation rate exceeded")
	}
	t, _, err := h.resolveGitTarget(q.Target, gh)
	if err != nil {
		return nil, err
	}
	msg, err := json.Marshal(gitops.HTTPSAuthRequest{Username: q.Username, Password: q.Password, Save: q.Save})
	if err != nil {
		return nil, err
	}
	_, err = callBounded(ctx, nil, "", 15*time.Second, func(callCtx context.Context) (string, error) {
		return gh.Run(callCtx, t, &protocol.GitRun{NodeId: t.Node, Root: t.Path, Op: protocol.GitOpAuth, Message: string(msg), Force: q.Save}, false)
	})
	return &hostapi.AuthenticateResponse{}, err
}
