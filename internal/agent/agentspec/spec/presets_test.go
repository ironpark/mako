package spec

import (
	"slices"
	"testing"
)

func TestACPPresetsCatalog(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	presets := ACPPresets()
	wantIDs := []string{"copilot", "opencode-acp", "gemini-acp", "goose-acp", "claude-acp"}
	gotIDs := make([]string, 0, len(presets))
	for _, p := range presets {
		gotIDs = append(gotIDs, p.ID)
		if !ValidName(p.ID) {
			t.Errorf("preset %q has invalid agent name", p.ID)
		}
		if p.Label == "" || p.Description == "" || len(p.Command) == 0 || p.Binary == "" {
			t.Errorf("preset %q missing required metadata: %+v", p.ID, p)
		}
		darwinAgent := p.AgentForOS("darwin")
		if !darwinAgent.IsACP() || darwinAgent.ValidateProtocol() != nil {
			t.Errorf("preset %q darwin agent invalid: %+v", p.ID, darwinAgent)
		}
		if darwinAgent.Sandbox != SandboxWorkspace {
			t.Errorf("preset %q darwin sandbox = %q, want %q", p.ID, darwinAgent.Sandbox, SandboxWorkspace)
		}
		for _, goos := range []string{"linux", "windows"} {
			ag := p.AgentForOS(goos)
			if ag.Sandbox != "" {
				t.Errorf("preset %q %s sandbox = %q, want empty", p.ID, goos, ag.Sandbox)
			}
		}
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("preset IDs = %v, want %v", gotIDs, wantIDs)
	}

	// Verify defensive cloning and case-insensitive lookup.
	presets[0].Command[0] = "mutated"
	p, ok := LookupACPPreset("  COPILOT ")
	if !ok || p.Command[0] != "copilot" || p.Command[1] != "--acp" {
		t.Fatalf("LookupACPPreset(COPILOT) = (%+v, %v)", p, ok)
	}
	if _, ok := LookupACPPreset("unknown-preset"); ok {
		t.Fatal("LookupACPPreset(unknown) returned true")
	}
}
