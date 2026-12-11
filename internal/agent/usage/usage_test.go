package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCollectAgyUsage(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("SSH_TTY", "")

	var calls atomic.Int32
	c := NewCollector()
	c.RunCommand = func(_ context.Context, bin string, args []string, env map[string]string) ([]byte, error) {
		calls.Add(1)
		if got := strings.Join(args, " "); got != "-p /usage --output-format json" {
			t.Fatalf("unexpected agy args: %q", got)
		}
		return []byte(`{
			"status": "SUCCESS",
			"command": {
				"name": "usage",
				"data": {
					"groups": [
						{
							"name": "Gemini Models",
							"buckets": [
								{"id": "g-5h", "name": "5h Limit Remaining", "window": "5h", "remaining_fraction": 0.75, "reset_time": "2026-11-27T12:00:00Z"},
								{"id": "g-wk", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.4, "reset_time": "2026-12-01T00:00:00Z"},
								{"id": "g-off", "name": "Experimental", "window": "weekly", "disabled": true}
							]
						}
					]
				}
			}
		}`), nil
	}

	env := map[string]string{"SSH_TTY": "/dev/pts/3"}
	spec := AgentSpec{
		Name:       "agy",
		Program:    "/usr/local/bin/agy",
		Env:        env,
		SignInNote: "SSH session (SSH_TTY): uses token-file sign-in (may differ from desktop keyring)",
	}
	res := c.Collect(t.Context(), []AgentSpec{spec}, false)
	if len(res.GetAccounts()) != 1 {
		t.Fatalf("accounts len = %d, want 1", len(res.GetAccounts()))
	}
	acc := res.GetAccounts()[0]
	if acc.GetStatus() != "available" || !strings.Contains(acc.GetDetail(), "SSH_TTY") {
		t.Fatalf("acc = %+v", acc)
	}
	if len(acc.GetLimits()) != 3 {
		t.Fatalf("limits len = %d, want 3", len(acc.GetLimits()))
	}
	if acc.GetLimits()[0].GetGroup() != "Gemini" || acc.GetLimits()[0].GetUsed() != 25 || acc.GetLimits()[0].GetMinutes() != 300 {
		t.Fatalf("first limit = %+v", acc.GetLimits()[0])
	}
	if acc.GetLimits()[1].GetUsed() != 60 || acc.GetLimits()[1].GetMinutes() != 7*24*60 {
		t.Fatalf("second limit = %+v", acc.GetLimits()[1])
	}
	if !acc.GetLimits()[2].GetDisabled() {
		t.Fatalf("third limit should be disabled: %+v", acc.GetLimits()[2])
	}

	// Second call without refresh hits TTL cache.
	_ = c.Collect(t.Context(), []AgentSpec{spec}, false)
	if calls.Load() != 1 {
		t.Fatalf("expected cached call count 1, got %d", calls.Load())
	}
	// Different SignInNote misses cache and surfaces updated detail.
	otherSpec := spec
	otherSpec.SignInNote = "Local session: uses OS keyring sign-in"
	otherRes := c.Collect(t.Context(), []AgentSpec{otherSpec}, false)
	if calls.Load() != 2 {
		t.Fatalf("expected cache miss on different SignInNote (calls=%d)", calls.Load())
	}
	if got := otherRes.GetAccounts()[0].GetDetail(); got != otherSpec.SignInNote {
		t.Fatalf("detail = %q, want %q", got, otherSpec.SignInNote)
	}
	// Refresh bypasses cache.
	_ = c.Collect(t.Context(), []AgentSpec{spec}, true)
	if calls.Load() != 3 {
		t.Fatalf("expected refreshed call count 3, got %d", calls.Load())
	}
}

