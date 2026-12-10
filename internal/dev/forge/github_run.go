package forge

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// run acts through the API, and replies as gh printed it to a pipe: a
// comment's address, a run's failed logs, nothing for the rest.
func (g *github) run(ctx context.Context, r *protocol.ForgeRun) (string, error) {
	root, n := r.GetRoot(), r.GetNumber()
	switch r.GetOp() {
	case protocol.ForgeOpCheckout:
		return g.checkout(ctx, root, n)
	case protocol.ForgeOpFetchPR:
		pr, err := g.fetchHead(ctx, root, n)
		return pr.Head.SHA, err
	case protocol.ForgeOpComment:
		var c struct {
			URL string `json:"html_url"`
		}
		err := g.rest(ctx, http.MethodPost, g.path(fmt.Sprintf("/issues/%d/comments", n)), map[string]string{"body": r.GetBody()}, &c)
		return c.URL, err
	case protocol.ForgeOpReview:
		review := map[string]string{"event": map[string]string{"approve": "APPROVE", "request_changes": "REQUEST_CHANGES", "comment": "COMMENT"}[r.GetReview()]}
		if body := r.GetBody(); body != "" {
			review["body"] = body
		}
		return "", g.rest(ctx, http.MethodPost, g.path(fmt.Sprintf("/pulls/%d/reviews", n)), review, nil)
	case protocol.ForgeOpRerun:
		path := fmt.Sprintf("/actions/runs/%d/rerun", n)
		if r.GetFailed() {
			path = fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", n)
		}
		return "", g.rest(ctx, http.MethodPost, g.path(path), nil, nil)
	case protocol.ForgeOpCancel:
		return "", g.rest(ctx, http.MethodPost, g.path(fmt.Sprintf("/actions/runs/%d/cancel", n)), nil, nil)
	case protocol.ForgeOpFailedLogs:
		return g.failedLogs(ctx, n)
	case protocol.ForgeOpViewed, protocol.ForgeOpUnviewed:
		return "", g.markViewed(ctx, n, r.GetPaths(), r.GetOp() == protocol.ForgeOpViewed)
	case protocol.ForgeOpBase:
		return "", g.rest(ctx, http.MethodPatch, g.path(fmt.Sprintf("/pulls/%d", n)), map[string]string{"base": r.GetBase()}, nil)
	case protocol.ForgeOpMerge:
		var m struct {
			Message string `json:"message"`
		}
		body := map[string]string{"merge_method": r.GetMethod()}
		if h := r.GetHeads(); len(h) == 1 {
			body["sha"] = h[0] // refused if the head has moved since
		}
		err := g.rest(ctx, http.MethodPut, g.path(fmt.Sprintf("/pulls/%d/merge", n)), body, &m)
		return m.Message, err
	case protocol.ForgeOpDiff:
		return g.diff(ctx, root, n)
	case protocol.ForgeOpCreateRelease:
		body := map[string]any{
			"tag_name":               r.GetTag(),
			"draft":                  r.GetDraft(),
			"prerelease":             r.GetPrerelease(),
			"generate_release_notes": r.GetGenerateNotes(),
		}
		if target := r.GetBase(); target != "" {
			body["target_commitish"] = target
		}
		if name := r.GetTitle(); name != "" {
			body["name"] = name
		}
		if notes := r.GetBody(); notes != "" {
			body["body"] = notes
		}
		var rel release
		err := g.rest(ctx, http.MethodPost, g.path("/releases"), body, &rel)
		return cmp.Or(rel.HTMLURL, rel.TagName), err
	case protocol.ForgeOpDeleteRelease:
		return "", g.rest(ctx, http.MethodDelete, g.path(fmt.Sprintf("/releases/%d", n)), nil, nil)
	case protocol.ForgeOpCreateIssue:
		body := map[string]any{
			"title": strings.TrimSpace(r.GetTitle()),
		}
		if b := r.GetBody(); b != "" {
			body["body"] = b
		}
		if labels := cleanForgeNames(r.GetLabels()); len(labels) > 0 {
			body["labels"] = labels
		}
		if assignees := cleanForgeNames(r.GetAssignees()); len(assignees) > 0 {
			body["assignees"] = assignees
		}
		var created struct {
			Number  int64  `json:"number"`
			HTMLURL string `json:"html_url"`
		}
		err := g.rest(ctx, http.MethodPost, g.path("/issues"), body, &created)
		if err != nil {
			return "", err
		}
		return cmp.Or(created.HTMLURL, fmt.Sprintf("#%d", created.Number)), nil
	case protocol.ForgeOpPRDraft:
		return "", g.setPRDraft(ctx, n, r.GetDraft())
	case protocol.ForgeOpPREdit:
		return "", g.editPR(ctx, n, r)
	}
	return "", fmt.Errorf("unknown forge operation %q", r.GetOp())
}

