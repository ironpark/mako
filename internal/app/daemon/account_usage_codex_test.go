package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/usage"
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

func TestCodexUsageReporterOrderingPendingCapAndTeardown(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	c := usage.NewCollector()
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-1"}
	}
	baseAcct := c.AccountOf("codex", env)
	r := newCodexUsageReporter(c, baseAcct)

	var lastEncoded atomic.Value
	r.SetAccountSink(func(enc string) { lastEncoded.Store(enc) })

	// Report 10 distinct windows + duplicate update on window 300 before resolution.
	// Pending map must stay bounded at max 8 windows and retain latest per Minutes.
	for i := int64(1); i <= 10; i++ {
		r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: i * 60, Used: float64(i * 5), Resets: 1796396400}}})
	}
	// Update window 300 (5h) with a fresher value.
	r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: 300, Used: 77, Resets: 1796396400}}})

	r.mu.Lock()
	pendLen := len(r.pending)
	r.mu.Unlock()
	if pendLen > maxPendingCodexRateLimitWindows {
		t.Fatalf("pending len = %d, exceeds max %d", pendLen, maxPendingCodexRateLimitWindows)
	}

	// Start async seq=1, then supersede with ResolveImmediate (seq=2) as ChatGPT.
	seq1, ok := r.BeginResolve(1, false)
	if !ok || seq1 != 1 {
		t.Fatalf("BeginResolve = (%d, %v), want (1, true)", seq1, ok)
	}
	if !r.ResolveImmediate(1, appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-1"}) {
		t.Fatal("ResolveImmediate failed")
	}
	// Stale seq=1 trying to overwrite with NotLoggedIn MUST be ignored!
	if r.Resolve(1, seq1, appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn}) {
		t.Fatal("stale seq1 overwrote newer seq2")
	}

	// Verify flushed limits include updated 300m=77% and at most 8 windows.
	spec := usage.AgentSpec{Name: "codex", Program: "/bin/codex", Env: env}
	acc := c.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if acc.GetStatus() != "available" || len(acc.GetLimits()) > maxPendingCodexRateLimitWindows {
		t.Fatalf("flushed acc = %+v", acc)
	}
	found300 := false
	for _, lim := range acc.GetLimits() {
		if lim.GetMinutes() == 300 && lim.GetUsed() == 77 {
			found300 = true
		}
	}
	if !found300 {
		t.Fatalf("missing latest 300m=77%% in flushed limits: %+v", acc.GetLimits())
	}

	// Verify account sink updated with ProviderAccountID.
	enc, _ := lastEncoded.Load().(string)
	parsed, ok := usage.ParseAccount(enc)
	if !ok || parsed.ProviderAccountID != "acct-1" || parsed.NoAccount || parsed.Pending {
		t.Fatalf("encoded account = %q (%+v), want attributable acct-1", enc, parsed)
	}

	// Close cancels an in-flight async probe and clears pending state.
	probeCanceled := make(chan struct{})
	r.StartAsyncResolve(t.Context(), 1, true, func(ctx context.Context) appserver.EffectiveAuth {
		<-ctx.Done()
		close(probeCanceled)
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT}
	})
	r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: 300, Used: 99}}})
	r.Close()

	select {
	case <-probeCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel in-flight async probe")
	}
	r.mu.Lock()
	if len(r.pending) != 0 {
		t.Fatalf("pending not cleared on Close: %d", len(r.pending))
	}
	r.mu.Unlock()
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

	snap := readCodexBootSnapshot(t.Context(), wsClient, env, appserver.RemoteLaunchSplit{})
	if snap.bootAuth.Kind != appserver.CodexAuthChatGPT || snap.bootAuth.ChatGPTAccountID != "acct-1" {
		t.Fatalf("bootAuth = %+v, want ChatGPT acct-1", snap.bootAuth)
	}

	b := newCodexBridge(t.Context(), "s-codex-auth", wsClient, nil, nil, nil)
	b.d = d
	b.bootAuth = snap.bootAuth
	b.initUsage = snap.usage
	b.launchCfg = &codexServerLaunchConfig{serverEnv: env}
	defer b.Close()

	col := d.usageCollector()
	col.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: acctID.Load().(string)}
	}
	baseAcct := col.AccountOf("codex", env)
	rep := newCodexUsageReporter(col, baseAcct)
	defer rep.Close()
	b.setUsageReporter(rep)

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
	b.mu.Lock()
	b.restartServer = func(context.Context, string) (*codexRestartOutcome, error) {
		return &codexRestartOutcome{
			client:   wsClient2,
			tuiCmd:   testSleepCommand(),
			bootAuth: appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn},
			initUsage: &protocol.Usage{
				Limits: []*protocol.RateLimit{{Minutes: 300, Used: 88, Resets: 1796396400}},
			},
		}, nil
	}
	b.mu.Unlock()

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

	snap := readCodexBootSnapshot(t.Context(), wsClient1, env, appserver.RemoteLaunchSplit{})
	if snap.bootAuth.Kind != appserver.CodexAuthChatGPT || snap.bootAuth.ChatGPTAccountID != "acct-OLD" {
		t.Fatalf("bootAuth = %+v, want acct-OLD", snap.bootAuth)
	}

	b := newCodexBridge(t.Context(), "s-codex-swap-race", wsClient1, nil, nil, nil)
	b.d = d
	b.bootAuth = snap.bootAuth
	b.initUsage = snap.usage
	b.launchCfg = &codexServerLaunchConfig{serverEnv: env}
	defer b.Close()

	var probedAcctID atomic.Value
	probedAcctID.Store("acct-OLD")
	col := d.usageCollector()
	col.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: probedAcctID.Load().(string)}
	}
	baseAcct := col.AccountOf("codex", env)
	rep := newCodexUsageReporter(col, baseAcct)
	defer rep.Close()
	b.setUsageReporter(rep)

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

	b.mu.Lock()
	b.restartServer = func(ctx context.Context, _ string) (*codexRestartOutcome, error) {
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
		return &codexRestartOutcome{
			client:   wsClient2,
			tuiCmd:   testSleepCommand(),
			bootAuth: appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-NEW"},
		}, nil
	}
	b.mu.Unlock()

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
	b.mu.Lock()
	b.restartServer = func(ctx context.Context, _ string) (*codexRestartOutcome, error) {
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
		return &codexRestartOutcome{
			client:   wsClient3,
			tuiCmd:   testSleepCommand(),
			bootAuth: appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn},
		}, nil
	}
	b.mu.Unlock()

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

