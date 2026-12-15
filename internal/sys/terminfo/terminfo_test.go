package terminfo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type isolatedEnv struct {
	home        string
	terminfoDir string
	makoHome    string
	sshConfig   string
}

func setupIsolatedEnv(t *testing.T) isolatedEnv {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	terminfoDir := filepath.Join(home, ".terminfo")
	makoHome := filepath.Join(base, "mako")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.MkdirAll(makoHome, 0o700); err != nil {
		t.Fatalf("mkdir makoHome: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// Point $TERMINFO at a separate path (simulating Ghostty's app bundle) to
	// ensure default resolution targets ~/.terminfo and never writes into $TERMINFO.
	t.Setenv("TERMINFO", filepath.Join(base, "external-ghostty-bundle-terminfo"))
	t.Setenv("MAKO_HOME", makoHome)
	return isolatedEnv{
		home:        home,
		terminfoDir: terminfoDir,
		makoHome:    makoHome,
		sshConfig:   filepath.Join(home, ".ssh", "config"),
	}
}

func TestSourceContainsCanonicalHeaderAndCapabilities(t *testing.T) {
	src := Source()
	if !strings.HasPrefix(src, "xterm-ghostty|ghostty|Ghostty terminal emulator,\n") {
		t.Fatalf("unexpected terminfo header: %q", src[:min(80, len(src))])
	}
	for _, cap := range []string{"\tTc,\n", "\tSu,\n", "\tfullkbd,\n", "\tcolors#256,\n", "\tSetulc=", "\tSync=", "\tMs="} {
		if !strings.Contains(src, cap) {
			t.Errorf("embedded terminfo source missing capability %q", cap)
		}
	}
}

func TestRenderGuardFileNoInnerQuotesForOpenSSH9Compat(t *testing.T) {
	// OpenSSH <= 9.6p1 strdelim() splits on the first inner '"' without
	// unescaping '\"'. Verify rendered Match lines use strictly two double
	// quotes (around the exec argument) and zero backslashes.
	for _, hosts := range [][]string{nil, {"prod", "10.0.0.5"}} {
		rendered, err := RenderGuardFile(hosts)
		if err != nil {
			t.Fatalf("RenderGuardFile(%v): %v", hosts, err)
		}
		if strings.Contains(rendered, `\"`) || strings.Contains(rendered, `\`) {
			t.Errorf("RenderGuardFile(%v) must not contain backslash escapes:\n%s", hosts, rendered)
		}
		foundMatch := false
		for line := range strings.SplitSeq(rendered, "\n") {
			if strings.HasPrefix(line, "Match ") {
				foundMatch = true
				if n := strings.Count(line, `"`); n != 2 {
					t.Errorf("Match line quote count = %d, want 2:\n%s", n, line)
				}
			}
		}
		if !foundMatch {
			t.Errorf("RenderGuardFile(%v) missing Match line:\n%s", hosts, rendered)
		}
	}
}

