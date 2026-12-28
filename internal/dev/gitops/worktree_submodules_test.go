package gitops

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// submoduleWorktree is a worktree, made by Mako, of a repository with
// submodule libs/lib, which has submodule inner, both checked out in it if
// init is set. git runs git in a folder of the worktree's.
func submoduleWorktree(t *testing.T, init bool) (target RetireTarget, git func(dir string, args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	top := t.TempDir()
	in := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "protocol.file.allow=always"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	inner, lib, repo := filepath.Join(top, "inner"), filepath.Join(top, "lib"), filepath.Join(top, "repo")
	for _, dir := range []string{inner, lib, repo} {
		writeFiles(t, dir, map[string]string{"file.txt": "v1\n", ".gitignore": "*.log\n"})
		in(dir, "init", "-q", "-b", "main")
	}
	in(inner, "add", "-A")
	in(inner, "commit", "-q", "-m", "inner")
	in(lib, "submodule", "--quiet", "add", inner, "inner")
	in(lib, "add", "-A")
	in(lib, "commit", "-q", "-m", "lib")
	// The commit repo has is one no branch of lib's has any more.
	in(lib, "config", "uploadpack.allowAnySHA1InWant", "true")
	writeFiles(t, lib, map[string]string{"file.txt": "pinned\n"})
	in(lib, "commit", "-q", "-a", "-m", "pinned")
	pinned := in(lib, "rev-parse", "HEAD")
	in(repo, "submodule", "--quiet", "add", lib, "libs/lib")
	in(repo, "add", "-A")
	in(repo, "commit", "-q", "-m", "repo")
	in(lib, "reset", "-q", "--hard", "HEAD~1")

	made, err := AddWorktree(t.Context(), repo, NewWorktree{Branch: "feat"})
	if err != nil {
		t.Fatal(err)
	}
	if init {
		in(made.Path, "submodule", "--quiet", "update", "--init", "--recursive")
		if got := in(filepath.Join(made.Path, "libs", "lib"), "rev-parse", "HEAD"); got != pinned {
			t.Fatalf("submodule at %s, want %s", got, pinned)
		}
	}
	target = RetireTarget{Repo: made.Repo, WorktreePath: made.Path, Branch: made.Branch, BaseOID: made.BaseOID, Token: made.Token, BootstrapFiles: made.BootstrapFiles}
	return target, func(dir string, args ...string) string {
		t.Helper()
		return in(filepath.Join(made.Path, filepath.FromSlash(dir)), args...)
	}
}

// removedWhole fails unless nothing is left of the worktree, its submodules'
// repositories among it.
func removedWhole(t *testing.T, target RetireTarget) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target.WorktreePath), "*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target.WorktreePath), ".mako*")); len(left) != 0 {
		t.Errorf("left in quarantine: %v", left)
	}
	gone(t, target.Repo, ".git/worktrees/"+filepath.Base(target.WorktreePath))
}

func TestRemoveCleanWorktreeWithSubmodules(t *testing.T) {
	t.Parallel()
	for _, force := range []bool{false, true} {
		target, _ := submoduleWorktree(t, true)
		w := &protocol.Worktree{Repo: target.Repo, Path: target.WorktreePath, Branch: target.Branch}
		if err := PreflightRemoveWorktree(t.Context(), w, force); err != nil {
			t.Fatal(err)
		}
		if _, err := RemoveWorktree(t.Context(), w, RemoveWorktreeOptions{Force: force}); err != nil {
			t.Fatalf("force=%v: %v", force, err)
		}
		removedWhole(t, target)
	}
}

