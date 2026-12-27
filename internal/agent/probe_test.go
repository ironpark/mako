package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/codex"
	"github.com/ironpark/mako/internal/agent/pi"
)

func TestProbeStatusMarshalText(t *testing.T) {
	t.Parallel()

	cases := []struct {
		status agent.ProbeStatus
		want   string
	}{
		{agent.SupportedUnknown, "unknown"},
		{agent.SupportedTrue, "true"},
		{agent.SupportedFalse, "false"},
		{agent.ProbeStatus(99), "unknown"},
	}
	for _, tc := range cases {
		b, err := tc.status.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%v) error: %v", tc.status, err)
		}
		if string(b) != tc.want {
			t.Errorf("MarshalText(%v) = %q, want %q", tc.status, string(b), tc.want)
		}
	}

	raw, err := json.Marshal(agent.ProbeResult{ID: "p", Status: agent.SupportedTrue})
	if err != nil {
		t.Fatalf("json.Marshal(ProbeResult): %v", err)
	}
	if !strings.Contains(string(raw), `"status":"true"`) {
		t.Fatalf("json.Marshal(ProbeResult) = %s, want status:\"true\"", raw)
	}
}

func TestParseSemVerAndCompare(t *testing.T) {
	t.Parallel()

	valid := []struct {
		raw     string
		want    agent.SemVer
		wantStr string
	}{
		{"1.5.25", agent.SemVer{Major: 1, Minor: 5, Patch: 25}, "1.5.25"},
		{"  v1.5.25\n", agent.SemVer{Major: 1, Minor: 5, Patch: 25}, "1.5.25"},
		{"agy 1.5.25 (commit abc1234)", agent.SemVer{Major: 1, Minor: 5, Patch: 25}, "1.5.25"},
		{"agy version V1.5.26-beta.2+dirty", agent.SemVer{Major: 1, Minor: 5, Patch: 26, Prerelease: "beta.2"}, "1.5.26-beta.2"},
		{"2.1.285 (Claude Code)", agent.SemVer{Major: 2, Minor: 1, Patch: 285}, "2.1.285"},
		{"codex-cli 0.114.0", agent.SemVer{Major: 0, Minor: 114, Patch: 0}, "0.114.0"},
		{"(1.5.25)", agent.SemVer{Major: 1, Minor: 5, Patch: 25}, "1.5.25"},
		{"1.5.25-0alpha", agent.SemVer{Major: 1, Minor: 5, Patch: 25, Prerelease: "0alpha"}, "1.5.25-0alpha"},
		{"1.5.25+001", agent.SemVer{Major: 1, Minor: 5, Patch: 25}, "1.5.25"},
		{"node v22.3.0 / agy 1.2.0", agent.SemVer{Major: 1, Minor: 2, Patch: 0}, "1.2.0"},
		{"built 2026.12.07 agy 1.2.0", agent.SemVer{Major: 1, Minor: 2, Patch: 0}, "1.2.0"},
		{"built 2026.12.7 agy 1.2.0", agent.SemVer{Major: 1, Minor: 2, Patch: 0}, "1.2.0"},
	}
	for _, tc := range valid {
		got, ok := agent.ParseSemVer(tc.raw)
		if !ok {
			t.Errorf("ParseSemVer(%q) = false, want %v", tc.raw, tc.want)
			continue
		}
		if got != tc.want || got.String() != tc.wantStr {
			t.Errorf("ParseSemVer(%q) = %+v (%q), want %+v (%q)", tc.raw, got, got.String(), tc.want, tc.wantStr)
		}
	}

	programCases := []struct {
		raw     string
		program string
		want    agent.SemVer
	}{
		{"node v22.3.0 / agy 1.2.0", "agy", agent.SemVer{Major: 1, Minor: 2, Patch: 0}},
		{"agy 1.2.0 / node v22.3.0", "/opt/homebrew/bin/agy", agent.SemVer{Major: 1, Minor: 2, Patch: 0}},
		{"agy version 1.5.25 (node v22.3.0)", "agy", agent.SemVer{Major: 1, Minor: 5, Patch: 25}},
		{"agy/1.5.25 node/22.3.0", "agy", agent.SemVer{Major: 1, Minor: 5, Patch: 25}},
		{"2.1.285 (Claude Code) node v22.3.0", "claude", agent.SemVer{Major: 2, Minor: 1, Patch: 285}},
		{"built 2026.12.07 agy 1.2.0", "agy", agent.SemVer{Major: 1, Minor: 2, Patch: 0}},
	}
	for _, tc := range programCases {
		got, ok := agent.ParseSemVerForProgram(tc.raw, tc.program)
		if !ok || got != tc.want {
			t.Errorf("ParseSemVerForProgram(%q, %q) = (%+v, %v), want (%+v, true)", tc.raw, tc.program, got, ok, tc.want)
		}
	}

	unparseable := []string{
		"",
		"   ",
		"dev",
		"custom-build",
		"agy dev (abc1234)",
		"nightly-20261207",
		"1.5",
		"1.5.25-",
		"1.5.25+",
		"v1.5.25+bad!meta",
		"01.05.025",
		"1.05.25",
		"1.5.025",
		"1.5.25-01",
		"2026.12.07",
		"2026.12.7",
		"1900.0.1",
	}
	for _, raw := range unparseable {
		if v, ok := agent.ParseSemVer(raw); ok {
			t.Errorf("ParseSemVer(%q) = %+v (true), want false", raw, v)
		}
	}

	// SemVer 2.0.0 precedence ordering.
	ordered := []string{
		"0.9.9",
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
		"1.5.24",
		"1.5.25-rc.1",
		"1.5.25",
		"1.5.26-alpha.1",
		"1.5.26",
		"1.6.0",
		"2.0.0",
	}
	for i := range len(ordered) - 1 {
		a, okA := agent.ParseSemVer(ordered[i])
		b, okB := agent.ParseSemVer(ordered[i+1])
		if !okA || !okB {
			t.Fatalf("failed to parse ordered pair %q / %q", ordered[i], ordered[i+1])
		}
		if got := a.Compare(b); got >= 0 {
			t.Errorf("%s.Compare(%s) = %d, want < 0", a, b, got)
		}
		if got := b.Compare(a); got <= 0 {
			t.Errorf("%s.Compare(%s) = %d, want > 0", b, a, got)
		}
		if got := a.Compare(a); got != 0 {
			t.Errorf("%s.Compare(%s) = %d, want 0", a, a, got)
		}
	}

	// Build metadata must be ignored in precedence.
	v1, _ := agent.ParseSemVer("1.5.25+build.1")
	v2, _ := agent.ParseSemVer("1.5.25+build.999")
	if v1.Compare(v2) != 0 {
		t.Errorf("build metadata affected comparison: %v vs %v", v1, v2)
	}
}

