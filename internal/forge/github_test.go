package forge

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
			{head: "feat/part2", explicitOwner: ""},
			{head: "feat/part1", explicitOwner: "me"},
		}; !slices.Equal(got, want) {
		t.Fatalf("stacked fork lookups = %+v, want %+v", got, want)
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

	// End-to-end PR detection verifies feat/part1's PR does not shadow feat/part2's PR,
	// develop's PR does not shadow feat/from-develop's PR, and local-part1 still finds feat/part1.
	api := &fakeBranchPRAPI{
		viewer: "me",
		byHead: map[string][]item{
			"develop":           {prItem(100, "develop", "OPEN", "me", true)},
			"feat/from-develop": {prItem(101, "feat/from-develop", "OPEN", "me", true)},
			"feat/part1":        {prItem(201, "feat/part1", "OPEN", "me", true)},
			"feat/part2":        {prItem(202, "feat/part2", "OPEN", "me", true)},
		},
	}
	setupFakeGitHub(t, api)

	for _, tc := range []struct {
		name    string
		root    string
		wantNum int64
	}{
		{name: "upstream_head_develop", root: wtFromForkDevelop, wantNum: 101},
		{name: "stacked_fork_part2", root: wtStacked, wantNum: 202},
		{name: "unpushed_renamed_fork_part1", root: wtRenamed, wantNum: 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := List(t.Context(), &protocol.ForgeList{Root: tc.root, Kind: protocol.ForgePR, Current: true})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(res.GetItems()) != 1 || res.GetItems()[0].GetNumber() != tc.wantNum {
				t.Fatalf("got items %+v, want #%d", res.GetItems(), tc.wantNum)
			}
		})
	}
}
