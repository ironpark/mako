//go:build unix

package gitops

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A hook that runs out of time is killed with what it started, and leaves
// the time it was told to keep: a teardown_cmd that hangs leaves git time
// to remove its worktree.
func TestWorktreeHookTimesOutWithItsChildren(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := runWorktreeHook(ctx, 2*time.Second, dir, dir, "b", "main", `sleep 60 & echo $! > child.pid; wait`)
	if err == nil || !strings.Contains(err.Error(), "ran out of its") {
		t.Fatalf("err = %v", err)
	}
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Fatalf("the hook took %v, more than the 1s it had", took)
	}
	if ctx.Err() != nil {
		t.Fatal("the hook took the time it was to leave")
	}
	b, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the hook's child %d outlived it", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// hookedRepo is a repository with a change to a.txt and a hook of name, which
// says it runs by making the file it is told in $STARTED.
func hookedRepo(t *testing.T, name, script string) (root, started string) {
	t.Helper()
	root, git := cliRepo(t)
	write(t, root, "a.txt", "one\n")
	git("add", ".")
	git("commit", "-qm", "first")
	write(t, root, "a.txt", "two\n")
	started = filepath.Join(t.TempDir(), "started")
	t.Setenv("STARTED", started)
	hook := filepath.Join(root, ".git", "hooks", name)
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return root, started
}

// waitFor waits until done says so.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
	}
}

// A git that runs out of time in a hook that hangs removes its lock, for the
// next git to work, and takes what the hook started with it, even what does
// not listen when asked to end and holds the output open.
func TestGitOutOfTimeLeavesNoLock(t *testing.T) {
	for name, script := range map[string]string{
		"a child that ends when asked": `sleep 300 & echo $! > "$STARTED.new"; mv "$STARTED.new" "$STARTED"; wait`,
		"a child that does not listen": `(trap '' TERM; exec sleep 300) & echo $! > "$STARTED.new"; mv "$STARTED.new" "$STARTED"; wait`,
	} {
		t.Run(name, func(t *testing.T) {
			root, started := hookedRepo(t, "pre-commit", script)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "m", Paths: []string{"a.txt"}})
				done <- err
			}()
			var pid int
			waitFor(t, "the hook", func() bool {
				b, _ := os.ReadFile(started)
				pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				return pid > 0
			})
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if _, err := os.Stat(filepath.Join(root, ".git", "index.lock")); err != nil {
				t.Fatalf("git holds no lock in its hook: %v", err)
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("committed")
				}
			case <-time.After(time.Minute):
				t.Fatal("the commit still waits on its hook")
			}
			if _, err := os.Stat(filepath.Join(root, ".git", "index.lock")); !os.IsNotExist(err) {
				t.Fatalf("index.lock left: %v", err)
			}
			waitFor(t, "the hook's child to end", func() bool { return syscall.Kill(pid, 0) != nil })
			if _, err := gitOut(t.Context(), root, nil, "add", "a.txt"); err != nil {
				t.Fatalf("the next git: %v", err)
			}
		})
	}
}

// A commit is done when git is, though its hook left something running that
// holds its output open.
func TestCommitDoesNotWaitOnWhatItsHookLeft(t *testing.T) {
	root, started := hookedRepo(t, "post-commit", `sleep 300 & echo $! > "$STARTED"`)
	done := make(chan error, 1)
	go func() {
		_, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "m", Paths: []string{"a.txt"}})
		done <- err
	}()
	t.Cleanup(func() {
		b, _ := os.ReadFile(started)
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a commit that was made: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the commit waits on what its hook left")
	}
}

// A teardown_cmd that runs out of time does not fail the removal: the
// worktree goes, and the output says the teardown_cmd ran out.
func TestRemoveWorktreeAfterATeardownThatHangs(t *testing.T) {
	t.Parallel()
	_, w := removeRepo(t, `"sleep 60"`)
	ctx, cancel := context.WithTimeout(context.Background(), removeReserve+2*time.Second)
	defer cancel()
	out, err := RemoveWorktree(ctx, w, RemoveWorktreeOptions{Trusted: trustAll})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "teardown_cmd failed (ran out of its") {
		t.Fatalf("output = %q", out)
	}
	if _, err := os.Stat(w.GetPath()); !os.IsNotExist(err) {
		t.Fatal("worktree left")
	}
}

// A repository's config is read only as a regular file of a bounded
// size inside it: a FIFO is not waited on, which would hold up every
// worktree of the repository, and a file too large or one through a link
// out of the repository is refused.
func TestWorktreeConfigReadIsBounded(t *testing.T) {
	t.Parallel()
	for name, mk := range map[string]func(t *testing.T, root string){
		"fifo": func(t *testing.T, root string) {
			if err := syscall.Mkfifo(filepath.Join(root, ".mako", "worktree.toml"), 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		},
		"too large": func(t *testing.T, root string) {
			write(t, root, ".mako/worktree.toml", "# "+strings.Repeat("x", maxWorktreeConfig)+"\n")
		},
		"linked out": func(t *testing.T, root string) {
			out := filepath.Join(t.TempDir(), "worktree.toml")
			write(t, filepath.Dir(out), "worktree.toml", "setup_cmd = \"true\"\n")
			if err := os.Symlink(out, filepath.Join(root, ".mako", "worktree.toml")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := cliRepo(t)
			if err := os.MkdirAll(filepath.Join(root, ".mako"), 0o700); err != nil {
				t.Fatal(err)
			}
			mk(t, root)
			done := make(chan error, 1)
			go func() {
				_, err := LoadWorktreeConfig(root)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("config read")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("reading the config waited")
			}
		})
	}
}
