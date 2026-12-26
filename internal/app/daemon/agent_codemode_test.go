package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/qngg/typescript"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codemode"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestAgentToolSpecParity(t *testing.T) {
	seenOps := make(map[string]bool, len(agentToolRegistry))
	seenTools := make(map[string]bool, len(agentToolRegistry))
	var registryTools []string

	for _, spec := range agentToolRegistry {
		op := spec.op()
		if spec.Namespace == "" || spec.Method == "" {
			t.Fatalf("invalid empty namespace/method in spec: %+v", spec)
		}
		if seenOps[op] {
			t.Fatalf("duplicate Code Mode op %q in agentToolRegistry", op)
		}
		seenOps[op] = true
		if spec.Invoke == nil {
			t.Fatalf("spec %q missing Invoke handler", op)
		}
		if spec.ToolName != "" {
			if seenTools[spec.ToolName] {
				t.Fatalf("duplicate discrete MCP tool name %q", spec.ToolName)
			}
			seenTools[spec.ToolName] = true
			if spec.RegisterMCP == nil {
				t.Fatalf("spec %q has ToolName %q but nil RegisterMCP", op, spec.ToolName)
			}
			registryTools = append(registryTools, spec.ToolName)
		}
	}

	wantTools := slices.Clone(agentMCPAllToolNames)
	slices.Sort(wantTools)
	slices.Sort(registryTools)
	if !slices.Equal(registryTools, wantTools) {
		t.Fatalf("agentToolRegistry discrete tools mismatch:\ngot:  %v\nwant: %v", registryTools, wantTools)
	}

	// Verify generated TypeScript declarations for the complete registry parse
	// cleanly with qngg/typescript in both overview and full detail modes.
	allMethods := make([]codemode.MethodSpec, 0, len(agentToolRegistry))
	for _, spec := range agentToolRegistry {
		allMethods = append(allMethods, spec.methodSpec())
	}
	self := codemode.SelfInfo{
		SessionID:  "s-parity",
		ProjectID:  "/tmp/proj",
		ProjectDir: "/tmp/proj",
		AgentID:    "claude",
	}
	overview := codemode.RenderAPI(allMethods, self, codemode.SearchOptions{Detail: "overview"})
	full := codemode.RenderAPI(allMethods, self, codemode.SearchOptions{Detail: "full"})
	if overview.MethodCount != len(allMethods) || full.MethodCount != len(allMethods) {
		t.Fatalf("unexpected method counts: overview=%d full=%d want=%d", overview.MethodCount, full.MethodCount, len(allMethods))
	}
	if len(overview.Declarations) >= len(full.Declarations) {
		t.Fatalf("expected overview (%d bytes) to be smaller than full (%d bytes)", len(overview.Declarations), len(full.Declarations))
	}
	for name, dts := range map[string]string{"overview": overview.Declarations, "full": full.Declarations} {
		if _, err := typescript.Transpile("mako.ts", dts); err != nil {
			t.Fatalf("%s .d.ts failed TypeScript transpile: %v\n%s", name, err, dts)
		}
	}
}

