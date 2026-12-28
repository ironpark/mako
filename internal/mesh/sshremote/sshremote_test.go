package sshremote

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestParseSSHConfigAndInclude(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
}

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

func TestFindConfigHost(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

func TestExpandRemotePath(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
		script := "HOME=/home/dev; _p=" + ShellQuote(tc.in) + "; " + ShellExpandRemotePath("_p", tc.tildeVal) + `; printf '%s' "$_p"`
		out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("sh(%q): %v\n%s", tc.in, err, out)
		}
		if string(out) != tc.want {
			t.Errorf("ShellExpandRemotePath(%q, %s) = %q, want %q", tc.in, tc.tildeVal, string(out), tc.want)
		}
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

func defaultRemoteConfigDir(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "mako")
	}
	return filepath.Join(home, ".config", "mako")
}

func envWithout(base []string, drop ...string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(drop, k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func TestEnsureRemoteMakodPreservesSocketAndAppendsLogs(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	script := ensureRemoteMakodScript("/opt/mako/makod")
	// ~/.mako-ssh is named once, to find a makod an older build left there,
	// and makod is started in one place, under the default MAKO_HOME.
	if strings.Count(script, legacyHomeName) != 1 || strings.Count(script, "nohup") != 1 || !strings.Contains(script, `MAKO_HOME="$_cfg" nohup`) {
		t.Fatalf("ensureRemoteMakodScript must use default MAKO_HOME, not .mako-ssh:\n%s", script)
	}
	if strings.Contains(script, `rm -f "$_sock"`) {
		t.Fatalf("ensureRemoteMakodScript must never unlink an existing socket:\n%s", script)
	}
	if !strings.Contains(script, `>>"$_cfg/makod.log"`) {
		t.Fatalf("ensureRemoteMakodScript must append to makod.log:\n%s", script)
	}
	if !strings.Contains(script, `_end=$(( $(date +%s) + 15 ))`) {
		t.Fatalf("ensureRemoteMakodScript must wait up to 15s by the clock for slow login shells:\n%s", script)
	}
	if !strings.Contains(script, `_sock_probe "$_sock"`) || strings.Contains(script, `do _sock_alive`) {
		t.Fatalf("ensureRemoteMakodScript must wait with the single brief probe, not the retrying one:\n%s", script)
	}
	if !strings.Contains(script, `sha256 -q`) {
		t.Fatalf("ensureRemoteMakodScript must include BSD sha256 -q fallback:\n%s", script)
	}
	if !strings.Contains(script, `flock -n`) {
		t.Fatalf("ensureRemoteMakodScript must include flock -n fallback:\n%s", script)
	}

	// End-to-end execution with a fake makod that appends a log line and opens
	// daemon.sock after 300ms, verifying it starts under the default MAKO_HOME
	// and preserves existing log contents.
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}
	// Use a short /tmp path so Unix socket paths stay well under macOS's 104-byte sun_path limit.
	home, err := os.MkdirTemp("/tmp", "mako-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	cfgDir := defaultRemoteConfigDir(home)
	if err := os.MkdirAll(filepath.Join(cfgDir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(cfgDir, "makod.log")
	if err := os.WriteFile(logPath, []byte("previous-line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeMakod := filepath.Join(t.TempDir(), "fake-makod")
	pidFile := filepath.Join(home, "fake.pid")
	fakeBody := `#!/bin/sh
[ "${1:-}" = "-print-paths" ] && exit 2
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
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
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
	wantSock := "SOCK=" + filepath.Join(cfgDir, "run", "daemon.sock")
	if !strings.Contains(out, wantSock) {
		t.Fatalf("output = %q, want %q", out, wantSock)
	}
	if _, err := os.Stat(filepath.Join(home, ".mako-ssh")); !os.IsNotExist(err) {
		t.Fatalf("unexpected .mako-ssh directory created: %v", err)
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

func TestEnsureRemoteMakodLongHomeMatchesMakoenv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}
	base, err := os.MkdirTemp("/tmp", "mako-long-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	home := filepath.Join(base, strings.Repeat("u", 70))
	cfgDir := defaultRemoteConfigDir(home)

	// Compute expected socket via makoenv with a custom TMPDIR (like macOS GUI).
	shortTmp, err := os.MkdirTemp("/tmp", "vf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortTmp) })
	t.Setenv("TMPDIR", shortTmp)
	wantSock, err := makoenv.SocketPath(cfgDir)
	if err != nil {
		t.Fatalf("makoenv.SocketPath(%q): %v", cfgDir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(wantSock)) })

	fakeMakod := filepath.Join(t.TempDir(), "fake-makod")
	pidFile := filepath.Join(base, "fake.pid")
	fakeBody := `#!/bin/sh
[ "${1:-}" = "-print-paths" ] && exit 2
exec python3 -c 'import hashlib,os,signal,socket,sys
open(sys.argv[1], "w").write(str(os.getpid()))
d = os.environ["MAKO_HOME"]
name = f"mako-{os.getuid()}-{hashlib.sha256(d.encode()).hexdigest()[:12]}"
r = os.path.join("/tmp", name)
os.makedirs(r, mode=0o700, exist_ok=True)
p = os.path.join(r, "daemon.sock")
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

	// Run ensureRemoteMakodScript with TMPDIR unset (simulating non-interactive SSH).
	cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
	cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	out, err := cmd.CombinedOutput()
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})
	if err != nil {
		t.Fatalf("ensureRemoteMakodScript(long home) failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(string(out), "SOCK="+wantSock) {
		t.Fatalf("output = %q, want SOCK=%s", string(out), wantSock)
	}
}

func TestProbeDiscoversMacOSAppBundleMakod(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	script := probeScript("")
	for _, want := range []string{
		`"$HOME/Applications/Mako.app/Contents/MacOS/makod"`,
		`"$HOME/Applications/mako.app/Contents/MacOS/makod"`,
		`"/Applications/Mako.app/Contents/MacOS/makod"`,
		`"/Applications/mako.app/Contents/MacOS/makod"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("probeScript missing macOS app bundle path %s:\n%s", want, script)
		}
	}

	// Provide a fake uname on PATH so the probe script exercises both the
	// Darwin .app bundle fallback and the non-Darwin guard on any POSIX host
	// (including Linux CI runners).
	writeFakeUname := func(t *testing.T, osName string) string {
		t.Helper()
		binDir := t.TempDir()
		unamePath := filepath.Join(binDir, "uname")
		body := "#!/bin/sh\nif [ \"$1\" = \"-m\" ]; then echo arm64; else echo " + osName + "; fi\n"
		if err := os.WriteFile(unamePath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return binDir
	}

	// Strip Homebrew/usr/local entries from RemotePathPrelude in the
	// executed test script so host-installed makod binaries on macOS
	// cannot shadow the .app bundle fallback under test.
	isolatedScript := strings.Replace(script, ":/opt/homebrew/bin:/usr/local/bin", "", 1)
	if isolatedScript == script {
		t.Fatalf("expected RemotePathPrelude to contain :/opt/homebrew/bin:/usr/local/bin")
	}

	for _, appName := range []string{"Mako.app", "mako.app"} {
		t.Run(appName, func(t *testing.T) {
			home := t.TempDir()
			bundleMakod := filepath.Join(home, "Applications", appName, "Contents", "MacOS", "makod")
			if err := os.MkdirAll(filepath.Dir(bundleMakod), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(bundleMakod, []byte("#!/bin/sh\necho makod 0.0.0-test\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			fakeBin := writeFakeUname(t, "Darwin")
			cmd := exec.Command("/bin/sh", "-c", isolatedScript)
			cmd.Env = []string{"HOME=" + home, "PATH=" + fakeBin + ":/usr/bin:/bin", "SHELL=/bin/sh"}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("probeScript failed: %v\nout=%s", err, out)
			}
			res := ParseProbeOutput(string(out))
			gotInfo, err := os.Stat(res.MakodPath)
			if err != nil {
				t.Fatalf("Stat(MakodPath=%q): %v (raw=%q)", res.MakodPath, err, string(out))
			}
			wantInfo, err := os.Stat(bundleMakod)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(gotInfo, wantInfo) {
				t.Fatalf("MakodPath = %q, want same file as %q (raw=%q)", res.MakodPath, bundleMakod, string(out))
			}
		})
	}

	t.Run("skipped-on-linux", func(t *testing.T) {
		home := t.TempDir()
		bundleMakod := filepath.Join(home, "Applications", "Mako.app", "Contents", "MacOS", "makod")
		if err := os.MkdirAll(filepath.Dir(bundleMakod), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bundleMakod, []byte("#!/bin/sh\necho makod 0.0.0-test\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeBin := writeFakeUname(t, "Linux")
		cmd := exec.Command("/bin/sh", "-c", isolatedScript)
		cmd.Env = []string{"HOME=" + home, "PATH=" + fakeBin + ":/usr/bin:/bin", "SHELL=/bin/sh"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("probeScript failed: %v\nout=%s", err, out)
		}
		res := ParseProbeOutput(string(out))
		if res.MakodPath != "" {
			t.Fatalf("MakodPath = %q on Linux host, want empty (raw=%q)", res.MakodPath, string(out))
		}
	})
}

// writeFakeMakodScript creates a small executable fake makod that binds its
// Unix socket at the exact path makoenv.SocketPath computes (handling both
// short <MAKO_HOME>/run and long >88-byte /tmp/mako-<uid>-<hash> fallback).
func writeFakeMakodScript(t *testing.T, pidFile string) string {
	t.Helper()
	fakeMakod := filepath.Join(t.TempDir(), "fake-makod")
	fakeBody := `#!/bin/sh
[ "${1:-}" = "-print-paths" ] && exit 2
exec python3 -c 'import hashlib,os,signal,socket,sys
open(sys.argv[1], "w").write(str(os.getpid()))
d = os.path.normpath(os.environ["MAKO_HOME"])
r = os.path.join(d, "run")
if len(r.encode("utf-8")) > 88:
    name = f"mako-{os.getuid()}-{hashlib.sha256(d.encode()).hexdigest()[:12]}"
    r = os.path.join("/tmp", name)
os.makedirs(r, mode=0o700, exist_ok=True)
p = os.path.join(r, "daemon.sock")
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
	return fakeMakod
}

func cleanupFakePID(t *testing.T, pidFile string) {
	t.Helper()
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})
}

func TestEnsureRemoteMakodMakoHomeOverrideAndTrailingSlash(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}
	base, err := os.MkdirTemp("/tmp", "mako-mh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	t.Run("short_MAKO_HOME_with_trailing_slash", func(t *testing.T) {
		cfgDir := filepath.Join(base, "custom")
		wantSock, err := makoenv.SocketPath(cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(base, "short.pid")
		fakeMakod := writeFakeMakodScript(t, pidFile)
		cleanupFakePID(t, pidFile)

		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+cfgDir+"///")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ensureRemoteMakodScript failed: %v\nout=%s", err, out)
		}
		if !strings.Contains(string(out), "SOCK="+wantSock) {
			t.Fatalf("output = %q, want SOCK=%s", string(out), wantSock)
		}
	})

	t.Run("long_MAKO_HOME_trailing_slash_parity", func(t *testing.T) {
		cfgDir := filepath.Join(base, strings.Repeat("m", 80))
		wantSock, err := makoenv.SocketPath(cfgDir + "/")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(wantSock)) })

		pidFile := filepath.Join(base, "long.pid")
		fakeMakod := writeFakeMakodScript(t, pidFile)
		cleanupFakePID(t, pidFile)

		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+cfgDir+"/")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ensureRemoteMakodScript failed: %v\nout=%s", err, out)
		}
		if !strings.Contains(string(out), "SOCK="+wantSock) {
			t.Fatalf("output = %q, want SOCK=%s", string(out), wantSock)
		}
	})
}

