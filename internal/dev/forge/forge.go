// Package forge reads and acts on the forge that hosts a repository on
// this node, GitHub, or a Forgejo or Gitea, with the login the node's user
// already has there: the pull requests, issues and Actions runs, a pull
// request's change, and the comments, reviews and runs a front-end asks
// for. GitHub is reached through its API, with the login gh keeps; a
// Forgejo or Gitea through its API, with the credentials git keeps for its
// host.
package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// backend is one kind of forge.
type backend interface {
	name() string  // github, forgejo or gitea
	ops() []string // the operations it can do
	list(ctx context.Context, r *protocol.ForgeList) (*protocol.ForgeItems, error)
	view(ctx context.Context, r *protocol.ForgeView) (*protocol.ForgeDetail, error)
	// run acts as r says, one of ops, its kind, number and body checked
	// already; openPR is the operation that opens a pull request.
	run(ctx context.Context, r *protocol.ForgeRun) (string, error)
	openPR(ctx context.Context, root, branch, base, title, body string, draft bool) (string, error)
	diff(ctx context.Context, root string, n int64) (string, error) // a pull request's, unified
}

// of is the forge of the repository at root: the host its origin fetches
// from, else its first remote's, when that is GitHub or a Forgejo or
// Gitea; else GitHub, when a remote pushes there.
func of(ctx context.Context, root string) (backend, error) {
	var unknown error // why it is not known what the host is
	if u := gitops.FetchURL(root); u != "" {
		host, path := gitops.RepoPath(u)
		if httpHost := gitops.HTTPSHost(u); httpHost != "" {
			host = httpHost
		}
		owner, repo, ok := ownerRepo(path)
		switch {
		case !ok:
		case host == githubHost:
			if g := gitHubOf(root); g != nil {
				return g, nil
			}
		default:
			var flavor string
			if flavor, unknown = giteaAt(ctx, host); flavor != "" {
				return &gitea{flavor: flavor, host: host, owner: owner, repo: repo, url: u}, nil
			}
		}
	}
	if g := gitHubOf(root); g != nil {
		return g, nil
	}
	if unknown != nil {
		return nil, unknown
	}
	return nil, errors.New("this repository is not on a forge mako knows: GitHub, Forgejo or Gitea")
}

