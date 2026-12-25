package gui

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDiagnosticsSettingsRendersReportCrashesAndExportsBundle(t *testing.T) {
	oldLang := i18n.Current()
	i18n.Set("en")
	t.Cleanup(func() { i18n.Set(oldLang) })

	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(makoDir, 0o700)
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	// Plant a config.json and makod.log with secrets to ensure GUI 1-click export scrubs them.
	cfgBody := `{"node_id":"gui-diag-node","name":"gui-diag-box","p2p":{"disabled":true},"agents":{"claude":{"command":["claude"],"env":{"SECRET_KEY":"gui-secret-value-do-not-leak"}}}}`
	if err := os.WriteFile(filepath.Join(makoDir, "config.json"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(makoDir, "makod.log"), []byte("token=ghp_fakeTestTokenValueForRedaction01\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{NodeID: "gui-diag-node", Name: "gui-diag-box", Agents: agentspec.Defaults()}
	m := newModel(cfg, "")
	signal.Set(m.settings.Doctor, &protocol.DoctorReport{
		GeneratedAtUnixMs: 1700000000000,
		DaemonOnline:      true,
		NodeId:            "gui-diag-node",
		NodeName:          "gui-diag-box",
		DaemonVersion:     "0.23.0",
		DaemonRevision:    uint32(protocol.Revision),
		Os:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		MakoHome:          makoDir,
		OverallStatus:     protocol.DoctorStatusFail,
		OkCount:           1,
		WarnCount:         1,
		FailCount:         1,
		Checks: []*protocol.DoctorCheck{
			{
				Id:      "daemon.reachability",
				Group:   "Daemon & Lock",
				Title:   "Daemon status",
				Status:  protocol.DoctorStatusOK,
				Summary: "makod is running (pid 101)",
			},
			{
				Id:      "security.keychain",
				Group:   "Security & Sandbox",
				Title:   "Secret storage backend",
				Status:  protocol.DoctorStatusWarn,
				Summary: "Using file store fallback",
				Fix:     "Unlock OS keychain",
			},
			{
				Id:      "plugins.health",
				Group:   "Plugins & Meta Prompts",
				Title:   "Plugins health",
				Status:  protocol.DoctorStatusFail,
				Summary: "1 broken plugin: bad-plugin",
				Fix:     "Disable bad-plugin",
			},
		},
		Crashes: []*protocol.CrashReportSummary{
			{
				Id:              "20261214T164000Z-makod-pid99",
				Component:       "makod",
				Version:         "0.23.0",
				Pid:             99,
				TimestampUnixMs: 1700000000000,
				Summary:         "panic: nil pointer dereference",
				Preview:         "goroutine 1 [running]:\nmain.runMain()",
			},
		},
	})

	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "general")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, settingsDialog(m))
	}, ggui.Sz(1600, 960))
	defer p.Close()
	step := func() {
		for range 3 {
			p.Frame()
		}
	}
	step()

	// Navigate to Settings ▸ Diagnostics from sidebar.
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Diagnostics")); !ok {
		t.Fatalf("Diagnostics nav button missing:\n%s", p.Semantics().String())
	}
	p.Tap(T("Diagnostics"))
	step()
	if got := signal.Peek(m.settings.Section); got != "diagnostics" {
		t.Fatalf("Section = %q, want diagnostics", got)
	}

	p.Tap(T("Crash reports"))
	step()
	semText := p.Semantics().String()
	for _, want := range []string{
		"1 OK · 1 warnings · 1 failed",
		"Daemon status",
		"Secret storage backend",
		"Fix: Unlock OS keychain",
		"1 broken plugin: bad-plugin",
		"Fix: Disable bad-plugin",
		"panic: nil pointer dereference",
	} {
		if !strings.Contains(semText, want) {
			t.Errorf("Diagnostics page missing %q:\n%s", want, semText)
		}
	}

	p.Tap(T("Crash reports")) // out of the export's way
	step()

	// Enable anonymize and click 1-click "Diagnostic bundle".
	signal.Set(m.settings.BundleAnonymize, true)
	step()
	p.Tap(T("Export diagnostic bundle"))

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		p.Frame()
		if signal.Peek(m.settings.BundlePath) != "" || signal.Peek(m.settings.BundleErr) != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if errMsg := signal.Peek(m.settings.BundleErr); errMsg != "" {
		t.Fatalf("bundle export failed: %s", errMsg)
	}
	exportedPath := signal.Peek(m.settings.BundlePath)
	if exportedPath == "" {
		t.Fatal("expected non-empty exported bundle path")
	}
	step()
	if !strings.Contains(p.Semantics().String(), exportedPath) {
		t.Fatalf("expected exported path %q to be displayed:\n%s", exportedPath, p.Semantics().String())
	}

	rawZip, err := os.ReadFile(exportedPath)
	if err != nil {
		t.Fatalf("read exported zip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		for _, leak := range []string{
			"gui-secret-value-do-not-leak",
			"ghp_fakeTestTokenValueForRedaction01",
			"gui-diag-node",
			"gui-diag-box",
		} {
			if strings.Contains(string(b), leak) {
				t.Errorf("exported bundle %s leaked %q", f.Name, leak)
			}
		}
	}
}

