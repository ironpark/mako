package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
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
	if acct, fn := d.sessionUsage("s1", "claude", []string{"claude"}, nil, agentspec.SandboxWorkspace); fn != nil || acct != "" {
		t.Fatal("expected nil usage reporter for sandboxed session")
	}
	if acct, fn := d.sessionUsage("s2", "shell", []string{"sh"}, nil, ""); fn != nil || acct != "" {
		t.Fatal("expected nil usage reporter for shell session")
	}
	reporter := func(env map[string]string) func(*protocol.Usage) {
		t.Helper()
		_, fn := d.sessionUsage("s3", "claude", []string{"claude"}, env, "")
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

// A Codex session's limits go by what its own app-server says it signs in
// with, over what `codex login status` says of its home: one under an API
// key records none, and once its app-server is on ChatGPT again they count.
func TestCodexSessionLimitsGoByItsAppServersSignIn(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	d := New(config.Default(), nil)
	d.dir = t.TempDir()
	c := d.usageCollector()
	c.CodexLoginStatus = func(context.Context, string, map[string]string) (string, error) {
		return "Logged in using ChatGPT\n", nil
	}
	env := map[string]string{"CODEX_HOME": t.TempDir()}
	bridge := &codexBridge{}
	d.codexBridges = map[string]*codexBridge{"s": bridge}
	report := d.sessionUsageReporter("s", usage.AccountOf("codex", env), "/bin/codex", env)
	used := func() []*protocol.AccountLimit {
		t.Helper()
		return c.Collect(t.Context(), []usage.AgentSpec{{Name: "codex", Program: "/bin/codex", Env: env}}, true).GetAccounts()[0].GetLimits()
	}

	bridge.setSignIn(usage.CodexSignInFromAuthMode("apikey"))
	report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 90, Resets: 1796396400}}})
	if l := used(); len(l) != 0 {
		t.Fatalf("limits of an app-server on an API key were recorded: %+v", l)
	}
	bridge.setSignIn(usage.CodexSignInFromAuthMode("chatgpt"))
	report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: 40, Resets: 1796396400}}})
	if l := used(); len(l) != 1 || l[0].GetUsed() != 40 {
		t.Fatalf("limits of an app-server on ChatGPT = %+v, want its 40%%", l)
	}
}

// A Codex session's report never waits for `codex login status`: limits
// that come before its answer are recorded, in order, once it is in.
func TestCodexSessionLimitsWaitForLoginStatusWithoutBlocking(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	d := New(config.Default(), nil)
	d.dir = t.TempDir()
	c := d.usageCollector()
	release := make(chan struct{})
	c.CodexLoginStatus = func(context.Context, string, map[string]string) (string, error) {
		<-release
		return "Logged in using ChatGPT\n", nil
	}
	env := map[string]string{"CODEX_HOME": t.TempDir()}
	report := d.sessionUsageReporter("s", usage.AccountOf("codex", env), "/bin/codex", env)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, used := range []float64{30, 40} {
			report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: protocol.FiveHours, Used: used, Resets: 1796396400}}})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a report waited for codex login status")
	}
	close(release)
	waitForWithin(t, 5*time.Second, "the later of the pending limits", func() bool {
		spec := usage.AgentSpec{Name: "codex", Env: env}
		limits := c.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0].GetLimits()
		return len(limits) == 1 && limits[0].GetUsed() == 40
	})
}

// A session reattached by a restarted daemon reports to the account it was
// launched with, kept with its core, not to one the new daemon's own
// environment says: a Claude launched with an API key it may bill never
// feeds a plain account of its home after the key is gone from the
// daemon. A core that kept no account (an older mako's) reports to none.
func TestReattachedSessionReportsToTheAccountItWasLaunchedWith(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script agent")
	}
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
	saved, _ := d1.savedEntry(id)
	metaPath, _ := corewire.MetadataPath(runDir, id, saved.RunID)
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

	if acct, fn := d2.reattachedSessionUsage("old", "claude", "", []string{claudeBin}, nil, ""); fn != nil || acct != "" {
		t.Fatal("a core that kept no account got a usage reporter")
	}
}
