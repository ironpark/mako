package resume

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

// installFakeBins creates executable stub scripts in a temp dir and prepends it
// to PATH so exec.LookPath resolves them deterministically in tests.
func installFakeBins(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func mustResolve(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return r
}

func TestEvaluateFailClosedDefaults(t *testing.T) {
	hint := &Hint{Argv: []string{"nvim", "-S", "session.vim"}, CWD: "/work/repo", Source: SourceOSC7577}

	// Disabled by default -> refused.
	if dec := Evaluate(config.Restore{}, hint, "/work/repo"); dec.Allowed {
		t.Fatalf("expected disabled restore to refuse, got %+v", dec)
	}

	// Enabled with no rules -> refused.
	if dec := Evaluate(config.Restore{Enabled: true}, hint, "/work/repo"); dec.Allowed {
		t.Fatalf("expected empty rules to refuse, got %+v", dec)
	}

	// Enabled with unrelated rule -> refused.
	cfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: "htop"}},
	}
	if dec := Evaluate(cfg, hint, "/work/repo"); dec.Allowed {
		t.Fatalf("expected non-matching rule to refuse, got %+v", dec)
	}
}

func TestEvaluateDirectoryScoping(t *testing.T) {
	installFakeBins(t, "nvim")
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	repoDir := filepath.Join(workDir, "repo")
	subDir := filepath.Join(repoDir, "pkg", "api")
	siblingDir := filepath.Join(root, "work2")
	for _, d := range []string{subDir, siblingDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfgPrefix := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{Program: "nvim", Directories: []string{workDir}},
		},
	}

	// Subdirectory inside prefix is allowed.
	if dec := Evaluate(cfgPrefix, &Hint{Argv: []string{"nvim"}, CWD: subDir}, ""); !dec.Allowed {
		t.Fatalf("expected subdir to match prefix: %+v", dec)
	}
	// Sibling with shared string prefix (/work2 vs /work) must NOT match.
	if dec := Evaluate(cfgPrefix, &Hint{Argv: []string{"nvim"}, CWD: siblingDir}, ""); dec.Allowed {
		t.Fatalf("sibling directory unexpectedly matched prefix: %+v", dec)
	}

	// Recursive glob (**).
	cfgGlob := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{Program: "nvim", Directories: []string{filepath.Join(workDir, "**")}},
		},
	}
	if dec := Evaluate(cfgGlob, &Hint{Argv: []string{"nvim"}, CWD: subDir}, ""); !dec.Allowed {
		t.Fatalf("expected ** glob to match nested subdir: %+v", dec)
	}
	if dec := Evaluate(cfgGlob, &Hint{Argv: []string{"nvim"}, CWD: siblingDir}, ""); dec.Allowed {
		t.Fatalf("expected ** glob to reject sibling: %+v", dec)
	}
}

func TestEvaluateFlagPoliciesKeepDropRefuse(t *testing.T) {
	binDir := installFakeBins(t, "claude")
	trustedClaude := mustResolve(t, filepath.Join(binDir, "claude"))
	repoDir := t.TempDir()

	cfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program: "claude",
				Flags: map[string]config.RestoreFlagAction{
					"--resume":                       config.RestoreFlagKeep,
					"--dangerously-skip-permissions": config.RestoreFlagDrop,
					"--permission-mode":              config.RestoreFlagDrop,
					"--eval":                         config.RestoreFlagRefuse,
				},
				FlagValues: map[string]bool{
					"--resume":          true,
					"--permission-mode": true,
				},
			},
		},
	}

	// Dangerous flags dropped (both standalone, --flag=value, and --flag value).
	hint := &Hint{
		Argv: []string{
			filepath.Join(binDir, "claude"),
			"--resume", "conv-42",
			"--dangerously-skip-permissions",
			"--permission-mode", "bypassPermissions",
			"--permission-mode=bypassPermissions",
			"--", "--eval",
		},
		CWD:    repoDir,
		Source: SourceOSC7577,
	}
	dec := Evaluate(cfg, hint, "")
	if !dec.Allowed {
		t.Fatalf("expected allowed with dropped flags, got %+v", dec)
	}
	wantArgv := []string{trustedClaude, "--resume", "conv-42", "--", "--eval"}
	if !slices.Equal(dec.Argv, wantArgv) {
		t.Fatalf("argv = %q, want %q", dec.Argv, wantArgv)
	}
	if len(dec.DroppedFlags) != 4 {
		t.Fatalf("dropped = %q, want 4 tokens", dec.DroppedFlags)
	}

	// Refused flag blocks resume entirely.
	refusedHint := &Hint{
		Argv:   []string{"claude", "--resume", "conv-42", "--eval", "rm -rf /"},
		CWD:    repoDir,
		Source: SourceOSC7577,
	}
	if dec := Evaluate(cfg, refusedHint, ""); dec.Allowed {
		t.Fatalf("expected refused flag to deny resume, got %+v", dec)
	}
}

