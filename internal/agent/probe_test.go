package agent_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

	t.Run("codex_hooks true/false/unknown", func(t *testing.T) {
		cases := []struct {
			name   string
			out    agent.ProbeOutput
			status agent.ProbeStatus
		}{
			{"enabled", agent.ProbeOutput{Stdout: "hooks stable true\n"}, agent.SupportedTrue},
			{"disabled", agent.ProbeOutput{Stdout: "hooks experimental false\n"}, agent.SupportedFalse},
			{"not listed", agent.ProbeOutput{Stdout: "other stable true\n"}, agent.SupportedFalse},
			{"subcommand failed", agent.ProbeOutput{ExitCode: 1, Err: exitErr}, agent.SupportedFalse},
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
				res := cache.ProbeDriver(t.Context(), drv, agent.ProbeCodexHooks, agent.ProbeRequest{Program: "codex"})
				if res.Status != tc.status {
					t.Fatalf("status = %v, want %v (detail=%q)", res.Status, tc.status, res.Detail)
				}
				// ProbeHookSupport must route directly to ProbeCodexHooks via GateHook.
				hookRes := cache.ProbeHookSupport(t.Context(), drv, "codex")
				if hookRes.ID != agent.ProbeCodexHooks || hookRes.Status != tc.status {
					t.Fatalf("ProbeHookSupport = %+v, want ID=%s Status=%v", hookRes, agent.ProbeCodexHooks, tc.status)
				}
			})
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
				appHelp:   agent.ProbeOutput{Stdout: "Usage: codex app-server"},
				rootHelp:  agent.ProbeOutput{Stdout: "--remote"},
				want:      agent.SupportedFalse,
				wantCalls: 1,
			},
			{
				name:      "app-server subcommand rejected",
				appHelp:   agent.ProbeOutput{ExitCode: 2, Err: exitErr},
				want:      agent.SupportedFalse,
				wantCalls: 1,
			},
			{
				name:      "missing --remote",
				appHelp:   agent.ProbeOutput{Stdout: "--listen"},
				rootHelp:  agent.ProbeOutput{Stdout: "Usage: codex [options]"},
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

		// Missing turn.step or non-zero exit -> SupportedFalse; timeout -> SupportedUnknown.
		for _, tc := range []struct {
			out  agent.ProbeOutput
			want agent.ProbeStatus
		}{
			{agent.ProbeOutput{Stdout: "plugin ok without event"}, agent.SupportedFalse},
			{agent.ProbeOutput{ExitCode: 1, Err: exitErr}, agent.SupportedFalse},
			{agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}, agent.SupportedUnknown},
		} {
			cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
				return tc.out
			}))
			res := cache.ProbeDriver(t.Context(), drv, agent.ProbeLiveReplies, agent.ProbeRequest{Program: "claude", ModDir: t.TempDir()})
			if res.Status != tc.want {
				t.Fatalf("out=%+v: status = %v, want %v", tc.out, res.Status, tc.want)
			}
		}
	})

	t.Run("settings_flag and hook support", func(t *testing.T) {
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
		if res := cache.ProbeHookSupport(t.Context(), drv, "claude"); res.Status != agent.SupportedTrue {
			t.Fatalf("ProbeHookSupport = %+v, want SupportedTrue", res)
		}
	})
}

