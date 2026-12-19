package gui

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func orchestrates(name, model string) bool {
	driver, ok := registry.As[agent.Orchestrator](name)
	return ok && driver.IsOrchestratorModel(model)
}

func (c launchAgentCaps) orchestrates(model string) bool {
	return c.modelMode == launchModeNative && orchestrates(c.agent, model)
}

func launchEffortChoices(models []*protocol.AgentModel, model, name, mode string) []string {
	switch mode {
	case agentspec.ProtocolACP:
		choices, _ := matchedEfforts(models, model, nil)
		return slices.Clone(choices)
	case agentspec.ProtocolOMPRPC:
		return effortChoices(models, model, nil)
	}
	if orchestrates(name, model) {
		return nil
	}
	entry, _ := registry.Lookup(name)
	return effortChoices(models, model, entry.Driver)
}

type driverCapabilities struct {
	model, effort, yolo           bool
	dynamicCatalog, staticCatalog bool
}

func (c driverCapabilities) hasCatalog() bool { return c.dynamicCatalog || c.staticCatalog }

func nativeDriverCaps(driver agent.Driver) driverCapabilities {
	var caps driverCapabilities
	if mf, ok := driver.(agent.ModelFlag); ok {
		caps.model = mf.ModelArgs("x") != nil
	}
	if ef, ok := driver.(agent.EffortFlag); ok {
		caps.effort = ef.EffortArgs("high") != nil
	}
	if lc, ok := driver.(agent.LaunchConfigurer); ok {
		caps.yolo = lc.LaunchCapabilities().Yolo
	}
	_, caps.dynamicCatalog = driver.(agent.ModelCatalog)
	_, caps.staticCatalog = driver.(agent.Models)
	return caps
}

// matchedEfforts borrows the catalog slice. The boolean distinguishes a
// model without tiers from a model missing from the catalog.
func matchedEfforts(models []*protocol.AgentModel, selectedModel string, driver agent.Driver) ([]string, bool) {
	if selectedModel != "" {
		if found := matchCatalogModel(selectedModel, models); found != nil {
			return found.GetEfforts(), true
		}
		if lc, ok := driver.(agent.LaunchConfigurer); ok {
			for _, probe := range []string{"low", "high"} {
				if base, _ := lc.NormalizeModelEffort(selectedModel, probe); base != "" && base != selectedModel {
					if found := catalogModelByID(models, base); found != nil {
						return found.GetEfforts(), true
					}
					break
				}
			}
		}
	}
	return nil, false
}

// A known model with no effort options must not inherit another model's tiers.
func effortChoices(models []*protocol.AgentModel, selectedModel string, driver agent.Driver) []string {
	if choices, ok := matchedEfforts(models, selectedModel, driver); ok {
		return slices.Clone(choices)
	}
	var out []string
	// Collect efforts from main models first, then overflow models.
	for _, pass := range []bool{false, true} {
		for _, am := range models {
			if am.GetOverflow() != pass {
				continue
			}
			for _, e := range am.GetEfforts() {
				if e != "" && !slices.Contains(out, e) {
					out = append(out, e)
				}
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	if known, ok := driver.(agent.Models); ok {
		return slices.Clone(known.Efforts())
	}
	if _, ok := driver.(agent.EffortFlag); !ok {
		return nil
	}
	return []string{"low", "medium", "high", "xhigh", "max"}
}

func intersectEfforts(catalogEfforts, allowed []string) []string {
	if len(catalogEfforts) == 0 || len(allowed) == 0 {
		return nil
	}
	out := make([]string, 0, len(catalogEfforts))
	for _, e := range catalogEfforts {
		for _, a := range allowed {
			if strings.EqualFold(e, a) {
				if !slices.Contains(out, a) {
					out = append(out, a)
				}
				break
			}
		}
	}
	return out
}

func catalogModelByID(catalog []*protocol.AgentModel, id string) *protocol.AgentModel {
	if id == "" {
		return nil
	}
	for _, cm := range catalog {
		if strings.EqualFold(cm.GetId(), id) {
			return cm
		}
	}
	return nil
}

func isKnownEffortTier(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return true
	}
	return false
}

func stripEffortParen(s string) (base, tier string, ok bool) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasSuffix(trimmed, ")") {
		return "", "", false
	}
	open := strings.LastIndexByte(trimmed, '(')
	if open <= 0 {
		return "", "", false
	}
	inside := strings.TrimSpace(trimmed[open+1 : len(trimmed)-1])
	if !isKnownEffortTier(inside) {
		return "", "", false
	}
	return strings.TrimSpace(trimmed[:open]), strings.ToLower(inside), true
}

func stripEffortDash(s string) (base, tier string, ok bool) {
	trimmed := strings.TrimSpace(s)
	i := strings.LastIndexByte(trimmed, '-')
	if i <= 0 || i+1 >= len(trimmed) {
		return "", "", false
	}
	inside := strings.ToLower(strings.TrimSpace(trimmed[i+1:]))
	if !isKnownEffortTier(inside) {
		return "", "", false
	}
	return trimmed[:i], inside, true
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

func matchCatalogModel(current string, catalog []*protocol.AgentModel) *protocol.AgentModel {
	cur := strings.TrimSpace(current)
	if cur == "" || len(catalog) == 0 {
		return nil
	}
	// Prefer stable IDs when a display name collides with another model ID.
	if cm := catalogModelByID(catalog, cur); cm != nil {
		return cm
	}
	// Exact display names preserve single-tier models
	// like "GPT-OSS 120B (Medium)" and distinct presets when both are present.
	for _, cm := range catalog {
		if strings.EqualFold(cm.GetName(), cur) {
			return cm
		}
	}
	// Pass 1b: agy's unified Orchestrator entry matches any Orchestrator display
	// name or ID ("Orchestrator (Neon)", "Orchestrator (Gemini Carbon)", etc.)
	// when the catalog holds a single unified Orchestrator entry.
	if agy.IsOrchestratorModel(cur) {
		var orch *protocol.AgentModel
		orchCount := 0
		for _, cm := range catalog {
			if agy.IsOrchestratorModel(cm.GetId()) || strings.EqualFold(cm.GetName(), "Orchestrator") {
				orch = cm
				orchCount++
			}
		}
		if orchCount == 1 {
			return orch
		}
	}
	// Pass 2: multi-tier variant ID ("gemini-4-neon-high") or display name with
	// trailing effort suffix ("Gemini 4 Neon (High)").
	if base, tier, ok := stripEffortDash(cur); ok {
		for _, cm := range catalog {
			if len(cm.GetEfforts()) > 0 && strings.EqualFold(cm.GetId(), base) && containsFold(cm.GetEfforts(), tier) {
				return cm
			}
		}
	}
	if base, tier, ok := stripEffortParen(cur); ok {
		for _, cm := range catalog {
			if len(cm.GetEfforts()) > 0 && cm.GetName() != "" && strings.EqualFold(cm.GetName(), base) && containsFold(cm.GetEfforts(), tier) {
				return cm
			}
		}
		for _, cm := range catalog {
			if len(cm.GetEfforts()) > 0 && cm.GetName() != "" && strings.EqualFold(cm.GetName(), base) {
				return cm
			}
		}
	}
	return nil
}
