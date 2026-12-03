package sshdirect

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func initSSHRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc base() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.go")
	runGit("commit", "-m", "initial")
	return repo
}

func runSSHGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSSHDirectLatestTurnConsistentUnsupported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	useFakeSSH(t)
	ctx := context.Background()
	repo := initSSHRepo(t)
	h := config.SSHHost{Name: "fake", Host: "127.0.0.1"}

	assertUnsupported := func(name string, err error) {
		t.Helper()
		var coded *protocol.CodedError
		if !errors.As(err, &coded) || coded.Code != protocol.CodeUnsupported {
			t.Fatalf("%s: err = %v, want CodeUnsupported", name, err)
		}
	}

	_, err := GitScopedChanges(ctx, h, "", "", &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "s1",
	})
	assertUnsupported("GitScopedChanges(latest_turn)", err)

	_, err = GitDiff(ctx, h, "", "", &protocol.GitDiff{
		Root:       repo,
		Path:       "a.go",
		Checkpoint: "1111111111111111111111111111111111111111",
	})
	assertUnsupported("GitDiff(checkpoint)", err)

	_, err = GitDiff(ctx, h, "", "", &protocol.GitDiff{
		Root:      repo,
		Path:      "a.go",
		SessionId: "s1",
	})
	assertUnsupported("GitDiff(session_id)", err)

	_, err = GitDiffSearch(ctx, h, "", "", &protocol.GitDiffSearch{
		Root:      repo,
		Query:     "base",
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "s1",
	})
	assertUnsupported("GitDiffSearch(latest_turn)", err)
}

