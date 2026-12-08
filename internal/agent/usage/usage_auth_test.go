package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// noInheritedKeys keeps the test process's own API keys out of the
// environments agents are taken to be launched with.
func noInheritedKeys(t *testing.T) {
	t.Helper()
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "OPENAI_BASE_URL"} {
		t.Setenv(k, "")
	}
}

func fiveHour(used float64) []*protocol.RateLimit {
	return []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: used, Resets: 1796396400}}
}

// Sessions of one Claude home, one launched with an API key it may bill
// and one without, report into separate accounts: the limits of one never
// stand in for the other's, and no key value is kept anywhere.
func TestClaudeSessionsWithAndWithoutAnAPIKeyKeepTheirOwnLimits(t *testing.T) {
	noInheritedKeys(t)
	claudeDir := t.TempDir()
	plain := map[string]string{"CLAUDE_CONFIG_DIR": claudeDir}
	keyed := map[string]string{"CLAUDE_CONFIG_DIR": claudeDir, "ANTHROPIC_API_KEY": "sk-ant-never-stored"}

	c := NewCollector()
	c.CachePath = filepath.Join(t.TempDir(), "account-usage.json")
	c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) { return "", nil } // not signed in here

	collect := func(env map[string]string) *protocol.AgentAccountUsage {
		t.Helper()
		return c.Collect(t.Context(), []AgentSpec{{Name: "claude", Env: env}}, true).GetAccounts()[0]
	}

	c.RecordSessionLimits(AccountOf("claude", plain), fiveHour(22))
	if acc := collect(keyed); acc.GetStatus() != "unavailable" || len(acc.GetLimits()) != 0 || !strings.Contains(acc.GetDetail(), "May be billed to ANTHROPIC_API_KEY") {
		t.Fatalf("keyed account took the plain session's limits: %+v", acc)
	}
	if acc := collect(plain); acc.GetStatus() != "available" || acc.GetLimits()[0].GetUsed() != 22 || strings.Contains(acc.GetDetail(), "API_KEY") {
		t.Fatalf("plain account = %+v, want its session's 22%%", acc)
	}

	c.RecordSessionLimits(AccountOf("claude", keyed), fiveHour(50))
	if acc := collect(keyed); acc.GetStatus() != "available" || acc.GetLimits()[0].GetUsed() != 50 || !strings.Contains(acc.GetDetail(), "May be billed to ANTHROPIC_API_KEY") {
		t.Fatalf("keyed account = %+v, want its own session's 50%%, with the caveat", acc)
	}
	if acc := collect(plain); acc.GetLimits()[0].GetUsed() != 22 {
		t.Fatalf("plain account took the keyed session's limits: %+v", acc)
	}

	disk, err := os.ReadFile(c.CachePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(disk), "sk-ant-never-stored") {
		t.Fatal("the persisted cache holds the API key")
	}
}

// What `codex login status` prints, as codex-cli 0.174.0 printed it for a
// CODEX_HOME of each kind.
const (
	codexStatusChatGPT       = "Logged in using ChatGPT\n"
	codexStatusAPIKey        = "API key configured - sk-proj-***lmnop\nAuthentication is checked when you send a request.\n"
	codexStatusBedrock       = "Logged in using Amazon Bedrock API key\n"
	codexStatusNotLoggedIn   = "Not logged in\n" // no auth.json, and an ephemeral store
	codexStatusAPIKeyMissing = "Error checking login status: API key auth is missing a key.\n"
)

// fakeCodex answers `codex login status` for each CODEX_HOME as status
// says, and serves the ChatGPT usage API, counting its requests.
func fakeCodex(t *testing.T, c *Collector, status map[string]string) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":1796396400}}}`))
	}))
	t.Cleanup(srv.Close)
	c.CodexEndpoint = srv.URL
	c.CodexLoginStatus = func(_ context.Context, program string, env map[string]string) (string, error) {
		if program != "/bin/codex" {
			t.Errorf("asked %q, not the agent's program", program)
		}
		return status[env["CODEX_HOME"]], nil
	}
	return &hits
}

