package daemon

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestCodexBridgeControlsConfigureAndLiveSync(t *testing.T) {
	t.Run("model, effort clamp, permission modes, plan enter/exit, refresh retry, and WatchChat wakeup", func(t *testing.T) {
		var mu sync.Mutex
		var updates []map[string]any
		var wroteGlobalConfig bool
		includeNewModel := false

		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "config/value/write":
				mu.Lock()
				wroteGlobalConfig = true
				mu.Unlock()
				reply(map[string]any{"id": id, "result": map[string]any{}})
			case "model/list":
				mu.Lock()
				extra := includeNewModel
				mu.Unlock()
				data := []map[string]any{
					{
						"id":                     "gpt-6.2-sol",
						"displayName":            "GPT-6.2-Sol",
						"isDefault":              true,
						"defaultReasoningEffort": "low",
						"supportedReasoningEfforts": []map[string]any{
							{"reasoningEffort": "low"},
							{"reasoningEffort": "medium"},
							{"reasoningEffort": "high"},
							{"reasoningEffort": "xhigh"},
							{"reasoningEffort": "max"},
							{"reasoningEffort": "ultra"},
						},
					},
					{
						"id":                     "gpt-5.5",
						"displayName":            "GPT-5.5",
						"defaultReasoningEffort": "medium",
						"supportedReasoningEfforts": []map[string]any{
							{"reasoningEffort": "low"},
							{"reasoningEffort": "medium"},
							{"reasoningEffort": "high"},
							{"reasoningEffort": "xhigh"},
						},
					},
				}
				if extra {
					data = append(data, map[string]any{
						"id":                     "gpt-7-preview",
						"displayName":            "GPT-7 Preview",
						"defaultReasoningEffort": "high",
						"supportedReasoningEfforts": []map[string]any{
							{"reasoningEffort": "high"},
						},
					})
				}
				reply(map[string]any{"id": id, "result": map[string]any{"data": data}})
			case "thread/settings/update":
				var p map[string]any
				_ = json.Unmarshal(params, &p)
				mu.Lock()
				updates = append(updates, p)
				mu.Unlock()
				reply(map[string]any{"id": id, "result": map[string]any{}})
			case "thread/backgroundTerminals/list":
				reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
			}
		})

		wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		s, err := session.Start(session.Spec{
			ID: "codex-controls-1", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.sessions.add(s)

		b := newCodexBridge(t.Context(), s.ID(), wsClient, nil, nil, nil)
		b.launchCfg = &codexServerLaunchConfig{
			split: appserver.RemoteLaunchSplit{WritableRoots: []string{"/extra/dir"}},
		}
		entries, models, defModel, defEffort := fetchCodexModelCatalog(t.Context(), wsClient, nil)
		b.mu.Lock()
		b.tid = "th-ctrl"
		b.subscribed = true
		b.modelEntries = entries
		b.modelCatalog = models
		b.model = defModel
		b.effort = defEffort
		b.initUsage = &protocol.Usage{Model: defModel, Effort: defEffort, PermissionMode: "acceptEdits"}
		b.mu.Unlock()
		d.attachCodexBridge(s, b)
		defer b.Close()

		// 1. Controls advertised immediately on attach.
		ctrl := s.Info().GetControls()
		if !ctrl.GetFastMode() ||
			!slices.Equal(ctrl.GetModels(), []string{"gpt-6.2-sol", "gpt-5.5"}) ||
			!slices.Equal(ctrl.GetEfforts(), []string{"low", "medium", "high", "xhigh", "max", "ultra"}) ||
			!slices.Equal(ctrl.GetModes(), []string{"default", "readOnly", "acceptEdits", "plan", "bypassPermissions"}) ||
			len(ctrl.GetModelCatalog()) != 2 {
			t.Fatalf("unexpected initial Codex Controls: %+v", ctrl)
		}

		// Subscribe to WatchChat feed to verify settings changes trigger immediate re-reads.
		feed, stopWatch := d.live.follow(liveKey(s.ID(), ""), func() int64 { return 0 })
		defer stopWatch()
		<-feed // drain initial snapshot

		callConfigure := func(req *protocol.ConfigureAgent) (*protocol.SessionInfo, error) {
			req.SessionId = s.ID()
			st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
				return d.handleConfigureAgent(t.Context(), st, env)
			}, protocol.TypeConfigureAgent, req)
			type recvRes struct {
				env *protocol.Envelope
				err error
			}
			recvCh := make(chan recvRes, 1)
			go func() {
				env, err := st.Recv()
				recvCh <- recvRes{env: env, err: err}
			}()
			select {
			case err := <-done:
				if err != nil {
					return nil, err
				}
				r := <-recvCh
				if r.err != nil {
					return nil, r.err
				}
				return r.env.GetSessionInfo(), nil
			case r := <-recvCh:
				err := <-done
				if err != nil {
					return nil, err
				}
				if r.err != nil {
					return nil, r.err
				}
				return r.env.GetSessionInfo(), nil
			}
		}

		// 2. Set effort to "ultra" on gpt-6.2-sol.
		if _, err := callConfigure(&protocol.ConfigureAgent{Effort: "ultra"}); err != nil {
			t.Fatalf("ConfigureAgent(effort=ultra): %v", err)
		}
		if got := s.Reported().GetEffort(); got != "ultra" {
			t.Fatalf("Reported().Effort = %q, want ultra", got)
		}
		select {
		case live := <-feed:
			if !live.GetLogged() {
				t.Fatalf("expected Logged=true wakeup after ConfigureAgent, got %+v", live)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for WatchChat wakeup after ConfigureAgent")
		}

		// 3. Switch model to gpt-5.5 (which only supports low..xhigh): effort auto-clamps to "medium".
		if _, err := callConfigure(&protocol.ConfigureAgent{Model: "gpt-5.5"}); err != nil {
			t.Fatalf("ConfigureAgent(model=gpt-5.5): %v", err)
		}
		if rep := s.Reported(); rep.GetModel() != "gpt-5.5" || rep.GetEffort() != "medium" {
			t.Fatalf("after switch to gpt-5.5: model=%q effort=%q, want gpt-5.5 / medium", rep.GetModel(), rep.GetEffort())
		}

		// 4. Reject unsupported effort "ultra" on gpt-5.5.
		if _, err := callConfigure(&protocol.ConfigureAgent{Effort: "ultra"}); err == nil || !strings.Contains(err.Error(), "does not support effort") {
			t.Fatalf("ConfigureAgent(unsupported effort) err = %v, want 'does not support effort'", err)
		}

		// 5. Switch into plan mode, then back to acceptEdits (preserving writableRoots & clearing plan).
		if _, err := callConfigure(&protocol.ConfigureAgent{Mode: "plan"}); err != nil {
			t.Fatalf("ConfigureAgent(mode=plan): %v", err)
		}
		if got := s.Reported().GetPermissionMode(); got != "plan" {
			t.Fatalf("Reported().PermissionMode = %q, want plan", got)
		}
		if _, err := callConfigure(&protocol.ConfigureAgent{Mode: "acceptEdits"}); err != nil {
			t.Fatalf("ConfigureAgent(mode=acceptEdits): %v", err)
		}
		if got := s.Reported().GetPermissionMode(); got != "acceptEdits" {
			t.Fatalf("Reported().PermissionMode = %q, want acceptEdits", got)
		}

		// 6. Newly available model triggers live model/list refresh and succeeds.
		mu.Lock()
		includeNewModel = true
		mu.Unlock()
		info, err := callConfigure(&protocol.ConfigureAgent{Model: "gpt-7-preview"})
		if err != nil {
			t.Fatalf("ConfigureAgent(refreshed model): %v", err)
		}
		if !slices.Contains(info.GetControls().GetModels(), "gpt-7-preview") {
			t.Fatalf("refreshed Controls.Models missing gpt-7-preview: %v", info.GetControls().GetModels())
		}

		// 7. Unknown model still rejected cleanly.
		if _, err := callConfigure(&protocol.ConfigureAgent{Model: "does-not-exist"}); err == nil || !strings.Contains(err.Error(), "does not offer model") {
			t.Fatalf("ConfigureAgent(unknown model) err = %v, want 'does not offer model'", err)
		}

		// 8. Inbound thread/settings/updated with collaborationMode=plan updates Reported() and wakes WatchChat.
		// Drain any prior Logged notification first.
		for {
			select {
			case <-feed:
			default:
				goto drained
			}
		}
	drained:
		mock.sendNotification(t, "thread/settings/updated", map[string]any{
			"threadId": "th-ctrl",
			"threadSettings": map[string]any{
				"model":          "gpt-6.2-sol",
				"effort":         "xhigh",
				"approvalPolicy": "never",
				"sandboxPolicy":  map[string]any{"type": "dangerFullAccess"},
				"collaborationMode": map[string]any{
					"mode":     "plan",
					"settings": map[string]any{"model": "gpt-6.2-sol", "reasoning_effort": "xhigh"},
				},
			},
		})
		waitFor(t, "thread/settings/updated plan mode not reflected", func() bool {
			rep := s.Reported()
			return rep.GetModel() == "gpt-6.2-sol" && rep.GetEffort() == "xhigh" && rep.GetPermissionMode() == "plan"
		})
		select {
		case live := <-feed:
			if !live.GetLogged() {
				t.Fatalf("expected Logged=true on thread/settings/updated, got %+v", live)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for WatchChat wakeup on thread/settings/updated")
		}

		// Verify wire payloads and that global Codex config was never touched.
		mu.Lock()
		defer mu.Unlock()
		if wroteGlobalConfig {
			t.Fatal("Codex controls must never write global Codex config")
		}
		if len(updates) != 5 {
			t.Fatalf("got %d thread/settings/update calls, want 5: %#v", len(updates), updates)
		}
		// Update #2 (gpt-5.5 switch) should carry auto-clamped effort="medium".
		if updates[1]["model"] != "gpt-5.5" || updates[1]["effort"] != "medium" {
			t.Fatalf("update[1] = %#v, want model=gpt-5.5 effort=medium", updates[1])
		}
		// Update #3 (plan) should carry collaborationMode.mode="plan" and no sandboxPolicy override.
		cm3, _ := updates[2]["collaborationMode"].(map[string]any)
		if cm3["mode"] != "plan" || updates[2]["sandboxPolicy"] != nil {
			t.Fatalf("update[2] (plan) = %#v", updates[2])
		}
		// Update #4 (acceptEdits) should reset collaborationMode to "default" and include writableRoots.
		cm4, _ := updates[3]["collaborationMode"].(map[string]any)
		sb4, _ := updates[3]["sandboxPolicy"].(map[string]any)
		roots4, _ := sb4["writableRoots"].([]any)
		if cm4["mode"] != "default" || sb4["type"] != "workspaceWrite" || len(roots4) != 1 || roots4[0] != "/extra/dir" {
			t.Fatalf("update[3] (acceptEdits) = %#v", updates[3])
		}
	})

	t.Run("sandboxed Codex session restricts modes and keeps dangerFullAccess sandboxPolicy", func(t *testing.T) {
		var mu sync.Mutex
		var gotUpdates []map[string]any

		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "thread/settings/update":
				var p map[string]any
				_ = json.Unmarshal(params, &p)
				mu.Lock()
				gotUpdates = append(gotUpdates, p)
				mu.Unlock()
				reply(map[string]any{"id": id, "result": map[string]any{}})
			case "thread/backgroundTerminals/list":
				reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
			}
		})
		wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		s, err := session.Start(session.Spec{
			ID: "codex-sandboxed-modes", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		b := newCodexBridge(t.Context(), s.ID(), wsClient, nil, nil, nil)
		b.launchCfg = &codexServerLaunchConfig{sandbox: &sandbox.Spec{}}
		b.mu.Lock()
		b.tid = "th-sb"
		b.model = "gpt-6.2-sol"
		b.mu.Unlock()
		d.attachCodexBridge(s, b)
		defer b.Close()

		wantModes := []string{"default", "plan", "bypassPermissions"}
		if got := s.Info().GetControls().GetModes(); !slices.Equal(got, wantModes) {
			t.Fatalf("sandboxed Controls.Modes = %v, want %v", got, wantModes)
		}
		if err := b.configure(t.Context(), s, "readOnly", "", ""); err == nil {
			t.Fatal("sandboxed Codex accepted readOnly mode")
		}
		if err := b.configure(t.Context(), s, "acceptEdits", "", ""); err == nil {
			t.Fatal("sandboxed Codex accepted acceptEdits mode")
		}
		if err := b.configure(t.Context(), s, "default", "", ""); err != nil {
			t.Fatalf("sandboxed Codex default mode failed: %v", err)
		}
		if err := b.configure(t.Context(), s, "bypassPermissions", "", ""); err != nil {
			t.Fatalf("sandboxed Codex bypassPermissions mode failed: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(gotUpdates) != 2 {
			t.Fatalf("got %d updates, want 2: %#v", len(gotUpdates), gotUpdates)
		}
		for i, u := range gotUpdates {
			sb, _ := u["sandboxPolicy"].(map[string]any)
			if sb["type"] != "dangerFullAccess" {
				t.Fatalf("update[%d] sandboxPolicy = %#v, want dangerFullAccess", i, sb)
			}
		}
		if gotUpdates[0]["approvalPolicy"] != "on-request" || gotUpdates[1]["approvalPolicy"] != "never" {
			t.Fatalf("approvalPolicies = (%v, %v), want (on-request, never)", gotUpdates[0]["approvalPolicy"], gotUpdates[1]["approvalPolicy"])
		}
	})

	t.Run("legacy -32601 falls back to thread/resume and defers plan/busy overrides to turn/start", func(t *testing.T) {
		var mu sync.Mutex
		var resumeParams []appserver.ThreadResumeParams
		var turnStartParams []appserver.TurnStartParams

		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "thread/settings/update":
				reply(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32601, "message": "method not found"},
				})
			case "thread/resume":
				var p appserver.ThreadResumeParams
				_ = json.Unmarshal(params, &p)
				mu.Lock()
				resumeParams = append(resumeParams, p)
				mu.Unlock()
				reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": p.ThreadID}}})
			case "turn/start":
				var p appserver.TurnStartParams
				_ = json.Unmarshal(params, &p)
				mu.Lock()
				turnStartParams = append(turnStartParams, p)
				mu.Unlock()
				reply(map[string]any{"id": id, "result": map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress"}}})
			case "thread/backgroundTerminals/list":
				reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
			}
		})
		wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		s, err := session.Start(session.Spec{
			ID: "codex-legacy-fallback", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		b := newCodexBridge(t.Context(), s.ID(), wsClient, nil, nil, nil)
		b.mu.Lock()
		b.tid = "th-legacy"
		b.modelCatalog = []agent.ModelInfo{
			{ID: "gpt-6.2-sol", Name: "GPT-6.2-Sol", Efforts: []string{"low", "high"}},
		}
		b.mu.Unlock()
		d.attachCodexBridge(s, b)
		defer b.Close()

		// 1. Model + effort hits -32601 then succeeds via thread/resume.
		if err := b.configure(t.Context(), s, "", "gpt-6.2-sol", "high"); err != nil {
			t.Fatalf("legacy configure(model+effort): %v", err)
		}
		// 2. Plan mode cannot be applied via thread/resume, so it defers to next turn/start.
		if err := b.configure(t.Context(), s, "plan", "", ""); err != nil {
			t.Fatalf("legacy configure(plan): %v", err)
		}
		if err := b.deliverMessage(t.Context(), "make a plan"); err != nil {
			t.Fatalf("deliverMessage: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(resumeParams) != 1 || resumeParams[0].Model != "gpt-6.2-sol" || resumeParams[0].Config["model_reasoning_effort"] != "high" {
			t.Fatalf("resumeParams = %+v", resumeParams)
		}
		if len(turnStartParams) != 1 || turnStartParams[0].CollaborationMode == nil || turnStartParams[0].CollaborationMode.Mode != "plan" {
			t.Fatalf("turnStartParams = %+v, want collaborationMode=plan", turnStartParams)
		}
	})

	t.Run("readCodexBootSnapshot precedence: split > config/read > model/list default", func(t *testing.T) {
		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "account/rateLimits/read":
				reply(map[string]any{"id": id, "result": map[string]any{}})
			case "getAuthStatus":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"authMethod":         "chatgpt",
						"authToken":          nil,
						"requiresOpenaiAuth": true,
					},
				})
			case "account/read":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"account":            map[string]any{"type": "chatgpt", "planType": "pro"},
						"requiresOpenaiAuth": true,
					},
				})
			case "config/read":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"config": map[string]any{
							"model":                  "gpt-config",
							"model_reasoning_effort": "high",
							"approval_policy":        "on-request",
							"sandbox_mode":           "workspace-write",
							"service_tier":           "default",
						},
					},
				})
			case "model/list":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"data": []map[string]any{
							{
								"id":                     "gpt-default",
								"displayName":            "GPT Default",
								"isDefault":              true,
								"defaultReasoningEffort": "low",
								"supportedReasoningEfforts": []map[string]any{
									{"reasoningEffort": "low"},
									{"reasoningEffort": "high"},
								},
							},
						},
					},
				})
			}
		})
		wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer wsClient.Close()

		// Without CLI split overrides: config/read beats model/list default.
		snap1 := readCodexBootSnapshot(t.Context(), wsClient, nil, appserver.RemoteLaunchSplit{})
		if snap1.model != "gpt-config" || snap1.effort != "high" || snap1.permMode != "acceptEdits" {
			t.Fatalf("snap1 = (model=%q effort=%q mode=%q), want (gpt-config, high, acceptEdits)", snap1.model, snap1.effort, snap1.permMode)
		}

		// With CLI split overrides: split beats config/read.
		snap2 := readCodexBootSnapshot(t.Context(), wsClient, nil, appserver.RemoteLaunchSplit{
			Model:          "gpt-cli",
			Effort:         "ultra",
			ApprovalPolicy: "never",
			Sandbox:        "danger-full-access",
			ServiceTier:    "fast",
		})
		if snap2.model != "gpt-cli" || snap2.effort != "ultra" || snap2.permMode != "bypassPermissions" || !snap2.fastMode {
			t.Fatalf("snap2 = (model=%q effort=%q mode=%q fast=%v)", snap2.model, snap2.effort, snap2.permMode, snap2.fastMode)
		}
	})
}

