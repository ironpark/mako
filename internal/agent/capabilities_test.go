package agent_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/codex"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/opencode"
	"github.com/ironpark/mako/internal/agent/pi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDriverCapabilities(t *testing.T) {
	codexDrv := agent.Driver(codex.New())
	agyDrv := agent.Driver(agy.New())
	otherDrivers := []struct {
		name string
		drv  agent.Driver
	}{
		{name: "claude", drv: claude.New()},
		{name: "pi", drv: pi.New()},
		{name: "opencode", drv: opencode.New()},
	}

	// SharedMCPConfig: agy shares mcp_config.json across sessions; others do not.
	shared, ok := agyDrv.(agent.SharedMCPConfig)
	if !ok || !shared.SharesMCPConfig() {
		t.Fatalf("agy should satisfy agent.SharedMCPConfig with SharesMCPConfig() == true")
	}
	if _, ok := codexDrv.(agent.SharedMCPConfig); ok {
		t.Fatalf("codex should not satisfy agent.SharedMCPConfig")
	}
	for _, tc := range otherDrivers {
		if _, ok := tc.drv.(agent.SharedMCPConfig); ok {
			t.Fatalf("%s should not satisfy agent.SharedMCPConfig", tc.name)
		}
	}

	// SidecarInstaller: agy installs a sidecar manifest; others do not.
	sidecar, ok := agyDrv.(agent.SidecarInstaller)
	if !ok {
		t.Fatalf("agy should satisfy agent.SidecarInstaller")
	}
	home := t.TempDir()
	if err := sidecar.EnsureSidecar(map[string]string{"HOME": home}, "/bin/makod", []string{"agy-sidecar", "/tmp/cli.sock"}); err != nil {
		t.Fatalf("agy EnsureSidecar: %v", err)
	}
	manifest := filepath.Join(home, ".gemini", "config", "sidecars", "mako-bridge", "sidecar.json")
	if _, err := os.Stat(manifest); err != nil {
		t.Fatalf("expected sidecar manifest at %s: %v", manifest, err)
	}
	if _, ok := codexDrv.(agent.SidecarInstaller); ok {
		t.Fatalf("codex should not satisfy agent.SidecarInstaller")
	}
	for _, tc := range otherDrivers {
		if _, ok := tc.drv.(agent.SidecarInstaller); ok {
			t.Fatalf("%s should not satisfy agent.SidecarInstaller", tc.name)
		}
	}

	// YoloArgsDetector: agy detects --dangerously-skip-permissions; others do not.
	yoloDet, ok := agyDrv.(agent.YoloArgsDetector)
	if !ok {
		t.Fatalf("agy should satisfy agent.YoloArgsDetector")
	}
	if !yoloDet.HasYoloFlag([]string{"agy", "--dangerously-skip-permissions"}) {
		t.Fatalf("agy HasYoloFlag should return true when YOLO flag is present")
	}
	if yoloDet.HasYoloFlag([]string{"agy", "--mode", "auto"}) {
		t.Fatalf("agy HasYoloFlag should return false when YOLO flag is absent")
	}
	if _, ok := codexDrv.(agent.YoloArgsDetector); ok {
		t.Fatalf("codex should not satisfy agent.YoloArgsDetector")
	}
	for _, tc := range otherDrivers {
		if _, ok := tc.drv.(agent.YoloArgsDetector); ok {
			t.Fatalf("%s should not satisfy agent.YoloArgsDetector", tc.name)
		}
	}

	// SignInDiagnoser: agy diagnoses SSH vs local keyring sign-in store.
	diag, ok := agyDrv.(agent.SignInDiagnoser)
	if !ok {
		t.Fatalf("agy should satisfy agent.SignInDiagnoser")
	}
	if note := diag.SignInDiagnostic(map[string]string{"SSH_TTY": "/dev/pts/1"}); !strings.Contains(note, "SSH_TTY") {
		t.Fatalf("agy SignInDiagnostic(SSH_TTY) = %q, want SSH_TTY mention", note)
	}
	if _, ok := codexDrv.(agent.SignInDiagnoser); ok {
		t.Fatalf("codex should not satisfy agent.SignInDiagnoser")
	}

	// SandboxArgCleaner: codex rewrites top-level sandbox args; others do not.
	cleaner, ok := codexDrv.(agent.SandboxArgCleaner)
	if !ok {
		t.Fatalf("codex should satisfy agent.SandboxArgCleaner")
	}
	got := cleaner.WithoutOwnSandboxTopLevel([]string{"codex", "--approve-for-me"})
	want := []string{"codex", "-s", appserver.FullAccess, "-c", `sandbox_mode="danger-full-access"`, "--approve-for-me"}
	if !slices.Equal(got, want) {
		t.Fatalf("codex WithoutOwnSandboxTopLevel = %q, want %q", got, want)
	}
	if _, ok := agyDrv.(agent.SandboxArgCleaner); ok {
		t.Fatalf("agy should not satisfy agent.SandboxArgCleaner")
	}
	for _, tc := range otherDrivers {
		if _, ok := tc.drv.(agent.SandboxArgCleaner); ok {
			t.Fatalf("%s should not satisfy agent.SandboxArgCleaner", tc.name)
		}
	}

	// Invariant I2: agent.Caps(d) stays strictly in bits 0..7 (never dynamic 8..11 or launch 12..16).
	const staticCapMask uint32 = 0xff
	claudeDrv := agent.Driver(claude.New())
	allDrivers := append([]struct {
		name string
		drv  agent.Driver
	}{
		{"codex", codexDrv},
		{"agy", agyDrv},
	}, otherDrivers...)
	for _, tc := range allDrivers {
		if got := agent.Caps(tc.drv); got&^staticCapMask != 0 {
			t.Fatalf("%s agent.Caps() = %#x sets non-static bits outside 0..7", tc.name, got)
		}
	}

	// Node-level AgentInfo launch caps (bits 12..16).
	wantClaudeLaunch := protocol.CapLaunchFastFlag | protocol.CapCommitSignature |
		protocol.CapAgentsMDFallback | protocol.CapAutoMemory | protocol.CapNoToolsOneShot
	if got := agent.LaunchCaps(claudeDrv); got != wantClaudeLaunch {
		t.Fatalf("claude LaunchCaps = %#x, want %#x", got, wantClaudeLaunch)
	}
	if got := agent.LaunchCaps(codexDrv); got != protocol.CapLaunchFastFlag {
		t.Fatalf("codex LaunchCaps = %#x, want %#x", got, protocol.CapLaunchFastFlag)
	}
	if got := agent.LaunchCaps(agyDrv); got != 0 {
		t.Fatalf("agy LaunchCaps = %#x, want 0", got)
	}
}