func TestAgentCodeModeLiveSwitchingAndPrecedence(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	mcpClient := projectMCPClient(t, d, parent)

	listNames := func() []string {
		t.Helper()
		res, err := mcpClient.ListTools(context.Background(), &sdk.ListToolsParams{})
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		names := make([]string, len(res.Tools))
		for i, tl := range res.Tools {
			names[i] = tl.Name
		}
		slices.Sort(names)
		return names
	}

	// 1. Default mode ("tools"): exact discrete tools, no Code Mode tools.
	got := listNames()
	if len(got) != len(agentMCPToolNames) {
		t.Fatalf("default mode tools = %d, want %d (%v)", len(got), len(agentMCPToolNames), got)
	}
	if slices.Contains(got, toolSearchMakoAPI) || slices.Contains(got, toolRunMakoScript) {
		t.Fatalf("default tools mode should not expose Code Mode tools: %v", got)
	}

	// 2. Switch live to "hybrid": discrete + Code Mode tools.
	_ = d.updateConfigFile(func(c *config.Config) { c.AgentMCPMode = agentspec.MCPModeHybrid })
	d.syncProjectAgents()
	got = listNames()
	if len(got) != len(agentMCPToolNames)+len(agentCodeModeToolNames) {
		t.Fatalf("hybrid mode tools = %d, want %d", len(got), len(agentMCPToolNames)+len(agentCodeModeToolNames))
	}
	if !slices.Contains(got, toolSearchMakoAPI) || !slices.Contains(got, toolRunMakoScript) {
		t.Fatalf("hybrid mode missing Code Mode tools: %v", got)
	}

	// 3. Switch live to "code": ONLY search_mako_api + run_mako_script.
	_ = d.updateConfigFile(func(c *config.Config) { c.AgentMCPMode = agentspec.MCPModeCode })
	d.syncProjectAgents()
	got = listNames()
	wantCode := slices.Clone(agentCodeModeToolNames)
	slices.Sort(wantCode)
	if !slices.Equal(got, wantCode) {
		t.Fatalf("code mode tools = %v, want %v", got, wantCode)
	}

	// Verify Code Mode instructions are compact, reference Code Mode methods
	// (never leaking discrete tool names), and include mako-project CLI guidance.
	d.projectAgents.mu.Lock()
	peer := d.projectAgents.peers[parent.ID()]
	d.projectAgents.mu.Unlock()
	codeInstr := d.agentInstructions(peer)
	for _, want := range []string{"search_mako_api", "run_mako_script", "mako.agents.watch", "mako.messages.read", "mako-project", "mako.sleep", "mako.waitFor", "check that no other agent has it: call `mako.agents.list`, and `mako.agents.read`", "unless the user or your parent gave you that work"} {
		if !strings.Contains(codeInstr, want) {
			t.Fatalf("code mode instructions missing %q: %q", want, codeInstr)
		}
	}
	for _, forbid := range []string{"rename_session", "watch_agent", "read_messages", "list_agents", "read_agent"} {
		if strings.Contains(codeInstr, forbid) {
			t.Fatalf("code mode instructions leaked discrete tool name %q: %q", forbid, codeInstr)
		}
	}

	// Verify Code Mode tool descriptions omit VM implementation jargon and guide multi-step pipelines.
	listed, err := mcpClient.ListTools(context.Background(), &sdk.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tl := range listed.Tools {
		for _, jargon := range []string{"QuickJS", "WebAssembly", "short-lived"} {
			if strings.Contains(tl.Description, jargon) {
				t.Fatalf("tool %s description contains unnecessary VM jargon %q: %q", tl.Name, jargon, tl.Description)
			}
		}
		if tl.Name == toolRunMakoScript {
			if !strings.Contains(tl.Description, "mako.waitFor()") || !strings.Contains(tl.Description, "multi-step") {
				t.Fatalf("run_mako_script description should guide multi-step pipelines: %q", tl.Description)
			}
		}
	}

	// 4. Per-agent override takes precedence over global config.
	agentName := parent.Info().GetAgent()
	_ = d.updateConfigFile(func(c *config.Config) {
		if c.Agents == nil {
			c.Agents = map[string]agentspec.Agent{}
		}
		a := c.Agents[agentName]
		a.MCPMode = agentspec.MCPModeTools
		c.Agents[agentName] = a
	})
	d.syncProjectAgents()
	got = listNames()
	if len(got) != len(agentMCPToolNames) {
		t.Fatalf("per-agent tools override = %d tools, want %d", len(got), len(agentMCPToolNames))
	}

	// 5. Switch back to global code mode by clearing per-agent override, then verify
	// disabling MCP removes Code Mode tools as well.
	_ = d.updateConfigFile(func(c *config.Config) {
		a := c.Agents[agentName]
		a.MCPMode = ""
		c.Agents[agentName] = a
	})
	d.syncProjectAgents()
	if got := listNames(); !slices.Equal(got, wantCode) {
		t.Fatalf("restored code mode tools = %v, want %v", got, wantCode)
	}
}

func TestAgentCodeModeEndToEndAndMultimodalScreenshot(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	_ = d.updateConfigFile(func(c *config.Config) { c.AgentMCPMode = agentspec.MCPModeCode })
	d.syncProjectAgents()
	mcpClient := projectMCPClient(t, d, parent)

	// 1. Discover API via search_mako_api.
	searchRes := callProjectTool[codemode.SearchResult](t, mcpClient, toolSearchMakoAPI, searchMakoAPIArgs{
		Namespace: "agents",
		Detail:    "full",
	})
	if searchRes.MethodCount < 6 || !strings.Contains(searchRes.Declarations, "function list(") {
		t.Fatalf("unexpected search_mako_api result: %+v", searchRes)
	}

	// 2. Register mock desktop GUI client to answer browser.screenshot with a valid PNG.
	uiStream := openTestDaemonStream(t, d, false)
	_, err := transport.Call[*protocol.ClientActionRegistered](uiStream, protocol.TypeWatchClientActions, &protocol.WatchClientActions{
		Client: &protocol.ConnectedClientInfo{
			ClientId:        "codemode-gui",
			ClientName:      "mako-gui",
			Kind:            protocol.ClientKindDesktop,
			ActiveSessionId: parent.ID(),
		},
	})
	if err != nil {
		t.Fatalf("WatchClientActions: %v", err)
	}

	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 42, G: 84, B: 126, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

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
			var br protocol.BrowserActionRequest
			if len(req.GetArgs()) > 0 {
				_ = json.Unmarshal([]byte(req.GetArgs()[0]), &br)
			}
			var rep protocol.BrowserActionResponse
			if br.Op == "screenshot" {
				rep = protocol.BrowserActionResponse{
					TabID:       "web\x00cm1",
					URL:         "http://localhost:3000/dashboard",
					Title:       "Dashboard",
					ImageBase64: pngB64,
					Width:       2,
					Height:      2,
				}
			}
			payload, _ := json.Marshal(rep)
			_ = uiStream.Send(protocol.TypeClientActionReply, "", &protocol.ClientActionReply{
				RequestId: req.GetRequestId(),
				Ok:        true,
				Message:   string(payload),
			})
		}
	}()

	// 3. Execute a multi-step TypeScript script combining agents.list, layout.blocks,
	// ui.show/close, and browser.screenshot in ONE MCP tool turn.
	script := `
		const [agents, blocks] = await Promise.all([
			mako.agents.list(),
			mako.layout.blocks(),
		]);
		const shown = await mako.ui.show({
			title: "Code Mode Test",
			tree: { kind: "text", text: "hello" },
		});
		await mako.ui.close({ id: shown.id });
		const shot = await mako.browser.screenshot({});
		console.log("captured", shot.__mako_image_id, shot.bytes);
		return {
			self: mako.self.session_id,
			agentCount: agents.agents.length,
			blockCount: blocks.blocks.length,
			uiBlock: shown.block,
			screenshot: shot,
		};
	`
	rawRes, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name:      toolRunMakoScript,
		Arguments: runMakoScriptArgs{Code: script},
	})
	if err != nil {
		t.Fatalf("CallTool(run_mako_script): %v", err)
	}
	if rawRes.IsError {
		t.Fatalf("run_mako_script failed: %+v", rawRes.Content)
	}
	if len(rawRes.Content) != 2 {
		t.Fatalf("expected 2 content blocks (text JSON + promoted PNG image), got %d", len(rawRes.Content))
	}
	tc, ok := rawRes.Content[0].(*sdk.TextContent)
	if !ok {
		t.Fatalf("content[0] is %T, want *sdk.TextContent", rawRes.Content[0])
	}
	var runOut codemode.RunResult
	if err := json.Unmarshal([]byte(tc.Text), &runOut); err != nil {
		t.Fatalf("unmarshal RunResult: %v (raw=%s)", err, tc.Text)
	}
	if !runOut.OK || runOut.HostCalls != 5 {
		t.Fatalf("unexpected RunResult: ok=%v hostCalls=%d err=%+v", runOut.OK, runOut.HostCalls, runOut.Error)
	}
	if len(runOut.Logs) != 1 || !strings.Contains(runOut.Logs[0], "img_1") {
		t.Fatalf("unexpected script logs: %#v", runOut.Logs)
	}
	var val struct {
		Self       string `json:"self"`
		AgentCount int    `json:"agentCount"`
		UIBlock    string `json:"uiBlock"`
		Screenshot struct {
			ID    string `json:"__mako_image_id"`
			Bytes int    `json:"bytes"`
			Title string `json:"title"`
		} `json:"screenshot"`
	}
	if err := json.Unmarshal(runOut.Value, &val); err != nil {
		t.Fatalf("unmarshal value: %v", err)
	}
	if val.Self != parent.ID() || val.AgentCount < 1 || val.UIBlock == "" {
		t.Fatalf("unexpected script value: %+v", val)
	}
	if val.Screenshot.ID != "img_1" || val.Screenshot.Bytes != len(pngBytes) || val.Screenshot.Title != "Dashboard" {
		t.Fatalf("unexpected screenshot handle in JS: %+v", val.Screenshot)
	}

	ic, ok := rawRes.Content[1].(*sdk.ImageContent)
	if !ok {
		t.Fatalf("content[1] is %T, want *sdk.ImageContent", rawRes.Content[1])
	}
	if ic.MIMEType != "image/png" || !bytes.Equal(ic.Data, pngBytes) {
		t.Fatalf("promoted image mismatch: mime=%q len=%d want=%d", ic.MIMEType, len(ic.Data), len(pngBytes))
	}
}

