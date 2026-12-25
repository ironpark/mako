package daemon

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDaemonUsageCollectorDiskPathAndSessionReporter(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-usage"
	d := New(cfg, nil)
	d.dir = dir

	c := d.usageCollector()
	wantPath := filepath.Join(dir, "account-usage.json")
	if c.CachePath != wantPath {
		t.Fatalf("CachePath = %q, want %q", c.CachePath, wantPath)
	}

	// Sandboxed or unsupported agents must not attach a live-session usage reporter.
	if acct, fn := d.sessionUsage("claude", nil, agentspec.SandboxWorkspace); fn != nil || acct != "" {
		t.Fatal("expected nil usage reporter for sandboxed session")
	}
	if acct, fn := d.sessionUsage("shell", nil, ""); fn != nil || acct != "" {
		t.Fatal("expected nil usage reporter for shell session")
	}
	// Codex keeps its launch account with its core (KeepsLaunchAccount("codex") == true),
	// and legacy cores with an empty saved account fail closed on reattach.
	if !usage.KeepsLaunchAccount("codex") {
		t.Fatal("expected KeepsLaunchAccount(\"codex\") == true")
	}
	if acct, fn := d.sessionUsage("codex", nil, ""); fn == nil || acct == "" {
		t.Fatalf("codex session usage = %q, %v; want a reporter and kept launch account", acct, fn != nil)
	}
	if acct, fn := d.reattachedSessionUsage("codex", "", nil, ""); fn != nil || acct != "" {
		t.Fatalf("legacy codex core with empty saved account must fail closed, got %q, %v", acct, fn != nil)
	}
	reporter := func(env map[string]string) func(*protocol.Usage) {
		t.Helper()
		_, fn := d.sessionUsage("claude", env, "")
		if fn == nil {
			t.Fatalf("no usage reporter for a local claude session launched with %v", env)
		}
		return fn
	}

	// Non-sandboxed session forwards live rate limits into the daemon's collector
	// so ReadAccountUsage can fall back to active session quotas when offline.
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "")
	t.Setenv("CLAUDE_CODE_USE_VERTEX", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	c.ReadClaudeKeychain = func(ctx context.Context, _, _ string) (string, error) { return "", nil }

	reporter(map[string]string{"CLAUDE_CONFIG_DIR": claudeDir})(&protocol.Usage{
		Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 41.5, Resets: 1796396400}},
	})
	// A session of the same home launched with an API key it may bill
	// reports too, but to its own account, never over the plain one's.
	reporter(map[string]string{"CLAUDE_CONFIG_DIR": claudeDir, "ANTHROPIC_API_KEY": "sk-ant-test"})(&protocol.Usage{
		Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 77, Resets: 1796396400}},
	})

	specs := buildAccountUsageSpecs(d.agents(), d.isolateHome())
	var claudeSpec []usage.AgentSpec
	for _, s := range specs {
		if s.Name == "claude" {
			claudeSpec = append(claudeSpec, s)
		}
	}
	res := c.Collect(t.Context(), claudeSpec, false)
	if len(res.GetAccounts()) != 1 {
		t.Fatalf("accounts len = %d, want 1", len(res.GetAccounts()))
	}
	acc := res.GetAccounts()[0]
	if acc.GetStatus() != "available" || len(acc.GetLimits()) != 1 || acc.GetLimits()[0].GetUsed() != 41.5 {
		t.Fatalf("expected active-session fallback quota, got %+v", acc)
	}
}

// The account usage of an agent is read for the environment a launch gives
// it: a configured `ANTHROPIC_API_KEY=$VAR` is the key only when VAR is set.
func TestAccountUsageSpecsExpandTheAgentsEnv(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX"} {
		t.Setenv(k, "")
	}
	claudeDir := t.TempDir()
	configured := map[string]agentspec.Agent{"claude": {
		Command: []string{"claude"},
		Env:     map[string]string{"CLAUDE_CONFIG_DIR": claudeDir, "ANTHROPIC_API_KEY": "$MAKO_TEST_USAGE_KEY"},
	}}
	c := usage.NewCollector()
	c.ReadClaudeKeychain = func(context.Context, string, string) (string, error) { return "", nil }
	claudeUsage := func() *protocol.AgentAccountUsage {
		t.Helper()
		for _, s := range buildAccountUsageSpecs(configured, false) {
			if s.Name == "claude" {
				return c.Collect(t.Context(), []usage.AgentSpec{s}, true).GetAccounts()[0]
			}
		}
		t.Fatal("no claude spec")
		return nil
	}

	t.Setenv("MAKO_TEST_USAGE_KEY", "")
	if acc := claudeUsage(); strings.Contains(acc.GetDetail(), "API_KEY") {
		t.Fatalf("an empty $MAKO_TEST_USAGE_KEY read as a key: %q", acc.GetDetail())
	}
	t.Setenv("MAKO_TEST_USAGE_KEY", "sk-ant-test")
	if acc := claudeUsage(); !strings.Contains(acc.GetDetail(), "May be billed to ANTHROPIC_API_KEY") {
		t.Fatalf("a set $MAKO_TEST_USAGE_KEY was not read as a key: %q", acc.GetDetail())
	}
}

// An agent turned off in the settings is left out of the account usage, so its
// program is not run; one turned on, or left unset, is kept.
func TestAccountUsageSpecsSkipAgentsTurnedOff(t *testing.T) {
	on, off := true, false
	var got []string
	for _, s := range buildAccountUsageSpecs(map[string]agentspec.Agent{
		"claude": {Enabled: &on},
		"codex":  {},
		"agy":    {Enabled: &off},
	}, false) {
		got = append(got, s.Name)
	}
	if want := []string{"claude", "codex"}; !slices.Equal(got, want) {
		t.Fatalf("specs = %v, want %v", got, want)
	}
}
