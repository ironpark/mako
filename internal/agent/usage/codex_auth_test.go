package usage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCollectCodexEphemeralStoreBlocksStaleAuthJSONAndSessionSynthesis(t *testing.T) {
	noInheritedKeys(t)
	codexHome := t.TempDir()
	// Stale OAuth auth.json sitting on disk.
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"tokens":{"access_token":"stale-oauth-tok","account_id":"acct-stale"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewCollector()
	c.CodexEndpoint = srv.URL
	c.QueryCodexAuthStdio = func(_ context.Context, argv []string, _ map[string]string, _ string) (appserver.EffectiveAuth, error) {
		// Verify -c cli_auth_credentials_store=ephemeral was forwarded to the probe.
		if !strings.Contains(strings.Join(argv, " "), "cli_auth_credentials_store=ephemeral") {
			t.Errorf("probe argv missing ephemeral store override: %q", argv)
		}
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn}, nil
	}

	spec := AgentSpec{
		Name:    "codex",
		Program: "/usr/local/bin/codex",
		Command: []string{"/usr/local/bin/codex"},
		Args:    []string{"-c", "cli_auth_credentials_store=ephemeral"},
		Env:     map[string]string{"CODEX_HOME": codexHome},
	}

	// Even if sessionLimits holds an entry under the same acctHash, an explicit
	// "Not logged in" result must NEVER synthesize limits from sessionLimits.
	c.RecordSessionLimits(c.AccountOfSpec(spec), fiveHour(65))

	res := c.Collect(t.Context(), []AgentSpec{spec}, true)
	acc := res.GetAccounts()[0]
	if apiHits.Load() != 0 {
		t.Fatalf("wham/usage was called %d times despite ephemeral Not logged in", apiHits.Load())
	}
	if acc.GetStatus() != "unavailable" || len(acc.GetLimits()) != 0 {
		t.Fatalf("ephemeral Not logged in synthesized or returned limits: %+v", acc)
	}
}

func TestCollectCodexProviderVsLoginPrioritizesAppServerOverLoginStatus(t *testing.T) {
	noInheritedKeys(t)
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"tokens":{"access_token":"tok","account_id":"acct-1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var apiHits, loginStatusHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		apiHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// 1st priority app-server --stdio says external provider gcp; login status
	// would falsely say "Logged in using ChatGPT" and must NOT be trusted/called.
	c := NewCollector()
	c.CodexEndpoint = srv.URL
	c.QueryCodexAuthStdio = func(context.Context, []string, map[string]string, string) (appserver.EffectiveAuth, error) {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthExternalProv, Provider: "gcp", Via: "Vertex AI"}, nil
	}
	c.RunCodexLoginStatus = func(context.Context, []string, map[string]string) (string, string, error) {
		loginStatusHits.Add(1)
		return "", "Logged in using ChatGPT\n", nil
	}

	spec := AgentSpec{
		Name:    "codex",
		Program: "/usr/local/bin/codex",
		Env:     map[string]string{"CODEX_HOME": codexHome},
	}
	acc := c.Collect(t.Context(), []AgentSpec{spec}, true).GetAccounts()[0]
	if apiHits.Load() != 0 || loginStatusHits.Load() != 0 {
		t.Fatalf("apiHits=%d loginStatusHits=%d, want 0/0", apiHits.Load(), loginStatusHits.Load())
	}
	if acc.GetStatus() != "unavailable" || !strings.Contains(acc.GetDetail(), "Vertex AI") {
		t.Fatalf("acc = %+v, want unavailable Vertex AI", acc)
	}

	// Legacy fallback: when app-server --stdio fails cleanly (unsupported older CLI),
	// fall back to exact-string `codex login status`.
	c2 := NewCollector()
	c2.CodexEndpoint = srv.URL
	c2.QueryCodexAuthStdio = func(context.Context, []string, map[string]string, string) (appserver.EffectiveAuth, error) {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}, errors.New("unrecognized subcommand app-server")
	}
	c2.RunCodexLoginStatus = func(_ context.Context, argv []string, _ map[string]string) (string, string, error) {
		for _, a := range argv {
			if a == "--strict-config" || a == "-p" || a == "--profile" {
				t.Errorf("login status received forbidden flag %q in %q", a, argv)
			}
		}
		return "", "API key configured - sk-test-***1234\nAuthentication is checked when you send a request.\n", nil
	}
	specLegacy := AgentSpec{
		Name:    "codex",
		Program: "/usr/local/bin/codex",
		Args:    []string{"--enable", "foo", "-c", "model_reasoning_effort=\"high\""},
		Env:     map[string]string{"CODEX_HOME": codexHome},
	}
	acc2 := c2.Collect(t.Context(), []AgentSpec{specLegacy}, true).GetAccounts()[0]
	if apiHits.Load() != 0 {
		t.Fatalf("apiHits = %d, want 0 for API key fallback", apiHits.Load())
	}
	if acc2.GetStatus() != "unavailable" || !strings.Contains(acc2.GetDetail(), "API key") {
		t.Fatalf("legacy fallback acc = %+v, want unavailable API key", acc2)
	}
}