// ownerRepo splits a repository's path on its host, owner/name, as the
// forges have them.
func ownerRepo(path string) (owner, name string, ok bool) {
	owner, name, ok = strings.Cut(path, "/")
	return owner, name, ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// Name is the forge of the repository at root, as of answers: "" for
// none.
func Name(ctx context.Context, root string) string {
	b, err := of(ctx, root)
	if err != nil {
		return ""
	}
	return b.name()
}

// List lists a repository's pull requests, issues or runs, the most
// recently active first.
func List(ctx context.Context, r *protocol.ForgeList) (*protocol.ForgeItems, error) {
	if err := checkKind(r.GetKind()); err != nil {
		return nil, err
	}
	b, err := of(ctx, r.GetRoot())
	if err != nil {
		return nil, err
	}
	items, err := b.list(ctx, r)
	if items != nil {
		items.Forge, items.Ops = b.name(), b.ops()
	}
	return items, err
}

// View reads one pull request, issue or run, with its body, comments,
// reviews, files and checks. A pull request numbered 0 is the branch's.
func View(ctx context.Context, r *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	if err := checkKind(r.GetKind()); err != nil {
		return nil, err
	}
	if r.GetNumber() < 0 || r.GetNumber() == 0 && r.GetKind() != protocol.ForgePR {
		return nil, fmt.Errorf("no %s numbered %d", r.GetKind(), r.GetNumber())
	}
	b, err := of(ctx, r.GetRoot())
	if err != nil {
		return nil, err
	}
	d, err := b.view(ctx, r)
	if d != nil {
		d.Forge, d.Ops, d.Remote = b.name(), b.ops(), remoteName(b, r.GetRoot())
	}
	return d, err
}

// remoteName is the remote of the work tree at root that fetches from b's
// repository, "" for none.
func remoteName(b backend, root string) string {
	switch b := b.(type) {
	case *github:
		remote, _ := remoteOf(root, b.full())
		return remote
	case *gitea:
		for _, u := range gitops.RemoteURLs(root) {
			if !u.Push && u.URL == b.url {
				return u.Remote
			}
		}
	}
	return ""
}

// checkKind refuses what is not a kind of item: pr, issue, run or release.
func checkKind(kind string) error {
	switch kind {
	case protocol.ForgePR, protocol.ForgeIssue, protocol.ForgeRuns, protocol.ForgeRelease:
		return nil
	}
	return fmt.Errorf("%q is not a pull request, an issue, a run or a release", kind)
}

// maxLog caps the failed steps' logs a run_log replies with: their end,
// where a failure says why.
const maxLog = 256 << 10

// Run acts on the forge as r says, and returns what it said.
func Run(ctx context.Context, r *protocol.ForgeRun) (string, error) {
	b, err := of(ctx, r.GetRoot())
	if err != nil {
		return "", err
	}
	if r.GetOp() == protocol.ForgeOpCreatePR {
		branch := gitops.Branch(r.GetRoot())
		if branch == "" {
			return "", errors.New("no branch is checked out to open a pull request of")
		}
		return openPR(ctx, b, r.GetRoot(), branch, r.GetBase(), r.GetTitle(), r.GetBody(), r.GetDraft())
	}
	if r.GetOp() == protocol.ForgeOpMergeStack {
		if !slices.Contains(b.ops(), r.GetOp()) {
			return "", fmt.Errorf("%s cannot do %q", b.name(), r.GetOp())
		}
		return mergeStack(ctx, b, r)
	}
	if r.GetOp() == protocol.ForgeOpCreateRelease {
		if !slices.Contains(b.ops(), r.GetOp()) {
			return "", fmt.Errorf("%s cannot do %q", b.name(), r.GetOp())
		}
		if err := checkTag(r.GetTag()); err != nil {
			return "", err
		}
		if base := r.GetBase(); base != "" {
			if err := checkBranch(base); err != nil {
				return "", err
			}
		}
		return b.run(ctx, r)
	}
	if r.GetOp() == protocol.ForgeOpCreateIssue {
		if !slices.Contains(b.ops(), r.GetOp()) {
			return "", fmt.Errorf("%s cannot do %q", b.name(), r.GetOp())
		}
		if strings.TrimSpace(r.GetTitle()) == "" {
			return "", errors.New("an issue needs a title")
		}
		if len(r.GetLabels()) > MaxLabels {
			return "", fmt.Errorf("too many labels (max %d)", MaxLabels)
		}
		if len(r.GetAssignees()) > MaxAssignees {
			return "", fmt.Errorf("too many assignees (max %d)", MaxAssignees)
		}
		return b.run(ctx, r)
	}
	if r.GetNumber() <= 0 {
		return "", errors.New("no pull request, issue, run or release named")
	}
	if !slices.Contains(b.ops(), r.GetOp()) {
		return "", fmt.Errorf("%s cannot do %q", b.name(), r.GetOp())
	}
	switch r.GetOp() {
	case protocol.ForgeOpComment:
		if k := r.GetKind(); k != protocol.ForgePR && k != protocol.ForgeIssue {
			return "", fmt.Errorf("%q is not a pull request or an issue", k)
		}
		if strings.TrimSpace(r.GetBody()) == "" {
			return "", errors.New("a comment needs a body")
		}
	case protocol.ForgeOpReview:
		switch r.GetReview() {
		case "approve":
		case "request_changes", "comment":
			if strings.TrimSpace(r.GetBody()) == "" {
				return "", errors.New("this review needs a body")
			}
		default:
			return "", fmt.Errorf("%q is not a review", r.GetReview())
		}
	case protocol.ForgeOpViewed, protocol.ForgeOpUnviewed:
		if len(r.GetPaths()) == 0 || len(r.GetPaths()) > maxViewedPaths {
			return "", fmt.Errorf("name 1 to %d files to mark", maxViewedPaths)
		}
		for _, p := range r.GetPaths() {
			if p == "" || strings.ContainsRune(p, 0) {
				return "", fmt.Errorf("%q is not a file's path", p)
			}
		}
	case protocol.ForgeOpBase:
		if err := checkBranch(r.GetBase()); err != nil {
			return "", err
		}
	case protocol.ForgeOpMerge:
		if err := checkMethod(r.GetMethod()); err != nil {
			return "", err
		}
		if h := r.GetHeads(); len(h) > 1 || (len(h) == 1 && !commitPattern.MatchString(h[0])) {
			return "", fmt.Errorf("%q is not a head commit to merge", h)
		}
	case protocol.ForgeOpPREdit:
		if strings.TrimSpace(r.GetTitle()) == "" && r.GetBody() == "" && !r.GetUpdateBody() && len(r.GetLabels()) == 0 && !r.GetUpdateLabels() {
			return "", errors.New("pr_edit needs a title, body, or labels")
		}
		if len(r.GetLabels()) > MaxLabels {
			return "", fmt.Errorf("too many labels (max %d)", MaxLabels)
		}
	}
	return b.run(ctx, r)
}

// maxViewedPaths bounds the files one file_viewed marks.
const maxViewedPaths = 300

// MaxLabels and MaxAssignees bound the labels and assignees one issue_create
// or pr_edit names.
const (
	MaxLabels    = 50
	MaxAssignees = 20
)

// editsBody reports whether a pr_edit replaces the pull request's body: when
// it names one, or asks for it cleared.
func editsBody(r *protocol.ForgeRun) bool { return r.GetUpdateBody() || r.GetBody() != "" }

var hexColorPattern = regexp.MustCompile(`^[0-9a-f]{6}$`)

// normalizeLabelColor normalizes a forge label RGB hex color to 6 lowercase hex
// digits without a leading '#', returning "" if invalid.
func normalizeLabelColor(raw string) string {
	s := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if !hexColorPattern.MatchString(s) {
		return ""
	}
	return s
}

// cleanForgeNames trims, drops empty entries, and deduplicates label/assignee names.
func cleanForgeNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// checkMethod refuses what is not a way to merge.
func checkMethod(m string) error {
	switch m {
	case protocol.ForgeMergeCommit, protocol.ForgeMergeSquash, protocol.ForgeMergeRebase:
		return nil
	}
	return fmt.Errorf("%q is not merge, squash or rebase", m)
}

// maxStackPRs bounds the pull requests one stack_merge merges.
const maxStackPRs = 16

// stackSettle is how long a forge is given to see a pull request moved
// onto another base before its merge is asked again, and how often.
var (
	stackSettle = 3 * time.Second
	stackTries  = 4
)

// mergeQueued is what a merge answers when the forge queued the pull
// request to merge once its checks pass, rather than merged it.
const mergeQueued = "Queued to merge once its checks pass."

// mergeStack merges a stack's pull requests, r.Numbers bottom first, into
// r.Base, the branch the bottom was confirmed to merge into: each but the
// bottom moved onto that base first, so that merging the one below, whose
// branch it was based on, leaves it whole. It checks the whole stack as
// confirmed before it changes anything, each based on the branch of the
// one below with the head r.Heads has of it, and each again before its
// moves; one merged already is passed over. A stack of more than one
// merges by merge commits: squashing or rebasing one rewrites the commits
// the one above was made on, and what of those the one above changed back
// a three-way merge would not see. It stops at the first the forge will
// not merge, or only queues, saying what it did before.
func mergeStack(ctx context.Context, b backend, r *protocol.ForgeRun) (string, error) {
	nums, heads, base := r.GetNumbers(), r.GetHeads(), r.GetBase()
	if len(nums) == 0 || len(nums) > maxStackPRs {
		return "", fmt.Errorf("a stack is 1 to %d pull requests", maxStackPRs)
	}
	if err := checkMethod(r.GetMethod()); err != nil {
		return "", err
	}
	if len(nums) > 1 && r.GetMethod() != protocol.ForgeMergeCommit {
		return "", errors.New("a stack of pull requests merges by merge commits: squashing or rebasing one rewrites what the one above it was made on")
	}
	if err := checkBranch(base); err != nil {
		return "", fmt.Errorf("the stack's base: %w", err)
	}
	if len(heads) != len(nums) {
		return "", errors.New("name the head commit confirmed of each pull request of the stack")
	}
	for i, n := range nums {
		if n <= 0 || slices.Contains(nums[:i], n) {
			return "", fmt.Errorf("%d is not a pull request of the stack", n)
		}
		if !commitPattern.MatchString(heads[i]) {
			return "", fmt.Errorf("%q is not a commit", heads[i])
		}
	}
	pr := func(n int64) (*protocol.ForgeItem, error) {
		d, err := b.view(ctx, &protocol.ForgeView{Root: r.GetRoot(), Kind: protocol.ForgePR, Number: n, NoFiles: true})
		if err != nil {
			return nil, err
		}
		return d.GetItem(), nil
	}
	// check says what of pull request i is not as confirmed: its head, or
	// its base, the branch of the one below or, that one merged, the
	// stack's base.
	check := func(i int, it, below *protocol.ForgeItem) error {
		n := nums[i]
		switch strings.ToUpper(it.GetState()) {
		case "MERGED":
			if below != nil && !strings.EqualFold(below.GetState(), "MERGED") {
				return fmt.Errorf("#%d was merged before #%d below it", n, nums[i-1])
			}
			return nil
		case "CLOSED":
			return fmt.Errorf("#%d is closed", n)
		}
		if !sameCommit(it.GetHeadOid(), heads[i]) {
			return fmt.Errorf("#%d has new commits since it was confirmed: look at them and merge again", n)
		}
		if it.GetBase() == base || (below != nil && it.GetBase() == below.GetHead()) {
			return nil
		}
		want := base
		if below != nil {
			want = below.GetHead()
		}
		return fmt.Errorf("#%d is based on %s now, not %s: the stack has changed since it was confirmed", n, it.GetBase(), want)
	}
	items := make([]*protocol.ForgeItem, len(nums))
	for i, n := range nums {
		it, err := pr(n)
		if err != nil {
			return "", err
		}
		items[i] = it
		var below *protocol.ForgeItem
		if i > 0 {
			below = items[i-1]
		}
		if err := check(i, it, below); err != nil {
			return "", err
		}
	}

	var log []string
	done := func(err error) (string, error) {
		if err != nil {
			return strings.Join(log, "\n"), stepsErr(log, err)
		}
		return strings.Join(log, "\n"), nil
	}
	for i, n := range nums {
		it := items[i]
		if i > 0 {
			// As it is now, the one below merged.
			var err error
			if it, err = pr(n); err != nil {
				return done(err)
			}
			if err := check(i, it, items[i-1]); err != nil {
				return done(err)
			}
			items[i] = it
		}
		if strings.EqualFold(it.GetState(), "MERGED") {
			log = append(log, fmt.Sprintf("#%d was merged already.", n))
			continue
		}
		if it.GetBase() != base {
			if _, err := b.run(ctx, &protocol.ForgeRun{Root: r.GetRoot(), Op: protocol.ForgeOpBase, Number: n, Base: base}); err != nil {
				return done(fmt.Errorf("cannot move #%d onto %s: %w", n, base, err))
			}
			log = append(log, fmt.Sprintf("Moved #%d onto %s.", n, base))
		}
		merge := &protocol.ForgeRun{Root: r.GetRoot(), Op: protocol.ForgeOpMerge, Number: n, Method: r.GetMethod(), Heads: []string{heads[i]}}
		var (
			out string
			err error
		)
		for try := 1; ; try++ {
			out, err = b.run(ctx, merge)
			// A pull request just moved, or whose base just took the one
			// below, is merged once the forge has seen to it.
			if err == nil || i == 0 || try == stackTries {
				break
			}
			select {
			case <-ctx.Done():
				return done(ctx.Err())
			case <-time.After(stackSettle):
			}
		}
		if err != nil {
			return done(fmt.Errorf("cannot merge #%d: %w", n, err))
		}
		if out == mergeQueued {
			log = append(log, fmt.Sprintf("#%d is queued to merge into %s once its checks pass.", n, base))
			if i == len(nums)-1 {
				return done(nil)
			}
			return done(fmt.Errorf("merge the rest once #%d has merged", n))
		}
		// Landed, before the one above is moved off it.
		if landed, err := pr(n); err != nil {
			return done(err)
		} else if !strings.EqualFold(landed.GetState(), "MERGED") {
			return done(fmt.Errorf("the forge took #%d's merge but has not merged it: merge the rest once it has", n))
		} else {
			items[i] = landed
		}
		log = append(log, fmt.Sprintf("Merged #%d into %s.", n, base))
	}
	return done(nil)
}

// commitPattern is a commit's ID, whole or shortened.
var commitPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// sameCommit says whether a forge's commit ID, whole, is the one confirmed,
// which may be shortened.
func sameCommit(oid, confirmed string) bool {
	oid, confirmed = strings.ToLower(oid), strings.ToLower(confirmed)
	return len(confirmed) >= 7 && strings.HasPrefix(oid, confirmed)
}

// checkBranch refuses what cannot be a branch's name.
func checkBranch(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \x00") {
		return fmt.Errorf("%q is not a branch", name)
	}
	return nil
}

