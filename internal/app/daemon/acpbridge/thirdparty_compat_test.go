package acpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const acpThirdPartyFlavorEnv = "MAKO_ACP_THIRDPARTY_FLAVOR"

// TestThirdPartyACPCLIHelper simulates real-world third-party ACP CLI wire
// behaviors and quirks across GitHub Copilot CLI (copilot --acp), OpenCode ACP
// (opencode acp), Gemini CLI ACP (gemini --experimental-acp), Block Goose ACP
// (goose acp), and strict-serde GLM/DeepSeek harnesses.
func TestThirdPartyACPCLIHelper(t *testing.T) {
	flavor := os.Getenv(acpThirdPartyFlavorEnv)
	if flavor == "" {
		return
	}

	switch flavor {
	case "opencode-acp":
		// Emit noisy startup banner, blank lines, and structured pino JSON log
		// lines with CRLF framing before JSON-RPC traffic begins.
		_, _ = os.Stdout.WriteString("\r\nOpenCode ACP v0.4.2 starting...\r\n")
		_, _ = os.Stdout.WriteString(`{"level":30,"time":1700000000,"msg":"initializing providers"}` + "\r\n\r\n")
	case "gemini-acp":
		_, _ = os.Stdout.WriteString("[experimental] Gemini CLI ACP mode enabled\n\n")
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	writeLine := func(line string) {
		if flavor == "opencode-acp" {
			_, _ = os.Stdout.WriteString(line + "\r\n")
		} else {
			_, _ = os.Stdout.WriteString(line + "\n")
		}
	}

	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion int             `json:"protocolVersion"`
				SessionID       string          `json:"sessionId"`
				Cwd             string          `json:"cwd"`
				ConfigID        string          `json:"configId"`
				Value           string          `json:"value"`
				Options         json.RawMessage `json:"options"`
			} `json:"params"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if len(msg.ID) == 0 {
			continue
		}
		id := string(msg.ID)

		switch msg.Method {
		case "initialize":
			switch flavor {
			case "copilot":
				if msg.Params.ProtocolVersion != 1 {
					writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"Invalid params: unsupported protocolVersion %d"}}`, id, msg.Params.ProtocolVersion))
					continue
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"github-copilot-cli","version":"1.0.5"},"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true,"embeddedContext":true},"sessionCapabilities":{"resume":{},"list":{}}},"_meta":{"copilot":{"sku":"enterprise","experiment":"acp_v1"}}}}`, id))
			case "opencode-acp":
				if msg.Params.ProtocolVersion != 1 {
					// Answers protocolVersion: 1 directly to v2 initialize.
					writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"opencode","version":"0.4.2"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"options":{},"list":{}}}}}`, id))
					continue
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"opencode","version":"0.4.2"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"options":{},"list":{}}}}}`, id))
			case "gemini-acp":
				if msg.Params.ProtocolVersion != 1 {
					writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32600,"message":"Invalid Request"}}`, id))
					continue
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"gemini-cli","version":"0.9.0-exp"},"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true},"sessionCapabilities":{"list":{}}},"_meta":{"google":{"tier":"free"}}}}`, id))
			case "goose-acp":
				if msg.Params.ProtocolVersion != 1 {
					writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"goose","version":"1.0.17"},"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true,"embeddedContext":true},"mcpCapabilities":{"http":true,"sse":true},"sessionCapabilities":{"list":{}}}}}`, id))
					continue
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"goose","version":"1.0.17"},"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true,"embeddedContext":true},"mcpCapabilities":{"http":true,"sse":true},"sessionCapabilities":{"list":{}}}}}`, id))
			case "deepseek-strict-v1":
				if msg.Params.ProtocolVersion != 1 {
					// Strict serde untagged/missing-field failure mapped to -32603 Internal error!
					writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"missing field clientCapabilities at line 1 column 64"}}`, id))
					continue
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"deepseek-harness","version":"0.2.1"},"agentCapabilities":{"loadSession":false}}}`, id))
			case "glm-strict-v1":
				if msg.Params.ProtocolVersion != 1 {
					// GLM wrapper returning -32022 unsupported protocol version without data.supported.
					writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32022,"message":"protocolVersion 2 is not supported by glm-acp-bridge"}}`, id))
					continue
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"glm-acp-bridge","version":"0.3.0"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{}}}}}`, id))
			}

		case "session/list":
			cwd := msg.Params.Cwd
			if cwd == "" {
				cwd = "/tmp/workspace"
			}
			writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessions":[{"sessionId":%q,"cwd":%q,"title":%q,"updatedAt":"2026-04-12T10:15:00Z"}]}}`, id, "ext-"+flavor+"-42", cwd, flavor+" external session"))

		case "session/new":
			sid := "sess-" + flavor + "-1"
			switch flavor {
			case "opencode-acp":
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":%q,"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"anthropic/claude-sonnet-4-5","options":[{"value":"anthropic/claude-sonnet-4-5","name":"Claude Sonnet 4.5"},{"value":"openai/gpt-5","name":"GPT-5"}]},{"id":"thought_level","name":"Reasoning","category":"thought_level","type":"select","currentValue":"medium","options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"}]}]}}`, id, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"compact","description":"Compact conversation context"}]}}}`, sid))
			case "goose-acp":
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":%q,"modes":{"currentModeId":"auto","availableModes":[{"id":"auto","name":"Autonomous"},{"id":"approve","name":"Manual Approval"}]}}}`, id, sid))
			default:
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":%q,"_meta":{"vendorTrace":"trace-99"}}}`, id, sid))
			}

		case "session/set_config_option":
			writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":%q,"options":[{"value":"anthropic/claude-sonnet-4-5","name":"Claude Sonnet 4.5"},{"value":"openai/gpt-5","name":"GPT-5"}]}]}}`, id, msg.Params.Value))

		case "session/prompt":
			sid := msg.Params.SessionID
			switch flavor {
			case "copilot":
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"_meta":{"copilot":{"turnId":"t-1"}},"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Inspecting repository files..."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"tool_call","toolCallId":"call-1","title":"Run go test","kind":"execute","status":"pending","rawInput":{"command":"go test ./..."}}}}`, sid))
				// Send interactive permission request with vendor _meta.
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":"perm-1","method":"session/request_permission","params":{"sessionId":%q,"_meta":{"copilot":{"reason":"shell"}},"toolCall":{"toolCallId":"call-1","title":"Run go test","kind":"execute","rawInput":{"command":"go test ./..."}},"options":[{"optionId":"allow-1","name":"Allow once","kind":"allow_once"},{"optionId":"reject-1","name":"Deny","kind":"reject_once"}]}}`, sid))
				// Read permission response before continuing.
				for sc.Scan() {
					permLine := bytes.TrimSpace(sc.Bytes())
					if len(permLine) == 0 {
						continue
					}
					var permResp struct {
						ID json.RawMessage `json:"id"`
					}
					if json.Unmarshal(permLine, &permResp) == nil && string(permResp.ID) == `"perm-1"` {
						break
					}
				}
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"tool_call_update","toolCallId":"call-1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok  \texample/pkg\t0.012s"}}]}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"_meta":{"copilot":{"chunk":1}},"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All unit tests passed via Copilot ACP."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","_meta":{"copilot":{"quotaRemaining":42}}}}`, id))

			case "opencode-acp":
				// Mid-turn non-JSON debug line on stdout must be ignored cleanly.
				writeLine("[debug] streaming response chunk 1")
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OpenCode ACP ready and operational."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, id))

			case "gemini-acp":
				// Vendor custom sessionUpdate variant + malformed update resilience check.
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"_gemini_grounding_metadata","sources":["README.md"]}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"usage_update","used":1200,"size":1048576}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Gemini experimental ACP response complete."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, id))

			case "goose-acp":
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"current_mode_update","currentModeId":"auto"}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"tool_call","toolCallId":"goose-edit-1","title":"developer__text_editor","kind":"edit","status":"in_progress","locations":[{"path":"main.go","line":12}]}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"tool_call_update","toolCallId":"goose-edit-1","status":"completed","content":[{"type":"diff","path":"main.go","oldText":"fmt.Println(\"old\")","newText":"fmt.Println(\"new\")"}]}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Goose ACP edit applied cleanly."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, id))

			case "deepseek-strict-v1":
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"DeepSeek strict-v1 fallback succeeded."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, id))

			case "glm-strict-v1":
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Analyzing workspace layout with GLM-4.6 reasoning..."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"GLM ACP strict-v1 reasoning turn succeeded."}}}}`, sid))
				writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, id))
			}

		default:
			writeLine(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, id))
		}
	}
}

