package forge

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What GitHub gives: pull requests and issues as the GraphQL API names
// their fields, as gh's --json names them, and runs as the REST API does.

type user struct {
	Login    string `json:"login"`
	Username string `json:"username"`
	// Typename is the kind of account as the GraphQL API names it (User,
	// Bot, Mannequin and the like), Type as the REST API does.
	Typename string `json:"__typename"`
	Type     string `json:"type"`
}

// bot says the account is a bot or an app's.
func (u user) bot() bool { return u.Typename == "Bot" || u.Type == "Bot" }

type label struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

// nodes is a GraphQL connection: a page of what it connects to.
type nodes[T any] struct {
	TotalCount uint32 `json:"totalCount"`
	Nodes      []T    `json:"nodes"`
	PageInfo   struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
}

// check is a pull request's check: a check run, of Actions or another app,
// or a commit status, which has a state in place of a status and a
// conclusion.
type check struct {
	Name       string `json:"name"`
	Context    string `json:"context"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
	DetailsURL string `json:"detailsUrl"`
	TargetURL  string `json:"targetUrl"`
	URL        string `json:"url"`
	Workflow   string `json:"workflowName"`
}

// checkNode is a check as the GraphQL API gives it, its workflow's name
// within.
type checkNode struct {
	check
	CheckSuite *struct {
		WorkflowRun *struct {
			Workflow struct {
				Name string `json:"name"`
			} `json:"workflow"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
}

type comment struct {
	Author      user      `json:"author"`
	Association string    `json:"authorAssociation"`
	Body        string    `json:"body"`
	CreatedAt   time.Time `json:"createdAt"`
}

type review struct {
	Author      user      `json:"author"`
	Association string    `json:"authorAssociation"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt"`
}

type file struct {
	Path       string `json:"path"`
	Additions  int64  `json:"additions"`
	Deletions  int64  `json:"deletions"`
	ChangeType string `json:"changeType"`
	Viewed     string `json:"viewerViewedState"`
}

// item is a pull request or an issue, whichever fields it has.
type item struct {
	Number       int64        `json:"number"`
	Title        string       `json:"title"`
	Author       user         `json:"author"`
	State        string       `json:"state"`
	URL          string       `json:"url"`
	UpdatedAt    time.Time    `json:"updatedAt"`
	IsDraft      bool         `json:"isDraft"`
	HeadRefName  string       `json:"headRefName"`
	BaseRefName  string       `json:"baseRefName"`
	HeadRefOid   string       `json:"headRefOid"`
	Labels       nodes[label] `json:"labels"`
	Assignees    nodes[user]  `json:"assignees"`
	CommentCount struct {
		TotalCount uint32 `json:"totalCount"`
	} `json:"commentCount"`
	Rollup nodes[struct {
		Commit struct {
			StatusCheckRollup *struct {
				Contexts nodes[checkNode] `json:"contexts"`
			} `json:"statusCheckRollup"`
		} `json:"commit"`
	}] `json:"statusCheckRollup"`
	IsCrossRepository   bool   `json:"isCrossRepository"`
	HeadRepositoryOwner user   `json:"headRepositoryOwner"`
	Association         string `json:"authorAssociation"`
	ReviewDecision      string `json:"reviewDecision"`

	Body     string         `json:"body"`
	Comments nodes[comment] `json:"comments"`
	Reviews  nodes[review]  `json:"reviews"`
	Files    nodes[file]    `json:"files"`
}

// checks are a pull request's checks on its head.
func (it item) checks() []check {
	var out []check
	for _, n := range it.Rollup.Nodes {
		if r := n.Commit.StatusCheckRollup; r != nil {
			for _, c := range r.Contexts.Nodes {
				if c.CheckSuite != nil && c.CheckSuite.WorkflowRun != nil {
					c.Workflow = c.CheckSuite.WorkflowRun.Workflow.Name
				}
				out = append(out, c.check)
			}
		}
	}
	return out
}

// The fields each kind is read with, as gh asks for them: a list's, and
// the more a view adds.
const (
	issueFields = `number title state url updatedAt author { login } labels(first: 100) { nodes { name color } } assignees(first: 10) { nodes { login } } commentCount: comments { totalCount }`
	prFields    = issueFields + ` isDraft headRefName baseRefName headRefOid isCrossRepository headRepositoryOwner { login } authorAssociation reviewDecision
		statusCheckRollup: commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100) { nodes {
			__typename
			... on StatusContext { context state targetUrl }
			... on CheckRun { name status conclusion detailsUrl checkSuite { workflowRun { workflow { name } } } }
		} } } } } }`
	commentFields = `body comments(last: 100) { nodes { author { __typename login } authorAssociation body createdAt } }`
	// prTalkFields are what a pull request's view adds but its files.
	prTalkFields = prFields + ` ` + commentFields + `
		reviews(last: 100) { nodes { author { __typename login } authorAssociation body state submittedAt } }`
	prViewFields = prTalkFields + `
		files(first: 100) { nodes { path additions deletions changeType viewerViewedState } pageInfo { hasNextPage endCursor } }`
	fileFields = `files(first: 100, after: $after) { nodes { path additions deletions changeType viewerViewedState } pageInfo { hasNextPage endCursor } }`
)

