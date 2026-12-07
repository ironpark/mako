package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestCodexBridgeDisconnectRefreshesDynamicCapsAndFastMode verifies that when a
// Codex app-server bridge disconnects while its PTY session remains alive,
// runCodexBridge's defer clears CapGoal and Controls.FastMode immediately and
// wakes Session.Changed().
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
	s, err := session.Start(session.Spec{
		ID:      "codex-disconnect-caps",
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

	b := newCodexBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.setThread("th-live-caps", true)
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

	changed := s.Changed()
	// Simulate unexpected app-server crash/disconnect while PTY stays running.
	_ = client.Close()

	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("Session.Changed() did not wake after Codex bridge disconnect")
	}

	waitFor(t, "CapGoal and Controls.FastMode did not clear after bridge disconnect", func() bool {
		cur := s.Info()
		return cur.GetState() == protocol.StateRunning &&
			cur.GetCaps()&protocol.CapGoal == 0 &&
			!cur.GetControls().GetFastMode()
	})
}

// TestForceRestartCodexBridgeReleasesOldTaskEpochWhenClosedMidRestart verifies
// that forceRestartCodexBridge does not leak its previous task-bridge epoch if
// the bridge closes (or advances epoch) between clearing b.taskEpoch and
// rebinding on the session.
func TestForceRestartCodexBridgeReleasesOldTaskEpochWhenClosedMidRestart(t *testing.T) {
	srv := startMockCodexWSServer(t, func(json.RawMessage, string, json.RawMessage, func(any)) {})
	client, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	s, err := session.Start(session.Spec{
		ID:      "codex-restart-epoch-release",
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

	s.SetConversation("th-epoch", "")
	b := newCodexBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.session = s
	oldEpoch := s.BindTaskBridge()
	b.mu.Lock()
	b.taskEpoch = oldEpoch
	b.mu.Unlock()

	// Report a bridge task under oldEpoch; log fallback must stay suppressed
	// while oldEpoch is bound.
	s.ReportBridgeTasks("th-epoch", oldEpoch, []*protocol.BackgroundTask{{Id: "bridge-1", Status: "running"}})
	s.ReportTasks("th-epoch", []*protocol.BackgroundTask{{Id: "log-1", Status: "running"}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "bridge-1" {
		t.Fatalf("tasks while bridge epoch bound = %+v, want [bridge-1]", got)
	}

	// Simulate b closing right after forceRestartCodexBridge drops b.mu
	// (triggered via restart failing after b is closed). Passing nil session
	// exercises the oldSess != nil && oldTaskEpoch != 0 release path directly.
	b.restartServer = func(context.Context, string) (*codexRestartOutcome, error) {
		b.Close()
		return nil, context.Canceled
	}
	_, _ = d.forceRestartCodexBridge(nil, b)

	// Old task epoch must be released so log task polling regains authority.
	s.ReportTasks("th-epoch", []*protocol.BackgroundTask{{Id: "log-after-release", Status: "running"}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-after-release" {
		t.Fatalf("tasks after oldTaskEpoch release = %+v, want [log-after-release]", got)
	}
}

// TestDaemonProbesInvalidateOnBinaryUpgrade verifies that daemon runtime probe
// helpers (supportsCodexAppServer, hasHookSupport, withOptionalFlag) share
// d.probes and immediately pick up upgraded CLI binaries on disk.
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

	if d.supportsCodexAppServer(t.Context(), bin) {
		t.Fatal("old codex unexpectedly reported app-server support")
	}
	if d.hasHookSupport(t.Context(), []string{bin}, entry.Driver) {
		t.Fatal("old codex unexpectedly reported hook support")
	}
	if got := d.withOptionalFlag(t.Context(), []string{bin}, "--no-daemon"); len(got) != 1 {
		t.Fatalf("old codex withOptionalFlag = %v, want no flag appended", got)
	}

	// Upgrade codex binary in place: app-server + hooks + --no-daemon enabled.
	writeBin(`#!/bin/sh
case "$1" in
  features) echo "hooks stable true"; exit 0 ;;
  app-server) echo "Usage: codex app-server --listen <addr>"; exit 0 ;;
  --help) echo "Usage: codex --remote <addr> --no-daemon"; exit 0 ;;
esac
`, t0.Add(time.Second))

	if !d.supportsCodexAppServer(t.Context(), bin) {
		t.Fatal("upgraded codex failed supportsCodexAppServer probe")
	}
	if !d.hasHookSupport(t.Context(), []string{bin}, entry.Driver) {
		t.Fatal("upgraded codex failed hasHookSupport probe")
	}
	if got := d.withOptionalFlag(t.Context(), []string{bin}, "--no-daemon"); len(got) != 2 || got[1] != "--no-daemon" {
		t.Fatalf("upgraded codex withOptionalFlag = %v, want --no-daemon appended", got)
	}
}
