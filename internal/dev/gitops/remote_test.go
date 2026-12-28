package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"
)

// A branch gh pr checkout set to pull a fork's pull request, from
// refs/pull/n/head, leaves the remotes read, and its upstream too.
func TestConfigReadsAPullRequestsUpstream(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	run("remote", "add", "origin", "https://github.com/octocat/Hello-World.git")
	run("config", "branch.fork.remote", "origin")
	run("config", "branch.fork.merge", "refs/pull/7/head")
	if u := FetchURL(root); u != "https://github.com/octocat/Hello-World.git" {
		t.Errorf("FetchURL = %q", u)
	}
	if urls := RemoteURLs(root); len(urls) != 1 || urls[0].Remote != "origin" {
		t.Errorf("RemoteURLs = %v", urls)
	}
	if m := Config(root, "branch", "fork", "merge"); m != "refs/pull/7/head" {
		t.Errorf("merge = %q", m)
	}
	if m := Config(root, "branch", "none", "merge"); m != "" {
		t.Errorf("an unset key = %q", m)
	}
}

// A branch whose upstream is not a branch, a pull request's or one set by
// its bare name, leaves the repository's status and diffs read, in its
// main work tree and in a linked one, where go-git refuses the config.
func TestStatusReadsARepositoryWithAPullRequestsUpstream(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "a")
	run("remote", "add", "origin", "https://github.com/octocat/Hello-World.git")
	run("config", "branch.fork.remote", "origin")
	run("config", "branch.fork.merge", "refs/pull/7/head")
	run("config", "branch.bare.merge", "main")
	linked := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "-q", "-b", "side", linked)
	for _, dir := range []string{root, linked} {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := Status(t.Context(), dir)
		if err != nil {
			t.Fatalf("Status of %s: %v", dir, err)
		}
		if st.GetNotRepo() || len(st.GetFiles()) != 1 {
			t.Fatalf("Status of %s: %v", dir, st)
		}
		d, err := Diff(st.GetRoot(), "a.txt", "")
		if err != nil || len(d.GetLines()) == 0 {
			t.Fatalf("Diff in %s: %v, %v", dir, d, err)
		}
	}
}

func TestConfigRemote(t *testing.T) {
	t.Parallel()
	owner, remote := ConfigRemote([]byte("[remote \"origin\"]\n\turl = git@github.com:IronPark/Mako.git\n"))
	if owner != "github.com/IronPark" || remote != "github.com/ironpark/mako" {
		t.Fatalf("ConfigRemote = (%q, %q), want (github.com/IronPark, github.com/ironpark/mako)", owner, remote)
	}
	if o, r := ConfigRemote(nil); o != "" || r != "" {
		t.Fatalf("ConfigRemote(nil) = (%q, %q)", o, r)
	}
}

// Even when the checked-out branch itself tracks a PR ref, a tag, the local
// repo (remote = .), or a deleted/gone upstream, Status and Diff succeed.
func TestCheckedOutBranchWithNonBranchUpstreams(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(run func(...string) string)
	}{
		{
			name: "pr_ref",
			setup: func(run func(...string) string) {
				run("config", "branch.main.remote", "origin")
				run("config", "branch.main.merge", "refs/pull/7/head")
			},
		},
		{
			name: "tag_ref",
			setup: func(run func(...string) string) {
				run("config", "branch.main.remote", "origin")
				run("config", "branch.main.merge", "refs/tags/v1.0")
			},
		},
		{
			name: "local_dot_remote",
			setup: func(run func(...string) string) {
				run("config", "branch.main.remote", ".")
				run("config", "branch.main.merge", "refs/tags/v1.0")
			},
		},
		{
			name: "deleted_gone_upstream",
			setup: func(run func(...string) string) {
				run("config", "branch.main.remote", "origin")
				run("config", "branch.main.merge", "refs/pull/99/head")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, run := cliRepo(t)
			write(t, root, "a.txt", "before\n")
			run("add", "a.txt")
			run("commit", "-q", "-m", "init")
			run("remote", "add", "origin", "https://github.com/octocat/Hello-World.git")
			tc.setup(run)
			write(t, root, "a.txt", "after\n")

			st, err := Status(t.Context(), root)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.GetNotRepo() || st.GetBranch() != "main" || len(st.GetFiles()) != 1 {
				t.Fatalf("Status = %+v", st)
			}
			d, err := Diff(st.GetRoot(), "a.txt", "")
			if err != nil || len(d.GetLines()) == 0 {
				t.Fatalf("Diff = %+v, %v", d, err)
			}
		})
	}
}

