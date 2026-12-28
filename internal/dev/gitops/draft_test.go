package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-q", "-m", "chore: initial commit")
	return dir
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestAddWorktreeSuggestedSlugAndCollisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	// 1. Clean suggested slug is used directly.
	made1, err := AddWorktree(ctx, repo, NewWorktree{Suggest: "fix-auth-race"})
	if err != nil {
		t.Fatalf("AddWorktree(1): %v", err)
	}
	if made1.Branch != "fix-auth-race" {
		t.Fatalf("made1.Branch = %q, want fix-auth-race", made1.Branch)
	}

	// 2. Branch ref collision appends -<shortID>.
	made2, err := AddWorktree(ctx, repo, NewWorktree{Suggest: "fix-auth-race"})
	if err != nil {
		t.Fatalf("AddWorktree(2): %v", err)
	}
	if !strings.HasPrefix(made2.Branch, "fix-auth-race-") || len(made2.Branch) != len("fix-auth-race-")+idLen {
		t.Fatalf("made2.Branch = %q, want fix-auth-race-<6chars>", made2.Branch)
	}

	// 3. Worktree directory collision (without existing git ref) also appends -<shortID>.
	parent := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".worktrees")
	if err := os.MkdirAll(filepath.Join(parent, "dir-collision"), 0o755); err != nil {
		t.Fatal(err)
	}
	made3, err := AddWorktree(ctx, repo, NewWorktree{Suggest: "dir-collision"})
	if err != nil {
		t.Fatalf("AddWorktree(3): %v", err)
	}
	if !strings.HasPrefix(made3.Branch, "dir-collision-") {
		t.Fatalf("made3.Branch = %q, want dir-collision-<shortID>", made3.Branch)
	}

	// 4. Invalid Suggest falls back cleanly to freeBranch.
	made4, err := AddWorktree(ctx, repo, NewWorktree{Suggest: "12345"})
	if err != nil {
		t.Fatalf("AddWorktree(4): %v", err)
	}
	if strings.HasPrefix(made4.Branch, "12345") {
		t.Fatalf("invalid suggest should fall back to freeBranch, got %q", made4.Branch)
	}

	// 5. Descendant ref namespace collision (refs/heads/feature/sub blocks "feature").
	runGitCmd(t, repo, "branch", "feature/sub")
	made5, err := AddWorktree(ctx, repo, NewWorktree{Suggest: "feature"})
	if err != nil {
		t.Fatalf("AddWorktree(5 descendant ref): %v", err)
	}
	if !strings.HasPrefix(made5.Branch, "feature-") {
		t.Fatalf("made5.Branch = %q, want feature-<shortID> due to refs/heads/feature/sub", made5.Branch)
	}

	// 6. Dangling symlink at destination worktree path is detected via os.Lstat.
	if err := os.Symlink(filepath.Join(parent, "nonexistent-target"), filepath.Join(parent, "symlink-target")); err != nil {
		t.Fatal(err)
	}
	made6, err := AddWorktree(ctx, repo, NewWorktree{Suggest: "symlink-target"})
	if err != nil {
		t.Fatalf("AddWorktree(6 dangling symlink): %v", err)
	}
	if !strings.HasPrefix(made6.Branch, "symlink-target-") {
		t.Fatalf("made6.Branch = %q, want symlink-target-<shortID> due to dangling symlink", made6.Branch)
	}

	// 7. Post-truncation all-digit slug rejected.
	if got := sanitizeBranchSlug(strings.Repeat("1", 40) + "-abc"); got != "" {
		t.Fatalf("post-truncation all-digit slug accepted: %q", got)
	}
}

func TestIsExcludedDraftPath(t *testing.T) {
	t.Parallel()
	excluded := []string{
		".env", ".env.local", "config/.env.production",
		"certs/server.pem", "tls.key", "keystore.p12", "app.pfx",
		"aws_credentials.json", "secrets/credentials/prod.yaml",
		".ssh/id_rsa", ".ssh/id_ed25519", "id_ed25519.pub",
		"package-lock.json", "web/pnpm-lock.yaml", "yarn.lock", "go.sum", "Cargo.lock",
		"internal/wire/protocol/session.pb.go", "assets/bundle.min.js",
	}
	for _, p := range excluded {
		if !IsExcludedDraftPath(p) {
			t.Errorf("IsExcludedDraftPath(%q) = false, want true", p)
		}
	}
	allowed := []string{
		"main.go", "internal/app/daemon/textmodel.go", "README.md", "go.mod", "package.json",
	}
	for _, p := range allowed {
		if IsExcludedDraftPath(p) {
			t.Errorf("IsExcludedDraftPath(%q) = true, want false", p)
		}
	}
}