func TestAgentCodeModeSecurityMatrix(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	_ = d.updateConfigFile(func(c *config.Config) {
		c.AgentMCPMode = agentspec.MCPModeCode
		c.AutoNameSessions = false
	})
	// Mark parent session as sandboxed.
	sandboxSession(d, parent.ID())
	if peer := d.projectAgents.peer(parent.ID()); peer != nil {
		d.projectAgents.mu.Lock()
		peer.execRef = sessionstore.ExecRef{}
		d.projectAgents.mu.Unlock()
	}
	d.syncProjectAgents()
	mcpClient := projectMCPClient(t, d, parent)

	// 1. search_mako_api MUST omit browser, clients, plugins, and agents.rename for sandboxed session.
	apiRes := callProjectTool[codemode.SearchResult](t, mcpClient, toolSearchMakoAPI, searchMakoAPIArgs{Detail: "full"})
	for _, forbidden := range []string{"namespace browser", "namespace clients", "namespace plugins", "function rename("} {
		if strings.Contains(apiRes.Declarations, forbidden) {
			t.Fatalf("sandboxed search_mako_api leaked %q:\n%s", forbidden, apiRes.Declarations)
		}
	}

	// 2. Inside JS, mako.self.sandboxed is true, and forbidden namespaces are absent.
	res, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{Code: `
			return {
				sandboxed: mako.self.sandboxed,
				hasBrowser: typeof (mako as any).browser !== "undefined",
				hasClients: typeof (mako as any).clients !== "undefined",
				hasPlugins: typeof (mako as any).plugins !== "undefined",
				hasRename: typeof (mako.agents as any).rename !== "undefined",
			};
		`},
	})
	if err != nil || res.IsError {
		t.Fatalf("sandbox probe script failed: err=%v res=%+v", err, res)
	}
	var runOut codemode.RunResult
	_ = json.Unmarshal([]byte(res.Content[0].(*sdk.TextContent).Text), &runOut)
	var flags map[string]bool
	_ = json.Unmarshal(runOut.Value, &flags)
	if !flags["sandboxed"] || flags["hasBrowser"] || flags["hasClients"] || flags["hasPlugins"] || flags["hasRename"] {
		t.Fatalf("unexpected sandboxed namespace flags: %+v", flags)
	}

	// 3. Sandboxed spawn with worktree=true must fail with permission_denied (errSandboxWorktree).
	wtRes, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{Code: `
			await mako.agents.spawn({ prompt: "escape", worktree: true });
		`},
	})
	if err != nil {
		t.Fatalf("CallTool worktree: %v", err)
	}
	if !wtRes.IsError {
		t.Fatalf("expected sandboxed worktree spawn to fail: %+v", wtRes.Content)
	}
	var wtOut codemode.RunResult
	_ = json.Unmarshal([]byte(wtRes.Content[0].(*sdk.TextContent).Text), &wtOut)
	if wtOut.Error == nil || wtOut.Error.Kind != codemode.ErrPermissionDeniedKind {
		t.Fatalf("expected permission_denied for sandboxed worktree spawn, got: %+v", wtOut.Error)
	}

	// 4. Enabling auto_name_sessions dynamically exposes mako.agents.rename!
	_ = d.updateConfigFile(func(c *config.Config) { c.AutoNameSessions = true })
	d.syncProjectAgents()
	apiRes2 := callProjectTool[codemode.SearchResult](t, mcpClient, toolSearchMakoAPI, searchMakoAPIArgs{
		Namespace: "agents",
		Detail:    "overview",
	})
	if !strings.Contains(apiRes2.Declarations, "function rename(") {
		t.Fatalf("expected agents.rename exposed after enabling auto_name_sessions:\n%s", apiRes2.Declarations)
	}
	renRes, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{Code: `
			return await mako.agents.rename({ name: "Code Mode Security Check" });
		`},
	})
	if err != nil || renRes.IsError {
		t.Fatalf("expected mako.agents.rename to succeed: err=%v res=%+v", err, renRes)
	}

	// 5. secrets.request without an open secret-capable window refuses cleanly without leaking anything.
	secRes, err := mcpClient.CallTool(context.Background(), &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{Code: `
			return await mako.secrets.request({ name: "API key" });
		`},
	})
	if err != nil || !secRes.IsError {
		t.Fatalf("expected secrets.request without window to fail cleanly: err=%v res=%+v", err, secRes)
	}
}