// maxPages bounds what is read a page at a time: a list's items, a pull
// request's files, as GitHub lists up to 3000 of those.
const maxPages = 30

func (g *github) list(ctx context.Context, r *protocol.ForgeList) (*protocol.ForgeItems, error) {
	kind := r.GetKind()
	maxItems := r.GetMax()
	if maxItems <= 0 {
		maxItems = 50
	}
	limit := int(min(maxItems, 200))
	if kind == protocol.ForgeRelease {
		return g.listReleases(ctx, limit)
	}
	branch := r.GetBranch()
	if r.GetCurrent() {
		if kind == protocol.ForgePR {
			return g.branchPRItems(ctx, r.GetRoot(), gitops.Branch(r.GetRoot()), r.GetAllPrs(), r.GetMax())
		}
		if branch = gitops.Branch(r.GetRoot()); branch == "" {
			return &protocol.ForgeItems{}, nil // not a repository
		}
	} else if kind == protocol.ForgePR && branch != "" && r.GetRoot() != "" && r.GetAllPrs() {
		return g.branchPRItems(ctx, r.GetRoot(), branch, true, r.GetMax())
	}
	if strings.HasPrefix(branch, "-") {
		return nil, fmt.Errorf("%q is not a branch", branch)
	}
	if kind == protocol.ForgeRuns {
		return g.listRuns(ctx, branch, limit)
	}
	states, err := listStates(kind, cmp.Or(r.GetState(), "open"))
	if err != nil {
		return nil, err
	}
	conn, state, fields, headVar, headArg := "issues", "IssueState", issueFields, "", ""
	vars := map[string]any{"owner": g.owner, "repo": g.repo, "states": states}
	if kind == protocol.ForgePR {
		conn, state, fields = "pullRequests", "PullRequestState", prFields
		if branch != "" {
			headVar, headArg, vars["head"] = ", $head: String!", ", headRefName: $head", branch
		}
	}
	order := "UPDATED_AT"
	if r.GetOrder() == protocol.ForgeOrderCreated {
		order = "CREATED_AT"
	}
	query := `query($owner: String!, $repo: String!, $states: [` + state + `!], $first: Int!, $after: String` + headVar + `) {
		repository(owner: $owner, name: $repo) {
			hasIssuesEnabled
			list: ` + conn + `(first: $first, after: $after, states: $states` + headArg + `, orderBy: {field: ` + order + `, direction: DESC}) {
				nodes { ` + fields + ` }
				pageInfo { hasNextPage endCursor }
			}
		}
	}`
	reply := &protocol.ForgeItems{}
	var after any
	for page := 0; len(reply.Items) < limit && page < maxPages; page++ {
		vars["first"], vars["after"] = min(limit-len(reply.Items), 100), after
		var data struct {
			Repository struct {
				HasIssuesEnabled *bool       `json:"hasIssuesEnabled"`
				List             nodes[item] `json:"list"`
			} `json:"repository"`
		}
		if err := g.graphql(ctx, query, vars, &data); err != nil {
			return nil, err
		}
		if data.Repository.HasIssuesEnabled != nil && !*data.Repository.HasIssuesEnabled {
			g.issuesDisabled = true
		}
		for _, it := range data.Repository.List.Nodes {
			reply.Items = append(reply.Items, it.proto(kind))
		}
		if pi := data.Repository.List.PageInfo; !pi.HasNextPage {
			break
		} else {
			after = pi.EndCursor
		}
	}
	return reply, nil
}

// listStates are the states a list of state asks for, as gh's --state
// says them: closed pull requests are merged ones too.
func listStates(kind, state string) ([]string, error) {
	switch {
	case state == "open":
		return []string{"OPEN"}, nil
	case state == "closed" && kind == protocol.ForgePR:
		return []string{"CLOSED", "MERGED"}, nil
	case state == "closed":
		return []string{"CLOSED"}, nil
	case state == "merged" && kind == protocol.ForgePR:
		return []string{"MERGED"}, nil
	case state == "all" && kind == protocol.ForgePR:
		return []string{"OPEN", "CLOSED", "MERGED"}, nil
	case state == "all":
		return []string{"OPEN", "CLOSED"}, nil
	}
	return nil, fmt.Errorf("%q is not a state to list", state)
}