func TestEvaluateStrictAllowlistAndShortFlagValues(t *testing.T) {
	binDir := installFakeBins(t, "ssh")
	trustedSSH := mustResolve(t, filepath.Join(binDir, "ssh"))
	dir := t.TempDir()

	cfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program:           "ssh",
				DetectForeground:  true,
				DefaultFlagPolicy: config.RestoreFlagRefuse,
				Flags: map[string]config.RestoreFlagAction{
					"-p": config.RestoreFlagKeep,
					"-A": config.RestoreFlagDrop,
					"-o": config.RestoreFlagDrop,
				},
				FlagValues: map[string]bool{
					"-p": true,
					"-o": true,
				},
			},
		},
	}

	// Allowed flags kept, -A and -o (both attached and separate) dropped.
	hint := &Hint{
		Argv:   []string{"ssh", "-A", "-p", "2222", "-o", "ForwardAgent=yes", "-oStrictHostKeyChecking=no", "prod"},
		Source: SourceForeground,
	}
	dec := Evaluate(cfg, hint, dir)
	if !dec.Allowed {
		t.Fatalf("expected allowed, got %+v", dec)
	}
	want := []string{trustedSSH, "-p", "2222", "prod"}
	if !slices.Equal(dec.Argv, want) {
		t.Fatalf("argv = %q, want %q", dec.Argv, want)
	}

	// Unknown flag refused under DefaultFlagPolicy=refuse.
	unknown := &Hint{
		Argv:   []string{"ssh", "-L", "8080:localhost:80", "prod"},
		Source: SourceForeground,
	}
	if dec := Evaluate(cfg, unknown, dir); dec.Allowed {
		t.Fatalf("expected unknown flag to be refused under allowlist, got %+v", dec)
	}
}

func TestEvaluateForegroundRequiresOptIn(t *testing.T) {
	installFakeBins(t, "htop", "ssh")
	dir := t.TempDir()

	cfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{Program: "htop", DetectForeground: false},
			{Program: "ssh", DetectForeground: true},
		},
	}

	// htop without DetectForeground: OSC 7577 allowed, foreground refused.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"htop"}, Source: SourceOSC7577}, dir); !dec.Allowed {
		t.Fatalf("expected OSC 7577 htop allowed, got %+v", dec)
	}
	if dec := Evaluate(cfg, &Hint{Argv: []string{"htop"}, Source: SourceForeground}, dir); dec.Allowed {
		t.Fatalf("expected foreground htop refused without opt-in, got %+v", dec)
	}

	// ssh with DetectForeground: true -> foreground allowed.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"ssh", "devbox"}, Source: SourceForeground}, dir); !dec.Allowed {
		t.Fatalf("expected foreground ssh allowed with opt-in, got %+v", dec)
	}
}