func TestCollectAgyUsageErrorFormattingWithSignInNote(t *testing.T) {
	c := NewCollector()
	c.RunCommand = func(_ context.Context, _ string, _ []string, _ map[string]string) ([]byte, error) {
		return []byte(`{"status":"FAILED","error":"not signed in"}`), nil
	}

	withoutNote := c.Collect(t.Context(), []AgentSpec{{Name: "agy", Program: "/usr/bin/agy"}}, true)
	if got := withoutNote.GetAccounts()[0].GetDetail(); got != "not signed in" {
		t.Fatalf("detail without note = %q, want %q", got, "not signed in")
	}

	withNote := c.Collect(t.Context(), []AgentSpec{{Name: "agy", Program: "/usr/bin/agy", SignInNote: "SSH session"}}, true)
	if got := withNote.GetAccounts()[0].GetDetail(); got != "not signed in (SSH session)" {
		t.Fatalf("detail with note = %q, want %q", got, "not signed in (SSH session)")
	}

	c.RunCommand = func(_ context.Context, _ string, _ []string, _ map[string]string) ([]byte, error) {
		return []byte(`not-json`), nil
	}
	badJSONNoNote := c.Collect(t.Context(), []AgentSpec{{Name: "agy", Program: "/usr/bin/agy"}}, true)
	if got := badJSONNoNote.GetAccounts()[0].GetDetail(); got != "Invalid agy usage JSON" {
		t.Fatalf("bad JSON detail without note = %q", got)
	}
	badJSONWithNote := c.Collect(t.Context(), []AgentSpec{{Name: "agy", Program: "/usr/bin/agy", SignInNote: "Local session"}}, true)
	if got := badJSONWithNote.GetAccounts()[0].GetDetail(); got != "Invalid agy usage JSON. Local session" {
		t.Fatalf("bad JSON detail with note = %q", got)
	}
}

func TestCollectClaudeUsageReconcilesLimitsAndHandles429(t *testing.T) {
	var hitCount atomic.Int32
	var return429 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("anthropic-beta") != claudeOAuthBetaHeader {
			t.Errorf("missing anthropic-beta header: %q", r.Header.Get("anthropic-beta"))
		}
		if return429.Load() {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"five_hour":      map[string]any{"utilization": 32.5, "resets_at": "2026-11-27T10:00:00Z"},
			"seven_day":      map[string]any{"utilization": 51.0, "resets_at": "2026-12-01T00:00:00Z"},
			"seven_day_opus": map[string]any{"utilization": 18.0, "resets_at": "2026-12-01T00:00:00Z"},
			"limits": []any{
				map[string]any{
					"kind":      "weekly_scoped",
					"percent":   22.0,
					"resets_at": "2026-12-01T00:00:00Z",
					"scope":     map[string]any{"model": map[string]any{"display_name": "Opus"}},
				},
				map[string]any{
					"kind":      "weekly_scoped",
					"percent":   10.0,
					"resets_at": "2026-12-01T00:00:00Z",
					"scope":     map[string]any{"surface": map[string]any{"id": "claude_code", "display_name": "Claude Code"}},
				},
				"malformed-entry-should-be-ignored",
			},
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.ClaudeEndpoint = srv.URL
	c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) {
		return `{"claudeAiOauth":{"accessToken":"tok-secret","subscriptionType":"max","rateLimitTier":"default_claude_max_5x"}}`, nil
	}

	res := c.Collect(t.Context(), []AgentSpec{{Name: "claude", Env: map[string]string{}}}, true)
	acc := res.GetAccounts()[0]
	if acc.GetStatus() != "available" || acc.GetPlan() != "Max 5x" {
		t.Fatalf("claude acc = %+v", acc)
	}
	// Expected: 5h, Weekly, Weekly Opus (reconciled to 22% from limits[]), Weekly Claude Code (surface) = 4 limits.
	if len(acc.GetLimits()) != 4 {
		t.Fatalf("limits len = %d, want 4: %+v", len(acc.GetLimits()), acc.GetLimits())
	}
	if acc.GetLimits()[2].GetGroup() != "Opus" || acc.GetLimits()[2].GetUsed() != 22 {
		t.Fatalf("reconciled Opus limit = %+v, want 22%%", acc.GetLimits()[2])
	}
	if acc.GetLimits()[3].GetGroup() != "Claude Code" || acc.GetLimits()[3].GetUsed() != 10 {
		t.Fatalf("surface limit = %+v", acc.GetLimits()[3])
	}

	// 429 triggers Retry-After backoff, preserves the last good snapshot as
	// stale fallback, and suppresses subsequent HTTP hits until expired.
	return429.Store(true)
	res2 := c.Collect(t.Context(), []AgentSpec{{Name: "claude", Env: map[string]string{}}}, true)
	acc2 := res2.GetAccounts()[0]
	if acc2.GetStatus() != "available" || len(acc2.GetLimits()) != 4 || acc2.GetPlan() != "Max 5x" {
		t.Fatalf("expected stale available snapshot on 429, got %+v", acc2)
	}
	if !strings.Contains(acc2.GetDetail(), "Cached snapshot") || !strings.Contains(acc2.GetDetail(), "429") {
		t.Fatalf("expected cached 429 detail, got %q", acc2.GetDetail())
	}
	hitsAfter429 := hitCount.Load()
	res3 := c.Collect(t.Context(), []AgentSpec{{Name: "claude", Env: map[string]string{}}}, true)
	if hitCount.Load() != hitsAfter429 {
		t.Fatalf("expected backoff to suppress HTTP request, hits went %d -> %d", hitsAfter429, hitCount.Load())
	}
	acc3 := res3.GetAccounts()[0]
	if acc3.GetStatus() != "available" || len(acc3.GetLimits()) != 4 {
		t.Fatalf("expected stale available snapshot during cooldown, got %+v", acc3)
	}
	if !strings.Contains(acc3.GetDetail(), "Rate limited") || strings.Count(acc3.GetDetail(), "Cached snapshot") != 1 {
		t.Fatalf("expected single non-nested cached rate-limited detail, got %q", acc3.GetDetail())
	}

	// Without any prior good snapshot, 429 still reports Status == "error".
	cold := NewCollector()
	cold.Now = func() time.Time { return now }
	cold.ClaudeEndpoint = srv.URL
	cold.ReadClaudeKeychain = c.ReadClaudeKeychain
	coldRes := cold.Collect(t.Context(), []AgentSpec{{Name: "claude", Env: map[string]string{}}}, true)
	if coldRes.GetAccounts()[0].GetStatus() != "error" || !strings.Contains(coldRes.GetAccounts()[0].GetDetail(), "429") {
		t.Fatalf("expected raw 429 error on cold cache, got %+v", coldRes.GetAccounts()[0])
	}
}

