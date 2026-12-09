package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

func dialMockAuthServer(t *testing.T, handler func(id json.RawMessage, method string, params json.RawMessage, reply func(any))) *AppServerClient {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		reply := func(v any) {
			_ = conn.WriteJSON(v)
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			handler(req.ID, req.Method, req.Params, reply)
		}
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + srv.URL[len("http"):]
	client, err := DialAppServerWS(t.Context(), wsURL, "")
	if err != nil {
		t.Fatalf("DialAppServerWS: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestResolveEffectiveAuthTwoStagePipeline(t *testing.T) {
	t.Run("stage1 short-circuits without token access or account/read", func(t *testing.T) {
		cases := []struct {
			name          string
			modelProvider string
			authStatus    map[string]any
			wantKind      CodexAuthKind
			wantProv      string
		}{
			{
				name:          "external provider gcp (requiresOpenaiAuth=false)",
				modelProvider: "gcp",
				authStatus:    map[string]any{"authMethod": nil, "authToken": nil, "requiresOpenaiAuth": false},
				wantKind:      CodexAuthExternalProv,
				wantProv:      "gcp",
			},
			{
				name:          "external provider ollama (requiresOpenaiAuth=false)",
				modelProvider: "ollama",
				authStatus:    map[string]any{"authMethod": nil, "authToken": nil, "requiresOpenaiAuth": false},
				wantKind:      CodexAuthExternalProv,
				wantProv:      "ollama",
			},
			{
				name:       "ephemeral/not logged in (authMethod=null)",
				authStatus: map[string]any{"authMethod": nil, "authToken": nil, "requiresOpenaiAuth": true},
				wantKind:   CodexAuthNotLoggedIn,
			},
			{
				name:       "apikey",
				authStatus: map[string]any{"authMethod": "apikey", "authToken": nil, "requiresOpenaiAuth": true},
				wantKind:   CodexAuthAPIKey,
			},
			{
				name:       "bedrockApiKey",
				authStatus: map[string]any{"authMethod": "bedrockApiKey", "authToken": nil, "requiresOpenaiAuth": true},
				wantKind:   CodexAuthExternalProv,
				wantProv:   "bedrock",
			},
			{
				name:       "bedrockAccessKeys",
				authStatus: map[string]any{"authMethod": "bedrockAccessKeys", "authToken": nil, "requiresOpenaiAuth": true},
				wantKind:   CodexAuthExternalProv,
				wantProv:   "bedrock",
			},
			{
				name:       "headers",
				authStatus: map[string]any{"authMethod": "headers", "authToken": nil, "requiresOpenaiAuth": true},
				wantKind:   CodexAuthUnsupported,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var accountReadCalls atomic.Int32
				var gotParams GetAuthStatusParams
				client := dialMockAuthServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
					switch method {
					case "getAuthStatus":
						_ = json.Unmarshal(params, &gotParams)
						reply(map[string]any{"id": id, "result": tc.authStatus})
					case "account/read":
						accountReadCalls.Add(1)
						reply(map[string]any{"id": id, "result": map[string]any{}})
					}
				})
				got, err := ResolveEffectiveAuth(t.Context(), client, tc.modelProvider)
				if err != nil {
					t.Fatalf("ResolveEffectiveAuth: %v", err)
				}
				if gotParams.IncludeToken || gotParams.RefreshToken {
					t.Fatalf("Stage 1 must request includeToken=false, refreshToken=false; got %+v", gotParams)
				}
				if accountReadCalls.Load() != 0 {
					t.Fatalf("Stage 1 should not call account/read (got %d calls)", accountReadCalls.Load())
				}
				if got.Kind != tc.wantKind {
					t.Fatalf("Kind = %v, want %v (full: %+v)", got.Kind, tc.wantKind, got)
				}
				if tc.wantProv != "" && got.Provider != tc.wantProv {
					t.Fatalf("Provider = %q, want %q", got.Provider, tc.wantProv)
				}
			})
		}
	})

	t.Run("stage2 confirms ChatGPT, plan-bearing AgentIdentity, and rejects plan-less AgentIdentity", func(t *testing.T) {
		cases := []struct {
			name        string
			authMethod  string
			accountResp map[string]any
			wantKind    CodexAuthKind
			wantPlan    string
			wantAcctID  string
			wantUserID  string
		}{
			{
				name:       "chatgpt with workspace routing",
				authMethod: "chatgpt",
				accountResp: map[string]any{
					"account":            map[string]any{"type": "chatgpt", "email": "u@example.com", "planType": "pro"},
					"userId":             "user-123",
					"requiresOpenaiAuth": true,
					"workspaceRouting":   map[string]any{"chatgptAccountId": "acct-99", "backendOrigin": "https://chatgpt.com", "accountRoutingOverride": "NO_CONSTRAINT"},
				},
				wantKind:   CodexAuthChatGPT,
				wantPlan:   "pro",
				wantAcctID: "acct-99",
				wantUserID: "user-123",
			},
			{
				name:       "agentIdentity with plan maps to chatgpt",
				authMethod: "agentIdentity",
				accountResp: map[string]any{
					"account":            map[string]any{"type": "chatgpt", "planType": "team"},
					"userId":             "user-ai",
					"requiresOpenaiAuth": true,
					"workspaceRouting":   map[string]any{"chatgptAccountId": "acct-ai"},
				},
				wantKind:   CodexAuthChatGPT,
				wantPlan:   "team",
				wantAcctID: "acct-ai",
				wantUserID: "user-ai",
			},
			{
				name:       "agentIdentity without plan is non-chatgpt",
				authMethod: "agentIdentity",
				accountResp: map[string]any{
					"account":            nil,
					"userId":             nil,
					"requiresOpenaiAuth": true,
					"workspaceRouting":   nil,
				},
				wantKind: CodexAuthUnsupported,
			},
			{
				name:       "personalAccessToken with chatgpt plan",
				authMethod: "personalAccessToken",
				accountResp: map[string]any{
					"account":            map[string]any{"type": "chatgpt", "planType": "plus"},
					"requiresOpenaiAuth": true,
					"workspaceRouting":   map[string]any{"chatgptAccountId": "acct-pat"},
				},
				wantKind:   CodexAuthChatGPT,
				wantPlan:   "plus",
				wantAcctID: "acct-pat",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var acctParams AccountReadParams
				var sawAcctRead bool
				client := dialMockAuthServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
					switch method {
					case "getAuthStatus":
						reply(map[string]any{"id": id, "result": map[string]any{
							"authMethod":         tc.authMethod,
							"authToken":          nil,
							"requiresOpenaiAuth": true,
						}})
					case "account/read":
						sawAcctRead = true
						_ = json.Unmarshal(params, &acctParams)
						reply(map[string]any{"id": id, "result": tc.accountResp})
					}
				})
				got, err := ResolveEffectiveAuth(t.Context(), client, "")
				if err != nil {
					t.Fatalf("ResolveEffectiveAuth: %v", err)
				}
				if !sawAcctRead {
					t.Fatal("expected Stage 2 account/read call")
				}
				if acctParams.RefreshToken {
					t.Fatal("Stage 2 account/read must set refreshToken=false")
				}
				if got.Kind != tc.wantKind || got.PlanType != tc.wantPlan || got.ChatGPTAccountID != tc.wantAcctID || got.UserID != tc.wantUserID {
					t.Fatalf("got = %+v, want kind=%v plan=%q acctID=%q userID=%q", got, tc.wantKind, tc.wantPlan, tc.wantAcctID, tc.wantUserID)
				}
			})
		}
	})

	t.Run("method-not-found fallback from getAuthStatus to account/read", func(t *testing.T) {
		client := dialMockAuthServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
			switch method {
			case "getAuthStatus":
				reply(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "method not found"}})
			case "account/read":
				reply(map[string]any{"id": id, "result": map[string]any{
					"account":            map[string]any{"type": "gcp"},
					"requiresOpenaiAuth": false,
				}})
			}
		})
		got, err := ResolveEffectiveAuth(t.Context(), client, "gcp")
		if err != nil {
			t.Fatalf("ResolveEffectiveAuth: %v", err)
		}
		if got.Kind != CodexAuthExternalProv || got.Provider != "gcp" {
			t.Fatalf("got = %+v, want external provider gcp", got)
		}
	})
}

