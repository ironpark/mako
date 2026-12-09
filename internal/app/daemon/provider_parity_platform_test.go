package daemon

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestPlatformSandboxSupportAndDeliveryContract verifies cross-platform
// (darwin, linux, windows) sandbox support checks, fail-closed openSession
// rejection on unsupported OSes, and sandboxed native-delivery suppression.
func TestPlatformSandboxSupportAndDeliveryContract(t *testing.T) {
	cfgDir := t.TempDir()
	project := t.TempDir()
	binDir := t.TempDir()
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(filepath.Join(binDir, "agy.cmd"), []byte("@echo 1.5.25\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte("#!/bin/sh\necho 1.5.25\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := config.Default()
	cfg.NodeID = "node-platform-sandbox"
	cfg.Agents = map[string]agentspec.Agent{
		"agy": {
			Command: []string{"agy"},
			Sandbox: agentspec.SandboxWorkspace,
			Profiles: []agentspec.Profile{
				{Name: "ssh", Sandbox: agentspec.SandboxWorkspaceSSH},
				{Name: "open", Sandbox: agentspec.SandboxOff},
			},
		},
	}

	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()
	d.dir = cfgDir

	// 1. configuredSandbox resolves agent default and profile overrides identically on every OS.
	for _, tc := range []struct {
		profile string
		want    string
	}{
		{"", agentspec.SandboxWorkspace},
		{"ssh", agentspec.SandboxWorkspaceSSH},
		{"open", ""},
	} {
		got, err := d.configuredSandbox("agy", tc.profile)
		if err != nil {
			t.Fatalf("configuredSandbox(%q): %v", tc.profile, err)
		}
		if got != tc.want {
			t.Fatalf("configuredSandbox(%q) = %q, want %q", tc.profile, got, tc.want)
		}
	}

	// 2. deliverNativeAgentMessages must refuse host sidecar/agentapi delivery
	// strictly before any MessageDeliverer call whenever d.sandboxed(id) is true.
	for _, mode := range []string{agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH} {
		s, err := session.StartHeadless(session.Spec{
			ID:      "platform-sb-" + mode,
			NodeID:  cfg.NodeID,
			Agent:   "agy",
			Project: project,
		})
		if err != nil {
			t.Fatalf("StartHeadless(%s): %v", mode, err)
		}
		s.SetConversation("conv-platform-"+mode, "")
		d.sessions.add(s)
		seedTestRecord(t, d, sessionstore.Record{
			ID: s.ID(),
			Def: sessionstore.Definition{
				NodeID:  cfg.NodeID,
				Agent:   "agy",
				Sandbox: mode,
			},
			Place: sessionstore.Place{Project: project},
			Conv:  sessionstore.Conversation{ConversationID: "conv-platform-" + mode},
		})

		if !d.sandboxed(s.ID()) {
			s.ExitHeadless(0)
			t.Fatalf("d.sandboxed(%q) = false, want true", s.ID())
		}

		_, release := d.projectAgents.server(t.Context(), "", s.ID(), "")
		peer := d.projectAgents.activate(s)
		st, err := d.deliverNativeAgentMessages(peer, []agentMessage{{
			ID:   1,
			From: "coord",
			Text: "must-stay-in-pty",
		}})
		release()
		s.ExitHeadless(0)
		d.sessions.remove(s.ID())
		if err != nil || st != DeliveryUnsupported {
			t.Fatalf("deliverNativeAgentMessages(sandbox=%q) = (%v, %v), want (DeliveryUnsupported, nil)", mode, st, err)
		}
	}

	// 3. Platform-specific sandbox support contract:
	//    - On Linux and Windows (runtime.GOOS != "darwin"), sandbox.Supported(),
	//      checkSandbox, and openSession MUST fail closed with sandbox.ErrUnsupported
	//      without persisting any session state.
	//    - On macOS (darwin), sandbox.Supported() succeeds (when sandbox-exec is present),
	//      checkSandbox accepts a valid project dir, and rejects unsafe roots like $HOME.
	launchWS := &agentspec.Launch{Sandbox: agentspec.SandboxWorkspace}
	if runtime.GOOS != "darwin" {
		if err := sandbox.Supported(); !errors.Is(err, sandbox.ErrUnsupported) {
			t.Fatalf("sandbox.Supported() on %s = %v, want sandbox.ErrUnsupported", runtime.GOOS, err)
		}
		if err := d.checkSandbox("plat-check", "agy", launchWS, []string{project}); !errors.Is(err, sandbox.ErrUnsupported) {
			t.Fatalf("checkSandbox on %s = %v, want sandbox.ErrUnsupported", runtime.GOOS, err)
		}
		for _, profile := range []string{"", "ssh"} {
			dOpen := New(cfg, slog.New(slog.DiscardHandler))
			dOpen.ctx = t.Context()
			dOpen.dir = t.TempDir()
			if err := dOpen.loadSessions(dOpen.dir); err != nil {
				t.Fatal(err)
			}
			s, err := dOpen.openSession(t.Context(), &protocol.OpenSession{
				Agent:   "agy",
				Profile: profile,
				Project: project,
			})
			if s != nil {
				_ = s.Close()
			}
			if !errors.Is(err, sandbox.ErrUnsupported) {
				t.Fatalf("openSession(profile=%q) on %s = %v, want sandbox.ErrUnsupported", profile, runtime.GOOS, err)
			}
			savedCount := dOpen.storeSessions().RecordCount()
			if savedCount != 0 {
				t.Fatalf("openSession(profile=%q) on %s leaked %d saved sessions on unsupported sandbox", profile, runtime.GOOS, savedCount)
			}
		}
		return
	}

	if _, statErr := os.Stat("/usr/bin/sandbox-exec"); statErr == nil {
		if err := sandbox.Supported(); err != nil {
			t.Fatalf("sandbox.Supported() on darwin = %v, want nil", err)
		}
		if err := d.checkSandbox("plat-check-ok", "agy", launchWS, []string{project}); err != nil {
			t.Fatalf("checkSandbox(valid project) on darwin = %v, want nil", err)
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if err := d.checkSandbox("plat-check-home", "agy", launchWS, []string{home}); err == nil {
				t.Fatalf("checkSandbox($HOME=%q) unexpectedly succeeded on darwin", home)
			}
		}
	}
}

// TestPlatformDynamicCapsAndFastModeAtomic verifies on every OS (darwin, linux,
// windows) that SetDynamicCapsAndFastMode publishes dynamic caps + fast mode
// coherently in a single wakeup and that refreshSessionDynamicCaps preserves
// OMP RPC fast-mode support while demoting unbridged Codex sessions.
func TestPlatformDynamicCapsAndFastModeAtomic(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))

	var pokes atomic.Int32
	codexSess, err := session.Start(session.Spec{
		ID:       "platform-codex-atomic",
		NodeID:   "node-platform",
		Agent:    "codex",
		Project:  t.TempDir(),
		Command:  testSleepCommand(),
		Cols:     80,
		Rows:     24,
		OnChange: func() { pokes.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer codexSess.Close()

	wantTrue := true
	codexSess.SetDynamicCapsAndFastMode(protocol.CapGoal, &wantTrue)
	if info := codexSess.Info(); info.GetCaps()&protocol.CapGoal == 0 || !info.GetControls().GetFastMode() {
		t.Fatalf("seed codex caps/fast = (%#x, %v), want CapGoal + FastMode=true", info.GetCaps(), info.GetControls().GetFastMode())
	}

	before := pokes.Load()
	ch := codexSess.Changed()
	d.refreshSessionDynamicCaps(codexSess)

	select {
	case <-ch:
	default:
		t.Fatal("Session.Changed() did not close on atomic Codex demotion")
	}
	info := codexSess.Info()
	if info.GetCaps()&protocol.CapGoal != 0 || info.GetControls().GetFastMode() {
		t.Fatalf("after atomic demotion: caps=%#x fast=%v, want CapGoal=0 and FastMode=false", info.GetCaps(), info.GetControls().GetFastMode())
	}
	if got := pokes.Load() - before; got != 1 {
		t.Fatalf("OnChange wakeups = %d, want exactly 1", got)
	}

	ompSess, err := session.StartHeadless(session.Spec{
		ID:            "platform-omp-atomic",
		NodeID:        "node-platform",
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Project:       t.TempDir(),
		Caps:          ompRPCCaps,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ompSess.ExitHeadless(0)
	ompSess.SetFastModeSupported(true)
	d.refreshSessionDynamicCaps(ompSess)
	if !ompSess.Info().GetControls().GetFastMode() || ompSess.Info().GetCaps()&protocol.CapGoal == 0 {
		t.Fatalf("OMP RPC state after refresh = (caps=%#x, fast=%v), want CapGoal + FastMode=true",
			ompSess.Info().GetCaps(), ompSess.Info().GetControls().GetFastMode())
	}
}
