package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestCodexBridgeDisconnectRefreshesDynamicCapsAndFastMode verifies that when a
// Codex app-server bridge disconnects while its PTY session remains alive,
// runCodexBridge's defer clears CapGoal and Controls.FastMode atomically under
// one session lock and emits a SINGLE Session.Changed() wakeup whose very first
// observed snapshot already has both CapGoal == 0 and Controls.FastMode == false.
func TestCodexBridgeDisconnectRefreshesDynamicCapsAndFastMode(t *testing.T) {
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	var changeCount atomic.Int32
	s, err := session.Start(session.Spec{
		ID:       "codex-disconnect-caps",
		NodeID:   "test-node",
		Agent:    "codex",
		Project:  t.TempDir(),
		Command:  testSleepCommand(),
		Cols:     80,
		Rows:     24,
		OnChange: func() { changeCount.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-live-caps", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	// Seed dynamic caps as when the live bridge is attached.
	d.refreshSessionDynamicCaps(s)
	info := s.Info()
	if info.GetCaps()&protocol.CapGoal == 0 {
		t.Fatalf("expected CapGoal while Codex bridge is live, got caps=%#x", info.GetCaps())
	}
	if !info.GetControls().GetFastMode() {
		t.Fatalf("expected Controls.FastMode=true while Codex bridge is live")
	}

	beforeChanges := changeCount.Load()
	changed := s.Changed()
	// Simulate unexpected app-server crash/disconnect while PTY stays running.
	_ = client.Close()

	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("Session.Changed() did not wake after Codex bridge disconnect")
	}

	// On the VERY FIRST wakeup, BOTH CapGoal and Controls.FastMode must already
	// be cleared coherently (zero two-step window).
	first := s.Info()
	if first.GetState() != protocol.StateRunning {
		t.Fatalf("state on first wakeup = %v, want StateRunning", first.GetState())
	}
	if first.GetCaps()&protocol.CapGoal != 0 {
		t.Fatalf("CapGoal was still set (%#x) on the VERY FIRST wakeup after bridge disconnect", first.GetCaps())
	}
	if first.GetControls().GetFastMode() {
		t.Fatal("Controls.FastMode was still true on the VERY FIRST wakeup after bridge disconnect")
	}

	waitFor(t, "crashed bridge removed from map", func() bool {
		return d.codexBridge(s.ID()) == nil
	})
	if got := changeCount.Load() - beforeChanges; got != 1 {
		t.Fatalf("OnChange wakeups on Codex bridge demotion = %d, want exactly 1", got)
	}
}

// TestCodexBridgeTeardownDoesNotClobberNewerBridgeOrOMPRPC verifies:
//  1. If a newer Codex bridge b2 replaces b1 before b1's teardown refresh runs,
//     b1 never clears b2's Controls.FastMode or CapGoal.
//  2. Calling refreshSessionDynamicCaps on an OMP RPC session never disturbs
//     OMP RPC's independently managed SetFastModeSupported(true).
func TestCodexBridgeTeardownDoesNotClobberNewerBridgeOrOMPRPC(t *testing.T) {
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
		}
	})
	c1, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		_ = c1.Close()
		t.Fatal(err)
	}

	s, err := session.Start(session.Spec{
		ID:      "codex-no-clobber",
		NodeID:  "test-node",
		Agent:   "codex",
		Project: t.TempDir(),
		Command: testSleepCommand(),
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)

	b1 := codexbridge.NewBridge(t.Context(), s.ID(), c1, nil, nil, nil)
	b1.SetThread("th-1", true)
	d.attachCodexBridge(s, b1)
	defer b1.Close()
	d.refreshSessionDynamicCaps(s)

	// Hold d.dynCapsMu so b1's runCodexBridge defer removes b1 from d.codexBridges
	// and then pauses waiting to enter refreshSessionDynamicCapsWithCodexDemote.
	d.dynCapsMu.Lock()
	_ = c1.Close()
	waitFor(t, "b1 removed from d.codexBridges", func() bool {
		return d.codexBridge(s.ID()) == nil
	})

	// Attach newer bridge b2 while b1's teardown refresh is still pending!
	b2 := codexbridge.NewBridge(t.Context(), s.ID(), c2, nil, nil, nil)
	b2.SetThread("th-2", true)
	d.attachCodexBridge(s, b2)
	defer b2.Close()

	// Release d.dynCapsMu so b1's pending teardown refresh executes against the
	// live b2 entry; it MUST preserve b2's FastModeSupported and CapGoal.
	d.dynCapsMu.Unlock()
	d.refreshSessionDynamicCaps(s)

	cur := s.Info()
	if !cur.GetControls().GetFastMode() {
		t.Fatal("stale b1 teardown clobbered newer bridge b2's Controls.FastMode")
	}
	if cur.GetCaps()&protocol.CapGoal == 0 {
		t.Fatalf("stale b1 teardown clobbered newer bridge b2's CapGoal: caps=%#x", cur.GetCaps())
	}

	// Verify refreshSessionDynamicCaps does not disturb OMP RPC's FastModeSupported.
	ompSess, err := session.StartHeadless(session.Spec{
		ID:            "omp-fast-untouched",
		NodeID:        "test-node",
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Project:       t.TempDir(),
		Caps:          ompRPCCaps,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ompSess.ExitHeadless(0)
	d.sessions.add(ompSess)
	ompSess.SetFastModeSupported(true)
	d.refreshSessionDynamicCaps(ompSess)
	if !ompSess.Info().GetControls().GetFastMode() {
		t.Fatal("refreshSessionDynamicCaps cleared OMP RPC Controls.FastMode")
	}
	if ompSess.Info().GetCaps()&protocol.CapGoal == 0 {
		t.Fatalf("OMP RPC missing CapGoal after refresh: caps=%#x", ompSess.Info().GetCaps())
	}
}

// TestForceRestartCodexBridgeReleasesOldTaskEpochWhenClosedMidRestart moved to
// internal/app/daemon/codexbridge/bridge_test.go alongside the bridge runtime.

// TestDaemonProbesInvalidateOnBinaryUpgrade verifies that daemon runtime probe
// helpers (supportsCodexAppServer, probeHookSupport, withOptionalFlag) share
// d.probes, forward launch.Env, and immediately pick up upgraded CLI binaries on disk.
func TestDaemonProbesInvalidateOnBinaryUpgrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake binaries")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	writeBin := func(body string, mt time.Time) {
		t.Helper()
		if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(bin, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	entry, ok := agentreg.Lookup("codex")
	if !ok {
		t.Fatal("codex driver not registered")
	}
	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Old codex binary: no app-server, hooks disabled, no --no-daemon.
	writeBin(`#!/bin/sh
case "$1" in
  features) echo "hooks experimental false"; exit 0 ;;
  app-server) exit 1 ;;
  --help) echo "codex basic help"; exit 0 ;;
esac
`, t0)

	checkBin := func(env map[string]string) launchgate.CheckedLaunch {
		return mustCheckTestLaunch(t, d, "codex", dir, agentspec.Launch{Command: []string{bin}, Env: env})
	}
	if d.supportsCodexAppServer(t.Context(), checkBin(nil), bin) {
		t.Fatal("old codex unexpectedly reported app-server support")
	}
	if d.probeHookSupport(t.Context(), []string{bin}, nil, entry.Driver).Status.Supported() {
		t.Fatal("old codex unexpectedly reported hook support")
	}
	if got := d.withOptionalFlag(t.Context(), []string{bin}, nil, "--no-daemon"); len(got) != 1 {
		t.Fatalf("old codex withOptionalFlag = %v, want no flag appended", got)
	}

	// Upgrade codex binary in place: app-server (gated on forwarded env, rejecting
	// leaked session-scoped Mako tokens) + hooks + --no-daemon enabled.
	appServerHits := filepath.Join(dir, "appserver.hits")
	writeBin(`#!/bin/sh
case "$1" in
  features) echo "hooks stable true"; exit 0 ;;
  app-server)
    if [ -n "${AGENT_MAKO_SESSION:-}" ] || [ -n "${MAKO_MCP_TOKEN_CANARY:-}" ]; then
      echo "leaked session env" >&2
      exit 99
    fi
    if [ "${MAKO_PROBE_ENV_CHECK:-}" = "ok" ]; then
      echo x >> "`+appServerHits+`"
      echo "Usage: codex app-server --listen <addr>"
      exit 0
    fi
    exit 1
    ;;
  --help) echo "Usage: codex --remote <addr> --no-daemon"; exit 0 ;;
esac
`, t0.Add(time.Second))

	if d.supportsCodexAppServer(t.Context(), checkBin(nil), bin) {
		t.Fatal("upgraded codex without forwarded env unexpectedly reported app-server support")
	}
	if !d.supportsCodexAppServer(t.Context(), checkBin(map[string]string{
		"MAKO_PROBE_ENV_CHECK":  "ok",
		"AGENT_MAKO_SESSION":    "sess-1",
		"MAKO_MCP_TOKEN_CANARY": "secret-token-1",
	}), bin) {
		t.Fatal("upgraded codex with forwarded launch.Env failed supportsCodexAppServer probe")
	}
	if !d.supportsCodexAppServer(t.Context(), checkBin(map[string]string{
		"MAKO_PROBE_ENV_CHECK":  "ok",
		"AGENT_MAKO_SESSION":    "sess-2",
		"MAKO_MCP_TOKEN_CANARY": "secret-token-2",
	}), bin) {
		t.Fatal("upgraded codex second session failed supportsCodexAppServer probe")
	}
	if rawHits, err := os.ReadFile(appServerHits); err != nil {
		t.Fatalf("read app-server probe hit counter: %v", err)
	} else if lines := len(strings.Split(strings.TrimSpace(string(rawHits)), "\n")); lines != 1 {
		t.Fatalf("app-server probe ran %d times across distinct session tokens, want 1 (cache hit)", lines)
	}
	if !d.probeHookSupport(t.Context(), []string{bin}, nil, entry.Driver).Status.Supported() {
		t.Fatal("upgraded codex failed probeHookSupport probe")
	}
	if got := d.withOptionalFlag(t.Context(), []string{bin}, nil, "--no-daemon"); len(got) != 2 || got[1] != "--no-daemon" {
		t.Fatalf("upgraded codex withOptionalFlag = %v, want --no-daemon appended", got)
	}
}