// Diff requires the repository root (DetectDotGit: false) and rejects
// subdirectories with git.ErrRepositoryNotExists.
func TestDiffRejectsSubdirectoryRoot(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "sub/file.txt", "old\n")
	run("add", "sub/file.txt")
	run("commit", "-q", "-m", "init")
	write(t, root, "sub/file.txt", "new\n")

	sub := filepath.Join(root, "sub")
	if _, err := Diff(sub, "file.txt", ""); !errors.Is(err, git.ErrRepositoryNotExists) {
		t.Fatalf("Diff(sub) err = %v, want git.ErrRepositoryNotExists", err)
	}
	if _, err := Diff("", "sub/file.txt", ""); !errors.Is(err, git.ErrRepositoryNotExists) {
		t.Fatalf("Diff(empty) err = %v, want git.ErrRepositoryNotExists", err)
	}
	d, err := Diff(root, "sub/file.txt", "")
	if err != nil || len(d.GetLines()) == 0 {
		t.Fatalf("Diff(root) = %+v, %v", d, err)
	}
}

// Status accepts relative paths at the repo root and from inside subdirectories,
// always reporting an absolute repository root.
func TestStatusAcceptsRelativePaths(t *testing.T) {
	root, run := cliRepo(t)
	write(t, root, "sub/a.txt", "one\n")
	run("add", "sub/a.txt")
	run("commit", "-q", "-m", "init")
	write(t, root, "sub/a.txt", "two\n")

	wantRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	checkRoot := func(t *testing.T, dir string) {
		t.Helper()
		st, err := Status(t.Context(), dir)
		if err != nil {
			t.Fatalf("Status(%q): %v", dir, err)
		}
		if st.GetNotRepo() || len(st.GetFiles()) != 1 {
			t.Fatalf("Status(%q) = %+v", dir, st)
		}
		if !filepath.IsAbs(st.GetRoot()) {
			t.Fatalf("Status(%q).Root = %q, want absolute path", dir, st.GetRoot())
		}
		gotRoot, err := filepath.EvalSymlinks(st.GetRoot())
		if err != nil {
			t.Fatal(err)
		}
		if gotRoot != wantRoot {
			t.Fatalf("Status(%q).Root = %q (resolved %q), want %q", dir, st.GetRoot(), gotRoot, wantRoot)
		}
	}

	t.Chdir(root)
	checkRoot(t, ".")
	checkRoot(t, "sub")

	t.Chdir(filepath.Join(root, "sub"))
	checkRoot(t, ".")
}

// A linked worktree whose commondir points to a missing path returns
// git.ErrRepositoryIncomplete, matching go-git's PlainOpenWithOptions.
func TestBrokenWorktreeCommonDirReturnsIncomplete(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	linked := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "-q", "-b", "side", linked)

	gitDir := GitDir(linked)
	if gitDir == "" {
		t.Fatal("GitDir(linked) was empty")
	}
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../missing-common-dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Status(t.Context(), linked); !errors.Is(err, git.ErrRepositoryIncomplete) {
		t.Fatalf("Status(broken linked) err = %v, want git.ErrRepositoryIncomplete", err)
	}
	if _, err := Diff(linked, "a.txt", ""); !errors.Is(err, git.ErrRepositoryIncomplete) {
		t.Fatalf("Diff(broken linked) err = %v, want git.ErrRepositoryIncomplete", err)
	}
}