func TestCollectCodexUsageAndCredits(t *testing.T) {
	codexHome := t.TempDir()
	authJSON := `{"tokens":{"access_token":"codex-tok","account_id":"acct-42"}}`
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer codex-tok" || r.Header.Get("ChatGPT-Account-Id") != "acct-42" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if ua := r.Header.Get("User-Agent"); ua != "mako/"+config.Version {
			t.Errorf("User-Agent = %q, want mako's own", ua)
		}
		_, _ = w.Write([]byte(`{
			"plan_type": "pro",
			"rate_limit": {
				"primary_window": {"used_percent": 14, "limit_window_seconds": 18000, "reset_at": 1795700000},
				"secondary_window": {"used_percent": 48.5, "limit_window_seconds": 604800, "reset_at": 1796200000}
			},
			"code_review_rate_limit": {
				"primary_window": {"used_percent": 5, "limit_window_seconds": 604800, "reset_at": 1796200000}
			},
			"credits": {"balance": "12.50"}
		}`))
	}))
	defer srv.Close()

	c := NewCollector()
	c.CodexEndpoint = srv.URL
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{
			Kind:             appserver.CodexAuthChatGPT,
			AuthMethod:       "chatgpt",
			AccountType:      "chatgpt",
			PlanType:         "pro",
			ChatGPTAccountID: "acct-42",
		}
	}
	res := c.Collect(t.Context(), []AgentSpec{{Name: "codex", Program: "/bin/codex", Env: map[string]string{"CODEX_HOME": codexHome, "OPENAI_BASE_URL": ""}}}, true)
	acc := res.GetAccounts()[0]
	if acc.GetStatus() != "available" || acc.GetPlan() != "Pro" {
		t.Fatalf("codex acc = %+v", acc)
	}
	if acc.Credits == nil || acc.GetCredits() != 12.5 {
		t.Fatalf("credits = %v, want 12.5", acc.Credits)
	}
	if len(acc.GetLimits()) != 3 {
		t.Fatalf("limits len = %d, want 3", len(acc.GetLimits()))
	}
	if acc.GetLimits()[0].GetLabel() != "5h" || acc.GetLimits()[0].GetUsed() != 14 {
		t.Fatalf("primary limit = %+v", acc.GetLimits()[0])
	}
	if acc.GetLimits()[1].GetLabel() != "Weekly" || acc.GetLimits()[1].GetUsed() != 48.5 {
		t.Fatalf("secondary limit = %+v", acc.GetLimits()[1])
	}
	if acc.GetLimits()[2].GetGroup() != "Code review" || acc.GetLimits()[2].GetUsed() != 5 {
		t.Fatalf("code review limit = %+v", acc.GetLimits()[2])
	}
}

