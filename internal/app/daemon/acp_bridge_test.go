package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/schema/optional"

	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// =============================================================================
// Fake ACP v2 & v1 stdio agents (re-exec'd via TestMain when MAKO_TEST_ACP_SERVER is set)
// =============================================================================

func runFakeACPTestServer(mode string) {
	ctx := context.Background()
	transport := acpgo.NewStdioTransport(os.Stdin, os.Stdout)
	switch mode {
	case "v2":
		conn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			return &fakeACPV2Agent{conn: c, sessions: map[acp2.SessionID]bool{}}
		}, transport)
		_ = conn.Start(ctx)
	case "v1":
		conn := acp1.NewAgentSideConnection(func(c *acp1.AgentSideConnection) acp1.Agent {
			return &fakeACPV1Agent{conn: c, sessions: map[acp1.SessionID]bool{}}
		}, transport)
		_ = conn.Start(ctx)
	}
}

type fakeACPV2Agent struct {
	conn     *acp2.AgentSideConnection
	mu       sync.Mutex
	sessions map[acp2.SessionID]bool
	mcpNames []string
	curModel string
	curMode  string
	nextID   int
}

func (a *fakeACPV2Agent) configOptions() []acp2.SessionConfigOption {
	a.mu.Lock()
	model := a.curModel
	if model == "" {
		model = "model-alpha"
	}
	mode := a.curMode
	if mode == "" {
		mode = "ask"
	}
	a.mu.Unlock()

	modelOpts, _ := acp2.NewSessionConfigSelectOptions([]acp2.SessionConfigSelectOption{
		{Value: "model-alpha", Name: "Model Alpha"},
		{Value: "model-beta", Name: "Model Beta"},
	})
	modeOpts, _ := acp2.NewSessionConfigSelectOptions([]acp2.SessionConfigSelectOption{
		{Value: "ask", Name: "Ask"},
		{Value: "code", Name: "Code"},
	})
	effortOpts, _ := acp2.NewSessionConfigSelectOptions([]acp2.SessionConfigSelectOption{
		{Value: "low", Name: "Low"},
		{Value: "high", Name: "High"},
	})
	catModel := acp2.SessionConfigOptionCategoryModel
	catMode := acp2.SessionConfigOptionCategoryMode
	catThought := acp2.SessionConfigOptionCategoryThoughtLevel
	return []acp2.SessionConfigOption{
		acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
			ConfigID:     "model",
			Name:         "Model",
			Category:     &catModel,
			CurrentValue: acp2.SessionConfigValueID(model),
			Options:      modelOpts,
		}),
		acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
			ConfigID:     "mode",
			Name:         "Mode",
			Category:     &catMode,
			CurrentValue: acp2.SessionConfigValueID(mode),
			Options:      modeOpts,
		}),
		acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
			ConfigID:     "effort",
			Name:         "Effort",
			Category:     &catThought,
			CurrentValue: acp2.SessionConfigValueID("high"),
			Options:      effortOpts,
		}),
	}
}

func (a *fakeACPV2Agent) Initialize(_ context.Context, _ *acp2.InitializeRequest) (*acp2.InitializeResponse, error) {
	if logPath := os.Getenv("MAKO_TEST_ACP_PROBE_LOG"); logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.WriteString("v2-init\n")
			_ = f.Close()
		}
	}
	var promptCaps *acp2.PromptCapabilities
	if raw := os.Getenv("MAKO_TEST_ACP_PROMPT_CAPS"); raw != "" {
		promptCaps = &acp2.PromptCapabilities{}
		for capName := range strings.SplitSeq(raw, ",") {
			switch strings.TrimSpace(capName) {
			case "image":
				promptCaps.Image = &acp2.PromptImageCapabilities{}
			case "embedded":
				promptCaps.EmbeddedContext = &acp2.PromptEmbeddedContextCapabilities{}
			}
		}
	}
	return &acp2.InitializeResponse{
		ProtocolVersion: acp2.ProtocolVersion,
		Info:            acp2.Implementation{Name: "fake-acp-v2", Version: "1.0.0"},
		Capabilities: &acp2.AgentCapabilities{
			Session: &acp2.SessionCapabilities{
				Fork:   &acp2.SessionForkCapabilities{},
				Prompt: promptCaps,
				MCP: &acp2.MCPCapabilities{
					Stdio: &acp2.MCPStdioCapabilities{},
					HTTP:  &acp2.MCPHTTPCapabilities{},
				},
			},
		},
	}, nil
}

func (a *fakeACPV2Agent) NewSession(_ context.Context, params *acp2.NewSessionRequest) (*acp2.NewSessionResponse, error) {
	a.mu.Lock()
	a.nextID++
	id := acp2.SessionID(fmt.Sprintf("v2-sess-%d", a.nextID))
	a.sessions[id] = true
	a.mcpNames = nil
	for _, s := range params.MCPServers {
		switch v := s.Variant().(type) {
		case acp2.MCPServerStdio:
			a.mcpNames = append(a.mcpNames, v.Name)
		case acp2.MCPServerHTTP:
			a.mcpNames = append(a.mcpNames, v.Name)
		}
	}
	a.mu.Unlock()
	return &acp2.NewSessionResponse{
		SessionID:     id,
		ConfigOptions: a.configOptions(),
		AvailableCommands: []acp2.AvailableCommand{
			acp2.NewAvailableCommand(acp2.AvailableCommandCommand{
				Name:        "review",
				Description: "Review code changes",
			}),
		},
	}, nil
}

func (a *fakeACPV2Agent) ListSessions(_ context.Context, _ *acp2.ListSessionsRequest) (*acp2.ListSessionsResponse, error) {
	return &acp2.ListSessionsResponse{}, nil
}

func (a *fakeACPV2Agent) ResumeSession(_ context.Context, params *acp2.ResumeSessionRequest) (*acp2.ResumeSessionResponse, error) {
	a.mu.Lock()
	a.sessions[params.SessionID] = true
	a.mu.Unlock()
	return &acp2.ResumeSessionResponse{
		ConfigOptions: a.configOptions(),
	}, nil
}

func (a *fakeACPV2Agent) CloseSession(_ context.Context, _ *acp2.CloseSessionRequest) (*acp2.CloseSessionResponse, error) {
	return &acp2.CloseSessionResponse{}, nil
}

func (a *fakeACPV2Agent) ForkSession(_ context.Context, params *acp2.ForkSessionRequest) (*acp2.ForkSessionResponse, error) {
	a.mu.Lock()
	a.nextID++
	id := acp2.SessionID(fmt.Sprintf("v2-fork-%d-of-%s", a.nextID, params.SessionID))
	a.sessions[id] = true
	a.mu.Unlock()
	return &acp2.ForkSessionResponse{
		SessionID:     id,
		ConfigOptions: a.configOptions(),
	}, nil
}

func (a *fakeACPV2Agent) SetSessionConfigOption(_ context.Context, params *acp2.SetSessionConfigOptionRequest) (*acp2.SetSessionConfigOptionResponse, error) {
	if req, ok := params.Variant().(acp2.SetSessionConfigOptionRequestID); ok {
		a.mu.Lock()
		switch string(req.ConfigID) {
		case "model":
			if req.Value == "model-alpha" || req.Value == "model-beta" {
				a.curModel = string(req.Value)
			}
		case "mode":
			a.curMode = string(req.Value)
		}
		a.mu.Unlock()
	}
	return &acp2.SetSessionConfigOptionResponse{ConfigOptions: a.configOptions()}, nil
}

func (a *fakeACPV2Agent) CancelSession(ctx context.Context, params *acp2.CancelSessionNotification) error {
	_ = a.conn.SessionUpdate(ctx, &acp2.UpdateSessionNotification{
		SessionID: params.SessionID,
		Update: acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{
			Value: acp2.NewStateUpdate(acp2.StateUpdateIdle{
				Value: acp2.NewIdleStateUpdate(acp2.IdleStateUpdateCancelled{}),
			}),
		}),
	})
	return nil
}

func (a *fakeACPV2Agent) Prompt(ctx context.Context, params *acp2.PromptRequest) (*acp2.PromptResponse, error) {
	promptText := acp2.JoinTexts(params.Prompt)
	msgID := acp2.MessageID(fmt.Sprintf("msg-%d", time.Now().UnixNano()))
	go a.runPrompt(params.SessionID, msgID, promptText, params.Prompt)
	return &acp2.PromptResponse{MessageID: msgID}, nil
}