// prNodeID looks up pull request n's GraphQL global node ID.
func (g *github) prNodeID(ctx context.Context, n int64) (string, error) {
	var pr struct {
		Repository struct {
			PullRequest *struct {
				ID string `json:"id"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	err := g.graphql(ctx, `query($owner: String!, $repo: String!, $n: Int!) {
		repository(owner: $owner, name: $repo) { pullRequest(number: $n) { id } }
	}`, map[string]any{"owner": g.owner, "repo": g.repo, "n": n}, &pr)
	if err != nil {
		return "", err
	}
	if pr.Repository.PullRequest == nil || pr.Repository.PullRequest.ID == "" {
		return "", fmt.Errorf("no pull request numbered %d", n)
	}
	return pr.Repository.PullRequest.ID, nil
}

// setPRDraft converts pull request n to a draft or marks it ready for review.
func (g *github) setPRDraft(ctx context.Context, n int64, draft bool) error {
	id, err := g.prNodeID(ctx, n)
	if err != nil {
		return err
	}
	mutation := "markPullRequestReadyForReview"
	if draft {
		mutation = "convertPullRequestToDraft"
	}
	var out map[string]any
	return g.graphql(ctx, `mutation($id: ID!) { `+mutation+`(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`,
		map[string]any{"id": id}, &out)
}

// editPR updates pull request n's title, body, and/or labels.
func (g *github) editPR(ctx context.Context, n int64, r *protocol.ForgeRun) error {
	title := strings.TrimSpace(r.GetTitle())
	bodyText := r.GetBody()
	if title != "" || bodyText != "" {
		payload := map[string]string{}
		if title != "" {
			payload["title"] = title
		}
		payload["body"] = bodyText
		if err := g.rest(ctx, http.MethodPatch, g.path(fmt.Sprintf("/pulls/%d", n)), payload, nil); err != nil {
			return err
		}
	}
	if r.GetUpdateLabels() || len(r.GetLabels()) > 0 {
		labels := cleanForgeNames(r.GetLabels())
		if labels == nil {
			labels = []string{}
		}
		if err := g.rest(ctx, http.MethodPut, g.path(fmt.Sprintf("/issues/%d/labels", n)), map[string]any{"labels": labels}, nil); err != nil {
			return err
		}
	}
	return nil
}

// markViewed marks paths of pull request n viewed by the reader, or not,
// as GitHub's "Viewed" box of a file does: in one request, a mutation of
// each path's.
func (g *github) markViewed(ctx context.Context, n int64, paths []string, viewed bool) error {
	id, err := g.prNodeID(ctx, n)
	if err != nil {
		return err
	}
	mutation := "markFileAsViewed"
	if !viewed {
		mutation = "unmarkFileAsViewed"
	}
	vars := map[string]any{"id": id}
	var params, fields strings.Builder
	params.WriteString("$id: ID!")
	for i, p := range paths {
		vars[fmt.Sprintf("p%d", i)] = p
		fmt.Fprintf(&params, ", $p%d: String!", i)
		fmt.Fprintf(&fields, " m%d: %s(input: {pullRequestId: $id, path: $p%d}) { clientMutationId }", i, mutation, i)
	}
	var out map[string]any
	return g.graphql(ctx, "mutation("+params.String()+") {"+fields.String()+" }", vars, &out)
}

// pull is a pull request as the REST API gives it.
type pull struct {
	URL  string `json:"html_url"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
			Owner    user   `json:"owner"`
		} `json:"repo"` // nil when the fork is gone
	} `json:"head"`
	Base struct {
		Repo struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repo"`
	} `json:"base"`
	MaintainerCanModify bool `json:"maintainer_can_modify"`
}

// cross reports whether the pull request is from another repository's
// branch, a fork's.
func (g *github) cross(pr pull) bool {
	return pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, g.full())
}

// fetchHead fetches pull request n's head, refs/pull/n/head, from this
// repository, unless it is here already, and returns the pull request.
func (g *github) fetchHead(ctx context.Context, root string, n int64) (pull, error) {
	var pr pull
	if err := g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/pulls/%d", n)), nil, &pr); err != nil {
		return pr, err
	}
	if pr.Head.SHA == "" {
		return pr, fmt.Errorf("cannot read pull request #%d's head", n)
	}
	if _, err := gitops.Git(ctx, root, "cat-file", "-e", pr.Head.SHA+"^{commit}"); err == nil {
		return pr, nil
	}
	_, fetch := remoteOf(root, g.full())
	_, err := gitops.Git(ctx, root, "fetch", "--no-tags", fetch, fmt.Sprintf("refs/pull/%d/head", n))
	return pr, err
}

// checkout checks out a pull request's branch, as gh pr checkout does. One
// of this repository's, with a remote here, is fetched from it and
// tracked. A fork's is fetched as refs/pull/n/head onto a branch of its
// name, its owner's before it when it is the default branch's, which pulls
// from there.
func (g *github) checkout(ctx context.Context, root string, n int64) (string, error) {
	var pr pull
	if err := g.rest(ctx, http.MethodGet, g.path(fmt.Sprintf("/pulls/%d", n)), nil, &pr); err != nil {
		return "", err
	}
	branch := pr.Head.Ref
	if strings.HasPrefix(branch, "-") || branch == "" {
		return "", fmt.Errorf("pull request #%d's branch %q cannot be checked out", n, branch)
	}
	remote, fetch := remoteOf(root, g.full())
	if remote != "" && !g.cross(pr) {
		tracking := remote + "/" + branch
		if _, err := gitops.Git(ctx, root, "fetch", "--no-tags", remote, "+refs/heads/"+branch+":refs/remotes/"+tracking); err != nil {
			return "", err
		}
		if _, err := gitops.Git(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
			return gitops.Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpTrack, Branch: tracking})
		}
		return checkoutAt(ctx, root, branch, "refs/remotes/"+tracking)
	}
	if g.cross(pr) && branch == pr.Base.Repo.DefaultBranch && pr.Head.Repo != nil {
		branch = pr.Head.Repo.Owner.Login + "/" + branch
	}
	ref := fmt.Sprintf("refs/pull/%d/head", n)
	if _, err := gitops.Git(ctx, root, "fetch", "--no-tags", fetch, ref); err != nil {
		return "", err
	}
	out, err := checkoutAt(ctx, root, branch, pr.Head.SHA)
	if err != nil {
		return out, err
	}
	upstream := remote
	if upstream == "" {
		upstream = fetch
	}
	if _, err := gitops.Git(ctx, root, "config", "branch."+branch+".remote", upstream); err != nil {
		return out, err
	}
	_, err = gitops.Git(ctx, root, "config", "branch."+branch+".merge", ref)
	return out, err
}

