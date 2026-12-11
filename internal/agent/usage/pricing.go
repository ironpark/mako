package usage

import "strings"

// ModelPricing holds approximate API pay-as-you-go rates in USD per 1M tokens.
type ModelPricing struct {
	InputPer1M       float64
	CachedInputPer1M float64
	OutputPer1M      float64
}

// EstimateAPICostUSD estimates the equivalent API pay-as-you-go cost in USD
// for the given provider/model and token counts. Returns (0, false) only when
// both model and provider are unrecognized.
func EstimateAPICostUSD(provider, model string, input, cachedInput, output int64) (float64, bool) {
	p, ok := lookupModelPricing(provider, model)
	if !ok {
		return 0, false
	}
	cost := (float64(max(0, input))*p.InputPer1M +
		float64(max(0, cachedInput))*p.CachedInputPer1M +
		float64(max(0, output))*p.OutputPer1M) / 1_000_000.0
	return cost, true
}

func lookupModelPricing(provider, model string) (ModelPricing, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if _, after, ok := strings.Cut(m, "/"); ok {
		m = after
	}

	switch {
	// Anthropic Claude
	case strings.Contains(m, "opus-4-6"), strings.Contains(m, "opus-4.6"),
		strings.Contains(m, "opus-4-5"), strings.Contains(m, "opus-4.5"):
		return ModelPricing{InputPer1M: 5.0, CachedInputPer1M: 0.50, OutputPer1M: 25.0}, true
	case strings.Contains(m, "opus"):
		return ModelPricing{InputPer1M: 15.0, CachedInputPer1M: 1.50, OutputPer1M: 75.0}, true
	case strings.Contains(m, "sonnet"):
		return ModelPricing{InputPer1M: 3.0, CachedInputPer1M: 0.30, OutputPer1M: 15.0}, true
	case strings.Contains(m, "haiku-4-5"), strings.Contains(m, "haiku-4.5"), m == "haiku":
		return ModelPricing{InputPer1M: 1.0, CachedInputPer1M: 0.10, OutputPer1M: 5.0}, true
	case strings.Contains(m, "haiku"):
		return ModelPricing{InputPer1M: 0.80, CachedInputPer1M: 0.08, OutputPer1M: 4.0}, true

	// OpenAI / Codex
	case strings.Contains(m, "gpt-5") && strings.Contains(m, "nano"):
		return ModelPricing{InputPer1M: 0.05, CachedInputPer1M: 0.005, OutputPer1M: 0.40}, true
	case strings.Contains(m, "gpt-5") && strings.Contains(m, "mini"):
		return ModelPricing{InputPer1M: 0.25, CachedInputPer1M: 0.025, OutputPer1M: 2.0}, true
	case strings.Contains(m, "gpt-5"):
		return ModelPricing{InputPer1M: 1.75, CachedInputPer1M: 0.175, OutputPer1M: 14.0}, true
	case strings.Contains(m, "codex-mini"):
		return ModelPricing{InputPer1M: 1.50, CachedInputPer1M: 0.375, OutputPer1M: 6.0}, true
	case strings.Contains(m, "o4-mini"), strings.Contains(m, "o3-mini"):
		return ModelPricing{InputPer1M: 1.10, CachedInputPer1M: 0.275, OutputPer1M: 4.40}, true
	case strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o1"):
		return ModelPricing{InputPer1M: 2.0, CachedInputPer1M: 0.50, OutputPer1M: 8.0}, true
	case strings.Contains(m, "gpt-4.1-mini"):
		return ModelPricing{InputPer1M: 0.40, CachedInputPer1M: 0.10, OutputPer1M: 1.60}, true
	case strings.Contains(m, "gpt-4.1"):
		return ModelPricing{InputPer1M: 2.0, CachedInputPer1M: 0.50, OutputPer1M: 8.0}, true
	case strings.Contains(m, "gpt-4o-mini"):
		return ModelPricing{InputPer1M: 0.15, CachedInputPer1M: 0.075, OutputPer1M: 0.60}, true
	case strings.Contains(m, "gpt-4o"):
		return ModelPricing{InputPer1M: 2.50, CachedInputPer1M: 1.25, OutputPer1M: 10.0}, true

	// Google Gemini / Antigravity
	case strings.Contains(m, "gemini") && strings.Contains(m, "lite"):
		return ModelPricing{InputPer1M: 0.10, CachedInputPer1M: 0.01, OutputPer1M: 0.40}, true
	case strings.Contains(m, "gemini") && (strings.Contains(m, "flash") || strings.Contains(m, "neon")):
		return ModelPricing{InputPer1M: 0.30, CachedInputPer1M: 0.03, OutputPer1M: 2.50}, true
	case strings.Contains(m, "gemini"), strings.Contains(m, "hydrogen"):
		return ModelPricing{InputPer1M: 1.25, CachedInputPer1M: 0.125, OutputPer1M: 10.0}, true
	}

	// Provider-level fallback when model name is omitted or custom.
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		return ModelPricing{InputPer1M: 3.0, CachedInputPer1M: 0.30, OutputPer1M: 15.0}, true
	case "codex":
		return ModelPricing{InputPer1M: 1.75, CachedInputPer1M: 0.175, OutputPer1M: 14.0}, true
	case "agy":
		return ModelPricing{InputPer1M: 1.25, CachedInputPer1M: 0.125, OutputPer1M: 10.0}, true
	default:
		return ModelPricing{}, false
	}
}
