package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
)

// IsOrchestratorModel reports whether model names agy's Orchestrator mode
// (e.g. "orchestrator", "gemini-pro-orchestrator", "gemini-pro-orchestrator-neon",
// "Orchestrator", "Orchestrator (Neon)", "Orchestrator (Gemini Carbon)").
func IsOrchestratorModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	return m == "orchestrator" ||
		strings.HasPrefix(m, "orchestrator ") ||
		strings.HasPrefix(m, "orchestrator(") ||
		strings.HasPrefix(m, "gemini-pro-orchestrator")
}

func (*Agent) IsOrchestratorModel(model string) bool { return IsOrchestratorModel(model) }

// IsEligibleOrchestratorPlanner reports whether a catalog base model ID is
// eligible for agy's Orchestrator Planner role (Gemini Neon, Gemini Carbon,
// Claude Opus).
func IsEligibleOrchestratorPlanner(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if low == "" || IsOrchestratorModel(low) {
		return false
	}
	return strings.Contains(low, "neon") ||
		strings.Contains(low, "carbon") ||
		strings.Contains(low, "opus")
}

// IsEligibleOrchestratorExecutor reports whether a catalog base model ID is
// eligible for agy's Orchestrator Executor role (Gemini Hydrogen, Gemini Helium,
// Gemini Neon, Claude Sonnet).
func IsEligibleOrchestratorExecutor(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if low == "" || IsOrchestratorModel(low) {
		return false
	}
	return strings.Contains(low, "hydrogen") ||
		strings.Contains(low, "helium") ||
		strings.Contains(low, "neon") ||
		strings.Contains(low, "sonnet")
}

// WithOrchestrator merges agy's `orchestrator` planner/executor overrides into
// the launch's `--settings` JSON without mutating settings.json on disk.
func (*Agent) WithOrchestrator(l *agent.Launch, planner, executor string) {
	if l == nil {
		return
	}
	planner = strings.TrimSpace(planner)
	executor = strings.TrimSpace(executor)
	if planner == "" && executor == "" {
		return
	}
	l.Command = mergeSettingsFlag(l.Command, l.Env, func(doc map[string]any) bool {
		orch, _ := doc["orchestrator"].(map[string]any)
		if orch == nil {
			orch = map[string]any{}
		}
		changed := false
		if planner != "" {
			if _, has := orch["planner"]; !has {
				orch["planner"] = planner
				changed = true
			}
		}
		if executor != "" {
			if _, has := orch["executor"]; !has {
				orch["executor"] = executor
				changed = true
			}
		}
		if !changed {
			return false
		}
		doc["orchestrator"] = orch
		return true
	})
}

// DefaultOrchestrator resolves agy's effective default Orchestrator planner
// and executor from launch `--settings` and agy's settings.json under HOME.
func (*Agent) DefaultOrchestrator(l agent.Launch) (planner, executor string) {
	if len(l.Command) > 1 {
		args := l.Command[1:]
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				break
			}
			var raw string
			switch {
			case arg == "--settings" && i+1 < len(args):
				i++
				raw = args[i]
			case strings.HasPrefix(arg, "--settings="):
				raw = strings.TrimPrefix(arg, "--settings=")
			default:
				continue
			}
			if doc, ok := loadSettingsObject(raw, l.Env); ok {
				p, e := extractOrchestratorFromSettingsMap(doc)
				if planner == "" {
					planner = p
				}
				if executor == "" {
					executor = e
				}
			}
		}
	}
	if planner == "" || executor == "" {
		if path, err := settingsFile(l.Env); err == nil {
			if body, err := homefs.ReadFile(path); err == nil {
				p, e := decodeAgySettingsOrchestrator(body)
				if planner == "" {
					planner = p
				}
				if executor == "" {
					executor = e
				}
			}
		}
	}
	return planner, executor
}

var settingsMu sync.Mutex

// SetOrchestrator atomically updates agy's `orchestrator` planner/executor
// fields in settings.json (preserving all other keys) so live Orchestrator
// role changes take effect when switching/reloading Orchestrator in a running
// session.
func (*Agent) SetOrchestrator(env map[string]string, planner, executor string) error {
	path, err := settingsFile(env)
	if err != nil {
		return err
	}
	planner = strings.TrimSpace(planner)
	executor = strings.TrimSpace(executor)

	settingsMu.Lock()
	defer settingsMu.Unlock()

	doc := map[string]json.RawMessage{}
	body, err := homefs.ReadFile(path)
	switch {
	case err == nil:
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
		if len(trimmed) > 0 {
			if err := json.Unmarshal(trimmed, &doc); err != nil {
				return err
			}
			if doc == nil {
				doc = map[string]json.RawMessage{}
			}
		}
	case os.IsNotExist(err):
	default:
		return err
	}

	orch := map[string]any{}
	if raw, ok := doc["orchestrator"]; ok && len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &orch)
		if orch == nil {
			orch = map[string]any{}
		}
	}
	if planner == "" {
		delete(orch, "planner")
	} else {
		orch["planner"] = planner
	}
	if executor == "" {
		delete(orch, "executor")
	} else {
		orch["executor"] = executor
	}
	if len(orch) == 0 {
		delete(doc, "orchestrator")
	} else {
		raw, err := json.Marshal(orch)
		if err != nil {
			return err
		}
		doc["orchestrator"] = raw
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func decodeAgySettingsOrchestrator(body []byte) (planner, executor string) {
	var doc struct {
		Orchestrator *struct {
			Planner  string `json:"planner"`
			Executor string `json:"executor"`
		} `json:"orchestrator"`
	}
	if json.Unmarshal(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), &doc) != nil || doc.Orchestrator == nil {
		return "", ""
	}
	return strings.TrimSpace(doc.Orchestrator.Planner), strings.TrimSpace(doc.Orchestrator.Executor)
}

func extractOrchestratorFromSettingsMap(doc map[string]any) (planner, executor string) {
	orch, _ := doc["orchestrator"].(map[string]any)
	if orch == nil {
		return "", ""
	}
	if v, ok := orch["planner"].(string); ok {
		planner = strings.TrimSpace(v)
	}
	if v, ok := orch["executor"].(string); ok {
		executor = strings.TrimSpace(v)
	}
	return planner, executor
}