func (a *fakeACPV2Agent) runPrompt(sid acp2.SessionID, msgID acp2.MessageID, promptText string, blocks []acp2.ContentBlock) {
	ctx := context.Background()
	send := func(u acp2.SessionUpdate) {
		_ = a.conn.SessionUpdate(ctx, &acp2.UpdateSessionNotification{SessionID: sid, Update: u})
	}
	send(acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{
		Value: acp2.NewStateUpdate(acp2.StateUpdateRunning{}),
	}))

	switch {
	case strings.HasPrefix(promptText, "PERM_PATCH:"):
		// First announce full tool call details, then send a patch-only
		// RequestPermission carrying only ToolCallID (per ACP v1/v2 spec).
		cmd := strings.TrimPrefix(promptText, "PERM_PATCH:")
		tcKind := acp2.ToolKindExecute
		stPending := acp2.ToolCallStatusPending
		rawIn, _ := json.Marshal(map[string]any{"command": cmd})
		send(acp2.NewSessionUpdate(acp2.SessionUpdateToolCallUpdate{
			ToolCallID: "perm-patch-1",
			Name:       optional.Of("bash"),
			Title:      optional.Of("Run shell command"),
			Kind:       optional.Of(tcKind),
			Status:     optional.Of(stPending),
			RawInput:   rawIn,
		}))
		resp, err := a.conn.RequestPermission(ctx, &acp2.RequestPermissionRequest{
			SessionID: sid,
			Subject: acp2.NewRequestPermissionSubject(acp2.RequestPermissionSubjectToolCall{
				ToolCall: acp2.ToolCallUpdate{
					ToolCallID: "perm-patch-1",
				},
			}),
			Options: []acp2.PermissionOption{
				{OptionID: "allow-once", Name: "Allow once", Kind: acp2.PermissionOptionKindAllowOnce},
				{OptionID: "reject-once", Name: "Reject", Kind: acp2.PermissionOptionKindRejectOnce},
			},
		})
		result := "err"
		if err == nil && resp != nil {
			if sel, ok := resp.Outcome.Variant().(acp2.RequestPermissionOutcomeSelected); ok {
				result = "selected:" + string(sel.OptionID)
			} else {
				result = "cancelled"
			}
		}
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock(result),
		}))

	case strings.HasPrefix(promptText, "PERM:"):
		// Format: PERM:<kind>:<title>:<jsonInput>
		parts := strings.SplitN(strings.TrimPrefix(promptText, "PERM:"), ":", 3)
		kindStr, title, raw := parts[0], parts[1], parts[2]
		var subj acp2.RequestPermissionSubject
		if kindStr == "command" {
			subj = acp2.NewRequestPermissionSubject(acp2.RequestPermissionSubjectCommand{
				Command: title,
				Cwd:     acp2.AbsolutePath(os.Getenv("AGENT_MAKO_PROJECT")),
			})
		} else {
			tcKind := acp2.ToolKind(kindStr)
			subj = acp2.NewRequestPermissionSubject(acp2.RequestPermissionSubjectToolCall{
				ToolCall: acp2.ToolCallUpdate{
					ToolCallID: "perm-tc-1",
					Title:      optional.Of(title),
					Kind:       optional.Of(tcKind),
					RawInput:   []byte(raw),
				},
			})
		}
		resp, err := a.conn.RequestPermission(ctx, &acp2.RequestPermissionRequest{
			SessionID: sid,
			Title:     title,
			Subject:   subj,
			Options: []acp2.PermissionOption{
				{OptionID: "allow-once", Name: "Allow once", Kind: acp2.PermissionOptionKindAllowOnce},
				{OptionID: "allow-always", Name: "Always allow", Kind: acp2.PermissionOptionKindAllowAlways},
				{OptionID: "reject-once", Name: "Reject", Kind: acp2.PermissionOptionKindRejectOnce},
			},
		})
		result := "err"
		if err == nil && resp != nil {
			if sel, ok := resp.Outcome.Variant().(acp2.RequestPermissionOutcomeSelected); ok {
				result = "selected:" + string(sel.OptionID)
			} else {
				result = "cancelled"
			}
		}
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock(result),
		}))

	case strings.HasPrefix(promptText, "SANDBOX_PROBE:"):
		// Probe filesystem access inside the sandbox and return structured report.
		targets := strings.Split(strings.TrimPrefix(promptText, "SANDBOX_PROBE:"), "|")
		var report []string
		for _, spec := range targets {
			op, path, _ := strings.Cut(spec, "=")
			switch op {
			case "read":
				_, err := os.ReadFile(path)
				report = append(report, fmt.Sprintf("read:%s=%v", filepath.Base(path), err == nil))
			case "write":
				err := os.WriteFile(path, []byte("ok"), 0o600)
				report = append(report, fmt.Sprintf("write:%s=%v", filepath.Base(path), err == nil))
			case "xdg":
				cfgDir := os.Getenv("XDG_CONFIG_HOME")
				err := os.WriteFile(filepath.Join(cfgDir, "probe.txt"), []byte("ok"), 0o600)
				report = append(report, fmt.Sprintf("xdg=%v", err == nil))
			}
		}
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock(strings.Join(report, ";")),
		}))

	case strings.HasPrefix(promptText, "BLOCK_REPORT"):
		var parts []string
		for _, blk := range blocks {
			switch v := blk.Variant().(type) {
			case acp2.ContentBlockText:
				parts = append(parts, "text")
			case acp2.ContentBlockImage:
				parts = append(parts, fmt.Sprintf("image:%s:%d:%s", v.MIMEType, len(v.Data), v.GetURI()))
				if strings.Contains(promptText, "ECHO_IMAGE") {
					send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
						MessageID: msgID,
						Content: acp2.NewContentBlock(acp2.ContentBlockImage{
							Data:     v.Data,
							MIMEType: v.MIMEType,
						}),
					}))
				}
			case acp2.ContentBlockResource:
				var tr acp2.TextResourceContents
				if json.Unmarshal(v.Resource.RawJSON(), &tr) == nil {
					parts = append(parts, fmt.Sprintf("resource:%s:%s", tr.URI, strings.TrimSpace(tr.Text)))
				}
			case acp2.ContentBlockResourceLink:
				parts = append(parts, fmt.Sprintf("link:%s:%s", v.Name, v.URI))
			}
		}
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock("blocks=" + strings.Join(parts, "|")),
		}))

	case promptText == "MCP_LIST":
		a.mu.Lock()
		names := strings.Join(a.mcpNames, ",")
		a.mu.Unlock()
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock("mcp:" + names),
		}))

	default:
		// Rich turn: thought, text chunks, tool call with diff, plan, subagent, usage, prompt suggestion.
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentThoughtChunk{
			MessageID: "thought-1",
			Content:   acp2.TextBlock("Thinking about " + promptText),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock("Hello "),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateAgentMessageChunk{
			MessageID: msgID,
			Content:   acp2.TextBlock("from ACP v2: " + promptText),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateToolCallUpdate{
			ToolCallID: "tc-1",
			Name:       optional.Of("edit_file"),
			Title:      optional.Of("Edit main.go"),
			Kind:       optional.Of(acp2.ToolKindEdit),
			Status:     optional.Of(acp2.ToolCallStatusInProgress),
			RawInput:   []byte(`{"file_path":"main.go"}`),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateToolCallUpdate{
			ToolCallID: "tc-1",
			Status:     optional.Of(acp2.ToolCallStatusCompleted),
			Content: optional.Of([]acp2.ToolCallContent{
				acp2.NewToolCallContent(acp2.ToolCallContentDiff{
					Patch: &acp2.DiffPatch{
						Format: acp2.DiffPatchFormatGitPatch,
						Text:   "--- a/main.go\n+++ b/main.go\n-old\n+new",
					},
				}),
			}),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdatePlanUpdate{
			Plan: acp2.NewPlanUpdateContent(acp2.PlanUpdateContentItems{
				PlanID: "plan-1",
				Entries: []acp2.PlanEntry{
					{Content: "Inspect code", Status: acp2.PlanEntryStatusCompleted, Priority: acp2.PlanEntryPriorityHigh},
					{Content: "Write tests", Status: acp2.PlanEntryStatusInProgress, Priority: acp2.PlanEntryPriorityMedium},
				},
			}),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateSubagentUpdate{
			SessionID:   "sub-1",
			Title:       optional.Of("Researcher"),
			Description: optional.Of("Scanning files"),
			State:       optional.Of(acp2.NewStateUpdate(acp2.StateUpdateRunning{})),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateSubagentUpdate{
			SessionID: "sub-1",
			State:     optional.Of(acp2.NewStateUpdate(acp2.StateUpdateIdle{Value: acp2.NewIdleStateUpdate(acp2.IdleStateUpdateEndTurn{})})),
		}))
		send(acp2.NewSessionUpdate(acp2.SessionUpdateUsageUpdate{
			Used: optional.Of[uint64](1500),
			Size: optional.Of[uint64](128000),
			Cost: optional.Of(acp2.Cost{Amount: 0.012, Currency: "USD"}),
		}))
		// Two model calls, which add up to the turn's tokens.
		for _, n := range []struct{ in, cached, out uint64 }{{100, 30, 25}, {90, 40, 20}} {
			send(acp2.NewSessionUpdate(acp2.SessionUpdateTokenUsage{Usage: acp2.Usage{
				TotalTokens: n.in + n.out, InputTokens: &n.in, CachedReadTokens: &n.cached, OutputTokens: &n.out,
			}}))
		}
		send(acp2.NewSessionUpdate(acp2.SessionUpdatePromptSuggestionsUpdate{
			Suggestions: []acp2.PromptSuggestion{{Prompt: []acp2.ContentBlock{acp2.TextBlock("Run the test suite")}}},
		}))
	}

	send(acp2.NewSessionUpdate(acp2.SessionUpdateStateUpdate{
		Value: acp2.NewStateUpdate(acp2.StateUpdateIdle{
			Value: acp2.NewIdleStateUpdate(acp2.IdleStateUpdateEndTurn{}),
		}),
	}))
}

// Fake ACP v1-only agent (also exercises fs/* and terminal/* client callbacks).

type fakeACPV1Agent struct {
	conn       *acp1.AgentSideConnection
	mu         sync.Mutex
	sessions   map[acp1.SessionID]bool
	curMode    string
	nextID     int
	tokenUsage bool // the client takes token_usage updates
}

func (a *fakeACPV1Agent) Initialize(_ context.Context, params *acp1.InitializeRequest) (*acp1.InitializeResponse, error) {
	if caps := params.ClientCapabilities; caps != nil && caps.Session != nil && caps.Session.TokenUsage != nil {
		a.mu.Lock()
		a.tokenUsage = true
		a.mu.Unlock()
	}
	if logPath := os.Getenv("MAKO_TEST_ACP_PROBE_LOG"); logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.WriteString("v1-init\n")
			_ = f.Close()
		}
	}
	var promptCaps *acp1.PromptCapabilities
	if raw := os.Getenv("MAKO_TEST_ACP_PROMPT_CAPS"); raw != "" {
		promptCaps = &acp1.PromptCapabilities{}
		t := true
		for capName := range strings.SplitSeq(raw, ",") {
			switch strings.TrimSpace(capName) {
			case "image":
				promptCaps.Image = &t
			case "embedded":
				promptCaps.EmbeddedContext = &t
			}
		}
	}
	return &acp1.InitializeResponse{
		ProtocolVersion: acp1.ProtocolVersion,
		AgentInfo:       &acp1.Implementation{Name: "fake-acp-v1", Version: "1.0.0"},
		AgentCapabilities: &acp1.AgentCapabilities{
			PromptCapabilities: promptCaps,
			SessionCapabilities: &acp1.SessionCapabilities{
				Resume: &acp1.SessionResumeCapabilities{},
				Fork:   &acp1.SessionForkCapabilities{},
			},
		},
	}, nil
}