func TestNormalizeHostPatternAndValidateSSHTarget(t *testing.T) {
	valid := []struct {
		raw         string
		wantTarget  string
		wantPattern string
	}{
		{raw: "prod", wantTarget: "prod", wantPattern: "prod"},
		{raw: "  ubuntu@prod.example.com ", wantTarget: "ubuntu@prod.example.com", wantPattern: "prod.example.com"},
		{raw: "deploy.user@10.0.0.5", wantTarget: "deploy.user@10.0.0.5", wantPattern: "10.0.0.5"},
		{raw: "root@[::1]", wantTarget: "root@::1", wantPattern: "::1"},
		{raw: "ssh://alice@box.internal:2222", wantTarget: "ssh://alice@box.internal:2222", wantPattern: "box.internal"},
		{raw: "ProdBox", wantTarget: "ProdBox", wantPattern: "prodbox"},
	}
	for _, tc := range valid {
		target, pat, err := ValidateSSHTarget(tc.raw)
		if err != nil {
			t.Errorf("ValidateSSHTarget(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if target != tc.wantTarget || pat != tc.wantPattern {
			t.Errorf("ValidateSSHTarget(%q) = (%q, %q), want (%q, %q)", tc.raw, target, pat, tc.wantTarget, tc.wantPattern)
		}
	}

	invalid := []string{
		"",
		"   ",
		"-oProxyCommand=evil",
		"-p22",
		"!negated",
		"user@",
		"@host",
		"-baduser@host",
		"host,-bad",
		"host with spaces",
		"host\ninjected",
		"host\"quote",
		"host'quote",
		"host#comment",
		"host;cmd",
		"host$env",
		"*.wildcard.example.com",
		"web-?",
		"ssh://user@host/path",
		"ssh://user@host?q=1",
		"ssh://user@host#frag",
	}
	for _, raw := range invalid {
		if _, _, err := ValidateSSHTarget(raw); err == nil {
			t.Errorf("ValidateSSHTarget(%q) succeeded, expected error", raw)
		}
	}

	// NormalizeHostPattern allows concrete removal patterns while still rejecting injection chars.
	if p, err := NormalizeHostPattern("*.corp.internal"); err != nil || p != "*.corp.internal" {
		t.Errorf("NormalizeHostPattern(*.corp.internal) = (%q, %v)", p, err)
	}
	for _, bad := range []string{"!bad", "-bad", "a,b", "a b", "a\"b", "a\nb"} {
		if _, err := NormalizeHostPattern(bad); err == nil {
			t.Errorf("NormalizeHostPattern(%q) succeeded, expected error", bad)
		}
	}
}

func TestSetupDryRunWritesNothing(t *testing.T) {
	env := setupIsolatedEnv(t)
	tools := ToolNames{}
	if _, err := exec.LookPath("tic"); err != nil {
		// Provide a fake tic binary so dry-run tests the compile preview path everywhere.
		binDir := t.TempDir()
		fakeTic := writeFakeExecutable(t, binDir, "tic", "#!/bin/sh\nexit 0\n")
		tools.Tic = fakeTic
	}

	res, err := Setup(context.Background(), SetupOptions{
		DryRun: true,
		Tools:  tools,
	})
	if err != nil {
		t.Fatalf("Setup(DryRun): %v", err)
	}
	if !res.DryRun {
		t.Fatal("expected DryRun=true")
	}
	if res.Local.Action != "would_compile" {
		t.Errorf("Local.Action = %q, want would_compile", res.Local.Action)
	}
	if res.Guard.Action != "would_configure" {
		t.Errorf("Guard.Action = %q, want would_configure", res.Guard.Action)
	}
	if _, err := os.Stat(env.terminfoDir); !os.IsNotExist(err) {
		t.Errorf("dry-run created terminfoDir: err=%v", err)
	}
	if _, err := os.Stat(env.sshConfig); !os.IsNotExist(err) {
		t.Errorf("dry-run created sshConfig: err=%v", err)
	}
}

func TestInstallLocalFallbackAndMissingTicError(t *testing.T) {
	env := setupIsolatedEnv(t)

	// 1. Neither tic nor infocmp nor compiled file exists -> actionable error.
	missingTools := ToolNames{
		Tic:     "mako-nonexistent-tic-binary",
		Infocmp: "mako-nonexistent-infocmp-binary",
	}
	_, err := InstallLocal(context.Background(), "", false, false, missingTools)
	if err == nil || !strings.Contains(err.Error(), "ncurses") {
		t.Fatalf("expected actionable missing-tic error mentioning ncurses, got %v", err)
	}

	// 2. Compiled entry already exists in $TERMINFO while tic is absent -> skip gracefully.
	entryFile := filepath.Join(env.terminfoDir, "x", TermName)
	if err := os.MkdirAll(filepath.Dir(entryFile), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(entryFile, []byte("compiled-terminfo-stub"), 0o644); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	res, err := InstallLocal(context.Background(), "", false, false, missingTools)
	if err != nil {
		t.Fatalf("InstallLocal with existing compiled file and missing tic: %v", err)
	}
	if res.Action != "skipped_already_present" {
		t.Errorf("Action = %q, want skipped_already_present", res.Action)
	}

	// 3. No file in $TERMINFO, tic absent, but infocmp succeeds (e.g. system terminfo).
	if runtime.GOOS != "windows" {
		emptyDir := filepath.Join(t.TempDir(), "empty-terminfo")
		binDir := t.TempDir()
		fakeInfocmp := writeFakeExecutable(t, binDir, "fake-infocmp", "#!/bin/sh\nexit 0\n")
		res2, err := InstallLocal(context.Background(), emptyDir, false, false, ToolNames{
			Tic:     "mako-nonexistent-tic-binary",
			Infocmp: fakeInfocmp,
		})
		if err != nil {
			t.Fatalf("InstallLocal with system infocmp and missing tic: %v", err)
		}
		if res2.Action != "skipped_already_present" {
			t.Errorf("Action = %q, want skipped_already_present", res2.Action)
		}
	}
}

func TestGuardLifecyclePreservesUserConfigByteForByte(t *testing.T) {
	env := setupIsolatedEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	originalUserConfig := strings.Join([]string{
		"# Personal OpenSSH settings",
		"ServerAliveInterval 30",
		"",
		"Host bastion",
		"    HostName 203.0.113.10",
		"    User ops",
		"",
	}, "\n")
	if err := os.WriteFile(env.sshConfig, []byte(originalUserConfig), 0o600); err != nil {
		t.Fatalf("write user ssh config: %v", err)
	}

	// Configure guard.
	res, err := EnsureGuard("", nil, true, false)
	if err != nil {
		t.Fatalf("EnsureGuard: %v", err)
	}
	if res.Action != "configured" || !res.Changed {
		t.Fatalf("unexpected first EnsureGuard result: %+v", res)
	}
	if res.IncludeTarget != "~/.ssh/mako_terminfo_config" {
		t.Errorf("IncludeTarget = %q, want ~/.ssh/mako_terminfo_config", res.IncludeTarget)
	}

	if runtime.GOOS != "windows" {
		for _, p := range []string{env.sshConfig, res.GuardPath} {
			fi, statErr := os.Stat(p)
			if statErr != nil {
				t.Fatalf("stat %s: %v", p, statErr)
			}
			if got := fi.Mode().Perm(); got != 0o600 {
				t.Errorf("%s mode = %04o, want 0600", p, got)
			}
		}
	}

	// Re-running EnsureGuard is an idempotent no-op.
	res2, err := EnsureGuard("", nil, true, false)
	if err != nil {
		t.Fatalf("second EnsureGuard: %v", err)
	}
	if res2.Action != "unchanged" || res2.Changed {
		t.Errorf("expected unchanged idempotent run, got %+v", res2)
	}

	// Register hosts, then verify re-running EnsureGuard with nil extraHosts preserves them.
	if _, err := EnsureGuard("", []string{"ubuntu@prod", "staging"}, true, false); err != nil {
		t.Fatalf("EnsureGuard add hosts: %v", err)
	}
	if _, err := EnsureGuard("", nil, true, false); err != nil {
		t.Fatalf("EnsureGuard preserve hosts: %v", err)
	}
	hosts, st, err := ListHosts("")
	if err != nil {
		t.Fatalf("ListHosts: %v", err)
	}
	if !st.Active || st.State != "active" {
		t.Errorf("expected active guard, got %+v", st)
	}
	if !slices.Equal(hosts, []string{"prod", "staging"}) {
		t.Errorf("hosts = %v, want [prod staging]", hosts)
	}

	// Remove one host.
	removed, remaining, _, err := RemoveHosts("", []string{"ubuntu@prod"})
	if err != nil {
		t.Fatalf("RemoveHosts: %v", err)
	}
	if !slices.Equal(removed, []string{"prod"}) || !slices.Equal(remaining, []string{"staging"}) {
		t.Errorf("removed=%v remaining=%v, want [prod] / [staging]", removed, remaining)
	}

	// Remove guard completely -> original user ~/.ssh/config restored byte-for-byte.
	rmRes, err := RemoveGuard("")
	if err != nil {
		t.Fatalf("RemoveGuard: %v", err)
	}
	if rmRes.Action != "removed" || !rmRes.Changed {
		t.Errorf("unexpected RemoveGuard result: %+v", rmRes)
	}
	afterBytes, err := os.ReadFile(env.sshConfig)
	if err != nil {
		t.Fatalf("read sshConfig after RemoveGuard: %v", err)
	}
	if string(afterBytes) != originalUserConfig {
		t.Errorf("user ssh config altered after RemoveGuard:\ngot:\n%q\nwant:\n%q", string(afterBytes), originalUserConfig)
	}
	if _, err := os.Stat(res.GuardPath); !os.IsNotExist(err) {
		t.Errorf("guard snippet should be deleted, stat err=%v", err)
	}

	// Removing again is a clean idempotent no-op.
	rmRes2, err := RemoveGuard("")
	if err != nil {
		t.Fatalf("second RemoveGuard: %v", err)
	}
	if rmRes2.Action != "unchanged" || rmRes2.Changed {
		t.Errorf("expected unchanged second RemoveGuard, got %+v", rmRes2)
	}
}

func TestMalformedBlockRefusesToClobberUserConfig(t *testing.T) {
	env := setupIsolatedEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	broken := "# BEGIN MAKO TERMINFO\nHost precious\n    HostName 10.0.0.1\n"
	if err := os.WriteFile(env.sshConfig, []byte(broken), 0o600); err != nil {
		t.Fatalf("write broken config: %v", err)
	}

	if _, err := EnsureGuard("", nil, true, false); err == nil {
		t.Fatal("expected error on unclosed managed block")
	}
	if _, err := RemoveGuard(""); err == nil {
		t.Fatal("expected error on unclosed managed block during remove")
	}
	got, _ := os.ReadFile(env.sshConfig)
	if string(got) != broken {
		t.Fatal("broken config should not have been modified")
	}
}

func TestRealTicAndOpenSSHGuardIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX OpenSSH Match exec and tic integration test runs on Unix")
	}
	ticPath, err := exec.LookPath("tic")
	if err != nil {
		t.Skip("tic not found on PATH")
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh not found on PATH")
	}

	env := setupIsolatedEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	userCfg := strings.Join([]string{
		"ServerAliveInterval 37",
		"",
		"Host prod",
		"    HostName 10.0.0.5",
		"    User ubuntu",
		"",
		"Host alias-to-prod-ip",
		"    HostName 10.0.0.5",
		"",
		"Host explicit-term",
		"    HostName 10.0.0.99",
		"    SetEnv TERM=vt100",
		"",
	}, "\n")
	if err := os.WriteFile(env.sshConfig, []byte(userCfg), 0o600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}

	// Run full Setup using real tic into isolated temp TERMINFO + temp HOME/.ssh/config.
	setupRes, err := Setup(context.Background(), SetupOptions{
		Tools: ToolNames{Tic: ticPath},
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if setupRes.Local.Action != "compiled" || setupRes.Local.CompiledPath == "" {
		t.Fatalf("expected compiled local terminfo, got %+v", setupRes.Local)
	}

	if infocmpPath, err := exec.LookPath("infocmp"); err == nil {
		for _, name := range []string{"xterm-ghostty", "ghostty"} {
			out, icErr := exec.Command(infocmpPath, "-x", "-A", env.terminfoDir, name).CombinedOutput()
			if icErr != nil {
				t.Fatalf("infocmp -x -A %s %s failed: %v\n%s", env.terminfoDir, name, icErr, out)
			}
		}
	}

	evalSSHSetEnv := func(termVal, target string) []string {
		t.Helper()
		cmd := exec.Command(sshPath, "-F", env.sshConfig, "-G", target)
		cmdEnv := make([]string, 0, len(os.Environ())+2)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "TERM=") || strings.HasPrefix(kv, "HOME=") {
				continue
			}
			cmdEnv = append(cmdEnv, kv)
		}
		cmdEnv = append(cmdEnv, "HOME="+env.home)
		if termVal != "" {
			cmdEnv = append(cmdEnv, "TERM="+termVal)
		}
		cmd.Env = cmdEnv
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("ssh -G %s (TERM=%q) failed: %v\n%s", target, termVal, runErr, out)
		}
		var setenvs []string
		hasKeepAlive := false
		for line := range strings.SplitSeq(string(out), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "setenv ") {
				setenvs = append(setenvs, strings.TrimPrefix(line, "setenv "))
			}
			if line == "serveraliveinterval 37" {
				hasKeepAlive = true
			}
		}
		if !hasKeepAlive {
			t.Errorf("ssh -G %s lost global ServerAliveInterval 37", target)
		}
		return setenvs
	}

	// With 0 registered hosts: every unknown host gets TERM=xterm-256color when TERM=xterm-ghostty.
	if got := evalSSHSetEnv("xterm-ghostty", "prod"); !slices.Equal(got, []string{"TERM=xterm-256color"}) {
		t.Fatalf("unregistered prod with xterm-ghostty: setenv=%v, want [TERM=xterm-256color]", got)
	}
	if got := evalSSHSetEnv("xterm-ghostty", "unknown.example.com"); !slices.Equal(got, []string{"TERM=xterm-256color"}) {
		t.Fatalf("unknown host with xterm-ghostty: setenv=%v, want [TERM=xterm-256color]", got)
	}
	// User's explicit SetEnv on a Host block still wins.
	if got := evalSSHSetEnv("xterm-ghostty", "explicit-term"); !slices.Equal(got, []string{"TERM=vt100"}) {
		t.Fatalf("explicit-term host: setenv=%v, want [TERM=vt100]", got)
	}
	// Non-ghostty TERM is untouched.
	if got := evalSSHSetEnv("xterm-256color", "unknown.example.com"); len(got) != 0 {
		t.Fatalf("non-ghostty TERM should not add SetEnv, got %v", got)
	}

	// Register `prod` and `10.0.0.5` via InstallHosts using a fake ssh script that
	// compiles the piped terminfo into a remote temp directory with real tic!
	remoteHome := filepath.Join(t.TempDir(), "remote-home")
	if err := os.MkdirAll(remoteHome, 0o700); err != nil {
		t.Fatalf("mkdir remoteHome: %v", err)
	}
	fakeBinDir := t.TempDir()
	fakeSSH := writeFakeExecutable(t, fakeBinDir, "fake-ssh",
		"#!/bin/sh\n"+
			"set -eu\n"+
			"# Shift until after '-- <target>'\n"+
			"while [ \"$#\" -gt 0 ]; do\n"+
			"  if [ \"$1\" = \"--\" ]; then shift; shift; break; fi\n"+
			"  shift\n"+
			"done\n"+
			"export HOME=\""+remoteHome+"\"\n"+
			"unset TERMINFO\n"+
			"exec /bin/sh -c \"$1\"\n",
	)

	installRes, err := InstallHosts(context.Background(), []string{"ubuntu@prod", "10.0.0.5"}, HostInstallOptions{
		Port:         2222,
		IdentityFile: filepath.Join(env.home, "id_test"),
		Tools:        ToolNames{SSH: fakeSSH},
	})
	if err != nil {
		t.Fatalf("InstallHosts: %v", err)
	}
	if len(installRes.Installed) != 2 {
		t.Fatalf("Installed count = %d, want 2", len(installRes.Installed))
	}
	if CompiledEntryPath(filepath.Join(remoteHome, ".terminfo"), TermName) == "" {
		t.Fatalf("expected remote ~/.terminfo to contain compiled %s", TermName)
	}

	// Verify real OpenSSH -G now exempts prod, ubuntu@prod, 10.0.0.5, AND alias-to-prod-ip,
	// while still protecting unknown hosts!
	for _, exempted := range []string{"prod", "ubuntu@prod", "10.0.0.5", "alias-to-prod-ip"} {
		if got := evalSSHSetEnv("xterm-ghostty", exempted); len(got) != 0 {
			t.Errorf("registered target %q should keep xterm-ghostty (no SetEnv), got %v", exempted, got)
		}
	}
	if got := evalSSHSetEnv("xterm-ghostty", "unregistered.example.com"); !slices.Equal(got, []string{"TERM=xterm-256color"}) {
		t.Errorf("unregistered host should still receive fallback SetEnv, got %v", got)
	}
}