func TestEnsureRemoteMakodSpacesInHome(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}
	base, err := os.MkdirTemp("/tmp", "mako sp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	home := filepath.Join(base, "my user")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgDir := defaultRemoteConfigDir(home)
	wantSock, err := makoenv.SocketPath(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(wantSock)) })

	pidFile := filepath.Join(base, "spaces.pid")
	fakeMakod := writeFakeMakodScript(t, pidFile)
	cleanupFakePID(t, pidFile)

	cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
	cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+home+"/", "XDG_CONFIG_HOME="+filepath.Join(home, ".config")+"/")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ensureRemoteMakodScript(spaces in HOME) failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(string(out), "SOCK="+wantSock) {
		t.Fatalf("output = %q, want SOCK=%s", string(out), wantSock)
	}
}

func TestEnsureRemoteMakodUTF8MultibyteLongPathMatchesMakoenv(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}
	base, err := os.MkdirTemp("/tmp", "mako-u8-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	// 25 Korean syllables = 25 runes (75 UTF-8 bytes), so len(cfgDir+"/run")
	// is > 88 bytes while its character count stays well under 88.
	cfgDir := filepath.Join(base, strings.Repeat("가", 25))
	runPath := filepath.Join(cfgDir, "run")
	if len([]rune(runPath)) > 88 || len(runPath) <= 88 {
		t.Fatalf("bad test fixture lengths: runes=%d bytes=%d", len([]rune(runPath)), len(runPath))
	}
	wantSock, err := makoenv.SocketPath(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(wantSock)) })
	if !strings.HasPrefix(wantSock, "/tmp/mako-") {
		t.Fatalf("expected /tmp fallback for multibyte path, got %q", wantSock)
	}

	pidFile := filepath.Join(base, "utf8.pid")
	fakeMakod := writeFakeMakodScript(t, pidFile)
	cleanupFakePID(t, pidFile)

	cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
	cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+cfgDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ensureRemoteMakodScript(UTF-8 long path) failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(string(out), "SOCK="+wantSock) {
		t.Fatalf("output = %q, want SOCK=%s", string(out), wantSock)
	}
}

