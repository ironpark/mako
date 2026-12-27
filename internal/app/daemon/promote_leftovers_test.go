package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// orphanWorktree is an orphaned promotion of d's: worktree feat of a new
// repository, with its branch, an untracked and an ignored file.
func orphanWorktree(t *testing.T, d *Daemon) (entry PromotionEntry, git func(dir string, args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	git = func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	repo := filepath.Join(t.TempDir(), "repo")
	wt := filepath.Join(repo+".worktrees", "feat")
	put := func(p, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(repo, ".gitignore"), "cache/\n")
	put(filepath.Join(repo, "app.txt"), "v1\n")
	git(repo, "init", "-q", "-b", "main")
	git(repo, "add", "-A")
	git(repo, "commit", "-q", "-m", "init")
	git(repo, "worktree", "add", "-q", "-b", "feat", wt)
	put(filepath.Join(wt, "notes.txt"), "user work\n")
	put(filepath.Join(wt, "cache", "mod", "f"), "x")
	token, err := gitops.NewPromotionToken()
	if err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(git(wt, "rev-parse", "--absolute-git-dir"), "mako-promotion"), token)
	entry = PromotionEntry{Token: token, Repo: repo, WorktreePath: wt, Branch: "feat", BaseOID: git(repo, "rev-parse", "HEAD"), Phase: PromoOrphaned}
	if err := d.promotions.Put(entry); err != nil {
		t.Fatal(err)
	}
	return entry, git
}

func retireApproved(t *testing.T, d *Daemon, token string) (*protocol.ResolveWorktreeLeftoverResult, error) {
	t.Helper()
	return d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{Token: token, Action: protocol.LeftoverActionRetire, AllowIgnored: true, AllowUntracked: true})
}

// onlyMainLeft fails unless the retirement of entry left nothing behind.
func onlyMainLeft(t *testing.T, d *Daemon, entry PromotionEntry, git func(string, ...string) string) {
	t.Helper()
	if list := git(entry.Repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Errorf("worktrees left:\n%s", list)
	}
	if left, _ := filepath.Glob(filepath.Join(entry.Repo+".worktrees", ".mako-retired", "*")); len(left) != 0 {
		t.Errorf("left in quarantine: %v", left)
	}
	if _, ok := d.promotions.Get(entry.Token); ok {
		t.Error("the entry is still in the ledger")
	}
}

// A retirement that fails part way leaves the worktree where it was, and in
// the ledger, however often it is tried; it is done once it can be.
func TestRetireLeftoverFailsUntilItIsGone(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder that cannot be written")
	}
	d := meshDaemon(t, "a")
	entry, git := orphanWorktree(t, d)
	ro := filepath.Join(entry.WorktreePath, "cache", "mod")
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, p := range []string{ro, filepath.Join(entry.Repo+".worktrees", ".mako-retired", entry.Token, "cache", "mod")} {
			_ = os.Chmod(p, 0o755)
		}
	})
	for try := range 2 {
		if res, err := retireApproved(t, d, entry.Token); err == nil {
			t.Fatalf("try %d reports %q with the worktree still there", try+1, res.GetMessage())
		}
		if _, err := os.Stat(filepath.Join(ro, "f")); err != nil {
			t.Fatalf("try %d: the worktree is not back in its place: %v", try+1, err)
		}
		if _, ok := d.promotions.Get(entry.Token); !ok {
			t.Fatalf("try %d dropped the entry", try+1)
		}
	}
	if err := os.Chmod(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if res, err := retireApproved(t, d, entry.Token); err != nil || !res.GetResolved() {
		t.Fatalf("retire = %+v, %v", res, err)
	}
	onlyMainLeft(t, d, entry, git)
}