func TestInstallHostsDoesNotRegisterOnRemoteFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake ssh helper runs on Unix")
	}
	setupIsolatedEnv(t)
	fakeBinDir := t.TempDir()
	fakeSSH := writeFakeExecutable(t, fakeBinDir, "fail-ssh",
		"#!/bin/sh\necho 'sh: tic: command not found' >&2\nexit 127\n",
	)

	_, err := InstallHosts(context.Background(), []string{"broken.example.com"}, HostInstallOptions{
		Tools: ToolNames{SSH: fakeSSH},
	})
	if err == nil || !strings.Contains(err.Error(), "tic: command not found") {
		t.Fatalf("expected remote tic failure error, got %v", err)
	}

	hosts, st, listErr := ListHosts("")
	if listErr != nil {
		t.Fatalf("ListHosts: %v", listErr)
	}
	if len(hosts) != 0 || st.Active {
		t.Errorf("failed remote install must not initialize guard or register host: hosts=%v st=%+v", hosts, st)
	}
}

func TestResolveTerminfoDirIgnoresGhosttyBundleEnv(t *testing.T) {
	env := setupIsolatedEnv(t)
	bundleDir := filepath.Join(t.TempDir(), "Ghostty.app", "Contents", "Resources", "terminfo")
	t.Setenv("TERMINFO", bundleDir)

	dir, err := ResolveTerminfoDir("")
	if err != nil {
		t.Fatalf("ResolveTerminfoDir: %v", err)
	}
	if dir != env.terminfoDir {
		t.Fatalf("ResolveTerminfoDir(\"\") = %q, want %q (must not target $TERMINFO %q)", dir, env.terminfoDir, bundleDir)
	}
	explicit, err := ResolveTerminfoDir(bundleDir)
	if err != nil || explicit != bundleDir {
		t.Fatalf("explicit ResolveTerminfoDir = (%q, %v), want %q", explicit, err, bundleDir)
	}
}