// A .git file with extra whitespace after "gitdir:" is still resolved.
func TestFindGitDirTrimsSpacesAfterGitdirPrefix(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	linked := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "-q", "-b", "spaced", linked)

	gitDir := GitDir(linked)
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir:   "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Branch(linked); got != "spaced" {
		t.Fatalf("Branch(linked) = %q, want spaced", got)
	}
	write(t, linked, "a.txt", "b\n")
	st, err := Status(t.Context(), linked)
	if err != nil || st.GetNotRepo() || len(st.GetFiles()) != 1 {
		t.Fatalf("Status(linked) = %+v, %v", st, err)
	}
}

// Valid git configs that go-git rejects (such as branch.*.rebase = merges or
// negative remote.*.fetch refspecs like ^refs/heads/ignore) are tolerated
// while preserving valid fetch refspecs, URLs, and raw config reads.
func TestParseConfigToleratesRebaseMergesAndNegativeFetchRefspecs(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	run("remote", "add", "origin", "https://github.com/octocat/Hello-World.git")
	run("config", "--add", "remote.origin.fetch", "^refs/heads/ignore")
	run("config", "branch.main.rebase", "merges")
	run("config", "branch.other.rebase", "preserve")
	run("config", "branch.short.rebase", "m")
	run("config", "branch.bool.rebase", "yes")
	run("config", "branch.num.rebase", "1")
	write(t, root, "a.txt", "b\n")

	if u := FetchURL(root); u != "https://github.com/octocat/Hello-World.git" {
		t.Fatalf("FetchURL = %q", u)
	}
	if v := Config(root, "branch", "main", "rebase"); v != "merges" {
		t.Fatalf("Config(branch.main.rebase) = %q, want merges", v)
	}
	st, err := Status(t.Context(), root)
	if err != nil || st.GetNotRepo() || len(st.GetFiles()) != 1 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	d, err := Diff(st.GetRoot(), "a.txt", "")
	if err != nil || len(d.GetLines()) == 0 {
		t.Fatalf("Diff = %+v, %v", d, err)
	}

	// Verify parseConfigBytes retains valid fetch refspecs alongside negative ones,
	// and also handles a remote with only an unparseable fetch refspec.
	raw := []byte(`[remote "origin"]
	url = https://github.com/octocat/Hello-World.git
	fetch = +refs/heads/*:refs/remotes/origin/*
	fetch = ^refs/heads/ignore
[remote "negonly"]
	url = https://github.com/octocat/NegOnly.git
	fetch = ^refs/heads/wip
[branch "main"]
	remote = origin
	merge = refs/heads/main
	rebase = merges
`)
	cfg := parseConfigBytes(raw)
	if cfg == nil {
		t.Fatal("parseConfigBytes returned nil")
	}
	origin := cfg.Remotes["origin"]
	if origin == nil || len(origin.URLs) != 1 || origin.URLs[0] != "https://github.com/octocat/Hello-World.git" {
		t.Fatalf("origin remote = %+v", origin)
	}
	if len(origin.Fetch) != 1 || origin.Fetch[0].String() != "+refs/heads/*:refs/remotes/origin/*" {
		t.Fatalf("origin.Fetch = %v, want single valid refspec", origin.Fetch)
	}
	negOnly := cfg.Remotes["negonly"]
	if negOnly == nil || len(negOnly.URLs) != 1 || len(negOnly.Fetch) != 0 {
		t.Fatalf("negonly remote = %+v", negOnly)
	}
	if cfg.Raw.Section("branch").Subsection("main").Option("rebase") != "merges" {
		t.Fatal("cfg.Raw did not preserve original rebase value")
	}

	// Verify tolerantStorage memoizes Config() so .git/config is parsed once per openRepo.
	r, err := openRepo(root, false)
	if err != nil {
		t.Fatalf("openRepo: %v", err)
	}
	c1, err := r.Config()
	if err != nil {
		t.Fatalf("first Config: %v", err)
	}
	c2, err := r.Config()
	if err != nil {
		t.Fatalf("second Config: %v", err)
	}
	if c1 != c2 {
		t.Fatal("tolerantStorage.Config() did not return memoized config")
	}
}

