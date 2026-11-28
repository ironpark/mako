package forge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/gitstat"
	"github.com/ironpark/mako/internal/protocol"
)

type fakeBranchPRAPI struct {
	mu      sync.Mutex
	byHead  map[string][]item
	viewer  string
	heads   []string
	viewCnt int
}

func (f *fakeBranchPRAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(v any) (*http.Response, error) {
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
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(req.Query, "repository") {
		f.viewCnt++
		return reply(map[string]any{
			"data": map[string]any{
				"viewer": map[string]any{"login": f.viewer},
			},
		})
	}
	head, _ := req.Variables["head"].(string)
	f.heads = append(f.heads, head)
	return reply(map[string]any{
		"data": map[string]any{
			"repository": map[string]any{
				"pullRequests": map[string]any{
					"nodes": f.byHead[head],
				},
			},
		},
	})
}

func initForgeWorktreeRepo(t *testing.T) (repo string, runGit func(dir string, args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo = t.TempDir()
	runGit = func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "README.md")
	runGit(repo, "commit", "-q", "-m", "initial")
	return repo, runGit
}

func setupFakeGitHub(t *testing.T, api *fakeBranchPRAPI) {
	t.Helper()
	if err := gitstat.SetHTTPSCredential("https://"+githubHost, gitstat.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitstat.ClearHTTPSCredential("https://" + githubHost) })
	saved := hostClient.Transport
	hostClient.Transport = api
	t.Cleanup(func() { hostClient.Transport = saved })
	viewers.Lock()
	viewers.login = ""
	viewers.Unlock()
	t.Cleanup(func() {
		viewers.Lock()
		viewers.login = ""
		viewers.Unlock()
	})
}

func prItem(number int64, head, state, owner string, cross bool) item {
	return item{
		Number:              number,
		Title:               "PR " + head,
		State:               state,
		HeadRefName:         head,
		BaseRefName:         "main",
		IsCrossRepository:   cross,
		HeadRepositoryOwner: user{Login: owner},
	}
}

