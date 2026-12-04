package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin/hostapi"
	v2 "github.com/ironpark/mako/internal/plugin/hostapiv2"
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
	maxStackBranches        = 16
	maxConcurrentForgeCalls = 4
)

// gitWatchDebounce coalesces rapid filesystem notifications before reloading a
// watched block instance. It is a var so unit tests can use a short window.
var gitWatchDebounce = 300 * time.Millisecond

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

func callForgeBounded[T any](ctx context.Context, sem chan struct{}, background bool, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	timeout := forgeCallTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if background && bgForgeCallTimeout > 0 && timeout > bgForgeCallTimeout {
		timeout = bgForgeCallTimeout
	}
	if b, ok := ctx.(*budget); ok {
		left := b.wallLeft()
		if left <= 50*time.Millisecond {
			return zero, context.DeadlineExceeded
		}
		margin := min(2*time.Second, left/4)
		if avail := left - margin; avail < timeout {
			timeout = max(avail, 50*time.Millisecond)
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			wait := min(50*time.Millisecond, timeout)
			timer := time.NewTimer(wait)
			select {
			case sem <- struct{}{}:
				timer.Stop()
			case <-callCtx.Done():
				timer.Stop()
				return zero, callCtx.Err()
			case <-timer.C:
				return zero, errors.New("forge: too many stalled requests in flight")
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
	protocol.GitOpCommit:       true,
	protocol.GitOpPush:         true,
	protocol.GitOpPull:         true,
	protocol.GitOpFetch:        true,
	protocol.GitOpCheckout:     true,
	protocol.GitOpBranch:       true,
	protocol.GitOpMerge:        true,
	protocol.GitOpPR:           true,
	protocol.GitOpRemoveWT:     true,
	protocol.GitOpDiscardFiles: true,
	protocol.GitOpIgnore:       true,
	protocol.GitOpStash:        true,
	protocol.GitOpStashApply:   true,
	protocol.GitOpStashPop:     true,
	protocol.GitOpStashDrop:    true,
	protocol.GitOpTrack:        true,
	protocol.GitOpDeleteBranch: true,
	protocol.GitOpMergeBranch:  true,
	protocol.GitOpRebase:       true,
	protocol.GitOpRestack:      true,
	protocol.GitOpDetach:       true,
	protocol.GitOpCherryPick:   true,
	protocol.GitOpRevert:       true,
	protocol.GitOpTag:          true,
	protocol.GitOpContinue:     true,
	protocol.GitOpAbort:        true,
	protocol.GitOpAuth:         true,
}

type gitWatchKey struct {
	instanceKey string
	node        string
	path        string
}

type gitWatch struct {
	cancel  context.CancelFunc
	root    string
	started time.Time
}

type gitDoneEvent struct {
	Job      string `json:"job"`
	ScopeKey string `json:"scopeKey"`
	Op       string `json:"op"`
	OK       bool   `json:"ok"`
	Output   string `json:"output"`
	Error    string `json:"error"`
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
		return GitTarget{}, "", errors.New("missing git target")
	}
	if scope := target.GetScope(); scope != "" {
		if _, _, err := parseScopeKey(scope); err != nil {
			return GitTarget{}, "", err
		}
		node, folder, ok := protocol.ParseFolderScope(scope)
		if !ok {
			return GitTarget{}, "", fmt.Errorf("git target scope %q is not a folder scope", scope)
		}
		if hasDotDotSegment(folder) {
			return GitTarget{}, "", fmt.Errorf("git target folder %q must not contain \"..\"", folder)
		}
		if !h.p.hasWatchedFolder(node, folder) {
			gt := GitTarget{Node: gitHostNode(node), Path: folder}
			if !h.p.bundled || h.p.bg == nil || !h.p.bg.hasFolder(node, folder) || gh == nil || !gh.Allowed(gt) {
				return GitTarget{}, "", fmt.Errorf("git target scope %q is not an actively watched folder of this plugin", scope)
			}
			return gt, scope, nil
		}
		return GitTarget{Node: gitHostNode(node), Path: folder}, scope, nil
	}
	node, folder := target.GetNode(), target.GetPath()
	if folder == "" || strings.ContainsRune(folder, 0) || !utf8.ValidString(folder) {
		return GitTarget{}, "", errors.New("git target requires scope or a valid path")
	}
	if hasDotDotSegment(folder) {
		return GitTarget{}, "", fmt.Errorf("git target path %q must not contain \"..\"", folder)
	}
	gt := GitTarget{Node: gitHostNode(node), Path: folder}
	if gh == nil || !gh.Allowed(gt) {
		return GitTarget{}, "", fmt.Errorf("git target %q on node %q is not allowed", folder, canonicalNode(node))
	}
	return gt, protocol.FolderScope(canonicalNode(node), folder), nil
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
		Status:  f.GetStatus(),
		Added:   clampInt32(f.GetAdded()),
		Removed: clampInt32(f.GetRemoved()),
		Binary:  f.GetBinary(),
		Viewed:  f.GetViewed(),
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

func (h *host) GitStatus(ctx context.Context, req *hostapi.GitServiceStatusRequest) (*hostapi.GitServiceStatusResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if !h.p.gitReadRate.take() {
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	key := gitStatusKey{repo: cacheRepo(t), base: req.GetBase()}
	if !req.GetFresh() && !h.p.isInBackground() {
		if resp := h.p.gitCache.getStatus(key, h.p.watchedSince(key.repo)); resp != nil {
			return resp, nil
		}
	}
	stamp := h.p.gitCache.stamp(key.repo)
	ch, err := gh.Status(ctx, t, req.GetBase())
	if err != nil {
		return nil, err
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
		Base:           req.GetBase(),
		DefaultBranch:  ch.GetDefaultBranch(),
	}
	defer h.p.gitCache.putStatus(key, stamp, resp)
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
	return resp, nil
}

func (h *host) GitScopedChanges(ctx context.Context, req *hostapi.GitServiceScopedChangesRequest) (*hostapi.GitServiceScopedChangesResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if !h.p.gitReadRate.take() {
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	diffScope := strings.TrimSpace(req.GetDiffScope())
	switch diffScope {
	case protocol.DiffScopeLatestTurn:
		if strings.TrimSpace(req.GetBase()) != "" {
			return nil, errors.New("conflicting selectors: base cannot be combined with latest_turn")
		}
	case protocol.DiffScopeBranch:
		if strings.TrimSpace(req.GetCheckpoint()) != "" || strings.TrimSpace(req.GetSessionId()) != "" {
			return nil, errors.New("conflicting selectors: checkpoint/session_id cannot be combined with branch")
		}
	default:
		return nil, fmt.Errorf("unknown diff_scope %q (want %q or %q)", diffScope, protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch)
	}
	key := gitScopedKey{
		repo:       cacheRepo(t),
		diffScope:  diffScope,
		base:       req.GetBase(),
		checkpoint: req.GetCheckpoint(),
		sessionID:  req.GetSessionId(),
	}
	if !req.GetFresh() && !h.p.isInBackground() {
		if resp := h.p.gitCache.getScoped(key, h.p.watchedSince(key.repo)); resp != nil {
			return resp, nil
		}
	}
	stamp := h.p.gitCache.stamp(key.repo)
	sh, ok := gh.(GitScopedHost)
	if !ok {
		return &hostapi.GitServiceScopedChangesResponse{
			DiffScope:      diffScope,
			DisabledReason: "Scoped diffs are not supported on this host.",
		}, nil
	}
	res, err := sh.ScopedChanges(ctx, t, &protocol.GitScopedChanges{
		Path:       t.Path,
		DiffScope:  diffScope,
		Base:       req.GetBase(),
		SessionId:  req.GetSessionId(),
		Checkpoint: req.GetCheckpoint(),
	})
	if err != nil {
		return nil, err
	}
	resp := &hostapi.GitServiceScopedChangesResponse{
		Root:              res.GetRoot(),
		Branch:            res.GetBranch(),
		DiffScope:         res.GetDiffScope(),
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
	h.p.gitCache.putScoped(key, stamp, resp)
	return resp, nil
}

func (h *host) GitHistory(ctx context.Context, req *hostapi.GitServiceHistoryRequest) (*hostapi.GitServiceHistoryResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if !h.p.gitReadRate.take() {
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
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
		hist, err = sh.LogWithBase(ctx, t, maxCommits, req.GetKnown(), base)
	} else {
		hist, err = gh.Log(ctx, t, maxCommits, req.GetKnown())
	}
	if err != nil {
		return nil, err
	}
	h.p.gitCache.putHistory(repo, base, stamp, hist.GetFingerprint(), hist.GetCurrent(), hist.GetResolvedBase(), hist.GetOnBaseBranch(), hist.GetDisabledReason())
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
	return resp, nil
}

func (h *host) GitShowCommit(ctx context.Context, req *hostapi.GitServiceShowCommitRequest) (*hostapi.GitServiceShowCommitResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if !h.p.gitReadRate.take() {
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	if req.GetHash() == "" {
		return nil, errors.New("commit hash is required")
	}
	info, err := gh.Show(ctx, t, req.GetHash())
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

func (h *host) GitWatch(_ context.Context, req *hostapi.GitServiceWatchRequest) (*hostapi.GitServiceWatchResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	instKey := h.p.getActiveInstance()
	if instKey == "" {
		return nil, errors.New("git.watch must be called from a block instance")
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	key := gitWatchKey{
		instanceKey: instKey,
		node:        canonicalNode(t.Node),
		path:        cleanSlashPath(t.Path),
	}

	h.p.gitWatchMu.Lock()
	if existing, ok := h.p.gitWatches[key]; ok {
		root := existing.root
		h.p.gitWatchMu.Unlock()
		return &hostapi.GitServiceWatchResponse{Root: root}, nil
	}
	if len(h.p.gitWatches) >= maxGitWatches {
		h.p.gitWatchMu.Unlock()
		return nil, fmt.Errorf("the plugin watches %d repositories, its most", maxGitWatches)
	}
	if !h.p.gitReadRate.take() {
		h.p.gitWatchMu.Unlock()
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
	}
	wctx, cancel := context.WithCancel(h.p.m.ctx)
	w := &gitWatch{cancel: cancel, root: t.Path, started: time.Now()}
	h.p.gitWatches[key] = w
	h.p.gitWatchMu.Unlock()

	go h.p.runGitWatch(wctx, key, t, w)
	return &hostapi.GitServiceWatchResponse{Root: w.root}, nil
}

func (h *host) GitUnwatch(_ context.Context, req *hostapi.GitServiceUnwatchRequest) (*hostapi.GitServiceUnwatchResponse, error) {
	instKey := h.p.getActiveInstance()
	if instKey == "" {
		return nil, errors.New("git.unwatch must be called from a block instance")
	}
	target := req.GetTarget()
	if target == nil {
		return nil, errors.New("missing git target")
	}
	var node, folder string
	if scope := target.GetScope(); scope != "" {
		n, f, ok := protocol.ParseFolderScope(scope)
		if !ok {
			return nil, fmt.Errorf("git target scope %q is not a folder scope", scope)
		}
		node, folder = n, f
	} else {
		node, folder = target.GetNode(), target.GetPath()
		if folder == "" {
			return nil, errors.New("git target requires scope or path")
		}
	}
	key := gitWatchKey{
		instanceKey: instKey,
		node:        canonicalNode(node),
		path:        cleanSlashPath(folder),
	}
	h.p.gitWatchMu.Lock()
	if w, ok := h.p.gitWatches[key]; ok {
		delete(h.p.gitWatches, key)
		w.cancel()
	}
	h.p.gitWatchMu.Unlock()
	return &hostapi.GitServiceUnwatchResponse{}, nil
}

// draftTextCallTimeout bounds GitService.DraftText strictly inside Limits.Wall
// so a slow model never trips errWall and kills the plugin.
var draftTextCallTimeout = 24 * time.Second

func (h *host) GitDraftText(ctx context.Context, req *hostapi.GitServiceDraftTextRequest) (*hostapi.GitServiceDraftTextResponse, error) {
	gh := h.p.m.cfg.Git
	if gh == nil {
		return nil, ErrGitUnavailable
	}
	if !h.p.isLocalGesture() {
		return nil, errors.New("git.draftText runs only in answer to a local user gesture")
	}
	if !h.p.gitReadRate.take() {
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(req.GetKind()))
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
	timeout := draftTextCallTimeout
	if b, ok := ctx.(*budget); ok {
		left := b.wallLeft()
		if left <= 50*time.Millisecond {
			return &hostapi.GitServiceDraftTextResponse{
				Available: true,
				Error:     context.DeadlineExceeded.Error(),
			}, nil
		}
		margin := min(2*time.Second, left/4)
		if avail := left - margin; avail < timeout {
			timeout = max(avail, 50*time.Millisecond)
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	paths := make([]string, 0, len(req.GetPaths()))
	for _, p := range req.GetPaths() {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	res, err := drafter.DraftText(callCtx, t, GitDraftRequest{
		Kind:  kind,
		Base:  strings.TrimSpace(req.GetBase()),
		Paths: paths,
		Amend: req.GetAmend(),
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
	if !h.p.isGesture() {
		return nil, errors.New("git.run runs only in answer to a user gesture")
	}
	if !h.p.gitRunRate.take() {
		return nil, fmt.Errorf("the plugin ran git operations more than %d times a minute", gitRunsPerMin)
	}
	op := req.GetOp()
	if !allowedGitOps[op] {
		return nil, fmt.Errorf("git operation %q is not allowed", op)
	}
	t, scopeKey, err := h.resolveGitTarget(req.GetTarget(), gh)
	if err != nil {
		return nil, err
	}
	runReq := &protocol.GitRun{
		NodeId:  t.Node,
		Root:    t.Path,
		Op:      op,
		Message: req.GetMessage(),
		Paths:   slices.Clone(req.GetPaths()),
		Amend:   req.GetAmend(),
		Branch:  req.GetBranch(),
		Commit:  req.GetCommit(),
		Stash:   int64(req.GetStash()),
		Rebase:  req.GetRebase(),
		Force:   req.GetForce(),
		Tag:     req.GetTag(),
	}
	if op == protocol.GitOpRestack {
		if n := len(req.GetBranches()); n == 0 || n > maxStackBranches {
			return nil, fmt.Errorf("a restack is of 1 to %d branches", maxStackBranches)
		}
		for _, b := range req.GetBranches() {
			if len(b) > maxForgeBranch || b == "" || strings.HasPrefix(b, "-") || strings.ContainsRune(b, 0) {
				return nil, fmt.Errorf("%q is not a branch name", b)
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
	if op == protocol.GitOpAuth {
		// Restrict plugin-originated auth requests to the target repository's
		// own HTTPS remote by stripping any caller-supplied URL, and execute
		// synchronously so callers can validate and immediately retry sync ops
		// inside the same user gesture.
		var authReq gitops.HTTPSAuthRequest
		if err := json.Unmarshal([]byte(req.GetMessage()), &authReq); err != nil {
			return nil, errors.New("invalid HTTPS credential request")
		}
		authReq.URL = ""
		if req.GetForce() {
			authReq.Save = true
		}
		sanitized, err := json.Marshal(authReq)
		if err != nil {
			return nil, err
		}
		runReq.Message = string(sanitized)
		runReq.Force = authReq.Save
		authCtx, cancel := context.WithTimeout(h.p.m.ctx, 15*time.Second)
		defer cancel()
		if _, err := gh.Run(authCtx, t, runReq, false); err != nil {
			return nil, err
		}
		return &hostapi.GitServiceRunResponse{}, nil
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
	notifyCanceled := func(why string) {
		h.p.deliverGitDone(gitDoneEvent{Job: jobID, ScopeKey: scopeKey, Op: op, Error: why})
	}
	if err := jobRegistryFor(h.p).admit(ctx, jobID, JobKindGit, JobRunning, "", cancel, notifyCanceled); err != nil {
		cancel()
		return nil, err
	}

	go h.p.runGitJob(jobID, scopeKey, t, runReq, req.GetWorktree(), jobCtx, cancel)
	return &hostapi.GitServiceRunResponse{Job: jobID}, nil
}

func (h *host) ForgeBranchStatus(ctx context.Context, req *hostapi.ForgeServiceBranchStatusRequest) (*hostapi.ForgeServiceBranchStatusResponse, error) {
	fh := h.p.m.cfg.Forge
	if fh == nil {
		return nil, ErrForgeUnavailable
	}
	if !h.p.forgeReadRate.take() {
		return nil, fmt.Errorf("the plugin called forge more than %d times a minute", forgeReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	fb, err := callForgeBounded(ctx, h.p.forgeSem, h.p.isInBackground(), func(fctx context.Context) (*ForgeBranch, error) {
		return fh.BranchStatus(fctx, t, req.GetBranch())
	})
	if err != nil {
		return nil, err
	}
	if fb == nil {
		return &hostapi.ForgeServiceBranchStatusResponse{}, nil
	}
	res := &hostapi.ForgeServiceBranchStatusResponse{
		Forge:         fb.Forge,
		HasPr:         fb.HasPR,
		PrNumber:      fb.PRNumber,
		PrTitle:       fb.PRTitle,
		PrState:       fb.PRState,
		PrChecks:      fb.PRChecks,
		PrAuthor:      fb.PRAuthor,
		PrFork:        fb.PRFork,
		PrAssociation: fb.PRAssociation,
		Runs:          fb.Runs,
		RunsState:     fb.RunsState,
		RunNumber:     runNumber32(fb.RunID),
		RunHead:       fb.RunHead,
		RunId:         float64(fb.RunID),
		Url:           fb.URL,
	}
	for _, pr := range fb.PRs {
		res.Prs = append(res.Prs, &hostapi.ForgeBranchPullRequest{
			Number: pr.Number, Title: pr.Title, State: pr.State, Checks: pr.Checks, Draft: pr.Draft,
			Base: pr.Base, Head: pr.Head, Author: pr.Author, Fork: pr.Fork, HeadOwner: pr.HeadOwner,
			Url: pr.URL, Review: pr.Review, Association: pr.Association,
		})
	}
	// A host that lists none still names the one it picked.
	if len(res.Prs) == 0 && fb.HasPR && fb.PRNumber > 0 {
		res.Prs = []*hostapi.ForgeBranchPullRequest{{
			Number: fb.PRNumber, Title: fb.PRTitle, State: fb.PRState, Checks: fb.PRChecks,
			Author: fb.PRAuthor, Fork: fb.PRFork, Association: fb.PRAssociation,
		}}
	}
	return res, nil
}

// runNumber32 is a run's ID as the 32-bit run_number carries it: 0 when it
// does not fit, as GitHub's do not.
func runNumber32(id int64) int32 {
	if id <= 0 || id > math.MaxInt32 {
		return 0
	}
	return int32(id)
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

// maxRunID is the largest run ID a JavaScript number holds exactly.
const maxRunID = 1 << 53

func (h *host) ForgePullRequestDetail(ctx context.Context, req *hostapi.ForgeServicePullRequestDetailRequest) (*hostapi.ForgeServicePullRequestDetailResponse, error) {
	fh := h.p.m.cfg.Forge
	if fh == nil {
		return nil, ErrForgeUnavailable
	}
	if !h.p.forgeReadRate.take() {
		return nil, fmt.Errorf("the plugin called forge more than %d times a minute", forgeReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	if req.GetNumber() < 0 {
		return nil, errors.New("pull request number must be >= 0")
	}
	detail, err := callForgeBounded(ctx, h.p.forgeSem, h.p.isInBackground(), func(fctx context.Context) (*ForgePRDetail, error) {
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
		Forge:       detail.Forge,
		Number:      detail.Number,
		Title:       detail.Title,
		State:       detail.State,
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
	if !h.p.forgeReadRate.take() {
		return nil, fmt.Errorf("the plugin called forge more than %d times a minute", forgeReadsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	runID := req.GetRunId()
	if !(runID > 0 && runID <= maxRunID && runID == math.Trunc(runID)) {
		return nil, errors.New("run_id must be a whole number above 0")
	}
	maxLines := req.GetMaxLines()
	if maxLines <= 0 {
		maxLines = 250
	}
	if maxLines > 400 {
		maxLines = 400
	}
	fl, err := callForgeBounded(ctx, h.p.forgeSem, h.p.isInBackground(), func(fctx context.Context) (*ForgeFailedLogs, error) {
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

func (p *plugin) runGitJob(jobID, scopeKey string, t GitTarget, runReq *protocol.GitRun, worktree bool, ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	select {
	case <-p.done:
		return
	default:
	}
	out, err := p.m.cfg.Git.Run(ctx, t, runReq, worktree)
	p.gitCache.jobEnded()
	trimmed, _ := cut(out, maxGitOutput)
	ev := gitDoneEvent{
		Job:      jobID,
		ScopeKey: scopeKey,
		Op:       runReq.GetOp(),
		OK:       err == nil,
		Output:   trimmed,
	}
	if err != nil {
		ev.Error = err.Error()
	}
	result := &v2.GitResult{Output: trimmed}
	p.finishV1Job(jobID, result, ClassifyHostError(err), func() { p.deliverGitDone(ev) })
}

func (p *plugin) deliverGitDone(ev gitDoneEvent) {
	if !p.hasGrant(hostapi.PermGitWrite) || p.ensure() != nil {
		return
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if _, err := p.invoke("gitDone", false, string(b)); err != nil {
		p.m.cfg.Log.Debug("plugin's gitDone handler failed", "plugin", p.id, "op", ev.Op, "err", err)
	}
	p.drainEffects()
	p.afterCall(ev.ScopeKey)
}

func (p *plugin) runGitWatch(ctx context.Context, key gitWatchKey, t GitTarget, w *gitWatch) {
	var mu sync.Mutex
	var timer *time.Timer
	trigger := func() {
		// What was read of the repository is read again, from now.
		p.gitCache.changed(gitCacheRepo{node: key.node, path: key.path})
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if timer == nil {
			timer = time.AfterFunc(gitWatchDebounce, func() {
				if ctx.Err() != nil {
					return
				}
				p.scheduleInstanceReload(key.instanceKey)
			})
		} else {
			timer.Reset(gitWatchDebounce)
		}
	}
	defer func() {
		mu.Lock()
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		p.gitWatchMu.Lock()
		if cur, ok := p.gitWatches[key]; ok && cur == w {
			delete(p.gitWatches, key)
		}
		p.gitWatchMu.Unlock()
	}()
	if err := p.m.cfg.Git.Watch(ctx, t, trigger); err != nil && ctx.Err() == nil {
		p.m.cfg.Log.Warn("plugin git watch stopped", "plugin", p.id, "path", t.Path, "err", err)
	}
}

func (p *plugin) scheduleInstanceReload(instKey string) {
	p.mu.Lock()
	in, ok := p.inst[instKey]
	if !ok || in.subs <= 0 {
		p.mu.Unlock()
		return
	}
	if in.loading || in.dirty {
		in.dirty = true
		p.mu.Unlock()
		return
	}
	in.dirty = true
	p.mu.Unlock()
	if !p.post(func() { p.reloadInstance(instKey) }) {
		p.mu.Lock()
		if cur, ok := p.inst[instKey]; ok && cur == in {
			cur.dirty = false
		}
		p.mu.Unlock()
	}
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
	p.gitWatchMu.Lock()
	var cancels []context.CancelFunc
	for k, w := range p.gitWatches {
		if k.instanceKey == instKey {
			cancels = append(cancels, w.cancel)
			delete(p.gitWatches, k)
		}
	}
	p.gitWatchMu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels) > 0
}

func (p *plugin) stopAllGitWatches() {
	p.gitWatchMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(p.gitWatches))
	for k, w := range p.gitWatches {
		cancels = append(cancels, w.cancel)
		delete(p.gitWatches, k)
	}
	p.gitWatchMu.Unlock()
	for _, c := range cancels {
		c()
	}
}