func TestAgentCodeModeProfilePrecedence(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	ctx := context.Background()
	dir := parent.Info().GetProject()
	agentName := parent.Info().GetAgent()

	// Start a session with an explicit profile so we can test profile > agent > global precedence.
	_, cleanup := d.projectAgents.server(ctx, "", "prof-sess", "")
	t.Cleanup(cleanup)
	profSess, err := session.Start(session.Spec{
		ID:      "prof-sess",
		NodeID:  d.config().NodeID,
		Agent:   agentName,
		Profile: "coder",
		Project: dir,
		Command: []string{"sh", "-c", "sleep 30"},
		Cols:    40,
		Rows:    6,
	})
	if err != nil {
		t.Fatalf("session.Start: %v", err)
	}
	t.Cleanup(func() { profSess.Close() })
	d.sessions.add(profSess)
	seedTestRecord(t, d, sessionstore.Record{
		ID: "prof-sess",
		Def: sessionstore.Definition{
			NodeID:  d.config().NodeID,
			Agent:   agentName,
			Profile: "coder",
		},
		Place: sessionstore.Place{Project: dir},
	})
	peer := d.projectAgents.activate(profSess)
	if peer == nil {
		t.Fatal("activate prof-sess returned nil")
	}

	// Global=tools, Agent=hybrid, Profile=code -> effective must be code.
	_ = d.updateConfigFile(func(c *config.Config) {
		c.AgentMCPMode = agentspec.MCPModeTools
		if c.Agents == nil {
			c.Agents = map[string]agentspec.Agent{}
		}
		a := c.Agents[agentName]
		a.MCPMode = agentspec.MCPModeHybrid
		a.Profiles = []agentspec.Profile{{Name: "coder", MCPMode: agentspec.MCPModeCode}}
		c.Agents[agentName] = a
	})
	if got := d.sessionMCPMode(peer); got != agentspec.MCPModeCode {
		t.Fatalf("profile override = %q, want %q", got, agentspec.MCPModeCode)
	}

	// Clear profile override -> inherits Agent=hybrid.
	_ = d.updateConfigFile(func(c *config.Config) {
		a := c.Agents[agentName]
		a.Profiles = []agentspec.Profile{{Name: "coder", MCPMode: ""}}
		c.Agents[agentName] = a
	})
	if got := d.sessionMCPMode(peer); got != agentspec.MCPModeHybrid {
		t.Fatalf("agent fallback = %q, want %q", got, agentspec.MCPModeHybrid)
	}

	// Clear agent override -> inherits Global=tools.
	_ = d.updateConfigFile(func(c *config.Config) {
		a := c.Agents[agentName]
		a.MCPMode = ""
		c.Agents[agentName] = a
	})
	if got := d.sessionMCPMode(peer); got != agentspec.MCPModeTools {
		t.Fatalf("global fallback = %q, want %q", got, agentspec.MCPModeTools)
	}
}

