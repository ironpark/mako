package usage

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// A Claude model costs what Anthropic asks for it, whatever form its ID
// has, and one not in the table has no price.
func TestClaudeModelsCostWhatAnthropicAsks(t *testing.T) {
	const k = 1000 // short of a long prompt
	each := tokens{input: k, write5m: k, write1h: k, cached: k, output: k}
	for model, want := range map[string]float64{ // the row's sum
		"claude-fable-5-2":                    8 + 10 + 16 + 0.20 + 40,
		"claude-mythos-5-2":                   8 + 10 + 16 + 0.20 + 40,
		"claude-fable-5-1":                    10 + 12.50 + 20 + 0.25 + 50,
		"claude-mythos-5":                     10 + 12.50 + 20 + 1 + 50,
		"claude-opus-5-6":                     4 + 5 + 8 + 0.20 + 20,
		"claude-opus-5-5-high":                4 + 5 + 8 + 0.20 + 20,
		"claude-opus-5":                       5 + 6.25 + 10 + 0.50 + 25,
		"claude-opus-4-8[1m]":                 5 + 6.25 + 10 + 0.50 + 25,
		"us.anthropic.claude-opus-4-6-v1:0":   5 + 6.25 + 10 + 0.50 + 25,
		"claude-opus-4-1-20250805":            15 + 18.75 + 30 + 1.50 + 75,
		"claude-opus-4-20250514":              15 + 18.75 + 30 + 1.50 + 75,
		"claude-opus-4-0":                     15 + 18.75 + 30 + 1.50 + 75,
		"claude-sonnet-5-6":                   2 + 2.50 + 4 + 0.10 + 10,
		"claude-sonnet-5":                     2 + 2.50 + 4 + 0.20 + 10,
		"anthropic/claude-sonnet-4.5":         3 + 3.75 + 6 + 0.30 + 15,
		"Claude Sonnet 4.6 (Thinking)":        3 + 3.75 + 6 + 0.30 + 15,
		"claude-haiku-5-5":                    0.10 + 0.125 + 0.20 + 0.01 + 0.50,
		"claude-haiku-4-5@20251001":           1 + 1.25 + 2 + 0.10 + 5,
		"claude":                              -1,
		"opus":                                -1,
		"claude-opus-5-7":                     -1,
		"claude-opus-6":                       -1,
		"claude-opus-5-6-fast":                -1,
		"claude-3-5-haiku-20241022":           -1,
		"openrouter/anthropic/claude-saga-9":  -1,
		"claude-sonnet-4-6-something-else-v2": -1,
	} {
		for _, provider := range []string{"claude", "omp", "agy", "codex"} {
			if provider != "claude" && !strings.Contains(strings.ToLower(model), "claude") {
				continue
			}
			usd, ok := requestCostUSD(provider, model, each)
			if ok != (want >= 0) || ok && !near(usd, want*k/1e6) {
				t.Errorf("%s of %s: $%v, %v; want $%v", model, provider, usd, ok, want*k/1e6)
			}
		}
	}
}

// A long prompt's price is the request's own, all of its input counted.
func TestClaudeLongPromptsCostMore(t *testing.T) {
	for _, tc := range []struct {
		t    tokens
		want float64
	}{
		{tokens{input: 40_000, write5m: 10_000, write1h: 10_000, cached: 40_000, output: 1000}, 0.004 + 0.00125 + 0.002 + 0.0004 + 0.0005},
		{tokens{input: 40_001, write5m: 10_000, write1h: 10_000, cached: 40_000, output: 1000}, 0.0200005 + 0.00625 + 0.010 + 0.002 + 0.0025},
	} {
		if usd, ok := requestCostUSD("claude", "claude-haiku-5-5", tc.t); !ok || !near(usd, tc.want) {
			t.Errorf("%+v: $%v, want $%v", tc.t, usd, tc.want)
		}
	}
	// A session's requests together do not say how long each was.
	if usd, ok := sessionCostUSD("omp", "claude-haiku-5-5", tokens{input: 100_001}); ok {
		t.Errorf("a long session at $%v", usd)
	}
	if usd, ok := sessionCostUSD("omp", "claude-haiku-5-5", tokens{input: 100_000}); !ok || !near(usd, 0.01) {
		t.Errorf("a short session at $%v, %v", usd, ok)
	}
}

// The analytics price each request of a log by itself, its cache writes
// apart, and leave a model without a price at none.
func TestAnalyticsPriceClaudeRequests(t *testing.T) {
	root := t.TempDir()
	record := func(id, model, usage string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-11T15:00:00Z","message":{"id":%q,"model":%q,"usage":{%s}}}`+"\n", id, model, usage)
	}
	const haiku = `"input_tokens":60000,"output_tokens":0`
	writeFile(t, filepath.Join(root, "projects", "p", "s.jsonl"),
		record("a", "claude-opus-5-6", `"input_tokens":100000,"cache_creation_input_tokens":300000,"cache_creation":{"ephemeral_5m_input_tokens":100000,"ephemeral_1h_input_tokens":200000},"cache_read_input_tokens":1000000,"output_tokens":10000`)+
			record("b", "claude-sonnet-5-6", `"cache_creation_input_tokens":100000`)+ // an older log says no more
			record("c", "claude-haiku-5-5", haiku)+record("d", "claude-haiku-5-5", haiku)+
			record("e", "claude-opus-9", `"input_tokens":1000,"output_tokens":1000`))
	a := scanUsage(t, NewAnalyticsScanner(), logDay, "daily", []AnalyticsRoot{{Agent: "claude", RootDir: root}}, []LiveSessionUsage{
		{Agent: "omp", Timestamp: logDay, Usage: &protocol.Usage{Model: "claude-opus-9", Input: 5}},
	})
	want := map[string]float64{
		"claude-opus-5-6":   0.4 + 0.5 + 1.6 + 0.2 + 0.2,
		"claude-sonnet-5-6": 0.25,
		"claude-haiku-5-5":  0.012,
		"claude-opus-9":     0,
	}
	total := 0.0
	for _, m := range a.GetModels() {
		if usd, ok := want[m.GetModel()]; !ok || !near(m.GetApiCostUsd(), usd) {
			t.Errorf("%s: $%v, want $%v", m.GetModel(), m.GetApiCostUsd(), usd)
		}
		total += m.GetApiCostUsd()
	}
	if len(a.GetModels()) != 5 || !near(a.GetTotalApiCostUsd(), total) {
		t.Errorf("%d models, $%v in all, want $%v", len(a.GetModels()), a.GetTotalApiCostUsd(), total)
	}
	wantTokens(t, "tokens", a, 100000+300000+100000+120000+1000+5, 1000000, 11000)
}