type autoAllowApprovalBroker struct {
	mu    sync.Mutex
	asked []string
}

func (a *autoAllowApprovalBroker) AbortApprovals(string)  {}
func (a *autoAllowApprovalBroker) CancelApprovals(string) {}
func (a *autoAllowApprovalBroker) AskApproval(
	_ context.Context,
	_ *session.Session,
	tool, _, _ string,
	_ json.RawMessage,
	_ []*protocol.ApprovalOption,
) bridgehost.ApprovalAnswer {
	a.mu.Lock()
	a.asked = append(a.asked, tool)
	a.mu.Unlock()
	return bridgehost.ApprovalAnswer{Decision: protocol.DecisionAllow}
}

func TestThirdPartyACPCLIWireCompatibility(t *testing.T) {
	cases := []struct {
		flavor       string
		wantText     string
		wantApproval bool
		wantModel    string
	}{
		{
			flavor:       "copilot",
			wantText:     "All unit tests passed via Copilot ACP.",
			wantApproval: true,
		},
		{
			flavor:    "opencode-acp",
			wantText:  "OpenCode ACP ready and operational.",
			wantModel: "openai/gpt-5",
		},
		{
			flavor:   "gemini-acp",
			wantText: "Gemini experimental ACP response complete.",
		},
		{
			flavor:   "goose-acp",
			wantText: "Goose ACP edit applied cleanly.",
		},
		{
			flavor:   "deepseek-strict-v1",
			wantText: "DeepSeek strict-v1 fallback succeeded.",
		},
		{
			flavor:   "glm-strict-v1",
			wantText: "GLM ACP strict-v1 reasoning turn succeeded.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.flavor, func(t *testing.T) {
			makoHome := t.TempDir()
			t.Setenv("MAKO_HOME", makoHome)
			proj := t.TempDir()

			cmd := []string{os.Args[0], "-test.run=^TestThirdPartyACPCLIHelper$", "--", tc.flavor}
			acpVersionCache.Delete(acpproto.BinaryCacheKey(cmd))

			approvals := &autoAllowApprovalBroker{}
			mgr := newTestManager(t, ManagerConfig{
				Hooks: bridgehost.Hooks{
					Approvals: approvals,
				},
				StaticRuntime: bridgehost.RuntimeConfig{
					ConfigDir: makoHome,
					RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
				},
			})

			sess, err := session.StartHeadless(session.Spec{
				ID:      "sess-" + tc.flavor,
				NodeID:  "local",
				Agent:   tc.flavor,
				Project: proj,
				Caps:    acp.Caps,
			})
			if err != nil {
				t.Fatalf("StartHeadless: %v", err)
			}
			t.Cleanup(func() { _ = sess.Close() })

			convID := bridgehost.NewUUID()
			logPath := acp.LogPath(makoHome, convID)
			b := mgr.NewBridge(BridgeOptions{
				Session:        sess,
				SessionID:      sess.ID(),
				AgentName:      tc.flavor,
				Project:        proj,
				ConversationID: convID,
				TranscriptPath: logPath,
				Launch: agentspec.Launch{
					Launch: agent.Launch{
						Command: cmd,
						Env: map[string]string{
							acpThirdPartyFlavorEnv: tc.flavor,
						},
					},
					Protocol: agentspec.ProtocolACP,
					ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersionAuto},
				},
			})
			t.Cleanup(func() { _ = b.Close() })

			ra, ver, err := b.SpawnAndInitialize(b.ctx, agentspec.ACPVersionAuto, false, false)
			if err != nil {
				t.Fatalf("SpawnAndInitialize(%s): %v", tc.flavor, err)
			}
			b.agent = ra
			b.protoVersion = ver
			if ver != "v1" {
				t.Fatalf("version = %q, want v1", ver)
			}
			// Verify VersionCache cached "v1" for this binary+args.
			if cached, ok := acpVersionCache.Load(acpproto.BinaryCacheKey(cmd)); !ok || cached != "v1" {
				t.Fatalf("VersionCache.Load = (%q, %v), want (v1, true)", cached, ok)
			}

			if err := b.openOrResumeSession(t.Context(), nil, "", false); err != nil {
				t.Fatalf("openOrResumeSession: %v", err)
			}
			writer, err := acp.OpenWriter(logPath, convID, b.ACPSessionID(), proj, tc.flavor, ver)
			if err != nil {
				t.Fatalf("OpenWriter: %v", err)
			}
			b.publishTranscriptWriter(writer)
			b.StartLoops()
			b.Attach(sess)

			if tc.wantModel != "" {
				if err := b.RequireStartupModel(t.Context(), tc.wantModel); err != nil {
					t.Fatalf("RequireStartupModel(%q): %v", tc.wantModel, err)
				}
				if gotModel, _ := b.SelectedModelEffort(); gotModel != tc.wantModel {
					t.Fatalf("SelectedModelEffort = %q, want %q", gotModel, tc.wantModel)
				}
			}

			if err := b.SendUserPrompt(t.Context(), "Check repo health"); err != nil {
				t.Fatalf("SendUserPrompt: %v", err)
			}

			// Wait for assistant reply in transcript.
			deadline := time.Now().Add(10 * time.Second)
			var foundReply bool
			for time.Now().Before(deadline) {
				raw, rerr := os.ReadFile(logPath)
				if rerr == nil && strings.Contains(string(raw), tc.wantText) {
					foundReply = true
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !foundReply {
				raw, _ := os.ReadFile(logPath)
				t.Fatalf("transcript missing %q:\n%s", tc.wantText, string(raw))
			}

			approvals.mu.Lock()
			gotApprovals := len(approvals.asked)
			approvals.mu.Unlock()
			if tc.wantApproval && gotApprovals == 0 {
				t.Fatal("expected interactive permission approval request, got 0")
			}
		})
	}
}

