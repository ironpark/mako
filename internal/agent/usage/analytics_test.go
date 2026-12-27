package usage

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// scanUsage is a scan that is not stopped.
func scanUsage(t testing.TB, s *AnalyticsScanner, now time.Time, period string, roots []AnalyticsRoot, live []LiveSessionUsage) *protocol.UsageAnalytics {
	t.Helper()
	a, err := s.Scan(t.Context(), now, period, roots, live)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestRequestCost(t *testing.T) {
	cost, ok := requestCostUSD("claude", "claude-sonnet-4-6", tokens{input: 1_000_000, cached: 1_000_000, output: 100_000})
	if !ok {
		t.Fatal("expected known pricing for claude-sonnet-4-6")
	}
	want := 3.0 + 0.30 + 1.50
	if math.Abs(cost-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v", cost, want)
	}

	// Unknown model still falls back to provider pricing.
	fallback, ok := requestCostUSD("codex", "custom-codex-model", tokens{input: 1_000_000})
	if !ok || fallback <= 0 {
		t.Fatalf("expected provider fallback pricing, got (%v, %v)", fallback, ok)
	}

	if _, ok := requestCostUSD("unknown", "unknown-model", tokens{input: 100, output: 10}); ok {
		t.Fatal("expected unknown pricing for unknown provider and model")
	}
}

func TestAnalyticsScannerDailyWeeklyMonthlyAndCaching(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.Local)
	yesterday := now.AddDate(0, 0, -1)
	lastWeek := now.AddDate(0, 0, -8)

	// 1. Claude JSONL log with two assistant turns (one deduplicated by message.id).
	claudeRoot := filepath.Join(tmp, "claude")
	claudeProj := filepath.Join(claudeRoot, "projects", "proj-a")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeLog := filepath.Join(claudeProj, "sess-1.jsonl")
	claudeData := `{"type":"assistant","timestamp":"` + now.Format(time.RFC3339) + `","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"cache_creation_input_tokens":500,"cache_read_input_tokens":2000,"output_tokens":300}}}
{"type":"assistant","timestamp":"` + now.Format(time.RFC3339) + `","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"cache_creation_input_tokens":500,"cache_read_input_tokens":2000,"output_tokens":300}}}
{"type":"assistant","timestamp":"` + yesterday.Format(time.RFC3339) + `","message":{"id":"m2","model":"claude-opus-4-6","usage":{"input_tokens":2000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":500}}}
`
	if err := os.WriteFile(claudeLog, []byte(claudeData), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Codex rollout JSONL with cumulative token_count deltas across turns.
	codexRoot := filepath.Join(tmp, "codex")
	codexDir := filepath.Join(codexRoot, "sessions", "2026", "12", "11")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexLog := filepath.Join(codexDir, "rollout-2026-12-11-abc.jsonl")
	codexData := `{"type":"turn_context","payload":{"model":"gpt-5.3-codex"}}
{"timestamp":"` + now.Format(time.RFC3339) + `","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"cached_input_tokens":200,"output_tokens":400}}}}
{"timestamp":"` + lastWeek.Format(time.RFC3339) + `","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":2200,"cached_input_tokens":700,"output_tokens":900}}}}
`
	if err := os.WriteFile(codexLog, []byte(codexData), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Agy transcript_full.jsonl.
	agyRoot := filepath.Join(tmp, "agy")
	agyDir := filepath.Join(agyRoot, "brain", "conv-1", ".system_generated", "logs")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyLog := filepath.Join(agyDir, "transcript_full.jsonl")
	agyData := `{"type":"INIT","created_at":"` + now.Format(time.RFC3339) + `","model":"gemini-3-pro"}
{"type":"PLANNER_RESPONSE","input_tokens":800,"cache_read_tokens":200,"output_tokens":150}
`
	if err := os.WriteFile(agyLog, []byte(agyData), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := []AnalyticsRoot{
		{Agent: "claude", RootDir: claudeRoot},
		{Agent: "codex", RootDir: codexRoot},
		{Agent: "agy", RootDir: agyRoot},
	}
	live := []LiveSessionUsage{
		// Already covered by claudeLog -> must not double count.
		{Agent: "claude", LogPath: claudeLog, Timestamp: now, Usage: &protocol.Usage{Model: "claude-sonnet-4-6", Input: 99999}},
		// Live ACP/OMP session without log file -> included.
		{Agent: "omp", Timestamp: now, Usage: &protocol.Usage{Model: "claude-haiku-4-5", Input: 500, Output: 100}},
	}

	scanner := NewAnalyticsScanner()
	daily := scanUsage(t, scanner, now, "daily", roots, live)
	if daily.GetPeriod() != "daily" || len(daily.GetBuckets()) != 14 {
		t.Fatalf("unexpected daily period/buckets: %q / %d", daily.GetPeriod(), len(daily.GetBuckets()))
	}
	if daily.GetSessionsScanned() != 3 {
		t.Fatalf("sessions_scanned = %d, want 3", daily.GetSessionsScanned())
	}
	// Total input: claude(1500 + 2000) + codex((1200-200) + (1000-500)) + agy(800) + omp(500) = 6300
	if daily.GetTotalInput() != 6300 {
		t.Fatalf("total_input = %d, want 6300", daily.GetTotalInput())
	}
	// Total cached: claude(2000) + codex(700) + agy(200) = 2900
	if daily.GetTotalCachedInput() != 2900 {
		t.Fatalf("total_cached_input = %d, want 2900", daily.GetTotalCachedInput())
	}
	// Total output: claude(300 + 500) + codex(900) + agy(150) + omp(100) = 1950
	if daily.GetTotalOutput() != 1950 {
		t.Fatalf("total_output = %d, want 1950", daily.GetTotalOutput())
	}
	if daily.GetTotalApiCostUsd() <= 0 {
		t.Fatalf("expected positive total_api_cost_usd, got %v", daily.GetTotalApiCostUsd())
	}
	if len(daily.GetModels()) != 5 {
		t.Fatalf("models len = %d, want 5: %+v", len(daily.GetModels()), daily.GetModels())
	}
	var sumShare float64
	for _, m := range daily.GetModels() {
		sumShare += m.GetSharePct()
	}
	if math.Abs(sumShare-100.0) > 0.01 {
		t.Fatalf("model share sum = %v, want 100", sumShare)
	}

	weekly := scanUsage(t, scanner, now, "weekly", roots, live)
	if weekly.GetPeriod() != "weekly" || len(weekly.GetBuckets()) != 12 {
		t.Fatalf("unexpected weekly buckets: %q / %d", weekly.GetPeriod(), len(weekly.GetBuckets()))
	}
	monthly := scanUsage(t, scanner, now, "monthly", roots, live)
	if monthly.GetPeriod() != "monthly" || len(monthly.GetBuckets()) != 12 {
		t.Fatalf("unexpected monthly buckets: %q / %d", monthly.GetPeriod(), len(monthly.GetBuckets()))
	}
}

func TestAnalyticsScannerCompactsPerFileEventsAndPrunesDeleted(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 11, 15, 5, 0, 0, time.UTC)

	agyRoot := filepath.Join(tmp, "agy")
	agyDir := filepath.Join(agyRoot, "brain", "conv-many", ".system_generated", "logs")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyLog := filepath.Join(agyDir, "transcript_full.jsonl")
	var buf []byte
	buf = append(buf, `{"type":"INIT","created_at":"`+now.Format(time.RFC3339)+`","model":"gemini-3-pro"}`+"\n"...)
	for range 200 {
		buf = append(buf, `{"type":"TOOL_RESULT","payload":"ignored large payload"}`+"\n"...)
		buf = append(buf, `{"type":"PLANNER_RESPONSE","timestamp":"`+now.Format(time.RFC3339)+`","input_tokens":10,"cache_read_tokens":5,"output_tokens":2}`+"\n"...)
	}
	if err := os.WriteFile(agyLog, buf, 0o600); err != nil {
		t.Fatal(err)
	}

	scanner := NewAnalyticsScanner()
	roots := []AnalyticsRoot{{Agent: "agy", RootDir: agyRoot}}
	got := scanUsage(t, scanner, now, "daily", roots, nil)
	if got.GetTotalInput() != 2000 || got.GetTotalCachedInput() != 1000 || got.GetTotalOutput() != 400 {
		t.Fatalf("totals = (%d, %d, %d), want (2000, 1000, 400)", got.GetTotalInput(), got.GetTotalCachedInput(), got.GetTotalOutput())
	}
	cachedCount := len(scanner.files[filepath.Clean(agyLog)].count.events())
	if cachedCount != 1 {
		t.Fatalf("cached rolled-up events = %d, want 1", cachedCount)
	}

	// Deleting the log prunes its cached entry on next scan.
	if err := os.Remove(agyLog); err != nil {
		t.Fatal(err)
	}
	scanUsage(t, scanner, now, "daily", roots, nil)
	remaining := len(scanner.files)
	if remaining != 0 {
		t.Fatalf("remaining cached files after delete = %d, want 0", remaining)
	}
}