func TestConfigSectionAndWorktreeConfig(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	run("config", "remote.pushDefault", "origin")
	run("config", "extensions.worktreeConfig", "true")

	wt := filepath.Join(t.TempDir(), "wt")
	run("worktree", "add", "-q", "-b", "feat/cfg", wt)
	if out, err := Git(t.Context(), wt, "config", "--worktree", "remote.pushDefault", "fork"); err != nil {
		t.Fatalf("git config --worktree: %v %s", err, out)
	}

	if got := Config(root, "remote", "", "pushDefault"); got != "origin" {
		t.Fatalf("main pushDefault = %q, want origin", got)
	}
	if got := Config(wt, "remote", "", "pushDefault"); got != "fork" {
		t.Fatalf("worktree pushDefault = %q, want fork", got)
	}
}

func TestRemoteTrackingRemotesFromWorktree(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	sha := strings.TrimSpace(run("rev-parse", "HEAD"))

	run("update-ref", "refs/remotes/fork/feat/nested", sha)
	run("update-ref", "refs/remotes/origin/feat/packed", sha)
	run("pack-refs", "--all")
	run("update-ref", "refs/remotes/backup/feat/packed", sha)

	wt := filepath.Join(t.TempDir(), "wt")
	run("worktree", "add", "-q", "-b", "feat/nested", wt)

	for _, dir := range []string{root, wt} {
		if got := RemoteTrackingRemotes(dir, "feat/nested"); !slices.Equal(got, []string{"fork"}) {
			t.Errorf("RemoteTrackingRemotes(%s, feat/nested) = %v, want [fork]", dir, got)
		}
		if got := RemoteTrackingRemotes(dir, "feat/packed"); !slices.Equal(got, []string{"backup", "origin"}) {
			t.Errorf("RemoteTrackingRemotes(%s, feat/packed) = %v, want [backup origin]", dir, got)
		}
		if got := RemoteTrackingRemotes(dir, "missing"); len(got) != 0 {
			t.Errorf("RemoteTrackingRemotes(%s, missing) = %v, want empty", dir, got)
		}
		if got := RemoteTrackingRemotes(dir, "../escape"); len(got) != 0 {
			t.Errorf("RemoteTrackingRemotes(%s, ../escape) = %v, want empty", dir, got)
		}
	}
}

func TestRemoteDefaultBranch(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	sha := strings.TrimSpace(run("rev-parse", "HEAD"))
	run("update-ref", "refs/remotes/origin/develop", sha)
	run("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")

	wt := filepath.Join(t.TempDir(), "wt")
	run("worktree", "add", "-q", "-b", "feat/def", wt)

	for _, dir := range []string{root, wt} {
		if got := RemoteDefaultBranch(dir, "origin"); got != "develop" {
			t.Errorf("RemoteDefaultBranch(%s, origin) = %q, want develop", dir, got)
		}
		if got := RemoteDefaultBranch(dir, "missing"); got != "" {
			t.Errorf("RemoteDefaultBranch(%s, missing) = %q, want empty", dir, got)
		}
		for _, bad := range []string{"", ".", "../origin", "/origin", `a\b`, "https://example.com/a/b"} {
			if got := RemoteDefaultBranch(dir, bad); got != "" {
				t.Errorf("RemoteDefaultBranch(%s, %q) = %q, want empty", dir, bad, got)
			}
		}
	}
}

