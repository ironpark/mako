package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestOrchestratorWithSettingsAndHooksMerge(t *testing.T) {
	a := New()
	l := &agent.Launch{
		Command: []string{"agy", "--model", "gemini-pro-orchestrator-neon"},
		Env:     map[string]string{"HOME": t.TempDir()},
	}
	a.WithOrchestrator(l, "gemini-4-carbon-medium", "gemini-4-neon-high")
	a.WithHooks(l, "mako-hook", "mako-status", "")

	idx := slices.Index(l.Command, "--settings")
	if idx < 0 || idx+1 >= len(l.Command) {
		t.Fatalf("missing --settings in %q", l.Command)
	}
	var doc struct {
		Orchestrator struct {
			Planner  string `json:"planner"`
			Executor string `json:"executor"`
		} `json:"orchestrator"`
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if err := json.Unmarshal([]byte(l.Command[idx+1]), &doc); err != nil {
		t.Fatalf("invalid merged --settings JSON %q: %v", l.Command[idx+1], err)
	}
	if doc.Orchestrator.Planner != "gemini-4-carbon-medium" || doc.Orchestrator.Executor != "gemini-4-neon-high" {
		t.Fatalf("orchestrator = %+v, want carbon-medium / neon-high", doc.Orchestrator)
	}
	if doc.StatusLine.Command != "mako-status" {
		t.Fatalf("statusLine = %+v, want mako-status", doc.StatusLine)
	}
}

func TestDefaultAndSetOrchestratorSettingsFile(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := `{"model":"Gemini Neon (High)","orchestrator":{"planner":"Gemini 4 Carbon (Medium)","executor":"Gemini 4 Neon (High)"},"trustedWorkspaces":["/tmp"]}`
	if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	p, e := a.DefaultOrchestrator(agent.Launch{Command: []string{"agy"}, Env: env})
	if p != "Gemini 4 Carbon (Medium)" || e != "Gemini 4 Neon (High)" {
		t.Fatalf("DefaultOrchestrator(file) = (%q, %q)", p, e)
	}

	// Explicit --settings overrides settings.json.
	p, e = a.DefaultOrchestrator(agent.Launch{
		Command: []string{"agy", "--settings", `{"orchestrator":{"planner":"claude-opus-5-5-high"}}`},
		Env:     env,
	})
	if p != "claude-opus-5-5-high" || e != "Gemini 4 Neon (High)" {
		t.Fatalf("DefaultOrchestrator(--settings) = (%q, %q)", p, e)
	}

	// SetOrchestrator atomically updates orchestrator while preserving unrelated keys.
	if err := a.SetOrchestrator(env, "gemini-4-neon-xhigh", "gemini-4-hydrogen-medium"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("invalid saved settings.json: %v", err)
	}
	if saved["model"] != "Gemini Neon (High)" {
		t.Fatalf("SetOrchestrator clobbered model key: %+v", saved)
	}
	p, e = a.DefaultOrchestrator(agent.Launch{Command: []string{"agy"}, Env: env})
	if p != "gemini-4-neon-xhigh" || e != "gemini-4-hydrogen-medium" {
		t.Fatalf("after SetOrchestrator, DefaultOrchestrator = (%q, %q)", p, e)
	}
}