func TestAgentCodeModePluginBridge(t *testing.T) {
	d := meshDaemon(t, "a")
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_ = d.updateConfigFile(func(cfg *config.Config) {
		cfg.AgentMCPMode = agentspec.MCPModeCode
	})
	dir := t.TempDir()
	writePlugin(t, d, "cmplug", map[string]string{
		"plugin.toml": `id = "cmplug"
version = "1.0.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = []

[[contributes.tool]]
id = "greet"
description = "Return a greeting"
scope = "global"
[contributes.tool.params]
who = { type = "string" }
`,
		"main.js": `export default {
  activate(m) {
    m.tools.register("greet", (args) => ({ greeting: "hello " + (args && args.who ? args.who : "world") }));
  },
};`,
	})

	waitFor(t, "cmplug ready", func() bool {
		list, err := c.Plugins(ctx)
		p := findPlugin(list.GetPlugins(), "cmplug")
		return err == nil && p != nil && p.GetState() == protocol.PluginReady
	})

	_, cleanup := d.projectAgents.server(ctx, "", "plug-sess", "")
	t.Cleanup(cleanup)
	s, err := session.Start(session.Spec{
		ID: "plug-sess", NodeID: d.config().NodeID, Agent: "claude", Project: dir,
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "plug-sess",
		Def:   sessionstore.Definition{NodeID: d.config().NodeID, Agent: "claude"},
		Place: sessionstore.Place{Project: dir},
	})
	peer := d.projectAgents.activate(s)
	if peer == nil {
		t.Fatal("activate plug-sess returned nil")
	}

	srv, _ := d.newProjectAgentServer(peer, d.agentMCPSnapshot(), true)
	ct, st := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cli := sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "1"}, nil)
	mcpClient, err := cli.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mcpClient.Close() })

	// Call mako.plugins.list() and mako.plugins.call() in one Code Mode script.
	rawRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{Code: `
			const listed = await mako.plugins.list({ plugin_id: "cmplug" });
			const out = await mako.plugins.call({
				plugin_id: "cmplug",
				tool_id: "greet",
				args: { who: "mako" },
			});
			return { count: listed.tools.length, out };
		`},
	})
	if err != nil || rawRes.IsError {
		t.Fatalf("mako.plugins bridge failed: err=%v res=%+v", err, rawRes)
	}
	var runOut codemode.RunResult
	if err := json.Unmarshal([]byte(rawRes.Content[0].(*sdk.TextContent).Text), &runOut); err != nil {
		t.Fatalf("unmarshal RunResult: %v", err)
	}
	var val struct {
		Count int `json:"count"`
		Out   struct {
			Greeting string `json:"greeting"`
		} `json:"out"`
	}
	if err := json.Unmarshal(runOut.Value, &val); err != nil {
		t.Fatalf("unmarshal value: %v (raw=%s)", err, string(runOut.Value))
	}
	if val.Count != 1 || val.Out.Greeting != "hello mako" {
		t.Fatalf("unexpected plugin bridge result: %+v", val)
	}
}

