package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestBuildAccountUsageSpecsPreservesCommandAndArgs(t *testing.T) {
	t.Setenv("MAKO_TEST_CODEX_STORE", "ephemeral")
	configured := map[string]agentspec.Agent{
		"codex": {
			Command: []string{"npx", "-y", "@openai/codex"},
			Args:    []string{"-c", "cli_auth_credentials_store=$MAKO_TEST_CODEX_STORE"},
		},
	}
	specs := buildAccountUsageSpecs(configured, false)
	var codexSpec *usage.AgentSpec
	for i := range specs {
		if specs[i].Name == "codex" {
			codexSpec = &specs[i]
			break
		}
	}
	if codexSpec == nil {
		t.Fatal("missing codex spec")
	}
	if len(codexSpec.Command) != 3 || codexSpec.Command[1] != "-y" || codexSpec.Command[2] != "@openai/codex" {
		t.Fatalf("Command = %q, want [resolved-npx -y @openai/codex]", codexSpec.Command)
	}
	wantArgs := []string{"-c", "cli_auth_credentials_store=ephemeral"}
	if !slices.Equal(codexSpec.Args, wantArgs) {
		t.Fatalf("Args = %q, want %q", codexSpec.Args, wantArgs)
	}
}

func TestCodexBridgeBootAuthAccountUpdatedAndForceRestart(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.ctx = t.Context()

	var authMode atomic.Value
	authMode.Store("chatgpt")
	var acctID atomic.Value
	acctID.Store("acct-1")

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		switch method {
		case "getAuthStatus":
			m := authMode.Load().(string)
			if m == "" {
				reply(map[string]any{"id": id, "result": map[string]any{"authMethod": nil, "requiresOpenaiAuth": true}})
				return
			}
			reply(map[string]any{"id": id, "result": map[string]any{"authMethod": m, "requiresOpenaiAuth": true}})
		case "account/read":
			reply(map[string]any{"id": id, "result": map[string]any{
				"account":            map[string]any{"type": "chatgpt", "planType": "pro"},
				"requiresOpenaiAuth": true,
				"workspaceRouting":   map[string]any{"chatgptAccountId": acctID.Load().(string)},
			}})
		case "config/read":
			reply(map[string]any{"id": id, "result": map[string]any{"config": map[string]any{}}})
		case "account/rateLimits/read":
			reply(map[string]any{"id": id, "result": map[string]any{
				"rateLimits": map[string]any{
					"primary": map[string]any{"usedPercent": 21.0, "windowDurationMins": 300, "resetsAt": 1796396400},
				},
			}})
		case "model/list":
			reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
		default:
			reply(map[string]any{"id": id, "result": map[string]any{}})
		}
	})

	wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer wsClient.Close()

	snap := codexbridge.ReadBootSnapshot(t.Context(), wsClient, env, appserver.RemoteLaunchSplit{})
	if snap.BootAuth.Kind != appserver.CodexAuthChatGPT || snap.BootAuth.ChatGPTAccountID != "acct-1" {
		t.Fatalf("bootAuth = %+v, want ChatGPT acct-1", snap.BootAuth)
	}

	b := codexbridge.NewBridge(t.Context(), "s-codex-auth", wsClient, nil, nil, nil)
	b.SetBootState(snap.BootAuth, snap.Usage)
	b.SetLaunchConfig(&codexbridge.ServerLaunchConfig{ServerEnv: env})
	defer b.Close()

	col := d.usageCollector()
	col.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: acctID.Load().(string)}
	}
	baseAcct := col.AccountOf("codex", env)
	rep := codexbridge.NewUsageReporter(col, baseAcct)
	defer rep.Close()
	b.SetUsageReporter(rep)

	s, err := session.Start(session.Spec{
		ID:            "s-codex-auth",
		Agent:         "codex",
		Project:       t.TempDir(),
		Command:       testSleepCommand(),
		Cols:          80,
		Rows:          24,
		OnUsageReport: rep.Report,
		UsageAccount:  rep.EncodedAccount(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rep.SetAccountSink(s.SetUsageAccount)

	// attachCodexBridge must bind boot auth BEFORE calling s.Report(initUsage).
	d.attachCodexBridge(s, b)

	spec := usage.AgentSpec{Name: "codex", Program: "/bin/codex", Env: env}
	acc1 := col.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if acc1.GetStatus() != "available" || len(acc1.GetLimits()) != 1 || acc1.GetLimits()[0].GetUsed() != 21 {
		t.Fatalf("boot initUsage not attributed to acct-1: %+v", acc1)
	}
	if parsed, ok := usage.ParseAccount(s.UsageAccount()); !ok || parsed.ProviderAccountID != "acct-1" {
		t.Fatalf("s.UsageAccount = %q, want acct-1", s.UsageAccount())
	}

	// Emit account/updated -> apikey: must immediately drop subsequent limits and update s.UsageAccount.
	conn := mock.activeConn(t)
	mock.writeMu.Lock()
	_ = conn.WriteJSON(map[string]any{
		"method": "account/updated",
		"params": map[string]any{"authMode": "apikey"},
	})
	_ = conn.WriteJSON(map[string]any{
		"method": "account/rateLimits/updated",
		"params": map[string]any{
			"rateLimits": map[string]any{
				"primary": map[string]any{"usedPercent": 99.0, "windowDurationMins": 300, "resetsAt": 1796396400},
			},
		},
	})
	mock.writeMu.Unlock()

	waitForWithin(t, 3*time.Second, "s.UsageAccount updated to NoAccount on apikey", func() bool {
		p, ok := usage.ParseAccount(s.UsageAccount())
		return ok && p.NoAccount
	})
	// 99% from apikey mode must NOT have overwritten acct-1's 21%.
	accAfterKey := col.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if accAfterKey.GetLimits()[0].GetUsed() != 21 {
		t.Fatalf("apikey rate limit leaked into acct-1: %+v", accAfterKey)
	}

	// Emit account/updated -> chatgpt (switched to acct-2): async 2-stage auth resolves acct-2.
	acctID.Store("acct-2")
	mock.writeMu.Lock()
	_ = conn.WriteJSON(map[string]any{
		"method": "account/updated",
		"params": map[string]any{"authMode": "chatgpt"},
	})
	mock.writeMu.Unlock()

	waitForWithin(t, 3*time.Second, "s.UsageAccount updated to acct-2", func() bool {
		p, ok := usage.ParseAccount(s.UsageAccount())
		return ok && !p.NoAccount && p.ProviderAccountID == "acct-2"
	})

	// forceRestartCodexBridge: new server is NotLoggedIn with initUsage=88%.
	// ResolveBoot MUST run BEFORE swap and s.Report(outcome.initUsage) so 88% is dropped!
	mock2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		reply(map[string]any{"id": id, "result": map[string]any{}})
	})
	wsClient2, err := appserver.DialAppServerWS(t.Context(), mock2.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	b.SetRestartServer(func(context.Context, string, codexbridge.RestartOverrides) (*codexbridge.RestartOutcome, error) {
		return &codexbridge.RestartOutcome{
			Client:   wsClient2,
			TUICmd:   testSleepCommand(),
			BootAuth: appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn},
			InitUsage: &protocol.Usage{
				Limits: []*protocol.RateLimit{{Minutes: 300, Used: 88, Resets: 1796396400}},
			},
		}, nil
	})

	_, err = d.forceRestartCodexBridge(s, b)
	if err != nil {
		t.Fatalf("forceRestartCodexBridge: %v", err)
	}
	if p, ok := usage.ParseAccount(s.UsageAccount()); !ok || !p.NoAccount {
		t.Fatalf("after forceRestart to NotLoggedIn, s.UsageAccount = %q (%+v), want NoAccount", s.UsageAccount(), p)
	}
	// Verify 88% was NOT attributed to acct-2 (or acct-1).
	acctID.Store("acct-1")
	accFinal := col.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if accFinal.GetLimits()[0].GetUsed() == 88 {
		t.Fatalf("forceRestart NotLoggedIn initUsage leaked into collector: %+v", accFinal)
	}
}