func TestAgyDriverProbes(t *testing.T) {
	t.Parallel()

	drv := agy.New()
	exitErr := errors.New("exit status 1")

	t.Run("pretool_hooks and pretool_force_ask version thresholds and custom builds", func(t *testing.T) {
		cases := []struct {
			name        string
			out         agent.ProbeOutput
			wantStatus  agent.ProbeStatus
			wantVersion string
		}{
			{"exact minimum 1.5.25", agent.ProbeOutput{Stdout: "1.5.25\n"}, agent.SupportedTrue, "1.5.25"},
			{"newer patch 1.5.26", agent.ProbeOutput{Stdout: "agy v1.5.26 (release)\n"}, agent.SupportedTrue, "1.5.26"},
			{"newer minor 1.6.0", agent.ProbeOutput{Stdout: "1.6.0"}, agent.SupportedTrue, "1.6.0"},
			{"build metadata 1.5.25+local", agent.ProbeOutput{Stdout: "1.5.25+local"}, agent.SupportedTrue, "1.5.25"},
			{"older patch 1.5.24", agent.ProbeOutput{Stdout: "1.5.24\n"}, agent.SupportedFalse, "1.5.24"},
			{"prerelease 1.5.25-rc.1 < 1.5.25", agent.ProbeOutput{Stdout: "1.5.25-rc.1"}, agent.SupportedFalse, "1.5.25-rc.1"},
			{"older major 0.9.4", agent.ProbeOutput{Stdout: "agy 0.9.4"}, agent.SupportedFalse, "0.9.4"},
			{"unparseable dev build", agent.ProbeOutput{Stdout: "dev\n"}, agent.SupportedUnknown, ""},
			{"unparseable custom build", agent.ProbeOutput{Stdout: "agy custom-build (git-deadbeef)\n"}, agent.SupportedUnknown, ""},
			{"zero dev semver 0.0.0-dev", agent.ProbeOutput{Stdout: "0.0.0-dev\n"}, agent.SupportedUnknown, ""},
			{"non-zero exit", agent.ProbeOutput{ExitCode: 1, Err: exitErr}, agent.SupportedUnknown, ""},
			{"timeout", agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}, agent.SupportedUnknown, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
					if !slices.Equal(args, []string{"--version"}) {
						t.Fatalf("unexpected args %v", args)
					}
					return tc.out
				}))
				for _, probeID := range []string{agent.ProbePreToolHooks, agent.ProbePreToolForceAsk} {
					res := cache.ProbeDriver(t.Context(), drv, probeID, agent.ProbeRequest{Program: "agy"})
					if res.Status != tc.wantStatus || res.Version != tc.wantVersion {
						t.Errorf("%s: got (status=%v, ver=%q), want (status=%v, ver=%q) [detail=%q]",
							probeID, res.Status, res.Version, tc.wantStatus, tc.wantVersion, res.Detail)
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
		for _, id := range []string{agent.ProbePreToolHooks, agent.ProbePreToolForceAsk, agent.ProbeACP, agent.ProbeSettingsFlag, agent.ProbeMCPURLKey} {
			if byID[id].Status != agent.SupportedTrue {
				t.Errorf("%s status = %v, want SupportedTrue (detail=%q)", id, byID[id].Status, byID[id].Detail)
			}
		}
		if got := byID[agent.ProbeMCPURLKey].Metadata["key"]; got != "serverUrl" {
			t.Fatalf("mcp_url_key metadata key = %q, want %q", got, "serverUrl")
		}

		// Older agy without acp subcommand returns non-zero exit -> SupportedFalse.
		noACP := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
			return agent.ProbeOutput{Stderr: "unknown subcommand: acp", ExitCode: 2, Err: exitErr}
		}))
		if res := noACP.ProbeDriver(t.Context(), drv, agent.ProbeACP, agent.ProbeRequest{Program: "agy"}); res.Status != agent.SupportedFalse {
			t.Fatalf("older agy ProbeACP = %+v, want SupportedFalse", res)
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
}

func TestProbeCacheBinaryStatInvalidation(t *testing.T) {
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

	// 3. Same file size, different mtime -> cache MUST invalidate immediately.
	writeScript(bin, "#!/bin/sh\necho 1.5.25\n", t0.Add(2*time.Second))
	r3 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r3.Status != agent.SupportedTrue || r3.Version != "1.5.25" || r3.Cached {
		t.Fatalf("after mtime upgrade = %+v, want SupportedTrue uncached", r3)
	}

	// 4. Same mtime, different file size -> cache MUST invalidate immediately.
	writeScript(bin, "#!/bin/sh\necho custom-dev-build-xyz\n", t0.Add(2*time.Second))
	r4 := cache.ProbeDriver(t.Context(), drv, agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if r4.Status != agent.SupportedUnknown || r4.Cached {
		t.Fatalf("after size change to custom build = %+v, want SupportedUnknown uncached", r4)
	}

	// 5. Symlink repointing (Homebrew / standalone current symlink upgrade).
	v1 := filepath.Join(dir, "codex-old")
	v2 := filepath.Join(dir, "codex-new")
	link := filepath.Join(dir, "codex")
	writeScript(v1, "#!/bin/sh\nif [ \"$1\" = \"app-server\" ]; then exit 1; fi\necho 'codex help'\n", t0)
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

	// Next call with live context must re-run (canceled result was not cached).
	resOK := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
	if resOK.Status != agent.SupportedTrue || resOK.Cached {
		t.Fatalf("post-cancel probe = %+v, want SupportedTrue uncached", resOK)
	}
	if calls.Load() != 2 {
		t.Fatalf("runner calls = %d, want 2", calls.Load())
	}

	// Parallel callers reading cached results & mutating Metadata must be race-free.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbeMCPURLKey, agent.ProbeRequest{Program: bin})
			if r.Metadata["key"] != "serverUrl" {
				t.Errorf("metadata key = %q, want serverUrl", r.Metadata["key"])
			}
			r.Metadata["key"] = "mutated-by-caller"
			_ = cache.ProbeDriver(t.Context(), agy.New(), agent.ProbePreToolHooks, agent.ProbeRequest{Program: bin})
		}()
	}
	wg.Wait()
	if check := cache.ProbeDriver(t.Context(), agy.New(), agent.ProbeMCPURLKey, agent.ProbeRequest{Program: bin}); check.Metadata["key"] != "serverUrl" {
		t.Fatalf("cache metadata polluted by caller mutation: %+v", check.Metadata)
	}
}