func TestDiskCachePersistsSnapshotsAndClaudeCooldown(t *testing.T) {
	cachePath := filepath.Join(t.TempDir(), "account-usage.json")
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	var claudeHits, agyHits atomic.Int32
	var return429 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claudeHits.Add(1)
		if return429.Load() {
			w.Header().Set("Retry-After", "180")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"five_hour": map[string]any{"utilization": 42.0, "resets_at": "2026-12-04T15:00:00Z"},
		})
	}))
	defer srv.Close()

	makeCollector := func() *Collector {
		c := NewCollector()
		c.CachePath = cachePath
		c.Now = func() time.Time { return now }
		c.ClaudeEndpoint = srv.URL
		c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) {
			return `{"claudeAiOauth":{"accessToken":"secret-disk-token","subscriptionType":"pro"}}`, nil
		}
		c.RunCommand = func(_ context.Context, _ string, _ []string, _ map[string]string) ([]byte, error) {
			agyHits.Add(1)
			return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini","buckets":[{"id":"g-5h","name":"5h","window":"5h","remaining_fraction":0.75,"reset_time":"2026-12-04T15:00:00Z"}]}]}}}`), nil
		}
		return c
	}

	specs := []AgentSpec{
		{Name: "claude", Env: map[string]string{"CLAUDE_CONFIG_DIR": "/tmp/claude-disk-test"}},
		{Name: "agy", Program: "/usr/local/bin/agy", Env: map[string]string{"ANTIGRAVITY_HOME": "/tmp/agy-disk-test"}},
	}

	c1 := makeCollector()
	_ = c1.Collect(t.Context(), specs, false)
	if claudeHits.Load() != 1 || agyHits.Load() != 1 {
		t.Fatalf("initial hits: claude=%d agy=%d, want 1/1", claudeHits.Load(), agyHits.Load())
	}

	// Trigger Claude 429 so cooldown is persisted alongside lastGood.
	return429.Store(true)
	_ = c1.Collect(t.Context(), specs[:1], true)
	if claudeHits.Load() != 2 {
		t.Fatalf("claude hits = %d, want 2", claudeHits.Load())
	}

	// Verify file permissions (0600) and no raw OAuth token on disk.
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", cachePath, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-disk-token") {
		t.Fatalf("raw OAuth token leaked into disk cache:\n%s", raw)
	}

	// Simulate daemon restart: brand-new Collector loads fresh Agy entry and
	// Claude cooldown + lastGood without hitting upstream.
	now = now.Add(45 * time.Second) // past Claude 30s error TTL, still inside 180s Retry-After and Agy 2m TTL
	c2 := makeCollector()
	res := c2.Collect(t.Context(), specs, false)
	if claudeHits.Load() != 2 {
		t.Fatalf("restarted collector ignored persisted 429 cooldown (hits=%d)", claudeHits.Load())
	}
	if agyHits.Load() != 1 {
		t.Fatalf("restarted collector ignored persisted Agy cache (hits=%d)", agyHits.Load())
	}
	if len(res.GetAccounts()) != 2 {
		t.Fatalf("accounts len = %d, want 2", len(res.GetAccounts()))
	}
	claudeAcc := res.GetAccounts()[0]
	if claudeAcc.GetStatus() != "available" || len(claudeAcc.GetLimits()) != 1 || claudeAcc.GetLimits()[0].GetUsed() != 42 {
		t.Fatalf("claude persisted stale fallback = %+v", claudeAcc)
	}
	if !strings.Contains(claudeAcc.GetDetail(), "Rate limited") {
		t.Fatalf("expected rate-limited detail after restart, got %q", claudeAcc.GetDetail())
	}
	agyAcc := res.GetAccounts()[1]
	if agyAcc.GetStatus() != "available" || len(agyAcc.GetLimits()) != 1 || agyAcc.GetLimits()[0].GetUsed() != 25 {
		t.Fatalf("agy persisted cache = %+v", agyAcc)
	}
}

