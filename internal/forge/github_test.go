package forge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/gitstat"
	"github.com/ironpark/mako/internal/protocol"
)

// A GitHub repository is found as gh finds it: the remote set-default
// chose, else upstream before origin, else one pushed to.
func TestGitHubOf(t *testing.T) {
	git := func(root string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	repo := func(t *testing.T) string {
		root := t.TempDir()
		git(root, "init", "-q")
		return root
	}
	root := repo(t)
	git(root, "remote", "add", "origin", "git@github.com:me/fork.git")
	git(root, "remote", "add", "upstream", "https://github.com/them/app.git")
	if g := gitHubOf(root); g == nil || g.full() != "them/app" {
		t.Errorf("upstream first: %v", g)
	}
	git(root, "config", "remote.origin.gh-resolved", "base")
	if g := gitHubOf(root); g == nil || g.full() != "me/fork" {
		t.Errorf("set-default: %v", g)
	}

	root = repo(t)
	git(root, "remote", "add", "origin", "https://git.example.com/me/app.git")
	git(root, "remote", "set-url", "--add", "--push", "origin", "git@github.com:me/app.git")
	if g := gitHubOf(root); g == nil || g.full() != "me/app" {
		t.Errorf("pushed to: %v", g)
	}
	if remote, u := remoteOf(root, "me/app"); remote != "" || u != "git@github.com:me/app.git" {
		t.Errorf("remoteOf = %q %q", remote, u)
	}
	if g := gitHubOf(repo(t)); g != nil {
		t.Errorf("no remote: %v", g)
	}
}

// A job's log is told to its steps by the time each began, and only a
// failed one's is written.
func TestWriteFailedSteps(t *testing.T) {
	at := func(s string) time.Time { tm, _ := time.Parse(time.RFC3339, s); return tm }
	j := job{Name: "build", Steps: []step{
		{Name: "Set up", Conclusion: "success", StartedAt: at("2026-01-01T00:00:00Z")},
		{Name: "Test", Conclusion: "failure", StartedAt: at("2026-01-01T00:00:05Z")},
		{Name: "Post", Conclusion: "success", StartedAt: at("2026-01-01T00:00:09Z")},
	}}
	log := "2026-01-01T00:00:01.5Z setting up\n" +
		"2026-01-01T00:00:05.1Z go test\n" +
		"  a line without a stamp\n" +
		"2026-01-01T00:00:08.9Z FAIL\n" +
		"2026-01-01T00:00:09.2Z cleaning up\n"
	var b strings.Builder
	writeFailedSteps(&b, j, log)
	want := "build\tTest\t2026-01-01T00:00:05.1Z go test\n" +
		"build\tTest\t  a line without a stamp\n" +
		"build\tTest\t2026-01-01T00:00:08.9Z FAIL\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}

	b.Reset()
	writeFailedSteps(&b, job{Name: "x"}, "one\ntwo")
	if b.String() != "x\t\tone\nx\t\ttwo\n" {
		t.Errorf("whole: %q", b.String())
	}
}

func TestPullRef(t *testing.T) {
	if n, ok := pullRef("refs/pull/12/head"); !ok || n != 12 {
		t.Errorf("%d %v", n, ok)
	}
	for _, r := range []string{"refs/heads/main", "refs/pull/x/head", "refs/pull/3/merge", ""} {
		if _, ok := pullRef(r); ok {
			t.Errorf("%q read as a pull request", r)
		}
	}
}

func TestBranchHeadLookupsUpstreamDefaultAndStackedFork(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	runGit(repo, "remote", "add", "origin", "https://github.com/me/mako.git")
	runGit(repo, "remote", "add", "upstream", "https://github.com/upstream-org/mako.git")
	headSHA := runGit(repo, "rev-parse", "HEAD")

	// Fork-as-origin with non-main default branch defined on upstream/HEAD -> develop.
	runGit(repo, "update-ref", "refs/remotes/upstream/develop", headSHA)
	runGit(repo, "symbolic-ref", "refs/remotes/upstream/HEAD", "refs/remotes/upstream/develop")
	runGit(repo, "update-ref", "refs/remotes/origin/develop", headSHA)

	wtFromForkDevelop := filepath.Join(t.TempDir(), "wt-develop")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/from-develop", wtFromForkDevelop, "origin/develop")

	if !isRemoteDefaultBranch(wtFromForkDevelop, "origin", "develop") {
		t.Fatal("isRemoteDefaultBranch(origin, develop) = false, want true via upstream/HEAD")
	}
	if got, want := branchHeadLookups(wtFromForkDevelop, "feat/from-develop", "upstream-org", gitHubRemoteOwner),
		[]headLookup{{head: "feat/from-develop", explicitOwner: ""}}; !slices.Equal(got, want) {
		t.Fatalf("upstream/HEAD develop lookups = %+v, want %+v", got, want)
	}

	// Stacked fork branch feat/part2 tracking origin/feat/part1 where feat/part2
	// has been pushed (refs/remotes/origin/feat/part2 exists).
	runGit(repo, "update-ref", "refs/remotes/origin/feat/part1", headSHA)
	runGit(repo, "update-ref", "refs/remotes/origin/feat/part2", headSHA)
	wtStacked := filepath.Join(t.TempDir(), "wt-stacked")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/part2", wtStacked, "origin/feat/part1")

	if got, want := branchHeadLookups(wtStacked, "feat/part2", "upstream-org", gitHubRemoteOwner),
		[]headLookup{
			{head: "feat/part2", explicitOwner: "me"},
			{head: "feat/part1", explicitOwner: "me"},
		}; !slices.Equal(got, want) {
		t.Fatalf("stacked fork lookups = %+v, want %+v", got, want)
	}

	// Finding 3: when the tracked remote HAS its own HEAD (fork/HEAD -> trunk),
	// do not fall back to upstream/HEAD (develop): fork/develop is not treated
	// as a default branch.
	runGit(repo, "remote", "add", "fork", "https://github.com/me/mako.git")
	runGit(repo, "update-ref", "refs/remotes/fork/trunk", headSHA)
	runGit(repo, "symbolic-ref", "refs/remotes/fork/HEAD", "refs/remotes/fork/trunk")
	runGit(repo, "update-ref", "refs/remotes/fork/develop", headSHA)
	wtForkDevelop := filepath.Join(t.TempDir(), "wt-fork-develop")
	runGit(repo, "worktree", "add", "-q", "-b", "alias-dev", wtForkDevelop, "fork/develop")
	if isRemoteDefaultBranch(wtForkDevelop, "fork", "develop") {
		t.Fatal("isRemoteDefaultBranch(fork, develop) = true, want false when fork/HEAD -> trunk")
	}
	if !isRemoteDefaultBranch(wtForkDevelop, "fork", "trunk") {
		t.Fatal("isRemoteDefaultBranch(fork, trunk) = false, want true via fork/HEAD")
	}
	if got, want := branchHeadLookups(wtForkDevelop, "alias-dev", "upstream-org", gitHubRemoteOwner),
		[]headLookup{
			{head: "develop", explicitOwner: "me"},
			{head: "alias-dev", explicitOwner: ""},
		}; !slices.Equal(got, want) {
		t.Fatalf("fork/develop with fork/HEAD->trunk lookups = %+v, want %+v", got, want)
	}

	// Finding 4a: branch tracked ONLY on upstream (base repo) must NOT shadow
	// the explicitly configured fork merge branch.
	runGit(repo, "update-ref", "refs/remotes/upstream/base-tracked-alias", headSHA)
	wtBaseTracked := filepath.Join(t.TempDir(), "wt-base-tracked")
	runGit(repo, "worktree", "add", "-q", "-b", "base-tracked-alias", wtBaseTracked, "origin/feat/part1")
	if got, want := branchHeadLookups(wtBaseTracked, "base-tracked-alias", "upstream-org", gitHubRemoteOwner),
		[]headLookup{
			{head: "feat/part1", explicitOwner: "me"},
			{head: "base-tracked-alias", explicitOwner: ""},
		}; !slices.Equal(got, want) {
		t.Fatalf("base-tracked alias lookups = %+v, want %+v", got, want)
	}

	// Unpushed renamed local branch tracking origin/feat/part1 still prefers feat/part1.
	wtRenamed := filepath.Join(t.TempDir(), "wt-renamed")
	runGit(repo, "worktree", "add", "-q", "-b", "local-part1", wtRenamed, "origin/feat/part1")
	if got, want := branchHeadLookups(wtRenamed, "local-part1", "upstream-org", gitHubRemoteOwner),
		[]headLookup{
			{head: "feat/part1", explicitOwner: "me"},
			{head: "local-part1", explicitOwner: ""},
		}; !slices.Equal(got, want) {
		t.Fatalf("unpushed renamed fork lookups = %+v, want %+v", got, want)
	}

	// Finding 4b: remote.pushDefault pointing at the same fork preserves the
	// (mergeBranch, mergeOwner) fallback when the renamed local branch has no PR.
	wtPushDefault := filepath.Join(t.TempDir(), "wt-push-default")
	runGit(repo, "worktree", "add", "-q", "-b", "renamed-with-pushdefault", wtPushDefault, "origin/feat/part1")
	runGit(repo, "config", "extensions.worktreeConfig", "true")
	runGit(wtPushDefault, "config", "--worktree", "remote.pushDefault", "origin")
	if got, want := branchHeadLookups(wtPushDefault, "renamed-with-pushdefault", "upstream-org", gitHubRemoteOwner),
		[]headLookup{
			{head: "renamed-with-pushdefault", explicitOwner: "me"},
			{head: "feat/part1", explicitOwner: "me"},
		}; !slices.Equal(got, want) {
		t.Fatalf("pushDefault renamed fork lookups = %+v, want %+v", got, want)
	}

	// End-to-end PR detection verifies all scenarios.
	api := &fakeBranchPRAPI{
		viewer: "me",
		byHead: map[string][]item{
			"develop":            {prItem(100, "develop", "OPEN", "me", true)},
			"feat/from-develop":  {prItem(101, "feat/from-develop", "OPEN", "me", true)},
			"feat/part1":         {prItem(201, "feat/part1", "OPEN", "me", true)},
			"feat/part2":         {prItem(202, "feat/part2", "OPEN", "me", true)},
			"base-tracked-alias": {prItem(301, "base-tracked-alias", "OPEN", "upstream-org", false)},
		},
	}
	setupFakeGitHub(t, api)

	for _, tc := range []struct {
		name    string
		root    string
		wantNum int64
	}{
		{name: "upstream_head_develop", root: wtFromForkDevelop, wantNum: 101},
		{name: "fork_head_trunk_tracks_develop", root: wtForkDevelop, wantNum: 100},
		{name: "stacked_fork_part2", root: wtStacked, wantNum: 202},
		{name: "base_tracked_alias_keeps_fork_pr", root: wtBaseTracked, wantNum: 201},
		{name: "unpushed_renamed_fork_part1", root: wtRenamed, wantNum: 201},
		{name: "push_default_falls_back_to_merge_branch", root: wtPushDefault, wantNum: 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := List(t.Context(), &protocol.ForgeList{Root: tc.root, Kind: protocol.ForgePR, Current: true})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if !res.GetBranchMatched() {
				t.Fatal("expected BranchMatched = true")
			}
			if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != tc.wantNum {
				t.Fatalf("got items %+v, want #%d", res.GetItems(), tc.wantNum)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(r *http.Request, v any) (*http.Response, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(b))),
		Request:    r,
	}, nil
}

// Finding 5: public forge.list with an explicit branch and all_prs == false
// stays on the ordinary named-branch list path (returning all matching items in
// requested order with BranchMatched == false).
func TestOrdinaryNamedBranchListPreservedWhenAllPrsUnset(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/other", wt, "main")

	var queries []string
	saved := hostClient.Transport
	hostClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		queries = append(queries, req.Query)
		return jsonResponse(r, map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"list": map[string]any{
						"nodes": []item{
							prItem(50, "feat/shared", "OPEN", "stranger", true),
							prItem(49, "feat/shared", "CLOSED", "upstream-org", false),
						},
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
					},
				},
			},
		})
	})
	t.Cleanup(func() { hostClient.Transport = saved })
	if err := gitstat.SetHTTPSCredential("https://"+githubHost, gitstat.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitstat.ClearHTTPSCredential("https://" + githubHost) })

	res, err := List(t.Context(), &protocol.ForgeList{
		Root:   wt,
		Kind:   protocol.ForgePR,
		Branch: "feat/shared",
		State:  "all",
		AllPrs: false,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.GetBranchMatched() {
		t.Fatal("ordinary named-branch list set BranchMatched = true, want false")
	}
	if len(res.GetItems()) != 2 || res.GetItems()[0].GetNumber() != 50 || res.GetItems()[1].GetNumber() != 49 {
		t.Fatalf("got items %+v, want [#50, #49] in requested order", res.GetItems())
	}
	if len(queries) != 1 || !strings.Contains(queries[0], "list: pullRequests") {
		t.Fatalf("expected ordinary list query, got %v", queries)
	}
}

// Finding 7: checking out refs/pull/N/head with AllPrs == true keeps PR #N as
// primary and collects sibling PRs sharing its head branch and head repo owner.
func TestPullRefCheckoutCollectsSiblingPRs(t *testing.T) {
	t.Run("github", func(t *testing.T) {
		repo, runGit := initForgeWorktreeRepo(t)
		runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
		wt := filepath.Join(t.TempDir(), "wt-pr")
		runGit(repo, "worktree", "add", "-q", "-b", "pr-42", wt, "main")
		runGit(wt, "config", "branch.pr-42.remote", "origin")
		runGit(wt, "config", "branch.pr-42.merge", "refs/pull/42/head")

		primary := prItem(42, "feat/shared", "OPEN", "contrib", true)
		sibling := prItem(45, "feat/shared", "OPEN", "contrib", true)
		sibling.BaseRefName = "release"
		stranger := prItem(99, "feat/shared", "OPEN", "stranger", true)
		sameRepo := prItem(98, "feat/shared", "OPEN", "upstream-org", false)

		saved := hostClient.Transport
		hostClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if strings.Contains(req.Query, "item: pullRequest(number: $n)") {
				return jsonResponse(r, map[string]any{
					"data": map[string]any{"repository": map[string]any{"item": primary}},
				})
			}
			return jsonResponse(r, map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"nodes":    []item{primary, sibling, stranger, sameRepo},
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						},
					},
				},
			})
		})
		t.Cleanup(func() { hostClient.Transport = saved })
		if err := gitstat.SetHTTPSCredential("https://"+githubHost, gitstat.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { gitstat.ClearHTTPSCredential("https://" + githubHost) })

		res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if !res.GetBranchMatched() {
			t.Fatal("expected BranchMatched = true")
		}
		var got []int64
		for _, it := range res.GetItems() {
			got = append(got, it.GetNumber())
		}
		if want := []int64{42, 45}; !slices.Equal(got, want) {
			t.Fatalf("GitHub refs/pull/42/head siblings = %v, want %v", got, want)
		}
	})

	t.Run("gitea", func(t *testing.T) {
		repo, runGit := initForgeWorktreeRepo(t)
		runGit(repo, "remote", "add", "origin", "https://codeberg.org/upstream-org/mako.git")
		wt := filepath.Join(t.TempDir(), "wt-pr-gitea")
		runGit(repo, "worktree", "add", "-q", "-b", "pr-42", wt, "main")
		runGit(wt, "config", "branch.pr-42.remote", "origin")
		runGit(wt, "config", "branch.pr-42.merge", "refs/pull/42/head")

		g := &gitea{owner: "upstream-org", repo: "mako"}
		mkPR := func(num int64, head, base, fullName string) gPR {
			var p gPR
			p.Number = num
			p.Title = fmt.Sprintf("PR #%d", num)
			p.State = "open"
			p.Head.Ref = head
			p.Head.Repo.FullName = fullName
			p.Base.Ref = base
			return p
		}
		prs := []gPR{
			mkPR(42, "feat/shared", "main", "contrib/mako"),
			mkPR(45, "feat/shared", "release", "contrib/mako"),
			mkPR(99, "feat/shared", "main", "stranger/mako"),
			mkPR(98, "feat/shared", "main", "upstream-org/mako"),
		}
		picked, linked, ok := g.matchBranchPRs(wt, "pr-42", prs, true)
		if !ok || picked.Number != 42 {
			t.Fatalf("Gitea matchBranchPRs picked = #%d ok=%v, want #42", picked.Number, ok)
		}
		var got []int64
		for _, p := range linked {
			got = append(got, p.Number)
		}
		if want := []int64{42, 45}; !slices.Equal(got, want) {
			t.Fatalf("Gitea refs/pull/42/head siblings = %v, want %v", got, want)
		}
	})
}

