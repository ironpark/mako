package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestIsGitURLAndParseGitURL(t *testing.T) {
	t.Parallel()
	valid := []struct {
		raw        string
		wantName   string
		wantOwner  string
		wantRemote string
	}{
		{"https://github.com/ironpark/mako.git", "mako", "github.com/ironpark", "github.com/ironpark/mako"},
		{"https://github.com/ironpark/mako", "mako", "github.com/ironpark", "github.com/ironpark/mako"},
		{"git@github.com:ironpark/mako.git", "mako", "github.com/ironpark", "github.com/ironpark/mako"},
		{"ssh://git@gitlab.com/group/sub/project.git", "project", "gitlab.com/sub", "gitlab.com/group/sub/project"},
		{"file:///tmp/demo-repo.git", "demo-repo", "", ""},
	}
	for _, tc := range valid {
		if !IsGitURL(tc.raw) {
			t.Errorf("IsGitURL(%q) = false, want true", tc.raw)
		}
		name, owner, remote, err := ParseGitURL(tc.raw)
		if err != nil {
			t.Errorf("ParseGitURL(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if name != tc.wantName || owner != tc.wantOwner || remote != tc.wantRemote {
			t.Errorf("ParseGitURL(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.raw, name, owner, remote, tc.wantName, tc.wantOwner, tc.wantRemote)
		}
	}

	invalid := []string{
		"",
		"/Users/ironpark/Projects/mako",
		"./mako",
		"~/Projects/mako",
		"--upload-pack=evil",
		"ext::sh -c evil",
		"https://github.com/ironpark/mako with spaces",
	}
	for _, raw := range invalid {
		if IsGitURL(raw) {
			t.Errorf("IsGitURL(%q) = true, want false", raw)
		}
		if _, _, _, err := ParseGitURL(raw); err == nil {
			t.Errorf("ParseGitURL(%q) expected error", raw)
		}
	}
}

func TestCloneLocalBareRepoAndReuse(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	bare := filepath.Join(t.TempDir(), "sample.git")
	if out, err := exec.Command("git", "init", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v: %s", err, out)
	}
	// Push one initial commit so the bare repo is non-empty.
	seed := filepath.Join(t.TempDir(), "seed")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "init")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "README.md")
	runGit(seed, "commit", "-m", "init")
	runGit(seed, "remote", "add", "origin", bare)
	runGit(seed, "push", "-u", "origin", "HEAD")

	dest := filepath.Join(t.TempDir(), "projects", "sample")
	url := "file://" + bare
	res, err := CloneWithInfo(t.Context(), url, dest)
	if err != nil {
		t.Fatalf("CloneWithInfo: %v", err)
	}
	if res.AlreadyExisted {
		t.Fatalf("expected fresh clone, got AlreadyExisted=true")
	}
	if _, err := os.Stat(filepath.Join(res.Path, "README.md")); err != nil {
		t.Fatalf("cloned file missing: %v", err)
	}

	// Second clone to same destination with same URL reuses existing repo cleanly.
	res2, err := CloneWithInfo(t.Context(), url, dest)
	if err != nil {
		t.Fatalf("second CloneWithInfo: %v", err)
	}
	if !res2.AlreadyExisted || res2.Path != res.Path {
		t.Fatalf("expected AlreadyExisted reuse at %s, got %+v", res.Path, res2)
	}

	// Non-empty non-matching directory must fail cleanly.
	other := filepath.Join(t.TempDir(), "occupied")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CloneWithInfo(t.Context(), url, other); err == nil {
		t.Fatal("expected error cloning into non-empty non-matching directory")
	}
}

// A clone cut short leaves nothing where it was going, and the next one is a
// clone of its own; a folder an unfinished clone was left in before is refused
// rather than taken for one.
func TestACloneCutShortIsNotTakenForOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ssh is a shell script")
	}
	bare := filepath.Join(t.TempDir(), "sample.git")
	seed, git := cliRepo(t)
	write(t, seed, "README.md", "hello\n")
	git("add", ".")
	git("commit", "-qm", "init")
	git("clone", "-q", "--bare", ".", bare)

	// ssh that says it was run, and then either waits or serves the repository.
	bin := t.TempDir()
	started, serve := filepath.Join(bin, "started"), filepath.Join(bin, "serve")
	ssh := filepath.Join(bin, "ssh.sh")
	script := "#!/bin/sh\ntouch '" + started + "'\n[ -e '" + serve + "' ] || exec sleep 300\nexec git upload-pack '" + bare + "'\n"
	if err := os.WriteFile(ssh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", ssh)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	const url = "git@example.com:me/sample.git"

	parent := t.TempDir()
	dest := filepath.Join(parent, "sample")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := CloneWithInfo(ctx, url, dest)
		done <- err
	}()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the clone reached no remote")
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a clone cut short succeeded")
	}
	if left, _ := os.ReadDir(parent); len(left) != 0 {
		t.Fatalf("left %v", left)
	}

	if err := os.WriteFile(serve, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := CloneWithInfo(t.Context(), url, dest)
	if err != nil || res.AlreadyExisted {
		t.Fatalf("the next clone: %+v, %v", res, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "README.md")); string(b) != "hello\n" {
		t.Fatalf("README.md %q", b)
	}
	if left, _ := os.ReadDir(parent); len(left) != 1 {
		t.Fatalf("left %v", left)
	}

	// What a clone killed before it fetched anything left behind.
	broken := filepath.Join(parent, "broken")
	git("init", "-q", broken)
	git("-C", broken, "remote", "add", "origin", url)
	if res, err := CloneWithInfo(t.Context(), url, broken); err == nil {
		t.Fatalf("took an unfinished clone for one: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(broken, ".git")); err != nil {
		t.Fatalf("the refused folder was touched: %v", err)
	}
}

// A clone of a repository with nothing in it yet is whole, and is reused.
func TestCloneOfAnEmptyRepositoryIsReused(t *testing.T) {
	t.Parallel()
	_, git := cliRepo(t)
	bare := filepath.Join(t.TempDir(), "empty.git")
	git("init", "-q", "--bare", bare)
	dest := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(dest, 0o755); err != nil { // an empty folder takes the clone
		t.Fatal(err)
	}
	for i, existed := range []bool{false, true} {
		res, err := CloneWithInfo(t.Context(), "file://"+bare, dest)
		if err != nil || res.AlreadyExisted != existed {
			t.Fatalf("clone %d: %+v, %v", i, res, err)
		}
	}
}