func TestSingleflightCoalescesConcurrentRequestsAndHandlesCallerCancel(t *testing.T) {
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	c := NewCollector()
	c.RunCommand = func(ctx context.Context, _ string, _ []string, _ map[string]string) ([]byte, error) {
		runs.Add(1)
		startOnce.Do(func() { close(started) })
		select {
		case <-release:
			return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini","buckets":[{"id":"g-5h","name":"5h","window":"5h","remaining_fraction":0.5,"reset_time":"2026-12-04T15:00:00Z"}]}]}}}`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	spec := []AgentSpec{{Name: "agy", Program: "/usr/bin/agy"}}

	// Caller 1 cancels while Caller 2..8 remain waiting: shared flight must stay
	// alive and serve all remaining callers from a single upstream run.
	ctx1, cancel1 := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	results := make([]*protocol.AccountUsage, 8)
	for i := range results {
		ctx := t.Context()
		if i == 0 {
			ctx = ctx1
		}
		wg.Add(1)
		go func(idx int, cctx context.Context) {
			defer wg.Done()
			results[idx] = c.Collect(cctx, spec, false)
		}(i, ctx)
	}

	<-started
	// Give other goroutines a brief moment to join the inflight call before cancelling caller 0.
	time.Sleep(30 * time.Millisecond)
	cancel1()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if runs.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 8 concurrent calls into 1, got %d", runs.Load())
	}
	for i := 1; i < len(results); i++ {
		if len(results[i].GetAccounts()) != 1 || results[i].GetAccounts()[0].GetLimits()[0].GetUsed() != 50 {
			t.Fatalf("caller %d got unexpected result: %+v", i, results[i])
		}
	}

	// Single waiter cancellation aborts upstream fetch and does not poison cache.
	aborted := make(chan struct{})
	c2 := NewCollector()
	c2.RunCommand = func(ctx context.Context, _ string, _ []string, _ map[string]string) ([]byte, error) {
		<-ctx.Done()
		close(aborted)
		return nil, ctx.Err()
	}
	soloCtx, soloCancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(20 * time.Millisecond)
		soloCancel()
	}()
	soloRes := c2.Collect(soloCtx, spec, false)
	if len(soloRes.GetAccounts()) != 0 {
		t.Fatalf("cancelled solo call returned accounts: %+v", soloRes)
	}
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("shared fetch was not cancelled when sole waiter cancelled")
	}
}

func TestStaleOnErrorClearedOnAuthRejectionAndMaxStaleAge(t *testing.T) {
	var mode atomic.Int32 // 0=ok, 1=503, 2=401
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"five_hour": map[string]any{"utilization": 30.0, "resets_at": "2026-12-04T15:00:00Z"},
			})
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.MaxStaleAge = 1 * time.Hour
	c.ClaudeEndpoint = srv.URL
	c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) {
		return `{"claudeAiOauth":{"accessToken":"tok-stale","subscriptionType":"max"}}`, nil
	}
	spec := []AgentSpec{{Name: "claude", Env: map[string]string{}}}

	// Seed good snapshot.
	res := c.Collect(t.Context(), spec, true)
	if res.GetAccounts()[0].GetStatus() != "available" {
		t.Fatalf("seed = %+v", res.GetAccounts()[0])
	}

	// Transient 503 preserves stale snapshot within MaxStaleAge.
	mode.Store(1)
	now = now.Add(5 * time.Minute)
	res503 := c.Collect(t.Context(), spec, false)
	if acc := res503.GetAccounts()[0]; acc.GetStatus() != "available" || len(acc.GetLimits()) != 1 || !strings.Contains(acc.GetDetail(), "HTTP 503") {
		t.Fatalf("expected stale fallback on 503, got %+v", acc)
	}

	// Beyond MaxStaleAge, 503 returns raw error.
	now = now.Add(2 * time.Hour)
	resExpired := c.Collect(t.Context(), spec, false)
	if acc := resExpired.GetAccounts()[0]; acc.GetStatus() != "error" {
		t.Fatalf("expected raw error past MaxStaleAge, got %+v", acc)
	}

	// Re-seed good snapshot, then receive 401 -> must clear lastGood (no stale data).
	mode.Store(0)
	_ = c.Collect(t.Context(), spec, true)
	mode.Store(2)
	res401 := c.Collect(t.Context(), spec, true)
	if acc := res401.GetAccounts()[0]; acc.GetStatus() != "unavailable" || len(acc.GetLimits()) != 0 {
		t.Fatalf("expected unavailable with cleared limits on 401, got %+v", acc)
	}
	// Subsequent transient error must not resurrect the cleared pre-401 snapshot.
	mode.Store(1)
	resAfter401 := c.Collect(t.Context(), spec, true)
	if acc := resAfter401.GetAccounts()[0]; acc.GetStatus() != "error" {
		t.Fatalf("expected raw error after 401 cleared lastGood, got %+v", acc)
	}
}

