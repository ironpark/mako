package codexbridge

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCodexBridgeControlsSandboxedLegacyAndBootPrecedence(t *testing.T) {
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

		m := NewManager(ManagerConfig{
			Runtime: func() bridgehost.RuntimeConfig {
				return bridgehost.RuntimeConfig{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			},
		})
		b := NewBridge(t.Context(), s.ID(), wsClient, nil, nil, nil)
		b.launchCfg = &ServerLaunchConfig{Sandbox: &sandbox.Spec{}}
		b.mu.Lock()
		b.tid = "th-sb"
		b.model = "gpt-6.2-sol"
		b.mu.Unlock()
		m.Attach(s, b)
		defer b.Close()

		wantModes := []string{"default", "plan", "bypassPermissions"}
		if got := s.Info().GetControls().GetModes(); !slices.Equal(got, wantModes) {
			t.Fatalf("sandboxed Controls.Modes = %v, want %v", got, wantModes)
		}
		if err := b.Configure(t.Context(), s, "readOnly", "", ""); err == nil {
			t.Fatal("sandboxed Codex accepted readOnly mode")
		}
		if err := b.Configure(t.Context(), s, "acceptEdits", "", ""); err == nil {
			t.Fatal("sandboxed Codex accepted acceptEdits mode")
		}
		if err := b.Configure(t.Context(), s, "default", "", ""); err != nil {
			t.Fatalf("sandboxed Codex default mode failed: %v", err)
		}
		if err := b.Configure(t.Context(), s, "bypassPermissions", "", ""); err != nil {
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
		if gotUpdates[0]["approvalPolicy"] != "untrusted" || gotUpdates[1]["approvalPolicy"] != "never" {
			t.Fatalf("approvalPolicies = (%v, %v), want (untrusted, never)", gotUpdates[0]["approvalPolicy"], gotUpdates[1]["approvalPolicy"])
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

		m := NewManager(ManagerConfig{
			Runtime: func() bridgehost.RuntimeConfig {
				return bridgehost.RuntimeConfig{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			},
		})
		b := NewBridge(t.Context(), s.ID(), wsClient, nil, nil, nil)
		b.mu.Lock()
		b.tid = "th-legacy"
		b.modelCatalog = []agent.ModelInfo{
			{ID: "gpt-6.2-sol", Name: "GPT-6.2-Sol", Efforts: []string{"low", "high"}},
		}
		b.mu.Unlock()
		m.Attach(s, b)
		defer b.Close()

		// 1. Model + effort hits -32601 then succeeds via thread/resume.
		if err := b.Configure(t.Context(), s, "", "gpt-6.2-sol", "high"); err != nil {
			t.Fatalf("legacy Configure(model+effort): %v", err)
		}
		// 2. Plan mode cannot be applied via thread/resume, so it defers to next turn/start.
		if err := b.Configure(t.Context(), s, "plan", "", ""); err != nil {
			t.Fatalf("legacy Configure(plan): %v", err)
		}
		if err := b.DeliverMessage(t.Context(), "make a plan"); err != nil {
			t.Fatalf("DeliverMessage: %v", err)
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

	t.Run("ReadBootSnapshot precedence: split > config/read > model/list default", func(t *testing.T) {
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
		snap1 := ReadBootSnapshot(t.Context(), wsClient, nil, appserver.RemoteLaunchSplit{})
		if snap1.Model != "gpt-config" || snap1.Effort != "high" || snap1.PermMode != "acceptEdits" {
			t.Fatalf("snap1 = (model=%q effort=%q mode=%q), want (gpt-config, high, acceptEdits)", snap1.Model, snap1.Effort, snap1.PermMode)
		}

		// With CLI split overrides: split beats config/read.
		snap2 := ReadBootSnapshot(t.Context(), wsClient, nil, appserver.RemoteLaunchSplit{
			Model:          "gpt-cli",
			Effort:         "ultra",
			ApprovalPolicy: "never",
			Sandbox:        "danger-full-access",
			ServiceTier:    "fast",
		})
		if snap2.Model != "gpt-cli" || snap2.Effort != "ultra" || snap2.PermMode != "bypassPermissions" || !snap2.FastMode {
			t.Fatalf("snap2 = (model=%q effort=%q mode=%q fast=%v)", snap2.Model, snap2.Effort, snap2.PermMode, snap2.FastMode)
		}
	})
}

// A mode Mako puts a thread in reads back as that mode, and "Ask first"
// asks: Codex asks before it acts under "untrusted" alone, and under
// "on-request" never does once it has no sandbox to leave.
func TestCodexModesReadBackAndAskFirstAsks(t *testing.T) {
	for _, sandboxed := range []bool{false, true} {
		for _, mode := range codexAllowedModes(sandboxed) {
			approval, sandbox, policy, collab, ok := codexModeToSettings(mode, sandboxed, []string{"/extra"}, "gpt-6.2-sol", "high")
			if !ok || collab == nil {
				t.Fatalf("sandboxed=%v %s: no settings", sandboxed, mode)
			}
			if got := appserver.PermissionMode(approval, sandbox, collab.Mode); got != mode {
				t.Errorf("sandboxed=%v %s: reads back as %q", sandboxed, mode, got)
			}
			if policy != nil && appserver.SandboxModeOf(policy.Type) != sandbox {
				t.Errorf("sandboxed=%v %s: policy %q beside sandbox %q", sandboxed, mode, policy.Type, sandbox)
			}
			if mode != "default" {
				continue
			}
			if approval != "untrusted" {
				t.Errorf("sandboxed=%v: Ask first is %q, which does not ask", sandboxed, approval)
			}
			if !sandboxed && (policy == nil || policy.Type != "workspaceWrite" || !slices.Equal(policy.WritableRoots, []string{"/extra"})) {
				t.Errorf("Ask first writes outside the workspace: %+v", policy)
			}
		}
	}
	for _, sandbox := range []string{"danger-full-access", "dangerFullAccess", "externalSandbox"} {
		for _, approval := range []string{"on-request", "never", ""} {
			if got := appserver.PermissionMode(approval, sandbox, "default"); got != "bypassPermissions" {
				t.Errorf("%q in %s, which never asks, is called %q", approval, sandbox, got)
			}
		}
	}
}

// A thread an earlier Mako put in "Ask first" runs on with settings that do
// not ask, and is put in it again when the new daemon takes the session up;
// one whose settings still stand for its mode is left alone.
func TestReattachPutsAskFirstAgain(t *testing.T) {
	for _, tc := range []struct {
		name, saved string
		want        []string // the approval policies set
	}{
		{"old ask first", `{"mode":"default","approval":"on-request","sandbox":"danger-full-access"}`, []string{"untrusted"}},
		{"ask first", `{"mode":"default","approval":"untrusted","sandbox":"workspace-write"}`, nil},
		{"accept edits", `{"mode":"acceptEdits","approval":"never","sandbox":"workspace-write"}`, nil},
		{"undelivered", `{"mode":"acceptEdits","mode_dirty":true,"approval":"on-request","sandbox":"workspace-write"}`, []string{"on-request"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
				result := map[string]any{}
				switch method {
				case "thread/read", "thread/resume":
					result["thread"] = map[string]any{"id": "th-1", "status": map[string]any{"type": "idle"}}
				case "thread/settings/update":
					var p struct {
						ApprovalPolicy string
						SandboxPolicy  struct{ Type string }
					}
					_ = json.Unmarshal(params, &p)
					if p.SandboxPolicy.Type != "workspaceWrite" {
						t.Errorf("sandbox = %q, want workspaceWrite", p.SandboxPolicy.Type)
					}
					mu.Lock()
					got = append(got, p.ApprovalPolicy)
					mu.Unlock()
				}
				reply(map[string]any{"id": id, "result": result})
			})
			s, err := session.StartHeadless(session.Spec{ID: "codex-again", NodeID: "test-node", Agent: "codex", Project: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			meta := corewire.Metadata{Codex: &corewire.CodexMeta{Transport: "ws", Addr: mock.wsURL()}}
			b, err := newTestManager().Reattach(t.Context(), s, &protocol.SessionInfo{ConversationId: "th-1"}, meta, nil,
				&ServerLaunchConfig{SavedOverrides: json.RawMessage(tc.saved)})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("approval policies set = %q, want %q", got, tc.want)
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.modeDirty {
				t.Fatal("the mode is still to be put")
			}
		})
	}
}

func FuzzCodexSettingsNormalization(f *testing.F) {
	f.Add([]byte(`"never"`), []byte(`{"type":"dangerFullAccess"}`), "default", "gpt-6.2-sol", "ultra")
	f.Add([]byte(`"on-request"`), []byte(`{"type":"workspaceWrite"}`), "plan", "gpt-5.5", "high")
	f.Add([]byte(`{"granular":{"rules":true}}`), []byte(`"read-only"`), "", "", "")
	f.Add([]byte(`null`), []byte(`"workspace-write"`), "PLAN", "m", "low")
	f.Add([]byte(`{invalid`), []byte(`{invalid`), "default", "", "")

	f.Fuzz(func(t *testing.T, rawApproval, rawSandbox []byte, collabMode, model, effort string) {
		approval := ParseApproval(rawApproval)
		sb := NormalizeSandbox(rawSandbox)
		pm := appserver.PermissionMode(approval, sb, collabMode)
		switch pm {
		case "", "plan", "bypassPermissions", "acceptEdits", "readOnly", "default":
		default:
			t.Fatalf("unexpected PermissionMode %q", pm)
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
		ApplyThreadMetadata(u, model, effort, rawApproval, rawSandbox, collab)
		if u.GetPermissionMode() != pm {
			t.Fatalf("ApplyThreadMetadata PermissionMode=%q != appserver.PermissionMode=%q", u.GetPermissionMode(), pm)
		}
	})
}

// A thread longer than a connection takes for one message is reattached with
// the turn it is in, and that turn can be stopped.
func TestLongThreadReattachesAndAborts(t *testing.T) {
	var interrupted atomic.Value
	var mock *mockCodexWSServer
	mock = startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		result := map[string]any{}
		switch method {
		case "thread/read", "thread/resume":
			thread := map[string]any{"id": "th-long", "status": map[string]any{"type": "active"}}
			var p appserver.ThreadReadParams
			_ = json.Unmarshal(params, &p)
			if p.IncludeTurns {
				thread["turns"] = []map[string]any{{"id": "turn-now", "status": "inProgress", "items": strings.Repeat("a", 17<<20)}}
			}
			result["thread"] = thread
		case "thread/turns/list":
			result["data"] = []map[string]any{{"id": "turn-now", "status": "inProgress"}, {"id": "turn-old", "status": "completed"}}
		case "turn/interrupt":
			var p appserver.TurnInterruptParams
			_ = json.Unmarshal(params, &p)
			interrupted.Store(p.TurnID)
			go mock.sendNotification(t, "turn/completed", map[string]any{
				"threadId": "th-long", "turn": map[string]any{"id": p.TurnID, "status": "interrupted"},
			})
		}
		reply(map[string]any{"id": id, "result": result})
	})
	s, err := session.StartHeadless(session.Spec{ID: "codex-long", NodeID: "test-node", Agent: "codex", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := newTestManager()
	meta := corewire.Metadata{Codex: &corewire.CodexMeta{Transport: "ws", Addr: mock.wsURL()}}
	b, err := m.Reattach(t.Context(), s, &protocol.SessionInfo{ConversationId: "th-long"}, meta, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.mu.Lock()
	got := b.activeTurnID
	b.activeTurnID = "" // as when its turn/started was missed
	b.mu.Unlock()
	if got != "turn-now" {
		t.Fatalf("active turn after reattach = %q", got)
	}
	res := m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 5 * time.Second})
	if !res.Aborted || res.ForcedRestart || interrupted.Load() != "turn-now" {
		t.Fatalf("abort = %+v, interrupted %v", res, interrupted.Load())
	}
}