func TestSSHDirectDiffSearchStreamingUntrackedAndMergeParity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	useFakeSSH(t)
	ctx := context.Background()
	repo := initSSHRepo(t)
	h := config.SSHHost{Name: "fake", Host: "127.0.0.1"}

	// Create a merge commit so we verify first-parent parity across GitShow, GitDiff, and GitDiffSearch.
	runSSHGit(t, repo, "checkout", "-b", "side")
	if err := os.WriteFile(filepath.Join(repo, "merged.go"), []byte("package a\nfunc mergeNeedle() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runSSHGit(t, repo, "add", "merged.go")
	runSSHGit(t, repo, "commit", "-m", "side work")
	runSSHGit(t, repo, "checkout", "main")
	if err := os.WriteFile(filepath.Join(repo, "mainonly.go"), []byte("package a\nfunc mainOnly() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runSSHGit(t, repo, "add", "mainonly.go")
	runSSHGit(t, repo, "commit", "-m", "main work")
	runSSHGit(t, repo, "merge", "--no-ff", "side", "-m", "merge side")
	mergeHash := runSSHGit(t, repo, "rev-parse", "HEAD")

	// P1 #17: GitShow, GitDiff(commit), and GitDiffSearch(commit) all see merged.go on the merge commit.
	info, err := GitShow(ctx, h, "", "", &protocol.GitShow{Root: repo, Hash: mergeHash})
	if err != nil {
		t.Fatalf("GitShow(merge): %v", err)
	}
	if len(info.GetFiles()) != 1 || info.GetFiles()[0].GetPath() != "merged.go" {
		t.Fatalf("GitShow(merge) files = %+v, want [merged.go]", info.GetFiles())
	}
	mergeDiff, err := GitDiff(ctx, h, "", "", &protocol.GitDiff{Root: repo, Path: "merged.go", Commit: mergeHash})
	if err != nil {
		t.Fatalf("GitDiff(merge): %v", err)
	}
	if len(mergeDiff.GetLines()) == 0 {
		t.Fatal("GitDiff(merge) returned empty diff for merge commit file")
	}
	mergeSearch, err := GitDiffSearch(ctx, h, "", "", &protocol.GitDiffSearch{
		Root:      repo,
		Query:     "mergeNeedle",
		DiffScope: protocol.DiffScopeCommit,
		Commit:    mergeHash,
	})
	if err != nil {
		t.Fatalf("GitDiffSearch(merge): %v", err)
	}
	if len(mergeSearch.GetMatches()) != 1 || mergeSearch.GetMatches()[0].GetPath() != "merged.go" {
		t.Fatalf("GitDiffSearch(merge) = %+v", mergeSearch)
	}

	// P1 #9 + P1 #16 + P2 #10: Add tracked edit + untracked text + symlink escaping root.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "leak.txt"), []byte("sshSearchToken OUTSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(filepath.Join(outside, "leak.txt"), filepath.Join(repo, "sym-escape.txt"))
	_ = os.Symlink(outside, filepath.Join(repo, "symdir"))

	runSSHGit(t, repo, "checkout", "-b", "feat/ssh-search")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc base() {}\nfunc sshSearchToken() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("line with sshSearchToken\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Uncommitted search finds BOTH tracked edit and eligible untracked file, skipping symlink to outside.
	sr, err := GitDiffSearch(ctx, h, "", "", &protocol.GitDiffSearch{
		Root:      repo,
		Query:     "sshSearchToken",
		DiffScope: protocol.DiffScopeUncommitted,
	})
	if err != nil {
		t.Fatalf("GitDiffSearch(uncommitted): %v", err)
	}
	paths := map[string]bool{}
	for _, m := range sr.GetMatches() {
		paths[m.GetPath()] = true
	}
	if !paths["a.go"] || !paths["untracked.txt"] || paths["sym-escape.txt"] {
		t.Fatalf("GitDiffSearch(uncommitted) paths = %v, want a.go + untracked.txt only", paths)
	}

	// Branch search also finds untracked file and respects MaxMatches early stop.
	srCap, err := GitDiffSearch(ctx, h, "", "", &protocol.GitDiffSearch{
		Root:       repo,
		Query:      "sshSearchToken",
		DiffScope:  protocol.DiffScopeBranch,
		Base:       "auto",
		MaxMatches: 1,
	})
	if err != nil {
		t.Fatalf("GitDiffSearch(branch, max=1): %v", err)
	}
	if len(srCap.GetMatches()) != 1 || !srCap.GetTruncated() {
		t.Fatalf("expected capped truncated branch search, got len=%d truncated=%v", len(srCap.GetMatches()), srCap.GetTruncated())
	}

	// P1 #2 + P2 #10: Unchanged tracked file must NOT invent additions; escaping paths rejected.
	unchanged, err := GitDiff(ctx, h, "", "", &protocol.GitDiff{
		Root: repo,
		Path: "mainonly.go",
		Base: "auto",
	})
	if err != nil {
		t.Fatalf("GitDiff(unchanged tracked): %v", err)
	}
	if len(unchanged.GetLines()) != 0 {
		t.Fatalf("unchanged tracked file invented diff lines: %+v", unchanged.GetLines())
	}
	if _, err := GitDiff(ctx, h, "", "", &protocol.GitDiff{Root: repo, Path: "../outside.txt"}); err == nil {
		t.Fatal("expected error for escaping ../ path in SSH GitDiff")
	}
	symDirDiff, err := GitDiff(ctx, h, "", "", &protocol.GitDiff{Root: repo, Path: "symdir/leak.txt"})
	if err == nil {
		for _, l := range symDirDiff.GetLines() {
			if strings.Contains(l.GetText(), "OUTSIDE") {
				t.Fatal("SSH GitDiff leaked file via intermediate symlink!")
			}
		}
	}

	// P1 #16: gitBaseStatus must skip symlink-to-outside safely.
	scBranch, err := GitScopedChanges(ctx, h, "", "", &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeBranch,
		Base:      "auto",
	})
	if err != nil {
		t.Fatalf("GitScopedChanges(branch): %v", err)
	}
	for _, f := range scBranch.GetFiles() {
		if f.GetPath() == "sym-escape.txt" {
			t.Fatalf("SSH gitBaseStatus included symlink untracked file: %+v", f)
		}
	}
}
