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

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	if err := gitops.SetHTTPSCredential("https://"+githubHost, gitops.HTTPSCredential{Username: "x-access-token", Password: "tok"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gitops.ClearHTTPSCredential("https://" + githubHost) })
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
	if got := gitops.Config(wtFromOriginMain, "branch", "feat/from-origin-main", "merge"); got != "refs/heads/main" {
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
				req.AllPrs = true
				req.Max = 1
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
		gitops.ClearHTTPSCredential(srv.URL)
	})
	if err := gitops.SetHTTPSCredential(srv.URL, gitops.HTTPSCredential{Password: wantTok}); err != nil {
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
		gitops.ClearHTTPSCredential(srv.URL)
	})
	if err := gitops.SetHTTPSCredential(srv.URL, gitops.HTTPSCredential{Password: "forgejo-pat-multi"}); err != nil {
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

func TestGiteaBranchPRFetchKeepsLimit50AndSlicesMax(t *testing.T) {
	repo, runGit := initForgeWorktreeRepo(t)
	var limits []string
	var mu sync.Mutex

	// Build 15 repo PRs: 12 recent PRs for other branches first, then 3 PRs for
	// feat/older so a limit=10 upstream fetch would miss all 3.
	var payload []map[string]any
	for i := range 12 {
		payload = append(payload, map[string]any{
			"number":     int64(100 - i),
			"title":      "Other PR",
			"state":      "open",
			"updated_at": time.Date(2026, 11, 20, 12, i, 0, 0, time.UTC).Format(time.RFC3339),
			"head":       map[string]any{"ref": "feat/other", "repo": map[string]any{"full_name": "upstream/app"}},
			"base":       map[string]any{"ref": "main"},
		})
	}
	payload = append(payload,
		map[string]any{
			"number":     int64(23),
			"title":      "Old merged",
			"state":      "closed",
			"merged":     true,
			"updated_at": "2026-11-05T00:00:00Z",
			"head":       map[string]any{"ref": "feat/older", "repo": map[string]any{"full_name": "upstream/app"}},
			"base":       map[string]any{"ref": "main"},
		},
		map[string]any{
			"number":     int64(22),
			"title":      "Draft backport",
			"state":      "open",
			"draft":      true,
			"updated_at": "2026-11-04T00:00:00Z",
			"head":       map[string]any{"ref": "feat/older", "repo": map[string]any{"full_name": "upstream/app"}},
			"base":       map[string]any{"ref": "release"},
		},
		map[string]any{
			"number":     int64(21),
			"title":      "Primary open",
			"state":      "open",
			"updated_at": "2026-11-03T00:00:00Z",
			"head":       map[string]any{"ref": "feat/older", "repo": map[string]any{"full_name": "me/app"}},
			"base":       map[string]any{"ref": "main"},
		},
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			w.Write([]byte(`{"version":"1.22.0"}`))
		case "/api/forgejo/v1/version":
			w.Write([]byte(`{"version":"9.0.0"}`))
		case "/api/v1/repos/upstream/app/pulls":
			limStr := r.URL.Query().Get("limit")
			mu.Lock()
			limits = append(limits, limStr)
			mu.Unlock()
			lim := len(payload)
			if limStr == "10" && lim > 10 {
				lim = 10
			} else if limStr == "2" && lim > 2 {
				lim = 2
			}
			_ = json.NewEncoder(w).Encode(payload[:lim])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origClient := hostClient
	hostClient = srv.Client()
	t.Cleanup(func() {
		hostClient = origClient
		gitops.ClearHTTPSCredential(srv.URL)
	})
	if err := gitops.SetHTTPSCredential(srv.URL, gitops.HTTPSCredential{Password: "forgejo-pat-lim"}); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "remote", "add", "origin", srv.URL+"/upstream/app.git")
	runGit(repo, "remote", "add", "fork", srv.URL+"/me/app.git")
	headSHA := runGit(repo, "rev-parse", "HEAD")
	runGit(repo, "update-ref", "refs/remotes/fork/feat/older", headSHA)
	wt := filepath.Join(t.TempDir(), "wt-gitea-lim")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/older", wt, "main")

	// Max: 10 (as GUI and mako-git send) must still fetch limit=50 upstream and find all 3 PRs.
	res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true, Max: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{21, 22, 23}) {
		t.Fatalf("Max=10: got %v, want [21 22 23]", got)
	}

	// Max: 2 must still fetch limit=50 upstream and slice client-side to 2.
	res, err = List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true, Max: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{21, 22}) {
		t.Fatalf("Max=2: got %v, want [21 22]", got)
	}

	// Negative Max must not panic and still find all 3 PRs.
	res, err = List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true, Max: -5})
	if err != nil {
		t.Fatal(err)
	}
	if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{21, 22, 23}) {
		t.Fatalf("Max=-5: got %v, want [21 22 23]", got)
	}

	mu.Lock()
	defer mu.Unlock()
	for i, lim := range limits {
		if lim != "50" {
			t.Fatalf("upstream pull request fetch #%d used limit=%q, want 50 (all=%v)", i, lim, limits)
		}
	}
}

