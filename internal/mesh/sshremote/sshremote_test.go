package sshremote

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestParseSSHConfigAndInclude(t *testing.T) {
	dir := t.TempDir()
	incDir := filepath.Join(dir, "config.d")
	if err := os.MkdirAll(incDir, 0o700); err != nil {
		t.Fatal(err)
	}
	incBody := `
Host gpu-box
  HostName 10.20.30.40
  User ubuntu
  Port 2222
  IdentityFile ~/.ssh/gpu_ed25519
  ProxyJump bastion
`
	if err := os.WriteFile(filepath.Join(incDir, "work.conf"), []byte(incBody), 0o600); err != nil {
		t.Fatal(err)
	}
	mainBody := `
Include config.d/*.conf

Host *
  ServerAliveInterval 60

Host *.internal !bad
  User default

Host dev-mac
  HostName 192.168.1.50
  User lee
`
	cfgPath := filepath.Join(dir, "config")
	if err := os.WriteFile(cfgPath, []byte(mainBody), 0o600); err != nil {
		t.Fatal(err)
	}

	hosts := DiscoverConfigHostsFrom(cfgPath)
	if len(hosts) != 2 {
		t.Fatalf("got %d hosts (%+v), want 2", len(hosts), hosts)
	}
	if hosts[0].Alias != "gpu-box" || hosts[0].HostName != "10.20.30.40" || hosts[0].User != "ubuntu" || hosts[0].Port != 2222 || hosts[0].ProxyJump != "bastion" {
		t.Fatalf("hosts[0] = %+v", hosts[0])
	}
	if hosts[0].Summary() != "ubuntu@10.20.30.40:2222" {
		t.Fatalf("Summary = %q", hosts[0].Summary())
	}
	if hosts[1].Alias != "dev-mac" || hosts[1].User != "lee" || hosts[1].HostName != "192.168.1.50" {
		t.Fatalf("hosts[1] = %+v", hosts[1])
	}
}

func TestBaseArgsAndShellQuote(t *testing.T) {
	h := config.SSHHost{
		ID:           "h1",
		Name:         "GPU",
		Host:         "10.0.0.5",
		User:         "dev",
		Port:         2200,
		IdentityFile: "/tmp/id_ed25519",
		ProxyJump:    "jump.example.com",
		ExtraArgs:    []string{"-o", "ForwardAgent=yes"},
	}
	args, err := BaseArgs(h, Options{ControlPath: "/tmp/c.sock"})
	if err != nil {
		t.Fatalf("BaseArgs: %v", err)
	}
	if !slices.Contains(args, "-p") || !slices.Contains(args, "2200") {
		t.Fatalf("missing port flag in %v", args)
	}
	if !slices.Contains(args, "-J") || !slices.Contains(args, "jump.example.com") {
		t.Fatalf("missing ProxyJump in %v", args)
	}
	if args[len(args)-2] != "--" || args[len(args)-1] != "dev@10.0.0.5" {
		t.Fatalf("unexpected target tail: %v", args[len(args)-2:])
	}

	// ShellQuote must neutralize single quotes and metacharacters.
	if got := ShellQuote("a'b $(rm -rf /)"); got != `'a'\''b $(rm -rf /)'` {
		t.Fatalf("ShellQuote = %q", got)
	}
	if got := ShellQuote(""); got != "''" {
		t.Fatalf("ShellQuote empty = %q", got)
	}

	// Reject option injection.
	if _, err := BaseArgs(config.SSHHost{Host: "-oProxyCommand=id"}, Options{}); err == nil {
		t.Fatal("expected error for host starting with '-'")
	}
}