func TestCollectCodexNoHomeFallbackWhenCodexHomeSet(t *testing.T) {
	noInheritedKeys(t)
	homeDir := t.TempDir()
	defaultCodexDir := filepath.Join(homeDir, ".codex")
	if err := os.MkdirAll(defaultCodexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultCodexDir, "auth.json"), []byte(`{"tokens":{"access_token":"home-tok","account_id":"home-acct"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	customCodexHome := t.TempDir() // intentionally has NO auth.json

	tok, acct := loadCodexAuth(map[string]string{"HOME": homeDir, "CODEX_HOME": customCodexHome})
	if tok != "" || acct != "" {
		t.Fatalf("loadCodexAuth fell back to ~/.codex when CODEX_HOME was set: tok=%q acct=%q", tok, acct)
	}
	// Without CODEX_HOME, ~/.codex/auth.json IS read.
	tok2, acct2 := loadCodexAuth(map[string]string{"HOME": homeDir, "CODEX_HOME": ""})
	if tok2 != "home-tok" || acct2 != "home-acct" {
		t.Fatalf("loadCodexAuth without CODEX_HOME = (%q, %q), want (home-tok, home-acct)", tok2, acct2)
	}
}

func TestCollectCodexAccessTokenHMACIsolationAndPersistence(t *testing.T) {
	noInheritedKeys(t)
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "account-usage.json")
	keyPath := filepath.Join(dir, "usage-hmac.key")
	codexHome := t.TempDir()

	c1 := NewCollector()
	c1.CachePath = cachePath
	c1.HMACKeyPath = keyPath
	c1.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, PlanType: "pro"}
	}

	tokA := "cpat_secret_token_alpha_1111"
	tokB := "cpat_secret_token_beta_2222"
	envPlain := map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": ""}
	envA := map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": tokA}
	envB := map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": tokB}

	acctPlain := c1.AccountOf("codex", envPlain)
	acctA := c1.AccountOf("codex", envA)
	acctB := c1.AccountOf("codex", envB)
	if acctA.Hash == acctB.Hash || acctA.Hash == acctPlain.Hash || acctB.Hash == acctPlain.Hash {
		t.Fatalf("expected distinct HMAC-isolated hashes: plain=%s A=%s B=%s", acctPlain.Hash, acctA.Hash, acctB.Hash)
	}

	// Verify 0600 32-byte key file persisted.
	st, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", keyPath, err)
	}
	if st.Size() != 32 {
		t.Fatalf("key size = %d, want 32", st.Size())
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %o, want 0600", st.Mode().Perm())
	}

	// Verify token A limits never leak to token B or plain account.
	c1.RecordSessionLimits(acctA, fiveHour(73))
	resA := c1.Collect(t.Context(), []AgentSpec{{Name: "codex", Program: "/bin/codex", Env: envA}}, true).GetAccounts()[0]
	resB := c1.Collect(t.Context(), []AgentSpec{{Name: "codex", Program: "/bin/codex", Env: envB}}, true).GetAccounts()[0]
	if resA.GetStatus() != "available" || len(resA.GetLimits()) != 1 || resA.GetLimits()[0].GetUsed() != 73 {
		t.Fatalf("tokA usage = %+v, want 73%% from session", resA)
	}
	if resB.GetStatus() != "unavailable" || len(resB.GetLimits()) != 0 {
		t.Fatalf("tokB took tokA's limits: %+v", resB)
	}

	// Verify neither raw token nor unsalted SHA-256 appears in disk cache or encoded Account.
	rawDisk, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	encA := acctA.Encode()
	for _, secret := range []string{tokA, tokB, sha256Hex(tokA), sha256Hex(tokB)} {
		if strings.Contains(string(rawDisk), secret) {
			t.Fatalf("disk cache leaked token or unsalted sha256 (%q)", secret)
		}
		if strings.Contains(encA, secret) {
			t.Fatalf("encoded Account leaked token or unsalted sha256 (%q)", secret)
		}
	}

	// Simulated daemon restart: new Collector pointing at same dir reproduces identical Hash for tokA.
	c2 := NewCollector()
	c2.CachePath = cachePath
	c2.HMACKeyPath = keyPath
	if got := c2.AccountOf("codex", envA).Hash; got != acctA.Hash {
		t.Fatalf("restarted Collector hash = %s, want %s", got, acctA.Hash)
	}
}

func TestCollectCodexUICacheIsolatedFromSessionUncachedProbe(t *testing.T) {
	noInheritedKeys(t)
	codexHome := t.TempDir()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	var currentKind atomic.Int32
	currentKind.Store(int32(appserver.CodexAuthChatGPT))
	var probeCalls atomic.Int32

	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		probeCalls.Add(1)
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthKind(currentKind.Load())}
	}

	spec := AgentSpec{Name: "codex", Program: "/bin/codex", Env: map[string]string{"CODEX_HOME": codexHome}}
	// Warm UI cache with ChatGPT.
	_ = c.Collect(t.Context(), []AgentSpec{spec}, false)
	if probeCalls.Load() != 1 {
		t.Fatalf("probeCalls = %d, want 1", probeCalls.Load())
	}

	// Underlying Codex auth changes to NotLoggedIn.
	currentKind.Store(int32(appserver.CodexAuthNotLoggedIn))

	// Session uncached probe MUST bypass UI auth cache and see NotLoggedIn immediately.
	sessAuth := c.ProbeCodexAuthUncached(t.Context(), []string{"/bin/codex"}, nil, spec.Env)
	if sessAuth.Kind != appserver.CodexAuthNotLoggedIn {
		t.Fatalf("ProbeCodexAuthUncached = %v, want NotLoggedIn (read stale UI cache?)", sessAuth.Kind)
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("expected uncached probe call, probeCalls = %d", probeCalls.Load())
	}

	// UI auth cache entry was NOT overwritten by the session probe; non-refresh
	// UI probe within TTL still sees cached ChatGPT without another probe.
	uiAuth := c.probeCodexAuthForUI(t.Context(), spec, false)
	if uiAuth.Kind != appserver.CodexAuthChatGPT {
		t.Fatalf("UI cache polluted by uncached session probe: got %v", uiAuth.Kind)
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("expected UI cache hit, probeCalls = %d", probeCalls.Load())
	}
}

func TestCollectCodexCrossAccountProviderAccountIDGuard(t *testing.T) {
	noInheritedKeys(t)
	codexHome := t.TempDir()
	// auth.json belongs to acct-B.
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"tokens":{"access_token":"tok-b","account_id":"acct-B"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		if r.Header.Get("ChatGPT-Account-Id") != "acct-B" {
			t.Errorf("unexpected ChatGPT-Account-Id: %q", r.Header.Get("ChatGPT-Account-Id"))
		}
		_, _ = w.Write([]byte(`{
			"plan_type": "pro",
			"rate_limit": {"primary_window": {"used_percent": 15, "limit_window_seconds": 18000, "reset_at": 1796396400}}
		}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.CodexEndpoint = srv.URL
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{
			Kind:             appserver.CodexAuthChatGPT,
			PlanType:         "pro",
			ChatGPTAccountID: "acct-B",
		}
	}

	env := map[string]string{"CODEX_HOME": codexHome}
	spec := AgentSpec{Name: "codex", Program: "/bin/codex", Env: env}

	// Session A on the same CODEX_HOME (stale in-memory token for acct-A) reports 85%.
	acctA := c.AccountOfSpec(spec)
	acctA.ProviderAccountID = "acct-A"
	c.RecordSessionLimits(acctA, fiveHour(85))

	// UI collects for acct-B: must show 15% from acct-B, NOT Session A's 85%!
	acc := c.Collect(t.Context(), []AgentSpec{spec}, true).GetAccounts()[0]
	if acc.GetStatus() != "available" || len(acc.GetLimits()) != 1 || acc.GetLimits()[0].GetUsed() != 15 {
		t.Fatalf("acct-B polluted by acct-A session: %+v", acc)
	}

	// Further reports from Session A (acct-A) must NOT overlay acct-B's cached snapshot.
	now = now.Add(30 * time.Second)
	c.RecordSessionLimits(acctA, fiveHour(92))
	acc2 := c.Collect(t.Context(), []AgentSpec{spec}, false).GetAccounts()[0]
	if acc2.GetLimits()[0].GetUsed() != 15 {
		t.Fatalf("acct-B cache overlaid by acct-A session: %+v", acc2)
	}

	// Reports from matching acct-B session DO overlay in real time.
	acctB := c.AccountOfSpec(spec)
	acctB.ProviderAccountID = "acct-B"
	now = now.Add(30 * time.Second)
	c.RecordSessionLimits(acctB, fiveHour(44))
	acc3 := c.Collect(t.Context(), []AgentSpec{spec}, false).GetAccounts()[0]
	if acc3.GetLimits()[0].GetUsed() != 44 {
		t.Fatalf("matching acct-B session failed to overlay: %+v", acc3)
	}

	// A subsequent report from stale Session A (acct-A) on the same CODEX_HOME
	// must NOT evict acct-B's live observation when UI synthesizes for acct-B
	// (e.g. keyring-backed ChatGPT auth without auth.json).
	now = now.Add(10 * time.Second)
	c.RecordSessionLimits(acctA, fiveHour(95))
	acc4 := c.Collect(t.Context(), []AgentSpec{spec}, false).GetAccounts()[0]
	if acc4.GetLimits()[0].GetUsed() != 44 {
		t.Fatalf("stale acct-A report overlaid acct-B cache: %+v", acc4)
	}
	noFileSpec := AgentSpec{Name: "codex", Program: "/bin/codex", Env: map[string]string{"CODEX_HOME": t.TempDir()}}
	noFileAcctB := c.AccountOfSpec(noFileSpec)
	noFileAcctB.ProviderAccountID = "acct-B"
	noFileAcctA := c.AccountOfSpec(noFileSpec)
	noFileAcctA.ProviderAccountID = "acct-A"
	c.RecordSessionLimits(noFileAcctB, fiveHour(44))
	now = now.Add(10 * time.Second)
	c.RecordSessionLimits(noFileAcctA, fiveHour(95))
	acc5 := c.Collect(t.Context(), []AgentSpec{noFileSpec}, true).GetAccounts()[0]
	if acc5.GetStatus() != "available" || len(acc5.GetLimits()) != 1 || acc5.GetLimits()[0].GetUsed() != 44 {
		t.Fatalf("stale acct-A report evicted or polluted acct-B's live observation: %+v", acc5)
	}

	// If auth.json on disk mismatches probed ChatGPTAccountID, auth.json token is NEVER sent to wham/usage.
	cMismatch := NewCollector()
	cMismatch.Now = func() time.Time { return now }
	cMismatch.CodexEndpoint = srv.URL
	cMismatch.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, PlanType: "pro", ChatGPTAccountID: "acct-C"}
	}
	cMismatch.RecordSessionLimits(acctA, fiveHour(88))
	beforeHits := apiHits.Load()
	accC := cMismatch.Collect(t.Context(), []AgentSpec{spec}, true).GetAccounts()[0]
	if apiHits.Load() != beforeHits {
		t.Fatal("wham/usage called with mismatched auth.json account_id")
	}
	if accC.GetStatus() != "unavailable" || len(accC.GetLimits()) != 0 {
		t.Fatalf("acct-C synthesized mismatched acct-A limits: %+v", accC)
	}
}