func TestEnsureRemoteMakodRejectsSymlinkRunDir(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	base, err := os.MkdirTemp("/tmp", "mako-sym-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	cfgDir := filepath.Join(base, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "victim")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(cfgDir, "run")); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript("/usr/bin/true"))
	cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+cfgDir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("ensureRemoteMakodScript succeeded on symlinked run dir, out=%s", out)
	}
	if strings.Contains(string(out), "SOCK=") {
		t.Fatalf("ensureRemoteMakodScript must not return SOCK= for symlinked run dir: %s", out)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("symlink target mode changed to %o, want 0755", fi.Mode().Perm())
	}
}

// Two connections can each start a makod: the second exits on makod.lock
// while the first still reads the login shell's environment. The script
// must wait for the first one's socket rather than report a failure.
func TestEnsureRemoteMakodWaitsForDaemonHoldingLock(t *testing.T) {
	t.Parallel()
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
	cfgDir := defaultRemoteConfigDir(home)
	if err := os.MkdirAll(filepath.Join(cfgDir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(cfgDir, "run", "daemon.sock")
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
`, filepath.Join(cfgDir, "makod.lock"), sock, locked)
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
	cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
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
	cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "load config: bad") {
		t.Fatalf("ensureRemoteMakodScript = (%q, %v), want a failure with the log's end", out, err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("a makod that exited was waited for %v", took)
	}
}

// TestFakeSSHStdioBridgeHelper is an in-process helper used by
// TestStartDaemonTunnelStdioBridge to emulate OpenSSH invoking the remote
// `sh -c <script>` command on the server without opening any local TCP port.
func TestFakeSSHStdioBridgeHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv("MAKO_FAKE_SSH_STDIO_HELPER") != "1" {
		return
	}
	args := os.Args
	idx := slices.Index(args, "--")
	if idx < 0 {
		os.Exit(2)
	}
	sshArgs := args[idx+1:]
	remoteSock := os.Getenv("MAKO_FAKE_REMOTE_SOCK")
	mode := os.Getenv("MAKO_FAKE_SSH_BRIDGE_MODE")

	// Reject any attempt to use `-L` when testing stdio forwarding.
	if slices.Contains(sshArgs, "-L") {
		_, _ = os.Stderr.WriteString("unexpected -L flag in stdio bridge mode\n")
		os.Exit(3)
	}
	remoteCmd := ""
	if len(sshArgs) > 0 {
		remoteCmd = sshArgs[len(sshArgs)-1]
	}
	if strings.Contains(remoteCmd, "MKMUX01") {
		switch mode {
		case "go":
			// Simulate remote `makod ssh-bridge <sock>` using ServeSocketMux directly.
			if err := ServeSocketMux(os.Stdin, os.Stdout, remoteSock); err != nil {
				_, _ = os.Stderr.WriteString(err.Error() + "\n")
				os.Exit(4)
			}
			os.Exit(0)
		case "python":
			// Simulate remote sshd passing the remote command line to `sh -c`.
			cmd := exec.Command("sh", "-c", remoteCmd)
			cmd.Stdin = os.Stdin
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				os.Exit(5)
			}
			os.Exit(0)
		}
		os.Exit(6)
	}

	// Step 1: ensureRemoteMakodScript call -> report remote socket path.
	_, _ = os.Stdout.WriteString("SOCK=" + remoteSock + "\n")
	os.Exit(0)
}

// Property under attack: Windows SSH daemon tunneling (and Unix fallback for
// `-L`-unsafe remote socket paths such as `%`/`:`) forwards the remote makod
// Unix socket exclusively over private SSH stdin/stdout pipes with zero local
// TCP listeners, completes Hello/Welcome, supports concurrent follow-up dials,
// and terminates cleanly on Close/EOF.
// Scope and seam: startDaemonTunnel(..., forceStdio=true/false), DaemonTunnel.Dial, DaemonTunnel.Close.
// Independent oracle: real in-process mako protocol Welcome server over Unix socket.
// Distinct fault: exposing remote makod on an unauthenticated 127.0.0.1 TCP port,
// interpolating unsafe characters into `-L`, or failing Windows SSH daemon tunnels.
func TestStartDaemonTunnelStdioBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX wrapper script and AF_UNIX server test runs on Unix")
	}

	for _, tc := range []struct {
		name       string
		dirName    string
		forceStdio bool
		mode       string
	}{
		{name: "windows_go_bridge_spaces", dirName: "App Support", forceStdio: true, mode: "go"},
		{name: "windows_python_fallback", dirName: "App Support", forceStdio: true, mode: "python"},
		{name: "unix_unsafe_percent_falls_back_to_stdio", dirName: "dir%USERPROFILE%", forceStdio: false, mode: "go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == "python" {
				if _, err := exec.LookPath("python3"); err != nil {
					t.Skip("python3 not installed")
				}
			}
			base, err := os.MkdirTemp("/tmp", "mako-stdio-tun-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(base) })

			remoteDir := filepath.Join(base, tc.dirName)
			if err := os.MkdirAll(remoteDir, 0o700); err != nil {
				t.Fatal(err)
			}
			remoteSock := filepath.Join(remoteDir, "daemon.sock")
			ln, err := transport.Listen(remoteSock)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go func(conn net.Conn) {
						defer conn.Close()
						s := transport.NewStream(conn)
						env, err := s.Recv()
						if err != nil || env.Type() != protocol.TypeHello {
							return
						}
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "remote-mac", Name: "mac", Version: "v0.10.2"},
						})
					}(c)
				}
			}()

			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			wrapper := filepath.Join(base, "fake-ssh")
			// For python fallback, point makodPath at /usr/bin/false so `--ssh-bridge-check` fails.
			makodPath := "/usr/local/bin/makod"
			if tc.mode == "python" {
				makodPath = "/usr/bin/false"
			}
			script := "#!/bin/sh\nMAKO_FAKE_SSH_STDIO_HELPER=1 MAKO_FAKE_SSH_BRIDGE_MODE=" + tc.mode +
				" MAKO_FAKE_REMOTE_SOCK=" + ShellQuote(remoteSock) +
				" exec " + ShellQuote(exe) + " -test.run=^TestFakeSSHStdioBridgeHelper$ -- \"$@\"\n"
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			old := SSHBinary
			SSHBinary = wrapper
			t.Cleanup(func() { SSHBinary = old })

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tun, err := startDaemonTunnel(ctx, config.SSHHost{ID: "mac1", Host: "mac.local"}, makodPath, "", filepath.Join(base, "unused.sock"), &protocol.Hello{Name: "win"}, tc.forceStdio)
			if err != nil {
				t.Fatalf("startDaemonTunnel failed: %v", err)
			}
			defer tun.Close()

			if tun.LocalNet != "stdio" {
				t.Fatalf("LocalNet = %q, want %q", tun.LocalNet, "stdio")
			}
			if tun.LocalSock != "" {
				t.Fatalf("LocalSock = %q, want empty (no TCP/socket exposure)", tun.LocalSock)
			}
			if tun.RemoteNode.GetId() != "remote-mac" || tun.RemoteNode.GetName() != "mac" {
				t.Fatalf("RemoteNode = %+v, want remote-mac/mac", tun.RemoteNode)
			}

			// Concurrent follow-up dials must succeed over the same private mux.
			for range 3 {
				stream, err := tun.Dial(ctx)
				if err != nil {
					t.Fatalf("tun.Dial over stdio mux failed: %v", err)
				}
				if err := stream.Hail(&protocol.Hello{Name: "win"}); err != nil {
					_ = stream.Close()
					t.Fatalf("stream.Hail: %v", err)
				}
				node, err := stream.Welcomed()
				_ = stream.Close()
				if err != nil {
					t.Fatalf("stream.Welcomed: %v", err)
				}
				if node.GetId() != "remote-mac" {
					t.Fatalf("follow-up Welcome node = %q, want remote-mac", node.GetId())
				}
			}

			if err := tun.Close(); err != nil {
				t.Fatalf("tun.Close: %v", err)
			}
			select {
			case <-tun.Done():
			case <-time.After(3 * time.Second):
				t.Fatal("ssh stdio bridge process did not exit on Close")
			}
		})
	}
}

func TestEnsureRemoteMakodHardeningAndParity(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for fake unix socket listener")
	}

	t.Run("non_canonical_long_MAKO_HOME_matches_makoenv", func(t *testing.T) {
		base, err := os.MkdirTemp("/tmp", "mako-nc-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		rawCfg := filepath.Join(base, strings.Repeat("n", 75)) + "//./sub"
		wantSock, err := makoenv.SocketPath(rawCfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(wantSock)) })

		pidFile := filepath.Join(base, "nc.pid")
		fakeMakod := writeFakeMakodScript(t, pidFile)
		cleanupFakePID(t, pidFile)

		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+rawCfg)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ensureRemoteMakodScript failed: %v\nout=%s", err, out)
		}
		if !strings.Contains(string(out), "SOCK="+wantSock) {
			t.Fatalf("output = %q, want SOCK=%s", string(out), wantSock)
		}
	})

	t.Run("symlink_MAKO_HOME_rejected_without_chmod_target", func(t *testing.T) {
		base, err := os.MkdirTemp("/tmp", "mako-symcfg-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		victim := filepath.Join(base, "victim")
		if err := os.MkdirAll(victim, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(victim, 0o755); err != nil {
			t.Fatal(err)
		}
		linkCfg := filepath.Join(base, "linkcfg")
		if err := os.Symlink(victim, linkCfg); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript("/usr/bin/true"))
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+linkCfg)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("expected error on symlinked MAKO_HOME, got out=%s", out)
		}
		fi, err := os.Stat(victim)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("symlink target mode changed to %o, want 0755", fi.Mode().Perm())
		}
	})

	t.Run("existing_MAKO_HOME_permissions_preserved", func(t *testing.T) {
		base, err := os.MkdirTemp("/tmp", "mako-perm-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		cfgDir := filepath.Join(base, "shared")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(base, "perm.pid")
		fakeMakod := writeFakeMakodScript(t, pidFile)
		cleanupFakePID(t, pidFile)

		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "MAKO_HOME="+cfgDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ensureRemoteMakodScript failed: %v\nout=%s", err, out)
		}
		fi, err := os.Stat(cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("existing MAKO_HOME mode changed to %o, want 0755", fi.Mode().Perm())
		}
	})

	t.Run("legacy_sanbo_migrated_before_start", func(t *testing.T) {
		base, err := os.MkdirTemp("/tmp", "mako-sanbo-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		cfgDir := defaultRemoteConfigDir(base)
		sanboDir := filepath.Join(filepath.Dir(cfgDir), "sanbo")
		if err := os.MkdirAll(sanboDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sanboDir, "config.json"), []byte(`{"node_id":"legacy"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(base, "sanbo.pid")
		fakeMakod := writeFakeMakodScript(t, pidFile)
		cleanupFakePID(t, pidFile)

		cmd := exec.Command("/bin/sh", "-c", ensureRemoteMakodScript(fakeMakod))
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME", "TMPDIR"), "HOME="+base, "XDG_CONFIG_HOME="+filepath.Join(base, ".config"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ensureRemoteMakodScript failed: %v\nout=%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(cfgDir, "config.json")); err != nil {
			t.Fatalf("expected legacy sanbo config migrated to %s: %v", cfgDir, err)
		}
	})

	t.Run("probe_guards_macos_bundle_by_darwin_os", func(t *testing.T) {
		script := probeScript("")
		if !strings.Contains(script, `[ "$_os" = "Darwin" ]`) {
			t.Fatalf("probeScript must guard macOS .app bundle search by Darwin OS:\n%s", script)
		}
	})
}

