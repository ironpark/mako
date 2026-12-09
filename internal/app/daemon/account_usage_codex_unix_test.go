//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCodexReattachRestoresSplitEnvSharesReporterAndFailsClosedOnLegacyCore(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	codexHome := t.TempDir()
	tokLaunch := "cpat_reattach_secret_tok_9876"
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_ACCESS_TOKEN", tokLaunch)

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
	fakeCodex := filepath.Join(t.TempDir(), "codex")
	writeExecutableScript(t, fakeCodex, "#!/bin/sh\nsleep 60\n")

	cfg := config.Default()
	cfg.NodeID = "node-codex-reattach"
	cfg.Agents = map[string]agentspec.Agent{
		"codex": {
			Command: []string{fakeCodex},
			Args:    []string{"-c", "model_reasoning_effort=\"high\""},
		},
	}

	d1 := New(cfg, slog.New(slog.DiscardHandler))
	d1.ctx, d1.dir = t.Context(), cfgDir
	d1.coreBinary, d1.coreBuildHash = coreBin, buildHash
	if err := d1.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}

	// Verify launch HMAC hash persisted to usage-hmac.key.
	launchEnv := map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": tokLaunch}
	launchAcct := d1.usageCollector().AccountOfCommand("codex", launchEnv, []string{fakeCodex, "-c", "model_reasoning_effort=\"high\""}, nil)
	launchAcct.ProviderAccountID = "acct-launch"

	// 1. Legacy core (saved == "") fails closed even when hasBridge == true.
	if enc, onRep, rep, _, _ := d1.reattachedSessionUsageForRestore("codex", "", launchEnv, "", []string{fakeCodex}, true); enc != "" || onRep != nil || rep != nil {
		t.Fatalf("legacy core did not fail closed: enc=%q onRep=%v rep=%v", enc, onRep != nil, rep != nil)
	}

	// 2. Restarted daemon d2 without CODEX_ACCESS_TOKEN in its own env reattaches using saved launchAcct.
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	d2 := New(cfg, slog.New(slog.DiscardHandler))
	d2.ctx, d2.dir = t.Context(), cfgDir
	d2.coreBinary, d2.coreBuildHash = coreBin, buildHash

	// Mock live codex app-server answering getAuthStatus + account/read + rateLimits/read.
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		switch method {
		case "initialize":
			reply(map[string]any{"id": id, "result": map[string]any{"userAgent": "codex/0.174.0"}})
		case "getAuthStatus":
			reply(map[string]any{"id": id, "result": map[string]any{"authMethod": "personalAccessToken", "requiresOpenaiAuth": true}})
		case "account/read":
			reply(map[string]any{"id": id, "result": map[string]any{
				"account":            map[string]any{"type": "chatgpt", "planType": "pro"},
				"requiresOpenaiAuth": true,
				"workspaceRouting":   map[string]any{"chatgptAccountId": "acct-launch"},
			}})
		case "account/rateLimits/read":
			reply(map[string]any{"id": id, "result": map[string]any{
				"rateLimits": map[string]any{
					"primary": map[string]any{"usedPercent": 61.0, "windowDurationMins": 300, "resetsAt": 1796396400},
				},
			}})
		case "config/read":
			reply(map[string]any{"id": id, "result": map[string]any{"config": map[string]any{}}})
		case "model/list":
			reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
		case "thread/loaded/list":
			reply(map[string]any{"id": id, "result": map[string]any{"data": []string{}}})
		default:
			reply(map[string]any{"id": id, "result": map[string]any{}})
		}
	})

	launchCmd := []string{fakeCodex, "-c", "model_reasoning_effort=\"high\""}
	savedEnc, onReport, sharedRep, bind, teardown := d2.reattachedSessionUsageForRestore("codex", launchAcct.Encode(), map[string]string{"CODEX_HOME": codexHome}, "", launchCmd, true)
	if savedEnc == "" || onReport == nil || sharedRep == nil {
		t.Fatalf("reattachedSessionUsageForRestore failed: enc=%q onRep=%v rep=%v", savedEnc, onReport != nil, sharedRep != nil)
	}
	defer teardown()

	s2, err := session.StartHeadless(session.Spec{
		ID:            "s-reattach-codex",
		Agent:         "codex",
		Project:       t.TempDir(),
		UsageAccount:  savedEnc,
		OnUsageReport: onReport,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	bind(s2)

	reattachCfg := &codexbridge.ServerLaunchConfig{
		RunDir:        runDir,
		SessionID:     s2.ID(),
		Project:       s2.Info().GetProject(),
		Split:         appserver.SplitRemoteLaunch(launchCmd),
		ServerEnv:     map[string]string{"CODEX_HOME": codexHome},
		StateDirKey:   codexbridge.StateDirKey(map[string]string{"CODEX_HOME": codexHome}),
		UsageReporter: sharedRep,
	}
	b2, err := d2.reattachCodexBridge(t.Context(), s2, s2.Info(), corewire.Metadata{
		SessionID: s2.ID(),
		RunID:     "0123456789abcdef",
		Codex:     &corewire.CodexMeta{Transport: "ws", Addr: mock.wsURL()},
	}, nil, reattachCfg)
	if err != nil {
		t.Fatalf("reattachCodexBridge: %v", err)
	}
	defer b2.Close()

	// Verify cfg.Split and cfg.ServerEnv survived on reattached bridge (Carbon P1 C-3).
	cfg2 := b2.LaunchConfig()
	if cfg2 == nil || cfg2.Split.Program != fakeCodex || cfg2.Split.Effort != "high" {
		t.Fatalf("reattached bridge missing split: %+v", cfg2)
	}
	if cfg2.ServerEnv["CODEX_HOME"] != codexHome {
		t.Fatalf("reattached bridge missing serverEnv: %+v", cfg2.ServerEnv)
	}

	// Verify reattached initUsage (61%) landed ONLY under launch token's HMAC account,
	// NEVER under plain account without CODEX_ACCESS_TOKEN!
	d2.usageCollector().ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-launch"}
	}
	plainSpec := usage.AgentSpec{Name: "codex", Program: fakeCodex, Env: map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": ""}}
	tokSpec := usage.AgentSpec{Name: "codex", Program: fakeCodex, Env: launchEnv}

	if accPlain := d2.usageCollector().Collect(t.Context(), []usage.AgentSpec{plainSpec}, true).GetAccounts()[0]; len(accPlain.GetLimits()) != 0 {
		t.Fatalf("plain account took reattached token-launched limits: %+v", accPlain)
	}
	accTok := d2.usageCollector().Collect(t.Context(), []usage.AgentSpec{tokSpec}, true).GetAccounts()[0]
	if accTok.GetStatus() != "available" || len(accTok.GetLimits()) != 1 || accTok.GetLimits()[0].GetUsed() != 61 {
		t.Fatalf("reattached token account = %+v, want 61%%", accTok)
	}
}

func TestCodexEndToEndOpenDetachAndRestorePTYAttribution(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	codexHome := t.TempDir()
	tokLaunch := "cpat_e2e_restore_pty_secret_7777"
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_ACCESS_TOKEN", tokLaunch)

	coreBin, buildHash, fakeCodex, cfgDir, runDir := buildTestMakoCoreAndFakeCodex(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
	})

	cfg := config.Default()
	cfg.NodeID = "node-codex-e2e-reattach"
	cfg.Agents = map[string]agentspec.Agent{
		"codex": {
			Command: []string{fakeCodex},
			Args:    []string{"-c", `model_reasoning_effort="high"`},
			Env: map[string]string{
				"MAKO_FAKE_CODEX_AUTH_MODE":  "chatgpt",
				"MAKO_FAKE_CODEX_ACCOUNT_ID": "acct-e2e",
				"MAKO_FAKE_CODEX_THREAD":     "th-e2e-1",
			},
		},
	}

	newDaemon := func(ctx context.Context) *Daemon {
		d := New(cfg, slog.New(slog.DiscardHandler))
		d.ctx, d.dir, d.mcp = ctx, cfgDir, nil
		d.coreBinary, d.coreBuildHash = coreBin, buildHash
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		d.usageCollector().ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
			return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, PlanType: "pro", ChatGPTAccountID: "acct-e2e"}
		}
		return d
	}

	d1Ctx, d1Cancel := context.WithCancel(t.Context())
	defer d1Cancel()
	d1 := newDaemon(d1Ctx)
	s1, err := d1.openSession(d1Ctx, &protocol.OpenSession{Agent: "codex", Project: t.TempDir()})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	id := s1.ID()

	// Verify core metadata persisted UsageAccount without raw token or unsalted sha256.
	rp, _ := d1.storeSessions().RunPersist(id)
	metaPath, _ := corewire.MetadataPath(runDir, id, rp.Exec.RunID)
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read core meta: %v", err)
	}
	var coreMeta corewire.Metadata
	if err := json.Unmarshal(metaBytes, &coreMeta); err != nil {
		t.Fatalf("unmarshal core meta: %v", err)
	}
	parsedMetaAcct, ok := usage.ParseAccount(coreMeta.UsageAccount)
	if !ok || parsedMetaAcct.Agent != "codex" || parsedMetaAcct.ProviderAccountID != "acct-e2e" || parsedMetaAcct.NoAccount || parsedMetaAcct.Pending {
		t.Fatalf("core meta UsageAccount = %q (%+v), want attributable codex acct-e2e", coreMeta.UsageAccount, parsedMetaAcct)
	}
	if strings.Contains(string(metaBytes), tokLaunch) {
		t.Fatalf("core meta leaked raw CODEX_ACCESS_TOKEN: %s", metaBytes)
	}

	// Verify boot initUsage (12% from fakeCodex) attributed under tokLaunch on d1.
	tokEnv := map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": tokLaunch}
	tokSpec := usage.AgentSpec{Name: "codex", Program: fakeCodex, Env: tokEnv}
	plainSpec := usage.AgentSpec{Name: "codex", Program: fakeCodex, Env: map[string]string{"CODEX_HOME": codexHome, "CODEX_ACCESS_TOKEN": ""}}
	waitForWithin(t, 3*time.Second, "d1 boot initUsage attributed", func() bool {
		acc := d1.usageCollector().Collect(t.Context(), []usage.AgentSpec{tokSpec}, true).GetAccounts()[0]
		return acc.GetStatus() == "available" && len(acc.GetLimits()) == 1 && acc.GetLimits()[0].GetUsed() == 12
	})

	// Detach d1 without killing cores.
	d1.detachAllCodexBridges()
	d1.sessions.detachAll()
	d1.waitSessionCleanup(s1)
	d1.conversations.stopAndWait()
	d1Cancel()

	// Restarted daemon d2 has NO CODEX_ACCESS_TOKEN in its process env.
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	d2Ctx, d2Cancel := context.WithCancel(t.Context())
	defer d2Cancel()
	d2 := newDaemon(d2Ctx)
	live, _, _, err := d2.reattachCores(d2Ctx, runDir)
	if err != nil || !live[id] {
		t.Fatalf("reattachCores: live=%v err=%v", live, err)
	}
	t.Cleanup(func() {
		d2.closeAllCodexBridges()
		d2.sessions.closeAll()
		d2.conversations.stopAndWait()
	})

	// Verify restorePTY populated cfg.split and cfg.serverEnv on the reattached bridge (Carbon P1 C-3).
	b2 := d2.codexBridge(id)
	if b2 == nil {
		t.Fatal("reattached session missing codexBridge")
	}
	cfgRestored := b2.LaunchConfig()
	if cfgRestored == nil || cfgRestored.Split.Program != fakeCodex || cfgRestored.Split.Effort != "high" {
		t.Fatalf("restorePTY did not restore cfg.Split: %+v", cfgRestored)
	}
	if cfgRestored.ServerEnv["CODEX_HOME"] != codexHome {
		t.Fatalf("restorePTY did not restore cfg.ServerEnv CODEX_HOME: %+v", cfgRestored.ServerEnv)
	}

	// Verify reattached initUsage (12%) landed under tokLaunch via shared reporter,
	// and NEVER under the plain account.
	if accPlain := d2.usageCollector().Collect(t.Context(), []usage.AgentSpec{plainSpec}, true).GetAccounts()[0]; len(accPlain.GetLimits()) != 0 {
		t.Fatalf("plain account took reattached tokLaunch limits: %+v", accPlain)
	}
	accTok2 := d2.usageCollector().Collect(t.Context(), []usage.AgentSpec{tokSpec}, true).GetAccounts()[0]
	if accTok2.GetStatus() != "available" || len(accTok2.GetLimits()) != 1 || accTok2.GetLimits()[0].GetUsed() != 12 {
		t.Fatalf("reattached d2 tokLaunch account = %+v, want 12%%", accTok2)
	}
}