func (g *github) view(ctx context.Context, r *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	kind, n := r.GetKind(), r.GetNumber()
	if kind == protocol.ForgeRuns {
		return g.viewRun(ctx, n)
	}
	if kind == protocol.ForgeRelease {
		return g.viewRelease(ctx, n)
	}
	if kind == protocol.ForgePR && n == 0 {
		pr, err := g.branchPR(ctx, r.GetRoot())
		if err != nil {
			return nil, err
		}
		if pr == nil {
			return &protocol.ForgeDetail{None: true}, nil
		}
		n = pr.Number
	}

	// A pull request's comments on lines are only in the REST API's, and
	// the account it is read as is asked on its own, as not every token
	// may ask for it.
	var lines []*protocol.ForgeComment
	var linesErr error
	var viewer string
	done := make(chan struct{})
	if kind == protocol.ForgePR {
		go func() {
			defer close(done)
			all(
				func() error { lines, linesErr = g.lineComments(ctx, n); return nil },
				func() error { viewer = g.viewer(ctx); return nil },
			)
		}()
	} else {
		close(done)
	}
	it, err := g.item(ctx, kind, n, r.GetNoFiles())
	<-done
	if err != nil {
		return nil, err
	}
	d := &protocol.ForgeDetail{Item: it.proto(kind), Body: it.Body, Viewer: viewer}
	for _, c := range it.Comments.Nodes {
		d.Comments = append(d.Comments, &protocol.ForgeComment{Author: c.Author.Login, Body: c.Body, Time: protocol.Time(c.CreatedAt),
			Association: c.Association, Bot: c.Author.bot()})
	}
	for _, rv := range it.Reviews.Nodes {
		if rv.Body == "" && rv.State == "COMMENTED" {
			continue // only the line comments it carried, listed on their own
		}
		d.Comments = append(d.Comments, &protocol.ForgeComment{Author: rv.Author.Login, Body: rv.Body, Time: protocol.Time(rv.SubmittedAt), Review: rv.State,
			Association: rv.Association, Bot: rv.Author.bot()})
	}
	if linesErr == nil {
		d.Comments = append(d.Comments, lines...)
	}
	slices.SortStableFunc(d.Comments, func(a, b *protocol.ForgeComment) int {
		return protocol.TimeOf(a.GetTime()).Compare(protocol.TimeOf(b.GetTime()))
	})
	for _, f := range it.Files.Nodes {
		d.Files = append(d.Files, &protocol.GitFile{Path: f.Path, Status: changeStatus(f.ChangeType), Added: f.Additions, Removed: f.Deletions, Viewed: f.Viewed})
	}
	for _, c := range it.checks() {
		d.Checks = append(d.Checks, c.proto())
	}
	return d, nil
}

// item reads pull request or issue n in full: a pull request's files all,
// a page at a time, unless noFiles leaves them out.
func (g *github) item(ctx context.Context, kind string, n int64, noFiles bool) (item, error) {
	field, fields := "issue", issueFields+" "+commentFields
	if kind == protocol.ForgePR {
		field, fields = "pullRequest", prViewFields
		if noFiles {
			fields = prTalkFields
		}
	}
	var data struct {
		Repository struct {
			HasIssuesEnabled *bool `json:"hasIssuesEnabled"`
			Item             *item `json:"item"`
		} `json:"repository"`
	}
	vars := map[string]any{"owner": g.owner, "repo": g.repo, "n": n}
	err := g.graphql(ctx, `query($owner: String!, $repo: String!, $n: Int!) {
		repository(owner: $owner, name: $repo) { hasIssuesEnabled item: `+field+`(number: $n) { `+fields+` } }
	}`, vars, &data)
	if err != nil {
		return item{}, err
	}
	if data.Repository.HasIssuesEnabled != nil && !*data.Repository.HasIssuesEnabled {
		g.issuesDisabled = true
	}
	it := data.Repository.Item
	if it == nil {
		return item{}, fmt.Errorf("no %s numbered %d", kind, n)
	}
	for page := 1; it.Files.PageInfo.HasNextPage && page < maxPages; page++ {
		vars["after"] = it.Files.PageInfo.EndCursor
		var more struct {
			Repository struct {
				Item struct {
					Files nodes[file] `json:"files"`
				} `json:"item"`
			} `json:"repository"`
		}
		if err := g.graphql(ctx, `query($owner: String!, $repo: String!, $n: Int!, $after: String) {
			repository(owner: $owner, name: $repo) { item: pullRequest(number: $n) { `+fileFields+` } }
		}`, vars, &more); err != nil {
			return item{}, err
		}
		it.Files.Nodes = append(it.Files.Nodes, more.Repository.Item.Files.Nodes...)
		it.Files.PageInfo = more.Repository.Item.Files.PageInfo
	}
	return *it, nil
}

// branchPRItems lists the pull request of branch at root, as branchPRFor
// finds it; with all, every pull request of the branch, that one first, as
// branchPRList orders them, at most max.
func (g *github) branchPRItems(ctx context.Context, root, branch string, all bool, max int64) (*protocol.ForgeItems, error) {
	pr, linked, err := g.branchPRsFor(ctx, root, branch, all)
	if err != nil {
		return &protocol.ForgeItems{}, err
	}
	if pr == nil {
		return &protocol.ForgeItems{BranchMatched: true}, nil
	}
	if !all {
		return &protocol.ForgeItems{
			Items:         []*protocol.ForgeItem{pr.proto(protocol.ForgePR)},
			BranchMatched: true,
		}, nil
	}
	others := make([]*protocol.ForgeItem, 0, len(linked))
	for _, it := range linked {
		others = append(others, it.proto(protocol.ForgePR))
	}
	return &protocol.ForgeItems{
		Items:         branchPRList(pr.proto(protocol.ForgePR), others, max),
		BranchMatched: true,
	}, nil
}

