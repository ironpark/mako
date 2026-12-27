package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestHeadsNoticeAMovedWorktree: what is kept of a project's git is read
// again once it is headsFor old: a branch switched and a worktree moved or
// made there show then.
func TestHeadsNoticeAMovedWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, linked, moved := filepath.Join(root, "repo"), filepath.Join(root, "linked"), filepath.Join(root, "moved")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "first")
	git(repo, "worktree", "add", "-q", "-b", "one", linked)

	var h heads
	expire := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for dir, p := range h.known {
			p.at = p.at.Add(-headsFor)
			h.known[dir] = p
		}
	}
	check := func(dir, branch, wt string) {
		t.Helper()
		if p := h.of(dir); p.branch != branch || p.linked != wt {
			t.Errorf("%s: branch %q in worktree %q; want %q in %q", filepath.Base(dir), p.branch, p.linked, branch, wt)
		}
	}
	check(repo, "main", "")
	check(linked, "one", linked)
	check(moved, "", "")

	git(linked, "switch", "-q", "-c", "two")
	expire()
	check(linked, "two", linked)

	git(repo, "worktree", "move", linked, moved)
	expire()
	check(repo, "main", "")
	check(linked, "", "")
	check(moved, "two", moved)
}

// BenchmarkListSessions lists n saved sessions over 8 repositories, as
// watchState does every second.
func BenchmarkListSessions(b *testing.B) {
	for _, n := range []int{50, 200, 800} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			d := New(config.Default(), nil)
			d.dir = dir
			for i := range 8 {
				git := filepath.Join(dir, fmt.Sprint(i), ".git")
				for _, sub := range []string{"objects", "refs"} {
					if err := os.MkdirAll(filepath.Join(git, sub), 0o755); err != nil {
						b.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(git, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
					b.Fatal(err)
				}
			}
			for i := range n {
				project := filepath.Join(dir, fmt.Sprint(i%8))
				seedTestRecord(b, d, sessionstore.Record{
					ID:    fmt.Sprintf("s%05d", i),
					Def:   sessionstore.Definition{Agent: "claude", Request: &protocol.OpenSession{Agent: "claude", Project: project}},
					Place: sessionstore.Place{Project: project},
				})
			}
			b.ReportAllocs()
			for b.Loop() {
				d.listSessions()
			}
		})
	}
}
