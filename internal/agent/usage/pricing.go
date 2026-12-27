package usage

import (
	"regexp"
	"strings"
)

// ModelPricing holds approximate API pay-as-you-go rates in USD per 1M tokens.
type ModelPricing struct {
	InputPer1M float64
	// What writing input to a cache kept 5 minutes, or an hour, costs, for
	// a provider that bills it.
	CacheWrite5mPer1M float64
	CacheWrite1hPer1M float64
	CachedInputPer1M  float64
	OutputPer1M       float64
}

// cost is what t costs at p.
func (p ModelPricing) cost(t tokens) float64 {
	return (float64(max(0, t.input))*p.InputPer1M +
		float64(max(0, t.write5m))*p.CacheWrite5mPer1M +
		float64(max(0, t.write1h))*p.CacheWrite1hPer1M +
		float64(max(0, t.cached))*p.CachedInputPer1M +
		float64(max(0, t.output))*p.OutputPer1M) / 1_000_000
}

// claudePricing is the price of each Claude model, by its family and
// version as its ID has them, from
// https://platform.claude.com/docs/en/about-claude/pricing as of 2026-12-27.
// Mythos, which costs as the Fable of its version, is not listed.
var claudePricing = map[string]ModelPricing{
	//             input, 5m write, 1h write, cache read, output
	"fable-5-2":  {8, 10, 16, 0.20, 40},
	"fable-5-1":  {10, 12.50, 20, 0.25, 50},
	"fable-5":    {10, 12.50, 20, 1, 50},
	"opus-5-6":   {4, 5, 8, 0.20, 20},
	"opus-5-5":   {4, 5, 8, 0.20, 20},
	"opus-5":     {5, 6.25, 10, 0.50, 25},
	"opus-4-8":   {5, 6.25, 10, 0.50, 25},
	"opus-4-7":   {5, 6.25, 10, 0.50, 25},
	"opus-4-6":   {5, 6.25, 10, 0.50, 25},
	"opus-4-5":   {5, 6.25, 10, 0.50, 25},
	"opus-4-1":   {15, 18.75, 30, 1.50, 75},
	"opus-4":     {15, 18.75, 30, 1.50, 75},
	"sonnet-5-6": {2, 2.50, 4, 0.10, 10},
	"sonnet-5-5": {2, 2.50, 4, 0.10, 10},
	"sonnet-5":   {2, 2.50, 4, 0.20, 10},
	"sonnet-4-6": {3, 3.75, 6, 0.30, 15},
	"sonnet-4-5": {3, 3.75, 6, 0.30, 15},
	"sonnet-4":   {3, 3.75, 6, 0.30, 15},
	"haiku-5-5":  {0.10, 0.125, 0.20, 0.01, 0.50},
	"haiku-4-5":  {1, 1.25, 2, 0.10, 5},
}

// claudeLongPricing is the price of a request whose prompt, all of its input
// with what caches held, is longer than claudeLongPrompt tokens, for the
// models that have one.
var claudeLongPricing = map[string]ModelPricing{
	"haiku-5-5": {0.50, 0.625, 1, 0.05, 2.50},
}

const claudeLongPrompt = 100_000

// claudeModel reads a Claude model's ID, as Anthropic and the clouds that
// serve it write it, or its name: the family, the version, and then what
// changes no price, a date, a cloud's revision, an effort or a context
// size. An ID that says more, as of another speed, is not one it knows.
var claudeModel = regexp.MustCompile(`^(?:.*[/.])?claude-(fable|mythos|opus|sonnet|haiku)-(\d{1,2})(?:[-.](\d{1,2}))?` +
	`(?:[-@]\d{8})?(?:-v\d+(?::\d+)?)?(?:-(?:latest|thinking|low|medium|high|xhigh|max))*(?:\[1m\])?$`)

// claudeKey is the key of model in claudePricing, "" for a model that is
// not named as one of them.
func claudeKey(model string) string {
	m := claudeModel.FindStringSubmatch(strings.NewReplacer(" ", "-", "(", "", ")", "").Replace(model))
	if m == nil {
		return ""
	}
	key := strings.Replace(m[1], "mythos", "fable", 1) + "-" + m[2]
	if m[3] != "" && m[3] != "0" { // claude-opus-4-0 is Opus 4
		key += "-" + m[3]
	}
	return key
}

// isClaude reports whether provider's model is one of Anthropic's.
func isClaude(provider, model string) bool {
	if provider == "claude" {
		return true
	}
	for _, name := range []string{"claude", "fable", "mythos", "opus", "sonnet", "haiku"} {
		if strings.Contains(model, name) {
			return true
		}
	}
	return false
}

// requestCostUSD estimates what a request of t cost at the API's
// pay-as-you-go rates. ok is false for a model whose price is not known.
func requestCostUSD(provider, model string, t tokens) (usd float64, ok bool) {
	provider, model = strings.ToLower(strings.TrimSpace(provider)), strings.ToLower(strings.TrimSpace(model))
	var p ModelPricing
	if isClaude(provider, model) {
		key := claudeKey(model)
		p, ok = claudePricing[key]
		if long, has := claudeLongPricing[key]; has && t.prompt() > claudeLongPrompt {
			p = long
		}
	} else {
		p, ok = lookupModelPricing(provider, model)
	}
	return p.cost(t), ok
}

// sessionCostUSD is requestCostUSD of all a session's requests together,
// which has no price either when that depends on how long each prompt was.
func sessionCostUSD(provider, model string, t tokens) (usd float64, ok bool) {
	if _, has := claudeLongPricing[claudeKey(strings.ToLower(strings.TrimSpace(model)))]; has && t.prompt() > claudeLongPrompt {
		return 0, false
	}
	return requestCostUSD(provider, model, t)
}

// lookupModelPricing is the price of a model not Anthropic's, by the
// provider when the model says nothing. Both are in lower case.
func lookupModelPricing(provider, m string) (ModelPricing, bool) {
	if _, after, ok := strings.Cut(m, "/"); ok {
		m = after
	}

	switch {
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
	switch provider {
	case "codex":
		return ModelPricing{InputPer1M: 1.75, CachedInputPer1M: 0.175, OutputPer1M: 14.0}, true
	case "agy":
		return ModelPricing{InputPer1M: 1.25, CachedInputPer1M: 0.125, OutputPer1M: 10.0}, true
	default:
		return ModelPricing{}, false
	}
}