func (a *fakeACPV1Agent) NewSession(_ context.Context, _ *acp1.NewSessionRequest) (*acp1.NewSessionResponse, error) {
	a.mu.Lock()
	a.nextID++
	id := acp1.SessionID(fmt.Sprintf("v1-sess-%d", a.nextID))
	a.sessions[id] = true
	a.curMode = "default"
	a.mu.Unlock()
	modelOpts, _ := acp1.NewSessionConfigSelectOptions([]acp1.SessionConfigSelectOption{
		{Value: "v1-fast", Name: "V1 Fast"},
		{Value: "v1-deep", Name: "V1 Deep"},
	})
	catModel := acp1.SessionConfigOptionCategoryModel
	return &acp1.NewSessionResponse{
		SessionID: id,
		Modes: &acp1.SessionModeState{
			CurrentModeID: "default",
			AvailableModes: []acp1.SessionMode{
				{ID: "default", Name: "Default"},
				{ID: "plan", Name: "Plan"},
			},
		},
		ConfigOptions: []acp1.SessionConfigOption{
			acp1.NewSessionConfigOption(acp1.SessionConfigOptionSelect{
				ID:           "model",
				Name:         "Model",
				Category:     &catModel,
				CurrentValue: "v1-fast",
				Options:      modelOpts,
			}),
		},
	}, nil
}

func (a *fakeACPV1Agent) ResumeSession(_ context.Context, params *acp1.ResumeSessionRequest) (*acp1.ResumeSessionResponse, error) {
	if os.Getenv("MAKO_TEST_ACP_REJECT_RESUME") == "1" {
		return nil, fmt.Errorf("test agent rejected the saved ACP session")
	}
	a.mu.Lock()
	a.sessions[params.SessionID] = true
	cur := a.curMode
	if cur == "" {
		cur = "default"
	}
	a.mu.Unlock()
	return &acp1.ResumeSessionResponse{
		Modes: &acp1.SessionModeState{
			CurrentModeID: acp1.SessionModeID(cur),
			AvailableModes: []acp1.SessionMode{
				{ID: "default", Name: "Default"},
				{ID: "plan", Name: "Plan"},
			},
		},
	}, nil
}

func (a *fakeACPV1Agent) SetSessionMode(_ context.Context, params *acp1.SetSessionModeRequest) (*acp1.SetSessionModeResponse, error) {
	a.mu.Lock()
	a.curMode = string(params.ModeID)
	a.mu.Unlock()
	return &acp1.SetSessionModeResponse{}, nil
}

func (a *fakeACPV1Agent) CancelSession(_ context.Context, _ *acp1.CancelNotification) error {
	return nil
}