func TestParseProbeOutput(t *testing.T) {
	raw := `
OS=Linux
ARCH=x86_64
HOSTNAME=gpu-01
HOME=/home/dev
SHELL=/bin/zsh
MAKOD=/home/dev/.local/bin/makod
AGENTS=claude,codex,agy
`
	res := ParseProbeOutput(raw)
	if res.OS != "linux" || res.Arch != "amd64" || res.Hostname != "gpu-01" || res.Home != "/home/dev" || res.Shell != "/bin/zsh" || res.MakodPath != "/home/dev/.local/bin/makod" {
		t.Fatalf("unexpected probe result: %+v", res)
	}
	if !slices.Equal(res.Agents, []string{"claude", "codex", "agy"}) {
		t.Fatalf("agents = %v", res.Agents)
	}
	infos := AgentInfos(res.Agents)
	if len(infos) != 4 || infos[3].GetName() != "shell" {
		t.Fatalf("AgentInfos = %+v", infos)
	}
}

func TestParseGitStatusAndUnifiedDiff(t *testing.T) {
	rawStatus := `ROOT=/repo
===STATUS===
# branch.oid 123456
# branch.head main
# branch.upstream origin/main
# branch.ab +2 -1
1 .M N... 100644 100644 100644 aaa bbb src/app.go
? newfile.txt
2 R. N... 100644 100644 100644 aaa bbb R100 dst.go	src.go
===NUMSTAT===
10	3	src/app.go
-	-	img.png
===BRANCHES===
main
feat/ssh
===REMOTES===
origin/HEAD
origin/main
===STASH===
stash@{0}	1700000000	WIP on main
`
	ch := ParseGitStatusOutput(rawStatus)
	if ch.GetRoot() != "/repo" || ch.GetBranch() != "main" || ch.GetUpstream() != "origin/main" || ch.GetAhead() != 2 || ch.GetBehind() != 1 {
		t.Fatalf("unexpected header: %+v", ch)
	}
	if len(ch.GetFiles()) != 3 {
		t.Fatalf("files len = %d, want 3", len(ch.GetFiles()))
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
	d := ParseUnifiedDiff("a.txt", rawDiff)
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
	oldBin := SSHBinary
	SSHBinary = fakeBin
	t.Cleanup(func() { SSHBinary = oldBin })
}

func TestDirectOpsViaFakeSSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	useFakeSSH(t)

	ctx := context.Background()
	host := config.SSHHost{ID: "test1", Name: "TestHost", Host: "fake.local"}

	// 1. Probe
	probe, err := Probe(ctx, host, "")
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

func TestFindConfigHost(t *testing.T) {
	hosts := []ConfigHost{{Alias: "GPU-Box"}, {Alias: "gpu-box"}, {Alias: "dev-mac"}}
	for _, tc := range []struct{ name, want string }{
		{"gpu-box", "gpu-box"},   // an exact match wins over an earlier case-folded one
		{"GPU-BOX", "GPU-Box"},   // case-folded, like OpenSSH
		{" dev-mac ", "dev-mac"}, // trimmed
		{"other", ""},
		{"", ""},
	} {
		got, ok := FindConfigHost(hosts, tc.name)
		if ok != (tc.want != "") || got.Alias != tc.want {
			t.Errorf("FindConfigHost(%q) = (%q, %v), want %q", tc.name, got.Alias, ok, tc.want)
		}
	}
}

// A control path with a space or a % reaches ssh whole: ssh -G, which
// only parses its options, reports the path unchanged.
func TestBaseArgsControlPathWithSpace(t *testing.T) {
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	ctrl := "/Users/me/Library/Application Support/mako/run/ssh-c-5%d.sock"
	args, err := BaseArgs(config.SSHHost{Host: "example.com"}, Options{ControlPath: ctrl})
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ssh, append([]string{"-G", "-F", "/dev/null"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G %v: %v\n%s", args, err, out)
	}
	if !slices.Contains(strings.Split(string(out), "\n"), "controlpath "+ctrl) {
		t.Fatalf("ssh -G does not report controlpath %q:\n%s", ctrl, out)
	}
}

func TestSanitizeWorktreeSlugAndLeadingDashGuards(t *testing.T) {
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
	cmd, err := gitRunCommand("/srv/repo", &protocol.GitRun{
		Op:     protocol.GitOpCheckout,
		Branch: "feat/wt",
	})
	if err != nil {
		t.Fatalf("gitRunCommand checkout: %v", err)
	}
	want := ShellJoin([]string{"git", "-C", "/srv/repo", "checkout", "--ignore-other-worktrees", "feat/wt", "--"})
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

func TestExpandRemotePath(t *testing.T) {
	for _, tc := range []struct {
		in, home, want string
	}{
		{"", "/home/ubuntu", "/home/ubuntu"},
		{"~", "/home/ubuntu", "/home/ubuntu"},
		{"~/", "/home/ubuntu", "/home/ubuntu"},
		{`~\`, "/home/ubuntu", "/home/ubuntu"},
		{"~/projects", "/home/ubuntu", "/home/ubuntu/projects"},
		{`~\projects`, "/home/ubuntu", "/home/ubuntu/projects"},
		{"projects", "/home/ubuntu", "/home/ubuntu/projects"},
		{"./projects", "/home/ubuntu", "/home/ubuntu/projects"},
		{"./work/app/", "/home/ubuntu", "/home/ubuntu/work/app"},
		{".", "/home/ubuntu", "/home/ubuntu"},
		{"../shared", "/home/ubuntu", "/home/shared"},
		{"/srv/app", "/home/ubuntu", "/srv/app"},
		{"projects", "", "projects"},
		// POSIX filenames containing literal backslashes must not be rewritten.
		{`foo\bar`, "/home/ubuntu", `/home/ubuntu/foo\bar`},
		{`~/foo\bar`, "/home/ubuntu", `/home/ubuntu/foo\bar`},
		{`./a\b`, "/home/ubuntu", `/home/ubuntu/a\b`},
		// Windows drive-letter backslash paths: clean ./ and ../ and clamp at root.
		{`C:\work`, `C:\Users\dev`, `C:\work`},
		{`C:/work`, `C:\Users\dev`, `C:/work`},
		{"projects", `C:\Users\dev`, `C:\Users\dev\projects`},
		{`~\projects`, `C:\Users\dev`, `C:\Users\dev\projects`},
		{`~\work\app\`, `C:\Users\dev`, `C:\Users\dev\work\app`},
		{`.\work\..\app`, `C:\Users\dev`, `C:\Users\dev\app`},
		{`./work/../app`, `C:\Users\dev`, `C:\Users\dev\app`},
		{`..\shared`, `C:\Users\dev`, `C:\Users\shared`},
		{`..\..\..\..\escape`, `C:\Users\dev`, `C:\escape`},
		{`..\..\..\..`, `C:\Users\dev`, `C:\`},
		// Windows drive-letter forward-slash paths.
		{"projects", "C:/Users/dev", "C:/Users/dev/projects"},
		{`~\work\..\app`, "C:/Users/dev", "C:/Users/dev/app"},
		{"../shared", "C:/Users/dev", "C:/Users/shared"},
		{"../../..", "C:/Users/dev", "C:/"},
		// Windows UNC paths.
		{`\\server\share\work`, `C:\Users\dev`, `\\server\share\work`},
		{`\\server\share\work`, "/home/ubuntu", `\\server\share\work`},
		{"projects", `\\server\share\users\dev`, `\\server\share\users\dev\projects`},
		{`~\projects`, `\\server\share\users\dev`, `\\server\share\users\dev\projects`},
		{`..\other`, `\\server\share\users\dev`, `\\server\share\users\other`},
		{`..\..\..\..`, `\\server\share\users\dev`, `\\server\share`},
		{`./sub`, `\\server\share`, `\\server\share\sub`},
	} {
		if got := ExpandRemotePath(tc.in, tc.home); got != tc.want {
			t.Errorf("ExpandRemotePath(%q, %q) = %q, want %q", tc.in, tc.home, got, tc.want)
		}
	}
}

func TestIsRemoteAbsPath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"/", true},
		{"/srv/app", true},
		{`C:\work`, true},
		{"c:/work", true},
		{`\\server\share`, true},
		{`\\server\share\dir`, true},
		{"", false},
		{"   ", false},
		{".", false},
		{"~", false},
		{"~/work", false},
		{`~\work`, false},
		{"rel/path", false},
		{`1:\bad`, false},
		{`\\`, false},
		{`\\server`, false},
		{`\\server\`, false},
		{`\drive-rel`, false},
	} {
		if got := IsRemoteAbsPath(tc.in); got != tc.want {
			t.Errorf("IsRemoteAbsPath(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestShellExpandRemotePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	for _, tc := range []struct {
		in, tildeVal, want string
	}{
		{"", `"$HOME"`, "/home/dev"},
		{"~", `"$HOME"`, "/home/dev"},
		{"~/", `"$HOME"`, "/home/dev"},
		{`~\`, `"$HOME"`, "/home/dev"},
		{"~", `"$HOME/makod"`, "/home/dev/makod"},
		{"~/", `"$HOME/makod"`, "/home/dev/makod"},
		{"~/projects/app", `"$HOME"`, "/home/dev/projects/app"},
		{`~\projects\app`, `"$HOME"`, `/home/dev/projects\app`},
		{"projects/app", `"$HOME"`, "/home/dev/projects/app"},
		{"./projects/app", `"$HOME"`, "/home/dev/./projects/app"},
		{"/srv/app", `"$HOME"`, "/srv/app"},
		{`C:\work\app`, `"$HOME"`, `C:\work\app`},
		{"C:/work/app", `"$HOME"`, "C:/work/app"},
		{`\\server\share\work`, `"$HOME"`, `\\server\share\work`},
		{"//server/share/work", `"$HOME"`, "//server/share/work"},
	} {
		script := "HOME=/home/dev; _p=" + ShellQuote(tc.in) + "; " + shellExpandRemotePath("_p", tc.tildeVal) + `; printf '%s' "$_p"`
		out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("sh(%q): %v\n%s", tc.in, err, out)
		}
		if string(out) != tc.want {
			t.Errorf("shellExpandRemotePath(%q, %s) = %q, want %q", tc.in, tc.tildeVal, string(out), tc.want)
		}
	}
}

func TestBuildSessionCommandRelativePaths(t *testing.T) {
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

func TestBaseArgsRelativeIdentityFileNeverUsesCWDOrDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(sshDir, "custom_ed25519")
	if err := os.WriteFile(keyPath, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	homeKey := filepath.Join(home, "keys", "home_key")
	if err := os.MkdirAll(filepath.Dir(homeKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeKey, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Put a decoy file AND decoy directory with the same name in CWD, plus a
	// directory inside ~/.ssh with the same name as a key in $HOME.
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "custom_ed25519"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "keys", "home_key"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sshDir, "keys", "home_key"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	// Relative to $HOME (.ssh/custom_ed25519)
	args, err := BaseArgs(config.SSHHost{Host: "gpu.local", IdentityFile: ".ssh/custom_ed25519"}, Options{})
	if err != nil {
		t.Fatalf("BaseArgs(.ssh/...): %v", err)
	}
	if !slices.Contains(args, keyPath) {
		t.Fatalf("BaseArgs(.ssh/...) = %v, want %q", args, keyPath)
	}

	// Bare filename inside ~/.ssh must not be shadowed by CWD decoy file.
	args, err = BaseArgs(config.SSHHost{Host: "gpu.local", IdentityFile: "custom_ed25519"}, Options{})
	if err != nil {
		t.Fatalf("BaseArgs(bare): %v", err)
	}
	if !slices.Contains(args, keyPath) {
		t.Fatalf("BaseArgs(bare) = %v, want %q", args, keyPath)
	}

	// Directory in ~/.ssh must be skipped (!fi.IsDir()), resolving to file in $HOME, never CWD.
	if got := ResolveLocalIdentityFile("keys/home_key"); got != homeKey {
		t.Fatalf("ResolveLocalIdentityFile(keys/home_key) = %q, want %q", got, homeKey)
	}

	// Non-existent bare name falls back under ~/.ssh, never CWD.
	if err := os.WriteFile(filepath.Join(cwd, "only_in_cwd"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveLocalIdentityFile("only_in_cwd"); got != filepath.Join(sshDir, "only_in_cwd") {
		t.Fatalf("ResolveLocalIdentityFile(only_in_cwd) = %q, want %q", got, filepath.Join(sshDir, "only_in_cwd"))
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

func TestProbeRejectsDirectoryAsMakodBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	useFakeSSH(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	dirBin := filepath.Join(home, "makod-dir")
	if err := os.MkdirAll(dirBin, 0o755); err != nil {
		t.Fatal(err)
	}
	realBin := filepath.Join(home, "bin", "makod")
	if err := os.MkdirAll(filepath.Dir(realBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Directory passed as RemoteBinary must NOT be detected as executable makod.
	for _, bad := range []string{"~", "makod-dir", dirBin} {
		res, err := Probe(context.Background(), config.SSHHost{ID: "p1", Host: "fake.local", RemoteBinary: bad}, "")
		if err != nil {
			t.Fatalf("Probe(%q): %v", bad, err)
		}
		if res.MakodPath != "" {
			t.Fatalf("Probe(%q) reported directory as MakodPath = %q", bad, res.MakodPath)
		}
	}
	// Regular executable file via relative path IS detected.
	res, err := Probe(context.Background(), config.SSHHost{ID: "p2", Host: "fake.local", RemoteBinary: "bin/makod"}, "")
	if err != nil {
		t.Fatalf("Probe(bin/makod): %v", err)
	}
	if res.MakodPath != realBin {
		t.Fatalf("Probe(bin/makod) MakodPath = %q, want %q", res.MakodPath, realBin)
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

func TestEnsureRemoteMakodPreservesSocketAndAppendsLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	script := ensureRemoteMakodScript("/opt/mako/makod")
	if strings.Contains(script, `rm -f "$_altsock"`) {
		t.Fatalf("ensureRemoteMakodScript must never unlink an existing socket:\n%s", script)
	}
	if !strings.Contains(script, `>>"$_alt/makod.log"`) {
		t.Fatalf("ensureRemoteMakodScript must append to makod.log:\n%s", script)
	}
	if !strings.Contains(script, `_end=$(( $(date +%s) + 15 ))`) {
		t.Fatalf("ensureRemoteMakodScript must wait up to 15s by the clock for slow login shells:\n%s", script)
	}
	if !strings.Contains(script, `_sock_probe "$_altsock"`) || strings.Contains(script, `do _sock_alive`) {
		t.Fatalf("ensureRemoteMakodScript must wait with the single brief probe, not the retrying one:\n%s", script)
	}

	// End-to-end execution with a fake makod that appends a log line and opens
	// daemon.sock after 300ms, verifying existing log contents are preserved.
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}
	// Use a short /tmp path so Unix socket paths stay well under macOS's 104-byte sun_path limit.
	home, err := os.MkdirTemp("/tmp", "mako-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	altDir := filepath.Join(home, ".mako-ssh")
	if err := os.MkdirAll(filepath.Join(altDir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(altDir, "makod.log")
	if err := os.WriteFile(logPath, []byte("previous-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeMakod := filepath.Join(t.TempDir(), "fake-makod")
	pidFile := filepath.Join(home, "fake.pid")
	fakeBody := `#!/bin/sh
echo "started-new-makod" >&2
exec python3 -c 'import os,signal,socket,sys,time
open(sys.argv[1], "w").write(str(os.getpid()))
time.sleep(0.3)
p = os.path.join(os.environ["MAKO_HOME"], "run", "daemon.sock")
try: os.unlink(p)
except FileNotFoundError: pass
s = socket.socket(socket.AF_UNIX)
s.bind(p)
s.listen(4)
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
while True:
    try:
        c, _ = s.accept()
        c.close()
    except Exception:
        break
' ` + ShellQuote(pidFile) + `
`
	if err := os.WriteFile(fakeMakod, []byte(fakeBody), 0o755); err != nil {
		t.Fatal(err)
	}

	runEnsure := func() (string, error) {
		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
		cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := runEnsure()
	if err != nil {
		t.Fatalf("first ensureRemoteMakodScript failed: %v\nout=%s", err, out)
	}
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})
	wantSock := "SOCK=" + filepath.Join(altDir, "run", "daemon.sock")
	if !strings.Contains(out, wantSock) {
		t.Fatalf("output = %q, want %q", out, wantSock)
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(logBytes), "previous-line\nstarted-new-makod\n") {
		t.Fatalf("makod.log was truncated or corrupted: %q", string(logBytes))
	}

	// A second invocation must detect the live socket and not spawn another makod.
	out2, err := runEnsure()
	if err != nil || !strings.Contains(out2, wantSock) {
		t.Fatalf("second ensureRemoteMakodScript = (%q, %v)", out2, err)
	}
	logBytes2, _ := os.ReadFile(logPath)
	if string(logBytes2) != string(logBytes) {
		t.Fatalf("second ensure spawned duplicate makod; log=%q", string(logBytes2))
	}
}

// Two connections can each start a makod: the second exits on makod.lock
// while the first still reads the login shell's environment. The script
// must wait for the first one's socket rather than report a failure.
func TestEnsureRemoteMakodWaitsForDaemonHoldingLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for the lock holder")
	}
	home, err := os.MkdirTemp("/tmp", "mako-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	altDir := filepath.Join(home, ".mako-ssh")
	if err := os.MkdirAll(filepath.Join(altDir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(altDir, "run", "daemon.sock")
	locked := filepath.Join(home, "locked")

	// The first makod: it holds the lock, and opens its socket a second later.
	holder := exec.Command("python3", "-c", `import fcntl,os,socket,sys,time
f = open(sys.argv[1], "a+")
fcntl.flock(f, fcntl.LOCK_EX)
open(sys.argv[3], "w").close()
time.sleep(1)
s = socket.socket(socket.AF_UNIX)
s.bind(sys.argv[2])
s.listen(4)
while True:
    c, _ = s.accept()
    c.close()
`, filepath.Join(altDir, "makod.lock"), sock, locked)
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(locked); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the lock holder did not take the lock")
		}
	}

	// The second makod: it finds the lock held and exits at once.
	fakeMakod := filepath.Join(t.TempDir(), "fake-makod")
	if err := os.WriteFile(fakeMakod, []byte("#!/bin/sh\necho 'daemon stopped: address already in use' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "SOCK="+sock) {
		t.Fatalf("ensureRemoteMakodScript = (%q, %v), want SOCK=%s", out, err, sock)
	}
}

// A makod that exits with no other holding the lock is a failure, said at
// once with the end of its log rather than after the whole wait.
func TestEnsureRemoteMakodReportsDaemonThatExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	home, err := os.MkdirTemp("/tmp", "mako-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	fakeMakod := filepath.Join(t.TempDir(), "fake-makod")
	if err := os.WriteFile(fakeMakod, []byte("#!/bin/sh\necho 'load config: bad' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "load config: bad") {
		t.Fatalf("ensureRemoteMakodScript = (%q, %v), want a failure with the log's end", out, err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("a makod that exited was waited for %v", took)
	}
}

func TestGitRunCommandAmendAndConflictGuard(t *testing.T) {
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