func FuzzParseSemVer(f *testing.F) {
	f.Add("1.5.25", "agy")
	f.Add("node v22.3.0 / agy 1.2.0", "agy")
	f.Add("built 2026.12.07 agy 1.2.0", "agy")
	f.Add("01.05.025", "")
	f.Add("1.5.25-beta.1+build.001", "codex")
	f.Fuzz(func(t *testing.T, raw, program string) {
		v, ok := agent.ParseSemVerForProgram(raw, program)
		if !ok {
			return
		}
		if v.Major < 0 || v.Minor < 0 || v.Patch < 0 {
			t.Fatalf("negative version component: %+v from %q", v, raw)
		}
		if v.Major >= 1900 {
			t.Fatalf("calendar-like Major >= 1900 accepted: %+v from %q", v, raw)
		}
		roundTrip, ok2 := agent.ParseSemVer(v.String())
		if !ok2 || roundTrip != v {
			t.Fatalf("round-trip mismatch for %q -> %+v -> %q -> (%+v, %v)", raw, v, v.String(), roundTrip, ok2)
		}
	})
}

func TestContainsTokenAndFlagBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		haystack string
		needle   string
		ci       bool
		want     bool
	}{
		{"  --settings <file>", "--settings", false, true},
		{"  --settings=<file>", "--settings", false, true},
		{"  --settings-file <file>", "--settings", false, false},
		{"  --no-settings", "--settings", false, false},
		{"  --settings-file <file>\n  --settings <json>", "--settings", false, true},
		{"  --model <m>  Use rpc backend", "--mode", false, false},
		{"  --mode <mode>  (interactive, rpc, rpc-ui)", "--mode", false, true},
		{"  --mode <mode>  (interactive, rpc, rpc-ui)", "rpc", true, true},
		{"  --mode <mode>  (interactive, grpc, rpc-ui)", "rpc", true, false},
		{"Usage: codex app-server --listen-addr <addr>", "--listen", false, false},
		{"Usage: codex app-server --listen <url>", "--listen", false, true},
	}
	for _, tc := range cases {
		if got := agent.ContainsToken(tc.haystack, tc.needle, tc.ci); got != tc.want {
			t.Errorf("ContainsToken(%q, %q, %v) = %v, want %v", tc.haystack, tc.needle, tc.ci, got, tc.want)
		}
	}

	// ProbeFlag must enforce flag boundary matching.
	cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		return agent.ProbeOutput{Stdout: "  --settings-file <path>\n  --model <name>\n"}
	}))
	if res := cache.ProbeFlag(t.Context(), agent.ProbeRequest{Program: "fake"}, "--settings"); res.Status != agent.SupportedFalse {
		t.Fatalf("ProbeFlag(--settings against --settings-file) = %+v, want SupportedFalse", res)
	}
	if res := cache.ProbeFlag(t.Context(), agent.ProbeRequest{Program: "fake"}, "--mode"); res.Status != agent.SupportedFalse {
		t.Fatalf("ProbeFlag(--mode against --model) = %+v, want SupportedFalse", res)
	}
}

func TestParseFeatureEnabled(t *testing.T) {
	t.Parallel()

	listing := "hooks                                    stable             true\n" +
		"plugin_hooks                             removed            false\n" +
		"broken_row                               unknown            maybe\n"

	if enabled, found := agent.ParseFeatureEnabled(listing, "hooks"); !found || !enabled {
		t.Fatalf("hooks = (%v, %v), want (true, true)", enabled, found)
	}
	if enabled, found := agent.ParseFeatureEnabled(listing, "plugin_hooks"); !found || enabled {
		t.Fatalf("plugin_hooks = (%v, %v), want (false, true)", enabled, found)
	}
	if enabled, found := agent.ParseFeatureEnabled(listing, "broken_row"); found || enabled {
		t.Fatalf("broken_row = (%v, %v), want (false, false)", enabled, found)
	}
	if enabled, found := agent.ParseFeatureEnabled(listing, "missing"); found || enabled {
		t.Fatalf("missing = (%v, %v), want (false, false)", enabled, found)
	}
}

