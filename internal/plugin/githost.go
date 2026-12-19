package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// ErrGitUnavailable is returned when the Manager has no GitHost configured.
var ErrGitUnavailable = hostErrorf(ErrUnavailable, "git unavailable")

// ErrForgeUnavailable is returned when the Manager has no ForgeHost configured.
var ErrForgeUnavailable = hostErrorf(ErrUnavailable, "forge unavailable")

// View describes how a front-end viewer presents a block instance (revision 46;
// extended with custom tab instance and params in revision 49).
type View struct {
	Standalone bool   `json:"standalone"`
	Instance   string `json:"-"`
	Params     string `json:"-"`
}

// GitTarget identifies a git work tree on a node (empty node or "local" means
// the local daemon's node).
type GitTarget struct {
	Node string
	Path string
}

// GitHost is the daemon's side of the git:read and git:write Host API groups.
type GitHost interface {
	// Allowed reports whether t lies within a project location on t.Node, or a
	// session folder or worktree known on t.Node.
	Allowed(t GitTarget) bool
	// Status reads working tree changes for t, optionally relative to base,
	// filling GitChanges.Worktree when a session worktree sits at t.
	Status(ctx context.Context, t GitTarget, base string) (*protocol.GitChanges, error)
	// Log reads up to max commits for t, skipping commits when the repository
	// fingerprint matches known.
	Log(ctx context.Context, t GitTarget, max int, known string) (*protocol.GitHistory, error)
	// Show reads the metadata and changed files of commit hash in t.
	Show(ctx context.Context, t GitTarget, hash string) (*protocol.GitCommitInfo, error)
	// Run carries out r on t. When worktree is true, the host looks up the
	// session worktree at t itself rather than trusting a caller-supplied one.
	Run(ctx context.Context, t GitTarget, r *protocol.GitRun, worktree bool) (string, error)
	// Watch invokes changed whenever the repository at t changes, until ctx
	// ends.
	Watch(ctx context.Context, t GitTarget, changed func()) error
}

// ForgeBranch is the pull request and CI status summary of a branch on its
// forge, backing ForgeService.BranchStatus. The PR fields are of the pull
// request picked for the branch; PRs are every pull request of the branch,
// that one first.
type ForgeBranch struct {
	Forge         string
	HasPR         bool
	PRNumber      int32
	PRTitle       string
	PRState       string
	PRChecks      string
	PRAuthor      string
	PRFork        bool
	PRAssociation string
	PRs           []ForgeBranchPR
	Runs          int32
	RunsState     string
	// RunID is the run's ID, past 32 bits on GitHub.
	RunID   int64
	RunHead string
	// URL is the repository's address on its forge, "" when unknown.
	URL string
}

// ForgeBranchPR is one pull request of a branch, as ForgeBranch lists it.
type ForgeBranchPR struct {
	Number      int32
	Title       string
	State       string // OPEN, CLOSED or MERGED
	Checks      string // success, failure, pending or ""
	Draft       bool
	Base        string
	Head        string
	Author      string
	Fork        bool
	HeadOwner   string
	URL         string
	Review      string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED or ""
	Association string // OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, NONE or ""
}

// ForgeCheck is one CI check run or commit status on a pull request.
type ForgeCheck struct {
	Name       string
	Workflow   string
	Status     string
	Conclusion string
	URL        string
}

// ForgeComment is one comment, review, or inline diff comment on a pull request.
type ForgeComment struct {
	Author string
	Body   string
	Time   string
	Review string
	Path   string
	Line   int32
	// Association is the author's tie to the repository (OWNER, MEMBER,
	// COLLABORATOR, CONTRIBUTOR, NONE...), "" when the forge does not tell.
	Association string
	Bot         bool
}

// ForgePRDetail holds a pull request's metadata, checks, and review comments,
// backing ForgeService.PullRequestDetail.
type ForgePRDetail struct {
	Forge      string
	Number     int32
	Title      string
	State      string
	URL        string
	Head       string
	Base       string
	HeadOID    string
	Checks     string
	Body       string
	CheckItems []ForgeCheck
	Comments   []ForgeComment
	// Viewer is the forge account the node reads as, "" when unknown.
	Viewer string
	// Author, Fork, and Association describe who opened the pull request.
	Author      string
	Fork        bool
	Association string
}

// ForgeFailedLogs holds a failed CI run's trailing error logs, backing
// ForgeService.FailedLogs.
type ForgeFailedLogs struct {
	Logs      string
	Truncated bool
	Workflow  string
	Head      string
	URL       string
}

