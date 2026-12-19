package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/sshdirect"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/fsutil"
)

// gitWatchFallbackInterval is how often daemonGitHost.Watch polls gitops.Stamp
// when filesystem tree watching is unavailable or stops with an error. It is a
// var so unit tests can shorten it.
var gitWatchFallbackInterval = 5 * time.Second

func (d *Daemon) pluginGitHost() plugin.GitHost { return daemonGitHost{d} }

func (d *Daemon) pluginForgeHost() plugin.ForgeHost { return daemonForgeHost{d} }

type daemonGitHost struct{ d *Daemon }

var (
	_ plugin.GitHost         = daemonGitHost{}
	_ plugin.GitScopedHost   = daemonGitHost{}
	_ plugin.GitSnapshotHost = daemonGitHost{}
)

type daemonForgeHost struct{ d *Daemon }

var _ plugin.ForgeHost = daemonForgeHost{}

func (d *Daemon) isLocalGitNode(node string) bool {
	return node == "" || node == protocol.LocalScopeNode || d.local(node)
}

func (d *Daemon) canonicalGitNode(node string) string {
	if d.isLocalGitNode(node) {
		return d.config().NodeID
	}
	return node
}

// localSessionSnapshots returns the daemon's live sessions followed by its
// saved (non-live) sessions without performing disk git HEAD reads.
func (d *Daemon) localSessionSnapshots() []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	live := map[string]bool{}
	if d.sessions != nil {
		out = d.sessions.list()
		for _, info := range out {
			live[info.GetId()] = true
		}
	}
	defaultNodeID := d.config().NodeID
	for _, rec := range d.storeSessions().AllRecords() {
		if !live[rec.ID] {
			out = append(out, sessionstore.SynthesizeStoppedInfo(rec, defaultNodeID))
		}
	}
	return out
}

// localWorktreeAt returns a copy of the session worktree sitting at dir on this
// node, or nil if none matches.
func (d *Daemon) localWorktreeAt(dir string) *protocol.Worktree {
	if dir == "" {
		return nil
	}
	for _, info := range d.localSessionSnapshots() {
		if w := info.GetWorktree(); w != nil && w.GetPath() != "" && sameLocalPath(w.GetPath(), dir) {
			return proto.CloneOf(w)
		}
	}
	return nil
}

// remoteNodeSessions returns all known sessions on non-local nodeID across
// IVNP mesh peers, locally-hosted direct-SSH sessions, and tunneled SSH daemons.
func (d *Daemon) remoteNodeSessions(nodeID string) []*protocol.SessionInfo {
	if nodeID == "" {
		return nil
	}
	var out []*protocol.SessionInfo
	for _, info := range d.meshSessions(d.routing()) {
		if info.GetNodeId() == nodeID {
			out = append(out, info)
		}
	}
	for _, info := range d.localSessionSnapshots() {
		if info.GetNodeId() == nodeID {
			out = appendUnlisted(out, []*protocol.SessionInfo{info})
		}
	}
	if d.ssh != nil {
		for _, info := range d.ssh.daemonSessions() {
			if info.GetNodeId() == nodeID {
				out = appendUnlisted(out, []*protocol.SessionInfo{info})
			}
		}
	}
	return out
}

// remoteWorktreeAt returns a copy of the peer-reported or SSH session worktree
// sitting at dir on nodeID, or nil if none matches.
func (d *Daemon) remoteWorktreeAt(nodeID, dir string) *protocol.Worktree {
	if nodeID == "" || dir == "" {
		return nil
	}
	for _, info := range d.remoteNodeSessions(nodeID) {
		if w := info.GetWorktree(); w != nil && w.GetPath() != "" && sameRemotePath(w.GetPath(), dir) {
			return proto.CloneOf(w)
		}
	}
	return nil
}

func sameLocalPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	return cleanPath(a) == cleanPath(b)
}

func localPathWithin(target, base string) bool {
	if target == "" || base == "" {
		return false
	}
	if pathscope.Within(filepath.Clean(target), filepath.Clean(base)) {
		return true
	}
	return pathscope.Within(cleanPath(target), cleanPath(base))
}

