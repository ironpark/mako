package gitstat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/protocol"
)

// stackRepo is a repository with a stack a, b, c on main, a amended and
// main moved on since b and c were made: main is checked out.
func stackRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	root, git := cliRepo(t)
	write(t, root, "f.txt", "base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	for _, b := range []string{"a", "b", "c"} {
		git("switch", "-qc", b)
		write(t, root, b+".txt", b+"\n")
		git("add", ".")
		git("commit", "-qm", b+"1")
	}
	git("switch", "-q", "main")
	write(t, root, "m.txt", "main moved\n")
	git("add", ".")
	git("commit", "-qm", "m2")
	git("switch", "-q", "a")
	write(t, root, "a.txt", "a, amended\n")
	git("add", ".")
	git("commit", "-q", "--amend", "-m", "a1 amended")
	git("switch", "-q", "main")
	return root, git
}

func subjects(git func(args ...string) string, rng string) []string {
	return strings.Split(strings.TrimSpace(git("log", "--reverse", "--format=%s", rng)), "\n")
}

func TestRestackMovesEachBranchOntoTheOneBelow(t *testing.T) {
	root, git := stackRepo(t)
	out, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpRestack, Branch: "main", Branches: []string{"a", "b", "c"}})
	if err != nil {
		t.Fatalf("restack: %v\n%s", err, out)
	}
	for _, b := range []string{"a", "b", "c"} {
		if !strings.Contains(out, "Moved "+b) {
			t.Errorf("output does not say %s moved: %q", b, out)
		}
	}
	// Each branch's own commits, the amended a's once, on main as it is now.
	if got := strings.Join(subjects(git, "main..c"), ","); got != "a1 amended,b1,c1" {
		t.Fatalf("main..c = %s, want a1 (amended), b1, c1", got)
	}
	for below, b := range map[string]string{"main": "a", "a": "b", "b": "c"} {
		if parent, tip := strings.TrimSpace(git("rev-parse", b+"^")), strings.TrimSpace(git("rev-parse", below)); parent != tip {
			t.Errorf("%s is not on %s", b, below)
		}
	}
	if body, _ := os.ReadFile(filepath.Join(root, "a.txt")); len(body) != 0 {
		t.Fatalf("main's work tree has a.txt: the branch checked out was not checked out again")
	}
	if cur := strings.TrimSpace(git("branch", "--show-current")); cur != "main" {
		t.Fatalf("checked out %q after the restack, want main", cur)
	}

	// Again, nothing moves.
	out, err = Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpRestack, Branch: "main", Branches: []string{"a", "b", "c"}})
	if err != nil || !strings.Contains(out, "up to date") {
		t.Fatalf("restack again: %q %v", out, err)
	}
}

func TestRestackPushesWhatMovedWithALease(t *testing.T) {
	root, git := stackRepo(t)
	remote := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	git("remote", "add", "origin", remote)
	for _, b := range []string{"main", "a", "b", "c"} {
		git("push", "-q", "-u", "origin", b)
	}
	// Main moves on the remote alone: the bottom goes onto origin/main.
	git("switch", "-q", "-c", "elsewhere", "main")
	write(t, root, "r.txt", "remote\n")
	git("add", ".")
	git("commit", "-qm", "r3")
	git("push", "-q", "origin", "elsewhere:main")
	git("switch", "-q", "main")
	git("reset", "-q", "--hard", "HEAD")
	git("update-ref", "refs/remotes/origin/main", "main") // as if not fetched yet

	out, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpRestack, Branch: "origin/main", Branches: []string{"a", "b", "c"}, Force: true})
	if err != nil {
		t.Fatalf("restack: %v\n%s", err, out)
	}
	if got := strings.Join(subjects(git, "main..a"), ","); got != "r3,a1 amended" {
		t.Fatalf("main..a = %s: a was not moved onto the fetched origin/main", got)
	}
	for _, b := range []string{"a", "b", "c"} {
		local := strings.TrimSpace(git("rev-parse", b))
		pushed, err := exec.Command("git", "-C", remote, "rev-parse", b).Output()
		if err != nil || strings.TrimSpace(string(pushed)) != local {
			t.Errorf("%s was not pushed: remote %s, local %s (%v)", b, pushed, local, err)
		}
	}
}

func TestRestackStopsAtAConflict(t *testing.T) {
	root, git := cliRepo(t)
	write(t, root, "f.txt", "base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	git("switch", "-qc", "a")
	write(t, root, "f.txt", "a\n")
	git("commit", "-qam", "a1")
	git("switch", "-qc", "b")
	write(t, root, "f.txt", "b\n")
	git("commit", "-qam", "b1")
	git("switch", "-q", "a")
	write(t, root, "f.txt", "a, again\n")
	git("commit", "-q", "-a", "--amend", "-m", "a1 amended")
	git("switch", "-q", "main")

	out, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpRestack, Branch: "main", Branches: []string{"a", "b"}})
	if err == nil {
		t.Fatalf("restack went through a conflict: %s", out)
	}
	if !strings.Contains(out, "Stopped at b") || Operation(context.Background(), root) != "rebase" {
		t.Fatalf("restack did not stop in b's rebase: %q", out)
	}
	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpRestack, Branch: "main", Branches: []string{"a", "b"}}); err == nil || !strings.Contains(err.Error(), "under way") {
		t.Fatalf("restack in the middle of a rebase: %v", err)
	}
}

func TestRestackRefusesWhatIsNoStack(t *testing.T) {
	root, git := cliRepo(t)
	write(t, root, "f.txt", "base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	git("branch", "a")
	for _, r := range []*protocol.GitRun{
		{Branch: "main"},
		{Branch: "main", Branches: []string{"missing"}},
		{Branch: "main", Branches: []string{"a", "a"}},
		{Branch: "main", Branches: []string{"main"}},
		{Branch: "-x", Branches: []string{"a"}},
		{Branch: "nowhere", Branches: []string{"a"}},
	} {
		r.Root, r.Op = root, protocol.GitOpRestack
		if _, err := Run(t.Context(), r); err == nil {
			t.Errorf("restack %v of %q went through", r.GetBranches(), r.GetBranch())
		}
	}
}

func TestTempCheckout(t *testing.T) {
	root, git := cliRepo(t)
	write(t, root, "f.txt", "one\n")
	git("add", ".")
	git("commit", "-qm", "one")
	first := strings.TrimSpace(git("rev-parse", "HEAD"))
	write(t, root, "f.txt", "two\n")
	git("commit", "-qam", "two")

	dir, remove, err := TempCheckout(t.Context(), root, first)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "f.txt")); string(body) != "one\n" {
		t.Fatalf("the checkout has f.txt %q, want the first commit's", body)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(body) != "two\n" {
		t.Fatalf("the work tree changed: %q", body)
	}
	remove()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the checkout is still there: %v", err)
	}
	if list := git("worktree", "list"); strings.Contains(list, filepath.Base(dir)) {
		t.Fatalf("git still lists the checkout:\n%s", list)
	}
	if _, _, err := TempCheckout(t.Context(), root, strings.Repeat("0", 40)); err == nil {
		t.Fatal("checked out a commit the repository has not")
	}
	if _, _, err := TempCheckout(t.Context(), root, "--help"); err == nil {
		t.Fatal("checked out what is not a commit")
	}
}