// Work in a submodule keeps its worktree, and whole, as work in the worktree
// itself does, until its loss is approved.
func TestRetireLooksIntoSubmodules(t *testing.T) {
	type git = func(dir string, args ...string) string
	commit := func(t *testing.T, target RetireTarget, git git, dir string) {
		writeFiles(t, filepath.Join(target.WorktreePath, dir), map[string]string{"file.txt": "mine\n"})
		git(dir, "commit", "-q", "-a", "-m", "mine")
	}
	for _, tc := range []struct {
		name   string
		uninit bool
		do     func(t *testing.T, target RetireTarget, git git)
		want   WorktreeDirtyFiles
	}{
		{name: "files", do: func(t *testing.T, target RetireTarget, git git) {
			writeFiles(t, filepath.Join(target.WorktreePath, "libs/lib"), map[string]string{"file.txt": "edit\n", "새 file": "new\n", "x.log": "log\n"})
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib/file.txt"}, Untracked: []string{"libs/lib/새 file"}, Ignored: []string{"libs/lib/x.log"}}},
		{name: "files of a nested one", do: func(t *testing.T, target RetireTarget, git git) {
			writeFiles(t, filepath.Join(target.WorktreePath, "libs/lib/inner"), map[string]string{"new": "new\n"})
		}, want: WorktreeDirtyFiles{Untracked: []string{"libs/lib/inner/new"}}},
		{name: "detached commit", do: func(t *testing.T, target RetireTarget, git git) {
			commit(t, target, git, "libs/lib")
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib", "libs/lib (commits not pushed)"}}},
		{name: "commit the worktree has too", do: func(t *testing.T, target RetireTarget, git git) {
			commit(t, target, git, "libs/lib")
			git(".", "commit", "-q", "-a", "-m", "take it")
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib (commits not pushed)"}}},
		{name: "commit on a branch left", do: func(t *testing.T, target RetireTarget, git git) {
			git("libs/lib", "switch", "-q", "-c", "topic")
			commit(t, target, git, "libs/lib")
			git("libs/lib", "switch", "-q", "--detach", "HEAD~1")
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib (commits not pushed)"}}},
		{name: "commit in a nested one", do: func(t *testing.T, target RetireTarget, git git) {
			git("libs/lib/inner", "switch", "-q", "-c", "topic")
			commit(t, target, git, "libs/lib/inner")
			git("libs/lib/inner", "switch", "-q", "--detach", "HEAD~1")
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib/inner (commits not pushed)"}}},
		{name: "stash", do: func(t *testing.T, target RetireTarget, git git) {
			writeFiles(t, filepath.Join(target.WorktreePath, "libs/lib"), map[string]string{"file.txt": "edit\n"})
			git("libs/lib", "stash", "push", "-q")
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib (commits not pushed)"}}},
		{name: "commit in one no longer checked out", do: func(t *testing.T, target RetireTarget, git git) {
			git("libs/lib", "switch", "-q", "-c", "topic")
			commit(t, target, git, "libs/lib")
			git("libs/lib", "switch", "-q", "--detach", "HEAD~1")
			git(".", "submodule", "--quiet", "deinit", "-f", "libs/lib")
		}, want: WorktreeDirtyFiles{Modified: []string{"libs/lib (commits not pushed)"}}},
		{name: "files where one is not checked out", uninit: true, do: func(t *testing.T, target RetireTarget, git git) {
			writeFiles(t, filepath.Join(target.WorktreePath, "libs/lib"), map[string]string{"notes/mine": "notes\n"})
		}, want: WorktreeDirtyFiles{Untracked: []string{"libs/lib/notes/mine"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			target, git := submoduleWorktree(t, !tc.uninit)
			tc.do(t, target, git)
			before := treeOnDisk(t, target.WorktreePath)
			status := git(".", "status", "--porcelain=v2", "--untracked-files=all")
			_, err := Retire(t.Context(), target, RetireAllow{})
			var refused *RetireRefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("Retire = %v, want a refusal", err)
			}
			if got := refused.Files; !slices.Equal(got.Modified, tc.want.Modified) || !slices.Equal(got.Untracked, tc.want.Untracked) || !slices.Equal(got.Ignored, tc.want.Ignored) {
				t.Errorf("refused over %q, want %q", got, tc.want)
			}
			// It is back in its place, its submodules in working order.
			if after := treeOnDisk(t, target.WorktreePath); after != before {
				t.Errorf("the refusal changed the worktree:\n%s\nwas:\n%s", after, before)
			}
			if after := git(".", "status", "--porcelain=v2", "--untracked-files=all"); after != status {
				t.Errorf("status after the refusal = %q, was %q", after, status)
			}
			w := &protocol.Worktree{Repo: target.Repo, Path: target.WorktreePath, Branch: target.Branch}
			if _, err := RemoveWorktree(t.Context(), w, RemoveWorktreeOptions{}); !errors.As(err, &refused) {
				t.Errorf("RemoveWorktree = %v, want a refusal", err)
			}
			if _, err := RemoveWorktree(t.Context(), w, RemoveWorktreeOptions{Force: true}); err != nil {
				t.Fatal(err)
			}
			removedWhole(t, target)
		})
	}
}

func TestLockedWorktreeWithSubmodulesStays(t *testing.T) {
	t.Parallel()
	target, git := submoduleWorktree(t, true)
	git(".", "worktree", "lock", target.WorktreePath)
	if _, err := Retire(t.Context(), target, RetireAllow{Modified: true, Untracked: true, Ignored: true}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("Retire = %v, want it to say the worktree is locked", err)
	}
	git("libs/lib", "status")
}

func TestRecoverRetiredWorktreeWithSubmodules(t *testing.T) {
	t.Parallel()
	target, git := submoduleWorktree(t, true)
	at := quarantinePath(target.WorktreePath, target.Token)
	if err := moveWorktree(t.Context(), target.Repo, target.WorktreePath, at); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("not moved")
	}
	if err := RecoverRetired(t.Context(), target.Repo, target.WorktreePath, target.Token); err != nil {
		t.Fatal(err)
	}
	if st := git(".", "status", "--porcelain") + git("libs/lib", "status", "--porcelain"); st != "" {
		t.Fatalf("status once back = %q", st)
	}
}