func TestWorktreeBranchPRDetection(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
	runGit(repo, "remote", "add", "fork", "https://github.com/me/mako.git")
	headSHA := runGit(repo, "rev-parse", "HEAD")
	// Seed remote-tracking refs as if origin/main and fork branches were fetched/pushed.
	runGit(repo, "update-ref", "refs/remotes/origin/main", headSHA)
	runGit(repo, "update-ref", "refs/remotes/fork/feat/no-upstream", headSHA)
	runGit(repo, "update-ref", "refs/remotes/fork/feat/from-origin-main", headSHA)

	// 1. Worktree pushed to fork without -u (no branch.<name>.remote config).
	wtNoUpstream := filepath.Join(t.TempDir(), "wt-no-upstream")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/no-upstream", wtNoUpstream, "main")

	// 2. Worktree created from origin/main (git auto-sets remote=origin, merge=refs/heads/main).
	wtFromOriginMain := filepath.Join(t.TempDir(), "wt-origin-main")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/from-origin-main", wtFromOriginMain, "origin/main")
	if got := gitstat.Config(wtFromOriginMain, "branch", "feat/from-origin-main", "merge"); got != "refs/heads/main" {
		t.Fatalf("expected auto-tracking merge=refs/heads/main, got %q", got)
	}

	// 3. Worktree created from origin/main with a same-repo PR (no fork tracking ref).
	wtSameRepo := filepath.Join(t.TempDir(), "wt-same-repo")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/same-repo", wtSameRepo, "origin/main")

	// 4. Worktree with triangular pushRemote config pointing to fork.
	wtPushRemote := filepath.Join(t.TempDir(), "wt-push-remote")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/push-remote", wtPushRemote, "origin/main")
	runGit(wtPushRemote, "config", "branch.feat/push-remote.pushRemote", "fork")

	// 5. Worktree whose local branch has no upstream, where only a stranger has a fork PR.
	wtStranger := filepath.Join(t.TempDir(), "wt-stranger")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/stranger-only", wtStranger, "main")

	// 6. Renamed local branch tracking a fork branch.
	wtRenamed := filepath.Join(t.TempDir(), "wt-renamed")
	runGit(repo, "worktree", "add", "-q", "-b", "local-alias", wtRenamed, "main")
	runGit(wtRenamed, "config", "branch.local-alias.remote", "fork")
	runGit(wtRenamed, "config", "branch.local-alias.merge", "refs/heads/feat/remote-name")

	// 7. Worktree pushed to fork without tracking ref or upstream config (matched by configured fork remote).
	wtForkConfigOnly := filepath.Join(t.TempDir(), "wt-fork-config-only")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/fork-config-only", wtForkConfigOnly, "main")

	api := &fakeBranchPRAPI{
		viewer: "me",
		byHead: map[string][]item{
			"feat/no-upstream": {
				prItem(10, "feat/no-upstream", "CLOSED", "me", true),
				prItem(38, "feat/no-upstream", "OPEN", "me", true),
				prItem(99, "feat/no-upstream", "OPEN", "stranger", true),
			},
			"feat/from-origin-main": {
				prItem(40, "feat/from-origin-main", "OPEN", "me", true),
			},
			"feat/same-repo": {
				prItem(41, "feat/same-repo", "OPEN", "upstream-org", false),
			},
			"feat/push-remote": {
				prItem(42, "feat/push-remote", "OPEN", "me", true),
			},
			"feat/stranger-only": {
				prItem(26, "feat/stranger-only", "OPEN", "stranger", true),
			},
			"feat/remote-name": {
				prItem(43, "feat/remote-name", "OPEN", "me", true),
			},
			"feat/fork-config-only": {
				prItem(44, "feat/fork-config-only", "OPEN", "me", true),
			},
		},
	}
	setupFakeGitHub(t, api)

	cases := []struct {
		name    string
		root    string
		branch  string // when non-empty, tests Branch+State="all" (remote BranchStatus path)
		wantNum int64
	}{
		{name: "fork_without_upstream_current", root: wtNoUpstream, wantNum: 38},
		{name: "fork_without_upstream_by_branch", root: wtNoUpstream, branch: "feat/no-upstream", wantNum: 38},
		{name: "worktree_tracking_origin_main_fork_pr", root: wtFromOriginMain, wantNum: 40},
		{name: "worktree_tracking_origin_main_same_repo_pr", root: wtSameRepo, wantNum: 41},
		{name: "worktree_push_remote_fork_pr", root: wtPushRemote, wantNum: 42},
		{name: "stranger_fork_pr_not_matched", root: wtStranger, wantNum: 0},
		{name: "renamed_branch_tracking_fork_pr", root: wtRenamed, wantNum: 43},
		{name: "fork_pr_via_configured_fork_remote", root: wtForkConfigOnly, wantNum: 44},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &protocol.ForgeList{Root: tc.root, Kind: protocol.ForgePR}
			if tc.branch == "" {
				req.Current = true
			} else {
				req.Branch = tc.branch
				req.State = "all"
			}
			res, err := List(t.Context(), req)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if tc.wantNum == 0 {
				if len(res.GetItems()) != 0 {
					t.Fatalf("got items %+v, want none", res.GetItems())
				}
				return
			}
			if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != tc.wantNum {
				t.Fatalf("got items %+v, want #%d", res.GetItems(), tc.wantNum)
			}
		})
	}
}

func TestWorktreeBranchPRViewerFallbackWithoutForkRemote(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
	wt := filepath.Join(t.TempDir(), "wt-viewer")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/viewer-fork", wt, "main")

	api := &fakeBranchPRAPI{
		viewer: "me",
		byHead: map[string][]item{
			"feat/viewer-fork": {
				prItem(55, "feat/viewer-fork", "OPEN", "stranger", true),
				prItem(56, "feat/viewer-fork", "OPEN", "me", true),
			},
		},
	}
	setupFakeGitHub(t, api)

	res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != 56 {
		t.Fatalf("got items %+v, want #56", res.GetItems())
	}
}