func TestCodexDriverProbes(t *testing.T) {
	t.Parallel()

	drv := codex.New()
	exitErr := errors.New("exit status 1")

	t.Run("codex_hooks true/false/unknown and exit classification", func(t *testing.T) {
		cases := []struct {
			name   string
			out    agent.ProbeOutput
			status agent.ProbeStatus
		}{
			{"enabled", agent.ProbeOutput{Stdout: "hooks stable true\n"}, agent.SupportedTrue},
			{"disabled", agent.ProbeOutput{Stdout: "hooks experimental false\n"}, agent.SupportedFalse},
			{"not listed", agent.ProbeOutput{Stdout: "other stable true\n"}, agent.SupportedFalse},
			{"subcommand unsupported", agent.ProbeOutput{Stderr: "error: unrecognized subcommand 'features'\n", ExitCode: 2, Err: exitErr}, agent.SupportedFalse},
			{"unexpected runtime error", agent.ProbeOutput{Stderr: "Error: failed to read config.toml\n", ExitCode: 1, Err: exitErr}, agent.SupportedUnknown},
			{"signal killed", agent.ProbeOutput{ExitCode: -1, Err: errors.New("signal: killed")}, agent.SupportedUnknown},
			{"timeout", agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}, agent.SupportedUnknown},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
					if !slices.Equal(args, []string{"features", "list"}) {
						t.Fatalf("unexpected args %v", args)
					}
					return tc.out
				}))
				req := agent.ProbeRequest{Program: "codex"}
				res := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, req)
				if res.Status != tc.status {
					t.Fatalf("status = %v, want %v (detail=%q)", res.Status, tc.status, res.Detail)
				}
				// ProbeHookSupport must route directly to ProbeCodexHooks via GateHook.
				hookRes := cache.ProbeHookSupport(t.Context(), drv, req)
				if hookRes.ID != agent.ProbeCodexHooks || hookRes.Status != tc.status {
					t.Fatalf("ProbeHookSupport = %+v, want ID=%s Status=%v", hookRes, agent.ProbeCodexHooks, tc.status)
				}
			})
		}
	})

	t.Run("codex_hooks cache invalidates immediately when config.toml changes", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "fake-codex")
		if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		codexHome := filepath.Join(dir, "codex-home")
		if err := os.MkdirAll(codexHome, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(codexHome, "config.toml")
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		writeCfg := func(body string) {
			t.Helper()
			if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			// Pin mtime to t0 to prove even equal-mtime toggles invalidate cache.
			if err := os.Chtimes(cfgPath, t0, t0); err != nil {
				t.Fatal(err)
			}
		}

		var calls atomic.Int32
		cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, env map[string]string) agent.ProbeOutput {
			calls.Add(1)
			raw, err := os.ReadFile(filepath.Join(env["CODEX_HOME"], "config.toml"))
			if err == nil && strings.Contains(string(raw), "codex_hooks = true") {
				return agent.ProbeOutput{Stdout: "hooks stable true\n"}
			}
			return agent.ProbeOutput{Stdout: "hooks stable false\n"}
		}))

		req := agent.ProbeRequest{
			Program: bin,
			Env:     map[string]string{"CODEX_HOME": codexHome},
		}

		// Missing config.toml -> disabled, cached on repeat.
		r1 := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, req)
		if r1.Status != agent.SupportedFalse || r1.Cached {
			t.Fatalf("missing config first = %+v, want SupportedFalse uncached", r1)
		}
		r2 := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, req)
		if r2.Status != agent.SupportedFalse || !r2.Cached {
			t.Fatalf("missing config repeat = %+v, want SupportedFalse cached", r2)
		}

		// Create config.toml enabling codex_hooks -> must invalidate cache!
		writeCfg("[features]\ncodex_hooks = true\n")
		r3 := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, req)
		if r3.Status != agent.SupportedTrue || r3.Cached {
			t.Fatalf("after enabling codex_hooks = %+v, want SupportedTrue uncached", r3)
		}
		r4 := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, req)
		if r4.Status != agent.SupportedTrue || !r4.Cached {
			t.Fatalf("after enabling repeat = %+v, want SupportedTrue cached", r4)
		}

		// Toggle codex_hooks to false with same mtime -> must invalidate cache!
		writeCfg("[features]\ncodex_hooks = false\n")
		r5 := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, req)
		if r5.Status != agent.SupportedFalse || r5.Cached {
			t.Fatalf("after disabling codex_hooks = %+v, want SupportedFalse uncached", r5)
		}
		if calls.Load() != 3 {
			t.Fatalf("runner calls = %d, want 3", calls.Load())
		}
	})

	t.Run("app_server requires --listen and --remote", func(t *testing.T) {
		cases := []struct {
			name      string
			appHelp   agent.ProbeOutput
			rootHelp  agent.ProbeOutput
			want      agent.ProbeStatus
			wantCalls int
		}{
			{
				name:      "both supported",
				appHelp:   agent.ProbeOutput{Stdout: "Usage: codex app-server --listen <url>"},
				rootHelp:  agent.ProbeOutput{Stdout: "Usage: codex --remote <url>"},
				want:      agent.SupportedTrue,
				wantCalls: 2,
			},
			{
				name:      "missing --listen short-circuits",
				appHelp:   agent.ProbeOutput{Stdout: "Usage: codex app-server --listen-addr <url>"},
				rootHelp:  agent.ProbeOutput{Stdout: "--remote"},
				want:      agent.SupportedFalse,
				wantCalls: 1,
			},
			{
				name:      "app-server subcommand rejected",
				appHelp:   agent.ProbeOutput{Stderr: "error: unrecognized subcommand 'app-server'\n", ExitCode: 2, Err: exitErr},
				want:      agent.SupportedFalse,
				wantCalls: 1,
			},
			{
				name:      "unexpected runtime error yields unknown",
				appHelp:   agent.ProbeOutput{Stderr: "Error: broken config", ExitCode: 1, Err: exitErr},
				want:      agent.SupportedUnknown,
				wantCalls: 1,
			},
			{
				name:      "missing --remote",
				appHelp:   agent.ProbeOutput{Stdout: "--listen"},
				rootHelp:  agent.ProbeOutput{Stdout: "Usage: codex --remote-host <host>"},
				want:      agent.SupportedFalse,
				wantCalls: 2,
			},
			{
				name:      "timeout yields unknown",
				appHelp:   agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded},
				want:      agent.SupportedUnknown,
				wantCalls: 1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
					calls++
					if slices.Equal(args, []string{"app-server", "--help"}) {
						return tc.appHelp
					}
					if slices.Equal(args, []string{"--help"}) {
						return tc.rootHelp
					}
					t.Fatalf("unexpected args %v", args)
					return agent.ProbeOutput{}
				}))
				res := cache.ProbeDriver(t.Context(), drv, agent.ProbeAppServer, agent.ProbeRequest{Program: "codex"})
				if res.Status != tc.want {
					t.Fatalf("status = %v, want %v (detail=%q)", res.Status, tc.want, res.Detail)
				}
				if calls != tc.wantCalls {
					t.Fatalf("runner calls = %d, want %d", calls, tc.wantCalls)
				}
			})
		}
	})
}