// headLookup is a candidate head branch name to query for pull requests, and
// the remote owner explicitly configured for it when known.
type headLookup struct {
	head          string
	explicitOwner string
}

// branchHeadLookups derives the ordered head branch / owner candidates for a
// local branch at root. A worktree created from origin/main auto-tracks
// refs/heads/main on the base remote; querying the local branch first prevents
// that base upstream from hiding the worktree branch's own pull request, while
// still supporting renamed local branches tracking another remote branch.
func branchHeadLookups(root, branch, baseOwner string, remoteRepo func(root, remote string, push bool) string) []headLookup {
	merge := gitops.Config(root, "branch", branch, "merge")
	mergeBranch, hasMergeBranch := strings.CutPrefix(merge, "refs/heads/")
	pushRemote := cmp.Or(
		gitops.Config(root, "branch", branch, "pushRemote"),
		gitops.Config(root, "remote", "", "pushDefault"),
	)
	mergeRemote := gitops.Config(root, "branch", branch, "remote")
	pushRepo := remoteRepo(root, pushRemote, true)
	mergeRepo := remoteRepo(root, mergeRemote, false)
	pushOwner := repoOwner(pushRepo)
	mergeOwner := repoOwner(mergeRepo)

	var out []headLookup
	add := func(head, owner string) {
		if head == "" {
			return
		}
		for _, existing := range out {
			if existing.head == head && strings.EqualFold(existing.explicitOwner, owner) {
				return
			}
		}
		out = append(out, headLookup{head: head, explicitOwner: owner})
	}

	useMergeBranch := hasMergeBranch && mergeBranch != "" && mergeBranch != branch &&
		!isRemoteDefaultBranch(root, mergeRemote, mergeBranch)

	switch {
	case pushOwner != "":
		add(branch, pushOwner)
		// Preserve the tracked fork branch fallback when pushDefault/pushRemote
		// points at the same fork and a renamed local branch has no PR yet.
		if useMergeBranch && mergeOwner != "" && (mergeRemote == pushRemote || (mergeRepo != "" && strings.EqualFold(mergeRepo, pushRepo))) {
			add(mergeBranch, mergeOwner)
		}
	case !hasMergeBranch || mergeBranch == "" || mergeBranch == branch:
		add(branch, mergeOwner)
	case !useMergeBranch:
		// Tracking a remote's default/integration branch (e.g. a worktree
		// created from origin/main or upstream/main): query only the local
		// branch name without restricting to the base remote's owner.
		add(branch, "")
	case mergeOwner != "" && !strings.EqualFold(mergeOwner, baseOwner):
		// A stacked fork branch (e.g. feat/part2 tracking origin/feat/part1)
		// that already has a local remote-tracking ref on that fork queries
		// its own branch on that fork first so the parent branch's PR does
		// not shadow it; an unpushed renamed local branch (or one tracked
		// only on the base repo or a different repository) still queries the
		// tracked fork branch first.
		trackedOnFork := slices.ContainsFunc(gitops.RemoteTrackingRemotes(root, branch), func(r string) bool {
			return r == mergeRemote || (mergeRepo != "" && strings.EqualFold(remoteRepo(root, r, false), mergeRepo))
		})
		if trackedOnFork {
			add(branch, mergeOwner)
			add(mergeBranch, mergeOwner)
		} else {
			add(mergeBranch, mergeOwner)
			add(branch, "")
		}
	default:
		add(branch, "")
		add(mergeBranch, mergeOwner)
	}
	return out
}

// isRemoteDefaultBranch reports whether branch is remote's default/integration
// branch (main/master or the branch named by refs/remotes/<remote>/HEAD, falling
// back to origin/HEAD and upstream/HEAD only when remote has no HEAD symref of
// its own).
func isRemoteDefaultBranch(root, remote, branch string) bool {
	if branch == "" {
		return false
	}
	if branch == "main" || branch == "master" {
		return true
	}
	if def := gitops.RemoteDefaultBranch(root, remote); def != "" {
		return branch == def
	}
	if remote != "origin" {
		if def := gitops.RemoteDefaultBranch(root, "origin"); def != "" && branch == def {
			return true
		}
	}
	if remote != "upstream" {
		if def := gitops.RemoteDefaultBranch(root, "upstream"); def != "" && branch == def {
			return true
		}
	}
	return false
}