func TestRecordSessionLimitsOverlayFallbackAndIsolation(t *testing.T) {
	var apiHits atomic.Int32
	var failAPI atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		if failAPI.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"five_hour":      map[string]any{"utilization": 20.0, "resets_at": "2026-12-04T15:00:00Z"},
			"seven_day":      map[string]any{"utilization": 40.0, "resets_at": "2026-12-10T00:00:00Z"},
			"seven_day_opus": map[string]any{"utilization": 15.0, "resets_at": "2026-12-10T00:00:00Z"},
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.ClaudeEndpoint = srv.URL
	c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) {
		return `{"claudeAiOauth":{"accessToken":"tok-live","subscriptionType":"max","rateLimitTier":"default_claude_max_5x"}}`, nil
	}

	defaultEnv := map[string]string{"CLAUDE_CONFIG_DIR": "/tmp/claude-default"}
	otherEnv := map[string]string{"CLAUDE_CONFIG_DIR": "/tmp/claude-other"}
	customEnv := map[string]string{"CLAUDE_CONFIG_DIR": "/tmp/claude-default", "ANTHROPIC_BASE_URL": "https://proxy.example.com"}

	// 1. Seed API snapshot (Plan + 5h + Weekly + Opus).
	spec := []AgentSpec{{Name: "claude", Env: defaultEnv}}
	_ = c.Collect(t.Context(), spec, false)
	if apiHits.Load() != 1 {
		t.Fatalf("apiHits = %d, want 1", apiHits.Load())
	}

	// 2. Session on a different config dir or custom endpoint must NOT pollute defaultEnv.
	now = now.Add(30 * time.Second)
	c.RecordSessionLimits(AccountOf("claude", otherEnv), []*protocol.RateLimit{{Minutes: 300, Used: 99, Resets: 1796396400}})
	c.RecordSessionLimits(AccountOf("claude", customEnv), []*protocol.RateLimit{{Minutes: 300, Used: 98, Resets: 1796396400}})
	resIsolated := c.Collect(t.Context(), spec, false)
	if got := resIsolated.GetAccounts()[0].GetLimits()[0].GetUsed(); got != 20 {
		t.Fatalf("isolated account polluted: 5h used = %v, want 20", got)
	}

	// 3. Matching live session updates 5h/Weekly in real time, preserves Plan & Opus,
	// and avoids extra upstream API calls past the 2m TTL (up to maxOverlayRefreshAge).
	now = now.Add(3 * time.Minute) // past 2m API TTL
	c.RecordSessionLimits(AccountOf("claude", defaultEnv), []*protocol.RateLimit{
		{Minutes: 300, Used: 67.5, Resets: 1796396400},
		{Minutes: 10080, Used: 55.0, Resets: 1796860800},
	})
	resLive := c.Collect(t.Context(), spec, false)
	if apiHits.Load() != 1 {
		t.Fatalf("expected live session overlay to avoid API call, apiHits = %d", apiHits.Load())
	}
	acc := resLive.GetAccounts()[0]
	if acc.GetPlan() != "Max 5x" || len(acc.GetLimits()) != 3 {
		t.Fatalf("plan/limits lost after overlay: %+v", acc)
	}
	if acc.GetLimits()[0].GetUsed() != 67.5 || acc.GetLimits()[1].GetUsed() != 55.0 || acc.GetLimits()[2].GetGroup() != "Opus" || acc.GetLimits()[2].GetUsed() != 15.0 {
		t.Fatalf("unexpected overlaid limits: %+v", acc.GetLimits())
	}

	// 4. Cold collector with failing API falls back to synthesized live session limits.
	failAPI.Store(true)
	c2 := NewCollector()
	c2.Now = func() time.Time { return now }
	c2.ClaudeEndpoint = srv.URL
	c2.ReadClaudeKeychain = c.ReadClaudeKeychain
	c2.RecordSessionLimits(AccountOf("claude", defaultEnv), []*protocol.RateLimit{
		{Minutes: 300, Used: 72, Resets: 1796396400},
	})
	resSynth := c2.Collect(t.Context(), spec, false)
	synthAcc := resSynth.GetAccounts()[0]
	if synthAcc.GetStatus() != "available" || len(synthAcc.GetLimits()) != 1 || synthAcc.GetLimits()[0].GetUsed() != 72 {
		t.Fatalf("expected synthesized live session fallback, got %+v", synthAcc)
	}
	if !strings.Contains(synthAcc.GetDetail(), "From active session") {
		t.Fatalf("expected active-session fallback detail, got %q", synthAcc.GetDetail())
	}
}