func TestClaudeDriverProbes(t *testing.T) {
	t.Parallel()

	drv := claude.New()
	exitErr := errors.New("exit status 1")

	t.Run("live_replies explicit mod dir and auto-materialized temp mod dir", func(t *testing.T) {
		for _, modDir := range []string{t.TempDir(), ""} {
			var sawDir string
			cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
				if len(args) != 3 || args[0] != "plugin" || args[1] != "validate" {
					t.Fatalf("unexpected args %v", args)
				}
				sawDir = args[2]
				if _, err := os.Stat(sawDir); err != nil {
					t.Fatalf("expected mod dir %q to exist during probe: %v", sawDir, err)
				}
				return agent.ProbeOutput{Stdout: "valid plugin hooks: turn.step\n"}
			}))
			res := cache.ProbeDriver(t.Context(), drv, agent.ProbeLiveReplies, agent.ProbeRequest{
				Program: "claude",
				ModDir:  modDir,
			})
			if res.Status != agent.SupportedTrue {
				t.Fatalf("modDir=%q: status = %v, want true (detail=%q)", modDir, res.Status, res.Detail)
			}
			if modDir != "" && sawDir != modDir {
				t.Fatalf("sawDir = %q, want %q", sawDir, modDir)
			}
			if modDir == "" {
				// Auto-materialized temp dir must be cleaned up after the probe.
				if _, err := os.Stat(sawDir); !os.IsNotExist(err) {
					t.Fatalf("temp mod dir %q was not cleaned up: %v", sawDir, err)
				}
			}
		}

		// Distinguish unsupported/validation failures vs unexpected runtime/signal errors.
		for _, tc := range []struct {
			name string
			out  agent.ProbeOutput
			want agent.ProbeStatus
		}{
			{"missing turn.step", agent.ProbeOutput{Stdout: "plugin ok without event"}, agent.SupportedFalse},
			{"unknown subcommand", agent.ProbeOutput{Stderr: "error: unknown command 'plugin'", ExitCode: 1, Err: exitErr}, agent.SupportedFalse},
			{"validation rejected", agent.ProbeOutput{Stderr: "Validation failed: unknown hook event turn.step", ExitCode: 1, Err: exitErr}, agent.SupportedFalse},
			{"unexpected crash", agent.ProbeOutput{Stderr: "Error: Cannot find module 'foo'", ExitCode: 1, Err: exitErr}, agent.SupportedUnknown},
			{"signal killed", agent.ProbeOutput{ExitCode: -1, Err: errors.New("signal: killed")}, agent.SupportedUnknown},
			{"timeout", agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}, agent.SupportedUnknown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
					return tc.out
				}))
				res := cache.ProbeDriver(t.Context(), drv, agent.ProbeLiveReplies, agent.ProbeRequest{Program: "claude", ModDir: t.TempDir()})
				if res.Status != tc.want {
					t.Fatalf("out=%+v: status = %v, want %v (detail=%q)", tc.out, res.Status, tc.want, res.Detail)
				}
			})
		}
	})

	t.Run("settings_flag boundary matching and hook support", func(t *testing.T) {
		cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			if slices.Equal(args, []string{"--help"}) {
				return agent.ProbeOutput{Stdout: "  --settings <file-or-json>"}
			}
			t.Fatalf("unexpected args %v", args)
			return agent.ProbeOutput{}
		}))
		if res := cache.ProbeDriver(t.Context(), drv, agent.ProbeSettingsFlag, agent.ProbeRequest{Program: "claude"}); res.Status != agent.SupportedTrue {
			t.Fatalf("ProbeSettingsFlag = %+v, want SupportedTrue", res)
		}
		// Claude has no hook-gate probe; ProbeHookSupport returns SupportedTrue.
		if res := cache.ProbeHookSupport(t.Context(), drv, agent.ProbeRequest{Program: "claude"}); res.Status != agent.SupportedTrue {
			t.Fatalf("ProbeHookSupport = %+v, want SupportedTrue", res)
		}

		// --settings-file must NOT match --settings.
		noSettings := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stdout: "  --settings-file <path>\n"}
		}))
		if res := noSettings.ProbeDriver(t.Context(), drv, agent.ProbeSettingsFlag, agent.ProbeRequest{Program: "claude"}); res.Status != agent.SupportedFalse {
			t.Fatalf("ProbeSettingsFlag(--settings-file) = %+v, want SupportedFalse", res)
		}
	})
}