// ForgeHost is the daemon's side of the forge:read Host API group.
type ForgeHost interface {
	BranchStatus(ctx context.Context, t GitTarget, branch string) (*ForgeBranch, error)
	PullRequestDetail(ctx context.Context, t GitTarget, number int32) (*ForgePRDetail, error)
	FailedLogs(ctx context.Context, t GitTarget, runID int64, maxLines int32) (*ForgeFailedLogs, error)
}

// ForgeActions is the rest of the daemon's side of the Forge group, which a
// ForgeHost may also be: ForgeService.List and View (forge:read), and Run
// (forge:write). Each reads or acts on the forge of the work tree at t, on
// its node; the request's NodeId and Root are the host's to set.
type ForgeActions interface {
	List(ctx context.Context, t GitTarget, req *protocol.ForgeList) (*protocol.ForgeItems, error)
	View(ctx context.Context, t GitTarget, req *protocol.ForgeView) (*protocol.ForgeDetail, error)
	Run(ctx context.Context, t GitTarget, req *protocol.ForgeRun) (string, error)
}

// ForgeDiffer is ForgeActions that reads a pull request's diff cut at most
// bytes on the node serving it, as a peer's reply can carry, saying
// whether it was cut. ForgeActions without it read the whole diff by Run.
type ForgeDiffer interface {
	Diff(ctx context.Context, t GitTarget, number int64, most int) (string, bool, error)
}

// WorkTreeWatcher is a GitHost whose Watch reports a change of the work
// tree's files too, not only of the repository's refs: what was read of a
// work tree it watches may be given again until it says so.
type WorkTreeWatcher interface {
	WatchesWorkTree() bool
}

// GitDraftRequest holds the parameters of GitDrafter.DraftText.
type GitDraftRequest struct {
	Kind  string
	Base  string
	Paths []string
	Amend bool
}

// GitDraftResult holds the response of GitDrafter.DraftText.
type GitDraftResult struct {
	Title        string
	Body         string
	Model        string
	Available    bool
	Error        string
	ResolvedBase string
}

// GitDrafter is an optional interface implemented by a GitHost that can draft
// commit messages and PR descriptions using the local node's configured
// lightweight text-generation model.
type GitDrafter interface {
	DraftText(ctx context.Context, t GitTarget, req GitDraftRequest) (*GitDraftResult, error)
}

// GitScopedHost is an optional GitHost extension supporting read-only diff
// scopes ("latest_turn", "branch") and base-scoped commit history (revision 66).
type GitScopedHost interface {
	ScopedChanges(ctx context.Context, t GitTarget, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error)
	LogWithBase(ctx context.Context, t GitTarget, max int, known, base string) (*protocol.GitHistory, error)
}

// GitFolderChecker is an optional GitHost extension that verifies an
// authorized target still names an existing directory before running git
// operations.
type GitFolderChecker interface {
	CheckFolder(t GitTarget) error
}

// GitSnapshotHost is an optional capability on GitHost that bundles status,
// commit history, and optional scoped changes or branch commits in a single
// host/peer/SSH round-trip with independent partial errors per section.
type GitSnapshotHost interface {
	Snapshot(ctx context.Context, t GitTarget, req *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error)
}

// FullGitHost is the complete daemon-side git contract combining GitHost with
// all optional git host extensions.
type FullGitHost interface {
	GitHost
	GitFolderChecker
	GitScopedHost
	GitSnapshotHost
	GitDrafter
	WorkTreeWatcher
}

// FullForgeHost is the complete daemon-side forge contract combining ForgeHost
// with ForgeActions and ForgeDiffer.
type FullForgeHost interface {
	ForgeHost
	ForgeActions
	ForgeDiffer
}

// LocalGit implements GitHost directly via gitops on this machine, polling
// gitops.Stamp every second for Watch. Intended for tests and single-node use.
type LocalGit struct{}

var (
	_ GitHost          = LocalGit{}
	_ GitFolderChecker = LocalGit{}
	_ GitScopedHost    = LocalGit{}
)

func localGitTarget(t GitTarget) (string, error) {
	if t.Node != "" && t.Node != protocol.LocalScopeNode {
		return "", fmt.Errorf("local git host cannot access remote node %q", t.Node)
	}
	if !filepath.IsAbs(t.Path) {
		return "", errors.New("git target path must be absolute")
	}
	return t.Path, nil
}

// Allowed permits any absolute path on the local node.
func (LocalGit) Allowed(t GitTarget) bool {
	_, err := localGitTarget(t)
	return err == nil
}