// trackedLookup returns a memoized lookup of remotes locally tracking a given
// head branch, classified into configured fork owners and whether the base
// repository's own remote tracks it.
func trackedLookup(root, baseOwner string, remoteOwner func(root, remote string, push bool) string, trackingRemotes func(root, head string) []string) func(head string) (forks []string, sameRepo bool) {
	type entry struct {
		forks    []string
		sameRepo bool
	}
	cache := map[string]entry{}
	return func(head string) ([]string, bool) {
		if e, ok := cache[head]; ok {
			return e.forks, e.sameRepo
		}
		var e entry
		for _, r := range trackingRemotes(root, head) {
			o := remoteOwner(root, r, false)
			if o == "" {
				continue
			}
			if strings.EqualFold(o, baseOwner) {
				e.sameRepo = true
			} else if !hasOwner(e.forks, o) {
				e.forks = append(e.forks, o)
			}
		}
		cache[head] = e
		return e.forks, e.sameRepo
	}
}

func remoteConfigURL(root, remote string, push bool) string {
	if remote == "" || remote == "." {
		return ""
	}
	if strings.Contains(remote, ":") { // a URL, not a remote's name
		return remote
	}
	if push {
		if u := gitops.Config(root, "remote", remote, "pushurl"); u != "" {
			return u
		}
	}
	if u := gitops.Config(root, "remote", remote, "url"); u != "" {
		return u
	}
	return gitops.Config(root, "remote", remote, "pushurl")
}

func repoOwner(full string) string {
	if o, _, ok := ownerRepo(full); ok {
		return o
	}
	return ""
}

func gitHubRemoteRepo(root, remote string, push bool) string {
	return gitHubRepo(remoteConfigURL(root, remote, push))
}

func gitHubRemoteOwner(root, remote string, push bool) string {
	return repoOwner(gitHubRemoteRepo(root, remote, push))
}

func hasOwner(owners []string, login string) bool {
	if login == "" {
		return false
	}
	for _, o := range owners {
		if strings.EqualFold(o, login) {
			return true
		}
	}
	return false
}

// branchPR is the pull request of the branch checked out at root, found as
// gh pr view finds it: the one its upstream names, refs/pull/n/head, as gh
// pr checkout sets of a fork's; else of the branch (including worktree and
// fork branches without upstream tracking or auto-tracking a base branch), an
// open one before others. It is nil for none.
func (g *github) branchPR(ctx context.Context, root string) (*item, error) {
	return g.branchPRFor(ctx, root, gitops.Branch(root))
}

func (g *github) branchPRFor(ctx context.Context, root, branch string) (*item, error) {
	pr, _, err := g.branchPRsFor(ctx, root, branch, false)
	return pr, err
}

const maxBranchPRPages = 3

// fetchBranchPRs fetches up to maxBranchPRPages pages of pull requests for
// head (50 per page, newest created first).
func (g *github) fetchBranchPRs(ctx context.Context, head string) ([]item, error) {
	var all []item
	var after any
	for range maxBranchPRPages {
		var data struct {
			Repository struct {
				PRs nodes[item] `json:"pullRequests"`
			} `json:"repository"`
		}
		err := g.graphql(ctx, `query($owner: String!, $repo: String!, $head: String!, $after: String) {
			repository(owner: $owner, name: $repo) {
				pullRequests(headRefName: $head, first: 50, after: $after, orderBy: {field: CREATED_AT, direction: DESC}) {
					nodes { `+prFields+` }
					pageInfo { hasNextPage endCursor }
				}
			}
		}`, map[string]any{"owner": g.owner, "repo": g.repo, "head": head, "after": after}, &data)
		if err != nil {
			return nil, err
		}
		all = append(all, data.Repository.PRs.Nodes...)
		pi := data.Repository.PRs.PageInfo
		if !pi.HasNextPage || pi.EndCursor == "" {
			break
		}
		after = pi.EndCursor
	}
	return all, nil
}