func TestBranchHeadLookupsAvoidDefaultBranchLeak(t *testing.T) {
	t.Run("worktree_tracking_origin_main_and_custom_head", func(t *testing.T) {
		repo, runGit := initForgeWorktreeRepo(t)
		runGit(repo, "remote", "add", "origin", "https://github.com/upstream-org/mako.git")
		runGit(repo, "remote", "add", "fork", "https://github.com/me/mako.git")
		headSHA := runGit(repo, "rev-parse", "HEAD")
		runGit(repo, "update-ref", "refs/remotes/origin/main", headSHA)
		runGit(repo, "update-ref", "refs/remotes/origin/develop", headSHA)
		runGit(repo, "update-ref", "refs/remotes/origin/release-v2", headSHA)
		runGit(repo, "update-ref", "refs/remotes/origin/feat/part1", headSHA)
		runGit(repo, "update-ref", "refs/remotes/fork/feat/x", headSHA)
		runGit(repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")

		wtMain := filepath.Join(t.TempDir(), "wt-main")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/x", wtMain, "origin/main")

		wtUnpushed := filepath.Join(t.TempDir(), "wt-unpushed")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/unpushed", wtUnpushed, "origin/main")

		wtDevelop := filepath.Join(t.TempDir(), "wt-develop")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/from-dev", wtDevelop, "origin/develop")

		wtPushTarget := filepath.Join(t.TempDir(), "wt-push-target")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/tri", wtPushTarget, "origin/release-v2")
		runGit(wtPushTarget, "config", "branch.feat/tri.pushRemote", "fork")

		wtStacked := filepath.Join(t.TempDir(), "wt-stacked")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/part2", wtStacked, "origin/feat/part1")

		// Main branch itself tracking origin/main should still detect main -> release PRs.
		runGit(repo, "branch", "--set-upstream-to=origin/main", "main")

		api := &fakeBranchPRAPI{
			viewer: "me",
			byHead: map[string][]item{
				"main": {
					prItem(1, "main", "OPEN", "upstream-org", false),
				},
				"develop": {
					prItem(2, "develop", "OPEN", "upstream-org", false),
				},
				"release-v2": {
					prItem(3, "release-v2", "OPEN", "upstream-org", false),
				},
				"feat/x": {
					prItem(40, "feat/x", "OPEN", "me", true),
				},
				"feat/part1": {
					prItem(79, "feat/part1", "OPEN", "upstream-org", false),
				},
				"feat/part2": {
					prItem(81, "feat/part2", "OPEN", "upstream-org", false),
					prItem(80, "feat/part2", "CLOSED", "upstream-org", false),
				},
			},
		}
		setupFakeGitHub(t, api)

		check := func(name, dir string, all bool, wantNums []int64, wantHeads []string) {
			t.Helper()
			api.mu.Lock()
			api.heads = nil
			api.mu.Unlock()
			res, err := List(t.Context(), &protocol.ForgeList{Root: dir, Kind: protocol.ForgePR, Current: true, AllPrs: all})
			if err != nil {
				t.Fatalf("%s: List: %v", name, err)
			}
			if got := prNumbers(res.GetItems()); !slices.Equal(got, wantNums) {
				t.Fatalf("%s: got PRs %v, want %v", name, got, wantNums)
			}
			api.mu.Lock()
			gotHeads := slices.Clone(api.heads)
			api.mu.Unlock()
			if !slices.Equal(gotHeads, wantHeads) {
				t.Fatalf("%s: queried heads %v, want %v", name, gotHeads, wantHeads)
			}
		}

		// Worktree tracking origin/main must not leak main -> release PR or double GraphQL queries.
		check("feat/x_all", wtMain, true, []int64{40}, []string{"feat/x"})
		check("feat/x_one", wtMain, false, []int64{40}, []string{"feat/x"})

		// Fresh unpushed worktree tracking origin/main must not pick main's PR.
		check("unpushed_all", wtUnpushed, true, nil, []string{"feat/unpushed"})

		// Worktree tracking origin/develop (remote HEAD symref) must not leak develop's PR.
		check("custom_head_all", wtDevelop, true, nil, []string{"feat/from-dev"})

		// Triangular pushRemote must not fall back to mergeBranch (release-v2).
		check("push_remote_all", wtPushTarget, true, nil, []string{"feat/tri"})

		// Stacked branch where cand[0] matches must not query cand[1] or merge cand[1] into linked.
		check("stacked_all", wtStacked, true, []int64{81, 80}, []string{"feat/part2"})

		// Checked-out main branch itself still sees its own main -> release PR.
		check("main_itself", repo, true, []int64{1}, []string{"main"})
	})

	t.Run("fork_as_origin_plus_upstream_tracking_origin_main", func(t *testing.T) {
		repo, runGit := initForgeWorktreeRepo(t)
		// Fork-as-origin + upstream layout: gitHubOf picks upstream (upstream-org/mako).
		runGit(repo, "remote", "add", "origin", "https://github.com/me/mako.git")
		runGit(repo, "remote", "add", "upstream", "https://github.com/upstream-org/mako.git")
		headSHA := runGit(repo, "rev-parse", "HEAD")
		runGit(repo, "update-ref", "refs/remotes/origin/main", headSHA)
		runGit(repo, "update-ref", "refs/remotes/origin/feat/fork-wt", headSHA)

		wt := filepath.Join(t.TempDir(), "wt-fork-origin")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/fork-wt", wt, "origin/main")

		api := &fakeBranchPRAPI{
			viewer: "me",
			byHead: map[string][]item{
				"main": {
					prItem(5, "main", "OPEN", "me", true),
				},
				"feat/fork-wt": {
					prItem(55, "feat/fork-wt", "OPEN", "me", true),
				},
			},
		}
		setupFakeGitHub(t, api)

		res, err := List(t.Context(), &protocol.ForgeList{Root: wt, Kind: protocol.ForgePR, Current: true, AllPrs: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := prNumbers(res.GetItems()); !slices.Equal(got, []int64{55}) {
			t.Fatalf("got PRs %v, want [55]", got)
		}
		api.mu.Lock()
		gotHeads := slices.Clone(api.heads)
		api.mu.Unlock()
		if !slices.Equal(gotHeads, []string{"feat/fork-wt"}) {
			t.Fatalf("queried heads %v, want [feat/fork-wt]", gotHeads)
		}
	})

	t.Run("gitea_does_not_leak_main_or_merge_secondary_candidate", func(t *testing.T) {
		repo, runGit := initForgeWorktreeRepo(t)
		runGit(repo, "remote", "add", "origin", "https://git.example.test/upstream/app.git")
		headSHA := runGit(repo, "rev-parse", "HEAD")
		runGit(repo, "update-ref", "refs/remotes/origin/main", headSHA)
		runGit(repo, "update-ref", "refs/remotes/origin/feat/part1", headSHA)

		wtUnpushed := filepath.Join(t.TempDir(), "wt-gitea-unpushed")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/unpushed", wtUnpushed, "origin/main")

		wtStacked := filepath.Join(t.TempDir(), "wt-gitea-stacked")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/part2", wtStacked, "origin/feat/part1")

		g := &gitea{flavor: "gitea", host: "git.example.test", owner: "upstream", repo: "app"}
		mkPR := func(num int64, head, state string) gPR {
			p := gPR{Number: num, Title: head, State: state}
			p.Head.Ref = head
			p.Head.Repo.FullName = "upstream/app"
			p.Base.Ref = "main"
			return p
		}
		prs := []gPR{
			mkPR(1, "main", "open"),
			mkPR(79, "feat/part1", "open"),
			mkPR(81, "feat/part2", "open"),
			mkPR(80, "feat/part2", "closed"),
		}
		if _, _, ok := g.matchBranchPRs(wtUnpushed, "feat/unpushed", prs, true); ok {
			t.Fatal("unpushed worktree tracking origin/main matched main's PR")
		}
		primary, linked, ok := g.matchBranchPRs(wtStacked, "feat/part2", prs, true)
		if !ok || primary.Number != 81 {
			t.Fatalf("stacked primary = %+v, ok=%v; want #81", primary, ok)
		}
		var nums []int64
		for _, p := range linked {
			nums = append(nums, p.Number)
		}
		if !slices.Equal(nums, []int64{81, 80}) {
			t.Fatalf("stacked linked = %v, want [81 80] (without secondary #79)", nums)
		}
	})
}

func TestBranchPRListNegativeMax(t *testing.T) {
	t.Parallel()
	primary := &protocol.ForgeItem{Number: 1, State: "OPEN"}
	linked := make([]*protocol.ForgeItem, 0, 15)
	for i := int64(2); i <= 15; i++ {
		linked = append(linked, &protocol.ForgeItem{Number: i, State: "OPEN"})
	}
	got := branchPRList(primary, linked, -1)
	if len(got) != defaultBranchPRs {
		t.Fatalf("branchPRList(max=-1) len = %d, want %d", len(got), defaultBranchPRs)
	}
	if got[0].GetNumber() != 1 {
		t.Fatalf("primary = #%d, want #1", got[0].GetNumber())
	}
}

func TestTrackedLookupMemoizesPerHead(t *testing.T) {
	t.Parallel()
	var trackingCalls, ownerCalls int
	tracked := trackedLookup(
		"/repo",
		"upstream",
		func(_ string, remote string, _ bool) string {
			ownerCalls++
			switch remote {
			case "origin":
				return "upstream"
			case "fork":
				return "me"
			}
			return ""
		},
		func(_ string, head string) []string {
			trackingCalls++
			if head == "feat/a" {
				return []string{"fork", "origin"}
			}
			return []string{"fork"}
		},
	)
	for range 5 {
		forks, same := tracked("feat/a")
		if !same || !slices.Equal(forks, []string{"me"}) {
			t.Fatalf("tracked(feat/a) = (%v, %v), want ([me], true)", forks, same)
		}
	}
	for range 3 {
		forks, same := tracked("feat/b")
		if same || !slices.Equal(forks, []string{"me"}) {
			t.Fatalf("tracked(feat/b) = (%v, %v), want ([me], false)", forks, same)
		}
	}
	if trackingCalls != 2 {
		t.Fatalf("trackingRemotes called %d times, want 2 (once per distinct head)", trackingCalls)
	}
	if ownerCalls != 3 {
		t.Fatalf("remoteOwner called %d times, want 3 (2 remotes for feat/a + 1 for feat/b)", ownerCalls)
	}
}