func TestAgentCodeModeRunScriptFileAndSecurity(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	_ = d.updateConfigFile(func(c *config.Config) { c.AgentMCPMode = agentspec.MCPModeCode })
	d.syncProjectAgents()
	mcpClient := projectMCPClient(t, d, parent)
	ctx := context.Background()

	projectDir := parent.Info().GetProject()
	scriptsDir := filepath.Join(projectDir, "scripts")
	if err := os.MkdirAll(scriptsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Valid TypeScript file executed by relative path with mako.args.
	tsPath := filepath.Join(scriptsDir, "workflow.ts")
	tsBody := `
		async function countAgents(label: string) {
			const res = await mako.agents.list();
			return { label, count: res.agents.length, self: mako.self.session_id };
		}
		return await countAgents(String(mako.args.label));
	`
	if err := os.WriteFile(tsPath, []byte(tsBody), 0o644); err != nil {
		t.Fatal(err)
	}
	rawRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{
			File: "scripts/workflow.ts",
			Args: map[string]any{"label": "from-file"},
		},
	})
	if err != nil || rawRes.IsError {
		t.Fatalf("run_mako_script(file) failed: err=%v res=%+v", err, rawRes)
	}
	var runOut codemode.RunResult
	if err := json.Unmarshal([]byte(rawRes.Content[0].(*sdk.TextContent).Text), &runOut); err != nil {
		t.Fatalf("unmarshal RunResult: %v", err)
	}
	var out struct {
		Label string `json:"label"`
		Count int    `json:"count"`
		Self  string `json:"self"`
	}
	if err := json.Unmarshal(runOut.Value, &out); err != nil {
		t.Fatalf("unmarshal file output: %v (%s)", err, string(runOut.Value))
	}
	if out.Label != "from-file" || out.Count < 1 || out.Self != parent.ID() {
		t.Fatalf("unexpected script file output: %+v", out)
	}

	// 2. Valid .js file executed by absolute path inside projectDir.
	jsPath := filepath.Join(scriptsDir, "abs.js")
	if err := os.WriteFile(jsPath, []byte(`return { ok: true, n: mako.args.n };`), 0o644); err != nil {
		t.Fatal(err)
	}
	absRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{
			File: jsPath,
			Args: map[string]any{"n": 7},
		},
	})
	if err != nil || absRes.IsError {
		t.Fatalf("absolute project script failed: err=%v res=%+v", err, absRes)
	}

	// 3. Multi-namespace search_mako_api ("agents,messages").
	searchRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolSearchMakoAPI,
		Arguments: searchMakoAPIArgs{
			Namespace: "agents,messages",
			Detail:    "overview",
		},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("multi-namespace search_mako_api failed: err=%v res=%+v", err, searchRes)
	}
	var apiOut codemode.SearchResult
	if err := json.Unmarshal([]byte(searchRes.Content[0].(*sdk.TextContent).Text), &apiOut); err != nil {
		t.Fatalf("unmarshal SearchResult: %v", err)
	}
	if !strings.Contains(apiOut.Declarations, "namespace agents") || !strings.Contains(apiOut.Declarations, "namespace messages") || strings.Contains(apiOut.Declarations, "namespace browser") {
		t.Fatalf("unexpected multi-namespace declarations:\n%s", apiOut.Declarations)
	}

	// 4. Security & validation negative cases.
	outsideDir := t.TempDir()
	outsideScript := filepath.Join(outsideDir, "escape.ts")
	if err := os.WriteFile(outsideScript, []byte(`return "escaped";`), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkOutside := filepath.Join(scriptsDir, "link_outside.ts")
	if err := os.Symlink(outsideScript, symlinkOutside); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(projectDir, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET=topsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkEnv := filepath.Join(scriptsDir, "sneaky.ts")
	if err := os.Symlink(envFile, symlinkEnv); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(scriptsDir, "huge.ts")
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("a"), codemode.DefaultMaxCodeBytes+16), 0o644); err != nil {
		t.Fatal(err)
	}

	expectRejected := func(name string, args runMakoScriptArgs) {
		t.Helper()
		res, callErr := mcpClient.CallTool(ctx, &sdk.CallToolParams{
			Name:      toolRunMakoScript,
			Arguments: args,
		})
		if callErr == nil && (res == nil || !res.IsError) {
			t.Fatalf("%s: expected rejection, got ok res=%+v", name, res)
		}
	}
	expectRejected("both code and file", runMakoScriptArgs{Code: "return 1;", File: "scripts/workflow.ts"})
	expectRejected("neither code nor file", runMakoScriptArgs{})
	expectRejected("parent traversal", runMakoScriptArgs{File: "../escape.ts"})
	expectRejected("absolute outside project", runMakoScriptArgs{File: outsideScript})
	expectRejected("symlink outside project", runMakoScriptArgs{File: "scripts/link_outside.ts"})
	expectRejected("non-script extension .env", runMakoScriptArgs{File: ".env"})
	expectRejected("symlink to .env", runMakoScriptArgs{File: "scripts/sneaky.ts"})
	expectRejected("oversized script", runMakoScriptArgs{File: "scripts/huge.ts"})
}