// branchPRsFor is the pull request of branch at root, as branchPRFor finds
// it, and, with all, every pull request linked to the branch the same way:
// of each head branch the branch may be pushed as, those of this repository
// and of the forks the branch is tracked on, configured as a remote, or of
// the viewer's, never a stranger's. The pull request picked is among them.
func (g *github) branchPRsFor(ctx context.Context, root, branch string, all bool) (*item, []item, error) {
	if branch == "" {
		return nil, nil, nil
	}
	merge := gitops.Config(root, "branch", branch, "merge")
	if n, ok := pullRef(merge); ok {
		it, err := g.item(ctx, protocol.ForgePR, n, true)
		if err != nil {
			return nil, nil, err
		}
		var linked []item
		if all && it.HeadRefName != "" {
			prs, err := g.fetchBranchPRs(ctx, it.HeadRefName)
			if err != nil {
				return nil, nil, err
			}
			for _, p := range prs {
				if p.HeadRefName != it.HeadRefName || p.IsCrossRepository != it.IsCrossRepository {
					continue
				}
				if it.IsCrossRepository && (it.HeadRepositoryOwner.Login == "" || !strings.EqualFold(p.HeadRepositoryOwner.Login, it.HeadRepositoryOwner.Login)) {
					continue
				}
				linked = append(linked, p)
			}
		}
		return &it, linked, nil
	}

	lookups := branchHeadLookups(root, branch, g.owner, gitHubRemoteRepo)

	var forkOwners []string
	forkOwnersLoaded := false
	getForkOwners := func() []string {
		if forkOwnersLoaded {
			return forkOwners
		}
		forkOwnersLoaded = true
		for _, u := range gitops.RemoteURLs(root) {
			if o, _, ok := ownerRepo(gitHubRepo(u.URL)); ok && !strings.EqualFold(o, g.owner) && !hasOwner(forkOwners, o) {
				forkOwners = append(forkOwners, o)
			}
		}
		return forkOwners
	}

	var viewerLogin string
	viewerLoaded := false
	getViewer := func() string {
		if !viewerLoaded {
			viewerLoaded = true
			viewerLogin = g.viewer(ctx)
		}
		return viewerLogin
	}

	tracked := trackedLookup(root, g.owner, gitHubRemoteOwner, gitops.RemoteTrackingRemotes)

	// linkedTo says pr is of the branch as pick would take it, were it the
	// only one: of the owner configured for head, else of this
	// repository, or of a fork tracked, configured or the viewer's.
	linkedTo := func(pr item, head, explicitOwner string) bool {
		owner := pr.HeadRepositoryOwner.Login
		switch {
		case explicitOwner != "" && !strings.EqualFold(explicitOwner, g.owner):
			return strings.EqualFold(owner, explicitOwner)
		case explicitOwner != "" || !pr.IsCrossRepository:
			return !pr.IsCrossRepository
		}
		if forks, _ := tracked(head); hasOwner(forks, owner) || hasOwner(getForkOwners(), owner) {
			return true
		}
		viewer := getViewer()
		return viewer != "" && strings.EqualFold(owner, viewer)
	}

	pick := func(pool []item, head, explicitOwner string) *item {
		if len(pool) == 0 {
			return nil
		}
		if explicitOwner != "" {
			if !strings.EqualFold(explicitOwner, g.owner) {
				for i := range pool {
					if strings.EqualFold(pool[i].HeadRepositoryOwner.Login, explicitOwner) {
						return &pool[i]
					}
				}
				return nil
			}
			for i := range pool {
				if !pool[i].IsCrossRepository {
					return &pool[i]
				}
			}
			return nil
		}

		// Prefer remotes that locally have refs/remotes/<remote>/<head>.
		trackedForkOwners, trackedSameRepo := tracked(head)
		if len(trackedForkOwners) > 0 {
			for i := range pool {
				if pool[i].IsCrossRepository && hasOwner(trackedForkOwners, pool[i].HeadRepositoryOwner.Login) {
					return &pool[i]
				}
			}
		}
		if trackedSameRepo {
			for i := range pool {
				if !pool[i].IsCrossRepository {
					return &pool[i]
				}
			}
		}

		// Same-repository pull requests before inferred fork matches.
		for i := range pool {
			if !pool[i].IsCrossRepository {
				return &pool[i]
			}
		}

		// Configured non-base GitHub remotes (e.g. a fork remote pushed without -u).
		if forks := getForkOwners(); len(forks) > 0 {
			for i := range pool {
				if pool[i].IsCrossRepository && hasOwner(forks, pool[i].HeadRepositoryOwner.Login) {
					return &pool[i]
				}
			}
		}

		// Fall back to the authenticated viewer's own fork PRs, never a stranger's.
		hasCross := false
		for i := range pool {
			if pool[i].IsCrossRepository {
				hasCross = true
				break
			}
		}
		if hasCross {
			if viewer := getViewer(); viewer != "" {
				for i := range pool {
					if pool[i].IsCrossRepository && strings.EqualFold(pool[i].HeadRepositoryOwner.Login, viewer) {
						return &pool[i]
					}
				}
			}
		}
		return nil
	}

	for _, cand := range lookups {
		prs, err := g.fetchBranchPRs(ctx, cand.head)
		if err != nil {
			return nil, nil, err
		}
		var openPRs, otherPRs []item
		for _, pr := range prs {
			if pr.HeadRefName != cand.head {
				continue
			}
			if pr.State == "OPEN" {
				openPRs = append(openPRs, pr)
			} else {
				otherPRs = append(otherPRs, pr)
			}
		}
		matched := pick(openPRs, cand.head, cand.explicitOwner)
		if matched == nil {
			matched = pick(otherPRs, cand.head, cand.explicitOwner)
		}
		if matched == nil {
			continue
		}
		pr := *matched
		var linked []item
		if all {
			for _, p := range slices.Concat(openPRs, otherPRs) {
				if linkedTo(p, cand.head, cand.explicitOwner) {
					linked = append(linked, p)
				}
			}
		}
		return &pr, linked, nil
	}
	return nil, nil, nil
}

// pullRef is the number of a pull request's head ref, refs/pull/n/head.
func pullRef(ref string) (int64, bool) {
	rest, ok := strings.CutPrefix(ref, "refs/pull/")
	if !ok {
		return 0, false
	}
	num, ok := strings.CutSuffix(rest, "/head")
	n, err := strconv.ParseInt(num, 10, 64)
	return n, ok && err == nil && n > 0
}