func TestAgyDriverProbes(t *testing.T) {
	t.Parallel()

	drv := agy.New()
	exitErr := errors.New("exit status 1")

	t.Run("pretool_hooks GateHook and pretool_force_ask semantics", func(t *testing.T) {
		cases := []struct {
			name            string
			out             agent.ProbeOutput
			wantHooksStatus agent.ProbeStatus
			wantAskStatus   agent.ProbeStatus
			wantVersion     string
		}{
			{"exact minimum 1.5.25", agent.ProbeOutput{Stdout: "1.5.25\n"}, agent.SupportedTrue, agent.SupportedFalse, "1.5.25"},
			{"newer patch 1.5.26", agent.ProbeOutput{Stdout: "agy v1.5.26 (release)\n"}, agent.SupportedTrue, agent.SupportedUnknown, "1.5.26"},
			{"newer minor 1.6.0", agent.ProbeOutput{Stdout: "1.6.0"}, agent.SupportedTrue, agent.SupportedUnknown, "1.6.0"},
			{"build metadata 1.5.25+local", agent.ProbeOutput{Stdout: "1.5.25+local"}, agent.SupportedTrue, agent.SupportedFalse, "1.5.25"},
			{"node wrapper with older agy 1.2.0", agent.ProbeOutput{Stdout: "node v22.3.0 / agy 1.2.0\n"}, agent.SupportedFalse, agent.SupportedFalse, "1.2.0"},
			{"older patch 1.5.24", agent.ProbeOutput{Stdout: "1.5.24\n"}, agent.SupportedFalse, agent.SupportedFalse, "1.5.24"},
			{"prerelease 1.5.25-rc.1 < 1.5.25", agent.ProbeOutput{Stdout: "1.5.25-rc.1"}, agent.SupportedFalse, agent.SupportedFalse, "1.5.25-rc.1"},
			{"older major 0.9.4", agent.ProbeOutput{Stdout: "agy 0.9.4"}, agent.SupportedFalse, agent.SupportedFalse, "0.9.4"},
			{"unparseable dev build", agent.ProbeOutput{Stdout: "dev\n"}, agent.SupportedUnknown, agent.SupportedUnknown, ""},
			{"unparseable custom build", agent.ProbeOutput{Stdout: "agy custom-build (git-deadbeef)\n"}, agent.SupportedUnknown, agent.SupportedUnknown, ""},
			{"zero dev semver 0.0.0-dev", agent.ProbeOutput{Stdout: "0.0.0-dev\n"}, agent.SupportedUnknown, agent.SupportedUnknown, ""},
			{"non-zero exit", agent.ProbeOutput{ExitCode: 1, Err: exitErr}, agent.SupportedUnknown, agent.SupportedUnknown, ""},
			{"signal killed", agent.ProbeOutput{ExitCode: -1, Err: errors.New("signal: killed")}, agent.SupportedUnknown, agent.SupportedUnknown, ""},
			{"timeout", agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}, agent.SupportedUnknown, agent.SupportedUnknown, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
					if !slices.Equal(args, []string{"--version"}) {
						t.Fatalf("unexpected args %v", args)
					}
					return tc.out
				}))
				req := agent.ProbeRequest{Program: "agy"}

				// ProbeHookSupport must route directly to ProbePreToolHooks via GateHook: true.
				hookRes := cache.ProbeHookSupport(t.Context(), drv, req)
				if hookRes.ID != agent.ProbePreToolHooks || hookRes.Status != tc.wantHooksStatus || hookRes.Version != tc.wantVersion {
					t.Errorf("ProbeHookSupport: got (id=%s, status=%v, ver=%q), want (id=%s, status=%v, ver=%q) [detail=%q]",
						hookRes.ID, hookRes.Status, hookRes.Version, agent.ProbePreToolHooks, tc.wantHooksStatus, tc.wantVersion, hookRes.Detail)
				}

				askRes := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolForceAsk, req)
				if askRes.Status != tc.wantAskStatus || askRes.Version != tc.wantVersion {
					t.Errorf("ProbePreToolForceAsk: got (status=%v, ver=%q), want (status=%v, ver=%q) [detail=%q]",
						askRes.Status, askRes.Version, tc.wantAskStatus, tc.wantVersion, askRes.Detail)
				}
				if tc.wantAskStatus == agent.SupportedFalse {
					if !strings.Contains(askRes.Detail, "force_ask") || !strings.Contains(askRes.Detail, "YOLO") {
						t.Errorf("ProbePreToolForceAsk detail = %q, want explanation mentioning force_ask and YOLO", askRes.Detail)
					}
				}
			})
		}
	})

	t.Run("acp subcommand and settings flag read stderr too", func(t *testing.T) {
		cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			switch {
			case slices.Equal(args, []string{"acp", "--help"}):
				return agent.ProbeOutput{Stderr: "Usage: agy acp [flags]\nStart the Agent Client Protocol (ACP) stdio server\n"}
			case slices.Equal(args, []string{"--help"}):
				return agent.ProbeOutput{Stderr: "Usage of agy:\n  --settings   Settings for this session only\n"}
			case slices.Equal(args, []string{"--version"}):
				return agent.ProbeOutput{Stdout: "1.5.25\n"}
			default:
				t.Fatalf("unexpected args %v", args)
				return agent.ProbeOutput{}
			}
		}))

		results := cache.ProbeAll(t.Context(), drv, agent.ProbeRequest{Program: "agy"})
		if len(results) != 5 {
			t.Fatalf("ProbeAll returned %d results, want 5", len(results))
		}
		byID := map[string]agent.ProbeResult{}
		for _, r := range results {
			byID[r.ID] = r
		}
		for _, id := range []string{agent.ProbePreToolHooks, agent.ProbeACP, agent.ProbeSettingsFlag, agent.ProbeMCPURLKey} {
			if byID[id].Status != agent.SupportedTrue {
				t.Errorf("%s status = %v, want SupportedTrue (detail=%q)", id, byID[id].Status, byID[id].Detail)
			}
		}
		if byID[agent.ProbePreToolForceAsk].Status != agent.SupportedFalse {
			t.Errorf("%s status = %v, want SupportedFalse on 1.5.25 (detail=%q)",
				agent.ProbePreToolForceAsk, byID[agent.ProbePreToolForceAsk].Status, byID[agent.ProbePreToolForceAsk].Detail)
		}
		if got := byID[agent.ProbeMCPURLKey].Metadata["key"]; got != "serverUrl" {
			t.Fatalf("mcp_url_key metadata key = %q, want %q", got, "serverUrl")
		}

		// Older agy without acp subcommand returns explicit unknown subcommand -> SupportedFalse.
		noACP := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stderr: "unknown subcommand: acp", ExitCode: 2, Err: exitErr}
		}))
		if res := noACP.ProbeDriver(t.Context(), drv, agent.ProbeACP, agent.ProbeRequest{Program: "agy"}); res.Status != agent.SupportedFalse {
			t.Fatalf("older agy ProbeACP = %+v, want SupportedFalse", res)
		}

		// Unexpected runtime error in `agy acp --help` -> SupportedUnknown (not SupportedFalse).
		errACP := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stderr: "fatal: corrupted profile", ExitCode: 1, Err: exitErr}
		}))
		if res := errACP.ProbeDriver(t.Context(), drv, agent.ProbeACP, agent.ProbeRequest{Program: "agy"}); res.Status != agent.SupportedUnknown {
			t.Fatalf("runtime error agy ProbeACP = %+v, want SupportedUnknown", res)
		}
	})
}

func TestOMPDriverProbes(t *testing.T) {
	t.Parallel()

	drv := pi.NewOMP()
	cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		switch {
		case slices.Equal(args, []string{"acp", "--help"}):
			return agent.ProbeOutput{Stdout: "Usage: omp acp [options]"}
		case slices.Equal(args, []string{"--help"}):
			return agent.ProbeOutput{Stdout: "  --mode <mode>   Run mode (interactive, rpc, rpc-ui)"}
		default:
			t.Fatalf("unexpected args %v", args)
			return agent.ProbeOutput{}
		}
	}))
	if res := cache.ProbeDriver(t.Context(), drv, agent.ProbeACP, agent.ProbeRequest{Program: "omp"}); res.Status != agent.SupportedTrue {
		t.Fatalf("omp ProbeACP = %+v, want SupportedTrue", res)
	}
	if res := cache.ProbeDriver(t.Context(), drv, agent.ProbeRPCMode, agent.ProbeRequest{Program: "omp"}); res.Status != agent.SupportedTrue {
		t.Fatalf("omp ProbeRPCMode = %+v, want SupportedTrue", res)
	}

	// Boundary enforcement: "--model ... rpc" and "--mode (grpc)" must NEVER match.
	for _, help := range []string{
		"  --model <name>   Select model (connects via rpc)",
		"  --mode <mode>    Run mode (interactive, grpc, rpc-ui)",
	} {
		falseCache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stdout: help}
		}))
		if res := falseCache.ProbeDriver(t.Context(), drv, agent.ProbeRPCMode, agent.ProbeRequest{Program: "omp"}); res.Status != agent.SupportedFalse {
			t.Fatalf("omp ProbeRPCMode(%q) = %+v, want SupportedFalse", help, res)
		}
	}
}