func TestBoundedSubprocessRunnerDeadlineAndOutputCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process-group and pipe test")
	}

	// 1. Subprocess spawning a grandchild holding stdout/stderr open must finish within deadline + WaitDelay.
	tctx, tcancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer tcancel()
	start := time.Now()
	out := runBoundedCommand(tctx, "/bin/sh", []string{"-c", "(sleep 30) & wait"}, nil)
	took := time.Since(start)
	if out.Err == nil {
		t.Fatalf("expected timeout error, got nil (out=%+v)", out)
	}
	if took > 2*time.Second {
		t.Fatalf("runBoundedCommand took %v, expected bounded timeout + WaitDelay", took)
	}

	// 2. Output size capped strictly at 1 MiB per stream (stdout and stderr).
	capCtx, capCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer capCancel()
	outCap := runBoundedCommand(capCtx, "/bin/sh", []string{
		"-c",
		"dd if=/dev/zero bs=65536 count=32 2>/dev/null | tr '\\0' 'a'; dd if=/dev/zero bs=65536 count=32 2>/dev/null | tr '\\0' 'b' >&2",
	}, nil)
	if outCap.Err != nil {
		t.Fatalf("bounded output command err: %v", outCap.Err)
	}
	if len(outCap.Stdout) != maxUsageSubprocessOutputBytes {
		t.Fatalf("stdout len = %d, want exact cap %d", len(outCap.Stdout), maxUsageSubprocessOutputBytes)
	}
	if len(outCap.Stderr) != maxUsageSubprocessOutputBytes {
		t.Fatalf("stderr len = %d, want exact cap %d", len(outCap.Stderr), maxUsageSubprocessOutputBytes)
	}
}