// Finding 8: GitHub and Gitea branch PR matching paginate past page 1 when the
// matching PR lies on a subsequent page.
func TestBranchPRPaginationGitHubAndGitea(t *testing.T) {
	t.Run("github", func(t *testing.T) {
		repo, runGit := initForgeWorktreeRepo(t)
		runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
		runGit(repo, "remote", "add", "fork", "https://github.com/me/mako.git")
		wt := filepath.Join(t.TempDir(), "wt-page2")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/page2", wt, "main")

		page1 := make([]item, 50)
		for i := range page1 {
			page1[i] = prItem(int64(1000+i), "feat/page2", "OPEN", "stranger", true)
		}
		page2 := []item{prItem(777, "feat/page2", "OPEN", "me", true)}

		var cursors []string
		saved := hostClient.Transport
		hostClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !strings.Contains(req.Query, "pullRequests") {
				return jsonResponse(r, map[string]any{
					"data": map[string]any{"viewer": map[string]any{"login": "me"}},
				})
			}
			after, _ := req.Variables["after"].(string)
			cursors = append(cursors, after)
			if after == "" {
				return jsonResponse(r, map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequests": map[string]any{
								"nodes":    page1,
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "cursor-1"},
							},
						},
					},
				})
			}
			return jsonResponse(r, map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"nodes":    page2,
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						},
					},
				},
			})
		})
		t.Cleanup(func() { hostClient.Transport = saved })
		if err := gitstat.SetHTTPSCredential("https://"+githubHost, gitstat.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { gitstat.ClearHTTPSCredential("https://" + githubHost) })

		res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != 777 {
			t.Fatalf("GitHub paginated match = %+v, want #777", res.GetItems())
		}
		if !slices.Equal(cursors, []string{"", "cursor-1"}) {
			t.Fatalf("GitHub cursors = %v, want [\"\" \"cursor-1\"]", cursors)
		}
	})

	t.Run("gitea", func(t *testing.T) {
		var pages []string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/version" {
				_, _ = w.Write([]byte(`{"version":"1.22.0"}`))
				return
			}
			page := r.URL.Query().Get("page")
			if page == "" {
				page = "1"
			}
			pages = append(pages, page)
			if page == "1" {
				batch := make([]map[string]any, 50)
				for i := range batch {
					batch[i] = map[string]any{
						"number": 2000 + i,
						"title":  "Other",
						"state":  "open",
						"head":   map[string]any{"ref": "other", "repo": map[string]any{"full_name": "upstream-org/mako"}},
						"base":   map[string]any{"ref": "main"},
					}
				}
				_ = json.NewEncoder(w).Encode(batch)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"number": 888,
					"title":  "Page 2 PR",
					"state":  "open",
					"head":   map[string]any{"ref": "feat/page2", "repo": map[string]any{"full_name": "upstream-org/mako"}},
					"base":   map[string]any{"ref": "main"},
				},
			})
		}))
		defer srv.Close()

		saved := hostClient.Transport
		hostClient.Transport = srv.Client().Transport
		t.Cleanup(func() { hostClient.Transport = saved })

		host := strings.TrimPrefix(srv.URL, "https://")
		repo, runGit := initForgeWorktreeRepo(t)
		runGit(repo, "remote", "add", "origin", "https://"+host+"/upstream-org/mako.git")
		wt := filepath.Join(t.TempDir(), "wt-gitea-page2")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/page2", wt, "main")

		g := &gitea{host: host, owner: "upstream-org", repo: "mako"}
		res, err := g.list(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true})
		if err != nil {
			t.Fatalf("gitea.list: %v", err)
		}
		if !res.GetBranchMatched() {
			t.Fatal("expected Gitea BranchMatched = true")
		}
		if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != 888 {
			t.Fatalf("Gitea paginated match = %+v, want #888", res.GetItems())
		}
		if !slices.Equal(pages, []string{"1", "2"}) {
			t.Fatalf("Gitea pages fetched = %v, want [1 2]", pages)
		}
	})
}
