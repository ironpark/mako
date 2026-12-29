package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/instructions"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/fsutil"
)

var (
	errInstructionPeer      = errors.New("instruction operations are only allowed from local clients or mutually trusted peers")
	errInstructionDirectSSH = &protocol.CodedError{
		Code:    protocol.CodeUnsupported,
		Message: "direct SSH hosts do not run a Mako daemon for agent instructions",
	}
	errInstructionSSHDown = errors.New("the SSH host is not connected")
)

type sessionInstructionState struct {
	text            string
	delivery        agent.InstructionDelivery
	deliveredNative bool
}

type sessionInstructions struct {
	mu    sync.Mutex
	items map[string]sessionInstructionState
}

func (s *sessionInstructions) set(id string, st sessionInstructionState) {
	if id == "" {
		return
	}
	s.mu.Lock()
	if s.items == nil {
		s.items = map[string]sessionInstructionState{}
	}
	s.items[id] = st
	s.mu.Unlock()
}

func (s *sessionInstructions) get(id string) (sessionInstructionState, bool) {
	if id == "" {
		return sessionInstructionState{}, false
	}
	s.mu.Lock()
	st, ok := s.items[id]
	s.mu.Unlock()
	return st, ok
}

func (s *sessionInstructions) delete(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	delete(s.items, id)
	s.mu.Unlock()
}

func (d *Daemon) instructionsDir() string {
	if dir := d.syncDir(); dir != "" {
		return filepath.Join(dir, "instructions")
	}
	dir, _ := config.InstructionsDir()
	return dir
}

const sessionNativeMarkerFile = ".native"