func TestProbeCacheBinaryStatDigestAndEnvInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake binaries")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	writeScript := func(path, body string, mtime time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cache := agent.NewProbeCache()
	drv := agy.New()

	// 1. Missing binary is NOT cached; once installed on disk it probes cleanly.
	missingRes := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if missingRes.Status != agent.SupportedUnknown || missingRes.Cached {
		t.Fatalf("missing binary = %+v, want SupportedUnknown uncached", missingRes)
	}

	// 2. Old version 1.5.24 -> SupportedFalse, cached on repeat call.
	writeScript(bin, "#!/bin/sh\necho 1.5.24\n", t0)
	r1 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r1.Status != agent.SupportedFalse || r1.Version != "1.5.24" || r1.Cached {
		t.Fatalf("v1.5.24 first probe = %+v, want SupportedFalse uncached", r1)
	}
	r2 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r2.Status != agent.SupportedFalse || !r2.Cached {
		t.Fatalf("v1.5.24 second probe = %+v, want SupportedFalse cached", r2)
	}

	// 3. EXACT SAME file size AND EXACT SAME mtime (content digest change) ->
	// cache MUST invalidate immediately!
	writeScript(bin, "#!/bin/sh\necho 1.5.25\n", t0)
	id := agent.ResolveBinary(bin)
	if !id.Known || id.Digest == "" {
		t.Fatalf("ResolveBinary = %+v, want Known=true and non-empty SHA-256 Digest", id)
	}
	r3 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r3.Status != agent.SupportedTrue || r3.Version != "1.5.25" || r3.Cached {
		t.Fatalf("after equal-size same-mtime replacement = %+v, want SupportedTrue uncached", r3)
	}

	// 4. Custom dev build returns SupportedUnknown and MUST NEVER be cached.
	writeScript(bin, "#!/bin/sh\necho custom-dev-build-xyz\n", t0.Add(2*time.Second))
	r4 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r4.Status != agent.SupportedUnknown || r4.Cached {
		t.Fatalf("custom build first = %+v, want SupportedUnknown uncached", r4)
	}
	r5 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r5.Status != agent.SupportedUnknown || r5.Cached {
		t.Fatalf("custom build repeat = %+v, want SupportedUnknown uncached (never cached)", r5)
	}

	// 5. Symlink repointing (Homebrew / standalone current symlink upgrade).
	v1 := filepath.Join(dir, "codex-old")
	v2 := filepath.Join(dir, "codex-new")
	link := filepath.Join(dir, "codex")
	writeScript(v1, "#!/bin/sh\nif [ \"$1\" = \"app-server\" ]; then echo \"error: unrecognized subcommand 'app-server'\" >&2; exit 2; fi\necho 'codex help'\n", t0)
	writeScript(v2, "#!/bin/sh\nif [ \"$1\" = \"app-server\" ]; then echo '--listen'; exit 0; fi\necho '--remote'\n", t0)
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	codexDrv := codex.New()
	c1 := cache.ProbeDriver(t.Context(), codexDrv, agent.ProbeAppServer, agent.ProbeRequest{Program: link})
	if c1.Status != agent.SupportedFalse || c1.Cached {
		t.Fatalf("symlink v1 = %+v, want SupportedFalse uncached", c1)
	}
	// Swap symlink atomically to v2 (same mtime t0, different resolved path).
	tmpLink := link + ".tmp"
	if err := os.Symlink(v2, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, link); err != nil {
		t.Fatal(err)
	}
	c2 := cache.ProbeDriver(t.Context(), codexDrv, agent.ProbeAppServer, agent.ProbeRequest{Program: link})
	if c2.Status != agent.SupportedTrue || c2.Cached {
		t.Fatalf("symlink v2 = %+v, want SupportedTrue uncached", c2)
	}
	c3 := cache.ProbeDriver(t.Context(), codexDrv, agent.ProbeAppServer, agent.ProbeRequest{Program: link})
	if c3.Status != agent.SupportedTrue || !c3.Cached {
		t.Fatalf("symlink v2 repeat = %+v, want SupportedTrue cached", c3)
	}
	if !strings.HasSuffix(c3.Binary, "codex-new") {
		t.Fatalf("resolved binary = %q, want suffix codex-new", c3.Binary)
	}

	// 6. Effective PATH from req.Env must resolve & execute directly without
	// falling back to ambient PATH.
	pathDir1 := filepath.Join(dir, "path1")
	pathDir2 := filepath.Join(dir, "path2")
	emptyPathDir := filepath.Join(dir, "empty-path")
	for _, d := range []string{pathDir1, pathDir2, emptyPathDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeScript(filepath.Join(pathDir1, "agy-custom-probe-test"), "#!/bin/sh\necho 1.5.24\n", t0)
	writeScript(filepath.Join(pathDir2, "agy-custom-probe-test"), "#!/bin/sh\necho 1.5.25\n", t0)

	realPathDir1 := pathDir1
	if r, err := filepath.EvalSymlinks(pathDir1); err == nil {
		realPathDir1 = r
	}
	realPathDir2 := pathDir2
	if r, err := filepath.EvalSymlinks(pathDir2); err == nil {
		realPathDir2 = r
	}

	p1 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{
		Program: "agy-custom-probe-test",
		Env:     map[string]string{"PATH": pathDir1 + ":/bin:/usr/bin"},
	})
	if p1.Status != agent.SupportedFalse || p1.Version != "1.5.24" || !strings.HasPrefix(p1.Binary, realPathDir1) {
		t.Fatalf("effective PATH1 = %+v, want SupportedFalse 1.5.24 from %s", p1, realPathDir1)
	}
	p2 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{
		Program: "agy-custom-probe-test",
		Env:     map[string]string{"PATH": pathDir2 + ":/bin:/usr/bin"},
	})
	if p2.Status != agent.SupportedTrue || p2.Version != "1.5.25" || p2.Cached || !strings.HasPrefix(p2.Binary, realPathDir2) {
		t.Fatalf("effective PATH2 = %+v, want SupportedTrue 1.5.25 uncached from %s", p2, realPathDir2)
	}
	// When overridden PATH omits the binary (even if ambient PATH has `sh`),
	// effective PATH resolution must NOT fall back to ambient PATH.
	pEmpty := cache.ProbeCommand(t.Context(), "missing-in-custom-path", agent.ProbeRequest{
		Program: "sh",
		Env:     map[string]string{"PATH": emptyPathDir},
	}, []string{"-c", "echo hi"}, time.Second, func(out agent.ProbeOutput) agent.ProbeResult {
		if out.StartOrTimeout() {
			return agent.ProbeResult{Status: agent.SupportedUnknown, Detail: out.Err.Error()}
		}
		return agent.ProbeResult{Status: agent.SupportedTrue}
	})
	if pEmpty.Status != agent.SupportedUnknown {
		t.Fatalf("overridden empty PATH resolved ambient binary: %+v", pEmpty)
	}
}