// CheckFolder verifies an authorized local target still names a directory.
func (LocalGit) CheckFolder(t GitTarget) error {
	dir, err := localGitTarget(t)
	if err != nil {
		return hostErrorf(ErrInvalidArgument, "%w", err)
	}
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return hostErrorf(ErrNotFound, "git target folder %q: %w", t.Path, err)
	case errors.Is(err, os.ErrPermission):
		return hostErrorf(ErrPermissionDenied, "git target folder %q: %w", t.Path, err)
	case err != nil:
		return err
	case !info.IsDir():
		return hostErrorf(ErrInvalidArgument, "git target %q is not a folder", t.Path)
	}
	return nil
}

// Status reads local working tree changes via gitops.
func (LocalGit) Status(ctx context.Context, t GitTarget, base string) (*protocol.GitChanges, error) {
	dir, err := localGitTarget(t)
	if err != nil {
		return nil, err
	}
	if base != "" {
		return gitops.BaseStatus(ctx, dir, base)
	}
	return gitops.Status(ctx, dir)
}

// Log reads local commit history via gitops.
func (LocalGit) Log(ctx context.Context, t GitTarget, max int, known string) (*protocol.GitHistory, error) {
	dir, err := localGitTarget(t)
	if err != nil {
		return nil, err
	}
	return gitops.Log(ctx, dir, max, known)
}

// LogWithBase reads local commit history optionally filtered to a base branch.
func (LocalGit) LogWithBase(ctx context.Context, t GitTarget, max int, known, base string) (*protocol.GitHistory, error) {
	dir, err := localGitTarget(t)
	if err != nil {
		return nil, err
	}
	return gitops.LogWithBase(ctx, dir, max, known, base, "")
}

// ScopedChanges reads read-only diff scope changes locally via gitops.
func (LocalGit) ScopedChanges(ctx context.Context, t GitTarget, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	dir, err := localGitTarget(t)
	if err != nil {
		return nil, err
	}
	switch req.GetDiffScope() {
	case protocol.DiffScopeBranch:
		return gitops.BranchScopedChanges(ctx, dir, "", req.GetBase())
	case protocol.DiffScopeLatestTurn:
		var (
			entry gitops.CheckpointEntry
			ok    bool
		)
		if sha := req.GetCheckpoint(); sha != "" {
			var findErr error
			entry, ok, findErr = gitops.FindCheckpoint(ctx, dir, sha)
			if findErr != nil {
				return nil, findErr
			}
			if ok {
				if err := gitops.ValidateCheckpointWorktree(ctx, dir, entry); err != nil {
					return nil, err
				}
			}
		} else if sid := req.GetSessionId(); sid != "" {
			var findErr error
			entry, ok, findErr = gitops.LatestTurnCheckpoint(ctx, dir, sid)
			if findErr != nil {
				return nil, findErr
			}
		}
		if !ok {
			return &protocol.GitScopedChangesResult{
				Root:              gitops.WorkTreeRoot(dir),
				Branch:            gitops.Branch(dir),
				DiffScope:         protocol.DiffScopeLatestTurn,
				HasTurnCheckpoint: false,
				DisabledReason:    "No turn checkpoint yet for this session.",
			}, nil
		}
		return gitops.CheckpointChanges(ctx, dir, entry.Commit, req.GetCheckpointTo(), entry.CreatedAt)
	default:
		return nil, fmt.Errorf("unknown diff_scope %q", req.GetDiffScope())
	}
}

// Show reads a local commit's metadata and changed files via gitops.
func (LocalGit) Show(ctx context.Context, t GitTarget, hash string) (*protocol.GitCommitInfo, error) {
	dir, err := localGitTarget(t)
	if err != nil {
		return nil, err
	}
	return gitops.Show(ctx, dir, hash)
}

// Run executes a mutating git operation locally via gitops.
func (LocalGit) Run(ctx context.Context, t GitTarget, r *protocol.GitRun, worktree bool) (string, error) {
	dir, err := localGitTarget(t)
	if err != nil {
		return "", err
	}
	if r == nil {
		return "", errors.New("missing git run request")
	}
	if worktree {
		return "", errors.New("worktree operations are not available on LocalGit")
	}
	req := proto.CloneOf(r)
	req.Root = dir
	req.Worktree = nil
	return gitops.Run(ctx, req)
}

// Watch polls gitops.Stamp every second and calls changed whenever it moves,
// returning nil once ctx ends.
func (LocalGit) Watch(ctx context.Context, t GitTarget, changed func()) error {
	dir, err := localGitTarget(t)
	if err != nil {
		return err
	}
	last := gitops.Stamp(dir)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if cur := gitops.Stamp(dir); cur != last {
				last = cur
				if changed != nil {
					changed()
				}
			}
		}
	}
}