func FuzzCodexSettingsNormalization(f *testing.F) {
	f.Add([]byte(`"never"`), []byte(`{"type":"dangerFullAccess"}`), "default", "gpt-6.2-sol", "ultra")
	f.Add([]byte(`"on-request"`), []byte(`{"type":"workspaceWrite"}`), "plan", "gpt-5.5", "high")
	f.Add([]byte(`{"granular":{"rules":true}}`), []byte(`"read-only"`), "", "", "")
	f.Add([]byte(`null`), []byte(`"workspace-write"`), "PLAN", "m", "low")
	f.Add([]byte(`{invalid`), []byte(`{invalid`), "default", "", "")

	f.Fuzz(func(t *testing.T, rawApproval, rawSandbox []byte, collabMode, model, effort string) {
		approval := parseCodexApproval(rawApproval)
		sb := normalizeCodexSandbox(rawSandbox)
		pm := codexPermissionMode(approval, sb, collabMode)
		switch pm {
		case "", "plan", "bypassPermissions", "acceptEdits", "readOnly", "default":
		default:
			t.Fatalf("unexpected codexPermissionMode %q", pm)
		}
		var collab *appserver.CollaborationMode
		if collabMode != "" {
			var effPtr *string
			if effort != "" {
				effPtr = new(effort)
			}
			collab = &appserver.CollaborationMode{
				Mode:     collabMode,
				Settings: appserver.CollaborationSettings{Model: model, ReasoningEffort: effPtr},
			}
		}
		u := &protocol.Usage{}
		applyThreadMetadata(u, model, effort, rawApproval, rawSandbox, collab)
		if u.GetPermissionMode() != pm {
			t.Fatalf("applyThreadMetadata PermissionMode=%q != codexPermissionMode=%q", u.GetPermissionMode(), pm)
		}
	})
}