func TestCrashRecoveryBannerOpenAndDismiss(t *testing.T) {
	oldLang := i18n.Current()
	i18n.Set("en")
	t.Cleanup(func() { i18n.Set(oldLang) })

	makoDir := t.TempDir()
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	m := newModel(&config.Config{NodeID: "n1", Agents: agentspec.Defaults()}, "")
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.DismissedCrashAt = 1700000000000
		return pr
	})
	signal.Set(m.settings.Doctor, &protocol.DoctorReport{
		Crashes: []*protocol.CrashReportSummary{
			{
				Id:              "crash-1",
				Component:       "makod",
				Version:         "0.23.0",
				Pid:             404,
				TimestampUnixMs: 1700000005000,
				Summary:         "panic: unexpected state transition",
			},
		},
	})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, crashRecoveryBar(m))
	}, ggui.Sz(1200, 400))
	defer p.Close()
	step := func() {
		for range 3 {
			p.Frame()
		}
	}
	step()

	if !strings.Contains(p.Semantics().String(), "makod recovered from an unexpected crash") {
		t.Fatalf("expected crash recovery banner:\n%s", p.Semantics().String())
	}

	// Quick action 1: Open Diagnostics opens Settings ▸ Diagnostics (and hides banner there).
	p.Tap(T("Open Diagnostics"))
	step()
	if signal.Peek(m.settings.Page) != "settings" || signal.Peek(m.settings.Section) != "diagnostics" {
		t.Fatalf("Open Diagnostics navigated to page=%q section=%q", signal.Peek(m.settings.Page), signal.Peek(m.settings.Section))
	}
	if strings.Contains(p.Semantics().String(), "makod recovered from an unexpected crash") {
		t.Fatalf("banner should hide while Settings ▸ Diagnostics is open:\n%s", p.Semantics().String())
	}

	// Return to workspace: banner reappears until dismissed.
	m.settings.leaveSettings()
	step()
	if !strings.Contains(p.Semantics().String(), "makod recovered from an unexpected crash") {
		t.Fatalf("expected banner to reappear on workspace before dismissal:\n%s", p.Semantics().String())
	}

	// Quick action 2: Dismiss records crash timestamp and hides banner.
	p.Tap(T("Dismiss"))
	step()
	if got := signal.Get(m.Prefs).DismissedCrashAt; got != 1700000005000 {
		t.Fatalf("DismissedCrashAt = %d, want 1700000005000", got)
	}
	if strings.Contains(p.Semantics().String(), "makod recovered from an unexpected crash") {
		t.Fatalf("expected banner to disappear after Dismiss:\n%s", p.Semantics().String())
	}

	// Newer crash surfaces banner again.
	signal.Set(m.settings.Doctor, &protocol.DoctorReport{
		Crashes: []*protocol.CrashReportSummary{
			{
				Id:              "crash-2",
				Component:       "mako-gui",
				Version:         "0.23.0",
				Pid:             505,
				TimestampUnixMs: 1700000009000,
				Summary:         "fatal: window loop error",
			},
		},
	})
	step()
	if !strings.Contains(p.Semantics().String(), "mako-gui recovered from an unexpected crash") {
		t.Fatalf("expected newer crash to surface recovery banner:\n%s", p.Semantics().String())
	}
}

func TestDiagnosticsCustomDaemonDoesNotFallbackToLocalMakoHome(t *testing.T) {
	makoDir := t.TempDir()
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	customSock := filepath.Join(t.TempDir(), "external-unreachable.sock")
	m := newModel(&config.Config{NodeID: "n1", Agents: agentspec.Defaults()}, customSock)

	m.refreshDiagnostics()
	if gotErr := signal.Peek(m.settings.DoctorErr); gotErr == "" {
		t.Fatalf("expected DoctorErr for unreachable custom external daemon socket %s, got Doctor=%+v", customSock, signal.Peek(m.settings.Doctor))
	}
	if signal.Peek(m.settings.Doctor) != nil {
		t.Fatalf("expected nil DoctorReport on custom socket failure, got %+v", signal.Peek(m.settings.Doctor))
	}
}

func TestExportBundleAnonymizeRaceDoesNotOverwritePlainDoctorReport(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(makoDir, 0o700)
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	if err := os.WriteFile(filepath.Join(makoDir, "config.json"), []byte(`{"node_id":"plain-live-node","name":"plain-box","p2p":{"disabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	m := newModel(&config.Config{NodeID: "plain-live-node", Name: "plain-box", Agents: agentspec.Defaults()}, "")
	plainReport := &protocol.DoctorReport{
		NodeId:   "plain-live-node",
		NodeName: "plain-box",
	}
	signal.Set(m.settings.Doctor, plainReport)
	signal.Set(m.settings.BundleAnonymize, true)

	posted := make(chan func(), 4)
	m.post = func(fn func()) { posted <- fn }

	// Start anonymized export, then immediately flip BundleAnonymize to false
	// BEFORE the async callback runs on the UI goroutine!
	m.exportDiagnosticBundle()
	signal.Set(m.settings.BundleAnonymize, false)

	select {
	case cb := <-posted:
		cb()
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for async bundle export callback")
	}

	if signal.Peek(m.settings.BundlePath) == "" {
		t.Fatalf("expected exported bundle path, err=%q", signal.Peek(m.settings.BundleErr))
	}
	if got := signal.Peek(m.settings.Doctor).GetNodeId(); got != "plain-live-node" {
		t.Fatalf("anonymized export overwrote Doctor.NodeId = %q, want plain-live-node", got)
	}
}