func writeCodexTokens(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"tokens":{"access_token":"codex-tok","account_id":"acct"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Codex bills what Codex says it signs in with, whatever its environment
// or auth.json look like to mako: a sign-in Codex reports as an API key or
// Amazon Bedrock shows no plan usage, over cached snapshots and live
// sessions, while one Codex does not vouch for (not logged in, an
// ephemeral store, a broken API key sign-in) asserts nothing about who is
// billed, and reads only its own home's tokens.
func TestCodexSignInDecidesWhoIsBilled(t *testing.T) {
	noInheritedKeys(t)
	home := t.TempDir()
	writeCodexTokens(t, filepath.Join(home, ".codex")) // the default home's, never read for another
	t.Setenv("HOME", home)
	dir := func(name string) string { return filepath.Join(t.TempDir(), name) }
	homes := map[string]string{
		"no auth.json":        dir("none"),
		"ephemeral store":     dir("ephemeral"),
		"API key without key": dir("apikey-missing"),
		"API key":             dir("apikey"),
		"Bedrock":             dir("bedrock"),
	}
	writeCodexTokens(t, homes["API key"])
	writeCodexTokens(t, homes["Bedrock"])
	c := NewCollector()
	hits := fakeCodex(t, c, map[string]string{
		homes["no auth.json"]:        codexStatusNotLoggedIn,
		homes["ephemeral store"]:     codexStatusNotLoggedIn,
		homes["API key without key"]: codexStatusAPIKeyMissing,
		homes["API key"]:             codexStatusAPIKey,
		homes["Bedrock"]:             codexStatusBedrock,
	})
	collect := func(codexHome string) *protocol.AgentAccountUsage {
		t.Helper()
		spec := AgentSpec{Name: "codex", Program: "/bin/codex", Env: map[string]string{"CODEX_HOME": codexHome, "OPENAI_API_KEY": "sk-env"}}
		return c.Collect(t.Context(), []AgentSpec{spec}, true).GetAccounts()[0]
	}

	for _, kind := range []string{"no auth.json", "ephemeral store", "API key without key"} {
		acc := collect(homes[kind])
		if strings.Contains(acc.GetDetail(), "API key") || acc.GetDetail() != "Not signed in to Codex" {
			t.Errorf("%s = %+v, want not signed in, and nothing said of API keys", kind, acc)
		}
	}
	for kind, via := range map[string]string{"API key": "an API key", "Bedrock": "Amazon Bedrock"} {
		acc := collect(homes[kind])
		if acc.GetStatus() != "unavailable" || acc.GetDetail() != "Codex signs in with "+via+", which has no ChatGPT plan quota" {
			t.Errorf("%s = %+v, want no plan quota", kind, acc)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("asked for usage %d times with tokens Codex does not sign in with", hits.Load())
	}

	// A session Codex does not vouch for still reports to its account.
	env := map[string]string{"CODEX_HOME": homes["ephemeral store"]}
	c.RecordSessionLimits(AccountOf("codex", env).WithCodexSignIn(c.CodexSignInOf(t.Context(), "/bin/codex", env)), fiveHour(30))
	if acc := collect(homes["ephemeral store"]); len(acc.GetLimits()) != 1 || acc.GetLimits()[0].GetUsed() != 30 {
		t.Fatalf("ephemeral-store session = %+v, want its 30%%", acc)
	}
}

// A Codex home switched between ChatGPT, Amazon Bedrock and an API key
// shows what Codex says it signs in with now, and each session's limits
// go by what its own Codex said when it started, however late they come:
// one under Bedrock or an API key never lands on the ChatGPT account.
func TestCodexSignInSwitchKeepsEachSessionsLimitsApart(t *testing.T) {
	noInheritedKeys(t)
	codexHome := t.TempDir()
	writeCodexTokens(t, codexHome)
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	c := NewCollector()
	c.Now = func() time.Time { return now }
	status := map[string]string{codexHome: codexStatusChatGPT}
	hits := fakeCodex(t, c, status)
	env := map[string]string{"CODEX_HOME": codexHome}
	spec := []AgentSpec{{Name: "codex", Program: "/bin/codex", Env: env}}
	switchTo := func(s string) {
		status[codexHome] = s
		now = now.Add(codexSignInTTL)
	}
	startSession := func() Account {
		return AccountOf("codex", env).WithCodexSignIn(c.CodexSignInOf(t.Context(), "/bin/codex", env))
	}

	oauth := startSession()
	if acc := c.Collect(t.Context(), spec, true).GetAccounts()[0]; acc.GetStatus() != "available" {
		t.Fatalf("ChatGPT = %+v", acc)
	}
	c.RecordSessionLimits(oauth, fiveHour(47))

	for _, s := range []string{codexStatusBedrock, codexStatusAPIKey} {
		switchTo(s)
		other := startSession()
		before := hits.Load()
		acc := c.Collect(t.Context(), spec, false).GetAccounts()[0]
		if acc.GetStatus() != "unavailable" || len(acc.GetLimits()) != 0 || hits.Load() != before {
			t.Fatalf("after switching to %q = %+v, want no plan usage, cached or live, and no request", s, acc)
		}
		c.RecordSessionLimits(other, fiveHour(90)) // the switched-to session's
		c.RecordSessionLimits(oauth, fiveHour(52)) // the ChatGPT session's, late
	}

	switchTo(codexStatusChatGPT)
	acc := c.Collect(t.Context(), spec, false).GetAccounts()[0]
	if acc.GetStatus() != "available" || len(acc.GetLimits()) == 0 {
		t.Fatalf("back on ChatGPT = %+v", acc)
	}
	for _, l := range acc.GetLimits() {
		if l.GetMinutes() == protocol.FiveHours && l.GetUsed() != 52 {
			t.Fatalf("back on ChatGPT, 5h used = %v, want the ChatGPT session's 52%%, never another's 90%%", l.GetUsed())
		}
	}
}

// An agent's API key is the one it is launched with: its configured or
// session override over the daemon's own environment, an explicit empty
// override unsetting an inherited key, names compared as the system does.
func TestAPIKeyEnvFollowsTheLaunchEnvironment(t *testing.T) {
	noInheritedKeys(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-inherited")

	for _, tc := range []struct {
		name  string
		agent string
		env   map[string]string
		want  string
	}{
		{"inherited", "claude", nil, "ANTHROPIC_API_KEY"},
		{"explicit empty override", "claude", map[string]string{"ANTHROPIC_API_KEY": ""}, ""},
		{"auth token", "claude", map[string]string{"ANTHROPIC_API_KEY": "", "ANTHROPIC_AUTH_TOKEN": "tok"}, "ANTHROPIC_AUTH_TOKEN"},
		{"blank", "claude", map[string]string{"ANTHROPIC_API_KEY": "  "}, ""},
		{"codex ignores env keys", "codex", map[string]string{"OPENAI_API_KEY": "sk", "CODEX_API_KEY": "sk"}, ""},
	} {
		if got := AccountOf(tc.agent, tc.env).APIKey; got != tc.want {
			t.Errorf("%s: api key = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// An account persisted with a session's core reads back as the same
// account, and holds no value of the environment it was taken from.
func TestAccountEncodeRoundTrips(t *testing.T) {
	noInheritedKeys(t)
	acct := AccountOf("claude", map[string]string{"CLAUDE_CONFIG_DIR": "/secret-path", "ANTHROPIC_API_KEY": "sk-ant-never-stored"})
	enc := acct.Encode()
	if strings.Contains(enc, "sk-ant-never-stored") || strings.Contains(enc, "/secret-path") {
		t.Fatalf("encoded account %s holds the environment's values", enc)
	}
	if got, ok := ParseAccount(enc); !ok || got != acct {
		t.Fatalf("ParseAccount(%s) = %+v, %v, want %+v", enc, got, ok, acct)
	}
	for _, bad := range []string{"", "{}", `{"agent":"claude"}`, "not json"} {
		if _, ok := ParseAccount(bad); ok {
			t.Errorf("ParseAccount(%q) took it for an account", bad)
		}
	}
}

// legacyEnv sets every variable the cache and account identities read, so
// their hashes do not depend on the test process's environment.
var legacyEnv = map[string]string{
	"HOME": "/home/u", "USERPROFILE": "", "USER": "u",
	"CLAUDE_CONFIG_DIR": "/home/u/.claude", "ANTHROPIC_BASE_URL": "", "CLAUDE_CODE_USE_BEDROCK": "", "CLAUDE_CODE_USE_VERTEX": "",
	"CODEX_HOME": "/home/u/.codex", "OPENAI_BASE_URL": "",
	"ANTIGRAVITY_HOME": "/home/u/.agy", "SSH_CONNECTION": "", "SSH_CLIENT": "", "SSH_TTY": "",
}

// The cache and account hashes of an agent without an API key are those of
// c4598df3 (before keys were told apart), so a cache persisted by it, a
// snapshot and a 429 cooldown, still serves after an upgrade.
func TestCacheIdentitiesSurviveTheUpgrade(t *testing.T) {
	noInheritedKeys(t)
	pinned := map[string][2]string{ // agent: cache key hash, account hash, as computed by c4598df3
		"claude": {"60c4e2ee4a558983f6da6dc5ac952ccc8684d6a804b5a2aa81f4e3416edbd60d", "41ea5560cde34d9bd4f70bd96255c1f1af3216cdae35878af8fe4c6d3bd96eca"},
		"codex":  {"c930532d2a4bcca98b226d5d02238ec4300c04f6bb62c56a85d38edf47ef1628", "60258e1afed24e05f666623ffda9e4e1b753c0dafba902daa52aa1ae1c678a92"},
		"agy":    {"3dc9f304c1bcbabc96f739e70f4f13ede62a8c19c9112e81d4dabf5941a57a55", "bcadd45e4e0983d48f0fc2224acf078696cea036bd1ca7f0535bffc9b881c3ff"},
	}
	for name, want := range pinned {
		spec := AgentSpec{Name: name, Program: "/bin/" + name, Env: legacyEnv}
		acct := AccountOf(name, spec.Env)
		if got := sha256Hex(cacheKeyForSpec(spec, acct)); got != want[0] {
			t.Errorf("%s cache key hash = %s, want %s", name, got, want[0])
		}
		if got := acct.Hash; got != want[1] {
			t.Errorf("%s account hash = %s, want %s", name, got, want[1])
		}
	}

	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	snapshot, err := diskProtoMarshal.Marshal(&protocol.AgentAccountUsage{
		Agent: "claude", Status: "available", Plan: "Max 5x", FetchedAt: now.Add(-time.Hour).Unix(),
		Limits: []*protocol.AccountLimit{{Id: "five_hour", Label: "5h", Minutes: 300, Used: 40}},
	})
	if err != nil {
		t.Fatal(err)
	}
	disk, _ := json.Marshal(diskCacheFile{
		Version: diskCacheVersion,
		Entries: map[string]diskCacheEntry{pinned["claude"][0]: {
			AccountKeyHash: pinned["claude"][1], LastGood: snapshot, LastGoodAt: now.Add(-time.Hour).Unix(),
		}},
		ClaudeLimitedUntil: map[string]int64{sha256Hex("tok-legacy"): now.Add(time.Hour).Unix()},
	})
	c := NewCollector()
	c.Now = func() time.Time { return now }
	c.CachePath = filepath.Join(t.TempDir(), "account-usage.json")
	if err := os.WriteFile(c.CachePath, disk, 0o600); err != nil {
		t.Fatal(err)
	}
	c.ClaudeEndpoint = "http://127.0.0.1:0" // never reached: the cooldown holds
	c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) {
		return `{"claudeAiOauth":{"accessToken":"tok-legacy"}}`, nil
	}
	acc := c.Collect(t.Context(), []AgentSpec{{Name: "claude", Program: "/bin/claude", Env: legacyEnv}}, true).GetAccounts()[0]
	if acc.GetStatus() != "available" || acc.GetPlan() != "Max 5x" || !strings.Contains(acc.GetDetail(), "Cached snapshot") {
		t.Fatalf("after the upgrade = %+v, want the persisted snapshot through the cooldown", acc)
	}
}

// A Codex app-server's account, and the auth modes it switches to, read as
// Codex tells one with a ChatGPT account from one without; anything else
// asserts nothing.
func TestCodexSignInFromTheAppServer(t *testing.T) {
	for raw, want := range map[string]CodexSignIn{
		`{"account":{"type":"chatgpt","email":"a@b","planType":"plus"},"requiresOpenaiAuth":true}`: {Known: true},
		`{"account":{"type":"apiKey"},"requiresOpenaiAuth":true}`:                                  {Known: true, NoAccount: true, Via: "an API key"},
		`{"account":{"type":"amazonBedrock","usesCodexManagedCredentials":true}}`:                  {Known: true, NoAccount: true, Via: "Amazon Bedrock"},
		`{"account":{"type":"gcp"}}`:                 {Known: true, NoAccount: true, Via: "Vertex AI"},
		`{"account":null,"requiresOpenaiAuth":true}`: {},
		`{"account":{"type":"somethingNew"}}`:        {},
		`not json`:                                   {},
	} {
		if got := CodexSignInFromAccountRead(json.RawMessage(raw)); got != want {
			t.Errorf("account/read %s = %+v, want %+v", raw, got, want)
		}
	}
	for mode, noAccount := range map[string]bool{
		"chatgpt": false, "chatgptAuthTokens": false, "personalAccessToken": false,
		"apikey": true, "bedrockApiKey": true, "bedrockAccessKeys": true, "agentIdentity": true, "headers": true,
	} {
		if got := CodexSignInFromAuthMode(mode); !got.Known || got.NoAccount != noAccount {
			t.Errorf("authMode %q = %+v, want no account %v", mode, got, noAccount)
		}
	}
	if got := CodexSignInFromAuthMode(""); got.Known {
		t.Errorf("no authMode = %+v, want unknown", got)
	}
}
