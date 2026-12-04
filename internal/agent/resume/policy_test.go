package resume

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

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
			"/usr/local/bin/claude",
			"--resume", "conv-42",
			"--dangerously-skip-permissions",
			"--permission-mode", "bypassPermissions",
			"--permission-mode=bypassPermissions",
			"--", "--eval",
		},
		CWD:    "/work/repo",
		Source: SourceOSC7577,
	}
	dec := Evaluate(cfg, hint, "")
	if !dec.Allowed {
		t.Fatalf("expected allowed with dropped flags, got %+v", dec)
	}
	wantArgv := []string{"/usr/local/bin/claude", "--resume", "conv-42", "--", "--eval"}
	if !slices.Equal(dec.Argv, wantArgv) {
		t.Fatalf("argv = %q, want %q", dec.Argv, wantArgv)
	}
	if len(dec.DroppedFlags) != 4 {
		t.Fatalf("dropped = %q, want 4 tokens", dec.DroppedFlags)
	}

	// Refused flag blocks resume entirely.
	refusedHint := &Hint{
		Argv:   []string{"claude", "--resume", "conv-42", "--eval", "rm -rf /"},
		CWD:    "/work/repo",
		Source: SourceOSC7577,
	}
	if dec := Evaluate(cfg, refusedHint, ""); dec.Allowed {
		t.Fatalf("expected refused flag to deny resume, got %+v", dec)
	}
}

func TestEvaluateStrictAllowlistAndShortFlagValues(t *testing.T) {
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
	dec := Evaluate(cfg, hint, "/tmp")
	if !dec.Allowed {
		t.Fatalf("expected allowed, got %+v", dec)
	}
	want := []string{"ssh", "-p", "2222", "prod"}
	if !slices.Equal(dec.Argv, want) {
		t.Fatalf("argv = %q, want %q", dec.Argv, want)
	}

	// Unknown flag refused under DefaultFlagPolicy=refuse.
	unknown := &Hint{
		Argv:   []string{"ssh", "-L", "8080:localhost:80", "prod"},
		Source: SourceForeground,
	}
	if dec := Evaluate(cfg, unknown, "/tmp"); dec.Allowed {
		t.Fatalf("expected unknown flag to be refused under allowlist, got %+v", dec)
	}
}

func TestEvaluateForegroundRequiresOptIn(t *testing.T) {
	cfg := config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{Program: "htop", DetectForeground: false},
			{Program: "ssh", DetectForeground: true},
		},
	}

	// htop without DetectForeground: OSC 7577 allowed, foreground refused.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"htop"}, Source: SourceOSC7577}, "/tmp"); !dec.Allowed {
		t.Fatalf("expected OSC 7577 htop allowed, got %+v", dec)
	}
	if dec := Evaluate(cfg, &Hint{Argv: []string{"htop"}, Source: SourceForeground}, "/tmp"); dec.Allowed {
		t.Fatalf("expected foreground htop refused without opt-in, got %+v", dec)
	}

	// ssh with DetectForeground: true -> foreground allowed.
	if dec := Evaluate(cfg, &Hint{Argv: []string{"ssh", "devbox"}, Source: SourceForeground}, "/tmp"); !dec.Allowed {
		t.Fatalf("expected foreground ssh allowed with opt-in, got %+v", dec)
	}
}