func TestOpenLoopbackTunnelTargetHostFormatting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake ssh test")
	}
	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-W\" ]; then\n" +
		"  printf '%s' \"$2\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := SSHBinary
	SSHBinary = fakeSSH
	t.Cleanup(func() { SSHBinary = old })

	h := config.SSHHost{ID: "box", Host: "box.internal", User: "ops"}
	for _, tc := range []struct {
		targetHost string
		port       int
		wantTarget string
		wantErr    bool
	}{
		{"::1", 3000, "[::1]:3000", false},
		{"[::1]", 3000, "[::1]:3000", false},
		{"127.0.0.1", 8080, "127.0.0.1:8080", false},
		{"", 5173, "localhost:5173", false},
		{"localhost", 5173, "localhost:5173", false},
		{"app.localhost", 5173, "localhost:5173", false},
		{"10.0.0.5", 3000, "", true},
		{"example.com", 3000, "", true},
		{"127.0.0.1", 0, "", true},
	} {
		conn, addr, err := OpenLoopbackTunnel(context.Background(), h, "", tc.targetHost, tc.port)
		if tc.wantErr {
			if err == nil {
				_ = conn.Close()
				t.Fatalf("OpenLoopbackTunnel(%q, %d) unexpectedly succeeded (addr=%q)", tc.targetHost, tc.port, addr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("OpenLoopbackTunnel(%q, %d) error: %v", tc.targetHost, tc.port, err)
		}
		out, rerr := io.ReadAll(conn)
		_ = conn.Close()
		if rerr != nil {
			t.Fatalf("read fake ssh output for (%q, %d): %v", tc.targetHost, tc.port, rerr)
		}
		if addr != tc.wantTarget || string(out) != tc.wantTarget {
			t.Fatalf("OpenLoopbackTunnel(%q, %d) = (addr=%q, argv=%q), want %q", tc.targetHost, tc.port, addr, string(out), tc.wantTarget)
		}
	}
}