func TestConfigReadResultDecodesModelProvider(t *testing.T) {
	client := dialMockAuthServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "config/read" {
			reply(map[string]any{
				"id": id,
				"result": map[string]any{
					"config": map[string]any{
						"model":          "gemini-2.5-pro",
						"model_provider": "gcp",
					},
				},
			})
		}
	})
	res, err := client.ConfigRead(t.Context())
	if err != nil {
		t.Fatalf("ConfigRead: %v", err)
	}
	if res.Config.ModelProvider != "gcp" {
		t.Fatalf("ModelProvider = %q, want %q", res.Config.ModelProvider, "gcp")
	}
}

func TestBuildProbeArgvSubcommandFlagSeparationAndProfiles(t *testing.T) {
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	// Valid profile with model_provider + cli_auth_credentials_store.
	if err := os.WriteFile(filepath.Join(codexHome, "work.config.toml"), []byte(
		"model_provider = \"gcp\"\ncli_auth_credentials_store = \"ephemeral\"\nmodel = \"o3\"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	// Ambiguous profile with custom model_providers table.
	if err := os.WriteFile(filepath.Join(codexHome, "ambig.config.toml"), []byte(
		"[model_providers.custom]\nbase_url = \"https://example.com\"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	// Corrupt TOML profile.
	if err := os.WriteFile(filepath.Join(codexHome, "broken.config.toml"), []byte("model_provider = [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. app-server --stdio keeps -c, --enable, --disable, --strict-config; never -p/--profile.
	cmd := []string{
		"/usr/local/bin/codex",
		"-p", "work",
		"-c", `foo="bar"`,
		"--enable", "feat_a",
		"--disable=feat_b",
		"--strict-config",
		"--model", "gpt-5",
		"-s", "workspace-write",
		"resume", "01a1fa9c-4bba-78b2-8feb-b560a85e0978",
	}
	asPlan := BuildProbeArgv(cmd, nil, env, ProbeAppServerStdio)
	if asPlan.Immediate != nil {
		t.Fatalf("unexpected immediate auth: %+v", asPlan.Immediate)
	}
	wantAS := []string{
		"/usr/local/bin/codex", "app-server", "--stdio",
		"-c", `model_provider="gcp"`,
		"-c", `cli_auth_credentials_store="ephemeral"`,
		"-c", `foo="bar"`,
		"--enable", "feat_a",
		"--disable", "feat_b",
		"--strict-config",
	}
	if !slices.Equal(asPlan.Argv, wantAS) {
		t.Fatalf("app-server argv =\n%q\nwant:\n%q", asPlan.Argv, wantAS)
	}

	// 2. login status keeps ONLY -c, --enable, --disable; NEVER -p/--profile or --strict-config!
	lsPlan := BuildProbeArgv(cmd, nil, env, ProbeLoginStatus)
	if lsPlan.Immediate != nil {
		t.Fatalf("unexpected immediate auth: %+v", lsPlan.Immediate)
	}
	wantLS := []string{
		"/usr/local/bin/codex", "login", "status",
		"-c", `model_provider="gcp"`,
		"-c", `cli_auth_credentials_store="ephemeral"`,
		"-c", `foo="bar"`,
		"--enable", "feat_a",
		"--disable", "feat_b",
	}
	if !slices.Equal(lsPlan.Argv, wantLS) {
		t.Fatalf("login status argv =\n%q\nwant:\n%q", lsPlan.Argv, wantLS)
	}

	// 3. --oss and --local-provider => immediate CodexAuthExternalProv (no probe subprocess).
	for _, tc := range []struct {
		name     string
		cmd      []string
		wantProv string
	}{
		{"oss flag", []string{"codex", "--oss"}, "oss"},
		{"local-provider separate", []string{"codex", "--local-provider", "ollama"}, "ollama"},
		{"local-provider equals", []string{"codex", "--local-provider=lmstudio"}, "lmstudio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sub := range []ProbeSubcommand{ProbeAppServerStdio, ProbeLoginStatus} {
				p := BuildProbeArgv(tc.cmd, nil, env, sub)
				if p.Immediate == nil || p.Immediate.Kind != CodexAuthExternalProv || p.Immediate.Provider != tc.wantProv {
					t.Fatalf("sub=%v plan=%+v, want immediate CodexAuthExternalProv(%q)", sub, p, tc.wantProv)
				}
			}
		})
	}

	// 4. Missing, unparseable, path-traversal, ambiguous, or dangling -p => fail-closed CodexAuthUnknown.
	for _, badCmd := range [][]string{
		{"codex", "-p", "nonexistent"},
		{"codex", "--profile=broken"},
		{"codex", "-pambig"},
		{"codex", "-p", "../escape"},
		{"codex", "-p"},
		{"codex", "--remote", "ws://127.0.0.1:9000"},
	} {
		p := BuildProbeArgv(badCmd, nil, env, ProbeAppServerStdio)
		if p.Immediate == nil || p.Immediate.Kind != CodexAuthUnknown {
			t.Fatalf("BuildProbeArgv(%q) = %+v, want immediate CodexAuthUnknown", badCmd, p)
		}
	}

	// 5. Wrapper commands preserve full prefix before subcommand.
	wrapPlan := BuildProbeArgv([]string{"npx", "-y", "@openai/codex"}, []string{"-c", "cli_auth_credentials_store=ephemeral"}, env, ProbeAppServerStdio)
	wantWrap := []string{"npx", "-y", "@openai/codex", "app-server", "--stdio", "-c", "cli_auth_credentials_store=ephemeral"}
	if !slices.Equal(wrapPlan.Argv, wantWrap) {
		t.Fatalf("wrapper argv = %q, want %q", wrapPlan.Argv, wantWrap)
	}

	// 6. EffectiveAuthFlagsKey ignores Mako session wiring flags but isolates auth/provider flags.
	makoInjected := []string{
		"/bin/codex",
		"-c", `hooks.Stop=[{hooks=[{type="command",command="mako hook",timeout=5}]}]`,
		"-c", `mcp_servers.mako.url="http://127.0.0.1:9/mcp"`,
		"-c", `model_reasoning_effort="high"`,
		"-c", `service_tier="fast"`,
		"-c", `sandbox_mode="danger-full-access"`,
	}
	if got := EffectiveAuthFlagsKey(makoInjected, nil, env); got != "" {
		t.Fatalf("Mako-injected non-auth flags should produce empty EffectiveAuthFlagsKey, got %q", got)
	}
	k1 := EffectiveAuthFlagsKey([]string{"/bin/codex", "-c", `model_provider="gcp"`}, nil, env)
	k2 := EffectiveAuthFlagsKey([]string{"/bin/codex", "-c", `cli_auth_credentials_store="ephemeral"`}, nil, env)
	k3 := EffectiveAuthFlagsKey([]string{"/bin/codex", "--oss"}, nil, env)
	if k1 == "" || k2 == "" || k3 == "" || k1 == k2 || k2 == k3 || k1 == k3 {
		t.Fatalf("expected distinct non-empty auth flags keys, got k1=%q k2=%q k3=%q", k1, k2, k3)
	}
}

func TestSplitRemoteLaunchAndInspectProfileAuth(t *testing.T) {
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}
	if err := os.WriteFile(filepath.Join(codexHome, "gcp.config.toml"), []byte("model_provider = \"gcp\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "eph.config.toml"), []byte("cli_auth_credentials_store = \"ephemeral\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "harmless.config.toml"), []byte("model = \"o3\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sOSS := SplitRemoteLaunch([]string{"codex", "--oss"})
	if !sOSS.OSS || sOSS.LocalProvider != "" {
		t.Fatalf("SplitRemoteLaunch(--oss) = %+v", sOSS)
	}
	sLP := SplitRemoteLaunch([]string{"codex", "--local-provider=ollama"})
	if !sLP.OSS || sLP.LocalProvider != "ollama" {
		t.Fatalf("SplitRemoteLaunch(--local-provider) = %+v", sLP)
	}
	sProf := SplitRemoteLaunch([]string{"codex", "-p", "gcp"})
	if sProf.Profile != "gcp" || sProf.ProfileInvalid {
		t.Fatalf("SplitRemoteLaunch(-p gcp) = %+v", sProf)
	}

	if got := InspectProfileAuth("gcp", false, nil, env); got == nil || got.Kind != CodexAuthExternalProv || got.Provider != "gcp" {
		t.Fatalf("InspectProfileAuth(gcp) = %+v", got)
	}
	// Explicit CLI -c model_provider="openai" overrides profile model_provider.
	if got := InspectProfileAuth("gcp", false, []string{"-c", `model_provider="openai"`}, env); got != nil {
		t.Fatalf("InspectProfileAuth(gcp with CLI override) = %+v, want nil", got)
	}
	// Ephemeral store in profile fails closed on managed app-server (which does not receive -p).
	if got := InspectProfileAuth("eph", false, nil, env); got == nil || got.Kind != CodexAuthUnknown {
		t.Fatalf("InspectProfileAuth(eph) = %+v, want CodexAuthUnknown", got)
	}
	// Harmless profile setting only model lets live app-server auth proceed.
	if got := InspectProfileAuth("harmless", false, nil, env); got != nil {
		t.Fatalf("InspectProfileAuth(harmless) = %+v, want nil", got)
	}
	// Missing profile fails closed.
	if got := InspectProfileAuth("missing", false, nil, env); got == nil || got.Kind != CodexAuthUnknown {
		t.Fatalf("InspectProfileAuth(missing) = %+v, want CodexAuthUnknown", got)
	}
}

const authHelperEnv = "MAKO_APPSERVER_AUTH_HELPER"

func TestAuthStdioHelperProcess(t *testing.T) {
	mode := os.Getenv(authHelperEnv)
	if mode == "" {
		return
	}
	defer os.Exit(0)
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req peerRequest
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"userAgent": "codex/0.174.0"}})
		case "getAuthStatus":
			switch mode {
			case "chatgpt":
				_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"authMethod": "chatgpt", "authToken": nil, "requiresOpenaiAuth": true}})
			case "gcp":
				_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"authMethod": nil, "authToken": nil, "requiresOpenaiAuth": false}})
			}
		case "account/read":
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{
				"account":            map[string]any{"type": "chatgpt", "planType": "pro"},
				"userId":             "u-stdio",
				"requiresOpenaiAuth": true,
				"workspaceRouting":   map[string]any{"chatgptAccountId": "acct-stdio"},
			}})
		}
	}
}

func TestQueryAuthStdioEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix stdio helper")
	}
	argv := []string{os.Args[0], "-test.run=^TestAuthStdioHelperProcess$"}
	got, err := QueryAuthStdio(context.Background(), argv, map[string]string{authHelperEnv: "chatgpt"}, "")
	if err != nil {
		t.Fatalf("QueryAuthStdio(chatgpt): %v", err)
	}
	if got.Kind != CodexAuthChatGPT || got.PlanType != "pro" || got.ChatGPTAccountID != "acct-stdio" || got.UserID != "u-stdio" {
		t.Fatalf("QueryAuthStdio(chatgpt) = %+v", got)
	}

	gotGCP, err := QueryAuthStdio(context.Background(), argv, map[string]string{authHelperEnv: "gcp"}, "gcp")
	if err != nil {
		t.Fatalf("QueryAuthStdio(gcp): %v", err)
	}
	if gotGCP.Kind != CodexAuthExternalProv || gotGCP.Provider != "gcp" {
		t.Fatalf("QueryAuthStdio(gcp) = %+v", gotGCP)
	}
}

func TestReadHomeConfigAuthAndEffectiveCredentialsStore(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"CODEX_HOME": dir}

	// Missing config.toml is valid and empty.
	if mp, cs, ok := ReadHomeConfigAuth(env); !ok || mp != "" || cs != "" {
		t.Fatalf("missing config.toml: (%q, %q, %v), want (\"\", \"\", true)", mp, cs, ok)
	}

	// Top-level model_provider and cli_auth_credentials_store.
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("model_provider = \"gcp\"\ncli_auth_credentials_store = \"keyring\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if mp, cs, ok := ReadHomeConfigAuth(env); !ok || mp != "gcp" || cs != "keyring" {
		t.Fatalf("top-level config.toml: (%q, %q, %v), want (gcp, keyring, true)", mp, cs, ok)
	}

	// Precedence: CLI -c > -p profile > config.toml.
	if got := EffectiveCredentialsStore([]string{"codex"}, nil, env); got != "keyring" {
		t.Fatalf("EffectiveCredentialsStore(config.toml) = %q, want keyring", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "work.config.toml"), []byte("cli_auth_credentials_store = \"ephemeral\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := EffectiveCredentialsStore([]string{"codex"}, []string{"-p", "work"}, env); got != "ephemeral" {
		t.Fatalf("EffectiveCredentialsStore(-p work) = %q, want ephemeral", got)
	}
	if got := EffectiveCredentialsStore([]string{"codex"}, []string{"-p", "work", "-c", "cli_auth_credentials_store=file"}, env); got != "file" {
		t.Fatalf("EffectiveCredentialsStore(-c file override) = %q, want file", got)
	}

	// Inline active [profiles.<name>] overrides top-level config.toml.
	if err := os.WriteFile(cfgPath, []byte("profile = \"alt\"\nmodel_provider = \"openai\"\n[profiles.alt]\nmodel_provider = \"ollama\"\ncli_auth_credentials_store = \"ephemeral\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if mp, cs, ok := ReadHomeConfigAuth(env); !ok || mp != "ollama" || cs != "ephemeral" {
		t.Fatalf("inline profile config.toml: (%q, %q, %v), want (ollama, ephemeral, true)", mp, cs, ok)
	}

	// Unparseable config.toml fails closed (ok=false).
	if err := os.WriteFile(cfgPath, []byte("model_provider = [unterminated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ReadHomeConfigAuth(env); ok {
		t.Fatal("invalid TOML config.toml returned ok=true, want false")
	}

	// Non-string model_provider fails closed (ok=false).
	if err := os.WriteFile(cfgPath, []byte("model_provider = 123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ReadHomeConfigAuth(env); ok {
		t.Fatal("non-string model_provider returned ok=true, want false")
	}

	// BuildProbeArgv sets StrictConfig=true when --strict-config is passed.
	plan := BuildProbeArgv([]string{"codex"}, []string{"--strict-config"}, env, ProbeAppServerStdio)
	if !plan.StrictConfig {
		t.Fatal("BuildProbeArgv(--strict-config) StrictConfig=false, want true")
	}
}