func (a *fakeACPV1Agent) Prompt(ctx context.Context, params *acp1.PromptRequest) (*acp1.PromptResponse, error) {
	text := acp1.JoinTexts(params.Prompt)
	sendText := func(s string) {
		_ = a.conn.SessionUpdate(ctx, &acp1.SessionNotification{
			SessionID: params.SessionID,
			Update: acp1.NewSessionUpdate(acp1.SessionUpdateAgentMessageChunk{
				Content: acp1.TextBlock(s),
			}),
		})
	}

	switch {
	case strings.HasPrefix(text, "BLOCK_REPORT"):
		var parts []string
		for _, blk := range params.Prompt {
			switch v := blk.Variant().(type) {
			case acp1.ContentBlockText:
				parts = append(parts, "text")
			case acp1.ContentBlockImage:
				parts = append(parts, fmt.Sprintf("image:%s:%d:%s", v.MIMEType, len(v.Data), v.GetURI()))
			case acp1.ContentBlockResource:
				var tr acp1.TextResourceContents
				if json.Unmarshal(v.Resource.RawJSON(), &tr) == nil {
					parts = append(parts, fmt.Sprintf("resource:%s:%s", tr.URI, strings.TrimSpace(tr.Text)))
				}
			case acp1.ContentBlockResourceLink:
				parts = append(parts, fmt.Sprintf("link:%s:%s", v.Name, v.URI))
			}
		}
		sendText("blocks=" + strings.Join(parts, "|"))

	case text == "CLIENT_CAPS":
		caps := a.conn.ClientCapabilities()
		hasFS := caps != nil && caps.GetFS() != nil && caps.GetFS().GetReadTextFile()
		hasTerm := caps != nil && caps.GetTerminal()
		sendText(fmt.Sprintf("fs=%v;term=%v", hasFS, hasTerm))

	case strings.HasPrefix(text, "FS_WRITE:"):
		// FS_WRITE:<path>:<content>
		rest := strings.TrimPrefix(text, "FS_WRITE:")
		idx := strings.LastIndex(rest, ":")
		p, body := rest[:idx], rest[idx+1:]
		_, err := a.conn.WriteTextFile(ctx, &acp1.WriteTextFileRequest{
			SessionID: params.SessionID,
			Path:      p,
			Content:   body,
		})
		if err != nil {
			sendText("err:" + err.Error())
		} else {
			sendText("ok")
		}

	case strings.HasPrefix(text, "FS_READ:"):
		p := strings.TrimPrefix(text, "FS_READ:")
		resp, err := a.conn.ReadTextFile(ctx, &acp1.ReadTextFileRequest{
			SessionID: params.SessionID,
			Path:      p,
		})
		if err != nil {
			sendText("err:" + err.Error())
		} else {
			sendText("content:" + resp.Content)
		}

	case strings.HasPrefix(text, "TERM_ENV:"):
		// TERM_ENV:<cwd>|<envName>|<envVal>|<cmd>|<arg1>...
		parts := strings.Split(strings.TrimPrefix(text, "TERM_ENV:"), "|")
		cwd, envName, envVal, cmd := parts[0], parts[1], parts[2], parts[3]
		args := parts[4:]
		var cwdPtr *string
		if cwd != "" {
			cwdPtr = &cwd
		}
		cr, err := a.conn.CreateTerminal(ctx, &acp1.CreateTerminalRequest{
			SessionID: params.SessionID,
			Command:   cmd,
			Args:      args,
			Cwd:       cwdPtr,
			Env:       []acp1.EnvVariable{{Name: envName, Value: envVal}},
		})
		if err != nil {
			sendText("err:" + err.Error())
		} else {
			_, _ = a.conn.WaitForTerminalExit(ctx, &acp1.WaitForTerminalExitRequest{
				SessionID:  params.SessionID,
				TerminalID: cr.TerminalID,
			})
			out, err := a.conn.TerminalOutput(ctx, &acp1.TerminalOutputRequest{
				SessionID:  params.SessionID,
				TerminalID: cr.TerminalID,
			})
			_, _ = a.conn.ReleaseTerminal(ctx, &acp1.ReleaseTerminalRequest{
				SessionID:  params.SessionID,
				TerminalID: cr.TerminalID,
			})
			if err != nil {
				sendText("err:" + err.Error())
			} else {
				sendText("envout=" + strings.TrimSpace(out.Output))
			}
		}

	case strings.HasPrefix(text, "TERM_RUN:"):
		// TERM_RUN:<cwd>|<cmd>|<arg1>|<arg2>...
		parts := strings.Split(strings.TrimPrefix(text, "TERM_RUN:"), "|")
		cwd, cmd := parts[0], parts[1]
		args := parts[2:]
		var cwdPtr *string
		if cwd != "" {
			cwdPtr = &cwd
		}
		cr, err := a.conn.CreateTerminal(ctx, &acp1.CreateTerminalRequest{
			SessionID: params.SessionID,
			Command:   cmd,
			Args:      args,
			Cwd:       cwdPtr,
		})
		if err != nil {
			sendText("err:" + err.Error())
		} else {
			_, _ = a.conn.WaitForTerminalExit(ctx, &acp1.WaitForTerminalExitRequest{
				SessionID:  params.SessionID,
				TerminalID: cr.TerminalID,
			})
			out, err := a.conn.TerminalOutput(ctx, &acp1.TerminalOutputRequest{
				SessionID:  params.SessionID,
				TerminalID: cr.TerminalID,
			})
			_, _ = a.conn.ReleaseTerminal(ctx, &acp1.ReleaseTerminalRequest{
				SessionID:  params.SessionID,
				TerminalID: cr.TerminalID,
			})
			if err != nil {
				sendText("err:" + err.Error())
			} else {
				exit := int64(-1)
				if out.ExitStatus != nil && out.ExitStatus.ExitCode != nil {
					exit = int64(*out.ExitStatus.ExitCode)
				}
				sendText(fmt.Sprintf("exit=%d;out=%s", exit, strings.TrimSpace(out.Output)))
			}
		}

	default:
		oldText := "before"
		kindEdit := acp1.ToolKindEdit
		stDone := acp1.ToolCallStatusCompleted
		_ = a.conn.SessionUpdate(ctx, &acp1.SessionNotification{
			SessionID: params.SessionID,
			Update: acp1.NewSessionUpdate(acp1.SessionUpdateToolCall{
				ToolCallID: "v1-tc-1",
				Title:      "Edit app.go",
				Kind:       &kindEdit,
				Status:     &stDone,
				Content: []acp1.ToolCallContent{
					acp1.NewToolCallContent(acp1.ToolCallContentDiff{
						Path:    "app.go",
						OldText: &oldText,
						NewText: "after",
					}),
				},
			}),
		})
		a.mu.Lock()
		tokenUsage := a.tokenUsage
		a.mu.Unlock()
		if tokenUsage { // an agent may send it only to a client that says so
			in, out := uint64(50), uint64(20)
			_ = a.conn.SessionUpdate(ctx, &acp1.SessionNotification{
				SessionID: params.SessionID,
				Update: acp1.NewSessionUpdate(acp1.SessionUpdateTokenUsage{
					Usage: acp1.Usage{TotalTokens: in + out, InputTokens: &in, OutputTokens: &out},
				}),
			})
		}
		sendText("Hello from ACP v1: " + text)
	}

	return &acp1.PromptResponse{
		StopReason: acp1.StopReasonEndTurn,
	}, nil
}

// =============================================================================
// Test Daemon Helper
// =============================================================================

func newACPTestDaemon(t *testing.T, agentsCfg map[string]agentspec.Agent) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	project := t.TempDir()
	cfg := &config.Config{
		NodeID: "acp-test-node",
		Agents: agentsCfg,
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = dir
	d.ctx = t.Context()
	d.mcp = nil
	d.hookBinary = os.Args[0]
	if err := d.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	runDir, err := os.MkdirTemp("", "mako-acp-run-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	if err := d.listenAgentMCP(t.Context(), runDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.sessions.closeAll()
		d.closeAllACPBridges()
		d.acpMgr().CloseCatalog()
	})
	return d, project
}

// restartACPTestDaemon returns the daemon that takes d's folder over, as makod
// started again: d's sessions are loaded and nothing is reattached yet. Its
// catalog writes end before the test's folders are removed.
func restartACPTestDaemon(t *testing.T, d *Daemon) *Daemon {
	t.Helper()
	next := New(d.config(), d.log)
	next.ctx, next.dir, next.coreBinary = t.Context(), d.dir, d.coreBinary
	if err := next.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.acpMgr().CloseCatalog)
	return next
}

func countAssistantMessages(t *testing.T, d *Daemon, sessionID string) int {
	t.Helper()
	s, ok := d.sessions.get(sessionID)
	if !ok {
		return 0
	}
	chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
	if err != nil {
		return 0
	}
	n := 0
	for _, m := range chat.GetMessages() {
		if m.GetRole() == "assistant" {
			n++
		}
	}
	return n
}

// sendAndWaitTurn dispatches prompt, waits until the session reaches AgentDone
// with a newly recorded assistant message containing wantSubstr, and returns
// the post-completion chat snapshot so tool results, plans, subagents, and
// usage written before turn end are all present.
func sendAndWaitTurn(t *testing.T, d *Daemon, s *session.Session, prompt, wantSubstr string) *protocol.Chat {
	t.Helper()
	before := countAssistantMessages(t, d, s.ID())
	if err := d.sendToSession(t.Context(), s, prompt, []byte{'\r'}); err != nil {
		t.Fatalf("sendToSession(%q): %v", prompt, err)
	}
	var got *protocol.Chat
	waitForWithin(t, 10*time.Second, fmt.Sprintf("completed turn reply containing %q", wantSubstr), func() bool {
		if s.Info().GetStatus() != protocol.AgentDone {
			return false
		}
		chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
		if err != nil {
			return false
		}
		count := 0
		var latest string
		for _, m := range chat.GetMessages() {
			if m.GetRole() == "assistant" {
				count++
				latest = m.GetText()
			}
		}
		if count > before && strings.Contains(latest, wantSubstr) {
			got = chat
			return true
		}
		return false
	})
	return got
}

func waitForChatReply(t *testing.T, d *Daemon, sessionID, substr string) *protocol.Chat {
	t.Helper()
	var got *protocol.Chat
	waitForWithin(t, 10*time.Second, fmt.Sprintf("assistant reply containing %q", substr), func() bool {
		s, ok := d.sessions.get(sessionID)
		if !ok {
			return false
		}
		chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
		if err != nil {
			return false
		}
		for _, m := range chat.GetMessages() {
			if m.GetRole() == "assistant" && strings.Contains(m.GetText(), substr) {
				got = chat
				return true
			}
		}
		return false
	})
	return got
}

// =============================================================================
// Tests
// =============================================================================