func TestProbeCacheCanceledContextNotCachedAndConcurrencySafe(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(ctx context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		calls.Add(1)
		if ctx.Err() != nil {
			return agent.ProbeOutput{ExitCode: -1, Err: ctx.Err()}
		}
		return agent.ProbeOutput{Stdout: "1.5.25\n"}
	}))

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	resCanceled := cache.ProbeDriver(canceledCtx, agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if resCanceled.Status != agent.SupportedUnknown {
		t.Fatalf("canceled probe = %+v, want SupportedUnknown", resCanceled)
	}

	// Next call with live context must run and succeed (canceled result was not cached).
	resOK := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if resOK.Status != agent.SupportedTrue || resOK.Cached {
		t.Fatalf("post-cancel probe = %+v, want SupportedTrue uncached", resOK)
	}
	if calls.Load() != 1 {
		t.Fatalf("runner calls = %d, want 1 (pre-canceled ctx skipped execution)", calls.Load())
	}

	// Parallel callers reading cached results & mutating Metadata must be race-free.
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			r := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbeMCPURLKey, agent.ProbeRequest{Program: bin})
			if r.Metadata["key"] != "serverUrl" {
				t.Errorf("metadata key = %q, want serverUrl", r.Metadata["key"])
			}
			r.Metadata["key"] = "mutated-by-caller"
			_ = cache.ProbeDriver(t.Context(), agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
		})
	}
	wg.Wait()
	if check := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbeMCPURLKey, agent.ProbeRequest{Program: bin}); check.Metadata["key"] != "serverUrl" {
		t.Fatalf("cache metadata polluted by caller mutation: %+v", check.Metadata)
	}
}

func TestProbeResultCloneEmptyMetadata(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		return agent.ProbeOutput{Stdout: "ok"}
	}))

	eval := func(agent.ProbeOutput) agent.ProbeResult {
		return agent.ProbeResult{Status: agent.SupportedTrue, Metadata: map[string]string{}}
	}
	r1 := cache.ProbeCommand(t.Context(), "empty-meta", agent.ProbeRequest{Program: bin}, nil, time.Second, eval)
	if r1.Metadata == nil {
		t.Fatalf("expected non-nil Metadata")
	}
	r1.Metadata["polluted"] = "yes"

	r2 := cache.ProbeCommand(t.Context(), "empty-meta", agent.ProbeRequest{Program: bin}, nil, time.Second, eval)
	if !r2.Cached || len(r2.Metadata) != 0 {
		t.Fatalf("empty Metadata map was shared/mutated across callers: %+v", r2)
	}
}

func TestProbeCacheSingleflightAndCancelIsolation(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("canceling one waiter does not cancel shared probe for live waiter", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var calls atomic.Int32

		cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(ctx context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			calls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return agent.ProbeOutput{Stdout: "1.5.25\n"}
			case <-ctx.Done():
				return agent.ProbeOutput{ExitCode: -1, Err: ctx.Err()}
			}
		}))

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()

		res1Ch := make(chan agent.ProbeResult, 1)
		res2Ch := make(chan agent.ProbeResult, 1)

		go func() {
			res1Ch <- cache.ProbeDriver(ctx1, agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
		}()
		<-started

		go func() {
			res2Ch <- cache.ProbeDriver(t.Context(), agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
		}()
		// Give waiter 2 a moment to join the in-flight call before canceling waiter 1.
		time.Sleep(25 * time.Millisecond)

		cancel1()
		r1 := <-res1Ch
		if r1.Status != agent.SupportedUnknown {
			t.Fatalf("canceled waiter 1 = %+v, want SupportedUnknown", r1)
		}

		// Now let the shared probe complete; waiter 2 must get SupportedTrue.
		close(release)
		r2 := <-res2Ch
		if r2.Status != agent.SupportedTrue {
			t.Fatalf("live waiter 2 = %+v, want SupportedTrue", r2)
		}
		if calls.Load() != 1 {
			t.Fatalf("runner calls = %d, want 1 (singleflight deduplicated)", calls.Load())
		}

		// Subsequent call hits cache.
		r3 := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
		if r3.Status != agent.SupportedTrue || !r3.Cached || calls.Load() != 1 {
			t.Fatalf("post-singleflight cached call = %+v (calls=%d), want cached with 1 call", r3, calls.Load())
		}
	})

	t.Run("canceling all waiters cancels shared flight cleanly", func(t *testing.T) {
		started := make(chan struct{}, 1)
		flightCanceled := make(chan struct{}, 1)

		cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(ctx context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case flightCanceled <- struct{}{}:
			default:
			}
			return agent.ProbeOutput{ExitCode: -1, Err: ctx.Err()}
		}))

		ctx, cancel := context.WithCancel(t.Context())
		resCh := make(chan agent.ProbeResult, 1)
		go func() {
			resCh <- cache.ProbeDriver(ctx, agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
		}()
		<-started
		cancel()

		r := <-resCh
		if r.Status != agent.SupportedUnknown {
			t.Fatalf("canceled sole waiter = %+v, want SupportedUnknown", r)
		}
		select {
		case <-flightCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("shared flight context was not canceled after last waiter left")
		}
	})
}