// checkoutAt checks out branch at commit: made there when it is not here,
// else brought up to it.
func checkoutAt(ctx context.Context, root, branch, commit string) (string, error) {
	if _, err := gitops.Git(ctx, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return gitops.Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpBranch, Branch: branch, Commit: commit})
	}
	if out, err := gitops.Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCheckout, Branch: branch}); err != nil {
		return out, err
	}
	return gitops.Git(ctx, root, "merge", "--ff-only", commit)
}

// failedLogs are the logs of run n's failed steps, as gh run view
// --log-failed prints them: each line after its job's name and its step's.
// A job's log is read whole, and its lines told to their steps by the
// time each began; a failed job's whose steps it cannot tell is given
// whole. Only the end, maxLog of it, is kept.
func (g *github) failedLogs(ctx context.Context, n int64) (string, error) {
	jobs, err := g.jobs(ctx, n)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, j := range jobs {
		if !protocol.Failed(j.Conclusion) {
			continue
		}
		log, err := githubCall(ctx, http.MethodGet, githubAPI+g.path(fmt.Sprintf("/actions/jobs/%d/logs", j.ID)), "", nil)
		if err != nil {
			return "", fmt.Errorf("cannot read the log of %s: %w", j.Name, err)
		}
		writeFailedSteps(&b, j, strings.TrimPrefix(string(log), "\ufeff"))
	}
	out := b.String()
	if len(out) > maxLog {
		out = out[len(out)-maxLog:]
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
	}
	return out, nil
}

