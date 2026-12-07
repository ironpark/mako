package daemon

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/agent/policy"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type probeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *probeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *probeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeFakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func newShortRunDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestProbeStartSessionAgyPreToolFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake binaries")
	}

	goodHookBin := writeHookProgram(t)

	newTestDaemon := func(t *testing.T, agyBin, agyHome string, withDenyRule bool) (*Daemon, string, *probeLogBuffer) {
		t.Helper()
		var logs probeLogBuffer
		cfg := &config.Config{
			NodeID: "node",
			Agents: map[string]agentspec.Agent{
				"agy": {
					Command: []string{agyBin},
					Env:     map[string]string{"HOME": agyHome},
				},
			},
		}
		d := New(cfg, slog.New(slog.NewTextHandler(&logs, nil)))
		d.dir = t.TempDir()
		d.ctx = t.Context()
		d.mcp = nil
		d.hookBinary = goodHookBin
		if err := d.loadSessions(d.dir); err != nil {
			t.Fatal(err)
		}
		if err := d.projectAgents.messages.load(d.dir); err != nil {
			t.Fatal(err)
		}
		runDir := newShortRunDir(t, "mako-probe-sess-")
		d.listenHooks(t.Context(), runDir)
		t.Cleanup(d.sessions.closeAll)

		proj := t.TempDir()
		if withDenyRule {
			if err := policy.SaveRules(d.dir, []policy.Rule{
				{ID: "deny-rm", Enabled: true, Action: policy.ActionDeny, Agents: []string{"agy"}, Tool: "Bash", Pattern: "rm *"},
			}); err != nil {
				t.Fatal(err)
			}
		}
		return d, proj, &logs
	}

	t.Run("agy_1.5.24_fails_closed_unsupported", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "agy 1.5.24"; exit 0; fi
exec sleep 60
`)
		d, proj, logs := newTestDaemon(t, bin, t.TempDir(), true)
		_, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agy", Project: proj})
		if err == nil {
			t.Fatal("expected startSession to fail closed for agy 1.5.24 under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "unsupported") || !strings.Contains(msg, "1.5.24") || !strings.Contains(msg, "active deny policy") {
			t.Fatalf("unexpected error = %q, want unsupported + 1.5.24 + active deny policy", msg)
		}
		if strings.Contains(msg, "inconclusive") {
			t.Fatalf("error %q should distinguish SupportedFalse from SupportedUnknown", msg)
		}
		if logOut := logs.String(); !strings.Contains(logOut, "status=false") || !strings.Contains(logOut, "1.5.24") {
			t.Fatalf("structured log missing status=false / version detail: %s", logOut)
		}
	})

	t.Run("agy_broken_nonzero_fails_closed_inconclusive", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "fatal crash" >&2; exit 2; fi
exec sleep 60
`)
		d, proj, logs := newTestDaemon(t, bin, t.TempDir(), true)
		_, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agy", Project: proj})
		if err == nil {
			t.Fatal("expected startSession to fail closed for broken agy under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "probe inconclusive/timed out") || !strings.Contains(msg, "active deny policy") {
			t.Fatalf("unexpected error = %q, want probe inconclusive/timed out + active deny policy", msg)
		}
		if strings.Contains(msg, "unsupported") {
			t.Fatalf("error %q should distinguish SupportedUnknown from SupportedFalse", msg)
		}
		if logOut := logs.String(); !strings.Contains(logOut, "status=unknown") {
			t.Fatalf("structured log missing status=unknown: %s", logOut)
		}
	})

	t.Run("agy_unparseable_version_fails_closed_inconclusive", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "agy custom-dev-build"; exit 0; fi
exec sleep 60
`)
		d, proj, _ := newTestDaemon(t, bin, t.TempDir(), true)
		_, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agy", Project: proj})
		if err == nil {
			t.Fatal("expected startSession to fail closed for unparseable agy version under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "probe inconclusive/timed out") || !strings.Contains(msg, "unparseable") {
			t.Fatalf("unexpected error = %q, want probe inconclusive/timed out + unparseable", msg)
		}
	})

	t.Run("agy_timeout_fails_closed_inconclusive", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then sleep 10; exit 0; fi
exec sleep 60
`)
		d, proj, logs := newTestDaemon(t, bin, t.TempDir(), true)
		ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
		defer cancel()
		_, err := d.openSession(ctx, &protocol.OpenSession{Agent: "agy", Project: proj})
		if err == nil {
			t.Fatal("expected startSession to fail closed when agy --version times out under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "probe inconclusive/timed out") {
			t.Fatalf("unexpected error = %q, want probe inconclusive/timed out", msg)
		}
		if logOut := logs.String(); !strings.Contains(logOut, "status=unknown") {
			t.Fatalf("structured log missing status=unknown: %s", logOut)
		}
	})

	t.Run("agy_1.5.25_succeeds_with_hooks", func(t *testing.T) {
		agyHome := t.TempDir()
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "agy 1.5.25"; exit 0; fi
exec sleep 60
`)
		d, proj, _ := newTestDaemon(t, bin, agyHome, true)
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agy", Project: proj})
		if err != nil {
			t.Fatalf("agy 1.5.25 openSession failed: %v", err)
		}
		defer s.Close()
		hooksPath := filepath.Join(agyHome, ".gemini", "config", "hooks.json")
		if _, err := os.Stat(hooksPath); err != nil {
			t.Fatalf("expected agy hooks.json to be installed at %s: %v", hooksPath, err)
		}
	})

	t.Run("agy_1.5.24_succeeds_without_deny_rules_and_skips_hooks", func(t *testing.T) {
		agyHome := t.TempDir()
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "agy 1.5.24"; exit 0; fi
exec sleep 60
`)
		d, proj, logs := newTestDaemon(t, bin, agyHome, false)
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agy", Project: proj})
		if err != nil {
			t.Fatalf("agy 1.5.24 openSession without deny rules failed: %v", err)
		}
		defer s.Close()
		hooksPath := filepath.Join(agyHome, ".gemini", "config", "hooks.json")
		if _, err := os.Stat(hooksPath); !os.IsNotExist(err) {
			t.Fatalf("expected hooks.json not to be installed for unsupported agy 1.5.24, stat err=%v", err)
		}
		if logOut := logs.String(); !strings.Contains(logOut, "status=false") {
			t.Fatalf("expected structured status=false warning log, got: %s", logOut)
		}
	})
}

func TestProbeOneshotAgyPreToolFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake binaries")
	}

	goodHookBin := writeHookProgram(t)

	newOneShotDaemon := func(t *testing.T, agyBin string) (*Daemon, string) {
		t.Helper()
		d := New(&config.Config{
			NodeID: "node",
			Agents: map[string]agentspec.Agent{
				"agy": {
					Command: []string{agyBin},
					Env:     map[string]string{"HOME": t.TempDir()},
				},
			},
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.dir = t.TempDir()
		d.hookBinary = goodHookBin
		runDir := newShortRunDir(t, "mako-probe-os-")
		d.listenHooks(t.Context(), runDir)

		proj := t.TempDir()
		if err := policy.SaveRules(d.dir, []policy.Rule{
			{ID: "deny-rm", Enabled: true, Action: policy.ActionDeny, Agents: []string{"agy"}, Tool: "Bash", Pattern: "rm *"},
		}); err != nil {
			t.Fatal(err)
		}
		return d, proj
	}

	assertCleanedUp := func(t *testing.T, d *Daemon) {
		t.Helper()
		d.oneShotHooksMu.Lock()
		remaining := len(d.oneShotHooks)
		d.oneShotHooksMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected 0 remaining oneShotHooks, got %d", remaining)
		}
	}

	t.Run("agy_1.5.24_fails_closed_unsupported", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "agy 1.5.24"; exit 0; fi
printf 'done\n'
`)
		d, proj := newOneShotDaemon(t, bin)
		_, err := d.runAgentPromptWith(t.Context(), &protocol.RunAgentPrompt{
			Agent: "agy", Prompt: "hello", Project: proj,
		}, oneShotOptions{skipTemplateGate: true})
		if err == nil {
			t.Fatal("expected oneshot to fail closed for agy 1.5.24 under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "unsupported") || !strings.Contains(msg, "1.5.24") || !strings.Contains(msg, "active deny policy") {
			t.Fatalf("unexpected error = %q, want unsupported + 1.5.24 + active deny policy", msg)
		}
		assertCleanedUp(t, d)
	})

	t.Run("agy_broken_fails_closed_inconclusive", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "crash" >&2; exit 2; fi
printf 'done\n'
`)
		d, proj := newOneShotDaemon(t, bin)
		_, err := d.runAgentPromptWith(t.Context(), &protocol.RunAgentPrompt{
			Agent: "agy", Prompt: "hello", Project: proj,
		}, oneShotOptions{skipTemplateGate: true})
		if err == nil {
			t.Fatal("expected oneshot to fail closed for broken agy under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "probe inconclusive/timed out") || !strings.Contains(msg, "active deny policy") {
			t.Fatalf("unexpected error = %q, want probe inconclusive/timed out + active deny policy", msg)
		}
		assertCleanedUp(t, d)
	})

	t.Run("agy_unparseable_fails_closed_inconclusive", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "unversioned-build"; exit 0; fi
printf 'done\n'
`)
		d, proj := newOneShotDaemon(t, bin)
		_, err := d.runAgentPromptWith(t.Context(), &protocol.RunAgentPrompt{
			Agent: "agy", Prompt: "hello", Project: proj,
		}, oneShotOptions{skipTemplateGate: true})
		if err == nil {
			t.Fatal("expected oneshot to fail closed for unparseable agy version under active deny rule")
		}
		msg := err.Error()
		if !strings.Contains(msg, "probe inconclusive/timed out") || !strings.Contains(msg, "unparseable") {
			t.Fatalf("unexpected error = %q, want probe inconclusive/timed out + unparseable", msg)
		}
		assertCleanedUp(t, d)
	})

	t.Run("agy_1.5.25_succeeds", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "agy", `#!/bin/sh
if [ "$1" = "--version" ]; then echo "agy 1.5.25"; exit 0; fi
printf 'done\n'
`)
		d, proj := newOneShotDaemon(t, bin)
		res, err := d.runAgentPromptWith(t.Context(), &protocol.RunAgentPrompt{
			Agent: "agy", Prompt: "hello", Project: proj,
		}, oneShotOptions{skipTemplateGate: true})
		if err != nil {
			t.Fatalf("agy 1.5.25 oneshot failed: %v", err)
		}
		if res.GetOutput() != "done" {
			t.Fatalf("oneshot output = %q, want done", res.GetOutput())
		}
		assertCleanedUp(t, d)
	})
}

func TestProbeLaunchEnvForwarding(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake binaries")
	}

	t.Run("probeHookSupport_forwards_PATH_and_CODEX_HOME_and_strips_session_secrets", func(t *testing.T) {
		entry, ok := agentreg.Lookup("codex")
		if !ok {
			t.Fatal("codex driver not registered")
		}
		binDir := t.TempDir()
		codexHome := t.TempDir()
		cfgPath := filepath.Join(codexHome, "config.toml")
		leakLog := filepath.Join(t.TempDir(), "leaked.txt")

		writeFakeScript(t, binDir, "codex", `#!/bin/sh
if [ -n "$MAKO_SESSION" ] || [ -n "$MAKO_AGENT_MCP_TOKEN" ]; then
  echo "LEAKED:$MAKO_SESSION:$MAKO_AGENT_MCP_TOKEN" > "`+leakLog+`"
fi
if [ "$1" = "features" ] && [ "$2" = "list" ]; then
  if [ -n "$CODEX_HOME" ] && grep -q 'codex_hooks = true' "$CODEX_HOME/config.toml" 2>/dev/null; then
    echo "hooks stable true"
  else
    echo "hooks experimental false"
  fi
  exit 0
fi
exit 1
`)
		if err := os.WriteFile(cfgPath, []byte("codex_hooks = false\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		basePath := binDir + string(os.PathListSeparator) + os.Getenv("PATH")

		// 1. Bare "codex" resolves through launch.Env PATH and reads CODEX_HOME/config.toml (false).
		resFalse := d.probeHookSupport(t.Context(), []string{"codex"}, map[string]string{
			"PATH":                 basePath,
			"CODEX_HOME":           codexHome,
			"MAKO_SESSION":         "sess-1",
			"MAKO_AGENT_MCP_TOKEN": "secret-token-1",
		}, entry.Driver)
		if resFalse.Status != agent.SupportedFalse {
			t.Fatalf("codex_hooks=false status = %v (%s), want SupportedFalse", resFalse.Status, resFalse.Detail)
		}
		if leaked, err := os.ReadFile(leakLog); err == nil {
			t.Fatalf("probe subprocess received session-scoped env vars: %q", string(leaked))
		}

		// 2. Second call with a DIFFERENT MAKO_SESSION hits the cache because session vars are stripped.
		resCached := d.probeHookSupport(t.Context(), []string{"codex"}, map[string]string{
			"PATH":                 basePath,
			"CODEX_HOME":           codexHome,
			"MAKO_SESSION":         "sess-2",
			"MAKO_AGENT_MCP_TOKEN": "secret-token-2",
		}, entry.Driver)
		if resCached.Status != agent.SupportedFalse || !resCached.Cached {
			t.Fatalf("second session probe = %+v, want SupportedFalse Cached=true", resCached)
		}

		// 3. Flipping CODEX_HOME/config.toml invalidates cache and returns SupportedTrue.
		t1 := time.Now().Add(2 * time.Second)
		if err := os.WriteFile(cfgPath, []byte("codex_hooks = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(cfgPath, t1, t1)

		resTrue := d.probeHookSupport(t.Context(), []string{"codex"}, map[string]string{
			"PATH":       basePath,
			"CODEX_HOME": codexHome,
		}, entry.Driver)
		if resTrue.Status != agent.SupportedTrue {
			t.Fatalf("codex_hooks=true status = %v (%s), want SupportedTrue", resTrue.Status, resTrue.Detail)
		}
	})

	t.Run("withOptionalFlag_forwards_PATH", func(t *testing.T) {
		binDir := t.TempDir()
		writeFakeScript(t, binDir, "mako-test-flag-cli", `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "Usage: mako-test-flag-cli [--no-daemon]"
  exit 0
fi
exit 1
`)
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))

		// Without custom PATH, binary is not found -> flag is NOT added.
		if got := d.withOptionalFlag(t.Context(), []string{"mako-test-flag-cli"}, nil, "--no-daemon"); len(got) != 1 {
			t.Fatalf("without custom PATH got %v, want [--no-daemon omitted]", got)
		}

		// With custom PATH in launch.Env, binary is resolved and flag IS added.
		customEnv := map[string]string{"PATH": binDir + string(os.PathListSeparator) + os.Getenv("PATH")}
		got := d.withOptionalFlag(t.Context(), []string{"mako-test-flag-cli"}, customEnv, "--no-daemon")
		if len(got) != 2 || got[1] != "--no-daemon" {
			t.Fatalf("with custom PATH got %v, want [mako-test-flag-cli --no-daemon]", got)
		}
	})

	t.Run("withLive_forwards_launch_Env_and_strips_session_secrets", func(t *testing.T) {
		binDir := t.TempDir()
		wantCfgDir := filepath.Join(t.TempDir(), "claude-cfg")
		leakLog := filepath.Join(t.TempDir(), "live-leaked.txt")

		writeFakeScript(t, binDir, "claude", `#!/bin/sh
if [ -n "$MAKO_SESSION" ] || [ -n "$MAKO_AGENT_MCP_TOKEN" ]; then
  echo "LEAKED:$MAKO_SESSION:$MAKO_AGENT_MCP_TOKEN" > "`+leakLog+`"
fi
if [ "$1" = "plugin" ] && [ "$2" = "validate" ]; then
  if [ "$CLAUDE_CONFIG_DIR" = "`+wantCfgDir+`" ]; then
    echo "validated hook turn.step"
    exit 0
  fi
  echo "validation failed: wrong CLAUDE_CONFIG_DIR" >&2
  exit 1
fi
exit 1
`)
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.dir = t.TempDir()
		runDir := newShortRunDir(t, "mako-live-env-")
		if err := ensureTokenDir(runDir, liveTokenDir); err != nil {
			t.Fatal(err)
		}
		d.liveRun = runDir
		d.liveSocket = filepath.Join(runDir, "live.sock")

		basePath := binDir + string(os.PathListSeparator) + os.Getenv("PATH")

		// Wrong CLAUDE_CONFIG_DIR -> probe returns SupportedFalse -> live replies NOT attached.
		badLaunch := &agent.Launch{
			Command: []string{"claude"},
			Env: map[string]string{
				"PATH":              basePath,
				"CLAUDE_CONFIG_DIR": filepath.Join(t.TempDir(), "other"),
			},
		}
		d.withLive(t.Context(), badLaunch, "claude", "sess-bad")
		if badLaunch.Env[agent.LiveSocketEnv] != "" {
			t.Fatalf("expected withLive to skip live replies when CLAUDE_CONFIG_DIR fails validation, got %v", badLaunch.Env)
		}

		// Matching CLAUDE_CONFIG_DIR + PATH forwarded from launch.Env -> live replies attached!
		goodLaunch := &agent.Launch{
			Command: []string{"claude"},
			Env: map[string]string{
				"PATH":                 basePath,
				"CLAUDE_CONFIG_DIR":    wantCfgDir,
				"MAKO_SESSION":         "sess-good",
				"MAKO_AGENT_MCP_TOKEN": "secret-live-token",
			},
		}
		d.withLive(t.Context(), goodLaunch, "claude", "sess-good")
		if goodLaunch.Env[agent.LiveSocketEnv] != d.liveSocket {
			t.Fatalf("expected withLive to attach live replies when launch.Env forwards PATH+CLAUDE_CONFIG_DIR, got cmd=%v env=%v", goodLaunch.Command, goodLaunch.Env)
		}
		if leaked, err := os.ReadFile(leakLog); err == nil {
			t.Fatalf("live probe subprocess received session-scoped env vars: %q", string(leaked))
		}
	})
}

func TestHookBinarySupportsPreToolTriState(t *testing.T) {
	t.Run("empty_hook_binary_returns_SupportedFalse", func(t *testing.T) {
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = ""
		res := d.hookBinarySupportsPreTool(t.Context())
		if res.Status != agent.SupportedFalse {
			t.Fatalf("empty hookBinary status = %v, want SupportedFalse", res.Status)
		}
	})

	if runtime.GOOS == "windows" {
		return
	}

	t.Run("compatible_helper_returns_SupportedTrue", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "mako-helper", `#!/bin/sh
if [ "$1" = "`+hookArg+`" ] && [ "$2" = "`+helper.PreToolProbeFlag+`" ]; then
  echo "`+helper.PreToolProbeReply+`"
  exit 0
fi
exit 1
`)
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = bin
		res := d.hookBinarySupportsPreTool(t.Context())
		if res.Status != agent.SupportedTrue {
			t.Fatalf("compatible helper status = %v (%s), want SupportedTrue", res.Status, res.Detail)
		}
	})

	t.Run("old_helper_exit0_empty_returns_SupportedFalse", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "mako-helper", "#!/bin/sh\nexit 0\n")
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = bin
		res := d.hookBinarySupportsPreTool(t.Context())
		if res.Status != agent.SupportedFalse || !strings.Contains(res.Detail, "PreTool") {
			t.Fatalf("old helper status = %+v, want SupportedFalse with PreTool detail", res)
		}
	})

	t.Run("helper_unknown_flag_error_returns_SupportedFalse", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "mako-helper", "#!/bin/sh\necho 'flag provided but not defined: --probe-pretool' >&2\nexit 2\n")
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = bin
		res := d.hookBinarySupportsPreTool(t.Context())
		if res.Status != agent.SupportedFalse {
			t.Fatalf("unknown-flag helper status = %+v, want SupportedFalse", res)
		}
	})

	t.Run("unexpected_nonzero_exit_returns_SupportedUnknown_and_not_cached", func(t *testing.T) {
		binDir := t.TempDir()
		bin := writeFakeScript(t, binDir, "mako-helper", "#!/bin/sh\necho 'transient io error' >&2\nexit 1\n")
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = bin

		res1 := d.hookBinarySupportsPreTool(t.Context())
		if res1.Status != agent.SupportedUnknown {
			t.Fatalf("unexpected non-zero status = %+v, want SupportedUnknown", res1)
		}
		res2 := d.hookBinarySupportsPreTool(t.Context())
		if res2.Status != agent.SupportedUnknown || res2.Cached {
			t.Fatalf("second unexpected non-zero status = %+v, want uncached SupportedUnknown", res2)
		}
	})

	t.Run("signal_killed_returns_SupportedUnknown_and_not_cached", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "mako-helper", "#!/bin/sh\nkill -9 $$\n")
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = bin

		res := d.hookBinarySupportsPreTool(t.Context())
		if res.Status != agent.SupportedUnknown {
			t.Fatalf("signal-killed helper status = %+v, want SupportedUnknown", res)
		}
		res2 := d.hookBinarySupportsPreTool(t.Context())
		if res2.Cached {
			t.Fatalf("signal-killed SupportedUnknown must not be cached: %+v", res2)
		}
	})

	t.Run("timeout_returns_SupportedUnknown_and_not_cached", func(t *testing.T) {
		bin := writeFakeScript(t, t.TempDir(), "mako-helper", "#!/bin/sh\nsleep 10\n")
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = bin

		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		res := d.hookBinarySupportsPreTool(ctx)
		if res.Status != agent.SupportedUnknown {
			t.Fatalf("timeout helper status = %+v, want SupportedUnknown", res)
		}
	})

	t.Run("missing_binary_returns_SupportedUnknown", func(t *testing.T) {
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.hookBinary = filepath.Join(t.TempDir(), "does-not-exist")
		res := d.hookBinarySupportsPreTool(t.Context())
		if res.Status != agent.SupportedUnknown {
			t.Fatalf("missing binary status = %+v, want SupportedUnknown", res)
		}
	})
}