func TestProbeCacheTransientTimeoutNotCachedAndRealSubprocessHardening(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "fake-codex")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. ProbeDriver must never cache transient timeouts or SupportedUnknown.
	var calls atomic.Int32
	cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		switch calls.Add(1) {
		case 1:
			return agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}
		case 2:
			return agent.ProbeOutput{Stderr: "Error: transient config lock", ExitCode: 1, Err: errors.New("exit status 1")}
		default:
			return agent.ProbeOutput{Stdout: "hooks  beta  true\n"}
		}
	}))
	r1 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r1.Status != agent.SupportedUnknown || r1.Cached {
		t.Fatalf("first call on timeout = %+v, want SupportedUnknown uncached", r1)
	}
	r2 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r2.Status != agent.SupportedUnknown || r2.Cached {
		t.Fatalf("second call on unexpected error = %+v, want SupportedUnknown uncached", r2)
	}
	r3 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r3.Status != agent.SupportedTrue || r3.Cached {
		t.Fatalf("third call after unknown = %+v, want SupportedTrue uncached", r3)
	}
	r4 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r4.Status != agent.SupportedTrue || !r4.Cached {
		t.Fatalf("fourth call = %+v, want SupportedTrue cached", r4)
	}
	if calls.Load() != 3 {
		t.Fatalf("runner calls = %d, want 3", calls.Load())
	}

	// 2. ResolveBinary must ignore directories (Known == false).
	dirBin := t.TempDir()
	if id := agent.ResolveBinary(dirBin); id.Known {
		t.Fatalf("ResolveBinary(dir) = %+v, want Known=false", id)
	}
	if id := agent.ResolveBinary("nonexistent-mako-probe-binary-xyz"); id.Known {
		t.Fatalf("ResolveBinary(nonexistent bare name) = %+v, want Known=false", id)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 3. Real subprocess timeout through defaultProbeRunner must classify as
	// StartOrTimeout() == true -> SupportedUnknown (never SupportedFalse) and
	// must not poison ProbeCache.
	dir := t.TempDir()
	marker := filepath.Join(dir, "fast-mode")
	script := filepath.Join(dir, "slow-once")
	body := "#!/bin/sh\nif [ ! -f \"" + marker + "\" ]; then\n  exec sleep 10\nfi\necho '--listen'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	realCache := agent.NewProbeCache()
	eval := func(out agent.ProbeOutput) agent.ProbeResult {
		if out.StartOrTimeout() {
			return agent.ProbeResult{Status: agent.SupportedUnknown, Detail: out.Err.Error()}
		}
		if out.Err == nil && agent.ContainsToken(out.Combined(), "--listen", false) {
			return agent.ProbeResult{Status: agent.SupportedTrue}
		}
		return agent.ProbeResult{Status: agent.SupportedFalse}
	}
	first := realCache.ProbeCommand(t.Context(), "real-timeout", agent.ProbeRequest{Program: script}, nil, 150*time.Millisecond, eval)
	if first.Status != agent.SupportedUnknown || first.Cached {
		t.Fatalf("real subprocess timeout = %+v, want SupportedUnknown uncached", first)
	}
	if err := os.WriteFile(marker, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := realCache.ProbeCommand(t.Context(), "real-timeout", agent.ProbeRequest{Program: script}, nil, 2*time.Second, eval)
	if second.Status != agent.SupportedTrue || second.Cached {
		t.Fatalf("retry after real timeout = %+v, want SupportedTrue uncached", second)
	}
	third := realCache.ProbeCommand(t.Context(), "real-timeout", agent.ProbeRequest{Program: script}, nil, 2*time.Second, eval)
	if third.Status != agent.SupportedTrue || !third.Cached {
		t.Fatalf("cached after recovery = %+v, want SupportedTrue cached", third)
	}

	// 4. Real signal-killed subprocess (ExitCode < 0) must be classified as
	// SupportedUnknown and never cached as SupportedFalse.
	sigScript := filepath.Join(dir, "self-kill")
	if err := os.WriteFile(sigScript, []byte("#!/bin/sh\nkill -9 $$\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sigRes := realCache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: sigScript})
	if sigRes.Status != agent.SupportedUnknown || sigRes.Cached {
		t.Fatalf("signal-killed subprocess = %+v, want SupportedUnknown uncached", sigRes)
	}
	sigRes2 := realCache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: sigScript})
	if sigRes2.Status != agent.SupportedUnknown || sigRes2.Cached {
		t.Fatalf("signal-killed repeat = %+v, want SupportedUnknown uncached", sigRes2)
	}

	// 5. Exit-0 child whose background descendant keeps stdout open past
	// cmd.WaitDelay (exec.ErrWaitDelay) must still be treated as exit-0 success!
	waitDelayScript := filepath.Join(dir, "exit0-open-pipe")
	if err := os.WriteFile(waitDelayScript, []byte("#!/bin/sh\necho '--listen'\nsleep 2 &\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wdRes := realCache.ProbeCommand(t.Context(), "wait-delay-ok", agent.ProbeRequest{Program: waitDelayScript}, nil, 2*time.Second, eval)
	if wdRes.Status != agent.SupportedTrue {
		t.Fatalf("exit-0 with exec.ErrWaitDelay = %+v, want SupportedTrue", wdRes)
	}
}

func TestProbeProcessGroupKillOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process group SIGKILL verification")
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	wrapper := filepath.Join(dir, "spawn-grandchild")
	script := "#!/bin/sh\nsleep 30 &\nchild=$!\necho \"$child\" > \"" + pidFile + "\"\nwait \"$child\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// The wrapper has to start its grandchild within the timeout, which a busy
	// machine may need a longer one for.
	var rawPID []byte
	for timeout := 250 * time.Millisecond; ; timeout *= 2 {
		cache := agent.NewProbeCache()
		res := cache.ProbeCommand(t.Context(), "pgid-timeout", agent.ProbeRequest{Program: wrapper}, nil, timeout, func(out agent.ProbeOutput) agent.ProbeResult {
			if out.StartOrTimeout() {
				return agent.ProbeResult{Status: agent.SupportedUnknown, Detail: out.Err.Error()}
			}
			return agent.ProbeResult{Status: agent.SupportedTrue}
		})
		if res.Status != agent.SupportedUnknown || res.Cached {
			t.Fatalf("timed-out wrapper = %+v, want SupportedUnknown uncached", res)
		}
		var err error
		if rawPID, err = os.ReadFile(pidFile); err == nil && len(rawPID) > 0 {
			break
		}
		if timeout > 10*time.Second {
			t.Fatalf("no grandchild was started within %v: %v", timeout, err)
		}
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || grandchildPID <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(rawPID), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(grandchildPID); err == nil {
			_ = p.Kill()
		}
	})

	// Wait briefly for the kernel to reap the SIGKILLed grandchild process.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := exec.Command("kill", "-0", strconv.Itoa(grandchildPID)).Run(); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild sleep pid %d is still alive after probe timeout", grandchildPID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
