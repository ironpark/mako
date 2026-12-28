package sshdirect

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func useFakeSSH(t *testing.T) {
	t.Helper()
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh")
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    shift # target
    break
  fi
  shift
done
exec /bin/sh -c "$*"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = oldBin })
}

func TestAgentInfosIncludesShell(t *testing.T) {
	t.Parallel()
	infos := AgentInfos([]string{"claude", "codex", "agy"})
	if len(infos) != 4 || infos[3].GetName() != "shell" {
		t.Fatalf("AgentInfos = %+v", infos)
	}
}

func TestParseGitStatusAndUnifiedDiff(t *testing.T) {
	t.Parallel()
	rawStatus := strings.Join([]string{"ROOT=/repo", "===STATUS===",
		"# branch.oid 123456",
		"# branch.head main",
		"# branch.upstream origin/main",
		"# branch.ab +2 -1",
		"1 .M N... 100644 100644 100644 aaa bbb src/app.go",
		"? newfile.txt",
		"2 R. N... 100644 100644 100644 aaa bbb R100 dst.go", "src.go",
		"", "===NUMSTAT===",
		"10\t3\tsrc/app.go",
		"-\t-\timg.png",
		"4\t0\t", "src.go", "dst.go",
		"", "===BRANCHES===", "main\nfeat/ssh\n",
		"===REMOTES===", "origin/HEAD\norigin/main\n",
		"===STASH===", "stash@{0}\t1700000000\tWIP on main\n",
	}, "\x00")
	ch := ParseGitStatusOutput(rawStatus)
	if ch.GetRoot() != "/repo" || ch.GetBranch() != "main" || ch.GetUpstream() != "origin/main" || ch.GetAhead() != 2 || ch.GetBehind() != 1 {
		t.Fatalf("unexpected header: %+v", ch)
	}
	if len(ch.GetFiles()) != 3 {
		t.Fatalf("files len = %d, want 3", len(ch.GetFiles()))
	}
	if f := ch.GetFiles()[0]; f.GetPath() != "dst.go" || f.GetFrom() != "src.go" || f.GetAdded() != 4 {
		t.Fatalf("the renamed file is %v", f)
	}
	if len(ch.GetBranches()) != 2 || len(ch.GetRemoteBranches()) != 1 || len(ch.GetStashes()) != 1 {
		t.Fatalf("branches=%v remotes=%v stashes=%v", ch.GetBranches(), ch.GetRemoteBranches(), ch.GetStashes())
	}

	rawDiff := `diff --git a/a.txt b/a.txt
--- a/a.txt
+++ b/a.txt
@@ -1,3 +1,3 @@
 keep
-old
+new
 tail
`
	d := oneFileDiff("a.txt", rawDiff)
	if d.GetBinary() || len(d.GetLines()) != 5 {
		t.Fatalf("diff lines = %d, want 5", len(d.GetLines()))
	}
	if d.Lines[0].Op != "@" || d.Lines[1].Op != " " || d.Lines[2].Op != "-" || d.Lines[2].Old != 2 || d.Lines[3].Op != "+" || d.Lines[3].New != 2 {
		t.Fatalf("unexpected diff lines: %+v", d.Lines)
	}
}

// TestDirectOpsViaFakeSSH uses a tiny fake `ssh` script that executes the
// remote command locally via `/bin/sh -c`, exercising the real Probe, ListDir,
// ReadFile, WriteFile, FileOp, StageFile, Search, and Git* code paths end to end.
// useFakeSSH has the test's ssh run the remote command on this machine:
// it skips all flags until "--", skips the target argument, and runs the
// remote command string through /bin/sh -c.

func TestDirectOpsViaFakeSSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	useFakeSSH(t)

	ctx := context.Background()
	host := config.SSHHost{ID: "test1", Name: "TestHost", Host: "fake.local"}

	// 1. Probe
	probe, err := sshremote.Probe(ctx, host, "")
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if probe.OS == "" || probe.Home == "" {
		t.Fatalf("incomplete probe: %+v", probe)
	}

	// 2. File ops: WriteFile, ReadFile, ListDir, FileOp, StageFile
	work := t.TempDir()
	filePath := filepath.Join(work, "hello.txt")
	if _, err := WriteFile(ctx, host, "", probe.Home, &protocol.WriteFile{
		Path: filePath,
		Data: []byte("hello remote ssh\nline 2\n"),
	}); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rf, err := ReadFile(ctx, host, "", probe.Home, &protocol.ReadFile{Path: filePath})
	if err != nil || string(rf.GetData()) != "hello remote ssh\nline 2\n" {
		t.Fatalf("ReadFile = (%q, %v)", string(rf.GetData()), err)
	}
	dir, err := ListDir(ctx, host, "", probe.Home, work)
	if err != nil || len(dir.GetEntries()) != 1 || dir.GetEntries()[0].GetName() != "hello.txt" {
		t.Fatalf("ListDir = (%+v, %v)", dir, err)
	}
	if _, err := FileOp(ctx, host, "", probe.Home, &protocol.FileOp{
		Op:   protocol.FileMkdir,
		Path: filepath.Join(work, "sub"),
	}); err != nil {
		t.Fatalf("FileOp mkdir: %v", err)
	}
	if _, err := FileOp(ctx, host, "", probe.Home, &protocol.FileOp{
		Op:   protocol.FileRename,
		Path: filePath,
		To:   filepath.Join(work, "sub", "renamed.txt"),
	}); err != nil {
		t.Fatalf("FileOp rename: %v", err)
	}

	// 3. Search
	sr, err := Search(ctx, host, "", probe.Home, &protocol.Search{Root: work, Files: true})
	if err != nil || !slices.Contains(sr.GetFiles(), "sub/renamed.txt") {
		t.Fatalf("Search files = (%+v, %v)", sr, err)
	}
	sr, err = Search(ctx, host, "", probe.Home, &protocol.Search{Root: work, Query: "remote ssh"})
	if err != nil || len(sr.GetMatches()) != 1 || !strings.Contains(sr.GetMatches()[0].GetText(), "remote ssh") {
		t.Fatalf("Search query = (%+v, %v)", sr, err)
	}

	// 4. Git ops on a temp git repo
	if _, err := exec.LookPath("git"); err == nil {
		repo := t.TempDir()
		run := func(args ...string) {
			t.Helper()
			c := exec.Command("git", append([]string{"-C", repo}, args...)...)
			c.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		run("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run("add", "a.txt")
		run("commit", "-m", "initial commit")
		run("remote", "add", "origin", "https://github.com/ironpark/mako.git")
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\nchanged\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		head := GitHead(ctx, host, "", probe.Home, repo)
		if head.Branch != "main" || head.Remote != "github.com/ironpark/mako" || head.Owner != "github.com/ironpark" {
			t.Fatalf("GitHead = %+v", head)
		}
		st, err := GitStatus(ctx, host, "", probe.Home, &protocol.GitStatus{Path: repo})
		if err != nil || st.GetNotRepo() || len(st.GetFiles()) != 1 || st.GetFiles()[0].GetPath() != "a.txt" {
			t.Fatalf("GitStatus = (%+v, %v)", st, err)
		}
		// Bundled GitSnapshot fetches status + history in one SSH call, and
		// short-circuits unchanged history when history_known matches.
		snap1, err := GitSnapshot(ctx, host, "", probe.Home, &protocol.GitSnapshot{
			Path:           repo,
			Worktrees:      true,
			IncludeHistory: true,
			HistoryMax:     20,
		})
		if err != nil {
			t.Fatalf("GitSnapshot(1): %v", err)
		}
		if snap1.GetStatusError() != "" || snap1.GetHistoryError() != "" {
			t.Fatalf("GitSnapshot(1) partial errors: status=%q history=%q", snap1.GetStatusError(), snap1.GetHistoryError())
		}
		if snap1.GetStatus().GetBranch() != "main" || len(snap1.GetStatus().GetFiles()) != 1 || len(snap1.GetStatus().GetWorktrees()) != 1 {
			t.Fatalf("GitSnapshot(1) status = %+v", snap1.GetStatus())
		}
		if len(snap1.GetHistory().GetCommits()) != 1 || snap1.GetHistory().GetFingerprint() == "" {
			t.Fatalf("GitSnapshot(1) history = %+v", snap1.GetHistory())
		}
		snap2, err := GitSnapshot(ctx, host, "", probe.Home, &protocol.GitSnapshot{
			Path:           repo,
			IncludeHistory: true,
			HistoryMax:     20,
			HistoryKnown:   snap1.GetHistory().GetFingerprint(),
		})
		if err != nil {
			t.Fatalf("GitSnapshot(2): %v", err)
		}
		if !snap2.GetHistory().GetUnchanged() || len(snap2.GetHistory().GetCommits()) != 0 {
			t.Fatalf("GitSnapshot(2) expected unchanged history, got %+v", snap2.GetHistory())
		}
		diff, err := GitDiff(ctx, host, "", probe.Home, &protocol.GitDiff{Root: repo, Path: "a.txt"})
		if err != nil || len(diff.GetLines()) == 0 {
			t.Fatalf("GitDiff = (%+v, %v)", diff, err)
		}
		hist, err := GitLog(ctx, host, "", probe.Home, &protocol.GitLog{Root: repo, Max: 10})
		if err != nil || len(hist.GetCommits()) != 1 || hist.GetCommits()[0].GetSubject() != "initial commit" {
			t.Fatalf("GitLog = (%+v, %v)", hist, err)
		}
		ci, err := GitShow(ctx, host, "", probe.Home, &protocol.GitShow{Root: repo, Hash: hist.GetCommits()[0].GetHash()})
		if err != nil || ci.GetCommit().GetSubject() != "initial commit" || len(ci.GetFiles()) != 1 {
			t.Fatalf("GitShow = (%+v, %v)", ci, err)
		}
	}
}

func TestSanitizeWorktreeSlugAndLeadingDashGuards(t *testing.T) {
	t.Parallel()
	if got := sanitizeWorktreeSlug(`feat/$(id);rm -rf /`); strings.ContainsAny(got, `$();" `) {
		t.Fatalf("unsafe worktree slug: %q", got)
	}
	if got := sanitizeWorktreeSlug("../evil/branch"); strings.Contains(got, "..") || strings.HasPrefix(got, "-") {
		t.Fatalf("traversal or dash slug: %q", got)
	}
	if got := sanitizeWorktreeSlug("///"); got != "worktree" {
		t.Fatalf("empty slug fallback = %q, want worktree", got)
	}
	if err := rejectLeadingDash("branch", "--upload-pack=evil"); err == nil {
		t.Fatal("expected leading-dash rejection")
	}
	if err := rejectLeadingDash("branch", "feat/ok"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGitRunCommandCheckoutIgnoresOtherWorktrees(t *testing.T) {
	t.Parallel()
	cmd, err := gitRunCommand("/srv/repo", &protocol.GitRun{
		Op:     protocol.GitOpCheckout,
		Branch: "feat/wt",
	})
	if err != nil {
		t.Fatalf("gitRunCommand checkout: %v", err)
	}
	want := sshremote.ShellJoin([]string{"git", "-C", "/srv/repo", "checkout", "--ignore-other-worktrees", "feat/wt", "--"})
	if !strings.Contains(cmd, want) {
		t.Fatalf("checkout cmd = %q; want substring %q", cmd, want)
	}
	if _, err := gitRunCommand("/srv/repo", &protocol.GitRun{
		Op:     protocol.GitOpCheckout,
		Branch: "--orphan",
	}); err == nil {
		t.Fatal("expected leading-dash branch to be rejected")
	}
}

func TestBuildSessionCommandRelativePaths(t *testing.T) {
	t.Parallel()
	host := config.SSHHost{ID: "h1", Host: "gpu.local", DefaultDir: "./projects/app"}

	// With RemoteHome, relative DefaultDir resolves cleanly under RemoteHome.
	argv, _, err := BuildSessionCommand(SessionLaunch{
		Host:       host,
		RemoteHome: "/home/dev",
		Agent:      "shell",
	})
	if err != nil {
		t.Fatalf("BuildSessionCommand with RemoteHome: %v", err)
	}
	script := argv[len(argv)-1]
	if !strings.Contains(script, "/home/dev/projects/app") {
		t.Fatalf("script = %q, want resolved remote path /home/dev/projects/app", script)
	}

	// Without RemoteHome, relative path still changes directory relative to $HOME.
	argv, _, err = BuildSessionCommand(SessionLaunch{
		Host:  host,
		Agent: "shell",
	})
	if err != nil {
		t.Fatalf("BuildSessionCommand without RemoteHome: %v", err)
	}
	script = argv[len(argv)-1]
	if !strings.Contains(script, `cd -- "$HOME"/`) || !strings.Contains(script, "projects/app") {
		t.Fatalf("script = %q, want cd relative to $HOME for projects/app", script)
	}

	// Windows-style ~\ prefix without RemoteHome also resolves against $HOME.
	argv, _, err = BuildSessionCommand(SessionLaunch{
		Host:    config.SSHHost{ID: "h2", Host: "win.local"},
		Project: `~\work`,
		Agent:   "shell",
	})
	if err != nil {
		t.Fatalf("BuildSessionCommand(~\\work): %v", err)
	}
	script = argv[len(argv)-1]
	if !strings.Contains(script, `cd -- "$HOME"/`) || !strings.Contains(script, "work") {
		t.Fatalf("script = %q, want cd relative to $HOME for work", script)
	}
}

func TestDirectFileOpAndWriteFileRejectUnsafePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	useFakeSSH(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	sentinel := filepath.Join(home, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	host := config.SSHHost{ID: "t1", Host: "fake.local"}
	ctx := context.Background()

	badPaths := []string{
		"", "   ", ".", "./", "~", "~/keep.txt", `~\keep.txt`, "../..", "keep.txt",
		"/", "///", "/.", "/tmp/..", `C:\`, "C:/", `C:\foo\..`, `\\server\share`, `\\server\share\`,
	}
	for _, p := range badPaths {
		if _, err := FileOp(ctx, host, "", home, &protocol.FileOp{Op: protocol.FileDelete, Path: p}); err == nil {
			t.Errorf("FileDelete(%q) succeeded, want error", p)
		}
		if _, err := WriteFile(ctx, host, "", home, &protocol.WriteFile{Path: p, Data: []byte("x")}); err == nil {
			t.Errorf("WriteFile(%q) succeeded, want error", p)
		}
	}
	// Deleting remoteHome itself must be refused both with known and unknown remoteHome,
	// including Windows case- and separator-insensitive variants.
	if _, err := FileOp(ctx, host, "", home, &protocol.FileOp{Op: protocol.FileDelete, Path: home}); err == nil {
		t.Errorf("FileDelete(remoteHome) succeeded, want error")
	}
	if _, err := FileOp(ctx, host, "", "", &protocol.FileOp{Op: protocol.FileDelete, Path: home}); err == nil {
		t.Errorf("FileDelete($HOME with empty remoteHome) succeeded, want error")
	}
	for _, winHome := range []string{`c:\users\dev`, "C:/Users/dev", "c:/USERS/DEV/"} {
		if _, err := FileOp(ctx, host, "", `C:\Users\dev`, &protocol.FileOp{Op: protocol.FileDelete, Path: winHome}); err == nil {
			t.Errorf("FileDelete(%q against Windows remoteHome) succeeded, want error", winHome)
		}
	}
	// Rename / Copy must also reject invalid destinations and self-copy.
	if _, err := FileOp(ctx, host, "", home, &protocol.FileOp{Op: protocol.FileRename, Path: sentinel, To: "."}); err == nil {
		t.Errorf("FileRename with relative To succeeded, want error")
	}
	if _, err := FileOp(ctx, host, "", home, &protocol.FileOp{Op: protocol.FileRename, Path: sentinel, To: "/"}); err == nil {
		t.Errorf("FileRename with root To succeeded, want error")
	}
	sub := filepath.Join(home, "folder")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := FileOp(ctx, host, "", home, &protocol.FileOp{Op: protocol.FileCopy, Path: sub, To: filepath.Join(sub, "inside")}); err == nil {
		t.Errorf("FileCopy into itself succeeded, want error")
	}
	for _, tc := range []struct{ from, to string }{
		{`C:\Work`, "c:/work/inside"},
		{"C:/Work", `c:\WORK`},
		{`\\server\share\dir`, `\\SERVER\SHARE\dir/inside`},
	} {
		if _, err := FileOp(ctx, host, "", `C:\Users\dev`, &protocol.FileOp{Op: protocol.FileCopy, Path: tc.from, To: tc.to}); err == nil {
			t.Errorf("FileCopy(%q -> %q) succeeded, want self-copy error", tc.from, tc.to)
		}
	}
	// Verify nothing deleted $HOME or keep.txt.
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "safe" {
		t.Fatalf("sentinel damaged: %q, %v", data, err)
	}
}

func TestDirectOpsFallbackWhenRemoteHomeEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	useFakeSSH(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	host := config.SSHHost{ID: "empty-home", Host: "fake.local"}
	ctx := context.Background()

	// 1. StageFile with remoteHome == "" expands ~/.cache/mako/mako-drops via $HOME.
	staged1, err := StageFile(ctx, host, "", "", &protocol.StageFile{Name: "drop.txt", Data: []byte("hello ")})
	if err != nil {
		t.Fatalf("StageFile chunk 1: %v", err)
	}
	if !strings.HasPrefix(staged1.GetPath(), filepath.Join(home, ".cache", "mako", "mako-drops")) || staged1.GetSize() != 6 {
		t.Fatalf("StageFile chunk 1 = %+v, want under %s/.cache/mako/mako-drops", staged1, home)
	}
	staged2, err := StageFile(ctx, host, "", "", &protocol.StageFile{Path: staged1.GetPath(), Offset: 6, Data: []byte("world")})
	if err != nil || staged2.GetSize() != 11 {
		t.Fatalf("StageFile chunk 2 = (%+v, %v)", staged2, err)
	}

	// 2. Repo under $HOME/projects/demo accessed with relative and ~/ paths when remoteHome == "".
	repo := filepath.Join(home, "projects", "demo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repo}, args...)...)
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "notes.txt")
	runGit("commit", "-m", "seed commit")
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("alpha\ngamma\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, relRoot := range []string{"projects/demo", "~/projects/demo"} {
		sr, err := Search(ctx, host, "", "", &protocol.Search{Root: relRoot, Files: true})
		if err != nil || !slices.Contains(sr.GetFiles(), "notes.txt") {
			t.Fatalf("Search files(%q, remoteHome=\"\") = (%+v, %v)", relRoot, sr, err)
		}
		sr, err = Search(ctx, host, "", "", &protocol.Search{Root: relRoot, Query: "gamma"})
		if err != nil || len(sr.GetMatches()) != 1 {
			t.Fatalf("Search query(%q, remoteHome=\"\") = (%+v, %v)", relRoot, sr, err)
		}
		head := GitHead(ctx, host, "", "", relRoot)
		if head.Branch != "main" {
			t.Fatalf("GitHead(%q, remoteHome=\"\") = %+v", relRoot, head)
		}
		st, err := GitStatus(ctx, host, "", "", &protocol.GitStatus{Path: relRoot})
		if err != nil || st.GetNotRepo() || len(st.GetFiles()) != 1 {
			t.Fatalf("GitStatus(%q, remoteHome=\"\") = (%+v, %v)", relRoot, st, err)
		}
		diff, err := GitDiff(ctx, host, "", "", &protocol.GitDiff{Root: relRoot, Path: "notes.txt"})
		if err != nil || len(diff.GetLines()) == 0 {
			t.Fatalf("GitDiff(%q, remoteHome=\"\") = (%+v, %v)", relRoot, diff, err)
		}
		hist, err := GitLog(ctx, host, "", "", &protocol.GitLog{Root: relRoot, Max: 5})
		if err != nil || len(hist.GetCommits()) != 1 {
			t.Fatalf("GitLog(%q, remoteHome=\"\") = (%+v, %v)", relRoot, hist, err)
		}
		ci, err := GitShow(ctx, host, "", "", &protocol.GitShow{Root: relRoot, Hash: hist.GetCommits()[0].GetHash()})
		if err != nil || ci.GetCommit().GetSubject() != "seed commit" {
			t.Fatalf("GitShow(%q, remoteHome=\"\") = (%+v, %v)", relRoot, ci, err)
		}
	}

	// GitRun with relative root (branch create + checkout).
	if _, err := GitRun(ctx, host, "", "", &protocol.GitRun{Root: "projects/demo", Op: protocol.GitOpBranch, Branch: "feat-rel"}); err != nil {
		t.Fatalf("GitRun branch with relative root: %v", err)
	}
	if _, err := GitRun(ctx, host, "", "", &protocol.GitRun{Root: "~/projects/demo", Op: protocol.GitOpCheckout, Branch: "main"}); err != nil {
		t.Fatalf("GitRun checkout with ~/ root: %v", err)
	}

	// AddWorktree with relative repoDir when remoteHome == "".
	repoRoot, wtPath, branch, err := AddWorktree(ctx, host, "", "projects/demo", "wt-rel", "main")
	if err != nil {
		t.Fatalf("AddWorktree relative: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(wtPath) })
	if repoRoot == "" || wtPath == "" || branch != "wt-rel" {
		t.Fatalf("AddWorktree = (%q, %q, %q)", repoRoot, wtPath, branch)
	}
}

// A stash of some paths stashes those alone, read from the top of the work
// tree as git stash push reads them; a force push is refused rather than
// sent as a plain one.
func TestGitRunCommandPathStashAndForcePush(t *testing.T) {
	t.Parallel()
	cmd, err := gitRunCommand("/srv/repo/sub", &protocol.GitRun{Op: protocol.GitOpStash, Message: "wip", Paths: []string{"a b.txt", "./dir/c.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"'--literal-pathspecs' 'stash' 'push' '--include-untracked' '-m' 'wip' '--'", `"$_pfx"'a b.txt'`, `"$_pfx"'dir/c.txt'`, `git -C "$_top"`} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("path stash command %q lacks %q", cmd, want)
		}
	}
	for _, bad := range [][]string{{"../x"}, {"/etc/passwd"}, {".git/config"}, {"sub/.GIT/x"}, {""}} {
		if _, err := gitRunCommand("/srv/repo", &protocol.GitRun{Op: protocol.GitOpStash, Paths: bad}); err == nil {
			t.Errorf("path stash took %q", bad)
		}
	}
	if _, err := gitRunCommand("/srv/repo", &protocol.GitRun{Op: protocol.GitOpPush, Force: true}); err == nil {
		t.Fatal("force push was taken in direct SSH mode")
	}
	for _, op := range []string{protocol.GitOpReset, protocol.GitOpResolveConflict} {
		if _, err := gitRunCommand("/srv/repo", &protocol.GitRun{Op: op}); err == nil {
			t.Errorf("%s was taken in direct SSH mode", op)
		}
	}
}

func TestGitRunCommandAmendAndConflictGuard(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Tester")
	git("config", "user.email", "test@example.com")
	git("config", "commit.gpgsign", "false")
	write("file", "base")
	git("add", ".")
	git("commit", "-m", "base")
	git("commit", "--allow-empty", "-m", "empty")
	write("file", "index")
	git("add", "file")
	write("file", "working")
	write("new", "selected")
	for _, paths := range [][]string{nil, {"new"}} {
		cmd, err := gitRunCommand(root, &protocol.GitRun{Op: protocol.GitOpCommit, Amend: true, Message: "amended", Paths: paths})
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
			t.Fatalf("amend: %v: %s", err, out)
		}
		wantStatus := "MM file\n?? new\n"
		if len(paths) != 0 {
			wantStatus = "MM file\n"
		}
		if git("status", "--porcelain") != wantStatus || git("show", "HEAD:file") != "base" || git("show", ":file") != "index" || git("log", "-1", "--format=%s") != "amended\n" {
			t.Fatalf("amend with paths %v changed unrelated files", paths)
		}
	}

	git("switch", "-c", "side")
	git("commit", "-am", "side")
	git("switch", "main")
	write("file", "main")
	git("commit", "-am", "main")
	if err := exec.Command("git", "-C", root, "merge", "side").Run(); err == nil {
		t.Fatal("expected merge conflict")
	}
	cmd, err := gitRunCommand(root, &protocol.GitRun{Op: protocol.GitOpCommit, Message: "conflicted"})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err == nil || !strings.Contains(string(out), "resolve conflicts") {
		t.Fatalf("commit during conflict: %v: %s", err, out)
	}
	if git("ls-files", "-u") == "" {
		t.Fatal("refused commit staged the conflict")
	}
}

func TestWriteFileModeZeroPreservesPermissionsAndRenameMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	// Fake SSH running under an explicit default umask 022 so tests are independent
	// of the caller's ambient process umask.
	fakeBin := filepath.Join(t.TempDir(), "fake-ssh-umask022")
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    shift # target
    break
  fi
  shift
done
umask 022
exec /bin/sh -c "$*"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := sshremote.SSHBinary
	sshremote.SSHBinary = fakeBin
	t.Cleanup(func() { sshremote.SSHBinary = oldBin })

	ctx := context.Background()
	host := config.SSHHost{ID: "umask-host", Host: "fake.local"}
	work := t.TempDir()

	// 1. Mode == 0 on an existing 0644 file preserves 0644 (never forces 0600).
	existing644 := filepath.Join(work, "shared.conf")
	if err := os.WriteFile(existing644, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existing644, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(ctx, host, "", work, &protocol.WriteFile{
		Path: existing644,
		Data: []byte("after-editor-save\n"),
		Mode: 0,
	}); err != nil {
		t.Fatalf("WriteFile(Mode=0 existing 0644): %v", err)
	}
	st644, err := os.Stat(existing644)
	if err != nil || st644.Mode().Perm() != 0o644 {
		t.Fatalf("existing 0644 perm after Mode=0 WriteFile = %04o (err=%v), want 0644", st644.Mode().Perm(), err)
	}
	if got, _ := os.ReadFile(existing644); string(got) != "after-editor-save\n" {
		t.Fatalf("existing 0644 content = %q", got)
	}

	// 2. Mode == 0 on an existing 0755 script preserves 0755.
	existing755 := filepath.Join(work, "deploy.sh")
	if err := os.WriteFile(existing755, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existing755, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(ctx, host, "", work, &protocol.WriteFile{
		Path: existing755,
		Data: []byte("#!/bin/sh\necho new\n"),
		Mode: 0,
	}); err != nil {
		t.Fatalf("WriteFile(Mode=0 existing 0755): %v", err)
	}
	st755, err := os.Stat(existing755)
	if err != nil || st755.Mode().Perm() != 0o755 {
		t.Fatalf("existing 0755 perm after Mode=0 WriteFile = %04o (err=%v), want 0755", st755.Mode().Perm(), err)
	}

	// 3. Mode == 0 on a brand-new file uses the remote shell's default umask (0644 under umask 022).
	newDefault := filepath.Join(work, "created-default.txt")
	if _, err := WriteFile(ctx, host, "", work, &protocol.WriteFile{
		Path: newDefault,
		Data: []byte("default-umask\n"),
		Mode: 0,
	}); err != nil {
		t.Fatalf("WriteFile(Mode=0 new file): %v", err)
	}
	stNew, err := os.Stat(newDefault)
	if err != nil || stNew.Mode().Perm() != 0o644 {
		t.Fatalf("new file perm with Mode=0 under umask 022 = %04o (err=%v), want 0644", stNew.Mode().Perm(), err)
	}

	// 4. Mode == 0600 creates privately under umask 077 without race window and replaces 0644 target as 0600.
	secretFile := filepath.Join(work, "private.key")
	if err := os.WriteFile(secretFile, []byte("public-placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secretFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(ctx, host, "", work, &protocol.WriteFile{
		Path: secretFile,
		Data: []byte("top-secret-key"),
		Mode: 0o600,
	}); err != nil {
		t.Fatalf("WriteFile(Mode=0600): %v", err)
	}
	stSecret, err := os.Stat(secretFile)
	if err != nil || stSecret.Mode().Perm() != 0o600 {
		t.Fatalf("Mode=0600 file perm = %04o (err=%v), want 0600", stSecret.Mode().Perm(), err)
	}

	// 5. Multi-chunk staging as 0600 followed by FileOp(FileRename) applying read-only 0444 + mtime,
	// exercised both with python3 and via pure-POSIX fallback (no python3).
	pastMod := time.Date(2023, 8, 19, 14, 25, 36, 0, time.UTC)
	for _, hidePython := range []bool{false, true} {
		if hidePython {
			noPyBin := filepath.Join(t.TempDir(), "fake-ssh-nopy")
			noPyScript := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    shift
    break
  fi
  shift
done
python3() { return 127; }
command() {
  if [ "$1" = "-v" ] && [ "$2" = "python3" ]; then return 1; fi
  builtin command "$@"
}
umask 022
eval "$*"
`
			if err := os.WriteFile(noPyBin, []byte(noPyScript), 0o755); err != nil {
				t.Fatal(err)
			}
			sshremote.SSHBinary = noPyBin
		} else {
			sshremote.SSHBinary = fakeBin
		}

		suffix := "with-py"
		if hidePython {
			suffix = "posix-fallback"
		}
		tmpStage := filepath.Join(work, ".stage-"+suffix+".tmp")
		finalRO := filepath.Join(work, "readonly-"+suffix+".idx")

		if _, err := WriteFile(ctx, host, "", work, &protocol.WriteFile{
			Path:   tmpStage,
			Data:   []byte("chunk-1-"),
			Offset: 0,
			Mode:   0o600,
		}); err != nil {
			t.Fatalf("%s chunk 1: %v", suffix, err)
		}
		if _, err := WriteFile(ctx, host, "", work, &protocol.WriteFile{
			Path:   tmpStage,
			Data:   []byte("chunk-2"),
			Offset: 8,
		}); err != nil {
			t.Fatalf("%s chunk 2: %v", suffix, err)
		}
		if _, err := FileOp(ctx, host, "", work, &protocol.FileOp{
			Op:            protocol.FileRename,
			Path:          tmpStage,
			To:            finalRO,
			Replace:       true,
			Mode:          0o444,
			MtimeUnixNano: pastMod.UnixNano(),
		}); err != nil {
			t.Fatalf("%s FileRename(0444 + mtime): %v", suffix, err)
		}
		infoRO, err := os.Stat(finalRO)
		if err != nil {
			t.Fatalf("%s stat: %v", suffix, err)
		}
		if infoRO.Mode().Perm() != 0o444 {
			t.Fatalf("%s perm = %04o, want 0444", suffix, infoRO.Mode().Perm())
		}
		if !infoRO.ModTime().UTC().Truncate(time.Second).Equal(pastMod) {
			t.Fatalf("%s mtime = %v, want %v", suffix, infoRO.ModTime().UTC(), pastMod)
		}
		if got, err := os.ReadFile(finalRO); err != nil || string(got) != "chunk-1-chunk-2" {
			t.Fatalf("%s content = %q (err=%v)", suffix, got, err)
		}
	}
}