func TestParseCodexLoginStatusExactStrings(t *testing.T) {
	cases := []struct {
		in   string
		want appserver.CodexAuthKind
	}{
		{"Not logged in\n", appserver.CodexAuthNotLoggedIn},
		{"  Not logged in\r\n", appserver.CodexAuthNotLoggedIn},
		{"Logged in using ChatGPT\n", appserver.CodexAuthChatGPT},
		{"Logged in using personal access token\n", appserver.CodexAuthChatGPT},
		{"Logged in using access token\n", appserver.CodexAuthUnsupported},
		{"Logged in using workload identity\n", appserver.CodexAuthExternalProv},
		{"Logged in using an API key\n", appserver.CodexAuthAPIKey},
		{"Logged in using Amazon Bedrock API key\n", appserver.CodexAuthExternalProv},
		{"Logged in using Amazon Bedrock AWS access keys\n", appserver.CodexAuthExternalProv},
		{"API key configured (run codex login to use ChatGPT)\n", appserver.CodexAuthAPIKey},
		{"API key configured - sk-test-***67890\nAuthentication is checked when you send a request.\n", appserver.CodexAuthAPIKey},
		{"API key configured - ***\n", appserver.CodexAuthAPIKey},
		// Substring / decorated traps must ALL fail closed (CodexAuthUnknown).
		{"Error: Logged in using ChatGPT\n", appserver.CodexAuthUnknown},
		{"Logged in using ChatGPT (expired)\n", appserver.CodexAuthUnknown},
		{"Logged in using ChatGPT\nextra line\n", appserver.CodexAuthUnknown},
		{"warning\nLogged in using ChatGPT\n", appserver.CodexAuthUnknown},
		{"Not logged in: retry\n", appserver.CodexAuthUnknown},
		{"API key configured - plain-no-mask\n", appserver.CodexAuthUnknown},
		{"API key configured - ***\nextra junk\n", appserver.CodexAuthUnknown},
		{"", appserver.CodexAuthUnknown},
	}

	for _, tc := range cases {
		if got := ParseCodexLoginStatus(tc.in).Kind; got != tc.want {
			t.Errorf("ParseCodexLoginStatus(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func FuzzParseCodexLoginStatus(f *testing.F) {
	seeds := []string{
		"",
		"Not logged in",
		"Logged in using ChatGPT",
		"Logged in using personal access token",
		"Logged in using access token",
		"Logged in using workload identity",
		"Logged in using an API key",
		"Logged in using Amazon Bedrock API key",
		"Logged in using Amazon Bedrock AWS access keys",
		"API key configured (run codex login to use ChatGPT)",
		"API key configured - ***",
		"API key configured - sk-test-***67890\nAuthentication is checked when you send a request.",
		"Error: Logged in using ChatGPT",
		"Logged in using ChatGPT\nextra",
		"API key configured - ***\nUnexpected second line",
		"\r\n  Logged in using ChatGPT  \r\n",
		"Not logged in\x00extra",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got := ParseCodexLoginStatus(raw)
		norm := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n"))

		// Oracle 1: ChatGPT is ONLY returned for exact trimmed ChatGPT / PAT strings.
		wantChatGPT := norm == "Logged in using ChatGPT" || norm == "Logged in using personal access token"
		if got.IsChatGPT() != wantChatGPT {
			t.Fatalf("ParseCodexLoginStatus(%q).IsChatGPT() = %v, want %v", raw, got.IsChatGPT(), wantChatGPT)
		}

		// Oracle 2: NotLoggedIn is ONLY returned for exact trimmed "Not logged in".
		if (got.Kind == appserver.CodexAuthNotLoggedIn) != (norm == "Not logged in") {
			t.Fatalf("ParseCodexLoginStatus(%q).Kind = %v, want NotLoggedIn iff exact", raw, got.Kind)
		}

		// Oracle 3: Decorating any string with non-whitespace prefix/suffix MUST NEVER produce ChatGPT.
		if ParseCodexLoginStatus("prefix " + raw).IsChatGPT() {
			t.Fatalf("substring prefix falsely matched ChatGPT for %q", raw)
		}
		if ParseCodexLoginStatus(raw + " suffix").IsChatGPT() {
			t.Fatalf("substring suffix falsely matched ChatGPT for %q", raw)
		}
		if ParseCodexLoginStatus(raw + "\njunk").IsChatGPT() {
			t.Fatalf("multi-line suffix falsely matched ChatGPT for %q", raw)
		}
	})
}

func TestAccountUsageSynthesizePreservesPlanOnCodexKeyringAuth(t *testing.T) {
	noInheritedKeys(t)
	codexHome := t.TempDir() // no auth.json (simulating OS keyring storage)
	c := NewCollector()
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{
			Kind:             appserver.CodexAuthChatGPT,
			PlanType:         "plus",
			ChatGPTAccountID: "acct-keyring",
		}
	}
	spec := AgentSpec{Name: "codex", Program: "/bin/codex", Env: map[string]string{"CODEX_HOME": codexHome}}
	acct := c.AccountOfSpec(spec)
	acct.ProviderAccountID = "acct-keyring"
	c.RecordSessionLimits(acct, []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 33, Resets: 1796396400}})

	acc := c.Collect(t.Context(), []AgentSpec{spec}, true).GetAccounts()[0]
	if acc.GetStatus() != "available" || acc.GetPlan() != "Plus" || len(acc.GetLimits()) != 1 || acc.GetLimits()[0].GetUsed() != 33 {
		t.Fatalf("keyring Codex synthesis = %+v, want available Plus 33%%", acc)
	}
}