func TestCodeModeFSGrepCachedExplorationAndSandbox(t *testing.T) {
	d, parent := projectMCPDaemon(t)
	defer d.closeCodeSearch()
	_ = d.updateConfigFile(func(c *config.Config) { c.AgentMCPMode = agentspec.MCPModeCode })
	d.syncProjectAgents()
	mcpClient := projectMCPClient(t, d, parent)
	ctx := context.Background()

	projectDir := parent.Info().GetProject()
	pkgDir := filepath.Join(projectDir, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "alpha.go"), []byte("package pkg\n\n// TODO: cached grep target\nfunc Alpha() string { return \"alpha\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "notes.md"), []byte("# Notes\nTODO: markdown note\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. search_mako_api advertises mako.fs.grep with full TypeScript types.
	apiRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolSearchMakoAPI,
		Arguments: searchMakoAPIArgs{
			Namespace: "fs",
			Detail:    "full",
		},
	})
	if err != nil || apiRes.IsError {
		t.Fatalf("search_mako_api(fs) failed: err=%v res=%+v", err, apiRes)
	}
	var searchOut codemode.SearchResult
	if err := json.Unmarshal([]byte(apiRes.Content[0].(*sdk.TextContent).Text), &searchOut); err != nil {
		t.Fatalf("unmarshal SearchResult: %v", err)
	}
	if searchOut.MethodCount != 1 || !strings.Contains(searchOut.Declarations, "function grep(") || !strings.Contains(searchOut.Declarations, "cached: boolean") {
		t.Fatalf("unexpected fs declarations:\n%s", searchOut.Declarations)
	}

	// 2. Multi-step Code Mode script calls mako.fs.grep with types + files_only and gets cached hits.
	rawRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{
			Code: `
				const goHits = await mako.fs.grep({ pattern: "TODO", types: ["go"], context: 1 });
				const allFiles = await mako.fs.grep({ pattern: "TODO", files_only: true });
				return {
					goCount: goHits.count,
					goPath: goHits.matches[0]?.path,
					goLine: goHits.matches[0]?.line,
					goAfter: goHits.matches[0]?.after?.length ?? 0,
					goCached: goHits.cached,
					allFiles: allFiles.files,
					allCached: allFiles.cached,
				};
			`,
		},
	})
	if err != nil || rawRes.IsError {
		t.Fatalf("run_mako_script(fs.grep) failed: err=%v res=%+v", err, rawRes)
	}
	var runOut codemode.RunResult
	if err := json.Unmarshal([]byte(rawRes.Content[0].(*sdk.TextContent).Text), &runOut); err != nil {
		t.Fatalf("unmarshal RunResult: %v", err)
	}
	var out struct {
		GoCount   int      `json:"goCount"`
		GoPath    string   `json:"goPath"`
		GoLine    int      `json:"goLine"`
		GoAfter   int      `json:"goAfter"`
		GoCached  bool     `json:"goCached"`
		AllFiles  []string `json:"allFiles"`
		AllCached bool     `json:"allCached"`
	}
	if err := json.Unmarshal(runOut.Value, &out); err != nil {
		t.Fatalf("unmarshal fs.grep output: %v (%s)", err, string(runOut.Value))
	}
	if out.GoCount != 1 || out.GoPath != "pkg/alpha.go" || out.GoLine != 3 || out.GoAfter != 1 || !out.GoCached || !out.AllCached ||
		!slices.Equal(out.AllFiles, []string{"pkg/alpha.go", "pkg/notes.md"}) {
		t.Fatalf("unexpected mako.fs.grep result: %+v", out)
	}

	// 3. Sandbox escape path is rejected cleanly with permission_denied.
	escRes, err := mcpClient.CallTool(ctx, &sdk.CallToolParams{
		Name: toolRunMakoScript,
		Arguments: runMakoScriptArgs{
			Code: `return await mako.fs.grep({ pattern: "root", paths: ["../"] });`,
		},
	})
	if err != nil {
		t.Fatalf("unexpected transport error on escape test: %v", err)
	}
	if !escRes.IsError {
		t.Fatalf("expected sandbox escape error, got ok: %+v", escRes)
	}
	var escOut codemode.RunResult
	if err := json.Unmarshal([]byte(escRes.Content[0].(*sdk.TextContent).Text), &escOut); err != nil {
		t.Fatalf("unmarshal escape RunResult: %v", err)
	}
	if escOut.Error == nil || escOut.Error.Kind != codemode.ErrPermissionDeniedKind {
		t.Fatalf("escape error = %+v, want ErrPermissionDeniedKind", escOut.Error)
	}
}