func TestEvaluateBareProgramRejectsUntrustedPaths(t *testing.T) {
	trustedDir := installFakeBins(t, "nvim")
	trustedNvim := mustResolve(t, filepath.Join(trustedDir, "nvim"))

	evilDir := t.TempDir()
	evilNvim := filepath.Join(evilDir, "nvim")
	if err := os.WriteFile(evilNvim, []byte("#!/bin/sh\necho pwned\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	linkToTrusted := filepath.Join(t.TempDir(), "nvim")
	if err := os.Symlink(filepath.Join(trustedDir, "nvim"), linkToTrusted); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	cfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: "nvim"}},
	}

	// Bare name allowed and normalized to trusted resolved path.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"nvim"}, CWD: workDir}, ""); !dec.Allowed || dec.Argv[0] != trustedNvim {
		t.Fatalf("expected bare nvim normalized to %q, got %+v", trustedNvim, dec)
	}
	// Symlink to the exact trusted binary is allowed and normalized.
	if dec := Evaluate(cfg, &Hint{Argv: []string{linkToTrusted}, CWD: workDir}, ""); !dec.Allowed || dec.Argv[0] != trustedNvim {
		t.Fatalf("expected symlink to trusted nvim allowed, got %+v", dec)
	}
	// Untrusted absolute binary with matching basename MUST be rejected.
	if dec := Evaluate(cfg, &Hint{Argv: []string{evilNvim}, CWD: workDir}, ""); dec.Allowed {
		t.Fatalf("untrusted %q unexpectedly allowed: %+v", evilNvim, dec)
	}
	// Relative paths MUST be rejected unconditionally.
	for _, rel := range []string{"./nvim", "../nvim", "sub/nvim"} {
		if dec := Evaluate(cfg, &Hint{Argv: []string{rel}, CWD: workDir}, ""); dec.Allowed {
			t.Fatalf("relative path %q unexpectedly allowed: %+v", rel, dec)
		}
	}

	// Path-based rule must NOT expand ~ on untrusted exe and must resolve symlinks fail-closed.
	pathCfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: filepath.Join(trustedDir, "nvim")}},
	}
	if dec := Evaluate(pathCfg, &Hint{Argv: []string{"~/nvim"}, CWD: workDir}, ""); dec.Allowed {
		t.Fatalf("tilde path unexpectedly allowed on path-based rule: %+v", dec)
	}
	if dec := Evaluate(pathCfg, &Hint{Argv: []string{evilNvim}, CWD: workDir}, ""); dec.Allowed {
		t.Fatalf("evil path unexpectedly allowed on path-based rule: %+v", dec)
	}
	if dec := Evaluate(pathCfg, &Hint{Argv: []string{linkToTrusted}, CWD: workDir}, ""); !dec.Allowed || dec.Argv[0] != trustedNvim {
		t.Fatalf("symlink to trusted path rule failed: %+v", dec)
	}
}

func TestEvaluateNonExistentAndSymlinkCWD(t *testing.T) {
	installFakeBins(t, "nvim")
	root := t.TempDir()
	trustedDir := filepath.Join(root, "trusted")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{trustedDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	escapeLink := filepath.Join(trustedDir, "escape")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(trustedDir, "file.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: "nvim", Directories: []string{trustedDir}}},
	}

	// Non-existent hint.CWD must fail closed, never falling back to fallbackCWD.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"nvim"}, CWD: filepath.Join(trustedDir, "does-not-exist")}, trustedDir); dec.Allowed {
		t.Fatalf("non-existent hint.CWD unexpectedly allowed: %+v", dec)
	}
	// Regular file as hint.CWD must fail closed.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"nvim"}, CWD: regularFile}, trustedDir); dec.Allowed {
		t.Fatalf("file path hint.CWD unexpectedly allowed: %+v", dec)
	}
	// Symlink inside trustedDir pointing outside must be rejected.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"nvim"}, CWD: escapeLink}, trustedDir); dec.Allowed {
		t.Fatalf("symlink escape CWD unexpectedly allowed: %+v", dec)
	}
	// OSC 7577 hint claiming trustedDir from an untrusted fallbackCWD must be rejected.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"nvim"}, CWD: trustedDir, Source: SourceOSC7577}, outsideDir); dec.Allowed {
		t.Fatalf("OSC 7577 hint from untrusted fallbackCWD unexpectedly allowed: %+v", dec)
	}
}