func TestCollectCodexSkipsAuthJSONForNonFileCredentialSources(t *testing.T) {
	noInheritedKeys(t)

	// Populate $CODEX_HOME/auth.json for Account A (both valid 200 and expired 401 modes).
	var serverStatus atomic.Int32
	serverStatus.Store(http.StatusOK)
	var apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		if st := int(serverStatus.Load()); st != http.StatusOK {
			w.WriteHeader(st)
			return
		}
		_, _ = w.Write([]byte(`{
			"plan_type": "plus",
			"rate_limit": {"primary_window": {"used_percent": 11, "limit_window_seconds": 18000, "reset_at": 1796396400}}
		}`))
	}))
	defer srv.Close()

	writeAuthJSON := func(dir, tok, acctID string) {
		t.Helper()
		data := `{"tokens":{"access_token":"` + tok + `","account_id":"` + acctID + `"}}`
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	codexHome := t.TempDir()
	writeAuthJSON(codexHome, "tok-account-a", "acct-A")

	cases := []struct {
		name string
		spec AgentSpec
		auth appserver.EffectiveAuth
	}{
		{
			name: "CODEX_ACCESS_TOKEN with empty ChatGPTAccountID and valid auth.json",
			spec: AgentSpec{
				Name:    "codex",
				Program: "/bin/codex",
				Env:     map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": "pat-secret-B"},
			},
			auth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "personalAccessToken", PlanType: "pro"},
		},
		{
			name: "personalAccessToken authMethod without env var",
			spec: AgentSpec{
				Name:    "codex",
				Program: "/bin/codex",
				Env:     map[string]string{"CODEX_HOME": codexHome},
			},
			auth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "personalAccessToken", PlanType: "pro"},
		},
		{
			name: "agentIdentity authMethod",
			spec: AgentSpec{
				Name:    "codex",
				Program: "/bin/codex",
				Env:     map[string]string{"CODEX_HOME": codexHome},
			},
			auth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "agentIdentity", PlanType: "enterprise"},
		},
		{
			name: "chatgptAuthTokens authMethod",
			spec: AgentSpec{
				Name:    "codex",
				Program: "/bin/codex",
				Env:     map[string]string{"CODEX_HOME": codexHome},
			},
			auth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "chatgptAuthTokens", PlanType: "team"},
		},
		{
			name: "CLI -c cli_auth_credentials_store=keyring",
			spec: AgentSpec{
				Name:    "codex",
				Program: "/bin/codex",
				Args:    []string{"-c", "cli_auth_credentials_store=keyring"},
				Env:     map[string]string{"CODEX_HOME": codexHome},
			},
			auth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "chatgpt", PlanType: "plus"},
		},
		{
			name: "CLI -c cli_auth_credentials_store=ephemeral",
			spec: AgentSpec{
				Name:    "codex",
				Program: "/bin/codex",
				Args:    []string{"-c", "cli_auth_credentials_store=\"ephemeral\""},
				Env:     map[string]string{"CODEX_HOME": codexHome},
			},
			auth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "chatgpt", PlanType: "plus"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, httpCode := range []int32{http.StatusOK, http.StatusUnauthorized} {
				serverStatus.Store(httpCode)
				c := NewCollector()
				c.CodexEndpoint = srv.URL
				c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
					return tc.auth
				}
				beforeHits := apiHits.Load()

				// Without live session: must NOT call wham/usage or leak Account A's 11%.
				acc0 := c.Collect(t.Context(), []AgentSpec{tc.spec}, true).GetAccounts()[0]
				if apiHits.Load() != beforeHits {
					t.Fatalf("http=%d: wham/usage called with unused auth.json!", httpCode)
				}
				if acc0.GetStatus() != "unavailable" || len(acc0.GetLimits()) != 0 {
					t.Fatalf("http=%d: leaked auth.json usage = %+v", httpCode, acc0)
				}

				// With live session matching this spec's account: synthesizes cleanly (never blocked by 401 auth.json!).
				c.RecordSessionLimits(c.AccountOfSpec(tc.spec), fiveHour(63))
				acc1 := c.Collect(t.Context(), []AgentSpec{tc.spec}, true).GetAccounts()[0]
				if apiHits.Load() != beforeHits {
					t.Fatalf("http=%d: wham/usage called during live synthesis!", httpCode)
				}
				if acc1.GetStatus() != "available" || len(acc1.GetLimits()) != 1 || acc1.GetLimits()[0].GetUsed() != 63 {
					t.Fatalf("http=%d: live synthesis failed: %+v", httpCode, acc1)
				}
			}
		})
	}

	// config.toml cli_auth_credentials_store = "keyring" skips auth.json, while
	// explicit CLI -c cli_auth_credentials_store=file overrides config.toml.
	cfgHome := t.TempDir()
	writeAuthJSON(cfgHome, "tok-cfg", "acct-cfg")
	if err := os.WriteFile(filepath.Join(cfgHome, "config.toml"), []byte("cli_auth_credentials_store = \"keyring\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	serverStatus.Store(http.StatusOK)
	cCfg := NewCollector()
	cCfg.CodexEndpoint = srv.URL
	cCfg.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, AuthMethod: "chatgpt", ChatGPTAccountID: "acct-cfg"}
	}
	before := apiHits.Load()
	specKeyring := AgentSpec{Name: "codex", Program: "/bin/codex", Env: map[string]string{"CODEX_HOME": cfgHome}}
	accKeyring := cCfg.Collect(t.Context(), []AgentSpec{specKeyring}, true).GetAccounts()[0]
	if apiHits.Load() != before || accKeyring.GetStatus() != "unavailable" {
		t.Fatalf("config.toml keyring still read auth.json: hits=%d->%d acc=%+v", before, apiHits.Load(), accKeyring)
	}
	specFileOverride := AgentSpec{
		Name:    "codex",
		Program: "/bin/codex",
		Args:    []string{"-c", "cli_auth_credentials_store=file"},
		Env:     map[string]string{"CODEX_HOME": cfgHome},
	}
	accFile := cCfg.Collect(t.Context(), []AgentSpec{specFileOverride}, true).GetAccounts()[0]
	if apiHits.Load() != before+1 || accFile.GetStatus() != "available" || accFile.GetLimits()[0].GetUsed() != 11 {
		t.Fatalf("CLI file override failed to read auth.json: hits=%d->%d acc=%+v", before, apiHits.Load(), accFile)
	}
}