func TestCodexOSSAndProfileHandlingInBootAuth(t *testing.T) {
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}
	if err := os.WriteFile(filepath.Join(codexHome, "gcp.config.toml"), []byte("model_provider = \"gcp\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var rpcCalls atomic.Int32
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		rpcCalls.Add(1)
		reply(map[string]any{"id": id, "result": map[string]any{}})
	})
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// --oss => immediate CodexAuthExternalProv, zero auth RPCs.
	gotOSS := resolveCodexBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "--oss"}), "")
	if gotOSS.Kind != appserver.CodexAuthExternalProv || rpcCalls.Load() != 0 {
		t.Fatalf("--oss bootAuth = %+v, rpcCalls = %d", gotOSS, rpcCalls.Load())
	}

	// --local-provider ollama => immediate CodexAuthExternalProv, zero auth RPCs.
	gotLP := resolveCodexBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "--local-provider", "ollama"}), "")
	if gotLP.Kind != appserver.CodexAuthExternalProv || gotLP.Provider != "ollama" || rpcCalls.Load() != 0 {
		t.Fatalf("--local-provider bootAuth = %+v, rpcCalls = %d", gotLP, rpcCalls.Load())
	}

	// -p gcp => immediate CodexAuthExternalProv from gcp.config.toml.
	gotGCP := resolveCodexBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "-p", "gcp"}), "")
	if gotGCP.Kind != appserver.CodexAuthExternalProv || gotGCP.Provider != "gcp" || rpcCalls.Load() != 0 {
		t.Fatalf("-p gcp bootAuth = %+v, rpcCalls = %d", gotGCP, rpcCalls.Load())
	}

	// -p missing => fail-closed CodexAuthUnknown.
	gotMissing := resolveCodexBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "-p", "missing"}), "")
	if gotMissing.Kind != appserver.CodexAuthUnknown || rpcCalls.Load() != 0 {
		t.Fatalf("-p missing bootAuth = %+v, rpcCalls = %d", gotMissing, rpcCalls.Load())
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

func FuzzCodexUsageReporterOrdering(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Add([]byte{0, 5, 1, 1, 3, 2, 4, 1, 0, 5, 6})
	f.Add([]byte{2, 0, 1, 0, 3, 1, 5, 2, 0, 1, 6, 0, 1})

	f.Fuzz(func(t *testing.T, ops []byte) {
		c := usage.NewCollector()
		env := map[string]string{"CODEX_HOME": "/tmp/fuzz-codex-home", "OPENAI_BASE_URL": "", "CODEX_ACCESS_TOKEN": ""}
		baseAcct := c.AccountOf("codex", env)
		r := newCodexUsageReporter(c, baseAcct)
		defer r.Close()

		// Reference model tracking exact invariants.
		var (
			refClosed   bool
			refEpoch    uint64 = 1
			refSeq      uint64
			refResolved bool
			refChatGPT  bool
			refAcctID   string
			refPending  = map[int64]float64{}
			refOrder    []int64
			openSeqs    []struct {
				epoch uint64
				seq   uint64
			}
		)

		authForByte := func(b byte) appserver.EffectiveAuth {
			switch b % 6 {
			case 0:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-A"}
			case 1:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-B"}
			case 2:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn}
			case 3:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthAPIKey}
			case 4:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthExternalProv, Provider: "gcp"}
			default:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
			}
		}

		for i := 0; i+1 < len(ops); i += 2 {
			op := ops[i] % 7
			arg := ops[i+1]

			switch op {
			case 0: // Report(mins, used)
				mins := int64(arg%12) * 60 // includes 0 (invalid) and up to 11 distinct windows (> 8 cap!)
				used := float64(arg % 101)
				r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: mins, Used: used, Resets: 1796396400}}})
				if !refClosed && !refResolved && mins > 0 {
					if _, exists := refPending[mins]; !exists {
						if len(refPending) >= maxPendingCodexRateLimitWindows && len(refOrder) > 0 {
							evict := refOrder[0]
							refOrder = refOrder[1:]
							delete(refPending, evict)
						}
						refOrder = append(refOrder, mins)
					}
					refPending[mins] = used
				}

			case 1: // BeginResolve(epoch, clearPending)
				ep := refEpoch
				if arg&1 != 0 && refEpoch > 1 {
					ep = refEpoch - 1 // stale epoch attempt
				}
				clearP := (arg & 2) != 0
				seq, ok := r.BeginResolve(ep, clearP)
				wantOK := !refClosed && ep >= refEpoch
				if ok != wantOK {
					t.Fatalf("BeginResolve(%d, %v) ok=%v, want %v", ep, clearP, ok, wantOK)
				}
				if ok {
					if ep > refEpoch || clearP || refResolved {
						clear(refPending)
						refOrder = nil
					}
					refEpoch = ep
					refSeq++
					if seq != refSeq {
						t.Fatalf("BeginResolve seq=%d, want %d", seq, refSeq)
					}
					refResolved = false
					refChatGPT = false
					refAcctID = ""
					openSeqs = append(openSeqs, struct{ epoch, seq uint64 }{ep, seq})
				}

			case 2: // Resolve(out-of-order / in-order from openSeqs)
				if len(openSeqs) == 0 {
					continue
				}
				idx := int(arg) % len(openSeqs)
				pick := openSeqs[idx]
				auth := authForByte(arg >> 2)
				applied := r.Resolve(pick.epoch, pick.seq, auth)
				wantApplied := !refClosed && (pick.epoch > refEpoch || (pick.epoch == refEpoch && pick.seq >= refSeq))
				if applied != wantApplied {
					t.Fatalf("Resolve(%d,%d) applied=%v, want %v (ref=%d,%d)", pick.epoch, pick.seq, applied, wantApplied, refEpoch, refSeq)
				}
				if applied {
					if pick.epoch > refEpoch {
						refEpoch = pick.epoch
						clear(refPending)
						refOrder = nil
					}
					refSeq = pick.seq
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 3: // ResolveImmediate(epoch, auth)
				ep := refEpoch
				if arg&1 != 0 && refEpoch > 1 {
					ep = refEpoch - 1
				}
				auth := authForByte(arg >> 1)
				applied := r.ResolveImmediate(ep, auth)
				wantApplied := !refClosed && ep >= refEpoch
				if applied != wantApplied {
					t.Fatalf("ResolveImmediate(%d) applied=%v, want %v", ep, applied, wantApplied)
				}
				if applied {
					refEpoch = ep
					refSeq++
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 4: // ResolveBoot(epoch, seq, auth)
				var ep, sq uint64
				switch arg & 3 {
				case 0: // matching current epoch + current seq (BeginResolve -> ResolveBoot)
					ep = refEpoch
					sq = refSeq
				case 1: // advancing epoch
					ep = refEpoch + 1
					sq = 0
				case 2: // stale seq on current epoch
					ep = refEpoch
					if refSeq > 0 {
						sq = refSeq - 1
					}
				default: // stale epoch
					if refEpoch > 1 {
						ep = refEpoch - 1
					} else {
						ep = refEpoch
					}
					sq = refSeq
				}
				auth := authForByte(arg >> 2)
				applied := r.ResolveBoot(ep, sq, auth)
				wantApplied := !refClosed && (ep > refEpoch || (ep == refEpoch && sq >= refSeq))
				if applied != wantApplied {
					t.Fatalf("ResolveBoot(%d,%d) applied=%v, want %v (ref=%d,%d)", ep, sq, applied, wantApplied, refEpoch, refSeq)
				}
				if applied {
					refEpoch = ep
					refSeq = max(refSeq, sq) + 1
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 5: // EnsureBootResolved
				ep := refEpoch
				auth := authForByte(arg)
				applied := r.EnsureBootResolved(ep, auth)
				wantApplied := !refClosed && !refResolved
				if applied != wantApplied {
					t.Fatalf("EnsureBootResolved(%d) applied=%v, want %v", ep, applied, wantApplied)
				}
				if applied {
					refSeq++
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 6: // Close (only occasionally so sequences stay rich)
				if arg%4 == 0 {
					r.Close()
					refClosed = true
					refResolved = false
					refChatGPT = false
					refAcctID = ""
					clear(refPending)
					refOrder = nil
				}
			}

			// Verify invariants after EVERY step.
			r.mu.Lock()
			if len(r.pending) > maxPendingCodexRateLimitWindows {
				r.mu.Unlock()
				t.Fatalf("pending len %d > max %d", len(r.pending), maxPendingCodexRateLimitWindows)
			}
			if refClosed && len(r.pending) != 0 {
				r.mu.Unlock()
				t.Fatalf("pending non-empty after Close: %d", len(r.pending))
			}
			if len(r.pending) != len(refPending) {
				gotLen := len(r.pending)
				r.mu.Unlock()
				t.Fatalf("pending len=%d, ref=%d (closed=%v resolved=%v)", gotLen, len(refPending), refClosed, refResolved)
			}
			r.mu.Unlock()

			gotAcct, hasAcct := r.CurrentAccount()
			if refClosed {
				if hasAcct {
					t.Fatalf("closed reporter still returned account %+v", gotAcct)
				}
			} else {
				wantHas := refResolved && refChatGPT
				if hasAcct != wantHas {
					t.Fatalf("CurrentAccount has=%v, want %v (refResolved=%v refChatGPT=%v)", hasAcct, wantHas, refResolved, refChatGPT)
				}
				if hasAcct && gotAcct.ProviderAccountID != refAcctID {
					t.Fatalf("CurrentAccount ProviderAccountID=%q, want %q", gotAcct.ProviderAccountID, refAcctID)
				}
			}
		}
	})
}