// realPath is p, absolute, read through its symbolic links as far as it
// exists: what does not exist yet is joined, as it is, to the nearest
// folder that does.
func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	rest := ""
	for dir := abs; ; {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

func cleanRemotePath(p string) string {
	if p == "" {
		return ""
	}
	s := strings.ReplaceAll(p, `\`, "/")
	s = path.Clean(s)
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}

func hasDotDotPath(p string) bool {
	for seg := range strings.SplitSeq(strings.ReplaceAll(p, `\`, "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func sameRemotePath(a, b string) bool {
	if a == "" || b == "" || hasDotDotPath(a) || hasDotDotPath(b) {
		return false
	}
	return cleanRemotePath(a) == cleanRemotePath(b)
}

func remotePathWithin(target, base string) bool {
	if target == "" || base == "" || hasDotDotPath(target) || hasDotDotPath(base) {
		return false
	}
	return pathscope.Within(cleanRemotePath(target), cleanRemotePath(base))
}

// Allowed reports whether t lies within a registered project location on t.Node
// or a live/saved/peer-reported session folder or worktree on t.Node.
func (g daemonGitHost) Allowed(t plugin.GitTarget) bool {
	d := g.d
	if t.Path == "" || strings.ContainsRune(t.Path, 0) || hasDotDotPath(t.Path) {
		return false
	}
	local := d.isLocalGitNode(t.Node)
	nodeID := d.canonicalGitNode(t.Node)
	st := d.workspace.get(false).GetState()

	if local {
		if !filepath.IsAbs(t.Path) || !utf8.ValidString(t.Path) {
			return false
		}
		// Within as both read through their links: a link inside a
		// project that points out of it is not within it.
		real := realPath(t.Path)
		within := func(base string) bool { return base != "" && pathscope.Within(real, realPath(base)) }
		for _, p := range d.projects.get() {
			if slices.ContainsFunc(p.GetPaths(), within) {
				return true
			}
		}
		if st != nil && nodeID != "" {
			for _, sc := range workspace.Scopes(st, nodeID) {
				if slices.ContainsFunc(sc.GetPaths(), within) {
					return true
				}
			}
		}
		for _, info := range d.localSessionSnapshots() {
			if !d.peerVisibleSessionInfo(info) {
				continue
			}
			if within(info.GetProject()) {
				return true
			}
			if w := info.GetWorktree(); w != nil {
				if within(w.GetPath()) || within(w.GetRepo()) {
					return true
				}
			}
			if within(info.GetRepo()) {
				return true
			}
		}
		return false
	}

	if st != nil && nodeID != "" {
		for _, sc := range workspace.Scopes(st, nodeID) {
			for _, loc := range sc.GetPaths() {
				if remotePathWithin(t.Path, loc) {
					return true
				}
			}
		}
	}
	for _, info := range d.remoteNodeSessions(nodeID) {
		if p := info.GetProject(); p != "" && remotePathWithin(t.Path, p) {
			return true
		}
		if w := info.GetWorktree(); w != nil {
			if w.GetPath() != "" && remotePathWithin(t.Path, w.GetPath()) {
				return true
			}
			if w.GetRepo() != "" && remotePathWithin(t.Path, w.GetRepo()) {
				return true
			}
		}
		if r := info.GetRepo(); r != "" && remotePathWithin(t.Path, r) {
			return true
		}
	}
	return false
}

// scopedReadPrefix checks whether a folder-scoped git read on t may widen to
// its enclosing worktree top. When top is allowed, pathPrefix is "" and
// effectivePath is top; when only the subfolder is allowed, effectivePath is
// folder and pathPrefix is the repo-relative literal prefix (keeping returned
// file paths repo-relative without leaking sibling files).
func (g daemonGitHost) scopedReadPrefix(ctx context.Context, t plugin.GitTarget) (effectivePath, pathPrefix string, restricted bool, err error) {
	d := g.d
	if d.isLocalGitNode(t.Node) {
		if err := absolute(t.Path); err != nil {
			return "", "", false, err
		}
		folder := realPath(t.Path)
		top := gitWorkTreeTop(folder)
		if top == "" || top == folder {
			return t.Path, "", false, nil
		}
		if g.Allowed(plugin.GitTarget{Node: t.Node, Path: top}) {
			return top, "", false, nil
		}
		rel, rerr := filepath.Rel(top, folder)
		if rerr != nil || rel == "." || !filepath.IsLocal(rel) {
			return "", "", false, errors.New("repository root is outside allowed scope")
		}
		return folder, filepath.ToSlash(rel), true, nil
	}
	if d.isDirectSSH(t.Node) {
		scope, serr := onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (sshdirect.GitWorkTreeScope, error) {
			return sshdirect.ResolveGitWorkTree(ctx, host, ctrl, home, t.Path, nil)
		})
		if serr != nil {
			return "", "", false, serr
		}
		if scope.Top == "" || scope.Folder == "" || sameRemotePath(scope.Top, scope.Folder) {
			return t.Path, "", false, nil
		}
		if g.Allowed(plugin.GitTarget{Node: t.Node, Path: scope.Top}) {
			return scope.Top, "", false, nil
		}
		cleanTop := cleanRemotePath(scope.Top)
		cleanFolder := cleanRemotePath(scope.Folder)
		prefix := cleanTop + "/"
		if !strings.HasPrefix(cleanFolder, prefix) {
			return "", "", false, errors.New("repository root is outside allowed scope")
		}
		return scope.Folder, strings.TrimPrefix(cleanFolder, prefix), true, nil
	}
	return t.Path, "", false, nil
}

func (d *Daemon) peerSupportsRevision(nodeID string, minRev int64) bool {
	if nodeID == "" || d.local(nodeID) || d.isDirectSSH(nodeID) {
		return true
	}
	n, err := d.node(nodeID)
	if err != nil {
		return false
	}
	return n.GetRevision() >= minRev
}

func (g daemonGitHost) Status(ctx context.Context, t plugin.GitTarget, base string) (*protocol.GitChanges, error) {
	return g.status(ctx, t, base, true)
}

func (g daemonGitHost) Snapshot(ctx context.Context, t plugin.GitTarget, r *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error) {
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	req := proto.CloneOf(r)
	if req == nil {
		req = &protocol.GitSnapshot{}
	}
	req.Path = t.Path
	var pathPrefix string
	var restricted, scoped bool
	if req.GetBase() != "" || req.GetDiffScope() == protocol.DiffScopeBranch || req.GetDiffScope() == protocol.DiffScopeLatestTurn {
		eff, pref, restr, err := g.scopedReadPrefix(ctx, t)
		if err != nil {
			return nil, err
		}
		req.Path, pathPrefix, restricted, scoped = eff, pref, restr, true
	}

	var (
		res *protocol.GitSnapshotResult
		err error
	)
	switch {
	case d.isLocalGitNode(t.Node):
		res, err = d.gitSnapshotLocalIn(ctx, req, pathPrefix)
	case d.isDirectSSH(t.Node):
		res, err = onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (*protocol.GitSnapshotResult, error) {
			return sshdirect.GitSnapshotIn(ctx, host, ctrl, home, req, pathPrefix)
		})
	case d.peerSupportsRevision(t.Node, protocol.RevisionGitSnapshot):
		req.NodeId = t.Node
		res, err = forward[*protocol.GitSnapshotResult](ctx, d, protocol.TypeGitSnapshot, req)
	default:
		// Legacy peer (< RevisionGitSnapshot): fall back to parallel individual RPCs.
		res = g.snapshotFallback(ctx, t, req)
	}
	if err != nil || res == nil {
		return res, err
	}
	if restricted {
		if res.Status != nil {
			res.Status.Root = req.Path
		}
		if res.Scoped != nil {
			res.Scoped.Root = req.Path
		}
	}
	if ch := res.Status; ch != nil && len(ch.GetWorktrees()) > 0 {
		wtRestricted := restricted
		switch {
		case !d.isLocalGitNode(t.Node) && !d.isDirectSSH(t.Node):
			wtRestricted = wtRestricted || ch.GetRoot() != "" && !sameRemotePath(ch.GetRoot(), t.Path) && !g.Allowed(plugin.GitTarget{Node: t.Node, Path: ch.GetRoot()})
		case !scoped:
			_, _, r, rerr := g.scopedReadPrefix(ctx, t)
			wtRestricted = rerr != nil || r
		}
		if wtRestricted {
			ch.Worktrees = filterWorktreesWithin(ch.GetWorktrees(), t.Path, d.isLocalGitNode(t.Node))
		}
	}
	return res, nil
}

func (g daemonGitHost) snapshotFallback(ctx context.Context, t plugin.GitTarget, req *protocol.GitSnapshot) *protocol.GitSnapshotResult {
	res := &protocol.GitSnapshotResult{}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	wg.Go(func() {
		ch, err := g.status(ctx, t, req.GetBase(), req.GetWorktrees())
		mu.Lock()
		if err != nil {
			res.StatusError = err.Error()
		} else {
			res.Status = ch
		}
		mu.Unlock()
	})
	if req.GetIncludeHistory() {
		wg.Go(func() {
			hist, err := g.Log(ctx, t, int(req.GetHistoryMax()), req.GetHistoryKnown())
			mu.Lock()
			if err != nil {
				res.HistoryError = err.Error()
			} else {
				res.History = hist
			}
			mu.Unlock()
		})
	}
	switch strings.TrimSpace(req.GetDiffScope()) {
	case protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch:
		wg.Go(func() {
			scoped, err := g.ScopedChanges(ctx, t, &protocol.GitScopedChanges{
				Path:       t.Path,
				DiffScope:  req.GetDiffScope(),
				Base:       req.GetScopeBase(),
				SessionId:  req.GetSessionId(),
				Checkpoint: req.GetCheckpoint(),
			})
			mu.Lock()
			if err != nil {
				res.ScopedError = err.Error()
			} else {
				res.Scoped = scoped
			}
			mu.Unlock()
		})
	case "commits":
		wg.Go(func() {
			bc, err := g.LogWithBase(ctx, t, int(req.GetBranchCommitsMax()), "", cmp.Or(strings.TrimSpace(req.GetScopeBase()), "auto"))
			mu.Lock()
			if err != nil {
				res.BranchCommitsError = err.Error()
			} else {
				res.BranchCommits = bc
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	return res
}

// status reads the changes of the work tree at t, with its repository's
// worktrees when worktrees asks for them. A plugin limited to a subfolder of
// the repository sees only the worktrees inside that subfolder.
func (g daemonGitHost) status(ctx context.Context, t plugin.GitTarget, base string, worktrees bool) (*protocol.GitChanges, error) {
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	req := &protocol.GitStatus{Path: t.Path, Base: base, Worktrees: worktrees}
	var pathPrefix string
	var restricted, scoped bool
	if base != "" {
		eff, pref, restr, err := g.scopedReadPrefix(ctx, t)
		if err != nil {
			return nil, err
		}
		req.Path, pathPrefix, restricted, scoped = eff, pref, restr, true
	}
	var (
		ch  *protocol.GitChanges
		err error
	)
	if d.isLocalGitNode(t.Node) {
		ch, err = d.gitStatusLocalIn(ctx, req, pathPrefix)
		if err == nil && restricted && ch != nil {
			ch.Root = req.Path
		}
	} else {
		req.NodeId = t.Node
		if d.isDirectSSH(t.Node) {
			ch, err = onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (*protocol.GitChanges, error) {
				return sshdirect.GitStatusIn(ctx, host, ctrl, home, req, pathPrefix)
			})
			if err == nil && restricted && ch != nil {
				ch.Root = req.Path
			}
		} else {
			ch, err = forward[*protocol.GitChanges](ctx, d, protocol.TypeGitStatus, req)
		}
	}
	if err != nil || ch == nil || len(ch.GetWorktrees()) == 0 {
		return ch, err
	}
	switch {
	case !d.isLocalGitNode(t.Node) && !d.isDirectSSH(t.Node):
		// scopedReadPrefix cannot see into a peer: what it read was the
		// work tree's top, which the plugin must be allowed at itself.
		restricted = restricted || ch.GetRoot() != "" && !sameRemotePath(ch.GetRoot(), t.Path) && !g.Allowed(plugin.GitTarget{Node: t.Node, Path: ch.GetRoot()})
	case !scoped:
		_, _, r, rerr := g.scopedReadPrefix(ctx, t)
		restricted = rerr != nil || r
	}
	if restricted {
		ch.Worktrees = filterWorktreesWithin(ch.GetWorktrees(), t.Path, d.isLocalGitNode(t.Node))
	}
	return ch, nil
}

func filterWorktreesWithin(worktrees []*protocol.GitWorktreeListEntry, scopePath string, local bool) []*protocol.GitWorktreeListEntry {
	var out []*protocol.GitWorktreeListEntry
	for _, wt := range worktrees {
		p := wt.GetPath()
		if p == "" {
			continue
		}
		var ok bool
		if local {
			ok = localPathWithin(p, scopePath)
		} else {
			ok = remotePathWithin(p, scopePath)
		}
		if ok {
			out = append(out, wt)
		}
	}
	return out
}

func (g daemonGitHost) Log(ctx context.Context, t plugin.GitTarget, max int, known string) (*protocol.GitHistory, error) {
	return g.LogWithBase(ctx, t, max, known, "")
}

func (g daemonGitHost) LogWithBase(ctx context.Context, t plugin.GitTarget, max int, known, base string) (*protocol.GitHistory, error) {
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	req := &protocol.GitLog{Root: t.Path, Max: int64(max), Known: known, Base: base}
	if d.isLocalGitNode(t.Node) {
		return d.gitLogLocal(ctx, req)
	}
	req.NodeId = t.Node
	if d.isDirectSSH(t.Node) {
		return onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (*protocol.GitHistory, error) {
			return sshdirect.GitLog(ctx, host, ctrl, home, req)
		})
	}
	if strings.TrimSpace(base) != "" && !d.peerSupportsRevision(t.Node, protocol.RevisionDiffScopes) {
		return &protocol.GitHistory{
			DisabledReason: "The mako on this node is older and cannot do this. Update it there.",
		}, nil
	}
	return forward[*protocol.GitHistory](ctx, d, protocol.TypeGitLog, req)
}

func (g daemonGitHost) ScopedChanges(ctx context.Context, t plugin.GitTarget, r *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	req := proto.CloneOf(r)
	if req == nil {
		req = &protocol.GitScopedChanges{}
	}
	req.Path = t.Path
	if err := validateScopedChangesReq(req); err != nil {
		return nil, err
	}
	eff, pathPrefix, restricted, err := g.scopedReadPrefix(ctx, t)
	if err != nil {
		return nil, err
	}
	req.Path = eff
	if d.isLocalGitNode(t.Node) {
		res, err := d.gitScopedChangesLocalIn(ctx, req, pathPrefix)
		if err == nil && restricted && res != nil {
			res.Root = eff
		}
		return res, err
	}
	req.NodeId = t.Node
	if d.isDirectSSH(t.Node) {
		res, err := onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (*protocol.GitScopedChangesResult, error) {
			return sshdirect.GitScopedChangesIn(ctx, host, ctrl, home, req, pathPrefix)
		})
		if err == nil && restricted && res != nil {
			res.Root = eff
		}
		return res, err
	}
	if !d.peerSupportsRevision(t.Node, protocol.RevisionDiffScopes) {
		return &protocol.GitScopedChangesResult{
			DiffScope:      req.GetDiffScope(),
			DisabledReason: "The mako on this node is older and cannot do this. Update it there.",
		}, nil
	}
	return forward[*protocol.GitScopedChangesResult](ctx, d, protocol.TypeGitScopedChanges, req)
}

func (g daemonGitHost) Show(ctx context.Context, t plugin.GitTarget, hash string) (*protocol.GitCommitInfo, error) {
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	req := &protocol.GitShow{Root: t.Path, Hash: hash}
	if d.isLocalGitNode(t.Node) {
		return d.gitShowLocal(ctx, req)
	}
	req.NodeId = t.Node
	if d.isDirectSSH(t.Node) {
		return onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (*protocol.GitCommitInfo, error) {
			return sshdirect.GitShow(ctx, host, ctrl, home, req)
		})
	}
	return forward[*protocol.GitCommitInfo](ctx, d, protocol.TypeGitShow, req)
}

func (g daemonGitHost) Run(ctx context.Context, t plugin.GitTarget, r *protocol.GitRun, worktree bool) (string, error) {
	if r == nil {
		return "", errors.New("missing git run request")
	}
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return "", err
	}
	req := proto.CloneOf(r)
	req.Root = t.Path
	// Never trust a caller/plugin-supplied Worktree; resolve it daemon-side.
	req.Worktree = nil

	local := d.isLocalGitNode(t.Node)
	directSSH := !local && d.isDirectSSH(t.Node)
	var top string
	if local {
		if err := absolute(t.Path); err != nil {
			return "", err
		}
		folder := realPath(t.Path)
		top = gitWorkTreeTop(folder)
		if top != "" && top != folder {
			if g.Allowed(plugin.GitTarget{Node: t.Node, Path: top}) {
				req.Root = top
			} else if err := scopeGitRun(req, top, folder); err != nil {
				return "", err
			}
		}
	} else if directSSH {
		for _, p := range req.GetPaths() {
			norm := strings.ReplaceAll(p, `\`, "/")
			if norm == "" || strings.HasPrefix(norm, "/") || hasDotDotPath(norm) {
				return "", fmt.Errorf("path %q is outside the target folder", p)
			}
		}
		scope, err := onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (sshdirect.GitWorkTreeScope, error) {
			return sshdirect.ResolveGitWorkTree(ctx, host, ctrl, home, t.Path, req.GetPaths())
		})
		if err != nil {
			return "", err
		}
		top = scope.Top
		if scope.Folder != "" {
			req.Root = scope.Folder
		}
		if scope.Top != "" && scope.Folder != "" && !sameRemotePath(scope.Top, scope.Folder) {
			if g.Allowed(plugin.GitTarget{Node: t.Node, Path: scope.Top}) {
				req.Root = scope.Top
			} else if err := scopeRemoteGitRun(req, scope.Top, scope.Folder, scope.ResolvedPaths); err != nil {
				return "", err
			}
		}
	}
	if worktree {
		var wt *protocol.Worktree
		if local {
			wt = d.localWorktreeAt(t.Path)
			if wt == nil && top != "" {
				wt = d.localWorktreeAt(top)
			}
		} else {
			wt = d.remoteWorktreeAt(t.Node, t.Path)
			if wt == nil && top != "" {
				wt = d.remoteWorktreeAt(t.Node, top)
			}
		}
		if wt == nil {
			return "", errors.New("no session worktree at target folder")
		}
		req.Worktree = wt
	}

	if local {
		res, err := d.gitRunLocal(ctx, req)
		return res.GetOutput(), err
	}
	req.NodeId = t.Node
	if directSSH {
		res, err := onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (*protocol.GitResult, error) {
			return sshdirect.GitRun(ctx, host, ctrl, home, req)
		})
		return res.GetOutput(), err
	}
	// A peer of an older revision would take these for something else: a
	// stash of some paths for one of every change, a force push for a plain
	// one. It is told no instead.
	if needsGitForgeHostOps(req) && !d.peerSupportsRevision(t.Node, protocol.RevisionGitForgeHostOps) {
		return "", fmt.Errorf("the mako on this node is older and cannot do %s: update it there", req.GetOp())
	}
	res, err := forward[*protocol.GitResult](ctx, d, protocol.TypeGitRun, req)
	return res.GetOutput(), err
}

// needsGitForgeHostOps reports whether r asks for what a node of
// RevisionGitForgeHostOps first understands.
func needsGitForgeHostOps(r *protocol.GitRun) bool {
	switch r.GetOp() {
	case protocol.GitOpReset, protocol.GitOpResolveConflict:
		return true
	case protocol.GitOpStash:
		return len(r.GetPaths()) > 0
	case protocol.GitOpPush:
		return r.GetForce()
	}
	return false
}

func (g daemonGitHost) DraftText(ctx context.Context, t plugin.GitTarget, req plugin.GitDraftRequest) (*plugin.GitDraftResult, error) {
	d := g.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	base := strings.TrimSpace(req.Base)
	if kind != "commit" && kind != "pr" {
		return &plugin.GitDraftResult{Available: false, Error: fmt.Sprintf("unsupported draft kind %q", kind)}, nil
	}

	cfg, ok := d.activeTextModel()
	if !ok {
		return &plugin.GitDraftResult{
			Available: false,
			Error:     "Configure a lightweight text model in Settings ▸ API keys to generate drafts.",
		}, nil
	}
	if kind == "commit" && !cfg.Tasks.CommitMessageEnabled() {
		return &plugin.GitDraftResult{
			Available: false,
			Error:     "Commit message generation is disabled in Settings ▸ API keys.",
		}, nil
	}
	if kind == "pr" && !cfg.Tasks.PRDescriptionEnabled() {
		return &plugin.GitDraftResult{
			Available: false,
			Error:     "PR description generation is disabled in Settings ▸ API keys.",
		}, nil
	}
	if _, _, err := textgen.ResolveKeyContext(ctx, cfg, d.providerVault()); err != nil {
		return &plugin.GitDraftResult{
			Available: false,
			Error:     err.Error(),
		}, nil
	}

	local := d.isLocalGitNode(t.Node)
	directSSH := !local && d.isDirectSSH(t.Node)

	// When drafting a PR with no explicit base, prefer the session worktree's base if known.
	if kind == "pr" && base == "" {
		if local {
			if wt := d.localWorktreeAt(t.Path); wt != nil && wt.GetBase() != "" {
				base = wt.GetBase()
			}
		} else {
			if wt := d.remoteWorktreeAt(t.Node, t.Path); wt != nil && wt.GetBase() != "" {
				base = wt.GetBase()
			}
		}
	}

	opts := gitops.DraftOptions{
		Kind:  kind,
		Base:  base,
		Paths: slices.Clone(req.Paths),
		Amend: req.Amend,
	}

	// 1. Gather hardened diff/log context from the target node, enforcing
	// subfolder authorization when the plugin only has access to a subdirectory
	// rather than the enclosing git worktree root.
	var draftRes gitops.DraftContextResult
	var err error
	switch {
	case local:
		if err := absolute(t.Path); err != nil {
			return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: err.Error()}, nil
		}
		folder := realPath(t.Path)
		top := gitWorkTreeTop(folder)
		if top != "" && top != folder && !g.Allowed(plugin.GitTarget{Node: t.Node, Path: top}) {
			rel, rerr := filepath.Rel(top, folder)
			if rerr != nil || !filepath.IsLocal(rel) || rel == "." || hasDotDotPath(rel) {
				return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: "target folder is outside the authorized repository scope"}, nil
			}
			opts.ScopeSubdir = filepath.ToSlash(rel)
			for _, p := range opts.Paths {
				name := filepath.FromSlash(p)
				if name == "" || !filepath.IsLocal(name) || hasDotDotPath(name) {
					return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
				}
				full := filepath.Join(top, name)
				subRel, serr := filepath.Rel(folder, full)
				if serr != nil || !filepath.IsLocal(subRel) || subRel == "." || !pathscope.Within(realPath(full), folder) {
					return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
				}
			}
		}
		draftRes, err = gitops.CollectDraftContextWithOptions(ctx, folder, opts)
	case directSSH:
		for _, p := range opts.Paths {
			norm := strings.ReplaceAll(p, `\`, "/")
			if norm == "" || strings.HasPrefix(norm, "/") || hasDotDotPath(norm) {
				return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
			}
		}
		scope, serr := onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (sshdirect.GitWorkTreeScope, error) {
			return sshdirect.ResolveGitWorkTree(ctx, host, ctrl, home, t.Path, opts.Paths)
		})
		if serr != nil {
			return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: serr.Error()}, nil
		}
		root := t.Path
		if scope.Folder != "" {
			root = scope.Folder
		}
		if scope.Top != "" && scope.Folder != "" && !sameRemotePath(scope.Top, scope.Folder) && !g.Allowed(plugin.GitTarget{Node: t.Node, Path: scope.Top}) {
			cleanTop := cleanRemotePath(scope.Top)
			cleanFolder := cleanRemotePath(scope.Folder)
			if !remotePathWithin(cleanFolder, cleanTop) {
				return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: "target folder is outside the authorized repository scope"}, nil
			}
			opts.ScopeSubdir = strings.TrimPrefix(cleanFolder, cleanTop+"/")
			folderPrefix := cleanFolder + "/"
			for i, p := range opts.Paths {
				norm := strings.ReplaceAll(p, `\`, "/")
				full := cleanRemotePath(cleanTop + "/" + norm)
				if full == cleanFolder || !strings.HasPrefix(full, folderPrefix) || !remotePathWithin(full, cleanFolder) {
					return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
				}
				if i < len(scope.ResolvedPaths) && scope.ResolvedPaths[i] != "" {
					phys := cleanRemotePath(scope.ResolvedPaths[i])
					if phys == cleanFolder || !strings.HasPrefix(phys, folderPrefix) || !remotePathWithin(phys, cleanFolder) {
						return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
					}
				}
			}
		}
		draftRes, err = onDirectSSH(ctx, d, t.Node, func(host config.SSHHost, ctrl, home string) (gitops.DraftContextResult, error) {
			return sshdirect.GitDraftContext(ctx, host, ctrl, home, root, opts)
		})
	default:
		for _, p := range opts.Paths {
			norm := strings.ReplaceAll(p, `\`, "/")
			if norm == "" || strings.HasPrefix(norm, "/") || hasDotDotPath(norm) {
				return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
			}
		}
		st, serr := g.status(ctx, t, "", false)
		if serr != nil {
			return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: serr.Error()}, nil
		}
		if st.GetRoot() != "" && !sameRemotePath(st.GetRoot(), t.Path) && !g.Allowed(plugin.GitTarget{Node: t.Node, Path: st.GetRoot()}) {
			cleanTop := cleanRemotePath(st.GetRoot())
			cleanFolder := cleanRemotePath(t.Path)
			if !remotePathWithin(cleanFolder, cleanTop) {
				return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: "target folder is outside the authorized repository scope"}, nil
			}
			opts.ScopeSubdir = strings.TrimPrefix(cleanFolder, cleanTop+"/")
			folderPrefix := cleanFolder + "/"
			for _, p := range opts.Paths {
				norm := strings.ReplaceAll(p, `\`, "/")
				full := cleanRemotePath(cleanTop + "/" + norm)
				if full == cleanFolder || !strings.HasPrefix(full, folderPrefix) || !remotePathWithin(full, cleanFolder) {
					return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: fmt.Sprintf("path %q is outside the target folder", p)}, nil
				}
			}
		}
		encodedOpts, merr := json.Marshal(opts)
		if merr != nil {
			return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: merr.Error()}, nil
		}
		res, ferr := forward[*protocol.GitResult](ctx, d, protocol.TypeGitRun, &protocol.GitRun{
			NodeId:  t.Node,
			Root:    t.Path,
			Op:      protocol.GitOpDraftContext,
			Message: string(encodedOpts),
			Branch:  opts.Base,
			Paths:   opts.Paths,
			Amend:   opts.Amend,
		})
		err = ferr
		if err == nil {
			raw := res.GetOutput()
			if strings.HasPrefix(strings.TrimSpace(raw), "{") {
				if uerr := json.Unmarshal([]byte(raw), &draftRes); uerr != nil {
					draftRes.Context = raw
				}
			} else {
				draftRes.Context = raw
			}
		}
	}
	if err != nil {
		return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: err.Error()}, nil
	}

	// 2. Run text generation strictly on this local daemon using local keys.
	genCtx, cancel := context.WithTimeout(ctx, textgen.TimeoutDraft)
	defer cancel()
	var title, body string
	if kind == "commit" {
		title, body, err = d.textGenClient().GenerateCommitMessage(genCtx, cfg, draftRes.Context)
	} else {
		title, body, err = d.textGenClient().GeneratePRDescription(genCtx, cfg, draftRes.Context)
	}
	if err != nil {
		return &plugin.GitDraftResult{Available: true, Model: cfg.Model, Error: err.Error()}, nil
	}
	return &plugin.GitDraftResult{
		Title:        title,
		Body:         body,
		Model:        cfg.Model,
		Available:    true,
		ResolvedBase: draftRes.ResolvedBase,
	}, nil
}

// Status names files from top. Only file-scoped operations and a message-only
// amend can run when the plugin has access to just the enclosing subfolder.
func scopeGitRun(req *protocol.GitRun, top, folder string) error {
	switch req.GetOp() {
	case protocol.GitOpCommit:
		if len(req.GetPaths()) == 0 && !req.GetAmend() {
			return errors.New("committing all changes requires access to the worktree root")
		}
	case protocol.GitOpStash:
		if len(req.GetPaths()) == 0 {
			return errors.New("stashing all changes requires access to the worktree root")
		}
	case protocol.GitOpResolveConflict:
		if len(req.GetPaths()) == 0 {
			return errors.New("resolve_conflict requires at least one path")
		}
	case protocol.GitOpDiscardFiles, protocol.GitOpIgnore:
	default:
		return fmt.Errorf("%s requires access to the worktree root", req.GetOp())
	}
	for i, p := range req.GetPaths() {
		name := filepath.FromSlash(p)
		if !filepath.IsLocal(name) || hasDotDotPath(name) {
			return fmt.Errorf("path %q is outside the target folder", p)
		}
		full := filepath.Join(top, name)
		rel, err := filepath.Rel(folder, full)
		if err != nil || !filepath.IsLocal(rel) || rel == "." || !pathscope.Within(realPath(full), folder) {
			return fmt.Errorf("path %q is outside the target folder", p)
		}
		req.Paths[i] = filepath.ToSlash(rel)
	}
	req.Root = folder
	return nil
}

func scopeRemoteGitRun(req *protocol.GitRun, top, folder string, resolvedPaths []string) error {
	switch req.GetOp() {
	case protocol.GitOpCommit:
		if len(req.GetPaths()) == 0 && !req.GetAmend() {
			return errors.New("committing all changes requires access to the worktree root")
		}
	case protocol.GitOpStash:
		if len(req.GetPaths()) == 0 {
			return errors.New("stashing all changes requires access to the worktree root")
		}
	case protocol.GitOpResolveConflict:
		if len(req.GetPaths()) == 0 {
			return errors.New("resolve_conflict requires at least one path")
		}
	case protocol.GitOpDiscardFiles, protocol.GitOpIgnore:
	default:
		return fmt.Errorf("%s requires access to the worktree root", req.GetOp())
	}
	cleanTop := cleanRemotePath(top)
	cleanFolder := cleanRemotePath(folder)
	prefix := cleanFolder + "/"
	for i, p := range req.GetPaths() {
		norm := strings.ReplaceAll(p, `\`, "/")
		if norm == "" || strings.HasPrefix(norm, "/") || hasDotDotPath(norm) {
			return fmt.Errorf("path %q is outside the target folder", p)
		}
		full := cleanRemotePath(cleanTop + "/" + norm)
		if full == cleanFolder || !strings.HasPrefix(full, prefix) || !remotePathWithin(full, cleanFolder) {
			return fmt.Errorf("path %q is outside the target folder", p)
		}
		if i < len(resolvedPaths) && resolvedPaths[i] != "" {
			phys := cleanRemotePath(resolvedPaths[i])
			if phys == cleanFolder || !strings.HasPrefix(phys, prefix) || !remotePathWithin(phys, cleanFolder) {
				return fmt.Errorf("path %q is outside the target folder", p)
			}
		}
		req.Paths[i] = strings.TrimPrefix(full, prefix)
	}
	req.Root = folder
	return nil
}

// WatchesWorkTree says the daemon's watches see the work tree's files, as
// they see its refs: what a plugin read of a repository it watches may be
// given again until they say it changed.
func (g daemonGitHost) WatchesWorkTree() bool { return true }

func (g daemonGitHost) Watch(ctx context.Context, t plugin.GitTarget, changed func()) error {
	if err := g.d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return err
	}
	if g.d.isLocalGitNode(t.Node) {
		return g.watchLocal(ctx, t, changed)
	}
	return g.watchRemote(ctx, t, changed)
}

func (g daemonGitHost) watchLocal(ctx context.Context, t plugin.GitTarget, changed func()) error {
	d := g.d
	if err := absolute(t.Path); err != nil {
		return err
	}
	wctx, cancel := context.WithCancel(ctx)

	dir := filepath.Clean(fsutil.ExpandHome(t.Path))
	names := newWatchNames(&protocol.WatchFiles{Trees: []string{dir}})

	w := d.watcher()
	files := w.NewPathWatcher(d.fswatchLog)
	trees := w.NewTreeWatcher(treeSettle)
	files.Set(localGitWatchPaths(dir, names))
	trees.Set(names.trees)

	changedFiles := make(chan []string)
	changedTrees := make(chan []string)
	filesDone := make(chan struct{})
	treesEnded := make(chan error, 1)
	treesRunning := false

	go func() {
		defer close(filesDone)
		files.Run(wctx, changedFiles)
	}()
	if len(names.trees) > 0 {
		treesRunning = true
		go func() { treesEnded <- trees.Run(wctx, changedTrees) }()
	}

	feed, stopChanges := d.changes.watch()
	defer stopChanges()

	defer func() {
		cancel()
		for filesDone != nil || treesRunning {
			select {
			case <-changedFiles:
			case <-changedTrees:
			case <-filesDone:
				filesDone = nil
			case <-treesEnded:
				treesRunning = false
			}
		}
		_ = trees.Close()
	}()

	notify := func() {
		d.snapCache.invalidate(dir)
		if changed != nil {
			changed()
		}
	}

	treeTop := ""
	if len(names.trees) > 0 {
		treeTop = names.trees[0]
	}
	lastRepoStamp := d.repoStampFor(t.Node, dir, treeTop)
	lastStamp := gitops.Stamp(dir)

	var fallback *time.Ticker
	var fallbackC <-chan time.Time
	startFallback := func() {
		if fallback != nil {
			return
		}
		interval := gitWatchFallbackInterval
		if interval <= 0 {
			interval = 5 * time.Second
		}
		fallback = time.NewTicker(interval)
		fallbackC = fallback.C
	}
	defer func() {
		if fallback != nil {
			fallback.Stop()
		}
	}()
	if !treesRunning {
		startFallback()
	}

	for {
		select {
		case <-wctx.Done():
			return nil
		case batch := <-changedFiles:
			if len(batch) > 0 {
				// Refresh watched ref path if HEAD moved to a different branch.
				for _, p := range batch {
					if filepath.Base(p) == "HEAD" {
						files.Set(localGitWatchPaths(dir, names))
						break
					}
				}
				lastStamp = gitops.Stamp(dir)
				notify()
			}
		case batch := <-changedTrees:
			if len(batch) > 0 {
				lastStamp = gitops.Stamp(dir)
				notify()
			}
		case err := <-treesEnded:
			treesRunning = false
			if err != nil && wctx.Err() == nil {
				d.log.Info("plugin git watch: falling back to stamp poll", "path", dir, "err", err)
				startFallback()
			}
		case c := <-feed:
			if !c.GetSessions() {
				continue
			}
			if cur := d.repoStampFor(t.Node, dir, treeTop); cur != lastRepoStamp {
				lastRepoStamp = cur
				lastStamp = gitops.Stamp(dir)
				notify()
			}
		case <-fallbackC:
			if cur := gitops.Stamp(dir); cur != lastStamp {
				lastStamp = cur
				notify()
			}
		}
	}
}

func (g daemonGitHost) watchRemote(ctx context.Context, t plugin.GitTarget, changed func()) error {
	d := g.d
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	feed, stopChanges := d.changes.watch()
	defer stopChanges()

	notify := func() {
		if changed != nil {
			changed()
		}
	}

	lastRepoStamp := d.repoStampFor(t.Node, t.Path, "")

	var fallback *time.Ticker
	var fallbackC <-chan time.Time
	startFallback := func() {
		if fallback != nil {
			return
		}
		interval := gitWatchFallbackInterval
		if interval <= 0 {
			interval = 5 * time.Second
		}
		fallback = time.NewTicker(interval)
		fallbackC = fallback.C
	}
	defer func() {
		if fallback != nil {
			fallback.Stop()
		}
	}()

	remoteCh := make(chan *protocol.FilesChanged, 8)
	var remoteDone chan struct{}

	// A host reached over plain SSH has no daemon to watch its files: it
	// is polled.
	if d.isDirectSSH(t.Node) {
		startFallback()
	} else if ack, stream, err := open[*protocol.FilesChanged](wctx, d, protocol.TypeWatchFiles, &protocol.WatchFiles{
		NodeId: t.Node,
		Trees:  []string{t.Path},
	}); err != nil {
		if wctx.Err() != nil {
			return nil
		}
		d.log.Info("plugin git watch: remote watch unavailable, falling back to poll", "node", t.Node, "path", t.Path, "err", err)
		startFallback()
	} else {
		if len(ack.GetTrees()) > 0 || len(ack.GetPaths()) > 0 {
			notify()
		}
		if len(ack.GetUnwatched()) > 0 {
			startFallback()
		}
		remoteDone = make(chan struct{})
		// Closing stream unblocks stream.Recv() when wctx ends.
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			<-wctx.Done()
			_ = stream.Close()
		}()
		go func() {
			defer close(remoteDone)
			defer stream.Close()
			for {
				env, err := stream.Recv()
				if err != nil {
					return
				}
				fc, err := protocol.Body[*protocol.FilesChanged](env)
				if err != nil {
					continue
				}
				select {
				case remoteCh <- fc:
				case <-wctx.Done():
					return
				}
			}
		}()
		defer func() {
			cancel()
			_ = stream.Close()
			<-remoteDone
			<-closeDone
		}()
	}

	for {
		select {
		case <-wctx.Done():
			return nil
		case fc := <-remoteCh:
			if len(fc.GetUnwatched()) > 0 {
				startFallback()
			}
			if len(fc.GetTrees()) > 0 || len(fc.GetPaths()) > 0 {
				notify()
			}
		case <-remoteDone:
			remoteDone = nil
			if wctx.Err() == nil {
				startFallback()
			}
		case c := <-feed:
			if !c.GetSessions() {
				continue
			}
			if cur := d.repoStampFor(t.Node, t.Path, ""); cur != lastRepoStamp {
				lastRepoStamp = cur
				notify()
			}
		case <-fallbackC:
			notify()
		}
	}
}

// localGitWatchPaths builds the path-watcher set for a local repository:
// index and HEAD (from newWatchNames), plus the common git dir's packed-refs,
// refs, refs/heads, and the currently checked-out branch ref file if HEAD is
// symbolic.
func localGitWatchPaths(dir string, names watchNames) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for p := range maps.Keys(names.gitFiles) {
		add(p)
	}
	if gitDir := gitops.GitDir(dir); gitDir != "" {
		common := gitCommonDir(gitDir)
		add(filepath.Join(common, "packed-refs"))
		add(filepath.Join(common, "refs"))
		add(filepath.Join(common, "refs", "heads"))
		add(filepath.Join(common, "refs", "stash"))
		if b, err := os.ReadFile(filepath.Join(gitDir, "HEAD")); err == nil {
			if ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: "); ok && ref != "" {
				add(filepath.Join(common, filepath.FromSlash(ref)))
			}
		}
	}
	return out
}

// gitCommonDir resolves a linked worktree's shared git directory via commondir,
// falling back to gitDir itself.
func gitCommonDir(gitDir string) string {
	b, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	common := strings.TrimSpace(string(b))
	if common == "" {
		return gitDir
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitDir, common)
	}
	return filepath.Clean(common)
}

// gitWorkTreeTop walks up from dir to find the enclosing git worktree root.
func gitWorkTreeTop(dir string) string {
	cur := filepath.Clean(dir)
	for cur != "" {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		up := filepath.Dir(cur)
		if up == cur {
			return ""
		}
		cur = up
	}
	return ""
}

// repoStampFor reproduces the native Git panel's repoStamp: it collects the
// sorted "sessionID=gitStamp" entries for sessions on node that share the same
// repository as folder (including linked worktrees).
func (d *Daemon) repoStampFor(node, folder, top string) string {
	local := d.isLocalGitNode(node)
	nodeID := d.canonicalGitNode(node)

	var sessions []*protocol.SessionInfo
	if local {
		sessions = d.listSessionsForCaller(true)
	} else {
		sessions = d.remoteNodeSessions(nodeID)
	}

	repos := map[string]bool{}
	if local {
		if r := gitops.Repo(folder); r != "" {
			repos[cleanPath(r)] = true
		}
	}
	for _, s := range sessions {
		if s.GetNodeId() != nodeID || s.GetRepo() == "" {
			continue
		}
		p := s.GetProject()
		if p == "" {
			continue
		}
		var match bool
		if local {
			match = localPathWithin(p, folder) ||
				(top != "" && localPathWithin(p, top)) ||
				localPathWithin(folder, p)
		} else {
			match = remotePathWithin(p, folder) ||
				(top != "" && remotePathWithin(p, top)) ||
				remotePathWithin(folder, p)
		}
		if match {
			repoKey := s.GetRepo()
			if local {
				repoKey = cleanPath(repoKey)
			} else {
				repoKey = cleanRemotePath(repoKey)
			}
			repos[repoKey] = true
		}
	}
	if len(repos) == 0 {
		return ""
	}
	var stamps []string
	for _, s := range sessions {
		if s.GetNodeId() != nodeID || s.GetGitStamp() == "" || s.GetRepo() == "" {
			continue
		}
		repoKey := s.GetRepo()
		if local {
			repoKey = cleanPath(repoKey)
		} else {
			repoKey = cleanRemotePath(repoKey)
		}
		if repos[repoKey] {
			stamps = append(stamps, s.GetId()+"="+s.GetGitStamp())
		}
	}
	slices.Sort(stamps)
	return strings.Join(stamps, ",")
}

// BranchStatus reads the pull request and newest commit CI runs for branch (or
// the currently checked-out branch) on the repository's forge, locally or
// forwarded to a peer.
func (f daemonForgeHost) BranchStatus(ctx context.Context, t plugin.GitTarget, branch string) (*plugin.ForgeBranch, error) {
	d := f.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	local := d.isLocalGitNode(t.Node)

	if local {
		res, err := d.forgeBranchStatusLocal(ctx, &protocol.ForgeBranchStatus{
			Root:    t.Path,
			Branch:  branch,
			MaxPrs:  maxBranchPRs,
			MaxRuns: 20,
		})
		if err != nil {
			return nil, err
		}
		out := buildForgeBranch(res.GetPrs(), res.GetRuns(), true, t.Path)
		if out.URL == "" {
			out.URL = res.GetUrl()
		}
		return out, nil
	}

	if d.peerSupportsRevision(t.Node, protocol.RevisionGitSnapshot) {
		res, err := forward[*protocol.ForgeBranchStatusResult](ctx, d, protocol.TypeForgeBranchStatus, &protocol.ForgeBranchStatus{
			NodeId:  t.Node,
			Root:    t.Path,
			Branch:  branch,
			MaxPrs:  maxBranchPRs,
			MaxRuns: 20,
		})
		if err != nil {
			return nil, err
		}
		out := buildForgeBranch(res.GetPrs(), res.GetRuns(), false, t.Path)
		if out.URL == "" {
			out.URL = res.GetUrl()
		}
		return out, nil
	}

	// Legacy peer (< RevisionGitSnapshot): fall back to two parallel ForgeList RPCs.
	useCurrent := branch == ""
	prReq := &protocol.ForgeList{
		NodeId:  t.Node,
		Root:    t.Path,
		Kind:    protocol.ForgePR,
		Current: useCurrent,
		AllPrs:  true,
		Max:     maxBranchPRs,
	}
	runsReq := &protocol.ForgeList{
		NodeId:  t.Node,
		Root:    t.Path,
		Kind:    protocol.ForgeRuns,
		Current: useCurrent,
		Max:     20,
	}
	if !useCurrent {
		prReq.Branch = branch
		prReq.State = "all"
		runsReq.Branch = branch
	}
	var (
		prRes, runsRes *protocol.ForgeItems
		prErr, runsErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		prRes, prErr = forward[*protocol.ForgeItems](ctx, d, protocol.TypeForgeList, prReq)
	}()
	runsRes, runsErr = forward[*protocol.ForgeItems](ctx, d, protocol.TypeForgeList, runsReq)
	<-done

	if err := cmp.Or(prErr, runsErr); err != nil {
		return nil, err
	}

	return buildForgeBranch(prRes, runsRes, false, t.Path), nil
}

func buildForgeBranch(prRes, runsRes *protocol.ForgeItems, local bool, repoPath string) *plugin.ForgeBranch {
	out := &plugin.ForgeBranch{
		Forge: cmp.Or(runsRes.GetForge(), prRes.GetForge()),
	}
	for _, res := range []*protocol.ForgeItems{prRes, runsRes} {
		for _, it := range res.GetItems() {
			if out.URL == "" {
				out.URL = forgeRepoURL(it.GetUrl())
			}
		}
	}
	// A branch with neither a pull request nor a run still has its
	// repository's address: its remote's, when the forge was found for it.
	if out.URL == "" && out.Forge != "" && local {
		if host, path := gitops.RepoPath(gitops.FetchURL(repoPath)); host != "" && path != "" {
			out.URL = "https://" + host + "/" + path
		}
	}
	if items := prRes.GetItems(); len(items) > 0 {
		pr := items[0]
		out.HasPR = true
		out.PRNumber = int32(pr.GetNumber())
		out.PRTitle = pr.GetTitle()
		out.PRState = pr.GetState()
		out.PRChecks = pr.GetChecks()
		out.PRAuthor = pr.GetAuthor()
		out.PRFork = pr.GetFork()
		out.PRAssociation = pr.GetAssociation()
		limit := min(len(items), maxBranchPRs)
		if !prRes.GetBranchMatched() {
			// A legacy peer that ignores all_prs returns an ordinary list on
			// an explicit-branch query; expose only its single primary entry
			// instead of treating unverified list items as branch PRs.
			limit = 1
		}
		for _, it := range items[:limit] {
			out.PRs = append(out.PRs, plugin.ForgeBranchPR{
				Number: int32(it.GetNumber()), Title: it.GetTitle(), State: it.GetState(), Checks: it.GetChecks(),
				Draft: it.GetDraft(), Base: it.GetBase(), Head: it.GetHead(), Author: it.GetAuthor(),
				Fork: it.GetFork(), HeadOwner: it.GetHeadOwner(), URL: it.GetUrl(), Review: it.GetReview(),
				Association: it.GetAssociation(),
			})
		}
	}
	if runs := runsRes.GetItems(); len(runs) > 0 {
		sha := runs[0].GetHeadOid()
		var latest []*protocol.ForgeItem
		for _, run := range runs {
			if run.GetHeadOid() == sha {
				latest = append(latest, run)
			}
		}
		if len(latest) > 0 {
			first := latest[0]
			for _, run := range latest {
				if run.GetState() != "completed" || protocol.Failed(run.GetChecks()) {
					first = run
					break
				}
			}
			out.Runs = int32(len(latest))
			out.RunsState = forgeRunsState(latest)
			out.RunID = first.GetNumber()
			out.RunHead = first.GetHeadOid()
		}
	}
	return out
}

// maxBranchPRs is how many pull requests of a branch BranchStatus lists.
const maxBranchPRs = 10

// forgeRepoURL is the repository's address a pull request's or run's
// address is under, "" when it is neither's.
func forgeRepoURL(itemURL string) string {
	for _, sep := range []string{"/pull/", "/pulls/", "/actions/runs/", "/issues/"} {
		if i := strings.Index(itemURL, sep); i > 0 {
			return itemURL[:i]
		}
	}
	return ""
}

func forgeRunsState(runs []*protocol.ForgeItem) string {
	if len(runs) == 0 {
		return ""
	}
	out := "success"
	for _, r := range runs {
		switch {
		case r.GetState() != "completed":
			return "pending"
		case protocol.Failed(r.GetChecks()):
			out = "failure"
		}
	}
	return out
}

// PullRequestDetail reads a pull request's checks, reviews, and inline diff
// comments from its forge, locally or forwarded to a peer.
func (f daemonForgeHost) PullRequestDetail(ctx context.Context, t plugin.GitTarget, number int32) (*plugin.ForgePRDetail, error) {
	d := f.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	req := &protocol.ForgeView{
		Root:    t.Path,
		Kind:    protocol.ForgePR,
		Number:  int64(number),
		NoFiles: true,
	}
	var (
		det *protocol.ForgeDetail
		err error
	)
	if d.isLocalGitNode(t.Node) {
		det, err = d.forgeViewLocal(ctx, req)
	} else {
		req.NodeId = t.Node
		det, err = forward[*protocol.ForgeDetail](ctx, d, protocol.TypeForgeView, req)
	}
	if err != nil {
		return nil, err
	}
	if det == nil || det.GetNone() || det.GetItem() == nil {
		return &plugin.ForgePRDetail{Forge: det.GetForge()}, nil
	}
	it := det.GetItem()
	out := &plugin.ForgePRDetail{
		Forge:       det.GetForge(),
		Number:      int32(it.GetNumber()),
		Title:       it.GetTitle(),
		State:       it.GetState(),
		URL:         it.GetUrl(),
		Head:        it.GetHead(),
		Base:        it.GetBase(),
		HeadOID:     it.GetHeadOid(),
		Checks:      it.GetChecks(),
		Body:        det.GetBody(),
		Viewer:      det.GetViewer(),
		Author:      it.GetAuthor(),
		Fork:        it.GetFork(),
		Association: it.GetAssociation(),
	}
	for _, c := range det.GetChecks() {
		out.CheckItems = append(out.CheckItems, plugin.ForgeCheck{
			Name:       c.GetName(),
			Workflow:   c.GetWorkflow(),
			Status:     c.GetStatus(),
			Conclusion: c.GetConclusion(),
			URL:        c.GetUrl(),
		})
	}
	for _, c := range det.GetComments() {
		when := ""
		if ts := protocol.TimeOf(c.GetTime()); !ts.IsZero() {
			when = ts.UTC().Format(time.RFC3339)
		}
		out.Comments = append(out.Comments, plugin.ForgeComment{
			Author:      c.GetAuthor(),
			Body:        c.GetBody(),
			Time:        when,
			Review:      c.GetReview(),
			Path:        c.GetPath(),
			Line:        int32(c.GetLine()),
			Association: c.GetAssociation(),
			Bot:         c.GetBot(),
		})
	}
	return out, nil
}

// FailedLogs reads the trailing lines of a failed CI run's failed step logs
// along with run metadata when available.
func (f daemonForgeHost) FailedLogs(ctx context.Context, t plugin.GitTarget, runID int64, maxLines int32) (*plugin.ForgeFailedLogs, error) {
	d := f.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	local := d.isLocalGitNode(t.Node)
	runReq := &protocol.ForgeRun{
		Root:   t.Path,
		Op:     protocol.ForgeOpFailedLogs,
		Number: runID,
	}
	viewReq := &protocol.ForgeView{
		Root:   t.Path,
		Kind:   protocol.ForgeRuns,
		Number: runID,
	}

	var (
		res    *protocol.GitResult
		runErr error
		det    *protocol.ForgeDetail
	)
	viewCtx, cancelView := context.WithCancel(ctx)
	defer cancelView()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if local {
			det, _ = d.forgeViewLocal(viewCtx, viewReq)
		} else {
			viewReq.NodeId = t.Node
			det, _ = forward[*protocol.ForgeDetail](viewCtx, d, protocol.TypeForgeView, viewReq)
		}
	}()
	if local {
		res, runErr = d.forgeRunLocal(ctx, runReq)
	} else {
		runReq.NodeId = t.Node
		res, runErr = forward[*protocol.GitResult](ctx, d, protocol.TypeForgeRun, runReq)
	}
	if runErr != nil {
		cancelView()
		<-done
		return nil, runErr
	}
	<-done
	raw := strings.TrimSpace(res.GetOutput())
	limit := int(maxLines)
	if limit <= 0 {
		limit = 250
	}
	if limit > 400 {
		limit = 400
	}
	truncated := false
	if raw != "" {
		lines := strings.Split(raw, "\n")
		if len(lines) > limit {
			lines = lines[len(lines)-limit:]
			truncated = true
		}
		raw = strings.Join(lines, "\n")
	}
	out := &plugin.ForgeFailedLogs{
		Logs:      raw,
		Truncated: truncated,
	}
	if it := det.GetItem(); it != nil {
		out.Workflow = it.GetWorkflow()
		out.Head = it.GetHead()
		out.URL = it.GetUrl()
	}
	return out, nil
}

var _ plugin.ForgeActions = daemonForgeHost{}

// List lists the pull requests, issues or runs of the forge of the work
// tree at t, locally or forwarded to its node.
func (f daemonForgeHost) List(ctx context.Context, t plugin.GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	d := f.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	r := proto.CloneOf(req)
	r.Root = t.Path
	if d.isLocalGitNode(t.Node) {
		r.NodeId = ""
		return d.forgeListLocal(ctx, r)
	}
	r.NodeId = t.Node
	return forward[*protocol.ForgeItems](ctx, d, protocol.TypeForgeList, r)
}

// View reads one pull request, issue or run of the forge of the work tree
// at t in full, locally or forwarded to its node.
func (f daemonForgeHost) View(ctx context.Context, t plugin.GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	d := f.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	r := proto.CloneOf(req)
	r.Root = t.Path
	if d.isLocalGitNode(t.Node) {
		r.NodeId = ""
		return d.forgeViewLocal(ctx, r)
	}
	r.NodeId = t.Node
	return forward[*protocol.ForgeDetail](ctx, d, protocol.TypeForgeView, r)
}

var _ plugin.ForgeDiffer = daemonForgeHost{}

// Diff reads pull request number's diff, cut at most bytes where it is
// served, locally or on the work tree's node.
func (f daemonForgeHost) Diff(ctx context.Context, t plugin.GitTarget, number int64, most int) (string, bool, error) {
	res, err := f.run(ctx, t, &protocol.ForgeRun{Op: protocol.ForgeOpDiff, Number: number, Max: int64(most)})
	return res.GetOutput(), res.GetTruncated(), err
}

// Run acts on the forge of the work tree at t, locally or forwarded to its
// node, and answers with what the forge said.
func (f daemonForgeHost) Run(ctx context.Context, t plugin.GitTarget, req *protocol.ForgeRun) (string, error) {
	res, err := f.run(ctx, t, req)
	return res.GetOutput(), err
}

func (f daemonForgeHost) run(ctx context.Context, t plugin.GitTarget, req *protocol.ForgeRun) (*protocol.GitResult, error) {
	d := f.d
	if err := d.denyPeerSSHTarget(ctx, t.Node, ""); err != nil {
		return nil, err
	}
	r := proto.CloneOf(req)
	r.Root = t.Path
	var (
		res *protocol.GitResult
		err error
	)
	if d.isLocalGitNode(t.Node) {
		r.NodeId = ""
		res, err = d.forgeRunLocal(ctx, r)
	} else {
		r.NodeId = t.Node
		res, err = forward[*protocol.GitResult](ctx, d, protocol.TypeForgeRun, r)
	}
	return res, err
}