// writeFailedSteps writes the lines of job j's log of its failed steps,
// or all of it when no line is told to one.
func writeFailedSteps(b *strings.Builder, j job, log string) {
	steps := slices.Clone(j.Steps)
	slices.SortFunc(steps, func(a, b step) int { return a.StartedAt.Compare(b.StartedAt) })
	var cur *step
	wrote := false
	sc := bufio.NewScanner(strings.NewReader(log))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if stamp, _, ok := strings.Cut(line, " "); ok {
			if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
				t = t.Truncate(time.Second)
				cur = nil
				for i := range steps {
					if !steps[i].StartedAt.IsZero() && !steps[i].StartedAt.After(t) {
						cur = &steps[i]
					}
				}
			}
		}
		if cur != nil && protocol.Failed(cur.Conclusion) {
			fmt.Fprintf(b, "%s\t%s\t%s\n", j.Name, cur.Name, line)
			wrote = true
		}
	}
	if !wrote {
		for line := range strings.Lines(log) {
			fmt.Fprintf(b, "%s\t\t%s", j.Name, line)
		}
		if !strings.HasSuffix(log, "\n") && log != "" {
			b.WriteByte('\n')
		}
	}
}

func (g *github) openPR(ctx context.Context, root, branch, base, title, body string, draft bool) (string, error) {
	if _, err := githubToken(ctx); err != nil {
		return "", err // before the push, which would be left without its pull request
	}
	if base == "" {
		var repo struct {
			DefaultBranch string `json:"default_branch"`
		}
		if err := g.rest(ctx, http.MethodGet, g.path(""), nil, &repo); err != nil {
			return "", err
		}
		base = repo.DefaultBranch
	}
	if strings.TrimSpace(title) == "" {
		remote, _ := remoteOf(root, g.full())
		if remote == "" {
			remote = "origin"
		}
		title, body = fill(ctx, root, branch, remote+"/"+base)
	}
	if pushed, err := push(ctx, root); err != nil {
		return pushed, err
	}
	// The branch as GitHub names it: owner:branch when it was pushed to
	// another repository, a fork, than this one.
	head := branch
	if merge := gitops.Config(root, "branch", branch, "merge"); strings.HasPrefix(merge, "refs/heads/") {
		head = strings.TrimPrefix(merge, "refs/heads/")
	}
	if remote := gitops.Config(root, "branch", branch, "remote"); remote != "" {
		u := remote
		if !strings.Contains(remote, ":") {
			u = gitops.Config(root, "remote", remote, "url")
		}
		if owner, _, ok := ownerRepo(gitHubRepo(u)); ok && !strings.EqualFold(owner, g.owner) {
			head = owner + ":" + head
		}
	}
	var pr pull
	err := g.rest(ctx, http.MethodPost, g.path("/pulls"), map[string]any{"head": head, "base": base, "title": title, "body": body, "draft": draft}, &pr)
	return pr.URL, err
}

// fill is a pull request's title and body from the commits of branch
// since base, as gh's --fill makes them: one commit's message, or the
// branch's name over their subjects.
func fill(ctx context.Context, root, branch, base string) (title, body string) {
	log, err := gitops.Git(ctx, root, "log", "--format=%s%x1f%b%x1e", "--reverse", base+"..HEAD")
	if err != nil {
		log, _ = gitops.Git(ctx, root, "log", "-1", "--format=%s%x1f%b%x1e")
	}
	var subjects []string
	for c := range strings.SplitSeq(strings.TrimSpace(log), "\x1e") {
		subject, b, _ := strings.Cut(strings.TrimSpace(c), "\x1f")
		if subject == "" {
			continue
		}
		subjects = append(subjects, subject)
		title, body = subject, strings.TrimSpace(b)
	}
	if len(subjects) > 1 {
		title, body = branch, "- "+strings.Join(subjects, "\n- ")
	}
	return title, body
}