func validSessionInstID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`)
}

func (d *Daemon) sessionInstructionsDir(id string) string {
	if !validSessionInstID(id) {
		return ""
	}
	runDir, err := d.runDir()
	if err != nil || runDir == "" {
		return ""
	}
	return filepath.Join(runDir, "instructions", id)
}

func (d *Daemon) writeSessionNativeMarker(id string, delivery agent.InstructionDelivery) {
	instDir := d.sessionInstructionsDir(id)
	if instDir == "" {
		return
	}
	if err := os.MkdirAll(instDir, 0o700); err != nil {
		d.log.Warn("instructions: failed to create native marker directory", "session", id, "err", err)
		return
	}
	if err := fsutil.WriteMode(filepath.Join(instDir, sessionNativeMarkerFile), []byte(delivery.String()+"\n"), 0o600); err != nil {
		d.log.Warn("instructions: failed to persist native delivery marker", "session", id, "err", err)
	}
}

func readSessionNativeMarker(instDir string) (delivery agent.InstructionDelivery, found bool) {
	if raw, err := os.ReadFile(filepath.Join(instDir, sessionNativeMarkerFile)); err == nil {
		switch strings.TrimSpace(string(raw)) {
		case agent.DeliverySessionHook.String():
			return agent.DeliverySessionHook, true
		case agent.DeliveryNone.String():
			return agent.DeliveryNone, true
		default:
			return agent.DeliverySystemAppend, true
		}
	}
	// Backward compatibility with sessions started before .native was written.
	if fi, err := os.Stat(filepath.Join(instDir, "instructions.md")); err == nil && !fi.IsDir() {
		return agent.DeliverySystemAppend, true
	}
	return agent.DeliveryNone, false
}

func (d *Daemon) restoreSessionInstructions(run, id string) {
	if run == "" || !validSessionInstID(id) {
		return
	}
	deliv, found := readSessionNativeMarker(filepath.Join(run, "instructions", id))
	if !found {
		return
	}
	d.sessionInst.set(id, sessionInstructionState{
		delivery:        deliv,
		deliveredNative: deliv != agent.DeliveryNone,
	})
}

func (d *Daemon) removeSessionInstructionsDir(id string) {
	if instDir := d.sessionInstructionsDir(id); instDir != "" {
		_ = os.RemoveAll(instDir)
	}
}

func (d *Daemon) sessionDeliveredNativeInstructions(id string) bool {
	if st, ok := d.sessionInst.get(id); ok {
		return st.deliveredNative
	}
	instDir := d.sessionInstructionsDir(id)
	if instDir == "" {
		return false
	}
	deliv, found := readSessionNativeMarker(instDir)
	if !found {
		return false
	}
	deliveredNative := deliv != agent.DeliveryNone
	d.sessionInst.set(id, sessionInstructionState{
		delivery:        deliv,
		deliveredNative: deliveredNative,
	})
	return deliveredNative
}

func instructionDeliveryDetail(drv agent.Driver, delivery agent.InstructionDelivery) string {
	if delivery == agent.DeliveryNone {
		return agent.DefaultInstructionDeliveryDetail
	}
	return agent.InstructionDeliveryDetailOf(drv)
}

// effectiveInstructionDelivery determines how instructions will actually be
// delivered for agentName under configured: ACP protocol agents and non-native
// wrapper commands fall back to MCP rather than native system/hook delivery.
func (d *Daemon) effectiveInstructionDelivery(agentName string, configured map[string]agentspec.Agent) (agent.Driver, agent.InstructionDelivery) {
	if a, ok := agentspec.Lookup(agentName, configured); ok {
		if a.IsACP() || len(a.Command) == 0 {
			return nil, agent.DeliveryNone
		}
		progEntry, ok := agentreg.ByProgram(a.Command[0])
		if !ok || progEntry.Driver == nil {
			return nil, agent.DeliveryNone
		}
		deliv := agent.InstructionDeliveryOf(progEntry.Driver)
		if deliv == agent.DeliverySessionHook {
			if _, nativeOK := agentreg.Native(agentName, a.Command[0]); !nativeOK {
				return nil, agent.DeliveryNone
			}
		}
		return progEntry.Driver, deliv
	}
	if drvEntry, ok := agentreg.Lookup(agentName); ok && drvEntry.Driver != nil {
		return drvEntry.Driver, agent.InstructionDeliveryOf(drvEntry.Driver)
	}
	return nil, agent.DeliveryNone
}

func (d *Daemon) instructionDeliveries() []*protocol.InstructionAgentDelivery {
	configured := d.agents()
	all := agentreg.All()
	seen := make(map[string]bool, len(all))
	out := make([]*protocol.InstructionAgentDelivery, 0, len(all))
	for _, drv := range all {
		name := drv.Info().Name
		seen[name] = true
		effDrv, deliv := d.effectiveInstructionDelivery(name, configured)
		out = append(out, &protocol.InstructionAgentDelivery{
			Agent:    name,
			Delivery: deliv.String(),
			Detail:   instructionDeliveryDetail(effDrv, deliv),
		})
	}
	for _, name := range slices.Sorted(maps.Keys(configured)) {
		if seen[name] || name == "" || name == agentspec.ShellName {
			continue
		}
		effDrv, deliv := d.effectiveInstructionDelivery(name, configured)
		out = append(out, &protocol.InstructionAgentDelivery{
			Agent:    name,
			Delivery: deliv.String(),
			Detail:   instructionDeliveryDetail(effDrv, deliv),
		})
	}
	return out
}

// SessionInstructionRequest holds the inputs to ComposeSessionInstructions
// across live session launches, MCP fallbacks, and PreviewInstructions RPCs.
type SessionInstructionRequest struct {
	SessionID   string
	Agent       string
	Profile     string
	Project     string
	Space       string
	Mode        string // "main" (default) or "subagent"
	ParentID    string
	ParentNode  string
	AutoName    bool
	MCPEnabled  bool
	MCPMode     string
	Delivery    agent.InstructionDelivery
	PluginIDs   []string
	SpaceHint   string
	DraftFile   string
	DraftBody   []byte
	ReplaceFile string
}

// ComposedSessionInstructions is the 3-layer assembled instruction output.
type ComposedSessionInstructions struct {
	Text            string
	CoreText        string
	UserResult      instructions.ComposeResult
	Sections        []*protocol.InstructionPreviewSection
	Errors          []*protocol.InstructionFileError
	EstimatedTokens int
	Truncated       bool
}

func (d *Daemon) effectiveAgentMCPMode(agentName, profileName string) string {
	f := d.followed()
	var agentMode, profileMode string
	if a, ok := f.agents[agentName]; ok {
		agentMode = a.MCPMode
		if prof := strings.TrimSpace(profileName); prof != "" {
			for _, p := range a.Profiles {
				if p.Name == prof {
					profileMode = p.MCPMode
					break
				}
			}
		}
	}
	return agentspec.EffectiveMCPMode(f.agentMCPMode, agentMode, profileMode)
}

func (d *Daemon) effectiveAgentMCPEnabled(agentName, profileName string) bool {
	if a, ok := agentspec.Lookup(agentName, d.agents()); ok {
		return d.agentMCPEnabled(profileContextServers(a, profileName))
	}
	return d.agentMCPEnabled(nil)
}

func (d *Daemon) spaceHintForSession(info *protocol.SessionInfo, listTool string) (spaceName, hint string) {
	if info == nil {
		return "", ""
	}
	id, name, why := d.spaceForSession(d.workspace.get(false).GetState(), info)
	if id == "" {
		return "", ""
	}
	// A window writes down the space of a session it started a moment
	// after, so one that no space keeps yet is not told a name.
	in := "one of the user's Mako spaces"
	if why == workspace.ByKeeping {
		in = fmt.Sprintf("the Mako space %q", clipRunes(cmp.Or(name, id), maxSpaceNameHint))
		spaceName = cmp.Or(name, id)
	} else {
		spaceName = name
	}
	addRule := "New projects you add go there unless you name another."
	if why == workspace.ByDefault {
		addRule = "Pass `--space` to place a new project in a specific space; otherwise it follows its repository owner's space or the default."
	}
	hint = fmt.Sprintf(" You are in %s: take \"here\", \"this space\" and the like to mean it. %s The user can move you; the `space` in %s is the one you are in now.", in, addRule, listTool)
	return spaceName, hint
}

func (d *Daemon) coreAgentInstructions(req SessionInstructionRequest) string {
	mode := cmp.Or(strings.TrimSpace(req.Mode), "main")
	if req.ParentID != "" {
		mode = "subagent"
	}
	mcpMode := cmp.Or(req.MCPMode, agentspec.MCPModeTools)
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
	waitTools := agent.WaitGuidanceTools{
		Watch:       watchTool,
		ReadMessage: readMsgTool,
		ReadHistory: readMsgHist,
	}
	var waitGuidance string
	if entry, ok := agentreg.Lookup(req.Agent); ok {
		waitGuidance = agent.WaitGuidanceOf(entry.Driver, waitTools)
	}
	if waitGuidance == "" {
		waitGuidance = fmt.Sprintf("NEVER poll %s in a loop. Incoming messages, child status notes, and %s notifications are delivered automatically once your turn ends. Use %s (non-blocking) to register a one-shot push notification when another agent finishes a turn or prints specific terminal text, or run `mako-msg wait --all-children` as a background shell command for event-driven waiting.", readMsgTool, watchTool, watchTool)
	}
	pluginHint := ""
	if len(req.PluginIDs) > 0 {
		pluginHint = fmt.Sprintf(" Available plugins via CLI (`mako-plugin list`, `mako-plugin help <plugin> [tool]`, `mako-plugin call <plugin> <tool> [--param val | --json ...]`): %s.", strings.Join(req.PluginIDs, ", "))
	}
	projectShellHint := " Manage Mako workspace projects from the shell with `mako-project list`, `mako-project dirs`, and `mako-project add <path-or-git-url> [--dir <base-dir>] [--name <name>] [--space <space>]`."
	projectHint := projectShellHint + " When a command needs a password, token or other secret, never ask the user for it in chat: call request_secret, then run the command with `mako-secret exec --stdin <id> -- <command>` (see its other modes in the tool's description)."
	autoNameHint := ""
	if req.AutoName {
		autoNameHint = fmt.Sprintf(" Automatic session naming is enabled for this session: once your task is clear, you can call %s with a concise task title (3-6 words) to name or refine your session title (user-assigned names are preserved automatically).", renameTool)
	}
	progressHint := fmt.Sprintf(" For any job longer than about a minute, keep your row in the user's agent list live: call %s with done=0 as you start on each new request, after each finished step, before anything slow, and with done equal to total only when the whole job is finished. Count steps, or give a percentage with total=100, and give minutes_left, your honest estimate, every time; raise total if the job grows. Give the address of each GitHub pull request you open, take over or work on again in pull_requests (one given by mistake in drop_pull_requests), and can_close=true with the last report when nothing is unsaved or waits for the user. Do not mention it in replies.", progressTool)
	takenHint := fmt.Sprintf(" Before you start or offer work on a pull request, issue or branch that neither the user nor your parent gave you, check that no other agent has it: look at names and branches in %s (including idle and waiting agents), and where permitted call %s with turns=0 first when those do not tell. `git worktree list` and uncommitted changes may hint at work outside Mako, but do not prove ownership. If another agent has it, leave it and tell the user.", listTool, readTool)
	parentLabel := req.ParentID
	if parentLabel != "" && req.ParentNode != "" {
		parentLabel = fmt.Sprintf("%s (on %s)", req.ParentID, d.nodeName(req.ParentNode))
	}
	sessionID := cmp.Or(req.SessionID, "<session-id>")
	nodeName := d.nodeName(d.config().NodeID)
	if isCodeOnly {
		return fmt.Sprintf("You are Mako session %s (mode=%s, AGENT_MAKO_SESSION=%s, AGENT_MAKO_MODE=%s) on node %s in project %s. Parent session: %s. Mako is running in Code Mode: use `search_mako_api` (supports comma-separated namespaces like `browser,ui`) to inspect `mako.*` and `run_mako_script` to run inline JS/TS or project `.js`/`.ts` files (with optional `args` exposed as `mako.args`). Structure multi-step pipelines in one script using helper functions, top-level `await`, `Promise.all`/`mako.map`, `mako.retry`, `mako.sleep`/`mako.waitFor`, in-script filtering, and `return` rather than making one-call turns. %s Report results to your parent with `mako.messages.send`. Never ask the user for secrets in chat: call `mako.secrets.request` and run commands via `mako-secret exec --stdin <id> -- <command>`.%s%s%s",
			sessionID, mode, sessionID, mode, nodeName, req.Project, parentLabel, waitGuidance, req.SpaceHint+projectShellHint, pluginHint, autoNameHint+progressHint+takenHint)
	}
	codeModeHint := ""
	if mcpMode == agentspec.MCPModeHybrid {
		codeModeHint = " For multi-step or batched Mako pipelines, prefer `search_mako_api` + `run_mako_script` (inline `code` or a project `.js`/`.ts` `file`) to chain `mako.*` calls with helper functions, `Promise.all`/`mako.map`, `mako.retry`, `mako.sleep`/`mako.waitFor`, and in-script filtering in a single turn."
	}
	return fmt.Sprintf("You are Mako session %s (mode=%s, AGENT_MAKO_SESSION=%s, AGENT_MAKO_MODE=%s) on node %s in project %s. Parent session: %s. Before delegating, use list_agent_profiles to inspect spawnable agent configurations and profile presets (on this node and other nodes of this project, with descriptions, models, efforts and YOLO settings), or list_agents to inspect active project sessions and project nodes. Choose a spawnable preset whose specialties match the task, then pass its agent and profile names to spawn_agent (omit profile for an agent default; pass node and optionally folder to spawn on another node of this project). Use send_message to communicate, with agents of this project on other nodes too, which list_agents lists with their node. %s Report results to the parent with send_message. Of an agent you spawned that waits on the user, or exits without reporting, you hear in a Mako note. stop_agent only stops agents you spawned (locally or on other nodes) or that the user put in your team. The mako window's layout is a document you read with get_layout and list_blocks; set_layout, patch_layout and undo_layout change it once the user allows, and only what the user keeps stays. show_ui shows a block of UI of yours in the window (including embedded live browser views via {kind:\"browser\", url:\"http://localhost:3000\", height:480} or {kind:\"browser\", tabId:\"...\"}); the user's taps on it come back to you as messages from the window; update_ui and close_ui change and close it. Use browser_navigate, browser_snapshot, browser_click, browser_type, browser_press_key, browser_evaluate, browser_screenshot, browser_console_messages, and browser_tabs to open and control isolated in-app browser tabs (use refs from browser_snapshot to click/type). A UI to keep is a plugin: list_blocks names the folder to write one into.%s%s%s%s",
		sessionID, mode, sessionID, mode, nodeName, req.Project, parentLabel, waitGuidance, req.SpaceHint+projectHint, pluginHint, autoNameHint+progressHint+takenHint, codeModeHint)
}

func projectDisplayName(projectPath string) string {
	p := strings.TrimSpace(projectPath)
	if p == "" {
		return ""
	}
	base := filepath.Base(filepath.Clean(p))
	if base == "." || base == string(filepath.Separator) {
		return p
	}
	return base
}

// ComposeSessionInstructions assembles Layer 1 (Mako Core when MCP is enabled),
// Layer 2 (built-in Chat Capabilities such as chat-tex.md, active even when MCP
// is off), and Layer 3 (user ~/.mako/instructions/*.md files matching agent /
// profile). Broken user files are reported in Errors and skipped fail-open.
func (d *Daemon) ComposeSessionInstructions(ctx context.Context, req SessionInstructionRequest) ComposedSessionInstructions {
	var out ComposedSessionInstructions

	// Layer 1: Mako Core Instructions (only when Mako tools / MCP are enabled).
	if req.MCPEnabled {
		core := d.coreAgentInstructions(req)
		out.CoreText = core
		out.Sections = append(out.Sections, &protocol.InstructionPreviewSection{
			Id:              "mako-core",
			Name:            "Mako Core",
			Layer:           "core",
			Text:            core,
			EstimatedTokens: int32(instructions.EstimateTokens(core)),
		})
	}

	// Layer 2 (built-in Chat Capabilities) + Layer 3 (user instructions).
	files, broken := instructions.LoadAll(d.instructionsDir())
	draftFile := strings.TrimSpace(req.DraftFile)
	replaceFile := strings.TrimSpace(req.ReplaceFile)
	if replaceFile != "" {
		filtered := make([]*instructions.Instruction, 0, len(files))
		for _, f := range files {
			if f != nil && f.Filename == replaceFile {
				continue
			}
			filtered = append(filtered, f)
		}
		files = filtered
	}
	for _, b := range broken {
		if (draftFile != "" && b.Filename == draftFile) || (replaceFile != "" && b.Filename == replaceFile) {
			continue
		}
		out.Errors = append(out.Errors, &protocol.InstructionFileError{
			File:    cmp.Or(b.Filename, b.Path),
			Message: b.Err.Error(),
		})
	}
	if draftFile != "" {
		draft, err := instructions.Parse(draftFile, req.DraftBody)
		if err != nil {
			out.Errors = append(out.Errors, &protocol.InstructionFileError{
				File:    draftFile,
				Message: err.Error(),
			})
		} else {
			files = instructions.WithDraft(files, draft)
		}
	}

	mcpMode := ""
	if req.MCPEnabled {
		mcpMode = cmp.Or(req.MCPMode, agentspec.MCPModeTools)
	}
	instCtx := instructions.Context{
		Agent:       req.Agent,
		Profile:     req.Profile,
		Mode:        cmp.Or(strings.TrimSpace(req.Mode), "main"),
		Project:     projectDisplayName(req.Project),
		ProjectPath: req.Project,
		Space:       req.Space,
		Node:        d.nodeName(d.config().NodeID),
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		Date:        time.Now().Format("2006-01-02"),
		MCPEnabled:  req.MCPEnabled,
		MCPMode:     mcpMode,
		Delivery:    req.Delivery.String(),
	}
	userRes := instructions.ComposeWithContext(ctx, files, instCtx)
	out.UserResult = userRes
	out.Truncated = userRes.Truncated
	for _, fe := range userRes.Errors {
		out.Errors = append(out.Errors, &protocol.InstructionFileError{
			File:    fe.Filename,
			Message: fe.Err.Error(),
		})
	}
	for _, sec := range userRes.Sections {
		layer := "user"
		if sec.Builtin {
			layer = "builtin"
		}
		out.Sections = append(out.Sections, &protocol.InstructionPreviewSection{
			Id:              sec.Filename,
			Name:            sec.Name,
			Layer:           layer,
			Text:            sec.Text,
			EstimatedTokens: int32(sec.EstimatedTokens),
		})
	}

	var parts []string
	if out.CoreText != "" {
		parts = append(parts, out.CoreText)
	}
	if userRes.Text != "" {
		parts = append(parts, userRes.Text)
	}
	out.Text = strings.Join(parts, "\n\n")
	out.EstimatedTokens = instructions.EstimateTokens(out.Text)
	return out
}

func (d *Daemon) usablePluginIDsForSession(id string, info *protocol.SessionInfo, sandboxed bool) []string {
	if d.plugins == nil || sandboxed || info == nil {
		return nil
	}
	allow := d.sessionPluginAllowByID(id)
	scopeCtx := d.sessionScopeContext(id, info)
	seen := map[string]bool{}
	var pluginIDs []string
	for _, tl := range d.plugins.Tools() {
		if !allow(tl.PluginID, tl.ID) || !toolUsableInScope(tl.Scope, scopeCtx) || seen[tl.PluginID] {
			continue
		}
		seen[tl.PluginID] = true
		pluginIDs = append(pluginIDs, tl.PluginID)
	}
	slices.Sort(pluginIDs)
	return pluginIDs
}

func (d *Daemon) sessionInstructionRequestForPeer(peer *agentPeer) SessionInstructionRequest {
	info := peer.session.Info()
	parent, parentNode := d.leadOf(peer)
	mode := "main"
	if parent != "" {
		mode = "subagent"
	}
	mcpMode := d.sessionMCPMode(peer)
	listTool := "list_agents"
	if mcpMode == agentspec.MCPModeCode {
		listTool = "`mako.agents.list`"
	}
	spaceName, spaceHint := d.spaceHintForSession(info, listTool)
	_, delivery := d.effectiveInstructionDelivery(info.GetAgent(), d.agents())
	st, ok := d.sessionInst.get(peer.id)
	if !ok {
		d.sessionDeliveredNativeInstructions(peer.id)
		st, ok = d.sessionInst.get(peer.id)
	}
	if ok {
		delivery = st.delivery
	}
	return SessionInstructionRequest{
		SessionID:  peer.id,
		Agent:      info.GetAgent(),
		Profile:    info.GetProfile(),
		Project:    info.GetProject(),
		Space:      spaceName,
		Mode:       mode,
		ParentID:   parent,
		ParentNode: parentNode,
		AutoName:   d.sessionAutoNameEnabled(peer.id) && !d.sessionHasCustomUserName(peer.id),
		MCPEnabled: d.sessionAgentMCPEnabled(info),
		MCPMode:    mcpMode,
		Delivery:   delivery,
		PluginIDs:  d.usablePluginIDs(peer),
		SpaceHint:  spaceHint,
	}
}

func (d *Daemon) sessionInstructionRequestForLaunch(id string, req *protocol.OpenSession, launch *agentspec.Launch, parent, parentNode string, sandboxed bool, delivery agent.InstructionDelivery) SessionInstructionRequest {
	agentName := req.GetAgent()
	profile := req.GetProfile()
	mcpEnabled := d.agentMCPEnabled(launch.ContextServers)
	mcpMode := d.effectiveAgentMCPMode(agentName, profile)
	listTool := "list_agents"
	if mcpMode == agentspec.MCPModeCode {
		listTool = "`mako.agents.list`"
	}
	synthInfo := &protocol.SessionInfo{
		Id:              id,
		NodeId:          d.config().NodeID,
		Agent:           agentName,
		Profile:         profile,
		Project:         req.GetProject(),
		Worktree:        req.GetWorktree(),
		ParentSessionId: parent,
		ParentNodeId:    parentNode,
	}
	spaceName, spaceHint := d.spaceHintForSession(synthInfo, listTool)
	pluginIDs := d.usablePluginIDsForSession(id, synthInfo, sandboxed)

	mode := "main"
	if parent != "" {
		mode = "subagent"
	}
	return SessionInstructionRequest{
		SessionID:  id,
		Agent:      agentName,
		Profile:    profile,
		Project:    req.GetProject(),
		Space:      spaceName,
		Mode:       mode,
		ParentID:   parent,
		ParentNode: parentNode,
		AutoName: (req.GetAutoName() || d.sessionAutoNameEnabled(id)) &&
			strings.TrimSpace(req.GetName()) == "" && !d.sessionHasCustomUserName(id),
		MCPEnabled: mcpEnabled,
		MCPMode:    mcpMode,
		Delivery:   delivery,
		PluginIDs:  pluginIDs,
		SpaceHint:  spaceHint,
	}
}

// attachSessionInstructions composes Layer 1 + Layer 2 + Layer 3 instructions
// and attaches them to launch via the driver's native InstructionDeliverer
// when supported. hooksAttached reports whether native hooks were actually
// installed on launch (required for DeliverySessionHook). Returns a cleanup
// function for per-session files/state.
func (d *Daemon) attachSessionInstructions(ctx context.Context, id string, req *protocol.OpenSession, launch *agentspec.Launch, parent, parentNode string, sandboxed, hooksAttached bool) func() {
	noop := func() {}
	if len(launch.Command) == 0 {
		return noop
	}
	entry, ok := agentreg.ByProgram(launch.Command[0])
	if !ok || entry.Driver == nil {
		return noop
	}
	deliverer, ok := entry.Driver.(agent.InstructionDeliverer)
	if !ok {
		return noop
	}
	delivery := deliverer.InstructionDelivery()
	if delivery == agent.DeliveryNone {
		return noop
	}

	sreq := d.sessionInstructionRequestForLaunch(id, req, launch, parent, parentNode, sandboxed, delivery)
	composed := d.ComposeSessionInstructions(ctx, sreq)
	for _, ferr := range composed.Errors {
		d.log.Warn("instructions: skipped broken instruction file", "session", id, "file", ferr.GetFile(), "err", ferr.GetMessage())
	}
	if strings.TrimSpace(composed.Text) == "" {
		return noop
	}

	switch delivery {
	case agent.DeliverySystemAppend:
		instDir := d.sessionInstructionsDir(id)
		if instDir == "" {
			d.log.Warn("instructions: no run directory for session instructions", "session", id)
			return noop
		}
		if err := os.MkdirAll(instDir, 0o700); err != nil {
			d.log.Warn("instructions: failed to create session instructions directory", "session", id, "err", err)
			return noop
		}
		recorded, fresh := d.keepsRecordedInstructions(ctx, entry.Driver, &launch.Launch)
		candidate := launch.Launch
		if len(fresh) > 0 {
			candidate.Command = slices.Insert(slices.Clone(candidate.Command), 1, fresh...)
		}
		if deliverer.WithInstructions(&candidate, composed.Text, instDir) {
			launch.Launch = candidate
			if recorded {
				// The agent may pass over what was just attached, so MCP
				// goes on carrying the full instructions.
				delivery = agent.DeliveryNone
			}
			d.sessionInst.set(id, sessionInstructionState{
				text:            composed.Text,
				delivery:        delivery,
				deliveredNative: !recorded,
			})
			d.writeSessionNativeMarker(id, delivery)
			return func() {
				d.sessionInst.delete(id)
				_ = os.RemoveAll(instDir)
			}
		}
		_ = os.RemoveAll(instDir)
		return noop

	case agent.DeliverySessionHook:
		// Hook-based delivery (e.g. agy SessionStart --inject) requires both an
		// active hook listener and hooks actually attached to this launch;
		// without them, fall back to MCP instructions.
		if !hooksAttached || d.hookCommand == "" || d.hookRun == "" {
			return noop
		}
		if deliverer.WithInstructions(&launch.Launch, composed.Text, "") {
			d.sessionInst.set(id, sessionInstructionState{
				text:            composed.Text,
				delivery:        delivery,
				deliveredNative: true,
			})
			d.writeSessionNativeMarker(id, delivery)
			return func() {
				d.sessionInst.delete(id)
				d.removeSessionInstructionsDir(id)
			}
		}
		return noop
	}
	return noop
}

// keepsRecordedInstructions reports whether l continues a conversation that
// keeps the instructions it started with over l's. When the agent has a
// supported option to read l's instead, it returns recorded=false and the
// option tokens in fresh without mutating l.
func (d *Daemon) keepsRecordedInstructions(ctx context.Context, driver agent.Driver, l *agent.Launch) (recorded bool, fresh []string) {
	recorder, ok := driver.(agent.InstructionRecorder)
	if !ok {
		return false, nil
	}
	recorded, fresh = recorder.RecordedInstructions(l.Command)
	if !recorded || len(fresh) == 0 {
		return recorded, nil
	}
	res := d.probes.ProbeFlag(ctx, agent.ProbeRequest{
		Program: l.Command[0],
		Env:     agent.SanitizeEnvMap(l.Env),
	}, fresh[0])
	switch res.Status {
	case agent.SupportedFalse:
		// A version without the option does not record instructions either.
		return false, nil
	case agent.SupportedUnknown:
		d.log.Warn("instructions: agent may keep the instructions its conversation started with",
			"program", l.Command[0], "flag", fresh[0], "status", res.Status.String(), "detail", res.Detail)
		return true, nil
	}
	return false, fresh
}

type sessionStartInstructionReplier interface {
	SessionStartReply(text string) []byte
}

// replySessionStartInstructions serves composed session instructions on a
// DeliverySessionHook driver's SessionStart --inject hook (e.g. agy).
func (d *Daemon) replySessionStartInstructions(ctx context.Context, conn net.Conn, s *session.Session, agentName string, msg hookMessage) {
	if !msg.Inject || s == nil {
		return
	}
	replier, ok := agentreg.As[sessionStartInstructionReplier](agentName)
	if !ok {
		return
	}
	var text string
	if st, found := d.sessionInst.get(s.ID()); found && st.text != "" {
		text = st.text
	} else {
		// Compose on the fly if the session was reattached across a daemon
		// restart or started a fresh conversation (/new).
		info := s.Info()
		peer := d.projectAgents.peer(s.ID())
		var sreq SessionInstructionRequest
		if peer != nil && peer.session != nil {
			sreq = d.sessionInstructionRequestForPeer(peer)
			sreq.Delivery = agent.DeliverySessionHook
		} else {
			mcpMode := d.effectiveAgentMCPMode(info.GetAgent(), info.GetProfile())
			listTool := "list_agents"
			if mcpMode == agentspec.MCPModeCode {
				listTool = "`mako.agents.list`"
			}
			spaceName, spaceHint := d.spaceHintForSession(info, listTool)
			parent := info.GetParentSessionId()
			mode := "main"
			if parent != "" {
				mode = "subagent"
			}
			sreq = SessionInstructionRequest{
				SessionID:  s.ID(),
				Agent:      info.GetAgent(),
				Profile:    info.GetProfile(),
				Project:    info.GetProject(),
				Space:      spaceName,
				Mode:       mode,
				ParentID:   parent,
				ParentNode: info.GetParentNodeId(),
				AutoName:   d.sessionAutoNameEnabled(s.ID()) && !d.sessionHasCustomUserName(s.ID()),
				MCPEnabled: d.sessionAgentMCPEnabled(info),
				MCPMode:    mcpMode,
				Delivery:   agent.DeliverySessionHook,
				PluginIDs:  d.usablePluginIDsForSession(s.ID(), info, d.sandboxed(s.ID())),
				SpaceHint:  spaceHint,
			}
		}
		text = d.ComposeSessionInstructions(ctx, sreq).Text
	}
	out := replier.SessionStartReply(text)
	if len(out) == 0 {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(offerBudget))
	if err := json.NewEncoder(conn).Encode(hookReply{Output: out}); err != nil {
		d.log.Warn("instructions: failed to send SessionStart hook reply", "session", s.ID(), "err", err)
		return
	}
	d.sessionInst.set(s.ID(), sessionInstructionState{
		text:            text,
		delivery:        agent.DeliverySessionHook,
		deliveredNative: true,
	})
	d.writeSessionNativeMarker(s.ID(), agent.DeliverySessionHook)
}

// --- RPC Handlers ---

func (d *Daemon) denyInstructionDirectSSH(nodeID string) error {
	switch {
	case !d.isDirectSSH(nodeID):
		return nil
	case d.ssh.mode(strings.TrimSpace(nodeID)) == sshremote.FeatureSSHDirect:
		return errInstructionDirectSSH
	default:
		return errInstructionSSHDown
	}
}

func serveInstruction[Req routed, Reply proto.Message](d *Daemon, ctx context.Context, stream *transport.Stream, env *protocol.Envelope,
	fromPeer bool, replyType protocol.Type, work func(context.Context, Req) (Reply, error)) error {
	if !d.peerAllowed(ctx, fromPeer) {
		return errInstructionPeer
	}
	req, err := protocol.Body[Req](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if err := d.denyInstructionDirectSSH(req.GetNodeId()); err != nil {
		return err
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply Reply
	if d.local(req.GetNodeId()) {
		reply, err = work(reqCtx, req)
	} else {
		reply, err = forward[Reply](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(replyType, env.GetId(), reply)
}

func instructionInfoProto(inst *instructions.Instruction, includeContent bool) *protocol.InstructionInfo {
	info := &protocol.InstructionInfo{
		File:            inst.Filename,
		Name:            inst.DisplayName(),
		Description:     inst.Description,
		Enabled:         inst.Enabled,
		Order:           int32(inst.Order),
		Agents:          slices.Clone(inst.Agents),
		ExcludeAgents:   slices.Clone(inst.ExcludeAgents),
		Builtin:         inst.Builtin,
		Overridden:      inst.Overridden,
		Partial:         inst.Partial,
		Path:            inst.Path,
		EstimatedTokens: int32(instructions.EstimateTokens(inst.Body)),
	}
	if includeContent {
		if len(inst.Raw) > 0 {
			info.Content = bytes.Clone(inst.Raw)
		}
		if inst.Builtin {
			info.BuiltinContent = instructions.BuiltinSource(inst.Filename)
		}
	}
	return info
}

func instructionTier(info *protocol.InstructionInfo) int {
	if info.GetBuiltin() {
		return 0
	}
	if info.GetPartial() {
		return 2
	}
	return 1
}

func (d *Daemon) listInstructionsLocal(req *protocol.ListInstructions) (*protocol.Instructions, error) {
	dir := d.instructionsDir()
	files, broken := instructions.LoadAll(dir)
	includeContent := req.GetIncludeContent()

	items := make([]*protocol.InstructionInfo, 0, len(files)+len(broken))
	for _, inst := range files {
		items = append(items, instructionInfoProto(inst, includeContent))
	}
	var readErr string
	for _, b := range broken {
		if b.Filename == "" {
			if readErr == "" && b.Err != nil {
				readErr = b.Err.Error()
			}
			continue
		}
		isBuiltin := instructions.IsBuiltin(b.Filename)
		info := &protocol.InstructionInfo{
			File:       b.Filename,
			Name:       instructions.Stem(b.Filename),
			Builtin:    isBuiltin,
			Overridden: isBuiltin,
			Partial:    instructions.IsPartialFilename(b.Filename),
			Path:       b.Path,
			ParseError: b.Err.Error(),
		}
		if includeContent {
			if raw, err := readBoundedRegularFile(b.Path, instructions.MaxFileBytes); err == nil {
				info.Content = raw
			}
			if isBuiltin {
				info.BuiltinContent = instructions.BuiltinSource(b.Filename)
			}
		}
		items = append(items, info)
	}
	slices.SortFunc(items, func(a, b *protocol.InstructionInfo) int {
		return cmp.Or(
			cmp.Compare(instructionTier(a), instructionTier(b)),
			cmp.Compare(a.GetOrder(), b.GetOrder()),
			strings.Compare(a.GetFile(), b.GetFile()),
		)
	})

	return &protocol.Instructions{
		Items:      items,
		Deliveries: d.instructionDeliveries(),
		ReadError:  readErr,
		Dir:        dir,
	}, nil
}

func checkInstructionLibraryBudget(dir, targetFile, replaceFile string, newBytes int64) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if newBytes > syncstate.MaxSyncedInstructionsBytes {
				return fmt.Errorf("instruction library size limit exceeded: maximum %d bytes total", syncstate.MaxSyncedInstructionsBytes)
			}
			return nil
		}
		return err
	}
	count := 0
	var totalBytes int64
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !syncstate.ValidInstructionFilename(name) {
			continue
		}
		if name == targetFile || (replaceFile != "" && name == replaceFile) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		count++
		totalBytes += fi.Size()
	}
	if count+1 > syncstate.MaxSyncedInstructions {
		return fmt.Errorf("instruction library limit exceeded: maximum %d files allowed", syncstate.MaxSyncedInstructions)
	}
	if totalBytes+newBytes > syncstate.MaxSyncedInstructionsBytes {
		return fmt.Errorf("instruction library size limit exceeded: maximum %d bytes total", syncstate.MaxSyncedInstructionsBytes)
	}
	return nil
}

func (d *Daemon) saveInstructionLocal(req *protocol.SaveInstruction) (*protocol.InstructionSaved, error) {
	file := strings.TrimSpace(req.GetFile())
	if !instructions.ValidFilename(file) {
		return nil, fmt.Errorf("invalid instruction filename %q: must match ^_?[a-z0-9][a-z0-9._-]{0,63}\\.md$", req.GetFile())
	}
	replaceFile := strings.TrimSpace(req.GetReplaceFile())
	if replaceFile == file {
		replaceFile = ""
	}
	if replaceFile != "" && !instructions.ValidFilename(replaceFile) {
		return nil, fmt.Errorf("invalid replace_file filename %q: must match ^_?[a-z0-9][a-z0-9._-]{0,63}\\.md$", req.GetReplaceFile())
	}

	checkOnly := req.GetCheckOnly()
	createOnly := req.GetCreateOnly()
	hasSetEnabled := req.SetEnabled != nil

	if hasSetEnabled {
		if len(req.GetContent()) > 0 {
			return nil, errors.New("set_enabled cannot be combined with non-empty content")
		}
		if createOnly {
			return nil, errors.New("set_enabled cannot be combined with create_only")
		}
		if replaceFile != "" {
			return nil, errors.New("set_enabled cannot be combined with replace_file")
		}
		return d.toggleInstructionEnabledLocal(file, req.GetSetEnabled(), checkOnly)
	}

	content := req.GetContent()
	if len(content) > instructions.MaxFileBytes {
		return nil, fmt.Errorf("instruction %q is %d bytes; maximum allowed is %d bytes", file, len(content), instructions.MaxFileBytes)
	}
	inst, err := instructions.Parse(file, content)
	if err != nil {
		return nil, fmt.Errorf("invalid instruction %q: %w", file, err)
	}
	if instructions.IsBuiltin(file) {
		inst.Builtin = true
		inst.Overridden = true
	}
	if checkOnly && !createOnly && replaceFile == "" {
		return &protocol.InstructionSaved{Item: instructionInfoProto(inst, false)}, nil
	}

	dir := d.instructionsDir()
	if dir == "" {
		return nil, errors.New("no instructions directory configured")
	}

	// Refresh config before acquiring applyMu (followed() must not run under applyMu).
	_ = d.followed()
	d.agentSync.applyMu.Lock()

	dst := filepath.Join(dir, file)
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("refusing to overwrite symlink at %s", file)
		}
		if createOnly || replaceFile != "" {
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("instruction %q already exists", file)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}

	if replaceFile != "" {
		src := filepath.Join(dir, replaceFile)
		fi, err := os.Lstat(src)
		if err != nil {
			d.agentSync.applyMu.Unlock()
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("instruction %q does not exist", replaceFile)
			}
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("refusing to remove symlink at %s", replaceFile)
		}
	}

	if err := checkInstructionLibraryBudget(dir, file, replaceFile, int64(len(content))); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	if checkOnly {
		d.agentSync.applyMu.Unlock()
		return &protocol.InstructionSaved{Item: instructionInfoProto(inst, false)}, nil
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	if err := fsutil.Write(dst, content); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	if replaceFile != "" {
		src := filepath.Join(dir, replaceFile)
		if err := os.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(dst)
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("remove %s during rename: %w", replaceFile, err)
		}
	}
	inst.Path = dst
	if d.syncsAgentsSnapshot() {
		d.captureLocalAgentConfigLocked()
	}
	d.agentSync.applyMu.Unlock()

	d.changes.fireConfig()
	d.pokeStatus()
	return &protocol.InstructionSaved{Item: instructionInfoProto(inst, true)}, nil
}

func (d *Daemon) toggleInstructionEnabledLocal(file string, targetEnabled, checkOnly bool) (*protocol.InstructionSaved, error) {
	dir := d.instructionsDir()
	if dir == "" {
		return nil, errors.New("no instructions directory configured")
	}

	_ = d.followed()
	d.agentSync.applyMu.Lock()

	dst := filepath.Join(dir, file)
	fi, err := os.Lstat(dst)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}

	var inst *instructions.Instruction
	unmodified := false // a built-in as shipped, but for being on or off
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("refusing to modify symlink at %s", file)
		}
		raw, rerr := readBoundedRegularFile(dst, instructions.MaxFileBytes)
		if rerr != nil {
			d.agentSync.applyMu.Unlock()
			return nil, rerr
		}
		parsed, perr := instructions.Parse(file, raw)
		if perr != nil {
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("cannot toggle broken instruction %q: %w", file, perr)
		}
		builtinInst := instructions.Builtin(file)
		if builtinInst != nil {
			parsed.Enabled = builtinInst.Enabled
			unmodified = bytes.Equal(instructions.Format(parsed), instructions.Format(builtinInst))
		}
		parsed.Enabled = targetEnabled

		// When toggling an unmodified built-in override back to its default,
		// remove the override file so the clean built-in is restored.
		if unmodified && targetEnabled == builtinInst.Enabled {
			if checkOnly {
				d.agentSync.applyMu.Unlock()
				return &protocol.InstructionSaved{Item: instructionInfoProto(builtinInst, false)}, nil
			}
			if rerr := os.Remove(dst); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				d.agentSync.applyMu.Unlock()
				return nil, rerr
			}
			if d.syncsAgentsSnapshot() {
				d.captureLocalAgentConfigLocked()
			}
			d.agentSync.applyMu.Unlock()
			d.changes.fireConfig()
			d.pokeStatus()
			return &protocol.InstructionSaved{Item: instructionInfoProto(builtinInst, true)}, nil
		}
		inst = parsed
	} else {
		builtinInst := instructions.Builtin(file)
		if builtinInst == nil {
			d.agentSync.applyMu.Unlock()
			return nil, fmt.Errorf("instruction %q does not exist", file)
		}
		if builtinInst.Enabled == targetEnabled {
			d.agentSync.applyMu.Unlock()
			return &protocol.InstructionSaved{Item: instructionInfoProto(builtinInst, !checkOnly)}, nil
		}
		inst = builtinInst
		inst.Enabled = targetEnabled
		unmodified = true
	}

	formatted := instructions.Format(inst)
	if unmodified {
		// A copy of the text would keep it from following later versions.
		formatted = instructions.FormatSwitch(targetEnabled)
	}
	if len(formatted) > instructions.MaxFileBytes {
		d.agentSync.applyMu.Unlock()
		return nil, fmt.Errorf("instruction %q is %d bytes; maximum allowed is %d bytes", file, len(formatted), instructions.MaxFileBytes)
	}
	if err := checkInstructionLibraryBudget(dir, file, "", int64(len(formatted))); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	inst.Raw = formatted
	if instructions.IsBuiltin(file) {
		inst.Builtin = true
		inst.Overridden = true
	}
	if checkOnly {
		d.agentSync.applyMu.Unlock()
		return &protocol.InstructionSaved{Item: instructionInfoProto(inst, false)}, nil
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	if err := fsutil.Write(dst, formatted); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	inst.Path = dst
	if d.syncsAgentsSnapshot() {
		d.captureLocalAgentConfigLocked()
	}
	d.agentSync.applyMu.Unlock()

	d.changes.fireConfig()
	d.pokeStatus()
	return &protocol.InstructionSaved{Item: instructionInfoProto(inst, true)}, nil
}

func (d *Daemon) deleteInstructionLocal(req *protocol.DeleteInstruction) (*protocol.InstructionDeleted, error) {
	file := strings.TrimSpace(req.GetFile())
	if !instructions.ValidFilename(file) {
		return nil, fmt.Errorf("invalid instruction filename %q", req.GetFile())
	}
	dir := d.instructionsDir()
	if dir == "" {
		return nil, errors.New("no instructions directory configured")
	}

	_ = d.followed()
	d.agentSync.applyMu.Lock()
	dst := filepath.Join(dir, file)
	if err := os.Remove(dst); err != nil {
		d.agentSync.applyMu.Unlock()
		return nil, err
	}
	if d.syncsAgentsSnapshot() {
		d.captureLocalAgentConfigLocked()
	}
	d.agentSync.applyMu.Unlock()

	d.changes.fireConfig()
	d.pokeStatus()
	return &protocol.InstructionDeleted{
		File:            file,
		RestoredBuiltin: instructions.IsBuiltin(file),
	}, nil
}

func (d *Daemon) previewInstructionsLocal(ctx context.Context, req *protocol.PreviewInstructions) (*protocol.InstructionPreview, error) {
	agentName := strings.TrimSpace(req.GetAgent())
	profile := strings.TrimSpace(req.GetProfile())
	effDrv, delivery := d.effectiveInstructionDelivery(agentName, d.agents())

	mcpEnabled := d.effectiveAgentMCPEnabled(agentName, profile)
	if req.McpEnabled != nil {
		mcpEnabled = req.GetMcpEnabled()
	}
	mcpMode := d.effectiveAgentMCPMode(agentName, profile)
	listTool := "list_agents"
	if mcpMode == agentspec.MCPModeCode {
		listTool = "`mako.agents.list`"
	}
	space := strings.TrimSpace(req.GetSpace())
	spaceHint := ""
	if space == "" && strings.TrimSpace(req.GetProject()) != "" {
		synth := &protocol.SessionInfo{
			NodeId:  d.config().NodeID,
			Agent:   agentName,
			Profile: profile,
			Project: req.GetProject(),
		}
		space, spaceHint = d.spaceHintForSession(synth, listTool)
	}

	sreq := SessionInstructionRequest{
		Agent:       agentName,
		Profile:     profile,
		Project:     strings.TrimSpace(req.GetProject()),
		Space:       space,
		Mode:        cmp.Or(strings.TrimSpace(req.GetMode()), "main"),
		MCPEnabled:  mcpEnabled,
		MCPMode:     mcpMode,
		Delivery:    delivery,
		SpaceHint:   spaceHint,
		DraftFile:   strings.TrimSpace(req.GetDraftFile()),
		DraftBody:   req.GetDraftBody(),
		ReplaceFile: strings.TrimSpace(req.GetReplaceFile()),
	}
	composed := d.ComposeSessionInstructions(ctx, sreq)
	return &protocol.InstructionPreview{
		Text:            composed.Text,
		Delivery:        delivery.String(),
		DeliveryDetail:  instructionDeliveryDetail(effDrv, delivery),
		EstimatedTokens: int32(composed.EstimatedTokens),
		Truncated:       composed.Truncated,
		Sections:        composed.Sections,
		Errors:          composed.Errors,
	}, nil
}

func (d *Daemon) handleListInstructions(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveInstruction(d, ctx, stream, env, fromPeer, protocol.TypeInstructions, func(_ context.Context, req *protocol.ListInstructions) (*protocol.Instructions, error) {
		return d.listInstructionsLocal(req)
	})
}

func (d *Daemon) handleSaveInstruction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveInstruction(d, ctx, stream, env, fromPeer, protocol.TypeInstructionSaved, func(_ context.Context, req *protocol.SaveInstruction) (*protocol.InstructionSaved, error) {
		return d.saveInstructionLocal(req)
	})
}

func (d *Daemon) handleDeleteInstruction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveInstruction(d, ctx, stream, env, fromPeer, protocol.TypeInstructionDeleted, func(_ context.Context, req *protocol.DeleteInstruction) (*protocol.InstructionDeleted, error) {
		return d.deleteInstructionLocal(req)
	})
}

func (d *Daemon) handlePreviewInstructions(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveInstruction(d, ctx, stream, env, fromPeer, protocol.TypeInstructionPreview, func(reqCtx context.Context, req *protocol.PreviewInstructions) (*protocol.InstructionPreview, error) {
		return d.previewInstructionsLocal(reqCtx, req)
	})
}