func TestProbeCacheTransientTimeoutNotCachedAndRealSubprocessTimeout(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "fake-codex")
	if err := os.WriteFile(bin, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. ProbeDriver must not cache a transient per-probe timeout even when the
	// caller context is still alive, whereas deterministic SupportedUnknown IS cached.
	var calls atomic.Int32
	cache := agent.NewProbeCacheWithRunner(agent.ProbeRunnerFunc(func(_ context.Context, _ string, _ []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		switch calls.Add(1) {
		case 1:
			return agent.ProbeOutput{ExitCode: -1, Err: context.DeadlineExceeded}
		default:
			return agent.ProbeOutput{Stdout: "hooks  beta  true\n"}
		}
	}))
	r1 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r1.Status != agent.SupportedUnknown || r1.Cached {
		t.Fatalf("first call on timeout = %+v, want SupportedUnknown uncached", r1)
	}
	r2 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r2.Status != agent.SupportedTrue || r2.Cached {
		t.Fatalf("second call after transient timeout = %+v, want SupportedTrue uncached", r2)
	}
	r3 := cache.ProbeDriver(t.Context(), codex.New(), agent.ProbeCodexHooks, agent.ProbeRequest{Program: bin})
	if r3.Status != agent.SupportedTrue || !r3.Cached {
		t.Fatalf("third call = %+v, want SupportedTrue cached", r3)
	}
	if calls.Load() != 2 {
		t.Fatalf("runner calls = %d, want 2", calls.Load())
	}

	// 2. ResolveBinary must ignore directories (Known == false).
	dirBin := t.TempDir()
	if id := agent.ResolveBinary(dirBin); id.Known {
		t.Fatalf("ResolveBinary(dir) = %+v, want Known=false", id)
	}
	if id := agent.ResolveBinary("nonexistent-mako-probe-binary-xyz"); id.Known {
		t.Fatalf("ResolveBinary(nonexistent bare name) = %+v, want Known=false", id)
	}

	// 3. Real subprocess timeout through defaultProbeRunner must classify as
	// StartOrTimeout() == true -> SupportedUnknown (never SupportedFalse) and
	// must not poison ProbeCache.
	if runtime.GOOS == "windows" {
		return
	}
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
		if out.Err == nil && strings.Contains(out.Combined(), "--listen") {
			return agent.ProbeResult{Status: agent.SupportedTrue}
		}
		return agent.ProbeResult{Status: agent.SupportedFalse}
	}
	first := realCache.ProbeCommand(t.Context(), "real-timeout", script, nil, 150*time.Millisecond, eval)
	if first.Status != agent.SupportedUnknown || first.Cached {
		t.Fatalf("real subprocess timeout = %+v, want SupportedUnknown uncached", first)
	}
	// Flip the external marker without modifying script's (ModTime, Size): if
	// the transient timeout had been cached, the second call would return a hit.
	if err := os.WriteFile(marker, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := realCache.ProbeCommand(t.Context(), "real-timeout", script, nil, 2*time.Second, eval)
	if second.Status != agent.SupportedTrue || second.Cached {
		t.Fatalf("retry after real timeout = %+v, want SupportedTrue uncached", second)
	}
	third := realCache.ProbeCommand(t.Context(), "real-timeout", script, nil, 2*time.Second, eval)
	if third.Status != agent.SupportedTrue || !third.Cached {
		t.Fatalf("cached after recovery = %+v, want SupportedTrue cached", third)
	}
}
