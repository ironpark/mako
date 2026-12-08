package daemon

import (
	"context"
	"path/filepath"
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
	if fn := d.sessionUsageReporter("claude", nil, agentspec.SandboxWorkspace); fn != nil {
		t.Fatal("expected nil usage reporter for sandboxed session")
	}
	if fn := d.sessionUsageReporter("shell", nil, ""); fn != nil {
		t.Fatal("expected nil usage reporter for shell session")
	}
	// A session its profile bills to an API key spends no account quota.
	if fn := d.sessionUsageReporter("claude", map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test"}, ""); fn != nil {
		t.Fatal("expected nil usage reporter for a claude session billed to an API key")
	}
	if fn := d.sessionUsageReporter("codex", map[string]string{"OPENAI_API_KEY": "sk-test"}, ""); fn != nil {
		t.Fatal("expected nil usage reporter for a codex session billed to an API key")
	}

	// Non-sandboxed session forwards live rate limits into the daemon's collector
	// so ReadAccountUsage can fall back to active session quotas when offline.
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "")
	t.Setenv("CLAUDE_CODE_USE_VERTEX", "")
	c.ReadClaudeKeychain = func(ctx context.Context, _, _ string) (string, error) { return "", nil }

	reporter := d.sessionUsageReporter("claude", map[string]string{"CLAUDE_CONFIG_DIR": claudeDir}, "")
	if reporter == nil {
		t.Fatal("expected non-nil usage reporter for local claude session")
	}
	reporter(&protocol.Usage{
		Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 41.5, Resets: 1796396400}},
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
