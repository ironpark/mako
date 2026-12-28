package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

type agentSummary struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Name      string `json:"name,omitempty"`
	ParentID  string `json:"parent_session_id,omitempty"`
	State     string `json:"state"`
	Status    string `json:"status,omitempty"`
	Messaging bool   `json:"messaging"`
	// Folder is where it works: in a project of several folders, which
	// of them.
	Folder   string `json:"folder,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// Node names the node it is on when it is another's: an agent of the
	// project there.
	Node   string `json:"node,omitempty"`
	NodeID string `json:"node_id,omitempty"`
	Hint   string `json:"hint,omitempty"`
}

type projectNode struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	Local     bool             `json:"local,omitempty"`
	OS        string           `json:"os,omitempty"`
	Arch      string           `json:"arch,omitempty"`
	Reachable bool             `json:"reachable"`
	Spawnable bool             `json:"spawnable"`
	Folders   []string         `json:"folders,omitempty"`
	Available []availableAgent `json:"available,omitempty"`
}

type remoteNodeInfo struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	OS        string            `json:"os,omitempty"`
	Arch      string            `json:"arch,omitempty"`
	Reachable bool              `json:"reachable"`
	Spawnable bool              `json:"spawnable"`
	Folders   []string          `json:"folders,omitempty"`
	Presets   []spawnablePreset `json:"presets,omitempty"`
}

type availableAgent struct {
	Name      string             `json:"name"`
	Spawnable bool               `json:"spawnable" jsonschema:"Whether this agent can be spawned without a profile."`
	Reason    string             `json:"reason,omitempty" jsonschema:"Why its configuration can't be spawned, when that is why it can't."`
	Profiles  []availableProfile `json:"profiles"`
}
type availableProfile struct {
	Name        string `json:"name"`
	Description string `json:"description" jsonschema:"Specialties and guidance on when to choose this profile."`
	Spawnable   bool   `json:"spawnable" jsonschema:"Whether this profile enables the Mako MCP tools required for spawning."`
	Reason      string `json:"reason,omitempty" jsonschema:"Why its configuration can't be spawned, when that is why it can't."`
}
type spawnablePreset struct {
	Agent       string `json:"agent" jsonschema:"Agent name to pass to spawn_agent."`
	Profile     string `json:"profile,omitempty" jsonschema:"Profile name to pass to spawn_agent; omitted for the agent's default configuration."`
	Target      string `json:"target" jsonschema:"Target identifier: 'agent' for default or 'agent:profile' for a named profile."`
	Description string `json:"description,omitempty" jsonschema:"Specialties and guidance on when to choose this preset."`
	Model       string `json:"model,omitempty" jsonschema:"Configured model for this preset, if set."`
	Effort      string `json:"effort,omitempty" jsonschema:"Configured reasoning effort for this preset, if set."`
	Yolo        bool   `json:"yolo,omitempty" jsonschema:"Whether YOLO (auto-approve permissions) mode is enabled for this preset."`
}
type listAgentProfilesArgs struct {
	Node string `json:"node,omitempty" jsonschema:"Optional node ID or name from list_agents to inspect spawnable presets on another node of this project. Omit for this node (other project nodes are also summarized in nodes)."`
}
type listAgentProfilesResult struct {
	Node    string            `json:"node,omitempty" jsonschema:"Node name these presets belong to when querying a specific node."`
	NodeID  string            `json:"node_id,omitempty" jsonschema:"Node ID these presets belong to when querying a specific node."`
	Folders []string          `json:"folders,omitempty" jsonschema:"Project folders available on the queried node."`
	Presets []spawnablePreset `json:"presets" jsonschema:"Spawnable agent configurations and profile presets ready to pass to spawn_agent."`
	Agents  []availableAgent  `json:"agents" jsonschema:"Spawnable agents grouped with their spawnable profiles."`
	Nodes   []remoteNodeInfo  `json:"nodes,omitempty" jsonschema:"Other nodes in this project you can target with list_agent_profiles(node=...) or spawn_agent(node=...)."`
}
type listAgentsResult struct {
	SelfID   string `json:"self_id"`
	SelfNode string `json:"self_node,omitempty"`
	Project  string `json:"project"`
	// ProjectName names the project of several folders the session is in,
	// whose agents in every folder it lists.
	ProjectName string `json:"project_name,omitempty"`
	// Space is the space the session is in now, by name, or ID without one.
	Space     string           `json:"space,omitempty"`
	Agents    []agentSummary   `json:"agents"`
	Nodes     []projectNode    `json:"nodes,omitempty"`
	Available []availableAgent `json:"available"`
}
type spawnAgentArgs struct {
	Agent    string `json:"agent,omitempty" jsonschema:"Agent to launch; defaults to this session's agent. Use list_agent_profiles for spawnable choices on the target node."`
	Profile  string `json:"profile,omitempty" jsonschema:"Exact profile name from list_agent_profiles. Choose a spawnable profile whose description fits the task, and set agent to its owning agent name. Omit for the agent's default settings."`
	Name     string `json:"name,omitempty"`
	Node     string `json:"node,omitempty" jsonschema:"Target node ID or name from list_agents/list_agent_profiles to spawn on another node of this project; omit to spawn on this node."`
	Folder   string `json:"folder,omitempty" jsonschema:"Optional working directory on the target node from that node's folders in this project; omit to use your folder locally or the project's default folder on the target node."`
	Worktree bool   `json:"worktree,omitempty" jsonschema:"Set true to isolate the spawned agent in a new git worktree on its own branch so parallel code edits do not conflict."`
	Branch   string `json:"branch,omitempty" jsonschema:"Optional branch name for the new worktree (implies worktree=true). Omit to generate a branch name automatically."`
	Base     string `json:"base,omitempty" jsonschema:"Optional base branch or commit for the new worktree (e.g. main or origin/main)."`
	Prompt   string `json:"prompt" jsonschema:"The task for the new agent. It starts in this project's directory (or a dedicated worktree when worktree=true)."`
}
type sendMessageArgs struct {
	To   string `json:"to"`
	Text string `json:"text"`
}
type readMessagesArgs struct {
	AfterID        uint64 `json:"after_id,omitempty" jsonschema:"Return messages newer than this cursor. Reading does not consume messages."`
	AckThrough     uint64 `json:"ack_through,omitempty" jsonschema:"Acknowledge pending inbox messages through this ID from a previous successful read. Cannot be combined with include_history, state, or include_sent."`
	Limit          int    `json:"limit,omitempty" jsonschema:"Maximum messages, 1 to 100; defaults to 50."`
	IncludeHistory bool   `json:"include_history,omitempty" jsonschema:"When true, read from your session-scoped message history (including delivered, uncertain, acknowledged, and pending messages) instead of only pending inbox entries. Strictly read-only and scoped to your own session within this project."`
	State          string `json:"state,omitempty" jsonschema:"Optional comma-separated delivery state filter for history queries: pending, delivered, uncertain, acknowledged, relayed, removed, or all. Setting state implies include_history=true."`
	IncludeSent    bool   `json:"include_sent,omitempty" jsonschema:"When true, also include messages sent by your session (from == self) alongside incoming messages (to == self) in read-only history queries. Implies include_history=true."`
}
type readMessagesResult struct {
	Messages    []agentMessage `json:"messages"`
	NextAfterID uint64         `json:"next_after_id"`
	HasMore     bool           `json:"has_more,omitempty"`
}
type stopAgentArgs struct {
	SessionID string `json:"session_id"`
}
type stopAgentResult struct {
	Stopped bool `json:"stopped"`
}

const agentMCPSigDisabled = "disabled"

var agentMCPToolNames = append([]string{
	"list_agents", "list_agent_profiles", "spawn_agent", "send_message", "read_messages", "watch_agent", "read_agent", "stop_agent", toolReportProgress,
	toolListBlocks, toolGetLayout, toolSetLayout, toolPatchLayout, toolUndoLayout,
	toolShowUI, toolUpdateUI, toolCloseUI, toolSaveMetaPrompt, toolListMetaPrompts, toolRequestSecret,
	toolListClients, toolTriggerClientAction,
}, agentBrowserMCPToolNames...)

var agentMCPAllToolNames = append(slices.Clone(agentMCPToolNames), toolRenameSession)

var agentMCPAllRemovableToolNames = append(slices.Clone(agentMCPAllToolNames), agentCodeModeToolNames...)

type agentMCPSnapshot struct {
	available             []availableAgent
	presets               []spawnablePreset
	blocks                []layoutdoc.Block
	listAgentsDesc        string
	listAgentProfilesDesc string
	spawnAgentDesc        string
	listBlocksDesc        string
	signature             string
}

func (d *Daemon) agentMCPSnapshot() agentMCPSnapshot {
	available := d.availableAgents()
	presets := d.spawnablePresets()
	blocks := d.blocks()
	sigPayload, _ := json.Marshal(struct {
		Available []availableAgent  `json:"available"`
		Presets   []spawnablePreset `json:"presets"`
		Blocks    []layoutdoc.Block `json:"blocks"`
	}{available, presets, blocks})
	sum := sha256.Sum256(sigPayload)
	agentSummaryText := summarizeAvailableForSchema(available)
	listAgentsDesc := "List active and saved agent sessions in this project, on this node and on other nodes of the same project, with their IDs, status and messaging support, plus project nodes (with folders and available agents) and local agent types and profiles."
	listAgentProfilesDesc := "List only the spawnable agent configurations and profile presets available on this node (or another node of this project via the node parameter), with each preset's target, description, model, effort and YOLO setting, plus other project nodes and their presets. Call this before spawn_agent to pick the best configuration and node for a task."
	spawnAgentDesc := "Start a new Mako agent session in the current project with a task, on this node or on another node of this project (pass node and optionally folder from list_agent_profiles or list_agents). Pass worktree=true (and optionally branch/base) when delegating parallel code edits so the worker runs in an isolated git worktree without file conflicts. First inspect list_agent_profiles and choose a spawnable preset by its description and settings; supply its agent and profile names. The spawned agent runs asynchronously and reports results back via send_message, which Mako pushes into your session automatically across nodes. After spawning, continue other work or end your turn to receive its reply (or register a one-shot notification with watch_agent)."
	if agentSummaryText != "" {
		listAgentsDesc += " Current agents: " + agentSummaryText
		spawnAgentDesc += " Current choices: " + agentSummaryText
	}
	if presetSummaryText := summarizePresetsForSchema(presets); presetSummaryText != "" {
		listAgentProfilesDesc += " Current presets: " + presetSummaryText
	}
	listBlocksDesc := "List the blocks a window layout document can place, with each one's props as a JSON Schema: the catalog to build a document from. A document's leaves are these blocks and the panes, which hold the session tabs."
	if blocksSummaryText := summarizeBlocksForSchema(blocks); blocksSummaryText != "" {
		listBlocksDesc += " Current blocks: " + blocksSummaryText
	}
	return agentMCPSnapshot{
		available:             available,
		presets:               presets,
		blocks:                blocks,
		listAgentsDesc:        listAgentsDesc,
		listAgentProfilesDesc: listAgentProfilesDesc,
		spawnAgentDesc:        spawnAgentDesc,
		listBlocksDesc:        listBlocksDesc,
		signature:             hex.EncodeToString(sum[:8]),
	}
}

func summarizePresetsForSchema(presets []spawnablePreset) string {
	var parts []string
	for _, p := range presets {
		var meta []string
		if p.Model != "" {
			meta = append(meta, "model="+p.Model)
		}
		if p.Effort != "" {
			meta = append(meta, "effort="+p.Effort)
		}
		if p.Yolo {
			meta = append(meta, "yolo")
		}
		entry := p.Target
		if len(meta) > 0 {
			entry += "(" + strings.Join(meta, ",") + ")"
		}
		if desc := strings.Join(strings.Fields(p.Description), " "); desc != "" {
			entry += ": " + clipRunes(desc, 60)
		}
		parts = append(parts, entry)
	}
	return clipRunes(strings.Join(parts, "; "), 1200)
}

func summarizeAvailableForSchema(list []availableAgent) string {
	var parts []string
	for _, a := range list {
		state := "disabled"
		if a.Spawnable {
			state = "spawnable"
		}
		entry := a.Name + "(" + state + ")"
		if len(a.Profiles) > 0 {
			var profiles []string
			for _, p := range a.Profiles {
				pState := "disabled"
				if p.Spawnable {
					pState = "spawnable"
				}
				pText := p.Name + "(" + pState + ")"
				if desc := strings.Join(strings.Fields(p.Description), " "); desc != "" {
					pText += ": " + clipRunes(desc, 60)
				}
				profiles = append(profiles, pText)
			}
			entry += "[" + strings.Join(profiles, "; ") + "]"
		}
		parts = append(parts, entry)
	}
	return clipRunes(strings.Join(parts, "; "), 1200)
}

func summarizeBlocksForSchema(blocks []layoutdoc.Block) string {
	names := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Name != "" {
			names = append(names, b.Name)
		}
	}
	return clipRunes(strings.Join(names, ", "), 600)
}

func clipRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-1]) + "…"
}

// maxSpaceNameHint is how many runes of its space's name an agent's
// instructions give; list_agents has it whole.
const maxSpaceNameHint = 64

func (d *Daemon) agentInstructions(peer *agentPeer) string {
	info := peer.session.Info()
	mode := "main"
	parent, parentNode := d.leadOf(peer)
	if parent != "" {
		mode = "subagent"
	}
	mcpMode := d.sessionMCPMode(peer)
	isCodeOnly := mcpMode == agentspec.MCPModeCode
	watchTool := "watch_agent"
	readMsgTool := "read_messages"
	readMsgHist := "read_messages(include_history=true)"
	renameTool := "rename_session"
	progressTool := toolReportProgress
	listTool, readTool := "list_agents", "read_agent"
	if isCodeOnly {
		watchTool = "`mako.agents.watch`"
		readMsgTool = "`mako.messages.read`"
		readMsgHist = "`mako.messages.read({ include_history: true })`"
		renameTool = "`mako.agents.rename`"
		progressTool = "`mako.agents.progress`"
		listTool, readTool = "`mako.agents.list`", "`mako.agents.read`"
	}
	var waitGuidance string
	switch info.GetAgent() {
	case "agy":
		waitGuidance = fmt.Sprintf("Incoming Mako messages, child status notes, and %s notifications reach you automatically: with your next model call while you work, or as a new prompt once your turn has ended. NEVER poll %s in a loop: after spawning or messaging a teammate, continue other work or end your turn and you will be woken up when replies arrive. Use %s (non-blocking) for a notification when an agent's turn ends or prints specific terminal text, or %s to inspect your own delivered/uncertain message history read-only.", watchTool, readMsgTool, watchTool, readMsgHist)
	case "claude":
		waitGuidance = fmt.Sprintf("Incoming Mako messages, child status notes, and %s notifications are pushed natively into your Claude Code session by the Mako mod as soon as your turn is idle (no PTY typing or polling needed). NEVER poll %s in a loop: once you have delegated work, simply report what you spawned and END YOUR TURN—Mako will automatically start a new turn with the child's reply or notification. Use %s (non-blocking) to register a push notification for a turn ending or terminal output matching text, or `mako-msg wait --all-children` via Bash(run_in_background=true) if you must wait while staying in-turn.", watchTool, readMsgTool, watchTool)
	default:
		waitGuidance = fmt.Sprintf("NEVER poll %s in a loop. Incoming messages, child status notes, and %s notifications are delivered automatically once your turn ends. Use %s (non-blocking) to register a one-shot push notification when another agent finishes a turn or prints specific terminal text, or run `mako-msg wait --all-children` as a background shell command for event-driven waiting.", readMsgTool, watchTool, watchTool)
	}
	spaceHint := ""
	if id, name, why := d.spaceForSession(d.workspace.get(false).GetState(), info); id != "" {
		// A window writes down the space of a session it started a moment
		// after, so one that no space keeps yet is not told a name.
		in := "one of the user's Mako spaces"
		if why == workspace.ByKeeping {
			in = fmt.Sprintf("the Mako space %q", clipRunes(cmp.Or(name, id), maxSpaceNameHint))
		}
		addRule := "New projects you add go there unless you name another."
		if why == workspace.ByDefault {
			addRule = "Pass `--space` to place a new project in a specific space; otherwise it follows its repository owner's space or the default."
		}
		spaceHint = fmt.Sprintf(" You are in %s: take \"here\", \"this space\" and the like to mean it. %s The user can move you; the `space` in %s is the one you are in now.", in, addRule, listTool)
	}
	pluginHint := ""
	if ids := d.usablePluginIDs(peer); len(ids) > 0 {
		pluginHint = fmt.Sprintf(" Available plugins via CLI (`mako-plugin list`, `mako-plugin help <plugin> [tool]`, `mako-plugin call <plugin> <tool> [--param val | --json ...]`): %s.", strings.Join(ids, ", "))
	}
	projectShellHint := " Manage Mako workspace projects from the shell with `mako-project list`, `mako-project dirs`, and `mako-project add <path-or-git-url> [--dir <base-dir>] [--name <name>] [--space <space>]`."
	projectHint := projectShellHint + " When a command needs a password, token or other secret, never ask the user for it in chat: call request_secret, then run the command with `mako-secret exec --stdin <id> -- <command>` (see its other modes in the tool's description)."
	autoNameHint := ""
	if d.sessionAutoNameEnabled(peer.id) && !d.sessionHasCustomUserName(peer.id) {
		autoNameHint = fmt.Sprintf(" Automatic session naming is enabled for this session: once your task is clear, you can call %s with a concise task title (3-6 words) to name or refine your session title (user-assigned names are preserved automatically).", renameTool)
	}
	progressHint := fmt.Sprintf(" For any job longer than about a minute, keep your row in the user's agent list live: call %s with done=0 as you start on each new request, after each finished step, before anything slow, and with done equal to total only when the whole job is finished. Count steps, or give a percentage with total=100, and give minutes_left, your honest estimate, every time; raise total if the job grows. Give the address of each GitHub pull request you open, take over or work on again in pull_requests (one given by mistake in drop_pull_requests), and can_close=true with the last report when nothing is unsaved or waits for the user. Do not mention it in replies.", progressTool)
	takenHint := fmt.Sprintf(" Before you start or offer work on a pull request, issue or branch that neither the user nor your parent gave you, check that no other agent has it: look at names and branches in %s (including idle and waiting agents), and where permitted call %s with turns=0 first when those do not tell. `git worktree list` and uncommitted changes may hint at work outside Mako, but do not prove ownership. If another agent has it, leave it and tell the user.", listTool, readTool)
	parentLabel := parent
	if parentLabel != "" && parentNode != "" {
		parentLabel = fmt.Sprintf("%s (on %s)", parent, d.nodeName(parentNode))
	}
	if isCodeOnly {
		return fmt.Sprintf("You are Mako session %s (mode=%s, AGENT_MAKO_SESSION=%s, AGENT_MAKO_MODE=%s) on node %s in project %s. Parent session: %s. Mako is running in Code Mode: use `search_mako_api` (supports comma-separated namespaces like `browser,ui`) to inspect `mako.*` and `run_mako_script` to run inline JS/TS or project `.js`/`.ts` files (with optional `args` exposed as `mako.args`). Structure multi-step pipelines in one script using helper functions, top-level `await`, `Promise.all`/`mako.map`, `mako.retry`, `mako.sleep`/`mako.waitFor`, in-script filtering, and `return` rather than making one-call turns. %s Report results to your parent with `mako.messages.send`. Never ask the user for secrets in chat: call `mako.secrets.request` and run commands via `mako-secret exec --stdin <id> -- <command>`.%s%s%s",
			peer.id, mode, peer.id, mode, d.nodeName(d.config().NodeID), info.GetProject(), parentLabel, waitGuidance, spaceHint+projectShellHint, pluginHint, autoNameHint+progressHint+takenHint)
	}
	codeModeHint := ""
	if mcpMode == agentspec.MCPModeHybrid {
		codeModeHint = " For multi-step or batched Mako pipelines, prefer `search_mako_api` + `run_mako_script` (inline `code` or a project `.js`/`.ts` `file`) to chain `mako.*` calls with helper functions, `Promise.all`/`mako.map`, `mako.retry`, `mako.sleep`/`mako.waitFor`, and in-script filtering in a single turn."
	}
	return fmt.Sprintf("You are Mako session %s (mode=%s, AGENT_MAKO_SESSION=%s, AGENT_MAKO_MODE=%s) on node %s in project %s. Parent session: %s. Before delegating, use list_agent_profiles to inspect spawnable agent configurations and profile presets (on this node and other nodes of this project, with descriptions, models, efforts and YOLO settings), or list_agents to inspect active project sessions and project nodes. Choose a spawnable preset whose specialties match the task, then pass its agent and profile names to spawn_agent (omit profile for an agent default; pass node and optionally folder to spawn on another node of this project). Use send_message to communicate, with agents of this project on other nodes too, which list_agents lists with their node. %s Report results to the parent with send_message. Of an agent you spawned that waits on the user, or exits without reporting, you hear in a Mako note. stop_agent only stops agents you spawned (locally or on other nodes) or that the user put in your team. The mako window's layout is a document you read with get_layout and list_blocks; set_layout, patch_layout and undo_layout change it once the user allows, and only what the user keeps stays. show_ui shows a block of UI of yours in the window (including embedded live browser views via {kind:\"browser\", url:\"http://localhost:3000\", height:480} or {kind:\"browser\", tabId:\"...\"}); the user's taps on it come back to you as messages from the window; update_ui and close_ui change and close it. Use browser_navigate, browser_snapshot, browser_click, browser_type, browser_press_key, browser_evaluate, browser_screenshot, browser_console_messages, and browser_tabs to open and control isolated in-app browser tabs (use refs from browser_snapshot to click/type). A UI to keep is a plugin: list_blocks names the folder to write one into.%s%s%s%s",
		peer.id, mode, peer.id, mode, d.nodeName(d.config().NodeID), info.GetProject(), parentLabel, waitGuidance, spaceHint+projectHint, pluginHint, autoNameHint+progressHint+takenHint, codeModeHint)
}

func (d *Daemon) sessionMCPMode(peer *agentPeer) string {
	f := d.followed()
	var agentMode, profileMode string
	if peer != nil && peer.session != nil {
		info := peer.session.Info()
		if a, ok := f.agents[info.GetAgent()]; ok {
			agentMode = a.MCPMode
			if prof := strings.TrimSpace(info.GetProfile()); prof != "" {
				for _, p := range a.Profiles {
					if p.Name == prof {
						profileMode = p.MCPMode
						break
					}
				}
			}
		}
	}
	return agentspec.EffectiveMCPMode(f.agentMCPMode, agentMode, profileMode)
}

func (d *Daemon) usablePluginIDs(peer *agentPeer) []string {
	if d.plugins == nil || peer == nil || peer.session == nil || d.sandboxed(peer.id) {
		return nil
	}
	allow := d.sessionPluginAllow(peer)
	scopeCtx := d.sessionScopeContext(peer.session.ID(), peer.session.Info())
	seen := map[string]bool{}
	var ids []string
	for _, tl := range d.plugins.Tools() {
		if !allow(tl.PluginID, tl.ID) || !toolUsableInScope(tl.Scope, scopeCtx) || seen[tl.PluginID] {
			continue
		}
		seen[tl.PluginID] = true
		ids = append(ids, tl.PluginID)
	}
	slices.Sort(ids)
	return ids
}

func (d *Daemon) peerMCPSignature(peer *agentPeer, snap agentMCPSnapshot) string {
	mode := d.sessionMCPMode(peer)
	autoName := "0"
	if peer != nil && d.sessionAutoNameEnabled(peer.id) {
		autoName = "1"
	}
	return "mode=" + mode + ":" + snap.signature + ":autoname=" + autoName
}

func peerMCPSigMode(sig string) string {
	if !strings.HasPrefix(sig, "mode=") {
		return ""
	}
	rest := strings.TrimPrefix(sig, "mode=")
	mode, _, _ := strings.Cut(rest, ":")
	return mode
}

func (d *Daemon) newProjectAgentServer(peer *agentPeer, snap agentMCPSnapshot, enabled bool) (*sdk.Server, string) {
	server := sdk.NewServer(&sdk.Implementation{Name: "mako", Version: config.Version}, &sdk.ServerOptions{
		Logger: d.log,
		Capabilities: &sdk.ServerCapabilities{
			Tools: &sdk.ToolCapabilities{ListChanged: true},
		},
		SetCacheable: func(_ context.Context, _ sdk.Request, c *sdk.Cacheable) { c.TTLMs = 0 },
		Instructions: d.agentInstructions(peer),
	})
	if !enabled {
		return server, agentMCPSigDisabled
	}
	d.registerProjectAgentTools(server, peer, snap)
	return server, d.peerMCPSignature(peer, snap)
}

func (d *Daemon) addDynamicAgentTools(server *sdk.Server, peer *agentPeer, snap agentMCPSnapshot) {
	if d.sessionMCPMode(peer) == agentspec.MCPModeCode {
		return
	}
	for _, spec := range agentToolRegistry {
		if !spec.DynamicDesc || spec.ToolName == "" {
			continue
		}
		if spec.allowedInMCP(d, peer) {
			spec.RegisterMCP(d, server, peer, snap)
		} else {
			server.RemoveTools(spec.ToolName)
		}
	}
}

func (d *Daemon) registerProjectAgentTools(server *sdk.Server, peer *agentPeer, snap agentMCPSnapshot) {
	mode := d.sessionMCPMode(peer)
	if mode == agentspec.MCPModeCode {
		server.RemoveTools(agentMCPAllToolNames...)
		d.addCodeModeTools(server, peer)
		return
	}
	for _, spec := range agentToolRegistry {
		if spec.ToolName == "" {
			continue
		}
		if spec.allowedInMCP(d, peer) {
			spec.RegisterMCP(d, server, peer, snap)
		} else {
			server.RemoveTools(spec.ToolName)
		}
	}
	if mode == agentspec.MCPModeHybrid {
		d.addCodeModeTools(server, peer)
	} else {
		server.RemoveTools(agentCodeModeToolNames...)
	}
}

func (d *Daemon) syncPeerServerLocked(peer *agentPeer, srv *sdk.Server, snap agentMCPSnapshot, enabled bool) {
	d.projectAgents.mu.Lock()
	prev, tracked := peer.servers[srv]
	d.projectAgents.mu.Unlock()
	if !tracked {
		return
	}
	wantSig := d.peerMCPSignature(peer, snap)
	var nextSig string
	switch {
	case !enabled && prev == agentMCPSigDisabled:
		return
	case !enabled:
		srv.RemoveTools(agentMCPAllRemovableToolNames...)
		nextSig = agentMCPSigDisabled
	case prev == agentMCPSigDisabled || peerMCPSigMode(prev) != peerMCPSigMode(wantSig):
		d.registerProjectAgentTools(srv, peer, snap)
		nextSig = wantSig
	case prev != wantSig:
		d.addDynamicAgentTools(srv, peer, snap)
		nextSig = wantSig
	default:
		return
	}
	d.projectAgents.mu.Lock()
	if d.projectAgents.peers[peer.id] == peer && peer.ctx.Err() == nil {
		if _, ok := peer.servers[srv]; ok {
			peer.servers[srv] = nextSig
		}
	}
	d.projectAgents.mu.Unlock()
}

// syncProjectAgents updates every running session's built-in MCP server
// tools, descriptions and per-session MCP configuration files in real time.
func (d *Daemon) syncProjectAgents() {
	// Prime any pending config.json disk reload before acquiring syncMu.
	_ = d.followed()
	d.projectAgents.syncMu.Lock()
	defer d.unlockAndDrainProjectAgents()
	d.syncProjectAgentsLocked()
}

// syncProjectAgentsFromReload is invoked from onConfigReloaded during
// followed(). Storing resyncNeeded before TryLock ensures concurrent reloads
// never suffer a lost wakeup against another holder's unlock, while re-entrant
// calls on the same goroutine return immediately without deadlocking.
func (d *Daemon) syncProjectAgentsFromReload() {
	d.projectAgents.resyncNeeded.Store(true)
	if !d.projectAgents.syncMu.TryLock() {
		return
	}
	defer d.unlockAndDrainProjectAgents()
	d.syncProjectAgentsLocked()
}

func (d *Daemon) unlockAndDrainProjectAgents() {
	for {
		d.projectAgents.syncMu.Unlock()
		if !d.projectAgents.resyncNeeded.Load() {
			return
		}
		if !d.projectAgents.syncMu.TryLock() {
			return
		}
		d.syncProjectAgentsLocked()
	}
}

func (d *Daemon) syncProjectAgentsLocked() {
	for {
		d.projectAgents.resyncNeeded.Store(false)
		d.syncProjectAgentsPassLocked()
		if !d.projectAgents.resyncNeeded.Load() {
			return
		}
	}
}

func (d *Daemon) syncProjectAgentsPassLocked() {
	snap := d.agentMCPSnapshot()
	type tracked struct {
		peer          *agentPeer
		session       *session.Session
		servers       []*sdk.Server
		refresh       func(context.Context, *protocol.SessionInfo)
		leasedRefresh func(context.Context, *protocol.SessionInfo) (mcpLeaseRefreshPlan, bool)
	}
	var list []tracked
	d.projectAgents.mu.Lock()
	for _, peer := range d.projectAgents.peers {
		if peer == nil || peer.ctx.Err() != nil || peer.session == nil {
			continue
		}
		if peer.session.Info().GetState() != protocol.StateRunning {
			continue
		}
		list = append(list, tracked{
			peer:          peer,
			session:       peer.session,
			servers:       slices.Collect(maps.Keys(peer.servers)),
			refresh:       peer.refresh,
			leasedRefresh: peer.leasedRefresh,
		})
	}
	d.projectAgents.mu.Unlock()

	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	type leasedGroupKey struct {
		runDir    string
		canonPath string
	}
	type leasedGroup struct {
		driver  agent.LeasedMCPConfig
		updates []mcpLeaseRefreshUpdate
	}
	leasedGroups := map[leasedGroupKey]*leasedGroup{}
	var leasedOrder []leasedGroupKey

	for _, item := range list {
		info := item.session.Info()
		enabled := d.sessionAgentMCPEnabled(info)
		for _, srv := range item.servers {
			d.syncPeerServerLocked(item.peer, srv, snap, enabled)
		}
		if item.leasedRefresh != nil {
			rctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
			plan, ok := item.leasedRefresh(rctx, info)
			cancel()
			if ok && plan.Driver != nil && plan.CanonPath != "" {
				key := leasedGroupKey{runDir: plan.RunDir, canonPath: plan.CanonPath}
				g := leasedGroups[key]
				if g == nil {
					g = &leasedGroup{driver: plan.Driver}
					leasedGroups[key] = g
					leasedOrder = append(leasedOrder, key)
				}
				g.updates = append(g.updates, plan.Update)
			}
			continue
		}
		if item.refresh != nil {
			rctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
			item.refresh(rctx, info)
			cancel()
		}
	}
	for _, key := range leasedOrder {
		g := leasedGroups[key]
		if err := d.mcpLeases.refreshGroup(g.driver, key.runDir, key.canonPath, g.updates); err != nil {
			d.log.Warn("mcp: leased config refresh rejected", "path", key.canonPath, "err", err)
		}
	}
}