// A daemon that dies while it retires a worktree leaves it in quarantine.
func TestLeftoverInQuarantine(t *testing.T) {
	d := meshDaemon(t, "a")
	quarantined := func(t *testing.T) (PromotionEntry, string, func(string, ...string) string) {
		entry, git := orphanWorktree(t, d)
		at := filepath.Join(entry.Repo+".worktrees", ".mako-retired", entry.Token)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		git(entry.Repo, "worktree", "move", entry.WorktreePath, at)
		return entry, at, git
	}
	t.Run("is listed there", func(t *testing.T) {
		entry, at, _ := quarantined(t)
		res, err := d.listWorktreeLeftovers(t.Context(), &protocol.ListWorktreeLeftovers{Repo: entry.Repo})
		if err != nil || len(res.GetLeftovers()) != 1 {
			t.Fatalf("list = %+v, %v", res, err)
		}
		if it := res.GetLeftovers()[0]; !it.GetWorktreeExists() || it.GetWorktreePath() != at || !slices.Equal(it.GetUntrackedFiles(), []string{"notes.txt"}) {
			t.Fatalf("listed as %+v, want it at %s with its files", it, at)
		}
	})
	t.Run("is retired", func(t *testing.T) {
		entry, _, git := quarantined(t)
		// Not approved, it goes back to where it can be looked at.
		res, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{Token: entry.Token, Action: protocol.LeftoverActionRetire})
		if err != nil || res.GetResolved() || !slices.Equal(res.GetUntrackedFiles(), []string{"notes.txt"}) {
			t.Fatalf("retire = %+v, %v; want a refusal over notes.txt", res, err)
		}
		if _, err := os.Stat(filepath.Join(entry.WorktreePath, "notes.txt")); err != nil {
			t.Fatal(err)
		}
		if res, err := retireApproved(t, d, entry.Token); err != nil || !res.GetResolved() {
			t.Fatalf("retire = %+v, %v", res, err)
		}
		onlyMainLeft(t, d, entry, git)
	})
	t.Run("is kept", func(t *testing.T) {
		entry, _, _ := quarantined(t)
		if _, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{Token: entry.Token, Action: protocol.LeftoverActionKeep}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(entry.WorktreePath, "notes.txt")); err != nil {
			t.Fatalf("kept, but not in its place: %v", err)
		}
	})
	t.Run("cannot go back", func(t *testing.T) {
		entry, at, _ := quarantined(t)
		if err := os.Mkdir(entry.WorktreePath, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := retireApproved(t, d, entry.Token); err == nil || !strings.Contains(err.Error(), at) {
			t.Fatalf("err = %v, want it to say the worktree is at %s", err, at)
		}
		if _, err := os.Stat(filepath.Join(at, "notes.txt")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("git forgot it", func(t *testing.T) {
		entry, at, git := quarantined(t)
		if err := os.RemoveAll(git(at, "rev-parse", "--absolute-git-dir")); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := retireApproved(t, d, entry.Token); err == nil || !strings.Contains(err.Error(), at) {
				t.Fatalf("err = %v, want it to say what is left is at %s", err, at)
			}
		}
		if err := os.RemoveAll(at); err != nil {
			t.Fatal(err)
		}
		if res, err := retireApproved(t, d, entry.Token); err != nil || !res.GetResolved() {
			t.Fatalf("retire = %+v, %v", res, err)
		}
	})
}

// A worktree that is not in its place is only gone if git has it nowhere.
func TestRetireLeftoverNotInItsPlace(t *testing.T) {
	d := meshDaemon(t, "a")
	t.Run("moved by hand", func(t *testing.T) {
		entry, git := orphanWorktree(t, d)
		at := filepath.Join(filepath.Dir(entry.Repo), "elsewhere")
		git(entry.Repo, "worktree", "move", entry.WorktreePath, at)
		if _, err := retireApproved(t, d, entry.Token); err == nil || !strings.Contains(err.Error(), "elsewhere") {
			t.Fatalf("err = %v, want it to say where the worktree is", err)
		}
		if _, ok := d.promotions.Get(entry.Token); !ok {
			t.Fatal("the entry was dropped")
		}
	})
	t.Run("removed by hand", func(t *testing.T) {
		entry, git := orphanWorktree(t, d)
		git(entry.Repo, "worktree", "add", "-q", "--detach", entry.Repo+"-other") // one with no token
		git(entry.Repo, "worktree", "remove", "--force", entry.WorktreePath)
		if res, err := retireApproved(t, d, entry.Token); err != nil || !res.GetResolved() {
			t.Fatalf("retire = %+v, %v", res, err)
		}
	})
	t.Run("repository removed", func(t *testing.T) {
		entry, _ := orphanWorktree(t, d)
		if err := os.RemoveAll(filepath.Dir(entry.Repo)); err != nil {
			t.Fatal(err)
		}
		if res, err := retireApproved(t, d, entry.Token); err != nil || !res.GetResolved() {
			t.Fatalf("retire = %+v, %v", res, err)
		}
	})
}