func TestSymlinkSSHConfigPreservedAndLeadingBlankLinesRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test runs on Unix")
	}
	env := setupIsolatedEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	dotfiles := filepath.Join(t.TempDir(), "dotfiles-ssh-config")
	original := "\n\nHost dotbox\n    HostName 10.1.2.3\n"
	if err := os.WriteFile(dotfiles, []byte(original), 0o600); err != nil {
		t.Fatalf("write dotfiles: %v", err)
	}
	if err := os.Symlink(dotfiles, env.sshConfig); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, err := EnsureGuard("", []string{"dotbox"}, true, false); err != nil {
		t.Fatalf("EnsureGuard on symlink: %v", err)
	}
	fi, err := os.Lstat(env.sshConfig)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink after EnsureGuard, fi=%v err=%v", env.sshConfig, fi, err)
	}
	targetAfterSetup, _ := os.ReadFile(dotfiles)
	if !strings.Contains(string(targetAfterSetup), GuardBlockBegin) {
		t.Fatalf("expected symlink target to receive managed block, got:\n%s", targetAfterSetup)
	}

	if _, err := RemoveGuard(""); err != nil {
		t.Fatalf("RemoveGuard on symlink: %v", err)
	}
	fi, err = os.Lstat(env.sshConfig)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink after RemoveGuard", env.sshConfig)
	}
	targetAfterRemove, _ := os.ReadFile(dotfiles)
	if string(targetAfterRemove) != original {
		t.Fatalf("leading blank lines not preserved byte-for-byte:\ngot:  %q\nwant: %q", string(targetAfterRemove), original)
	}
}