func TestCodexForceRestartCancelsPriorProbeAndResolvesBeforeSwap(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.ctx = t.Context()

	probeStarted := make(chan struct{})
	probeCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once

	mock1 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		switch method {
		case "getAuthStatus":
			reply(map[string]any{"id": id, "result": map[string]any{"authMethod": "chatgpt", "requiresOpenaiAuth": true}})
		case "account/read":
			reply(map[string]any{"id": id, "result": map[string]any{
				"account":            map[string]any{"type": "chatgpt", "planType": "pro"},
				"requiresOpenaiAuth": true,
				"workspaceRouting":   map[string]any{"chatgptAccountId": "acct-OLD"},
			}})
		case "config/read":
			reply(map[string]any{"id": id, "result": map[string]any{"config": map[string]any{}}})
		case "account/rateLimits/read":
			reply(map[string]any{"id": id, "result": map[string]any{
				"rateLimits": map[string]any{
					"primary": map[string]any{"usedPercent": 21.0, "windowDurationMins": 300, "resetsAt": 1796396400},
				},
			}})
		default:
			reply(map[string]any{"id": id, "result": map[string]any{}})
		}
	})

	wsClient1, err := appserver.DialAppServerWS(t.Context(), mock1.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer wsClient1.Close()

	snap := codexbridge.ReadBootSnapshot(t.Context(), wsClient1, env, appserver.RemoteLaunchSplit{})
	if snap.BootAuth.Kind != appserver.CodexAuthChatGPT || snap.BootAuth.ChatGPTAccountID != "acct-OLD" {
		t.Fatalf("bootAuth = %+v, want acct-OLD", snap.BootAuth)
	}

	b := codexbridge.NewBridge(t.Context(), "s-codex-swap-race", wsClient1, nil, nil, nil)
	b.SetBootState(snap.BootAuth, snap.Usage)
	b.SetLaunchConfig(&codexbridge.ServerLaunchConfig{ServerEnv: env})
	defer b.Close()

	var probedAcctID atomic.Value
	probedAcctID.Store("acct-OLD")
	col := d.usageCollector()
	col.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: probedAcctID.Load().(string)}
	}
	baseAcct := col.AccountOf("codex", env)
	rep := codexbridge.NewUsageReporter(col, baseAcct)
	defer rep.Close()
	b.SetUsageReporter(rep)

	s, err := session.Start(session.Spec{
		ID:            "s-codex-swap-race",
		Agent:         "codex",
		Project:       t.TempDir(),
		Command:       testSleepCommand(),
		Cols:          80,
		Rows:          24,
		OnUsageReport: rep.Report,
		UsageAccount:  rep.EncodedAccount(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rep.SetAccountSink(s.SetUsageAccount)
	d.attachCodexBridge(s, b)

	// Start an in-flight epoch-1 async probe via StartAsyncResolve that blocks until canceled.
	rep.StartAsyncResolve(t.Context(), 1, false, func(ctx context.Context) appserver.EffectiveAuth {
		startOnce.Do(func() { close(probeStarted) })
		<-ctx.Done()
		cancelOnce.Do(func() { close(probeCanceled) })
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-STALE-ASYNC"}
	})
	<-probeStarted

	// Restart #1: switch from acct-OLD to acct-NEW, with an immediate
	// account/rateLimits/updated (77%) ALREADY enqueued in wsClient2.Notifications()
	// BEFORE restartServer returns (so runCodexBridge receives it the instant
	// signalSwapLocked() wakes it!).
	mock2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
	})

	b.SetRestartServer(func(ctx context.Context, _ string, _ codexbridge.RestartOverrides) (*codexbridge.RestartOutcome, error) {
		// Prior-epoch async probe MUST already be canceled before restartServer runs!
		select {
		case <-probeCanceled:
		case <-time.After(2 * time.Second):
			t.Error("epoch-1 async probe was NOT canceled at start of forceRestartCodexBridge")
		}
		if acct, ok := rep.CurrentAccount(); ok {
			t.Errorf("reporter still resolved on old account %+v during restart", acct)
		}
		// Inject a late stale epoch-1 Report during the restart window:
		// ResolveBoot must discard it before resolving acct-NEW.
		rep.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: 300, Used: 93, Resets: 1796396400}}})

		wsClient2, err := appserver.DialAppServerWS(ctx, mock2.wsURL(), "")
		if err != nil {
			return nil, err
		}
		conn2 := mock2.activeConn(t)
		mock2.writeMu.Lock()
		_ = conn2.WriteJSON(map[string]any{
			"method": "account/rateLimits/updated",
			"params": map[string]any{
				"rateLimits": map[string]any{
					"primary": map[string]any{"usedPercent": 77.0, "windowDurationMins": 300, "resetsAt": 1796396400},
				},
			},
		})
		mock2.writeMu.Unlock()
		// Round-trip an RPC on the same ordered WS stream so 77% is guaranteed
		// to be buffered in wsClient2.Notifications() before swap!
		if _, err := wsClient2.ModelList(ctx, appserver.ModelListParams{}); err != nil {
			_ = wsClient2.Close()
			return nil, err
		}
		return &codexbridge.RestartOutcome{
			Client:   wsClient2,
			TUICmd:   testSleepCommand(),
			BootAuth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-NEW"},
		}, nil
	})

	if _, err := d.forceRestartCodexBridge(s, b); err != nil {
		t.Fatalf("forceRestart #1: %v", err)
	}

	spec := usage.AgentSpec{Name: "codex", Program: "/bin/codex", Env: env}
	probedAcctID.Store("acct-NEW")
	waitForWithin(t, 3*time.Second, "immediate post-swap 77% attributed to acct-NEW", func() bool {
		acc := col.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
		return acc.GetStatus() == "available" && len(acc.GetLimits()) == 1 && acc.GetLimits()[0].GetUsed() == 77
	})

	// acct-OLD must remain untouched at 21% (neither 77% nor 93% leaked to it!).
	probedAcctID.Store("acct-OLD")
	accOld := col.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if accOld.GetStatus() != "available" || len(accOld.GetLimits()) != 1 || accOld.GetLimits()[0].GetUsed() != 21 {
		t.Fatalf("acct-OLD polluted after forceRestart #1: %+v, want 21%%", accOld)
	}

	// Restart #2: switch from acct-NEW to NotLoggedIn, with an immediate 88%
	// notification pre-enqueued in wsClient3.Notifications() before swap.
	mock3 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
	})
	b.SetRestartServer(func(ctx context.Context, _ string, _ codexbridge.RestartOverrides) (*codexbridge.RestartOutcome, error) {
		wsClient3, err := appserver.DialAppServerWS(ctx, mock3.wsURL(), "")
		if err != nil {
			return nil, err
		}
		conn3 := mock3.activeConn(t)
		mock3.writeMu.Lock()
		_ = conn3.WriteJSON(map[string]any{
			"method": "account/rateLimits/updated",
			"params": map[string]any{
				"rateLimits": map[string]any{
					"primary": map[string]any{"usedPercent": 88.0, "windowDurationMins": 300, "resetsAt": 1796396400},
				},
			},
		})
		mock3.writeMu.Unlock()
		if _, err := wsClient3.ModelList(ctx, appserver.ModelListParams{}); err != nil {
			_ = wsClient3.Close()
			return nil, err
		}
		return &codexbridge.RestartOutcome{
			Client:   wsClient3,
			TUICmd:   testSleepCommand(),
			BootAuth: appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn},
		}, nil
	})

	if _, err := d.forceRestartCodexBridge(s, b); err != nil {
		t.Fatalf("forceRestart #2: %v", err)
	}
	// Send a follow-up event and ensure runCodexBridge has drained 88% without
	// polluting acct-NEW (77%) or acct-OLD (21%).
	conn3 := mock3.activeConn(t)
	mock3.writeMu.Lock()
	_ = conn3.WriteJSON(map[string]any{"method": "account/updated", "params": map[string]any{"authMode": nil}})
	mock3.writeMu.Unlock()
	waitForWithin(t, 2*time.Second, "s.UsageAccount is NoAccount", func() bool {
		p, ok := usage.ParseAccount(s.UsageAccount())
		return ok && p.NoAccount
	})

	probedAcctID.Store("acct-NEW")
	accNew := col.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if accNew.GetStatus() != "available" || len(accNew.GetLimits()) != 1 || accNew.GetLimits()[0].GetUsed() != 77 {
		t.Fatalf("acct-NEW polluted by NotLoggedIn post-swap notification: %+v, want 77%%", accNew)
	}
}

