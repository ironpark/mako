//go:build unix

package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session reattached by a restarted daemon reports to the account it was
// launched with, kept with its core, not to one the new daemon's own
// environment says: a Claude launched with an API key it may bill never
// feeds a plain account of its home after the key is gone from the
// daemon. A core that kept no account (an older mako's) reports to none.
func TestReattachedSessionReportsToTheAccountItWasLaunchedWith(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX"} {
		t.Setenv(k, "")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-launched-with")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cfgDir := t.TempDir()
	runDir, err := config.RunDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
	})
	coreBin, buildHash := prepareParityMakoCore(t, runDir)
	claudeBin := filepath.Join(t.TempDir(), "claude")
	writeExecutableScript(t, claudeBin, "#!/bin/sh\nsleep 60\n")
	cfg := config.Default()
	cfg.NodeID = "node-usage-reattach"
	cfg.Agents = map[string]agentspec.Agent{"claude": {Command: []string{claudeBin}}}
	newDaemon := func(ctx context.Context) *Daemon {
		d := New(cfg, slog.New(slog.DiscardHandler))
		d.ctx, d.dir, d.mcp = ctx, cfgDir, nil
		d.coreBinary, d.coreBuildHash = coreBin, buildHash
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		d.usageCollector().ReadClaudeKeychain = func(context.Context, string, string) (string, error) { return "", nil }
		return d
	}

	d1Ctx, d1Cancel := context.WithCancel(t.Context())
	defer d1Cancel()
	d1 := newDaemon(d1Ctx)
	s1, err := d1.openSession(d1Ctx, &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	id := s1.ID()
	rp, _ := d1.storeSessions().RunPersist(id)
	metaPath, _ := corewire.MetadataPath(runDir, id, rp.Exec.RunID)
	meta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"usage_account"`) || strings.Contains(string(meta), "sk-ant-launched-with") {
		t.Fatalf("core metadata %s: want the account kept, and never the key", meta)
	}
	d1.sessions.detachAll()
	d1.waitSessionCleanup(s1)
	d1.conversations.stopAndWait()
	d1Cancel()

	t.Setenv("ANTHROPIC_API_KEY", "") // the restarted daemon has no key
	d2Ctx, d2Cancel := context.WithCancel(t.Context())
	defer d2Cancel()
	d2 := newDaemon(d2Ctx)
	live, _, _, err := d2.reattachCores(d2Ctx, runDir)
	if err != nil || !live[id] {
		t.Fatalf("reattach: live %v err %v", live, err)
	}
	t.Cleanup(func() {
		d2.sessions.closeAll()
		d2.conversations.stopAndWait()
	})
	s2, ok := d2.sessions.get(id)
	if !ok {
		t.Fatal("lost the session")
	}
	s2.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 77, Resets: 1796396400}}})

	claudeUsage := func() *protocol.AgentAccountUsage {
		t.Helper()
		for _, spec := range buildAccountUsageSpecs(d2.agents(), d2.isolateHome()) {
			if spec.Name == "claude" {
				return d2.usageCollector().Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
			}
		}
		t.Fatal("no claude spec")
		return nil
	}
	if acc := claudeUsage(); len(acc.GetLimits()) != 0 {
		t.Fatalf("the plain account took the keyed session's limits: %+v", acc)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-launched-with")
	if acc := claudeUsage(); len(acc.GetLimits()) != 1 || acc.GetLimits()[0].GetUsed() != 77 {
		t.Fatalf("the keyed account = %+v, want its session's 77%%", acc)
	}

	if acct, fn := d2.reattachedSessionUsage("claude", "", nil, ""); fn != nil || acct != "" {
		t.Fatal("a core that kept no account got a usage reporter")
	}
}
