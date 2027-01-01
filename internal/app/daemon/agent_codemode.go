package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent/codemode"
	"github.com/ironpark/mako/internal/dev/codesearch"
	"github.com/ironpark/mako/internal/plugin"
)

const (
	toolSearchMakoAPI = "search_mako_api"
	toolRunMakoScript = "run_mako_script"
)

var agentCodeModeToolNames = []string{
	toolSearchMakoAPI,
	toolRunMakoScript,
}

type searchMakoAPIArgs struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"Optional namespace filter, single or comma-separated (e.g. 'browser' or 'browser,ui')."`
	Query     string `json:"query,omitempty" jsonschema:"Optional substring filter matching operation names, descriptions, or field names."`
	Detail    string `json:"detail,omitempty" jsonschema:"Response detail level: 'overview' (default, compact namespace + method index) or 'full' (complete TypeScript interfaces and JSDoc)."`
}

type runMakoScriptArgs struct {
	Code      string         `json:"code,omitempty" jsonschema:"Inline JavaScript/TypeScript body executed inside an async function with top-level await and global mako.*. Supports helper functions, classes, TS types, loops, try/catch, Promise.all, mako.sleep/waitFor/retry/map, and return. Mutually exclusive with file."`
	File      string         `json:"file,omitempty" jsonschema:"Path to a .js, .mjs, .ts, or .mts script file inside the session's project directory (relative to project_dir or absolute within it). Executed with the same async mako.* environment. Mutually exclusive with code."`
	Args      map[string]any `json:"args,omitempty" jsonschema:"Optional JSON object exposed to the script as mako.args (useful when running a script file with parameters)."`
	TimeoutMs int            `json:"timeout_ms,omitempty" jsonschema:"Optional wall-clock timeout in milliseconds (default 30000, range 1000..180000)."`
}

type listPluginsArgs struct {
	PluginID string `json:"plugin_id,omitempty" jsonschema:"Optional plugin ID filter."`
}

type listPluginsResult struct {
	Tools []plugin.ContributedTool `json:"tools"`
}

type callPluginArgs struct {
	PluginID string         `json:"plugin_id" jsonschema:"Target plugin ID from mako.plugins.list()."`
	ToolID   string         `json:"tool_id" jsonschema:"Target tool ID from mako.plugins.list()."`
	Args     map[string]any `json:"args,omitempty" jsonschema:"Optional JSON object passed to the plugin tool."`
}

type browserScreenshotCodeResult struct {
	browserScreenshotMeta
	codemode.ImageHandle
}

// agentToolSpec is the single source of truth for every Mako built-in agent
// operation across discrete MCP tools, QuickJS Code Mode dispatch, and
// session-scoped TypeScript declarations (search_mako_api).
type agentToolSpec struct {
	Namespace         string
	Method            string
	ToolName          string // empty for Code Mode-only operations (e.g. plugins.*)
	Summary           string
	Notes             string
	ReadOnly          bool
	Approval          string
	DynamicDesc       bool
	Description       func(snap agentMCPSnapshot) string
	PermittedMCP      func(d *Daemon, peer *agentPeer) bool
	PermittedCodeMode func(d *Daemon, peer *agentPeer) bool
	ArgsType          reflect.Type
	ResultType        reflect.Type
	RegisterMCP       func(d *Daemon, srv *sdk.Server, peer *agentPeer, snap agentMCPSnapshot)
	Invoke            func(ctx context.Context, d *Daemon, peer *agentPeer, raw json.RawMessage) (codemode.CallResult, error)
}

func (s agentToolSpec) op() string {
	return s.Namespace + "." + s.Method
}

func (s agentToolSpec) allowedInMCP(d *Daemon, peer *agentPeer) bool {
	if s.ToolName == "" || s.RegisterMCP == nil {
		return false
	}
	if s.PermittedMCP == nil {
		return true
	}
	return s.PermittedMCP(d, peer)
}

func (s agentToolSpec) allowedInCodeMode(d *Daemon, peer *agentPeer) bool {
	if s.PermittedCodeMode == nil {
		return true
	}
	return s.PermittedCodeMode(d, peer)
}

func (s agentToolSpec) methodSpec() codemode.MethodSpec {
	return codemode.MethodSpec{
		Namespace:  s.Namespace,
		Method:     s.Method,
		ToolName:   s.ToolName,
		Summary:    s.Summary,
		Notes:      s.Notes,
		ReadOnly:   s.ReadOnly,
		Approval:   s.Approval,
		ArgsType:   s.ArgsType,
		ResultType: s.ResultType,
	}
}

type toolSpecOpts struct {
	notes             string
	readOnly          bool
	approval          string
	dynamicDesc       bool
	desc              string
	descFn            func(snap agentMCPSnapshot) string
	permittedMCP      func(d *Daemon, peer *agentPeer) bool
	permittedCodeMode func(d *Daemon, peer *agentPeer) bool
}

var emptyStructType = reflect.TypeOf(struct{}{})

func makeAgentTool[In any, Out any](
	ns, method, toolName, summary string,
	opts toolSpecOpts,
	fn func(ctx context.Context, d *Daemon, peer *agentPeer, in In) (Out, error),
) agentToolSpec {
	inType := reflect.TypeOf((*In)(nil)).Elem()
	var argsType reflect.Type
	if inType != emptyStructType {
		argsType = inType
	}
	outType := reflect.TypeOf((*Out)(nil)).Elem()

	descFn := opts.descFn
	if descFn == nil {
		staticDesc := opts.desc
		if staticDesc == "" {
			staticDesc = summary
		}
		descFn = func(agentMCPSnapshot) string { return staticDesc }
	}

	var registerMCP func(d *Daemon, srv *sdk.Server, peer *agentPeer, snap agentMCPSnapshot)
	if toolName != "" {
		registerMCP = func(d *Daemon, srv *sdk.Server, peer *agentPeer, snap agentMCPSnapshot) {
			tool := &sdk.Tool{
				Name:        toolName,
				Description: descFn(snap),
			}
			if opts.readOnly {
				tool.Annotations = &sdk.ToolAnnotations{ReadOnlyHint: true}
			}
			sdk.AddTool(srv, tool, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
				out, err := fn(ctx, d, peer, in)
				return nil, out, err
			})
		}
	}

	return agentToolSpec{
		Namespace:         ns,
		Method:            method,
		ToolName:          toolName,
		Summary:           summary,
		Notes:             opts.notes,
		ReadOnly:          opts.readOnly,
		Approval:          opts.approval,
		DynamicDesc:       opts.dynamicDesc,
		Description:       descFn,
		PermittedMCP:      opts.permittedMCP,
		PermittedCodeMode: opts.permittedCodeMode,
		ArgsType:          argsType,
		ResultType:        outType,
		RegisterMCP:       registerMCP,
		Invoke: func(ctx context.Context, d *Daemon, peer *agentPeer, raw json.RawMessage) (codemode.CallResult, error) {
			var in In
			trimmed := strings.TrimSpace(string(raw))
			if trimmed != "" && trimmed != "null" && trimmed != "{}" {
				if err := json.Unmarshal(raw, &in); err != nil {
					return codemode.CallResult{}, fmt.Errorf("mako.%s.%s invalid arguments: %w", ns, method, err)
				}
			}
			out, err := fn(ctx, d, peer, in)
			if err != nil {
				return codemode.CallResult{}, err
			}
			return codemode.CallResult{JSON: out}, nil
		},
	}
}

func allowUnsandboxed(d *Daemon, peer *agentPeer) bool {
	return peer != nil && !d.sandboxed(peer.id)
}

func allowPlugins(d *Daemon, peer *agentPeer) bool {
	return peer != nil && d.plugins != nil && !d.sandboxed(peer.id)
}

func allowAutoName(d *Daemon, peer *agentPeer) bool {
	return peer != nil && d.sessionAutoNameEnabled(peer.id)
}

// agentToolRegistry defines all built-in Mako MCP tools and Code Mode host ops.
// Populated in init to avoid a package-level var initialization cycle through
// Daemon.syncPeerServerLocked.
var (
	agentToolRegistry []agentToolSpec
	agentToolByOp     map[string]agentToolSpec
)

func init() {
	agentToolRegistry = buildAgentToolRegistry()
	agentToolByOp = make(map[string]agentToolSpec, len(agentToolRegistry))
	for _, spec := range agentToolRegistry {
		agentToolByOp[spec.op()] = spec
	}
}

func buildAgentToolRegistry() []agentToolSpec {
	return []agentToolSpec{
		// --- agents ---
		makeAgentTool("agents", "list", "list_agents",
			"List active and saved agent sessions in this project across nodes, plus project nodes and local agent profiles.",
			toolSpecOpts{
				readOnly:    true,
				dynamicDesc: true,
				descFn:      func(snap agentMCPSnapshot) string { return snap.listAgentsDesc },
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in listAgentsArgs) (listAgentsResult, error) {
				return d.listProjectAgents(peer, in)
			},
		),
		makeAgentTool("agents", "profiles", "list_agent_profiles",
			"List spawnable agent configurations and profile presets on this node or another project node.",
			toolSpecOpts{
				readOnly:    true,
				dynamicDesc: true,
				descFn:      func(snap agentMCPSnapshot) string { return snap.listAgentProfilesDesc },
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in listAgentProfilesArgs) (listAgentProfilesResult, error) {
				return d.listAgentProfiles(peer, in)
			},
		),
		makeAgentTool("agents", "spawn", "spawn_agent",
			"Start a new Mako agent session in this project with a task, optionally in an isolated git worktree, on another node of the project, or, once the user allows it, in another project.",
			toolSpecOpts{
				dynamicDesc: true,
				descFn:      func(snap agentMCPSnapshot) string { return snap.spawnAgentDesc },
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in spawnAgentArgs) (agentSummary, error) {
				return d.spawnProjectAgent(ctx, peer, in)
			},
		),
		makeAgentTool("agents", "read", "read_agent",
			"Read an agent session's status, handoff history, and conversation turns read-only.",
			toolSpecOpts{
				readOnly: true,
				desc:     "Read an agent session of this project (including your own session ID after a mid-session agent handoff), on this node or another: its session state (status, what it waits on, branch, background tasks, subagents, context usage), handoff history, and conversation turns (latest N turns by default, or an explicit 1-based range via from_turn/to_turn to fetch older turns on demand across prior handoff segments). Instant and read-only: the agent is not disturbed. To learn when another agent's turn ends, use watch_agent instead of reading it repeatedly.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in readAgentArgs) (readAgentResult, error) {
				return d.readProjectAgent(ctx, peer, in)
			},
		),
		makeAgentTool("agents", "watch", "watch_agent",
			"Register a non-blocking one-shot notification when another agent's turn ends or terminal prints matching text.",
			toolSpecOpts{
				desc: "Register a non-blocking one-shot notification for another agent in this project: Mako pushes a note into your session when its current turn ends (until=turn, default) or when its terminal prints matching text (until=output, this node only), or early if it waits on the user or exits. Returns immediately—continue other work or end your turn to receive the notification.",
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in watchAgentArgs) (watchAgentResult, error) {
				return d.watchProjectAgent(peer, in)
			},
		),
		makeAgentTool("agents", "stop", "stop_agent",
			"Terminate and remove an agent session spawned directly by you, or stop one the user put in your team.",
			toolSpecOpts{
				desc: "Terminate and remove an agent session spawned directly by you, on this node or another node of this project. One the user put in your team is stopped and leaves the team, but stays the user's, as do the agents it started. Other project sessions cannot be stopped with this tool.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in stopAgentArgs) (stopAgentResult, error) {
				return d.stopProjectAgent(ctx, peer, in.SessionID)
			},
		),
		makeAgentTool("agents", "rename", toolRenameSession,
			"Name your own Mako session with a concise single-line task title when no custom user name is set.",
			toolSpecOpts{
				dynamicDesc:       true,
				desc:              "Name your own Mako session with a concise single-line task title (for example, 'Fix OAuth token refresh race') when the session has no custom user-assigned name. Never overwrites a name chosen explicitly by the user.",
				permittedMCP:      allowAutoName,
				permittedCodeMode: allowAutoName,
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in renameSessionArgs) (renameSessionResult, error) {
				return d.renameOwnSessionFromAgent(peer, in.Name)
			},
		),
		makeAgentTool("agents", "progress", toolReportProgress,
			"Tell how far your current job is and how long the rest will take; your row in the user's agent list shows both.",
			toolSpecOpts{
				desc: "Tell how far your current job is, for any job longer than about a minute. Your row in the user's agent list fills to done/total and counts down minutes_left. Call it with done=0 as you start on each new request, after each finished step, before anything slow, and with done equal to total only when the whole job is finished. Count steps, or give a percentage with total=100. Give minutes_left every time, as your honest estimate; correct it as you learn more, and raise total if the job grows. Give pull_requests, on GitHub, once you opened, took over or work on one again, drop_pull_requests for one given by mistake, and can_close when the job is finished and the session can be deleted.",
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in reportProgressArgs) (reportProgressResult, error) {
				return d.reportAgentProgress(peer, in)
			},
		),

		// --- messages ---
		makeAgentTool("messages", "send", "send_message",
			"Send a message to another agent session in this project (local or remote node).",
			toolSpecOpts{
				notes: "Do not write your own session name in the text: Mako shows the recipient your current one, and a typed name goes stale when the session is renamed.",
				desc:  "Send a message to another agent in this project, on this node or another, or to one of another project (list_agents with other_projects). The first message to another project returns state \"pending_approval\": Mako holds it, asks the user, and tells you what they answered once your turn ends. A saved session with messaging enabled resumes automatically if stopped or exited. Mako delivers it automatically to the recipient (via native push on Claude Code/Antigravity or as a prompt when idle). Replies are pushed back to you automatically once your turn ends—do not poll afterwards. Do not write your own session name in the text: Mako shows the recipient your current one, and a typed name goes stale when the session is renamed.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in sendMessageArgs) (agentMessage, error) {
				return d.mcpSendMessage(ctx, peer, in)
			},
		),
		makeAgentTool("messages", "read", "read_messages",
			"Read pending inbox messages or delivered/uncertain message history read-only.",
			toolSpecOpts{
				readOnly: true,
				desc:     "Read pending messages currently in your inbox (instant, non-blocking snapshot), or inspect your own session-scoped message history with include_history=true / state=... (e.g. state='delivered,uncertain') to recover already-delivered or uncertain messages read-only. Incoming messages and watch_agent notifications are delivered into your session automatically once your turn ends; do not poll read_messages in a loop. Use after_id for pagination and ack_through (pending inbox only) to acknowledge processed messages.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in readMessagesArgs) (readMessagesResult, error) {
				return d.readAgentMessages(ctx, peer, in)
			},
		),

		// --- layout ---
		makeAgentTool("layout", "blocks", toolListBlocks,
			"List available window layout blocks with their JSON Schemas and the local plugin development folder.",
			toolSpecOpts{
				readOnly:    true,
				dynamicDesc: true,
				descFn:      func(snap agentMCPSnapshot) string { return snap.listBlocksDesc },
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, _ struct{}) (listBlocksResult, error) {
				return d.mcpListBlocks(peer)
			},
		),
		makeAgentTool("layout", "get", toolGetLayout,
			"Read a window layout document, its revision, all document names, and space assignments.",
			toolSpecOpts{
				readOnly: true,
				desc:     "Read a window layout document of the mako window, shared by the user's nodes, with its revision, and which document each space uses. The document is a tree of row, column and stack nodes whose leaves are blocks (list_blocks) and the panes; every node has an id.",
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in layoutArgs) (getLayoutResult, error) {
				return d.mcpGetLayout(peer, in)
			},
		),
		makeAgentTool("layout", "set", toolSetLayout,
			"Replace a window layout document whole (non-blocking: returns pending_approval while keeping the approval/keep bar open).",
			toolSpecOpts{
				approval: "user_layout",
				desc:     "Replace a window layout document whole. Returns immediately with status='pending_approval' while keeping the approval dialog and keep/revert bar open in Mako (without blocking your turn); without an answer the preview reverts after 10 seconds. Only a kept document reaches the user's other nodes. Refused when if_rev is not the revision the document has.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in setLayoutArgs) (changeLayoutResult, error) {
				return d.mcpSetLayout(ctx, peer, in)
			},
		),
		makeAgentTool("layout", "patch", toolPatchLayout,
			"Apply structural operations to a window layout document by node ID (non-blocking when user approval is required).",
			toolSpecOpts{
				approval: "user_layout",
				desc:     "Change a window layout document by node id: insert a node into a row, column or stack; remove, move, or resize one (size in px, or grow); or select the block a stack shows. The document after must be one the window can draw, or nothing changes. Applies immediately (status='applied') if pre-allowed; otherwise opens the approval dialog in Mako and returns immediately with status='pending_approval' without blocking your turn.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in patchLayoutArgs) (changeLayoutResult, error) {
				return d.mcpPatchLayout(ctx, peer, in)
			},
		),
		makeAgentTool("layout", "undo", toolUndoLayout,
			"Revert a window layout document to the version before the last change on this node (non-blocking when approval is required).",
			toolSpecOpts{
				approval: "user_layout",
				desc:     "Go back to the version of a window layout document before the last change made on this node, as a new change. Applies immediately (status='applied') if pre-allowed; otherwise opens the approval dialog in Mako and returns immediately with status='pending_approval' without blocking your turn. The versions are this node's alone.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in layoutArgs) (changeLayoutResult, error) {
				return d.mcpUndoLayout(ctx, peer, in)
			},
		),

		// --- ui ---
		makeAgentTool("ui", "show", toolShowUI,
			"Show an interactive UI block (including embedded browser views) in the Mako window.",
			toolSpecOpts{
				desc: "Show a block of UI in the mako window, framed with your session's name: a tree of the vocabulary a plugin's render uses (docs/plugins.md: column, row, list, text, pill, button, input, toggle, select, markdown, browser, ...; tones, never colours). Use {kind: \"browser\", url: \"http://localhost:3000\", height: 480} (or {kind: \"browser\", tabId: \"...\", variant: \"minimal\"}) to embed a live browser inside your UI block. It goes in the window's right panel immediately; when place is set and not yet pre-allowed, an approval dialog stays open in Mako and show_ui returns immediately with status='pending_approval' (moving the block once approved). When the user taps a node with onTap, or changes one with onChange or onSubmit, you get a message from the window, one line of JSON. The block closes when your session ends.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in showUIArgs) (showUIResult, error) {
				return d.mcpShowUI(ctx, peer, in)
			},
		),
		makeAgentTool("ui", "update", toolUpdateUI,
			"Replace the tree (and optionally title) of an existing UI block shown via ui.show.",
			toolSpecOpts{
				desc: "Replace the tree of a block you show with show_ui, and its title if given: the window gets the changes. At most 10 times a second.",
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in updateUIArgs) (uiResult, error) {
				return d.mcpUpdateUI(peer, in)
			},
		),
		makeAgentTool("ui", "close", toolCloseUI,
			"Close a UI block previously shown via ui.show.",
			toolSpecOpts{
				desc: "Close a block you show with show_ui; the window lays itself out as before it.",
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in closeUIArgs) (uiResult, error) {
				return d.mcpCloseUI(peer, in)
			},
		),

		// --- meta ---
		makeAgentTool("meta", "list", toolListMetaPrompts,
			"List resolved Mako Meta Prompts (v2) across project, user, and builtin scopes.",
			toolSpecOpts{
				readOnly: true,
				desc:     "List resolved Meta Prompts (v2) available in this session across project, user, and builtin scopes.",
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in listMetaPromptsArgs) (listMetaPromptsResult, error) {
				return d.mcpListMetaPrompts(peer, in)
			},
		),
		makeAgentTool("meta", "save", toolSaveMetaPrompt,
			"Validate and queue a Mako Meta Prompt (v2) for user approval (non-blocking: returns pending_approval while keeping the approval card open).",
			toolSpecOpts{
				approval: "user_approval",
				desc:     "Validate and propose saving a Mako Meta Prompt (v2), called in Chat as //name. Content is checked synchronously with full front matter, static, and JS syntax validation first; on error, fix the reported issue and call again. When valid, an approval card opens in Mako and this tool returns immediately with status='pending_approval' without blocking your turn; once the user clicks Allow, the daemon atomically writes the file to user scope (~/.mako/meta-prompts/<name>.md, default) or project scope (<repo>/.mako/meta-prompts/<name>.md, auto-trusted on approval). Existing names or built-ins require replace=true.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in saveMetaPromptArgs) (saveMetaPromptResult, error) {
				return d.mcpSaveMetaPrompt(ctx, peer, in)
			},
		),

		// --- secrets ---
		makeAgentTool("secrets", "request", toolRequestSecret,
			"Ask the user out-of-band for a secret via a masked card; returns only a handle ID for mako-secret exec.",
			toolSpecOpts{
				approval: "secret_prompt",
				desc:     "Ask the user for a secret (a password, API token, pairing code, sudo password) in the mako window, out of band: the user types it into a masked card, and it never enters this conversation, your arguments or this result. Returns only an ID; run the command that needs it with `mako-secret exec --stdin <id> -- <command>` (preferred: the command reads it on stdin), `--askpass <id>` (sudo -A, git, ssh; add `--askpass-user <name>` for git's user name, which is never answered with the secret), `--file NAME=<id>` (NAME holds the path of a file with it while the command runs) or `--env NAME=<id>` (least safe). The command's output has the secret masked. Never print, echo, store or transform the secret. Refused when no window that takes secrets is open; an error says why, as when the user declines.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in requestSecretArgs) (requestSecretResult, error) {
				return d.mcpRequestSecret(ctx, peer, in)
			},
		),

		// --- clients ---
		makeAgentTool("clients", "list", toolListClients,
			"List connected Mako UI desktop clients and their remote-control and focus status.",
			toolSpecOpts{
				readOnly:          true,
				desc:              "List connected Mako UI clients (such as mako-gui desktop windows) registered with this node's daemon (or another node via node), including each client's client_id, client_name, active_space, active_session_id, zoomed state, and whether opt-in remote control (remote_control_enabled) is turned on.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in listClientsArgs) (listClientsResult, error) {
				return d.mcpListClients(ctx, peer, in)
			},
		),
		makeAgentTool("clients", "trigger", toolTriggerClientAction,
			"Trigger an app-level UI action on a connected Mako desktop client (requires remote control enabled).",
			toolSpecOpts{
				approval:          "remote_control",
				desc:              "Trigger an app-level UI action (focus_session, zoom_pane, unzoom_pane, toggle_zoom, switch_space, open_settings, open_palette, or focus_window) on a connected Mako desktop client. Requires the user to have enabled 'Allow remote control' in Settings ▸ Permissions on that client (remote_control_enabled=true in list_clients); otherwise refused with remote_control_disabled.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in triggerClientActionArgs) (triggerClientActionMCPResult, error) {
				return d.mcpTriggerClientAction(ctx, peer, in)
			},
		),

		// --- browser ---
		makeAgentTool("browser", "tabs", toolBrowserTabs,
			"List, open, select, or close isolated in-app browser tabs owned by your session.",
			toolSpecOpts{
				desc:              "List, open, select, or close isolated in-app browser tabs owned by your session. Returned tab_id values can be passed to other browser_* tools or embedded directly inside show_ui via {kind: \"browser\", tabId: \"...\"}.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserTabsArgs) (browserTabResult, error) {
				return d.mcpBrowserTabs(ctx, peer, in)
			},
		),
		makeAgentTool("browser", "navigate", toolBrowserNavigate,
			"Open or navigate an isolated in-app browser tab to an http(s) URL, or go back/forward/reload.",
			toolSpecOpts{
				desc:              "Open or navigate an isolated in-app browser tab to an http(s) URL (or go back, forward, or reload). Creates a new tab automatically if you do not have one open. Loopback URLs such as http://localhost:3000 automatically tunnel to servers running on your node. Follow up with browser_snapshot or browser_screenshot to inspect the page.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserNavigateArgs) (browserTabResult, error) {
				return d.mcpBrowserNavigate(ctx, peer, in)
			},
		),
		makeAgentTool("browser", "snapshot", toolBrowserSnapshot,
			"Capture a structured accessibility and interactive DOM tree with [ref=eN] element handles.",
			toolSpecOpts{
				readOnly:          true,
				desc:              "Capture a structured accessibility and interactive DOM tree of the current browser page, annotating interactive controls with [ref=e1], [ref=e2], etc. Use those ref values with browser_click, browser_type, and browser_press_key.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserSnapshotArgs) (browserSnapshotResult, error) {
				return d.mcpBrowserSnapshot(ctx, peer, in)
			},
		),
		makeAgentTool("browser", "click", toolBrowserClick,
			"Click an interactive element in the browser tab using its snapshot ref or CSS selector.",
			toolSpecOpts{
				desc:              "Click an interactive element in the browser tab using its ref from browser_snapshot (preferred) or a CSS selector.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserClickArgs) (browserEvalResult, error) {
				return d.mcpBrowserClick(ctx, peer, in)
			},
		),
		makeAgentTool("browser", "type", toolBrowserType,
			"Type or fill text into an input or textarea element by ref or CSS selector.",
			toolSpecOpts{
				desc:              "Type or fill text into an input, textarea, or contenteditable element identified by its ref from browser_snapshot (preferred) or a CSS selector. Supports clear=true to replace existing text and submit=true to submit the form.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserTypeArgs) (browserEvalResult, error) {
				return d.mcpBrowserType(ctx, peer, in)
			},
		),
		makeAgentTool("browser", "pressKey", toolBrowserPressKey,
			"Send a keyboard key event (Enter, Escape, Tab, etc.) to the browser tab.",
			toolSpecOpts{
				desc:              "Send a keyboard key event (such as Enter, Escape, Tab, ArrowDown) to the focused element or a specified ref in the browser tab.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserPressKeyArgs) (browserEvalResult, error) {
				return d.mcpBrowserPressKey(ctx, peer, in)
			},
		),
		makeAgentTool("browser", "evaluate", toolBrowserEvaluate,
			"Evaluate a JavaScript expression or IIFE in the browser tab's main frame.",
			toolSpecOpts{
				desc:              "Evaluate a JavaScript expression or IIFE in the browser tab's main frame and return its JSON-encoded completion value.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserEvaluateArgs) (browserEvalResult, error) {
				return d.mcpBrowserEvaluate(ctx, peer, in)
			},
		),
		{
			Namespace:         "browser",
			Method:            "screenshot",
			ToolName:          toolBrowserScreenshot,
			Summary:           "Capture a visual PNG screenshot of the browser tab viewport; returns an image handle automatically promoted to an image attachment when returned or passed to mako.attachImage().",
			ReadOnly:          true,
			PermittedCodeMode: allowUnsandboxed,
			ArgsType:          reflect.TypeOf(browserScreenshotArgs{}),
			ResultType:        reflect.TypeOf(browserScreenshotCodeResult{}),
			Description: func(agentMCPSnapshot) string {
				return "Capture a visual PNG screenshot of the browser tab viewport for layout and visual inspection."
			},
			RegisterMCP: func(d *Daemon, srv *sdk.Server, peer *agentPeer, _ agentMCPSnapshot) {
				sdk.AddTool(srv, &sdk.Tool{
					Name:        toolBrowserScreenshot,
					Description: "Capture a visual PNG screenshot of the browser tab viewport for layout and visual inspection.",
					Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
				}, func(ctx context.Context, _ *sdk.CallToolRequest, in browserScreenshotArgs) (*sdk.CallToolResult, any, error) {
					meta, pngBytes, err := d.mcpBrowserScreenshot(ctx, peer, in)
					if err != nil {
						return nil, nil, err
					}
					metaJSON, _ := json.Marshal(meta)
					return &sdk.CallToolResult{
						Content: []sdk.Content{
							&sdk.TextContent{Text: string(metaJSON)},
							&sdk.ImageContent{Data: pngBytes, MIMEType: "image/png"},
						},
					}, nil, nil
				})
			},
			Invoke: func(ctx context.Context, d *Daemon, peer *agentPeer, raw json.RawMessage) (codemode.CallResult, error) {
				var in browserScreenshotArgs
				trimmed := strings.TrimSpace(string(raw))
				if trimmed != "" && trimmed != "null" && trimmed != "{}" {
					if err := json.Unmarshal(raw, &in); err != nil {
						return codemode.CallResult{}, fmt.Errorf("mako.browser.screenshot invalid arguments: %w", err)
					}
				}
				meta, pngBytes, err := d.mcpBrowserScreenshot(ctx, peer, in)
				if err != nil {
					return codemode.CallResult{}, err
				}
				return codemode.CallResult{
					JSON: meta,
					Images: []codemode.ImageAttachment{{
						MIMEType: "image/png",
						Data:     pngBytes,
					}},
				}, nil
			},
		},
		makeAgentTool("browser", "console", toolBrowserConsoleMessages,
			"Read captured console.log/info/warn/error messages and uncaught page errors from the browser tab.",
			toolSpecOpts{
				readOnly:          true,
				desc:              "Read console.log/info/warn/error messages and uncaught page errors captured in the browser tab.",
				permittedCodeMode: allowUnsandboxed,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in browserConsoleArgs) (browserConsoleResult, error) {
				return d.mcpBrowserConsoleMessages(ctx, peer, in)
			},
		),

		// --- fs (Code Mode cached code exploration) ---
		makeAgentTool("fs", "grep", "",
			"Fast cached project code search powered by ggrep (SIMD regex/literal search with persistent mmap trigram index).",
			toolSpecOpts{
				readOnly: true,
				notes:    "Confined to the session's project directory (.git always excluded). Uses smart-case by default; pass types, paths, or negative globs to stay on the cached trigram index.",
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in codesearch.Request) (codesearch.Result, error) {
				return d.mcpFSGrep(ctx, peer, in)
			},
		),

		// --- plugins (Code Mode bridge) ---
		makeAgentTool("plugins", "list", "",
			"List plugin tools enabled and usable in this session's scope.",
			toolSpecOpts{
				readOnly:          true,
				permittedCodeMode: allowPlugins,
			},
			func(_ context.Context, d *Daemon, peer *agentPeer, in listPluginsArgs) (listPluginsResult, error) {
				return d.mcpListPlugins(peer, in)
			},
		),
		makeAgentTool("plugins", "call", "",
			"Invoke a plugin tool enabled for this session by plugin_id and tool_id.",
			toolSpecOpts{
				permittedCodeMode: allowPlugins,
			},
			func(ctx context.Context, d *Daemon, peer *agentPeer, in callPluginArgs) (json.RawMessage, error) {
				return d.mcpCallPlugin(ctx, peer, in)
			},
		),
	}
}

func (d *Daemon) codeSearchPool() *codesearch.Pool {
	d.codeSearchMu.Lock()
	defer d.codeSearchMu.Unlock()
	if d.codeSearch != nil {
		return d.codeSearch
	}
	cacheDir := ""
	if d.dir != "" {
		cacheDir = filepath.Join(d.dir, "cache", "ggrep")
	}
	d.codeSearch = codesearch.NewPool(codesearch.PoolConfig{CacheDir: cacheDir})
	return d.codeSearch
}

func (d *Daemon) closeCodeSearch() {
	d.codeSearchMu.Lock()
	pool := d.codeSearch
	d.codeSearch = nil
	d.codeSearchMu.Unlock()
	if pool != nil {
		_ = pool.Close()
	}
}

func (d *Daemon) mcpFSGrep(ctx context.Context, peer *agentPeer, in codesearch.Request) (codesearch.Result, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return codesearch.Result{}, err
	}
	projectDir := strings.TrimSpace(s.Info().GetProject())
	if projectDir == "" {
		return codesearch.Result{}, errors.New("session has no project directory")
	}
	res, err := d.codeSearchPool().Search(ctx, projectDir, in)
	if err != nil {
		if errors.Is(err, codesearch.ErrPathDenied) {
			return codesearch.Result{}, fmt.Errorf("%w: %v", codemode.ErrPermissionDenied, err)
		}
		return codesearch.Result{}, err
	}
	return res, nil
}

func (d *Daemon) mcpSendMessage(ctx context.Context, peer *agentPeer, in sendMessageArgs) (agentMessage, error) {
	if _, err := d.projectCaller(peer); err != nil {
		return agentMessage{}, err
	}
	if err := checkAgentText(in.Text); err != nil {
		return agentMessage{}, err
	}
	return d.sendAgentMessage(ctx, peer, in.To, in.Text)
}

func (d *Daemon) mcpListPlugins(peer *agentPeer, in listPluginsArgs) (listPluginsResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return listPluginsResult{}, err
	}
	if d.sandboxed(peer.id) {
		return listPluginsResult{}, fmt.Errorf("%w: %v", codemode.ErrPermissionDenied, errSandboxPlugins)
	}
	tools := []plugin.ContributedTool{}
	if d.plugins != nil {
		allow := d.sessionPluginAllow(peer)
		scopeCtx := d.sessionScopeContext(s.ID(), s.Info())
		for _, tl := range d.plugins.Tools() {
			if in.PluginID != "" && tl.PluginID != in.PluginID {
				continue
			}
			if !allow(tl.PluginID, tl.ID) || !toolUsableInScope(tl.Scope, scopeCtx) {
				continue
			}
			tools = append(tools, tl)
		}
	}
	return listPluginsResult{Tools: tools}, nil
}

func (d *Daemon) mcpCallPlugin(ctx context.Context, peer *agentPeer, in callPluginArgs) (json.RawMessage, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return nil, err
	}
	if d.plugins == nil {
		return nil, errors.New("plugins are not enabled on this node")
	}
	if strings.TrimSpace(in.PluginID) == "" || strings.TrimSpace(in.ToolID) == "" {
		return nil, errors.New("plugin_id and tool_id are required")
	}
	if d.sandboxed(peer.id) {
		return nil, fmt.Errorf("%w: %v", codemode.ErrPermissionDenied, errSandboxPlugins)
	}
	if !d.sessionPluginAllow(peer)(in.PluginID, in.ToolID) {
		return nil, fmt.Errorf("%w: plugin tool %s %s is not enabled for this session", codemode.ErrPermissionDenied, in.PluginID, in.ToolID)
	}
	scopeCtx := d.sessionScopeContext(s.ID(), s.Info())
	args := in.Args
	if args == nil {
		args = map[string]any{}
	}
	argBytes, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("marshal plugin args: %w", err)
	}
	out, err := d.plugins.CallToolScoped(ctx, in.PluginID, in.ToolID, argBytes, scopeCtx)
	if err != nil {
		return nil, err
	}
	rawOut := json.RawMessage(out)
	if !json.Valid(rawOut) {
		rawOut, _ = json.Marshal(out)
	}
	return rawOut, nil
}

func (d *Daemon) codemodeRunner() *codemode.Runner {
	d.projectAgents.codemodeMu.Lock()
	defer d.projectAgents.codemodeMu.Unlock()
	if d.projectAgents.codemode != nil {
		return d.projectAgents.codemode
	}
	d.projectAgents.codemode = codemode.NewRunner(d.codeModeRunnerConfig())
	return d.projectAgents.codemode
}

func (d *Daemon) codeModeSpecsForPeer(peer *agentPeer) []codemode.MethodSpec {
	out := make([]codemode.MethodSpec, 0, len(agentToolRegistry))
	for _, spec := range agentToolRegistry {
		if !spec.allowedInCodeMode(d, peer) {
			continue
		}
		out = append(out, spec.methodSpec())
	}
	return out
}

func (d *Daemon) codeModeSelfInfo(peer *agentPeer) codemode.SelfInfo {
	if peer == nil || peer.session == nil {
		return codemode.SelfInfo{}
	}
	info := peer.session.Info()
	return codemode.SelfInfo{
		SessionID:  peer.id,
		ProjectID:  info.GetProject(),
		ProjectDir: info.GetProject(),
		AgentID:    info.GetAgent(),
		Profile:    info.GetProfile(),
		Sandboxed:  d.sandboxed(peer.id),
	}
}

func (d *Daemon) addCodeModeTools(server *sdk.Server, peer *agentPeer) {
	sdk.AddTool(server, &sdk.Tool{
		Name:        toolSearchMakoAPI,
		Description: "Inspect the Mako JavaScript/TypeScript API (`mako.*`) available to this session. Returns concise TypeScript declarations filtered by optional namespace (single or comma-separated, e.g. 'browser,ui'), query, and detail ('overview' default, or 'full' for complete parameter and return types). Call this before writing a script with run_mako_script.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *sdk.CallToolRequest, in searchMakoAPIArgs) (*sdk.CallToolResult, codemode.SearchResult, error) {
		if _, err := d.projectCaller(peer); err != nil {
			return nil, codemode.SearchResult{}, err
		}
		res := codemode.RenderAPI(
			d.codeModeSpecsForPeer(peer),
			d.codeModeSelfInfo(peer),
			codemode.SearchOptions{
				Namespace: in.Namespace,
				Query:     in.Query,
				Detail:    in.Detail,
			},
		)
		return nil, res, nil
	})

	sdk.AddTool(server, &sdk.Tool{
		Name:        toolRunMakoScript,
		Description: "Run an async JavaScript/TypeScript script (inline `code` or a `.js`/`.ts` `file` in the project directory, with optional `args` exposed as `mako.args`) against `mako.*` (agents, messages, fs, layout, ui, browser, meta, clients, secrets, plugins). Full JS/TS syntax is supported—helper `function`/`async function` declarations, `class`, TS types, `try/catch`, loops, `Map`/`Set`, and `return`. Prefer composing multi-step pipelines in one script instead of one-call turns: explore code quickly with cached `mako.fs.grep()`, chain steps with top-level `await`, fan out with `Promise.all` or `mako.map()`, retry transient steps with `mako.retry()`, wait for page/UI state with `mako.sleep()` or `mako.waitFor()`, filter/summarize large outputs in JS, and `return` compact JSON. `console.log()` / `mako.log()` lines are returned even on error. Screenshots from `mako.browser.screenshot()` attach as images automatically when returned or passed to `mako.attachImage(handle)`. Use `search_mako_api` to inspect available methods.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in runMakoScriptArgs) (*sdk.CallToolResult, any, error) {
		if _, err := d.projectCaller(peer); err != nil {
			return nil, nil, err
		}
		specs := d.codeModeSpecsForPeer(peer)
		self := d.codeModeSelfInfo(peer)

		code := in.Code
		filename := "script.ts"
		hasCode := strings.TrimSpace(in.Code) != ""
		hasFile := strings.TrimSpace(in.File) != ""
		if hasCode && hasFile {
			return nil, nil, errors.New("specify either code or file, not both")
		}
		if !hasCode && !hasFile {
			return nil, nil, errors.New("either code or file is required")
		}
		if hasFile {
			resolvedCode, resolvedName, err := resolveCodeModeScriptFile(self.ProjectDir, in.File, codemode.DefaultMaxCodeBytes)
			if err != nil {
				return nil, nil, err
			}
			code = resolvedCode
			filename = resolvedName
		}

		host := codemode.HostFunc(func(callCtx context.Context, op string, raw json.RawMessage) (codemode.CallResult, error) {
			spec, ok := agentToolByOp[op]
			if !ok {
				return codemode.CallResult{}, fmt.Errorf("%w: mako.%s", codemode.ErrUnknownOp, op)
			}
			if !spec.allowedInCodeMode(d, peer) {
				return codemode.CallResult{}, fmt.Errorf("%w: mako.%s is not permitted in this session", codemode.ErrPermissionDenied, op)
			}
			res, err := spec.Invoke(callCtx, d, peer, raw)
			if err != nil {
				if isDaemonPermissionError(err) {
					return codemode.CallResult{}, fmt.Errorf("%w: %v", codemode.ErrPermissionDenied, err)
				}
				return codemode.CallResult{}, err
			}
			return res, nil
		})
		res := d.codemodeRunner().Run(ctx, codemode.RunRequest{
			SessionKey: peer.id,
			Code:       code,
			Filename:   filename,
			Args:       in.Args,
			TimeoutMs:  in.TimeoutMs,
			Specs:      specs,
			Self:       self,
			Host:       host,
		})
		if d.log != nil {
			var errKind string
			if res.Error != nil {
				errKind = string(res.Error.Kind)
			}
			d.log.Info("agent code mode script finished",
				"session", peer.id,
				"file", in.File,
				"ok", res.OK,
				"duration_ms", res.DurationMs,
				"host_calls", res.HostCalls,
				"images", len(res.Images),
				"error_kind", errKind,
			)
		}
		payload, _ := json.Marshal(res)
		content := make([]sdk.Content, 0, 1+len(res.Images))
		content = append(content, &sdk.TextContent{Text: string(payload)})
		for _, img := range res.Images {
			content = append(content, &sdk.ImageContent{
				MIMEType: img.MIMEType,
				Data:     img.Data,
			})
		}
		return &sdk.CallToolResult{
			Content: content,
			IsError: !res.OK,
		}, nil, nil
	})
}

func resolveCodeModeScriptFile(projectDir, rawPath string, maxBytes int) (code, relName string, err error) {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return "", "", errors.New("session has no project directory")
	}
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", "", errors.New("invalid script file path")
	}
	realRoot, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve project directory: %w", err)
	}
	realRoot = filepath.Clean(realRoot)

	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(realRoot, candidate)
	}
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", fmt.Errorf("open script file %q: %w", rawPath, err)
	}
	realTarget = filepath.Clean(realTarget)

	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("%w: script file %q must stay inside project directory", codemode.ErrPermissionDenied, rawPath)
	}

	switch strings.ToLower(filepath.Ext(realTarget)) {
	case ".js", ".mjs", ".ts", ".mts":
	default:
		return "", "", fmt.Errorf("script file %q must have a .js, .mjs, .ts, or .mts extension", rawPath)
	}

	f, err := os.Open(realTarget)
	if err != nil {
		return "", "", fmt.Errorf("open script file %q: %w", rawPath, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", "", fmt.Errorf("stat script file %q: %w", rawPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("script file %q must be a regular file", rawPath)
	}
	if maxBytes <= 0 {
		maxBytes = codemode.DefaultMaxCodeBytes
	}
	if info.Size() > int64(maxBytes) {
		return "", "", fmt.Errorf("script file %q exceeds maximum size (%d bytes > %d bytes)", rawPath, info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return "", "", fmt.Errorf("read script file %q: %w", rawPath, err)
	}
	if len(data) > maxBytes {
		return "", "", fmt.Errorf("script file %q exceeds maximum size (%d bytes > %d bytes)", rawPath, len(data), maxBytes)
	}
	return string(data), filepath.ToSlash(rel), nil
}

func isDaemonPermissionError(err error) bool {
	return errors.Is(err, errSandboxClientActions) ||
		errors.Is(err, errSandboxPlugins) ||
		errors.Is(err, errSandboxWorktree) ||
		errors.Is(err, errSandboxEndpoint) ||
		errors.Is(err, errSandboxRemote) ||
		errors.Is(err, errSandboxReach)
}