func TestWorktreeBranchPRWithWorktreeConfigOverride(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
	runGit(repo, "remote", "add", "fork", "https://github.com/me/mako.git")
	runGit(repo, "config", "extensions.worktreeConfig", "true")

	wt := filepath.Join(t.TempDir(), "wt-cfg")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/wt-cfg", wt, "main")
	runGit(wt, "config", "--worktree", "remote.pushDefault", "fork")

	api := &fakeBranchPRAPI{
		viewer: "someone-else",
		byHead: map[string][]item{
			"feat/wt-cfg": {
				prItem(60, "feat/wt-cfg", "OPEN", "me", true),
			},
		},
	}
	setupFakeGitHub(t, api)

	res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != 60 {
		t.Fatalf("got items %+v, want #60", res.GetItems())
	}
}

func TestGiteaWorktreeForkBranchPRDetection(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	const wantTok = "forgejo-pat-wt"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			w.Write([]byte(`{"version":"1.22.0"}`))
		case "/api/forgejo/v1/version":
			w.Write([]byte(`{"version":"9.0.0"}`))
		case "/api/v1/repos/upstream/app/pulls":
			w.Write([]byte(`[
				{"number":11,"title":"Stranger fork","state":"open","head":{"ref":"feat/wt","repo":{"full_name":"stranger/app"}},"base":{"ref":"main"}},
				{"number":12,"title":"My fork PR","state":"open","head":{"ref":"feat/wt","repo":{"full_name":"me/app"}},"base":{"ref":"main"}}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origClient := hostClient
	hostClient = srv.Client()
	t.Cleanup(func() {
		hostClient = origClient
		gitstat.ClearHTTPSCredential(srv.URL)
	})
	if err := gitstat.SetHTTPSCredential(srv.URL, gitstat.HTTPSCredential{Password: wantTok}); err != nil {
		t.Fatal(err)
	}

	runGit(repo, "remote", "add", "origin", srv.URL+"/upstream/app.git")
	runGit(repo, "remote", "add", "fork", srv.URL+"/me/app.git")
	headSHA := runGit(repo, "rev-parse", "HEAD")
	runGit(repo, "update-ref", "refs/remotes/origin/main", headSHA)
	runGit(repo, "update-ref", "refs/remotes/fork/feat/wt", headSHA)

	wt := filepath.Join(t.TempDir(), "wt-gitea")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/wt", wt, "origin/main")

	res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != 12 {
		t.Fatalf("got items %+v, want #12", res.GetItems())
	}
}

func prNumbers(items []*protocol.ForgeItem) []int64 {
	var out []int64
	for _, it := range items {
		out = append(out, it.GetNumber())
	}
	return out
}

func TestBranchPRsListsEveryLinkedPullRequest(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
	runGit(repo, "remote", "add", "fork", "https://github.com/me/mako.git")
	headSHA := runGit(repo, "rev-parse", "HEAD")
	runGit(repo, "update-ref", "refs/remotes/fork/feat/multi", headSHA)
	wt := filepath.Join(t.TempDir(), "wt-multi")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/multi", wt, "main")

	at := func(day int) time.Time { return time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC) }
	pr := func(n int64, state, owner string, cross, draft bool, base string, day int) item {
		it := prItem(n, "feat/multi", state, owner, cross)
		it.IsDraft, it.BaseRefName, it.UpdatedAt = draft, base, at(day)
		return it
	}
	primary := pr(70, "OPEN", "me", true, false, "main", 1)
	primary.ReviewDecision = "APPROVED"
	api := &fakeBranchPRAPI{
		viewer: "me",
		byHead: map[string][]item{
			"feat/multi": {
				pr(75, "OPEN", "stranger", true, false, "main", 9),
				pr(74, "CLOSED", "upstream-org", false, false, "main", 8),
				pr(73, "MERGED", "me", true, false, "main", 7),
				pr(72, "OPEN", "upstream-org", false, false, "main", 2),
				pr(71, "OPEN", "upstream-org", false, true, "release", 6),
				primary,
			},
		},
	}
	setupFakeGitHub(t, api)

	// The one picked, as before.
	res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{70}) {
		t.Fatalf("one pull request: got %v, want [70]", got)
	}

	// Every one: the one picked, open, draft, then merged or closed, the
	// stranger's left out.
	want := []int64{70, 72, 71, 74, 73}
	for _, req := range []*protocol.ForgeList{
		{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true},
		{Root: wt, Kind: protocol.ForgePR, Branch: "feat/multi", State: "all", AllPrs: true},
	} {
		res, err := List(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if got := prNumbers(res.GetItems()); !slices.Equal(got, want) {
			t.Fatalf("all pull requests (%v): got %v, want %v", req, got, want)
		}
		first := res.GetItems()[0]
		if first.GetReview() != "APPROVED" || first.GetHeadOwner() != "me" || !first.GetFork() {
			t.Fatalf("primary = %+v; want review APPROVED of me's fork", first)
		}
		if res.GetItems()[2].GetBase() != "release" || !res.GetItems()[2].GetDraft() {
			t.Fatalf("draft = %+v; want the draft into release", res.GetItems()[2])
		}
	}

	res, err = List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true, Max: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{70, 72}) {
		t.Fatalf("max 2: got %v, want [70 72]", got)
	}
}

func TestGiteaBranchPRsListsEveryLinkedPullRequest(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			w.Write([]byte(`{"version":"1.22.0"}`))
		case "/api/forgejo/v1/version":
			w.Write([]byte(`{"version":"9.0.0"}`))
		case "/api/v1/repos/upstream/app/pulls":
			w.Write([]byte(`[
				{"number":11,"title":"Stranger fork","state":"open","updated_at":"2026-11-09T00:00:00Z","head":{"ref":"feat/wt","repo":{"full_name":"stranger/app"}},"base":{"ref":"main"}},
				{"number":14,"title":"Merged","state":"closed","merged":true,"updated_at":"2026-11-08T00:00:00Z","head":{"ref":"feat/wt","repo":{"full_name":"upstream/app"}},"base":{"ref":"main"}},
				{"number":13,"title":"Into release","state":"open","draft":true,"updated_at":"2026-11-07T00:00:00Z","head":{"ref":"feat/wt","repo":{"full_name":"upstream/app"}},"base":{"ref":"release"}},
				{"number":12,"title":"My fork PR","state":"open","updated_at":"2026-11-01T00:00:00Z","head":{"ref":"feat/wt","repo":{"full_name":"me/app"}},"base":{"ref":"main"}},
				{"number":15,"title":"Other branch","state":"open","head":{"ref":"feat/other","repo":{"full_name":"upstream/app"}},"base":{"ref":"main"}}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origClient := hostClient
	hostClient = srv.Client()
	t.Cleanup(func() {
		hostClient = origClient
		gitstat.ClearHTTPSCredential(srv.URL)
	})
	if err := gitstat.SetHTTPSCredential(srv.URL, gitstat.HTTPSCredential{Password: "forgejo-pat-multi"}); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "remote", "add", "origin", srv.URL+"/upstream/app.git")
	runGit(repo, "remote", "add", "fork", srv.URL+"/me/app.git")
	headSHA := runGit(repo, "rev-parse", "HEAD")
	runGit(repo, "update-ref", "refs/remotes/origin/main", headSHA)
	runGit(repo, "update-ref", "refs/remotes/fork/feat/wt", headSHA)
	wt := filepath.Join(t.TempDir(), "wt-gitea-multi")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/wt", wt, "origin/main")

	res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{12}) {
		t.Fatalf("one pull request: got %v, want [12]", got)
	}
	res, err = List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{12, 13, 14}) {
		t.Fatalf("all pull requests: got %v, want [12 13 14]", got)
	}
	if it := res.GetItems()[0]; it.GetHeadOwner() != "me" || !it.GetFork() {
		t.Fatalf("primary = %+v; want me's fork", it)
	}
	if it := res.GetItems()[2]; it.GetState() != "MERGED" {
		t.Fatalf("last = %+v; want the merged one", it)
	}
}