func TestACPV2FullLifecycle(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
		},
	})

	// Verify agentInfo advertises ACP capabilities and spawnability.
	var foundInfo *protocol.AgentInfo
	for _, ai := range d.agentInfo() {
		if ai.GetName() == "mockv2" {
			foundInfo = ai
			break
		}
	}
	if foundInfo == nil {
		t.Fatal("mockv2 missing from agentInfo()")
	}
	if foundInfo.GetCaps() != acp.Caps || !foundInfo.GetSpawnable() {
		t.Fatalf("agentInfo = %+v, want caps=%d spawnable=true", foundInfo, acp.Caps)
	}

	// Start ACP v2 session.
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mockv2",
		Project: project,
	})
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	if !s.IsHeadless() {
		t.Fatal("ACP session should be headless")
	}
	b := d.acpBridge(s.ID())
	if b == nil || b.ProtoVersion() != "v2" {
		t.Fatalf("bridge = %v, want v2", b)
	}
	origACPID := b.ACPSessionID()
	if origACPID == "" {
		t.Fatal("empty ACP session ID")
	}

	// Dynamic controls & slash commands discovered from NewSessionResponse.
	controls := s.Info().GetControls()
	if len(controls.GetModels()) != 2 || len(controls.GetModes()) != 2 {
		t.Fatalf("unexpected controls: %+v", controls)
	}
	cmds := b.AvailableCommands()
	if len(cmds.GetCommands()) != 1 || cmds.GetCommands()[0].GetName() != "review" {
		t.Fatalf("unexpected commands: %+v", cmds.GetCommands())
	}

	// Configure model & mode dynamically via ACP.
	if err := b.Configure(t.Context(), "code", "model-beta", ""); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if rep := s.Reported(); rep.GetModel() != "model-beta" || rep.GetPermissionMode() != "code" {
		t.Fatalf("reported after configure = %+v", rep)
	}

	// Verify MCP servers (including built-in mako) were passed to session/new.
	sendAndWaitTurn(t, d, s, "MCP_LIST", "mcp:mako")

	// Send rich prompt turn and verify streaming, transcript, diff, plan, subagent, usage.
	chat := sendAndWaitTurn(t, d, s, "build feature", "Hello from ACP v2: build feature")

	var sawDiff, sawPlan bool
	for _, m := range chat.GetMessages() {
		if m.GetKind() == protocol.ToolEdit && strings.Contains(m.GetResult(), "+new") {
			sawDiff = true
		}
		if m.GetKind() == protocol.ToolPlan && strings.Contains(m.GetDetail(), "1/2") {
			sawPlan = true
		}
	}
	if !sawDiff {
		t.Fatalf("expected tool edit diff in transcript, got %+v", chat.GetMessages())
	}
	if !sawPlan {
		t.Fatalf("expected plan record in transcript, got %+v", chat.GetMessages())
	}
	if len(chat.GetAgents()) != 1 || chat.GetAgents()[0].GetId() != "sub-1" {
		t.Fatalf("expected sub-1 in chat.Agents, got %+v", chat.GetAgents())
	}
	if u := chat.GetUsage(); u.GetInput() != 120 || u.GetCachedInput() != 70 || u.GetOutput() != 45 || u.GetWindow() != 128000 {
		t.Fatalf("unexpected usage: %+v", u)
	}

	// Mid-conversation rewind (turn 1) and tip index without fork_tip must both
	// be rejected because ACP session/fork clones the current tip rather than
	// rewinding before an earlier user turn.
	for _, idx := range []int32{1, 2} {
		if _, err := d.rewindSession(t.Context(), &protocol.RewindSession{
			SessionId:     s.ID(),
			UserTurnIndex: idx,
		}); err == nil || !strings.Contains(err.Error(), "turn 0") {
			t.Fatalf("expected turn %d rewind rejection without fork_tip, got err=%v", idx, err)
		}
	}

	// Tip fork with explicit fork_tip=true and matching expected_conversation_id
	// succeeds via ACP session/fork and preserves prior Mako transcript messages.
	forkedInfo, err := d.rewindSession(t.Context(), &protocol.RewindSession{
		SessionId:              s.ID(),
		ForkTip:                true,
		ExpectedConversationId: s.Info().GetConversationId(),
	})
	if err != nil {
		t.Fatalf("rewindSession(fork_tip): %v", err)
	}
	forkedBridge := d.acpBridge(forkedInfo.GetId())
	if forkedBridge == nil || !strings.Contains(forkedBridge.ACPSessionID(), "v2-fork-") {
		t.Fatalf("forked bridge = %+v", forkedBridge)
	}
	waitForChatReply(t, d, forkedInfo.GetId(), "Hello from ACP v2: build feature")
	_ = d.closeSession(forkedInfo.GetId())

	// Sleep & Attach resume.
	asleep, err := d.sleepSession(s.ID())
	if err != nil {
		t.Fatalf("sleepSession: %v", err)
	}
	if asleep.GetState() != protocol.StateStopped {
		t.Fatalf("asleep state = %q", asleep.GetState())
	}
	resumed, err := d.attachSession(t.Context(), s.ID())
	if err != nil {
		t.Fatalf("attachSession: %v", err)
	}
	resumedBridge := d.acpBridge(resumed.ID())
	if resumedBridge == nil || resumedBridge.ACPSessionID() != origACPID {
		t.Fatalf("resumed ACP session ID = %q, want %q", resumedBridge.ACPSessionID(), origACPID)
	}
}

func TestOMPACPLaunchResumeInPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell launcher")
	}
	bin := filepath.Join(t.TempDir(), "omp-launcher")
	fakeACP, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" = acp ]; then
    [ "$#" -eq 1 ] && [ "$MAKO_TEST_OMP_ENV" = request ] && [ -f .launch-from-project ] || exit 17
    export MAKO_TEST_ACP_SERVER=v1
    if [ -f .reject-acp-resume ]; then export MAKO_TEST_ACP_REJECT_RESUME=1; fi
    exec "$MAKO_TEST_OMP_BINARY"