// checkTag refuses what cannot be a release's git tag name.
func checkTag(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00") {
		return fmt.Errorf("%q is not a tag", name)
	}
	return nil
}

// stepsErr is an error saying what was done before it, steps, and then
// err: across a peer's reply, which an error loses the output of, the
// steps reach the asker still.
func stepsErr(steps []string, err error) error {
	if len(steps) == 0 {
		return err
	}
	return fmt.Errorf("%s\n%w", strings.Join(steps, "\n"), err)
}

// WorktreePR pushes a session's branch and opens a pull request of it into
// the branch it started from, filled from its commits.
func WorktreePR(ctx context.Context, w *protocol.Worktree) (string, error) {
	b, err := of(ctx, w.GetPath())
	if err != nil {
		return "", err
	}
	return openPR(ctx, b, w.GetPath(), w.GetBranch(), w.GetBase(), "", "", false)
}

// openPR checks a pull request's branches, and has b open it.
func openPR(ctx context.Context, b backend, root, branch, base, title, body string, draft bool) (string, error) {
	if strings.HasPrefix(base, "-") || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("%q into %q is not a pull request of branches", branch, base)
	}
	return b.openPR(ctx, root, branch, base, title, body, draft)
}

// push pushes the branch checked out at root, setting its upstream if it
// has none.
func push(ctx context.Context, root string) (string, error) {
	return gitops.Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush})
}
