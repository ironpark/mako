package usage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