func TestCodexDirectPTYFallbackProbeUsesPreRewriteCommand(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.ctx = t.Context()

	var probedCmd []string
	var probeMu sync.Mutex
	var probeOnce sync.Once
	probed := make(chan struct{})
	d.usageCollector().ProbeCodexAuth = func(_ context.Context, command, _ []string, _ map[string]string) appserver.EffectiveAuth {
		probeOnce.Do(func() {
			probeMu.Lock()
			probedCmd = slices.Clone(command)
			probeMu.Unlock()
			close(probed)
		})
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-pty"}
	}

	origCmd := []string{"/opt/bin/codex", "-c", "model_reasoning_effort=\"high\""}
	acctEnc, onReport, bind, teardown := d.sessionUsageForLaunch("codex", env, "", origCmd, nil)
	defer teardown()

	// Before probe completes, initial UsageAccount is marked Pending.
	if p, ok := usage.ParseAccount(acctEnc); !ok || !p.Pending {
		t.Fatalf("initial Direct-PTY UsageAccount = %q (%+v), want Pending", acctEnc, p)
	}

	s, err := session.StartHeadless(session.Spec{
		ID:            "s-direct-pty",
		Agent:         "codex",
		Project:       t.TempDir(),
		UsageAccount:  acctEnc,
		OnUsageReport: onReport,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Report a limit before probe resolves; it must queue and flush once resolved.
	s.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: 300, Used: 52, Resets: 1796396400}}})
	bind(s)

	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("Direct-PTY probe did not run")
	}

	probeMu.Lock()
	gotCmd := slices.Clone(probedCmd)
	probeMu.Unlock()
	if !slices.Equal(gotCmd, origCmd) {
		t.Fatalf("probed command = %q, want pre-rewrite %q", gotCmd, origCmd)
	}

	waitForWithin(t, 3*time.Second, "Direct-PTY session updated UsageAccount and flushed limits", func() bool {
		p, ok := usage.ParseAccount(s.UsageAccount())
		if !ok || p.Pending || p.NoAccount || p.ProviderAccountID != "acct-pty" {
			return false
		}
		acc := d.usageCollector().Collect(t.Context(), []usage.AgentSpec{{Name: "codex", Program: "/opt/bin/codex", Env: env}}, true).GetAccounts()[0]
		return acc.GetStatus() == "available" && len(acc.GetLimits()) == 1 && acc.GetLimits()[0].GetUsed() == 52
	})
}