// lineComments are a pull request's review comments on lines of its
// change, the latest that one page of the API's holds.
func (g *github) lineComments(ctx context.Context, n int64) ([]*protocol.ForgeComment, error) {
	var list []struct {
		User        user      `json:"user"`
		Association string    `json:"author_association"`
		Body        string    `json:"body"`
		Path        string    `json:"path"`
		Line        int64     `json:"line"`
		CreatedAt   time.Time `json:"created_at"`
	}
	if err := g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/pulls/%d/comments?sort=created&direction=desc&per_page=100", n)), nil, &list); err != nil {
		return nil, err
	}
	var cs []*protocol.ForgeComment
	for _, c := range slices.Backward(list) {
		cs = append(cs, &protocol.ForgeComment{Author: c.User.Login, Body: c.Body, Time: protocol.Time(c.CreatedAt), Path: c.Path, Line: c.Line,
			Association: c.Association, Bot: c.User.bot()})
	}
	return cs, nil
}

// viewerFor is how long the account a token reads as is kept.
const viewerFor = 10 * time.Minute

var viewers struct {
	sync.Mutex
	login string
	at    time.Time
}

// viewer is the GitHub account the node reads as, "" when GitHub does not
// tell, kept viewerFor.
func (g *github) viewer(ctx context.Context) string {
	viewers.Lock()
	login, at := viewers.login, viewers.at
	viewers.Unlock()
	if login != "" && time.Since(at) < viewerFor {
		return login
	}
	var data struct {
		Viewer user `json:"viewer"`
	}
	if err := g.graphql(ctx, `query { viewer { login } }`, nil, &data); err != nil || data.Viewer.Login == "" {
		return ""
	}
	viewers.Lock()
	viewers.login, viewers.at = data.Viewer.Login, time.Now()
	viewers.Unlock()
	return data.Viewer.Login
}

// proto is a pull request or an issue as a list shows it.
func (it item) proto(kind string) *protocol.ForgeItem {
	checks := it.checks()
	commentsCount := it.CommentCount.TotalCount
	if commentsCount == 0 {
		commentsCount = it.Comments.TotalCount
	}
	p := &protocol.ForgeItem{
		Kind: kind, Number: it.Number, Title: it.Title, Author: it.Author.Login, State: it.State, Url: it.URL,
		Updated: protocol.Time(it.UpdatedAt), Draft: it.IsDraft, Head: it.HeadRefName, Base: it.BaseRefName, HeadOid: it.HeadRefOid,
		Checks: rollup(checks), Fork: it.IsCrossRepository, Association: it.Association,
		Review: it.ReviewDecision, HeadOwner: it.HeadRepositoryOwner.Login,
		CommentsCount: commentsCount,
	}
	for _, l := range it.Labels.Nodes {
		if l.Name == "" {
			continue
		}
		p.Labels = append(p.Labels, l.Name)
		if c := normalizeLabelColor(l.Color); c != "" {
			if p.LabelColors == nil {
				p.LabelColors = make(map[string]string)
			}
			p.LabelColors[l.Name] = c
		}
	}
	for _, a := range it.Assignees.Nodes {
		if login := strings.TrimSpace(a.Login); login != "" {
			p.Assignees = append(p.Assignees, login)
		}
	}
	return p
}

// Runs.

// run is a workflow run of Actions.
type run struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"` // its workflow's
	Title      string    `json:"display_title"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	URL        string    `json:"html_url"`
	UpdatedAt  time.Time `json:"updated_at"`
	StartedAt  time.Time `json:"run_started_at"`
	Actor      user      `json:"actor"` // who started it
	HeadBranch string    `json:"head_branch"`
	HeadSha    string    `json:"head_sha"`
	Event      string    `json:"event"`
	// The repository the run is of, and the one its branch is in: a
	// fork's, for a fork's pull request.
	Repository     runRepo `json:"repository"`
	HeadRepository runRepo `json:"head_repository"`
}

type runRepo struct {
	FullName string `json:"full_name"`
}

// job is a job of a run, with its steps.
type job struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	URL         string    `json:"html_url"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	Steps       []step    `json:"steps"`
}