func TestLegacyLoginStatusFallbackStrictConfigAndHomeConfigModelProvider(t *testing.T) {
	noInheritedKeys(t)

	// 1. --strict-config: if app-server --stdio --strict-config fails, NEVER
	// fall back to `codex login status` (which strips --strict-config).
	t.Run("strict-config fails closed without login status fallback", func(t *testing.T) {
		var loginStatusCalls atomic.Int32
		c := NewCollector()
		c.QueryCodexAuthStdio = func(context.Context, []string, map[string]string, string) (appserver.EffectiveAuth, error) {
			return appserver.EffectiveAuth{}, errors.New("strict config invalid")
		}
		c.RunCodexLoginStatus = func(context.Context, []string, map[string]string) (string, string, error) {
			loginStatusCalls.Add(1)
			return "Logged in using ChatGPT\n", "", nil
		}
		got := c.ProbeCodexAuthUncached(t.Context(), []string{"/bin/codex"}, []string{"--strict-config"}, map[string]string{"CODEX_HOME": t.TempDir()})
		if got.Kind != appserver.CodexAuthUnknown {
			t.Fatalf("--strict-config fallback got %+v, want CodexAuthUnknown", got)
		}
		if loginStatusCalls.Load() != 0 {
			t.Fatalf("legacy login status was invoked %d times despite --strict-config", loginStatusCalls.Load())
		}
	})

	// 2. Legacy `codex login status` fallback inspects <CODEX_HOME>/config.toml
	// top-level model_provider when CLI/profile ProviderHint is empty.
	t.Run("config.toml model_provider overrides legacy login status ChatGPT", func(t *testing.T) {
		codexHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model_provider = \"gcp\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"CODEX_HOME": codexHome}
		c := NewCollector()
		c.QueryCodexAuthStdio = func(context.Context, []string, map[string]string, string) (appserver.EffectiveAuth, error) {
			return appserver.EffectiveAuth{}, errors.New("legacy codex without app-server")
		}
		c.RunCodexLoginStatus = func(context.Context, []string, map[string]string) (string, string, error) {
			return "Logged in using ChatGPT\n", "", nil
		}

		// Without CLI override, config.toml model_provider = "gcp" -> CodexAuthExternalProv.
		got := c.ProbeCodexAuthUncached(t.Context(), []string{"/bin/codex"}, nil, env)
		if got.Kind != appserver.CodexAuthExternalProv || got.Provider != "gcp" {
			t.Fatalf("legacy fallback with config.toml gcp = %+v, want ExternalProv(gcp)", got)
		}

		// Explicit CLI -c model_provider="openai" overrides config.toml.
		gotOpenAI := c.ProbeCodexAuthUncached(t.Context(), []string{"/bin/codex"}, []string{"-c", "model_provider=\"openai\""}, env)
		if gotOpenAI.Kind != appserver.CodexAuthChatGPT {
			t.Fatalf("legacy fallback with CLI -c model_provider=openai = %+v, want ChatGPT", gotOpenAI)
		}

		// Unparseable config.toml fails closed as CodexAuthUnknown.
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model_provider = [bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		gotBad := c.ProbeCodexAuthUncached(t.Context(), []string{"/bin/codex"}, nil, env)
		if gotBad.Kind != appserver.CodexAuthUnknown {
			t.Fatalf("legacy fallback with invalid config.toml = %+v, want CodexAuthUnknown", gotBad)
		}
	})
}