fi
exec cat
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	omp := agentspec.Agent{
		Command: []string{bin},
		Env:     map[string]string{"MAKO_TEST_OMP_BINARY": fakeACP, "MAKO_TEST_OMP_ENV": "configured"},
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"omp": omp})
	setACPDefault := func(enabled bool) {
		t.Helper()
		a := omp
		if enabled {
			a.Command = []string{bin, "acp"}
			a.Protocol = agentspec.ProtocolACP
			a.ACP = &agentspec.ACPSettings{Version: agentspec.ACPVersion1}
		}
		if err := d.updateConfigFile(func(c *config.Config) { c.Agents["omp"] = a }); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, ".launch-from-project"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pty, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "omp", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if err := pty.Close(); err != nil {
		t.Fatal(err)
	}
	launch := &protocol.OpenSession{
		Agent: "omp", Project: project, OmpAcp: true,
		Env: map[string]string{"MAKO_TEST_OMP_ENV": "request"},
	}
	legacy, err := d.openSession(t.Context(), launch)
	if err != nil {
		t.Fatal(err)
	}
	if !legacy.Info().GetHeadless() || d.acpBridge(legacy.ID()) == nil {
		t.Fatal("legacy OmpAcp request did not start ACP with a PTY default")
	}
	if _, err := d.sleepSession(legacy.ID()); err != nil {
		t.Fatal(err)
	}
	findOMPInfo := func() *protocol.AgentInfo {
		for _, info := range d.agentInfo() {
			if info.GetName() == "omp" {
				return info
			}
		}
		t.Fatal("configured OMP agent not offered")
		return nil
	}
	ptyAgentInfo := findOMPInfo()
	setACPDefault(true)
	if got := findOMPInfo(); got.GetIcon() != ptyAgentInfo.GetIcon() ||
		got.GetColor() != ptyAgentInfo.GetColor() || got.GetCaps() != acp.Caps {
		t.Fatalf("ACP default changed OMP branding or did not advertise ACP capabilities: %v", got)
	}
	var coded *protocol.CodedError
	if _, err := d.openDirectSSHSession(t.Context(), &protocol.OpenSession{
		Agent: "omp", Project: project, NodeId: "ssh:test", OmpAcp: true,
	}); err == nil || !errors.As(err, &coded) || coded.Code != protocol.CodeUnsupported || !strings.Contains(err.Error(), "cannot run over direct SSH") {
		t.Fatalf("explicit OmpAcp did not reject a direct SSH launch with CodeUnsupported: %v", err)
	}
	if _, err := d.openDirectSSHSession(t.Context(), &protocol.OpenSession{
		Agent: "omp", Project: project, NodeId: "ssh:test",
	}); err == nil || strings.Contains(err.Error(), "cannot run over direct SSH") {
		t.Fatalf("default OMP direct SSH launch should fall back to PTY instead of rejecting as unsupported: %v", err)
	}
	reopenedPTY, err := d.resumeSession(t.Context(), pty.ID())
	if err != nil {
		t.Fatal(err)
	}
	if info := reopenedPTY.Info(); info.GetHeadless() || info.GetId() != pty.ID() ||
		len(info.GetCommand()) != 1 || info.GetCommand()[0] != bin {
		t.Fatalf("saved OMP PTY did not reopen with its terminal command: %v", info)
	}
	if _, err := d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: pty.ID()}); err == nil ||
		!strings.Contains(err.Error(), `rewind is not supported for "omp"`) {
		t.Fatalf("saved OMP PTY was treated as ACP for rewind: %v", err)
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "omp", Project: project,
		Env: map[string]string{"MAKO_TEST_OMP_ENV": "request"},
	})
	if err != nil {
		t.Fatal(err)
	}
	info := s.Info()
	bridge := d.acpBridge(s.ID())
	if info.GetAgent() != "omp" || !info.GetHeadless() || bridge == nil || bridge.ProtoVersion() != "v1" {
		t.Fatalf("configured OMP ACP did not start a v1 headless session: %v", info)
	}
	catalog := info.GetControls().GetModelCatalog()
	if len(catalog) == 0 || catalog[0].GetId() != "v1-fast" || catalog[0].GetName() != "V1 Fast" {
		t.Fatalf("missing session model name: %v", catalog)
	}
	conversation := info.GetConversationId()
	if _, err := d.sleepSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(d.dir, sessionstore.V2Filename)); err != nil {
		t.Fatalf("read sessions.v2.json: %v", err)
	} else if strings.Contains(string(raw), "MAKO_TEST_OMP_ENV") {
		t.Fatalf("sessions.v2.json leaked OpenSession.Env: %s", string(raw))
	}
	setACPDefault(false)
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	rejectResume := filepath.Join(project, ".reject-acp-resume")
	if err := os.WriteFile(rejectResume, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.resumeSession(t.Context(), s.ID()); err == nil || !strings.Contains(err.Error(), "acp v1 resume session") {
		t.Fatalf("rejected OMP ACP resume silently fell back or failed for the wrong reason: %v", err)
	}
	if err := os.Remove(rejectResume); err != nil {
		t.Fatal(err)
	}
	resumed, err := d.resumeSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if info := resumed.Info(); !info.GetHeadless() || info.GetId() != s.ID() || info.GetConversationId() != conversation {
		t.Fatalf("resume changed the launch mode or conversation: %v", info)
	}
	if reopened := d.acpBridge(s.ID()); reopened == nil || reopened.ACPSessionID() != bridge.ACPSessionID() {
		t.Fatal("resume did not retain the ACP session ID")
	}
	rewound, err := d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: s.ID()})
	if err != nil {
		t.Fatalf("rewind with a PTY default: %v", err)
	}
	if !rewound.GetHeadless() || rewound.GetConversationId() == conversation {
		t.Fatalf("zero-turn rewind did not start a separate OMP ACP conversation: %v", rewound)
	}
	freshPTY, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "omp", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if info := freshPTY.Info(); info.GetHeadless() || d.acpBridge(freshPTY.ID()) != nil || len(info.GetControls().GetModelCatalog()) != 0 {
		t.Fatalf("plain OMP launch inherited ACP: %v", info)
	}
}

func TestOMPACPStartupModel(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"omp": {
			Command:  []string{os.Args[0]},
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
		},
	})
	models, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "omp", Refresh: true})
	if err != nil {
		t.Fatal(err)
	}
	var selected string
	for _, model := range models.GetModels() {
		if model.GetName() == "Model Beta" {
			selected = model.GetId()
		}
	}
	if selected == "" || len(d.sessions.list()) != 0 {
		t.Fatalf("catalog probe did not return models without opening a Mako session: %v", models)
	}
	if _, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "omp", Project: project, Model: "removed-model", Prompt: "do not send",
	}); err == nil || !strings.Contains(err.Error(), `did not select startup model "removed-model"`) {
		t.Fatalf("a stale selection must fail startup instead of using another model: %v", err)
	}
	if len(d.sessions.list()) != 0 {
		t.Fatal("failed model selection left a live session")
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "omp", Project: project, Model: selected})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
	if err != nil || chat.GetUsage().GetModel() != selected {
		t.Fatalf("launch model = %q, want %q, err = %v", chat.GetUsage().GetModel(), selected, err)
	}
}

func TestACPV1AutoFallbackAndVersionCache(t *testing.T) {
	// Different subcommands sharing the same wrapper binary must not collide in the version cache.
	if k1, k2 := acpproto.BinaryCacheKey([]string{os.Args[0], "agent-a"}), acpproto.BinaryCacheKey([]string{os.Args[0], "agent-b"}); k1 == k2 {
		t.Fatalf("expected distinct cache keys for distinct args, both = %q", k1)
	}
	// Clear any cached entry for os.Args[0] first so we test the v2->v1 fallback path.
	if key := acpproto.BinaryCacheKey([]string{os.Args[0]}); key != "" {
		acpproto.DefaultVersionCache.Delete(key)
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv1": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v1"},
		},
	})

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mockv1",
		Project: project,
	})
	if err != nil {
		t.Fatalf("openSession v1 fallback: %v", err)
	}
	b := d.acpBridge(s.ID())
	if b == nil || b.ProtoVersion() != "v1" {
		t.Fatalf("bridge version = %q, want v1", b.ProtoVersion())
	}
	if key := acpproto.BinaryCacheKey([]string{os.Args[0]}); key != "" {
		if v, ok := acpproto.DefaultVersionCache.Load(key); !ok || v != "v1" {
			t.Fatalf("expected version cache entry v1, got %v (ok=%v)", v, ok)
		}
	}

	if err := b.Configure(t.Context(), "plan", "", ""); err != nil {
		t.Fatalf("v1 configure mode: %v", err)
	}
	chat := sendAndWaitTurn(t, d, s, "hello v1", "Hello from ACP v1: hello v1")
	var sawDiff bool
	for _, m := range chat.GetMessages() {
		if m.GetKind() == protocol.ToolEdit && strings.Contains(m.GetResult(), "-before") && strings.Contains(m.GetResult(), "+after") {
			sawDiff = true
		}
	}
	if !sawDiff {
		t.Fatalf("expected v1 formatted diff in transcript, got %+v", chat.GetMessages())
	}
	if u := chat.GetUsage(); u.GetInput() != 50 || u.GetOutput() != 20 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestACPPermissionPolicyAndInteractiveApproval(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
			// Enable YOLO on a profile to prove policy DENY still wins over YOLO!
			Profiles: []agentspec.Profile{
				{Name: "yolo", Permission: agentspec.PermissionYOLO},
			},
		},
	})

	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "deny-rm", Name: "Block rm -rf", Enabled: true, Action: policy.ActionDeny, Tool: "shell", Pattern: "*rm -rf*"},
		{ID: "allow-readme", Name: "Allow README", Enabled: true, Action: policy.ActionAllow, Tool: "read", Pattern: "*README.md*"},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Even on a YOLO profile, policy DENY must reject rm -rf!
	sYolo, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mockv2",
		Profile: "yolo",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	sendAndWaitTurn(t, d, sYolo, "PERM:command:rm -rf /tmp/boom:{}", "selected:reject-once")

	// 2. Normal session: policy ALLOW auto-approves README read; unmatched command opens approval card.
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mockv2",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	sendAndWaitTurn(t, d, s, `PERM:read:Read README:{"path":"README.md"}`, "selected:allow-once")

	// 3. Unmatched tool call surfaces interactive approval card in SessionInfo.Approval.
	if err := d.sendToSession(t.Context(), s, "PERM:command:echo hi:{}", []byte{'\r'}); err != nil {
		t.Fatal(err)
	}
	var approvalID string
	waitForWithin(t, 5*time.Second, "interactive ACP approval card", func() bool {
		if a := s.Info().GetApproval(); a != nil && a.GetId() != "" {
			approvalID = a.GetId()
			return true
		}
		return false
	})
	if err := d.answerApproval(t.Context(), s, &protocol.AnswerApproval{
		SessionId:  s.ID(),
		ApprovalId: approvalID,
		Decision:   protocol.DecisionAllow,
		Option:     "allow-always",
	}, false); err != nil {
		t.Fatalf("answerApproval: %v", err)
	}
	waitForChatReply(t, d, s.ID(), "selected:allow-always")

	// Verify audit entries were recorded for both automated decisions.
	audit, err := policy.LoadAudit(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) < 2 {
		t.Fatalf("expected >=2 audit entries, got %+v", audit)
	}
}