type step struct {
	Name        string    `json:"name"`
	Number      int64     `json:"number"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

func (r run) proto() *protocol.ForgeItem {
	return &protocol.ForgeItem{
		Kind: protocol.ForgeRuns, Number: r.ID, Title: r.Title, Author: r.Actor.Login, State: r.Status, Checks: r.Conclusion, Url: r.URL,
		Updated: protocol.Time(r.UpdatedAt), Head: r.HeadBranch, HeadOid: r.HeadSha, Workflow: r.Name, Event: r.Event,
		Fork:    r.Repository.FullName != "" && !strings.EqualFold(r.HeadRepository.FullName, r.Repository.FullName),
		Started: protocol.Time(r.StartedAt),
	}
}

// proto is a run's job as a run shows it, with its steps and times.
func (j job) proto() *protocol.ForgeCheck {
	c := check{Name: j.Name, Status: j.Status, Conclusion: j.Conclusion, URL: j.URL}.proto()
	c.Started, c.Completed = protocol.Time(j.StartedAt), protocol.Time(j.CompletedAt)
	for _, st := range j.Steps {
		c.Steps = append(c.Steps, &protocol.ForgeStep{
			Name: st.Name, Status: strings.ToLower(st.Status), Conclusion: strings.ToLower(st.Conclusion),
			Started: protocol.Time(st.StartedAt), Completed: protocol.Time(st.CompletedAt),
		})
	}
	return c
}

func (g *github) listRuns(ctx context.Context, branch string, limit int) (*protocol.ForgeItems, error) {
	reply := &protocol.ForgeItems{}
	for page := 1; len(reply.Items) < limit && page <= maxPages; page++ {
		path := fmt.Sprintf("/actions/runs?per_page=%d&page=%d", min(limit, 100), page)
		if branch != "" {
			path += "&branch=" + url.QueryEscape(branch)
		}
		var runs struct {
			Runs []run `json:"workflow_runs"`
		}
		if err := g.rest(ctx, http.MethodGet, g.path(path), nil, &runs); err != nil {
			return nil, err
		}
		for _, r := range runs.Runs[:min(len(runs.Runs), limit-len(reply.Items))] {
			reply.Items = append(reply.Items, r.proto())
		}
		if len(runs.Runs) < min(limit, 100) {
			break
		}
	}
	return reply, nil
}

// jobs are run n's jobs, of its latest attempt.
func (g *github) jobs(ctx context.Context, n int64) ([]job, error) {
	var jobs struct {
		Jobs []job `json:"jobs"`
	}
	err := g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/actions/runs/%d/jobs?per_page=100", n)), nil, &jobs)
	return jobs.Jobs, err
}

func (g *github) viewRun(ctx context.Context, n int64) (*protocol.ForgeDetail, error) {
	var r run
	var jobs []job
	if err := all(
		func() error { return g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/actions/runs/%d", n)), nil, &r) },
		func() (err error) { jobs, err = g.jobs(ctx, n); return err },
	); err != nil {
		return nil, err
	}
	d := &protocol.ForgeDetail{Item: r.proto()}
	for _, j := range jobs {
		d.Checks = append(d.Checks, j.proto())
	}
	return d, nil
}

func (g *github) listReleases(ctx context.Context, limit int) (*protocol.ForgeItems, error) {
	reply := &protocol.ForgeItems{}
	perPage := min(limit, 100)
	for page := 1; len(reply.Items) < limit && page <= maxPages; page++ {
		var rels []release
		if err := g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/releases?per_page=%d&page=%d", perPage, page)), nil, &rels); err != nil {
			return nil, err
		}
		for _, rel := range rels[:min(len(rels), limit-len(reply.Items))] {
			reply.Items = append(reply.Items, rel.proto(false))
		}
		if len(rels) < perPage {
			break
		}
	}
	markLatestRelease(reply.Items)
	return reply, nil
}

func (g *github) viewRelease(ctx context.Context, n int64) (*protocol.ForgeDetail, error) {
	var rel, latest release
	if err := all(
		func() error { return g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/releases/%d", n)), nil, &rel) },
		func() error {
			_ = g.rest(ctx, http.MethodGet, g.path("/releases/latest"), nil, &latest)
			return nil
		},
	); err != nil {
		return nil, err
	}
	return rel.detail(latest.ID != 0 && latest.ID == rel.ID), nil
}

// state is a check's status and conclusion, a commit status's state read
// as both.
func (c check) state() (status, conclusion string) {
	switch c.State {
	case "":
		return strings.ToLower(c.Status), strings.ToLower(c.Conclusion)
	case "PENDING", "EXPECTED":
		return "in_progress", ""
	}
	return "completed", strings.ToLower(c.State)
}

// proto is a check, or a job, as a front-end shows it.
func (c check) proto() *protocol.ForgeCheck {
	status, conclusion := c.state()
	return &protocol.ForgeCheck{
		Name: cmp.Or(c.Name, c.Context), Workflow: c.Workflow, Status: status, Conclusion: conclusion,
		Url: cmp.Or(c.DetailsURL, c.TargetURL, c.URL),
	}
}

// rollup is a pull request's checks summed up: failure if any failed,
// else pending if any is not done, else success; "" with none.
func rollup(checks []check) string {
	if len(checks) == 0 {
		return ""
	}
	out := "success"
	for _, c := range checks {
		switch status, conclusion := c.state(); {
		case protocol.Failed(conclusion):
			return "failure"
		case status != "completed":
			out = "pending"
		}
	}
	return out
}

// changeStatus is a pull request file's change type as a GitFile's status:
// GitHub's, ADDED, or Gitea's, added.
func changeStatus(t string) string {
	switch strings.ToUpper(t) {
	case "ADDED":
		return protocol.GitAdded
	case "DELETED":
		return protocol.GitDeleted
	case "RENAMED":
		return protocol.GitRenamed
	}
	return protocol.GitModified
}