func TestGuardOwnershipCaseInsensitiveMalformedAndDisabledBlock(t *testing.T) {
	env := setupIsolatedEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	guardPath := GuardFilePath(env.sshConfig)

	// 1. Refuse to overwrite or remove an unmanaged mako_terminfo_config file.
	if err := os.WriteFile(guardPath, []byte("# user custom file\nHost foo\n"), 0o600); err != nil {
		t.Fatalf("write custom guard: %v", err)
	}
	if _, err := EnsureGuard("", nil, true, false); err == nil {
		t.Fatal("expected EnsureGuard to refuse overwriting unmanaged guard file")
	}
	if _, err := RemoveGuard(""); err == nil {
		t.Fatal("expected RemoveGuard to refuse deleting unmanaged guard file")
	}
	_ = os.Remove(guardPath)

	// 2. Case-insensitive deduplication and removal.
	if _, err := EnsureGuard("", []string{"Prod", "prod", "Staging"}, true, false); err != nil {
		t.Fatalf("EnsureGuard: %v", err)
	}
	hosts, _, err := ListHosts("")
	if err != nil {
		t.Fatalf("ListHosts: %v", err)
	}
	if !slices.Equal(hosts, []string{"prod", "staging"}) {
		t.Fatalf("case-insensitive hosts = %v, want [prod staging]", hosts)
	}
	removed, remaining, _, err := RemoveHosts("", []string{"PROD"})
	if err != nil {
		t.Fatalf("RemoveHosts(PROD): %v", err)
	}
	if !slices.Equal(removed, []string{"prod"}) || !slices.Equal(remaining, []string{"staging"}) {
		t.Fatalf("removed=%v remaining=%v, want [prod]/[staging]", removed, remaining)
	}

	// 3. Disabled Include block: RemoveHosts updates guard file without re-inserting block into ~/.ssh/config.
	userOnly := "Host kept\n    HostName 10.0.0.2\n"
	if err := os.WriteFile(env.sshConfig, []byte(userOnly), 0o600); err != nil {
		t.Fatalf("write userOnly: %v", err)
	}
	removed, remaining, _, err = RemoveHosts("", []string{"staging"})
	if err != nil {
		t.Fatalf("RemoveHosts with disabled block: %v", err)
	}
	if !slices.Equal(removed, []string{"staging"}) || len(remaining) != 0 {
		t.Fatalf("removed=%v remaining=%v, want [staging]/[]", removed, remaining)
	}
	cfgAfter, _ := os.ReadFile(env.sshConfig)
	if string(cfgAfter) != userOnly {
		t.Fatalf("RemoveHosts re-enabled disabled Include block:\n%s", cfgAfter)
	}

	// 4. Malformed block: RemoveHosts fails loudly and InspectGuard still surfaces existing hosts.
	if _, err := EnsureGuard("", []string{"alpha"}, true, false); err != nil {
		t.Fatalf("EnsureGuard: %v", err)
	}
	if err := os.WriteFile(env.sshConfig, []byte("# BEGIN MAKO TERMINFO\nHost oops\n"), 0o600); err != nil {
		t.Fatalf("write broken: %v", err)
	}
	st, err := InspectGuard("")
	if err != nil {
		t.Fatalf("InspectGuard(broken): %v", err)
	}
	if st.State != "incomplete" || !slices.Equal(st.Hosts, []string{"alpha"}) {
		t.Fatalf("InspectGuard(broken) = %+v, want incomplete with hosts [alpha]", st)
	}
	if _, _, _, err := RemoveHosts("", []string{"alpha"}); err == nil {
		t.Fatal("expected RemoveHosts to fail on malformed SSH config block")
	}
}