func TestCollectCachedUsesSessionLimitsAndCacheWithoutUpstream(t *testing.T) {
	now := time.Unix(1796390000, 0)
	var upstreamCalls atomic.Int32
	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.RunCommand = func(context.Context, string, []string, map[string]string) ([]byte, error) {
		upstreamCalls.Add(1)
		t.Fatal("CollectCached must not run subprocesses")
		return nil, nil
	}
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		upstreamCalls.Add(1)
		t.Fatal("CollectCached must not probe codex auth")
		return appserver.EffectiveAuth{}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		t.Fatal("CollectCached must not call upstream HTTP endpoints")
	}))
	defer srv.Close()
	c.ClaudeEndpoint = srv.URL
	c.CodexEndpoint = srv.URL

	defaultEnv := map[string]string{"HOME": t.TempDir()}
	customEnv := map[string]string{"HOME": defaultEnv["HOME"], "ANTHROPIC_BASE_URL": "https://proxy.example.com"}
	specs := []AgentSpec{
		{Name: "claude", Env: defaultEnv},
		{Name: "codex", Env: defaultEnv},
		{Name: "agy", Env: defaultEnv},
	}

	// Empty cache and no live session observations returns empty accounts without upstream calls.
	empty := c.CollectCached(specs)
	if len(empty.GetAccounts()) != 0 {
		t.Fatalf("expected 0 cached accounts initially, got %d", len(empty.GetAccounts()))
	}

	// Recording live session limits synthesizes an available snapshot immediately.
	c.RecordSessionLimits(AccountOf("claude", defaultEnv), []*protocol.RateLimit{
		{Minutes: 300, Used: 38, Resets: now.Add(2 * time.Hour).Unix()},
	})
	got := c.CollectCached(specs)
	if len(got.GetAccounts()) != 1 {
		t.Fatalf("expected 1 synthesized account, got %d", len(got.GetAccounts()))
	}
	acc := got.GetAccounts()[0]
	if acc.GetAgent() != "claude" || acc.GetStatus() != "available" || len(acc.GetLimits()) != 1 || acc.GetLimits()[0].GetUsed() != 38 {
		t.Fatalf("unexpected synthesized account: %+v", acc)
	}
	if !strings.Contains(acc.GetDetail(), "From active session") {
		t.Fatalf("expected active-session detail, got %q", acc.GetDetail())
	}

	// Custom endpoints must not synthesize from session limits.
	c.RecordSessionLimits(AccountOf("claude", customEnv), []*protocol.RateLimit{
		{Minutes: 300, Used: 50},
	})
	customRes := c.CollectCached([]AgentSpec{{Name: "claude", Env: customEnv}})
	if len(customRes.GetAccounts()) != 0 {
		t.Fatalf("expected no synthesized account for custom endpoint, got %+v", customRes.GetAccounts())
	}

	if upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls, got %d", upstreamCalls.Load())
	}
}

func FuzzDiskCacheLoad(f *testing.F) {
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":1,"entries":{"abc":{"usage":{"agent":"claude","status":"available"}}}}`))
	f.Add([]byte(`{"version":999,"entries":{"x":{}}}`))
	f.Add([]byte(`not json at all`))
	f.Add([]byte(`{"version":1,"claude_limited_until":{"tok":-1}}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		p := filepath.Join(t.TempDir(), "account-usage.json")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		c := NewCollector()
		c.CachePath = p
		c.RunCommand = func(context.Context, string, []string, map[string]string) ([]byte, error) {
			return []byte(`{"status":"FAILED","error":"offline"}`), nil
		}
		_ = c.Collect(context.Background(), []AgentSpec{{Name: "agy", Program: "/usr/bin/agy"}}, false)
	})
}