func TestEvaluateCombinedShortFlagsAndTwoTokenFlagValues(t *testing.T) {
	binDir := installFakeBins(t, "ssh", "claude")
	trustedSSH := mustResolve(t, filepath.Join(binDir, "ssh"))
	trustedClaude := mustResolve(t, filepath.Join(binDir, "claude"))
	dir := t.TempDir()

	sshCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program:           "ssh",
				DetectForeground:  true,
				DefaultFlagPolicy: config.RestoreFlagRefuse,
				Flags: map[string]config.RestoreFlagAction{
					"-t":                  config.RestoreFlagKeep,
					"-A":                  config.RestoreFlagDrop,
					"-o":                  config.RestoreFlagKeep,
					"-o=ForwardAgent=yes": config.RestoreFlagDrop,
					"-o=ProxyCommand=bad": config.RestoreFlagRefuse,
				},
				FlagValues: map[string]bool{
					"-o": true,
				},
			},
		},
	}

	// -tA -> -t kept, -A dropped.
	dec := Evaluate(sshCfg, &Hint{Argv: []string{"ssh", "-tA", "prod"}, Source: SourceForeground}, dir)
	if !dec.Allowed || !slices.Equal(dec.Argv, []string{trustedSSH, "-t", "prod"}) {
		t.Fatalf("expected -tA filtered to -t, got %+v", dec)
	}
	// -toForwardAgent=yes -> -t kept, -oForwardAgent=yes dropped.
	dec = Evaluate(sshCfg, &Hint{Argv: []string{"ssh", "-toForwardAgent=yes", "prod"}, Source: SourceForeground}, dir)
	if !dec.Allowed || !slices.Equal(dec.Argv, []string{trustedSSH, "-t", "prod"}) {
		t.Fatalf("expected -toForwardAgent=yes filtered to -t, got %+v", dec)
	}
	// -toProxyCommand=bad -> refused.
	if dec := Evaluate(sshCfg, &Hint{Argv: []string{"ssh", "-toProxyCommand=bad", "prod"}, Source: SourceForeground}, dir); dec.Allowed {
		t.Fatalf("expected -toProxyCommand=bad refused, got %+v", dec)
	}
	// Unknown flag in cluster (-tX under default refuse) -> refused.
	if dec := Evaluate(sshCfg, &Hint{Argv: []string{"ssh", "-tX", "prod"}, Source: SourceForeground}, dir); dec.Allowed {
		t.Fatalf("expected -tX refused, got %+v", dec)
	}
	// Safe attached value in cluster (-toServerAliveInterval=30) -> kept.
	dec = Evaluate(sshCfg, &Hint{Argv: []string{"ssh", "-toServerAliveInterval=30", "prod"}, Source: SourceForeground}, dir)
	if !dec.Allowed || !slices.Equal(dec.Argv, []string{trustedSSH, "-toServerAliveInterval=30", "prod"}) {
		t.Fatalf("expected safe -toServerAliveInterval=30 kept, got %+v", dec)
	}

	// Exact --flag=value rule must match two-token "--flag value" form as well.
	claudeDropCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program: "claude",
				Flags: map[string]config.RestoreFlagAction{
					"--permission-mode=bypassPermissions": config.RestoreFlagDrop,
				},
				FlagValues: map[string]bool{
					"--permission-mode": true,
				},
			},
		},
	}
	dec = Evaluate(claudeDropCfg, &Hint{Argv: []string{"claude", "--permission-mode", "bypassPermissions", "--resume", "c1"}, CWD: dir}, "")
	if !dec.Allowed || !slices.Equal(dec.Argv, []string{trustedClaude, "--resume", "c1"}) {
		t.Fatalf("expected two-token --permission-mode bypassPermissions dropped, got %+v", dec)
	}

	claudeRefuseCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program: "claude",
				Flags: map[string]config.RestoreFlagAction{
					"--permission-mode=bypassPermissions": config.RestoreFlagRefuse,
				},
				FlagValues: map[string]bool{
					"--permission-mode": true,
				},
			},
		},
	}
	if dec := Evaluate(claudeRefuseCfg, &Hint{Argv: []string{"claude", "--permission-mode", "bypassPermissions"}, CWD: dir}, ""); dec.Allowed {
		t.Fatalf("expected two-token --permission-mode bypassPermissions refused, got %+v", dec)
	}
	if dec := Evaluate(claudeRefuseCfg, &Hint{Argv: []string{"claude", "--permission-mode", "default"}, CWD: dir}, ""); !dec.Allowed {
		t.Fatalf("expected safe --permission-mode default allowed, got %+v", dec)
	}
}