func TestACPOneShot(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})

	res, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{
		Agent:   "mockv2",
		Project: project,
		Prompt:  "summarize",
	})
	if err != nil {
		t.Fatalf("runAgentPrompt: %v", err)
	}
	if !strings.Contains(res.GetOutput(), "Hello from ACP v2: summarize") {
		t.Fatalf("unexpected oneshot output: %q", res.GetOutput())
	}

	// Unmatched permission during one-shot must auto-reject instead of hanging.
	resPerm, err := d.runAgentPromptWith(t.Context(), &protocol.RunAgentPrompt{
		Agent:   "mockv2",
		Project: project,
		Prompt:  "PERM:command:echo hi:{}",
	}, oneShotOptions{stripYolo: true})
	if err != nil {
		t.Fatalf("oneshot perm: %v", err)
	}
	if !strings.Contains(resPerm.GetOutput(), "selected:reject-once") {
		t.Fatalf("expected reject-once during oneshot, got %q", resPerm.GetOutput())
	}
}

func TestACPV1FSAndTerminalSecurity(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"v1safe": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v1"},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
		},
		"v1optin": {
			Protocol:   agentspec.ProtocolACP,
			Command:    []string{os.Args[0]},
			Env:        map[string]string{"MAKO_TEST_ACP_SERVER": "v1"},
			Permission: agentspec.PermissionYOLO,
			ACP:        &agentspec.ACPSettings{Version: agentspec.ACPVersion1, AllowFS: true, AllowTerminal: true},
		},
	})

	// 1. Default ACP v1 does NOT advertise fs or terminal capabilities.
	sSafe, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "v1safe", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	sendAndWaitTurn(t, d, sSafe, "CLIENT_CAPS", "fs=false;term=false")

	// 2. Opt-in ACP v1 enforces strict confinement & policy checks.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "deny-echo-secret", Enabled: true, Action: policy.ActionDeny, Tool: "shell", Pattern: "*forbidden-cmd*"},
		{ID: "deny-rm-rf", Enabled: true, Action: policy.ActionDeny, Tool: "shell", Pattern: "*rm -rf*"},
	}); err != nil {
		t.Fatal(err)
	}
	sOpt, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "v1optin", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	sendAndWaitTurn(t, d, sOpt, "CLIENT_CAPS", "fs=true;term=true")

	// Inside workspace: write + read succeeds.
	inFile := filepath.Join(project, "sub", "ok.txt")
	sendAndWaitTurn(t, d, sOpt, "FS_WRITE:"+inFile+":hello-workspace", "ok")
	sendAndWaitTurn(t, d, sOpt, "FS_READ:"+inFile, "content:hello-workspace")

	// Outside workspace: read refused!
	sendAndWaitTurn(t, d, sOpt, "FS_READ:"+outsideFile, "err:")

	// Symlink escape inside workspace pointing outside: refused!
	escapeLink := filepath.Join(project, "escape.txt")
	if err := os.Symlink(outsideFile, escapeLink); err == nil {
		sendAndWaitTurn(t, d, sOpt, "FS_READ:"+escapeLink, "outside allowed workspace roots")
	}

	// Protected .git/hooks, .git file, .gitmodules, .mako/policy.toml, and .mako/worktree.toml writes: refused!
	for _, protected := range []string{
		filepath.Join(project, ".git", "hooks", "pre-commit"),
		filepath.Join(project, ".git"),
		filepath.Join(project, ".gitmodules"),
		filepath.Join(project, ".mako", "policy.toml"),
		filepath.Join(project, ".mako", "worktree.toml"),
	} {
		sendAndWaitTurn(t, d, sOpt, "FS_WRITE:"+protected+":evil", "protected git or mako control path")
	}

	// Terminal inside workspace succeeds.
	sendAndWaitTurn(t, d, sOpt, "TERM_RUN:"+project+"|/bin/sh|-c|echo acp-term-ok", "exit=0;out=acp-term-ok")

	// Terminal with cwd outside workspace refused.
	sendAndWaitTurn(t, d, sOpt, "TERM_RUN:"+outside+"|/bin/sh|-c|pwd", "outside workspace roots")

	// Policy-denied terminal commands (including shell-quoted args) refused.
	sendAndWaitTurn(t, d, sOpt, "TERM_RUN:"+project+"|/bin/sh|-c|echo forbidden-cmd", "Blocked by Mako policy")
	sendAndWaitTurn(t, d, sOpt, "TERM_RUN:"+project+"|/bin/sh|-c|rm -rf /tmp/never", "Blocked by Mako policy")

	// Malformed policies.json MUST fail closed for fs/read, fs/write, and terminal/create.
	if err := os.WriteFile(filepath.Join(d.dir, "policies.json"), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	sendAndWaitTurn(t, d, sOpt, "FS_READ:"+inFile, "permission policy could not be evaluated")
	sendAndWaitTurn(t, d, sOpt, "FS_WRITE:"+filepath.Join(project, "blocked.txt")+":x", "permission policy could not be evaluated")
	sendAndWaitTurn(t, d, sOpt, "TERM_RUN:"+project+"|/bin/sh|-c|echo nope", "permission policy could not be evaluated")
}

func TestACPSandboxIsolation(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this platform: %v", err)
	}
	home := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshKey := filepath.Join(sshDir, "id_test")
	if err := os.WriteFile(sshKey, []byte("private-ssh-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"boxed": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
			Sandbox:  agentspec.SandboxWorkspace,
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})
	peerKey := filepath.Join(d.dir, "peer.key")
	if err := os.WriteFile(peerKey, []byte("daemon-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	projFile := filepath.Join(project, "sandbox-ok.txt")

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "boxed",
		Project: project,
	})
	if err != nil {
		t.Fatalf("openSession boxed: %v", err)
	}
	probe := fmt.Sprintf("SANDBOX_PROBE:write=%s|read=%s|read=%s|xdg=1", projFile, peerKey, sshKey)
	chat := sendAndWaitTurn(t, d, s, probe, "write:sandbox-ok.txt=true")
	var reply string
	for _, m := range chat.GetMessages() {
		if m.GetRole() == "assistant" {
			reply = m.GetText()
		}
	}
	if !strings.Contains(reply, "read:peer.key=false") {
		t.Fatalf("sandboxed ACP agent could read daemon peer.key: %s", reply)
	}
	if !strings.Contains(reply, "read:id_test=false") {
		t.Fatalf("sandboxed ACP agent could read ~/.ssh/id_test: %s", reply)
	}
	if !strings.Contains(reply, "xdg=true") {
		t.Fatalf("sandboxed ACP agent could not write isolated XDG_CONFIG_HOME: %s", reply)
	}
	// Ensure we verify raw JSONL record is still readable by the daemon and stored outside workspace.
	if !acp.IsLogPath(s.TranscriptPath()) {
		t.Fatalf("unexpected transcript path: %q", s.TranscriptPath())
	}
	var unused json.RawMessage
	_ = unused
}

