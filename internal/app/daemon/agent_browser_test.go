package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestAgentBrowserMCPToolsAndShowUIBrowser(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	mcpClient := projectMCPClient(t, d, parent)

	// Verify all 9 browser_* tools are registered on the Mako MCP server.
	toolsRes, err := mcpClient.ListTools(context.Background(), &sdk.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var toolNames []string
	for _, tool := range toolsRes.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	for _, want := range agentBrowserMCPToolNames {
		if !slices.Contains(toolNames, want) {
			t.Fatalf("missing MCP browser tool %q in %v", want, toolNames)
		}
	}

	// Register a desktop GUI client with remote_control_enabled=false to prove
	// isolated agent browser_* tools work without app-wide remote control while
	// trigger_client_action cannot invoke browser_action directly.
	uiStream := openTestDaemonStream(t, d, false)
	_, err = transport.Call[*protocol.ClientActionRegistered](uiStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:             "browser-gui",
			ClientName:           "mako-gui",
			Kind:                 protocol.ClientKindDesktop,
			RemoteControlEnabled: false,
			ActiveSessionId:      parent.ID(),
		},
	})
	if err != nil {
		t.Fatalf("register WatchClientActions: %v", err)
	}

	// Encode a tiny valid 2x2 PNG for browser_screenshot verification.
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	var (
		mu       sync.Mutex
		seenReqs []protocol.BrowserActionRequest
	)
	go func() {
		for {
			env, err := uiStream.Recv()
			if err != nil {
				return
			}
			if env.Type() != protocol.TypeClientActionRequest {
				continue
			}
			req, _ := protocol.Body[*protocol.ClientActionRequest](env)
			if req.GetAction() != protocol.ClientActionBrowser || len(req.GetArgs()) != 1 {
				_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
					RequestId: req.GetRequestId(),
					Ok:        false,
					Message:   "unexpected action",
				})
				continue
			}
			var br protocol.BrowserActionRequest
			_ = json.Unmarshal([]byte(req.GetArgs()[0]), &br)
			mu.Lock()
			seenReqs = append(seenReqs, br)
			mu.Unlock()

			var reply protocol.BrowserActionResponse
			switch br.Op {
			case "navigate":
				reply = protocol.BrowserActionResponse{
					TabID: "web\x00tab1",
					URL:   br.URL,
					Title: "App Preview",
				}
			case "snapshot":
				reply = protocol.BrowserActionResponse{
					TabID:    "web\x00tab1",
					URL:      "http://localhost:3000",
					Title:    "App Preview",
					Snapshot: "- page \"App Preview\"\n  - button \"Submit\" [ref=e1]",
				}
			case "click", "type", "press_key", "evaluate":
				reply = protocol.BrowserActionResponse{
					TabID:  "web\x00tab1",
					URL:    "http://localhost:3000",
					Result: "ok:" + br.Op,
				}
			case "console_messages":
				reply = protocol.BrowserActionResponse{
					TabID: "web\x00tab1",
					Messages: []protocol.BrowserConsoleEntry{
						{Level: "error", Text: "boom"},
					},
				}
			case "screenshot":
				reply = protocol.BrowserActionResponse{
					TabID:       "web\x00tab1",
					URL:         "http://localhost:3000",
					Title:       "App Preview",
					ImageBase64: pngB64,
					Width:       2,
					Height:      2,
				}
			case "tabs":
				reply = protocol.BrowserActionResponse{
					TabID: "web\x00tab1",
					Tabs:  []protocol.BrowserTabSummary{{TabID: "web\x00tab1", URL: "http://localhost:3000", Active: true}},
				}
			}
			payload, _ := json.Marshal(reply)
			_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        true,
				Message:   string(payload),
			})
		}
	}()

	// 1. trigger_client_action MUST refuse browser_action directly.
	badTrigger, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      toolTriggerClientAction,
		Arguments: triggerClientActionArgs{Action: protocol.ClientActionBrowser, Args: []string{`{"op":"tabs"}`}},
	})
	if err == nil && (badTrigger == nil || !badTrigger.IsError) {
		t.Fatalf("trigger_client_action unexpectedly allowed browser_action: %+v", badTrigger)
	}

	// 2. Navigate -> Snapshot -> Click -> Type -> PressKey -> Evaluate -> Console -> Tabs.
	nav := callProjectTool[browserTabResult](t, mcpClient, toolBrowserNavigate, browserNavigateArgs{URL: "http://localhost:3000"})
	if nav.TabID != "web\x00tab1" || nav.Title != "App Preview" {
		t.Fatalf("browser_navigate = %+v", nav)
	}
	snap := callProjectTool[browserSnapshotResult](t, mcpClient, toolBrowserSnapshot, browserSnapshotArgs{TabID: nav.TabID})
	if !strings.Contains(snap.Snapshot, "[ref=e1]") {
		t.Fatalf("browser_snapshot = %+v", snap)
	}
	click := callProjectTool[browserEvalResult](t, mcpClient, toolBrowserClick, browserClickArgs{TabID: nav.TabID, Ref: "e1"})
	if click.Result != "ok:click" {
		t.Fatalf("browser_click = %+v", click)
	}
	typed := callProjectTool[browserEvalResult](t, mcpClient, toolBrowserType, browserTypeArgs{TabID: nav.TabID, Ref: "e2", Text: "hello", Clear: true, Submit: true})
	if typed.Result != "ok:type" {
		t.Fatalf("browser_type = %+v", typed)
	}
	keyRes := callProjectTool[browserEvalResult](t, mcpClient, toolBrowserPressKey, browserPressKeyArgs{TabID: nav.TabID, Key: "Enter"})
	if keyRes.Result != "ok:press_key" {
		t.Fatalf("browser_press_key = %+v", keyRes)
	}
	evalRes := callProjectTool[browserEvalResult](t, mcpClient, toolBrowserEvaluate, browserEvaluateArgs{TabID: nav.TabID, Script: "document.title"})
	if evalRes.Result != "ok:evaluate" {
		t.Fatalf("browser_evaluate = %+v", evalRes)
	}
	consRes := callProjectTool[browserConsoleResult](t, mcpClient, toolBrowserConsoleMessages, browserConsoleArgs{TabID: nav.TabID, Level: "error"})
	if len(consRes.Messages) != 1 || consRes.Messages[0].Text != "boom" {
		t.Fatalf("browser_console_messages = %+v", consRes)
	}
	tabsRes := callProjectTool[browserTabResult](t, mcpClient, toolBrowserTabs, browserTabsArgs{Action: "list"})
	if len(tabsRes.Tabs) != 1 {
		t.Fatalf("browser_tabs = %+v", tabsRes)
	}

	// 3. Screenshot must return an ImageContent with PNG bytes.
	shotRes, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      toolBrowserScreenshot,
		Arguments: browserScreenshotArgs{TabID: nav.TabID},
	})
	if err != nil || shotRes == nil || shotRes.IsError {
		t.Fatalf("browser_screenshot failed: res=%+v err=%v", shotRes, err)
	}
	var gotImage bool
	for _, c := range shotRes.Content {
		if ic, ok := c.(*sdk.ImageContent); ok {
			if ic.MIMEType != "image/png" || !bytes.Equal(ic.Data, pngBuf.Bytes()) {
				t.Fatalf("unexpected ImageContent: mime=%q len=%d", ic.MIMEType, len(ic.Data))
			}
			gotImage = true
		}
	}
	if !gotImage {
		t.Fatalf("browser_screenshot did not return ImageContent: %+v", shotRes.Content)
	}

	// Verify daemon stamped caller's verified session_id & origin_node on every request.
	mu.Lock()
	defer mu.Unlock()
	for _, r := range seenReqs {
		if r.SessionID != parent.ID() || r.OriginNode != d.config().NodeID {
			t.Fatalf("daemon failed to stamp caller identity: got session=%q node=%q, want session=%q node=%q",
				r.SessionID, r.OriginNode, parent.ID(), d.config().NodeID)
		}
	}

	// 4. show_ui accepts embedded {kind: "browser"} and rejects file:// URLs.
	uiOut := callProjectTool[showUIResult](t, mcpClient, toolShowUI, showUIArgs{
		ID:    "preview",
		Title: "Live Preview",
		Tree: map[string]any{
			"kind": "column",
			"children": []any{
				map[string]any{"kind": "text", "text": "Embedded preview"},
				map[string]any{"kind": "browser", "key": "b1", "url": "http://localhost:3000", "tabId": nav.TabID, "height": 420},
			},
		},
	})
	if uiOut.ID != "preview" {
		t.Fatalf("show_ui(browser) = %+v", uiOut)
	}
	badUI, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name: toolShowUI,
		Arguments: showUIArgs{
			ID:   "bad",
			Tree: map[string]any{"kind": "browser", "url": "file:///etc/passwd"},
		},
	})
	if err == nil && (badUI == nil || !badUI.IsError) {
		t.Fatalf("show_ui accepted file:// browser node: %+v", badUI)
	}
}