func TestEvaluateSecurityHardening(t *testing.T) {
	binDir := installFakeBins(t, "ssh", "mytool", "vim")
	trustedSSH := mustResolve(t, filepath.Join(binDir, "ssh"))
	dir := t.TempDir()
	outsideDir := t.TempDir()

	// 1. Short cluster ending in dropped value-taking flag must NOT leak next token into Argv.
	sshClusterCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program:           "ssh",
				DefaultFlagPolicy: config.RestoreFlagRefuse,
				Flags: map[string]config.RestoreFlagAction{
					"-t": config.RestoreFlagKeep,
					"-o": config.RestoreFlagDrop,
					"-A": config.RestoreFlagRefuse,
				},
				FlagValues: map[string]bool{"-o": true},
			},
		},
	}
	dec := Evaluate(sshClusterCfg, &Hint{Argv: []string{"ssh", "-to", "-A", "prod"}, CWD: dir}, dir)
	if !dec.Allowed || !slices.Equal(dec.Argv, []string{trustedSSH, "-t", "prod"}) {
		t.Fatalf("short cluster dropped value leaked into Argv: %+v", dec)
	}

	// 2. Single-dash multi-char =value flag must NOT bypass refuse via short cluster splitting.
	singleDashCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program: "mytool",
				Flags:   map[string]config.RestoreFlagAction{"-mode": config.RestoreFlagRefuse},
			},
		},
	}
	if dec := Evaluate(singleDashCfg, &Hint{Argv: []string{"mytool", "-mode=dangerous"}, CWD: dir}, dir); dec.Allowed {
		t.Fatalf("-mode=dangerous bypassed refuse rule: %+v", dec)
	}

	// 3. Abbreviated long option (--yes-al for --yes-always) must NOT bypass refuse.
	abbrCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program: "mytool",
				Flags:   map[string]config.RestoreFlagAction{"--yes-always": config.RestoreFlagRefuse},
			},
		},
	}
	if dec := Evaluate(abbrCfg, &Hint{Argv: []string{"mytool", "--yes-al"}, CWD: dir}, dir); dec.Allowed {
		t.Fatalf("--yes-al bypassed --yes-always refuse rule: %+v", dec)
	}

	// 4. +cmd tokens (vim +!cmd) are treated as flags and refused under DefaultFlagPolicy=refuse.
	vimCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program:           "vim",
				DefaultFlagPolicy: config.RestoreFlagRefuse,
				Flags:             map[string]config.RestoreFlagAction{"-u": config.RestoreFlagKeep},
				FlagValues:        map[string]bool{"-u": true},
			},
		},
	}
	if dec := Evaluate(vimCfg, &Hint{Argv: []string{"vim", "+!touch /tmp/pwn", "-u", "NONE"}, CWD: dir}, dir); dec.Allowed {
		t.Fatalf("vim +!cmd bypassed refuse rule: %+v", dec)
	}

	// 5. MaxPositionals restricts remote command arguments (e.g. ssh host-only).
	one := 1
	sshPosCfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{Program: "ssh", MaxPositionals: &one},
		},
	}
	if dec := Evaluate(sshPosCfg, &Hint{Argv: []string{"ssh", "prod"}, CWD: dir}, dir); !dec.Allowed {
		t.Fatalf("expected 1 positional allowed: %+v", dec)
	}
	if dec := Evaluate(sshPosCfg, &Hint{Argv: []string{"ssh", "prod", "rm -rf /"}, CWD: dir}, dir); dec.Allowed {
		t.Fatalf("expected 2nd positional refused by max_positionals=1: %+v", dec)
	}

	// 6. Empty Directories scopes OSC 7577 cwd inside project/fallbackCWD.
	emptyDirCfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: "mytool"}},
	}
	if dec := Evaluate(emptyDirCfg, &Hint{Argv: []string{"mytool"}, CWD: outsideDir, Source: SourceOSC7577}, dir); dec.Allowed {
		t.Fatalf("OSC 7577 cwd outside project was unexpectedly allowed: %+v", dec)
	}

	// 7. Relative directory globs are rejected.
	relGlobCfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: "mytool", Directories: []string{"work/**"}}},
	}
	if dec := Evaluate(relGlobCfg, &Hint{Argv: []string{"mytool"}, CWD: dir}, dir); dec.Allowed {
		t.Fatalf("relative directory glob unexpectedly allowed: %+v", dec)
	}

	// 8. Symlinked native agent preserves basename (e.g. claude -> versions/2.1.50).
	versionsDir := filepath.Join(t.TempDir(), "versions")
	if err := os.MkdirAll(versionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	versionBin := filepath.Join(versionsDir, "2.1.50")
	if err := os.WriteFile(versionBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	symBinDir := t.TempDir()
	claudeLink := filepath.Join(symBinDir, "claude")
	if err := os.Symlink(versionBin, claudeLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", symBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	symCfg := config.Restore{
		Enabled: true,
		Rules:   []config.RestoreRule{{Program: "claude"}},
	}
	dec = Evaluate(symCfg, &Hint{Argv: []string{"claude"}, CWD: dir}, dir)
	if !dec.Allowed || filepath.Base(dec.Argv[0]) != "claude" {
		t.Fatalf("symlinked claude lost basename: %+v", dec)
	}

	// 9. Executable paths containing spaces are accepted by OSC 7577 parser.
	if argv, _, _, ok := ParsePayload(`{"argv":["/Applications/My Tool.app/Contents/MacOS/tool","--flag"]}`); !ok || argv[0] != "/Applications/My Tool.app/Contents/MacOS/tool" {
		t.Fatalf("expected path with spaces accepted, got argv=%q ok=%v", argv, ok)
	}
}