func TestACPSandboxTerminalIsolation(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this platform: %v", err)
	}
	home := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshKey := filepath.Join(sshDir, "id_term_test")
	if err := os.WriteFile(sshKey, []byte("secret-ssh-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"v1boxed": {
			Protocol:   agentspec.ProtocolACP,
			Command:    []string{os.Args[0]},
			Env:        map[string]string{"MAKO_TEST_ACP_SERVER": "v1"},
			Permission: agentspec.PermissionYOLO,
			Sandbox:    agentspec.SandboxWorkspace,
			ACP:        &agentspec.ACPSettings{Version: agentspec.ACPVersion1, AllowFS: true, AllowTerminal: true},
		},
	})
	peerKey := filepath.Join(d.dir, "peer.key")
	if err := os.WriteFile(peerKey, []byte("daemon-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "v1boxed", Project: project})
	if err != nil {
		t.Fatalf("openSession v1boxed: %v", err)
	}
	// Attempting to cat ~/.ssh/id_term_test via opted-in v1 terminal/create MUST fail under Seatbelt!
	chat := sendAndWaitTurn(t, d, s, "TERM_RUN:"+project+"|/bin/sh|-c|cat "+sshKey, "exit=")
	for _, m := range chat.GetMessages() {
		if m.GetRole() == "assistant" && strings.Contains(m.GetText(), "secret-ssh-key") {
			t.Fatalf("sandboxed ACP v1 terminal/create leaked ~/.ssh key: %s", m.GetText())
		}
	}

	// Sandboxed fs/write_text_file MUST block all sandbox.ProtectedDirs / ProtectedFiles / ProtectedTopDirs!
	for _, protected := range []string{
		filepath.Join(project, ".claude", "settings.json"),
		filepath.Join(project, ".envrc"),
		filepath.Join(project, ".cargo", "config.toml"),
		filepath.Join(project, ".husky", "pre-commit"),
		filepath.Join(project, ".vscode", "tasks.json"),
	} {
		sendAndWaitTurn(t, d, s, "FS_WRITE:"+protected+":pwned", "sandbox-protected path")
	}

	// Intra-root symlink to .claude/settings.json must also be rejected!
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	intraLink := filepath.Join(project, "innocent.json")
	if err := os.Symlink(filepath.Join(project, ".claude", "settings.json"), intraLink); err == nil {
		sendAndWaitTurn(t, d, s, "FS_WRITE:"+intraLink+":pwned", "sandbox-protected path")
	}

	// terminal/create MUST reject protected sandbox env overrides AND invalid env names containing '='!
	sendAndWaitTurn(t, d, s, "TERM_ENV:"+project+"|XDG_CONFIG_HOME=/evil|ignored|/bin/sh|-c|printf %s \"$XDG_CONFIG_HOME\"", "refusing invalid env variable name")
	sendAndWaitTurn(t, d, s, "TERM_ENV:"+project+"|XDG_CONFIG_HOME|/evil|/bin/sh|-c|printf %s \"$XDG_CONFIG_HOME\"", "refusing dangerous env override")
}

func TestACPSpawnAndNativeMailboxDelivery(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		},
	})
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "mockv2", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	peer := d.projectAgents.peer(parent.ID())
	if peer == nil {
		t.Fatal("parent ACP session missing projectAgents peer")
	}

	// Spawn a child ACP teammate via spawnProjectAgent.
	childSummary, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{
		Agent:  "mockv2",
		Name:   "worker",
		Prompt: "do subtask",
	})
	if err != nil {
		t.Fatalf("spawnProjectAgent: %v", err)
	}
	if childSummary.ID == "" || childSummary.ParentID != parent.ID() {
		t.Fatalf("unexpected childSummary: %+v", childSummary)
	}
	// Initial task prompt is delivered natively without PTY typing.
	waitForChatReply(t, d, childSummary.ID, "do subtask")

	// Send inter-agent message to child and verify native ACP delivery.
	if _, err := d.sendAgentMessage(t.Context(), peer, childSummary.ID, "follow-up ping"); err != nil {
		t.Fatalf("sendAgentMessage: %v", err)
	}
	waitForChatReply(t, d, childSummary.ID, "follow-up ping")
}

func TestOMPDirectSSHPTYFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX fake ssh")
	}
	installFakeSSH(t, "")
	binDir := t.TempDir()
	ompBin := filepath.Join(binDir, "omp")
	if err := os.WriteFile(ompBin, []byte("#!/bin/sh\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Wrapper command rewriting in ompLaunchAgents preserves wrapper tokens.
	wrappedACP := ompLaunchAgents(map[string]agentspec.Agent{
		"omp": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{"env", "FOO=1", "/usr/local/bin/omp", "acp", "--allow-home"},
		},
	}, agentspec.ProtocolPTY)
	if !slices.Equal(wrappedACP["omp"].Command, []string{"env", "FOO=1", "/usr/local/bin/omp", "--allow-home"}) {
		t.Fatalf("ompLaunchAgents(ACP->PTY) wrapper command = %q", wrappedACP["omp"].Command)
	}
	wrappedPTY := ompLaunchAgents(map[string]agentspec.Agent{
		"omp": {
			Protocol: agentspec.ProtocolPTY,
			Command:  []string{"env", "FOO=1", "/usr/local/bin/omp", "--allow-home"},
		},
	}, agentspec.ProtocolACP)
	if !slices.Equal(wrappedPTY["omp"].Command, []string{"env", "FOO=1", "/usr/local/bin/omp", "acp", "--allow-home"}) {
		t.Fatalf("ompLaunchAgents(PTY->ACP) wrapper command = %q", wrappedPTY["omp"].Command)
	}

	cases := []struct {
		name  string
		agent agentspec.Agent
	}{
		{
			name: "local ACP default falls back to PTY",
			agent: agentspec.Agent{
				Protocol: agentspec.ProtocolACP,
				Command:  []string{ompBin, "acp"},
				Args:     []string{"--allow-home"},
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
			},
		},
		{
			name: "local OMP RPC default falls back to PTY",
			agent: agentspec.Agent{
				Protocol: agentspec.ProtocolOMPRPC,
				Command:  []string{ompBin, "--mode", "rpc-ui"},
				Args:     []string{"--allow-home"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"omp": tc.agent})
			d.ssh.entries["ssh:test"] = &sshEntry{
				host: config.SSHHost{
					ID:   "test",
					Name: "Test Box",
					Host: "test.local",
					User: "dev",
					Mode: config.SSHModeDirect,
				},
				nodeID:     "ssh:test",
				activeMode: sshremote.FeatureSSHDirect,
				link:       protocol.LinkUp,
				probe:      sshremote.ProbeResult{Home: project, Shell: "/bin/sh"},
			}

			// Explicit omp_acp=true must still be rejected with CodeUnsupported.
			var coded *protocol.CodedError
			if _, err := d.openDirectSSHSession(t.Context(), &protocol.OpenSession{
				Agent: "omp", Project: project, NodeId: "ssh:test", OmpAcp: true,
			}); err == nil || !errors.As(err, &coded) || coded.Code != protocol.CodeUnsupported {
				t.Fatalf("explicit OmpAcp over direct SSH: got err=%v, want CodeUnsupported", err)
			}

			// Normal OMP direct SSH launch falls back to PTY without acp or --mode rpc-ui.
			s, err := d.openDirectSSHSession(t.Context(), &protocol.OpenSession{
				Agent: "omp", Project: project, NodeId: "ssh:test",
			})
			if err != nil {
				t.Fatalf("openDirectSSHSession PTY fallback: %v", err)
			}
			defer s.Close()
			if s.IsHeadless() {
				t.Fatal("direct SSH OMP session should run in a PTY, not headless")
			}
			if proto := s.Info().GetAgentProtocol(); proto != agentspec.ProtocolPTY {
				t.Fatalf("AgentProtocol = %q, want %q", proto, agentspec.ProtocolPTY)
			}
			shown := s.Info().GetCommand()
			if !slices.Contains(shown, "omp") || !slices.Contains(shown, "--allow-home") {
				t.Fatalf("direct SSH shown command = %q, want omp and --allow-home", shown)
			}
			if slices.Contains(shown, "acp") || slices.Contains(shown, "--mode") || slices.Contains(shown, "rpc-ui") {
				t.Fatalf("direct SSH shown command leaked protocol flags: %q", shown)
			}
		})
	}
}

func TestACPHeadlessSpawnPromptRequiresBridge(t *testing.T) {
	d, project := newACPTestDaemon(t, nil)

	acpSess, err := session.StartHeadless(session.Spec{
		ID:      "headless-acp-disconnected",
		NodeID:  d.config().NodeID,
		Agent:   "mockv2",
		Project: project,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acpSess.Close()

	if err := d.sendSpawnPrompt(acpSess, "do task"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("sendSpawnPrompt on disconnected headless ACP = %v, want not connected error", err)
	}
	if err := d.sendInitialPrompt(acpSess, "", "do task"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("sendInitialPrompt on disconnected headless ACP = %v, want not connected error", err)
	}

	rpcSess, err := session.StartHeadless(session.Spec{
		ID:            "headless-omp-rpc-disconnected",
		NodeID:        d.config().NodeID,
		Agent:         "omp",
		Project:       project,
		AgentProtocol: agentspec.ProtocolOMPRPC,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rpcSess.Close()

	if err := d.sendSpawnPrompt(rpcSess, "do task"); err == nil || !strings.Contains(err.Error(), "OMP RPC session") {
		t.Fatalf("sendSpawnPrompt on disconnected OMP RPC = %v, want OMP RPC not connected error", err)
	}
	if err := d.sendInitialPrompt(rpcSess, "", "do task"); err == nil || !strings.Contains(err.Error(), "OMP RPC session") {
		t.Fatalf("sendInitialPrompt on disconnected OMP RPC = %v, want OMP RPC not connected error", err)
	}
}