func TestThirdPartyACPSessionListDiscovery(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	proj := t.TempDir()

	mgr := newTestManager(t, ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: makoHome,
			RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
		},
	})

	for _, flavor := range []string{"copilot", "opencode-acp", "gemini-acp", "goose-acp", "glm-strict-v1"} {
		t.Run(flavor, func(t *testing.T) {
			cmd := []string{os.Args[0], "-test.run=^TestThirdPartyACPCLIHelper$", "--", "list-" + flavor}
			acpVersionCache.Delete(acpproto.BinaryCacheKey(cmd))
			configured := map[string]agentspec.Agent{
				flavor: {
					Command:  cmd,
					Env:      map[string]string{acpThirdPartyFlavorEnv: flavor},
					Protocol: agentspec.ProtocolACP,
				},
			}
			sessions, ver, err := mgr.ListExternalSessions(t.Context(), flavor, "", proj, configured)
			if err != nil {
				t.Fatalf("ListExternalSessions(%s): %v", flavor, err)
			}
			if ver != "v1" {
				t.Fatalf("version = %q, want v1", ver)
			}
			if len(sessions) != 1 || sessions[0].SessionID != "ext-"+flavor+"-42" || sessions[0].Cwd != proj {
				t.Fatalf("sessions = %+v", sessions)
			}
		})
	}
}