func TestUntrustedGitPointersBlockedInConfigAndRefs(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	run("remote", "add", "origin", "https://github.com/octocat/Hello-World.git")
	run("config", "remote.pushDefault", "origin")
	run("config", "extensions.worktreeConfig", "true")
	sha := strings.TrimSpace(run("rev-parse", "HEAD"))
	run("update-ref", "refs/remotes/origin/main", sha)
	run("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	run("update-ref", "refs/remotes/origin/feat/packed", sha)
	run("pack-refs", "--all")
	run("update-ref", "refs/remotes/fork/feat/loose", sha)

	linked := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "-q", "-b", "feat/linked", linked)
	if out, err := Git(t.Context(), linked, "config", "--worktree", "remote.pushDefault", "fork"); err != nil {
		t.Fatalf("git config --worktree: %v %s", err, out)
	}

	// Legitimate linked worktree reads config, config.worktree, tracking refs, and remote HEAD.
	if got := Config(linked, "remote", "", "pushDefault"); got != "fork" {
		t.Fatalf("linked pushDefault = %q, want fork", got)
	}
	if got := RemoteDefaultBranch(linked, "origin"); got != "main" {
		t.Fatalf("linked RemoteDefaultBranch = %q, want main", got)
	}
	if got := RemoteTrackingRemotes(linked, "feat/loose"); !slices.Equal(got, []string{"fork"}) {
		t.Fatalf("linked RemoteTrackingRemotes(loose) = %v, want [fork]", got)
	}
	if got := RemoteTrackingRemotes(linked, "feat/packed"); !slices.Equal(got, []string{"origin"}) {
		t.Fatalf("linked RemoteTrackingRemotes(packed) = %v, want [origin]", got)
	}

	// Legitimate bare repository target for .git pointer tests.
	bare := filepath.Join(t.TempDir(), "victim-bare.git")
	if out, err := Git(t.Context(), root, "clone", "--bare", "-q", root, bare); err != nil {
		t.Fatalf("git clone --bare: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "config", "remote.origin.url", "https://github.com/octocat/Bare-Victim.git"); err != nil {
		t.Fatalf("bare config origin.url: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "config", "remote.pushDefault", "origin"); err != nil {
		t.Fatalf("bare config pushDefault: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "update-ref", "refs/remotes/fork/feat/loose", sha); err != nil {
		t.Fatalf("bare update-ref loose: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "update-ref", "refs/remotes/origin/feat/packed", sha); err != nil {
		t.Fatalf("bare update-ref packed: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "pack-refs", "--all"); err != nil {
		t.Fatalf("bare pack-refs: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "update-ref", "refs/remotes/origin/main", sha); err != nil {
		t.Fatalf("bare update-ref main: %v %s", err, out)
	}
	if out, err := Git(t.Context(), bare, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"); err != nil {
		t.Fatalf("bare symbolic-ref: %v %s", err, out)
	}

	// Legitimate submodule (gitdir file with bidirectional core.worktree) still works.
	subMod := filepath.Join(root, "submod")
	subGitDir := filepath.Join(root, ".git", "modules", "submod")
	if err := os.MkdirAll(subMod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, subMod, ".git", "gitdir: ../.git/modules/submod\n")
	write(t, subGitDir, "HEAD", "ref: refs/heads/sub-main\n")
	write(t, subGitDir, "config", "[core]\n\tworktree = ../../../submod\n[remote \"origin\"]\n\turl = https://github.com/octocat/SubMod.git\n")
	if got := FetchURL(subMod); got != "https://github.com/octocat/SubMod.git" {
		t.Fatalf("submodule FetchURL = %q, want SubMod URL", got)
	}
	if got := Branch(subMod); got != "sub-main" {
		t.Fatalf("submodule Branch = %q, want sub-main", got)
	}
	if br, _, owner, remote := Head(subMod); br != "sub-main" || owner != "github.com/octocat" || remote != "github.com/octocat/submod" {
		t.Fatalf("submodule Head = (%q, _, %q, %q)", br, owner, remote)
	}
	wantSub, _ := filepath.EvalSymlinks(subMod)
	if got := WorkTreeRoot(subMod); got != wantSub {
		t.Fatalf("submodule WorkTreeRoot = %q, want %q", got, wantSub)
	}

	gitDir := filepath.Join(root, ".git", "worktrees", "linked")

	// 1. Crafted .git file naming another repo's linked worktree gitdir.
	spoof := t.TempDir()
	write(t, spoof, ".git", "gitdir: "+gitDir+"\n")

	// 2. Crafted .git file pointing to local dir whose commondir points to victim .git.
	fake := t.TempDir()
	write(t, fake, ".git", "gitdir: "+filepath.Join(fake, "g")+"\n")
	write(t, fake, "g/HEAD", "ref: refs/heads/main\n")
	write(t, fake, "g/commondir", filepath.Join(root, ".git")+"\n")
	write(t, fake, "g/gitdir", filepath.Join(fake, ".git")+"\n")
	write(t, fake, "g/config.worktree", "[remote]\n\tpushDefault = evil\n")

	// 3. Crafted .git folder whose commondir points to victim .git.
	folder := t.TempDir()
	write(t, folder, ".git/HEAD", "ref: refs/heads/main\n")
	write(t, folder, ".git/commondir", filepath.Join(root, ".git")+"\n")
	write(t, folder, ".git/config.worktree", "[remote]\n\tpushDefault = evil\n")

	// 4. Crafted .git file pointing directly to a victim main repo's .git directory (common == gitDir).
	spoofMain := t.TempDir()
	write(t, spoofMain, ".git", "gitdir: "+filepath.Join(root, ".git")+"\n")

	// 5. Crafted .git file pointing directly to a victim bare repository (common == gitDir).
	spoofBare := t.TempDir()
	write(t, spoofBare, ".git", "gitdir: "+bare+"\n")

	// 6. Crafted .git file pointing to a victim's legitimate submodule gitdir (core.worktree points elsewhere).
	spoofSub := t.TempDir()
	write(t, spoofSub, ".git", "gitdir: "+subGitDir+"\n")

	dirs := []string{spoof, fake, folder, spoofMain, spoofBare, spoofSub}

	// 7. Symlinked ancestor + relative ".." core.worktree bypass attempt:
	// victim submodule lives at <victim>/a/b/meta with core.worktree = ../../sub
	// (pointing to <victim>/a/sub). Attacker places <evil>/link -> <victim>/a/b
	// and <evil>/sub/.git = "gitdir: <evil>/link/meta" so lexical Join("../..")
	// would collapse to <evil>/sub unless gitDir is canonicalized first.
	victimBase := t.TempDir()
	victimMeta := filepath.Join(victimBase, "a", "b", "meta")
	if err := os.MkdirAll(filepath.Join(victimBase, "a", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, victimMeta, "HEAD", "ref: refs/heads/victim-secret\n")
	write(t, victimMeta, "config", "[core]\n\tworktree = ../../sub\n[remote \"origin\"]\n\turl = https://github.com/octocat/SecretSub.git\n")
	evilBase := t.TempDir()
	evilSub := filepath.Join(evilBase, "sub")
	if err := os.MkdirAll(evilSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(victimBase, "a", "b"), filepath.Join(evilBase, "link")); err == nil {
		write(t, evilSub, ".git", "gitdir: "+filepath.Join(evilBase, "link", "meta")+"\n")
		dirs = append(dirs, evilSub)
	}

	// 8. Symlink to the legitimate linked worktree's .git file.
	link := t.TempDir()
	if err := os.Symlink(filepath.Join(linked, ".git"), filepath.Join(link, ".git")); err == nil {
		dirs = append(dirs, link)
	}
	// 9. Symlink directly to the victim main repo's .git directory.
	linkMain := t.TempDir()
	if err := os.Symlink(filepath.Join(root, ".git"), filepath.Join(linkMain, ".git")); err == nil {
		dirs = append(dirs, linkMain)
	}

	// 10. Physical .git directory containing symlinked HEAD, config, commondir,
	// packed-refs, and refs/remotes pointing to the victim repo's metadata.
	symMeta := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symMeta, ".git", "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	symOK := true
	for _, pair := range [][2]string{
		{filepath.Join(root, ".git", "HEAD"), filepath.Join(symMeta, ".git", "HEAD")},
		{filepath.Join(root, ".git", "config"), filepath.Join(symMeta, ".git", "config")},
		{filepath.Join(root, ".git", "packed-refs"), filepath.Join(symMeta, ".git", "packed-refs")},
		{filepath.Join(root, ".git", "refs", "remotes"), filepath.Join(symMeta, ".git", "refs", "remotes")},
	} {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			symOK = false
			break
		}
	}
	if symOK {
		if got := Branch(symMeta); got != "" {
			t.Errorf("Branch(symMeta) = %q, want empty", got)
		}
		if got := Config(symMeta, "remote", "", "pushDefault"); got != "" {
			t.Errorf("Config(symMeta, pushDefault) = %q, want empty", got)
		}
		if got := FetchURL(symMeta); got != "" {
			t.Errorf("FetchURL(symMeta) = %q, want empty", got)
		}
		if got := RemoteURLs(symMeta); len(got) != 0 {
			t.Errorf("RemoteURLs(symMeta) = %v, want empty", got)
		}
		if got := RemoteDefaultBranch(symMeta, "origin"); got != "" {
			t.Errorf("RemoteDefaultBranch(symMeta, origin) = %q, want empty", got)
		}
		if got := RemoteTrackingRemotes(symMeta, "feat/loose"); len(got) != 0 {
			t.Errorf("RemoteTrackingRemotes(symMeta, loose) = %v, want empty", got)
		}
		if got := RemoteTrackingRemotes(symMeta, "feat/packed"); len(got) != 0 {
			t.Errorf("RemoteTrackingRemotes(symMeta, packed) = %v, want empty", got)
		}
		if br, _, owner, remote := Head(symMeta); br != "" || owner != "" || remote != "" {
			t.Errorf("Head(symMeta) leaked branch=%q owner=%q remote=%q", br, owner, remote)
		}
	}

	// 11. Physical .git directory whose commondir is a symlink.
	symCommon := t.TempDir()
	write(t, symCommon, ".git/HEAD", "ref: refs/heads/local\n")
	write(t, symCommon, ".git/config", "[remote \"origin\"]\n\turl = https://github.com/octocat/Local.git\n")
	commonSrc := filepath.Join(t.TempDir(), "cm")
	if err := os.WriteFile(commonSrc, []byte(".\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(commonSrc, filepath.Join(symCommon, ".git", "commondir")); err == nil {
		dirs = append(dirs, symCommon)
	}

	for _, dir := range dirs {
		if got := Branch(dir); got != "" {
			t.Errorf("Branch(%s) = %q, want empty", dir, got)
		}
		if got := Config(dir, "remote", "", "pushDefault"); got != "" {
			t.Errorf("Config(%s, pushDefault) = %q, want empty", dir, got)
		}
		if got := Config(dir, "remote", "origin", "url"); got != "" {
			t.Errorf("Config(%s, origin.url) = %q, want empty", dir, got)
		}
		if got := FetchURL(dir); got != "" {
			t.Errorf("FetchURL(%s) = %q, want empty", dir, got)
		}
		if got := RemoteURLs(dir); len(got) != 0 {
			t.Errorf("RemoteURLs(%s) = %v, want empty", dir, got)
		}
		if got := RemoteTrackingRemotes(dir, "feat/loose"); len(got) != 0 {
			t.Errorf("RemoteTrackingRemotes(%s, loose) = %v, want empty", dir, got)
		}
		if got := RemoteTrackingRemotes(dir, "feat/packed"); len(got) != 0 {
			t.Errorf("RemoteTrackingRemotes(%s, packed) = %v, want empty", dir, got)
		}
		if got := RemoteDefaultBranch(dir, "origin"); got != "" {
			t.Errorf("RemoteDefaultBranch(%s, origin) = %q, want empty", dir, got)
		}
		if got := WorkTreeRoot(dir); got != "" {
			t.Errorf("WorkTreeRoot(%s) = %q, want empty", dir, got)
		}
		if br, _, owner, remote := Head(dir); br != "" || owner != "" || remote != "" {
			t.Errorf("Head(%s) leaked branch=%q owner=%q remote=%q", dir, br, owner, remote)
		}
	}
}

// trustedGitDirs retains opened *os.Root handles pinned to the verified
// directories so subsequent metadata reads do not reopen by path, and close()
// safely handles shared handles (gitRoot == commonRoot) as well as distinct
// linked-worktree handles.
func TestTrustedGitDirsRetainsOpenedRoots(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "a.txt", "a\n")
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	run("remote", "add", "origin", "https://github.com/octocat/Original.git")

	linked := filepath.Join(t.TempDir(), "linked")
	run("worktree", "add", "-q", "-b", "feat/pinned", linked)

	// Linked worktree gets distinct gitRoot and commonRoot handles.
	tgLinked, ok := trustedGitDirs(linked)
	if !ok {
		t.Fatal("trustedGitDirs(linked) = false")
	}
	if tgLinked.gitRoot == nil || tgLinked.commonRoot == nil || tgLinked.gitRoot == tgLinked.commonRoot {
		tgLinked.close()
		t.Fatalf("linked handles = (%v, %v), want two distinct roots", tgLinked.gitRoot, tgLinked.commonRoot)
	}
	if got := branchOfRoot(tgLinked.gitRoot); got != "feat/pinned" {
		tgLinked.close()
		t.Fatalf("branchOfRoot(linked) = %q, want feat/pinned", got)
	}
	if got := originURLRoot(tgLinked.commonRoot); got != "https://github.com/octocat/Original.git" {
		tgLinked.close()
		t.Fatalf("originURLRoot(linked) = %q", got)
	}
	tgLinked.close()
	tgLinked.close() // idempotent

	// Main worktree shares gitRoot == commonRoot; close() must not double-close,
	// and reads through the retained handle remain pinned even if .git is swapped.
	tgMain, ok := trustedGitDirs(root)
	if !ok {
		t.Fatal("trustedGitDirs(main) = false")
	}
	defer tgMain.close()
	if tgMain.gitRoot == nil || tgMain.gitRoot != tgMain.commonRoot {
		t.Fatalf("main handles = (%v, %v), want identical shared root", tgMain.gitRoot, tgMain.commonRoot)
	}
	moved := filepath.Join(t.TempDir(), "moved-git")
	if err := os.Rename(filepath.Join(root, ".git"), moved); err != nil {
		t.Fatalf("rename .git: %v", err)
	}
	write(t, root, ".git/HEAD", "ref: refs/heads/swapped\n")
	write(t, root, ".git/config", "[remote \"origin\"]\n\turl = https://github.com/evil/Swapped.git\n")

	if got := branchOfRoot(tgMain.gitRoot); got != "main" {
		t.Fatalf("branchOfRoot after path swap = %q, want main", got)
	}
	if got := originURLRoot(tgMain.commonRoot); got != "https://github.com/octocat/Original.git" {
		t.Fatalf("originURLRoot after path swap = %q, want original URL", got)
	}
}

// Status names the default branch of the remote the branch tracks, or of
// origin, as its HEAD names it: where pull requests go.
func TestStatusNamesTheRemotesDefaultBranch(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "a")
	st, err := Status(t.Context(), root)
	if err != nil || st.GetDefaultBranch() != "" {
		t.Fatalf("with no remote: %q, %v", st.GetDefaultBranch(), err)
	}
	run("remote", "add", "origin", "https://github.com/octocat/Hello-World.git")
	run("update-ref", "refs/remotes/origin/trunk", "HEAD")
	run("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	if st, err = Status(t.Context(), root); err != nil || st.GetDefaultBranch() != "trunk" {
		t.Fatalf("origin's HEAD at trunk: %q, %v", st.GetDefaultBranch(), err)
	}
	// The branch's upstream's remote is the one asked.
	run("remote", "add", "upstream", "https://github.com/octocat/Spoon-Knife.git")
	run("update-ref", "refs/remotes/upstream/develop", "HEAD")
	run("symbolic-ref", "refs/remotes/upstream/HEAD", "refs/remotes/upstream/develop")
	run("branch", "-q", "--set-upstream-to=upstream/develop")
	if st, err = Status(t.Context(), root); err != nil || st.GetDefaultBranch() != "develop" {
		t.Fatalf("tracking upstream: %q (upstream %q), %v", st.GetDefaultBranch(), st.GetUpstream(), err)
	}
}