func TestSetEnvConflictWarningAndRemoteDashFPolicy(t *testing.T) {
	env := setupIsolatedEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	cfg := "Host *\n    SetEnv EDITOR=vi\n\nHost ok\n    SetEnv TERM=vt100\n"
	if err := os.WriteFile(env.sshConfig, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write cfg: %v", err)
	}
	res, err := EnsureGuard("", nil, true, false)
	if err != nil {
		t.Fatalf("EnsureGuard: %v", err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "EDITOR=vi") {
		t.Fatalf("expected 1 SetEnv conflict warning for EDITOR=vi, got %v", res.Warnings)
	}

	// Remote SSH args: omit -F when SSHConfigPath is default; include BatchMode=yes.
	defaultArgs := buildRemoteSSHArgs("prod", "", 0, "", 15)
	if slices.Contains(defaultArgs, "-F") {
		t.Errorf("default remote SSH args must not pass -F: %v", defaultArgs)
	}
	if !slices.Contains(defaultArgs, "BatchMode=yes") {
		t.Errorf("remote SSH args must include BatchMode=yes: %v", defaultArgs)
	}
}

func FuzzNormalizeHostPatternAndManagedBlock(f *testing.F) {
	f.Add("prod", "Host a\n    HostName 1.2.3.4\n")
	f.Add("root@[::1]", "\n\nHost b\n")
	f.Add("ssh://alice@box:22/bad", "# BEGIN MAKO TERMINFO\n")
	f.Add("-oProxyCommand=evil", "Host c\r\n    User u\r\n")
	f.Fuzz(func(t *testing.T, rawHost, cfg string) {
		if p, err := NormalizeHostPattern(rawHost); err == nil {
			if p == "" || p != strings.ToLower(p) {
				t.Fatalf("invalid normalized pattern %q from %q", p, rawHost)
			}
			if _, rerr := RenderGuardFile([]string{p}); rerr != nil {
				t.Fatalf("RenderGuardFile(%q) failed: %v", p, rerr)
			}
		}
		if _, err := locateManagedBlock(cfg); err == nil {
			updated, uerr := upsertManagedBlock(cfg, "~/.ssh/mako_terminfo_config")
			if uerr != nil {
				t.Fatalf("upsertManagedBlock failed on valid cfg: %v", uerr)
			}
			if _, serr := locateManagedBlock(updated); serr != nil {
				t.Fatalf("locateManagedBlock failed after upsert: %v", serr)
			}
		}
	})
}

func writeFakeExecutable(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}