func TestCollectCommitDraftContextHardening(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	// Add files: one huge file, one small normal file, one sensitive file, one lockfile, one untracked file.
	writeFile := func(name, content string) {
		t.Helper()
		full := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("a_huge.txt", "base\n")
	writeFile("z_small.go", "package main\n")
	writeFile(".env.local", "OLD=1\n")
	writeFile("go.sum", "old sum\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-q", "-m", "feat: add baseline files")

	// Modify all tracked files + add untracked file with secret-like body.
	writeFile("a_huge.txt", strings.Repeat("giant line of text 0123456789\n", 400))
	writeFile("z_small.go", "package main\nfunc Hello() string { return \"world\" }\n")
	writeFile(".env.local", "SUPER_SECRET_TOKEN=must-never-leak\n")
	writeFile("go.sum", "github.com/foo/bar v1.0.0 h1:LOCKFILE_NOISE\n")
	writeFile("untracked_notes.txt", "UNTRACKED_SECRET_CONTENT_MUST_NOT_APPEAR\n")

	// 1. Working-tree mode (nothing staged).
	got, err := CollectCommitDraftContext(ctx, repo)
	if err != nil {
		t.Fatalf("CollectCommitDraftContext(wt): %v", err)
	}
	if !strings.Contains(got, "feat: add baseline files") {
		t.Errorf("missing recent commit subject in:\n%s", got)
	}
	if !strings.Contains(got, "untracked_notes.txt") {
		t.Errorf("missing untracked filename in:\n%s", got)
	}
	if strings.Contains(got, "UNTRACKED_SECRET_CONTENT_MUST_NOT_APPEAR") {
		t.Fatalf("untracked file content leaked into draft context!")
	}
	if strings.Contains(got, "SUPER_SECRET_TOKEN") || strings.Contains(got, "must-never-leak") {
		t.Fatalf(".env.local content leaked into draft context!")
	}
	if strings.Contains(got, "LOCKFILE_NOISE") {
		t.Fatalf("go.sum lockfile content leaked into draft context!")
	}
	// Per-file budget ensures a_huge.txt does NOT starve z_small.go!
	if !strings.Contains(got, "func Hello()") {
		t.Fatalf("small file z_small.go was starved by huge file:\n%s", got)
	}

	// 2. Partial selection, mixed staged/unstaged, deselection, renames, and amend.
	runGitCmd(t, repo, "add", "z_small.go")
	selCtx, err := CollectCommitDraftContextWithOptions(ctx, repo, DraftOptions{
		Kind:  "commit",
		Paths: []string{"z_small.go"},
	})
	if err != nil {
		t.Fatalf("CollectCommitDraftContextWithOptions(selected): %v", err)
	}
	if !strings.Contains(selCtx, "func Hello()") {
		t.Errorf("expected selected z_small.go diff:\n%s", selCtx)
	}
	if strings.Contains(selCtx, "giant line of text") {
		t.Errorf("deselected a_huge.txt leaked into selected commit context")
	}

	// Mixed staged + unstaged on the SAME selected file: both changes included without mutating index.
	writeFile("z_small.go", "package main\nfunc Hello() string { return \"world\" }\nfunc Extra() {}\n")
	mixedCtx, err := CollectCommitDraftContextWithOptions(ctx, repo, DraftOptions{
		Kind:  "commit",
		Paths: []string{"z_small.go"},
	})
	if err != nil {
		t.Fatalf("CollectCommitDraftContextWithOptions(mixed): %v", err)
	}
	if !strings.Contains(mixedCtx, "func Hello()") || !strings.Contains(mixedCtx, "func Extra()") {
		t.Errorf("mixed staged+unstaged changes missing:\n%s", mixedCtx)
	}

	// Amend mode includes HEAD commit message and diff.
	amendCtx, err := CollectCommitDraftContextWithOptions(ctx, repo, DraftOptions{
		Kind:  "commit",
		Amend: true,
	})
	if err != nil {
		t.Fatalf("CollectCommitDraftContextWithOptions(amend): %v", err)
	}
	if !strings.Contains(amendCtx, "feat: add baseline files") {
		t.Errorf("amend context missing HEAD commit message:\n%s", amendCtx)
	}

	// 3. MERGE_MSG guard refuses commit drafting during merge.
	if err := os.WriteFile(filepath.Join(repo, ".git", "MERGE_MSG"), []byte("Merge branch 'x'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CollectCommitDraftContext(ctx, repo); err == nil || !strings.Contains(err.Error(), "MERGE_MSG") {
		t.Fatalf("expected MERGE_MSG refusal, got %v", err)
	}
}

func TestLiteralPathspecsAndSubfolderScoping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	writeFile := func(name, content string) {
		t.Helper()
		full := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// File with Git wildcard/pathspec characters alongside an excluded secret file.
	writeFile("*.txt", "base\n")
	writeFile(".env", "OLD=1\n")
	writeFile("pkg/a.go", "package pkg\n")
	writeFile("other/b.go", "package other\n")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-q", "-m", "chore: baseline")

	writeFile("*.txt", "literal wildcard edit\n")
	writeFile(".env", "SECRET_WILDCARD_MUST_NOT_LEAK=1\n")
	writeFile("pkg/a.go", "package pkg\nfunc InScope() {}\n")
	writeFile("other/b.go", "package other\nfunc OutOfScope() {}\n")

	// 1. Literal pathspec prevents "*.txt" from expanding and pulling in other files.
	got, err := CollectCommitDraftContextWithOptions(ctx, repo, DraftOptions{
		Kind:  "commit",
		Paths: []string{"*.txt"},
	})
	if err != nil {
		t.Fatalf("literal pathspec diff: %v", err)
	}
	if !strings.Contains(got, "literal wildcard edit") {
		t.Fatalf("missing literal wildcard file diff:\n%s", got)
	}
	if strings.Contains(got, "SECRET_WILDCARD_MUST_NOT_LEAK") || strings.Contains(got, "OutOfScope") {
		t.Fatalf("pathspec wildcard expanded to other files:\n%s", got)
	}

	// 2. Subfolder scope restricts diffs strictly to pkg/ and refuses paths outside pkg/.
	scoped, err := CollectCommitDraftContextWithOptions(ctx, repo, DraftOptions{
		Kind:        "commit",
		ScopeSubdir: "pkg",
	})
	if err != nil {
		t.Fatalf("scoped diff: %v", err)
	}
	if !strings.Contains(scoped, "InScope") {
		t.Fatalf("missing in-scope file:\n%s", scoped)
	}
	if strings.Contains(scoped, "OutOfScope") || strings.Contains(scoped, "SECRET_WILDCARD_MUST_NOT_LEAK") {
		t.Fatalf("out-of-scope file leaked into subfolder draft:\n%s", scoped)
	}
	if _, err := CollectCommitDraftContextWithOptions(ctx, repo, DraftOptions{
		Kind:        "commit",
		ScopeSubdir: "pkg",
		Paths:       []string{"other/b.go"},
	}); err == nil {
		t.Fatal("expected out-of-scope selected path to be rejected")
	}
}

func TestPRBasePrefersRemoteTrackingRefOverDivergedLocal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bare := filepath.Join(t.TempDir(), "origin.git")
	runGitCmd(t, t.TempDir(), "init", "-q", "--bare", bare)
	repo := initTestRepo(t)
	runGitCmd(t, repo, "remote", "add", "origin", bare)
	runGitCmd(t, repo, "push", "-q", "-u", "origin", "main")

	// Create feature branch off origin/main.
	runGitCmd(t, repo, "switch", "-c", "feat-remote-base")
	if err := os.WriteFile(filepath.Join(repo, "feat.go"), []byte("package feat\nfunc FeatureChange() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repo, "add", "feat.go")
	runGitCmd(t, repo, "commit", "-q", "-m", "feat: add feature change")

	// Advance local main (without pushing to origin/main) with a diverging commit.
	runGitCmd(t, repo, "switch", "main")
	if err := os.WriteFile(filepath.Join(repo, "local_only.txt"), []byte("LOCAL_DIVERGED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repo, "add", "local_only.txt")
	runGitCmd(t, repo, "commit", "-q", "-m", "chore: local diverged main")
	runGitCmd(t, repo, "switch", "feat-remote-base")

	res, err := CollectPRDraftContextWithOptions(ctx, repo, DraftOptions{Kind: "pr", Base: "main"})
	if err != nil {
		t.Fatalf("CollectPRDraftContextWithOptions: %v", err)
	}
	if res.ResolvedBase != "main" {
		t.Fatalf("ResolvedBase = %q, want main", res.ResolvedBase)
	}
	if !strings.Contains(res.Context, "FeatureChange") {
		t.Fatalf("missing feature change:\n%s", res.Context)
	}
}

func TestCollectPRDraftContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initTestRepo(t)

	runGitCmd(t, repo, "switch", "-c", "feat-demo")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "prod.key"), []byte("PRIVATE_KEY_DATA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-q", "-m", "feat: add app runner")

	got, err := CollectPRDraftContext(ctx, repo, "main")
	if err != nil {
		t.Fatalf("CollectPRDraftContext: %v", err)
	}
	if !strings.Contains(got, "feat: add app runner") || !strings.Contains(got, "func Run()") {
		t.Fatalf("missing commit or diff in PR context:\n%s", got)
	}
	if strings.Contains(got, "PRIVATE_KEY_DATA") {
		t.Fatalf("sensitive .key content leaked into PR context!")
	}
}
