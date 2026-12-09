package daemon

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Shared permission handling (policy + YOLO + interactive approval card) -----

type acpPermOption struct {
	id   string
	name string
	kind string // "allow_once", "allow_always", "reject_once", "reject_always"
}

func (b *acpBridge) resolvePermission(
	ctx context.Context,
	toolName, acpKind, title string,
	rawInput []byte,
	locations []string,
	options []acpPermOption,
) (selectedID string, cancelled bool) {
	protoOpts := make([]acpproto.PermOption, len(options))
	for i, o := range options {
		protoOpts[i] = acpproto.PermOption{ID: o.id, Name: o.name, Kind: o.kind}
	}
	dec := b.resolvePermissionProto(ctx, acpproto.PermissionRequest{
		ToolName:  toolName,
		ACPKind:   acpKind,
		Title:     title,
		RawInput:  rawInput,
		Locations: locations,
		Options:   protoOpts,
	})
	return dec.SelectedID, dec.Cancelled
}

func (b *acpBridge) handlePermissionRequest(ctx context.Context, req acpproto.PermissionRequest) acpproto.PermissionDecision {
	req.ToolName, req.ACPKind, req.Title, req.RawInput, req.Locations = b.mergeToolCallForPermission(
		req.ToolCallID, req.ToolName, req.ACPKind, req.Title, req.RawInput, req.Locations,
	)
	return b.resolvePermissionProto(ctx, req)
}

func (b *acpBridge) resolvePermissionProto(ctx context.Context, req acpproto.PermissionRequest) acpproto.PermissionDecision {
	toolName, acpKind, title := req.ToolName, req.ACPKind, req.Title
	rawInput, locations, options := req.RawInput, req.Locations, req.Options

	fields := agent.Fields(rawInput)
	kind, canon := acp.NormalizeTool(acpKind, cmp.Or(title, toolName), fields, locations)
	displayTool := cmp.Or(toolName, title, acpKind, "tool")
	detail := acp.DetailForCall(kind, canon, cmp.Or(title, toolName), locations)

	var shellPerm parsedACPShell
	if kind == protocol.ToolShell {
		shellPerm = parseACPShellPermission(fields, canon, rawInput, cmp.Or(title, toolName), b.project)
		if canon == nil {
			canon = map[string]any{}
		}
		if shellPerm.policyCmd != "" {
			canon["command"] = shellPerm.policyCmd
		}
		if shellPerm.detail != "" {
			detail = shellPerm.detail
		}
	}
	shellUnsafe := kind == protocol.ToolShell && (shellPerm.conflict || shellPerm.invalidEnv)

	// 1. Evaluate Mako cross-agent permission policy rules first (fail closed on allow).
	cfgDir, cfgErr := b.policyConfigDir()
	var (
		dec  policy.Decision
		perr error
	)
	if cfgErr != nil {
		perr = cfgErr
	} else {
		call := policy.Call{
			Agent: b.agentName,
			Tool:  displayTool,
			Kind:  kind,
			Input: canon,
			Dir:   b.project,
		}
		dec, perr = policy.Evaluate(cfgDir, b.project, call)
	}
	if perr != nil {
		b.d.log.Warn("acp permission: policy rules unreadable", "session", b.sessionID, "err", perr)
	}
	isMutating := kind == protocol.ToolWrite || kind == protocol.ToolEdit || kind == protocol.ToolShell
	if dec.Matched {
		_ = policy.AppendAudit(cfgDir, policy.AuditEntry{
			Session: b.sessionID,
			Agent:   b.agentName,
			Tool:    displayTool,
			Detail:  detail,
			Action:  dec.Action,
			RuleID:  dec.Rule.ID,
			Rule:    dec.Rule.Name,
		})
		if dec.Action == policy.ActionDeny {
			if id := acpproto.PickOptionByKind(options, acpproto.PermKindRejectOnce, acpproto.PermKindRejectAlways); id != "" {
				return acpproto.PermissionDecision{SelectedID: id}
			}
			return acpproto.PermissionDecision{Cancelled: true}
		}
		if dec.Action == policy.ActionAllow && !shellUnsafe && !(isMutating && b.isReadOnlyMode()) {
			if id := acpproto.PickOptionByKind(options, acpproto.PermKindAllowOnce, acpproto.PermKindAllowAlways); id != "" {
				return acpproto.PermissionDecision{SelectedID: id}
			}
		}
	}

	// 2. Honor session YOLO permission only when no policy rule matched, rules
	// were readable, shell fields are unambiguous/valid, and the session is not
	// in a read-only/plan mode for mutating or shell operations.
	if perr == nil && !dec.Matched && !shellUnsafe && b.launch.Permission == agentspec.PermissionYOLO && !(isMutating && b.isReadOnlyMode()) {
		if id := acpproto.PickOptionByKind(options, acpproto.PermKindAllowOnce, acpproto.PermKindAllowAlways); id != "" {
			return acpproto.PermissionDecision{SelectedID: id}
		}
	}

	// 3. Surface interactive approval card in Mako (serialized so concurrent
	// RequestPermission calls do not supersede and cancel each other).
	s := b.session()
	if s == nil {
		if id := acpproto.PickOptionByKind(options, acpproto.PermKindRejectOnce, acpproto.PermKindRejectAlways); id != "" {
			return acpproto.PermissionDecision{SelectedID: id}
		}
		return acpproto.PermissionDecision{Cancelled: true}
	}

	b.permMu.Lock()
	defer b.permMu.Unlock()
	if ctx.Err() != nil {
		return acpproto.PermissionDecision{Cancelled: true}
	}

	var protoOpts []*protocol.ApprovalOption
	for _, opt := range options {
		// Expose allow_always as an extra option button alongside Mako's default Allow/Deny buttons.
		if opt.Kind == acpproto.PermKindAllowAlways {
			protoOpts = append(protoOpts, &protocol.ApprovalOption{
				Id:    opt.ID,
				Rules: []string{cmp.Or(opt.Name, "Always allow")},
			})
		}
	}
	shownInput := buildACPApprovalInput(kind, detail, shellPerm, fields, canon, rawInput)
	ans := b.d.approvals.askACP(ctx, s, displayTool, kind, detail, shownInput, protoOpts)
	if ans.Cancelled {
		return acpproto.PermissionDecision{Cancelled: true}
	}
	recordApprovedGrant := func() {
		if kind == protocol.ToolShell {
			if !shellUnsafe && shellPerm.grantKey != "" {
				b.recordPermGrantKey(protocol.ToolShell, shellPerm.grantKey)
			}
			return
		}
		b.recordPermGrantWithFields(kind, fields, canon)
	}
	if ans.Option != "" {
		for _, opt := range options {
			if opt.ID == ans.Option {
				if opt.Kind == acpproto.PermKindAllowOnce || opt.Kind == acpproto.PermKindAllowAlways {
					recordApprovedGrant()
				}
				return acpproto.PermissionDecision{SelectedID: opt.ID}
			}
		}
	}
	if ans.Decision == protocol.DecisionAllow {
		if id := acpproto.PickOptionByKind(options, acpproto.PermKindAllowOnce, acpproto.PermKindAllowAlways); id != "" {
			recordApprovedGrant()
			return acpproto.PermissionDecision{SelectedID: id}
		}
		if len(options) > 0 {
			if options[0].Kind == acpproto.PermKindAllowOnce || options[0].Kind == acpproto.PermKindAllowAlways {
				recordApprovedGrant()
			}
			return acpproto.PermissionDecision{SelectedID: options[0].ID}
		}
		return acpproto.PermissionDecision{Cancelled: true}
	}
	if id := acpproto.PickOptionByKind(options, acpproto.PermKindRejectOnce, acpproto.PermKindRejectAlways); id != "" {
		return acpproto.PermissionDecision{SelectedID: id}
	}
	return acpproto.PermissionDecision{Cancelled: true}
}

// ACP v1 & v2 Client callbacks (normalized through internal/agent/acp/proto) -

type acpV1Client struct {
	bridge *acpBridge
}

func (c *acpV1Client) SessionUpdate(ctx context.Context, params *acp1.SessionNotification) error {
	upd, ok := acpproto.NormalizeV1Update(params)
	if !ok {
		return nil
	}
	return c.bridge.handleSessionUpdate(ctx, upd)
}

func (c *acpV1Client) RequestPermission(ctx context.Context, params *acp1.RequestPermissionRequest) (*acp1.RequestPermissionResponse, error) {
	return acpproto.HandleV1Permission(ctx, params, c.bridge.handlePermissionRequest), nil
}

type acpV2Client struct {
	bridge *acpBridge
}

func (c *acpV2Client) SessionUpdate(ctx context.Context, params *acp2.UpdateSessionNotification) error {
	upd, ok := acpproto.NormalizeV2Update(params)
	if !ok {
		return nil
	}
	return c.bridge.handleSessionUpdate(ctx, upd)
}

func (c *acpV2Client) RequestPermission(ctx context.Context, params *acp2.RequestPermissionRequest) (*acp2.RequestPermissionResponse, error) {
	return acpproto.HandleV2Permission(ctx, params, c.bridge.handlePermissionRequest), nil
}

// handleSessionUpdate applies a version-neutral ACP update normalized from
// either ACP v1 or ACP v2.
func (b *acpBridge) handleSessionUpdate(_ context.Context, upd acpproto.SessionUpdate) error {
	if !b.ownsUpdate(upd.SessionID) {
		return nil
	}
	switch u := upd.Body.(type) {
	case acpproto.AgentMessageChunk:
		b.appendAssistantDelta(u.MessageID, u.Text)
	case acpproto.AgentMessageImage:
		b.appendAssistantImage(u.MessageID, u.MIMEType, u.Data)
	case acpproto.AgentMessageReplace:
		if b.replaying.Load() {
			return nil
		}
		var imgs []string
		for _, img := range u.Images {
			if path, err := agent.KeepImage(img.MIMEType, img.Data); err == nil && path != "" && !slices.Contains(imgs, path) {
				imgs = append(imgs, path)
			}
		}
		b.replaceAssistantText(u.MessageID, u.Text, imgs)
	case acpproto.AgentThoughtChunk:
		b.appendThoughtDelta(u.Text)
	case acpproto.AgentThoughtReplace:
		b.replaceThoughtText(u.Text)
	case acpproto.StateUpdate:
		b.handleStateUpdate(u)
	case acpproto.ToolCallUpdate:
		b.emitToolUpdate(
			u.ID, u.Name, u.Title, u.Kind, u.Status,
			u.RawInput, u.RawOutput, u.Locations, u.ContentText, u.TermID, u.AppendContent,
		)
	case acpproto.TerminalUpdate:
		if !b.replaying.Load() {
			b.handleTerminalUpdate(u)
		}
	case acpproto.TerminalOutputChunk:
		if !b.replaying.Load() {
			b.handleTerminalOutputChunk(u)
		}
	case acpproto.PlanUpdate:
		b.recordPlan(u.PlanID, u.Entries)
	case acpproto.AvailableCommandsUpdate:
		b.applyCommands(u.Commands)
	case acpproto.CurrentModeUpdate:
		b.cfgMu.Lock()
		b.currentMode = u.ModeID
		if b.modeOpt.configID != "" {
			b.modeOpt.current = u.ModeID
		}
		b.cfgMu.Unlock()
		b.syncSessionControls()
	case acpproto.ConfigOptionsUpdate:
		b.applyConfigOptions(u.Options)
	case acpproto.SessionInfoUpdate:
		if u.Title != "" {
			b.d.setSessionAutoTitleForRun(b.run, b.sessionID, u.Title)
		}
	case acpproto.UsageUpdate:
		b.recordContextUsage(u.Used, u.Size, u.CostUSD)
	case acpproto.NoticeUpdate:
		if s := b.session(); s != nil && !b.replaying.Load() {
			s.PostNotice(u.Title, u.Description)
		}
	case acpproto.CompactionUpdate:
		if s := b.session(); s != nil && !b.replaying.Load() {
			switch u.Status {
			case acpproto.CompactionInProgress:
				s.ReportToolStatus(protocol.AgentCompacting, b.nextSeq())
			case acpproto.CompactionCompleted, acpproto.CompactionFailed, acpproto.CompactionCancelled:
				s.ReportToolStatus(protocol.AgentWorking, b.nextSeq())
			}
		}
	case acpproto.PromptSuggestionsUpdate:
		if !b.replaying.Load() {
			if u.HasSuggestions {
				b.d.live.setSuggestion(b.sessionID, u.First)
			} else {
				b.d.live.clearSuggestion(b.sessionID)
			}
		}
	case acpproto.SubagentUpdate:
		if upd.Version == acpproto.Version2 && u.Running != nil && !*u.Running {
			defer b.requestCheckpoint()
		}
		b.recordSubagent(u.SessionID, u.Title, u.Description, u.Running)
	}
	return nil
}

// mergeToolCallForPermission merges patch-style RequestPermission ToolCallUpdate
// fields onto any previously tracked b.tools[toolCallID] state so policy
// evaluation and interactive approval cards always see the complete tool call.
func (b *acpBridge) mergeToolCallForPermission(
	toolCallID, name, acpKind, title string,
	rawInput []byte,
	locations []string,
) (mName, mKind, mTitle string, mRawInput []byte, mLocs []string) {
	if toolCallID == "" {
		return name, acpKind, title, rawInput, locations
	}
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	st := b.tools[toolCallID]
	if st == nil {
		st = &acpToolState{id: toolCallID}
		b.tools[toolCallID] = st
	}
	if name != "" {
		st.name = name
	}
	if title != "" {
		st.title = title
	}
	if acpKind != "" {
		st.acpKind = acpKind
	}
	if len(locations) > 0 {
		st.locations = slices.Clone(locations)
	}
	if len(rawInput) > 0 {
		if m := agent.Fields(rawInput); len(m) > 0 {
			st.rawInput = m
		}
	}
	mName = cmp.Or(name, st.name)
	mKind = cmp.Or(acpKind, st.acpKind)
	mTitle = cmp.Or(title, st.title)
	if len(locations) > 0 {
		mLocs = locations
	} else if len(st.locations) > 0 {
		mLocs = slices.Clone(st.locations)
	}
	if len(rawInput) > 0 {
		mRawInput = rawInput
	} else if len(st.rawInput) > 0 {
		mRawInput, _ = json.Marshal(st.rawInput)
	}
	return mName, mKind, mTitle, mRawInput, mLocs
}

func (b *acpBridge) pruneV2TermsLocked() {
	const maxV2Terms = 64
	for len(b.v2TermOrder) > maxV2Terms {
		evict := b.v2TermOrder[0]
		b.v2TermOrder = b.v2TermOrder[1:]
		delete(b.v2Terms, evict)
		delete(b.v2TermCodes, evict)
	}
}

func (b *acpBridge) handleTerminalUpdate(u acpproto.TerminalUpdate) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	tid := u.TerminalID
	if u.HasOutput {
		tb := &strings.Builder{}
		tb.WriteString(truncateUTF8Tail(string(u.Output), acpMaxToolOutputSize))
		if _, exists := b.v2Terms[tid]; !exists {
			b.v2TermOrder = append(b.v2TermOrder, tid)
		}
		b.v2Terms[tid] = tb
		b.pruneV2TermsLocked()
	}
	if u.ExitCode != nil {
		v := *u.ExitCode
		b.v2TermCodes[tid] = &v
	}
}

func (b *acpBridge) handleTerminalOutputChunk(u acpproto.TerminalOutputChunk) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	tid := u.TerminalID
	tb := b.v2Terms[tid]
	if tb == nil {
		tb = &strings.Builder{}
		b.v2Terms[tid] = tb
		b.v2TermOrder = append(b.v2TermOrder, tid)
		b.pruneV2TermsLocked()
	}
	if room := acpMaxToolOutputSize - tb.Len(); room > 0 {
		tb.WriteString(truncateUTF8(string(u.Data), room))
	}
}

func (b *acpBridge) handleStateUpdate(st acpproto.StateUpdate) {
	if b.replaying.Load() {
		return
	}
	s := b.session()
	if st.Running {
		if s != nil {
			s.ReportStatus(protocol.AgentWorking, b.nextSeq())
		}
		return
	}
	if st.Idle == nil {
		return
	}
	defer b.requestCheckpoint()
	b.flushOpenMessage()
	b.finishLiveStep()
	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)

	if u := st.Idle.Usage; u != nil {
		b.recordTokenUsage(u.InputTokens, u.CachedReadTokens, u.OutputTokens)
	}
	if s == nil {
		return
	}
	b.d.refreshActivity(s)
	if errObj := st.Idle.Error; errObj != nil {
		if errObj.AuthRequired {
			s.ReportAuthError(&protocol.AuthError{
				Kind:     "auth",
				Summary:  fmt.Sprintf("%s requires authentication", b.agentName),
				Guidance: cmp.Or(errObj.Message, "Authenticate the ACP agent and retry."),
			}, seq)
		} else if errObj.Message != "" {
			s.PostNotice(fmt.Sprintf("%s error", b.agentName), errObj.Message)
		}
		s.ReportStatus(protocol.AgentIdle, seq)
		return
	}
	if st.Idle.Cancelled {
		s.ReportStatus(protocol.AgentIdle, seq)
	} else if s.ReportTurnEnd(seq) && b.box == nil {
		go b.d.turnDoneHooks(s)
	}
}

// Daemon MCP resolution & session startup for ACP ----------------------------

func (d *Daemon) resolveACPMCPServers(ctx context.Context, launch *agentspec.Launch, sessionID, parent string) ([]agent.Server, func()) {
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	servers := d.resolveExternalServers(rctx, launch.ContextServers)
	release := func() {}
	hasAgentMCP := d.projectAgents.socket != ""
	if hasAgentMCP {
		var builtin agent.Server
		builtin, release = d.projectAgents.server(d.ctx, d.hookBinary, sessionID, parent)
		d.projectAgents.setPluginAllowFromEnv(sessionID, launch.Env)
		if d.agentMCPEnabled(launch.ContextServers) {
			if builtin.Command != "" {
				servers = append(servers, builtin)
			}
			if d.projectAgents.cliSocket != "" {
				launch.SetEnv("AGENT_MAKO_SOCKET", d.projectAgents.cliSocket)
			}
		}
	}
	servers = d.withSecretShims(servers, sessionID, true)
	if agent.HasLoopbackURL(servers) {
		agent.EnsureLocalProxyBypass(&launch.Launch)
	}
	return servers, release
}

// validateACPLaunchResume enforces provider-specific ACP resume requirements
// (kept in allowlisted acp_bridge_clients.go for TestRuntimeProviderSwitchAllowlist).
func validateACPLaunchResume(agentName string, existed, prevForceFresh bool, resumeACPID string, rewound bool) (bool, error) {
	omp := agentName == "omp"
	if omp && existed && !prevForceFresh && resumeACPID == "" {
		return false, errors.New("cannot resume OMP ACP: missing saved ACP session ID")
	}
	return resumeACPID != "" && (omp || rewound), nil
}

// validateACPStartupModel resolves and validates the startup model to apply
// after ACP bridge initialization (kept in allowlisted acp_bridge_clients.go).
func validateACPStartupModel(ctx context.Context, req *protocol.OpenSession, startupModel string, existed bool, resumeACPID string, bridge *acpBridge) (string, error) {
	if req.GetAgent() == "omp" && resumeACPID != "" {
		return "", nil
	}
	if !existed && req.GetAgent() == "omp" && req.GetModel() != "" {
		if err := bridge.requireStartupModel(ctx, startupModel); err != nil {
			return "", err
		}
		return "", nil
	}
	return startupModel, nil
}

// One-shot ACP execution (RunAgentPrompt / mako.ask) -------------------------

func (d *Daemon) runACPOneShot(
	ctx context.Context,
	req *protocol.RunAgentPrompt,
	format string,
	cl CheckedLaunch,
	runID string,
) (*protocol.AgentPromptResult, error) {
	if !cl.Valid() {
		return nil, errors.New("acp one-shot: unchecked launch")
	}
	agentName := cl.Agent()
	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, defaultOneShotTimeout)
		defer cancel()
	}

	if cl.Sandbox() != "" {
		var removeTemp func()
		var err error
		cl, removeTemp, err = cl.MaterializeSandbox(d, runID)
		if err != nil {
			return nil, err
		}
		defer removeTemp()
	}

	tempDir, err := os.MkdirTemp("", "mako-acp-oneshot-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tempDir)
	convID := conversationUUID()
	logPath := filepath.Join(tempDir, convID+acp.LogExt)

	// One-shot runs with no interactive UI: policies are evaluated (allow/deny),
	// YOLO is honored unless stripped, and any unapproved interactive prompt is
	// rejected immediately so the call never blocks indefinitely.
	bridge, err := d.startACPBridge(
		runCtx, nil, nil, runID, cl,
		nil, convID, logPath, "", false,
	)
	if err != nil {
		return nil, err
	}
	defer func() {
		bridge.deleteEphemeralSession()
		_ = bridge.Close()
	}()

	// Ensure a timeout/cancellation tears down the bridge even if a v1 agent
	// ignores session/cancel.
	stopTimeoutGuard := context.AfterFunc(runCtx, func() { _ = bridge.Close() })
	defer stopTimeoutGuard()

	// Apply requested startup model, effort, or mode if advertised.
	bridge.applyStartupConfig(runCtx, bridge.launch.Model)

	promptText := req.GetPrompt()
	if format == "json" {
		if schema := strings.TrimSpace(req.GetJsonSchema()); schema != "" {
			promptText += "\n\nReturn valid JSON matching this schema (no markdown code fences):\n" + schema
		} else {
			promptText += "\n\nReturn valid JSON only (no markdown code fences)."
		}
	}

	outText, err := acpproto.RunOneShotPrompt(runCtx, bridge.agent, bridge.v1Sess, bridge.acpSessionID.Load(), promptText)
	if err != nil {
		return nil, d.wrapACPOneShotError(agentName, err)
	}
	return &protocol.AgentPromptResult{
		Output: strings.TrimSpace(outText),
		Format: format,
	}, nil
}

func (d *Daemon) wrapACPOneShotError(agentName string, err error) error {
	if msg, ok := acpproto.IsAuthRequiredError(err); ok {
		return &protocol.CodedError{
			Code:    protocol.CodeAuthError,
			Message: fmt.Sprintf("%s requires authentication: %s", agentName, msg),
		}
	}
	return fmt.Errorf("%s failed: %w", agentName, err)
}

// rewindACPSession handles fresh turn-0 restarts (forkTip == false,
// userTurnIndex == 0) and full conversation-tip forks (forkTip == true) for
// ACP sessions. Mid-conversation truncation (forkTip == false, userTurnIndex > 0)
// is explicitly rejected because ACP session/fork clones the current tip rather
// than rewinding before an earlier user turn.
func (d *Daemon) rewindACPSession(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	userTurnIndex int,
	forkTip bool,
	expectedConvID string,
) (forkedConvID, forkedPath, forkedACPSessionID string, zeroTurns bool, err error) {
	if !forkTip {
		if userTurnIndex == 0 {
			return "", "", "", true, nil
		}
		return "", "", "", false, errors.New("acp conversation rewind only supports starting fresh from turn 0; use Fork conversation to clone the current tip")
	}
	b := d.acpBridge(sessionID)
	if b == nil {
		return "", "", "", false, fmt.Errorf("acp fork requires a running %q session", info.GetAgent())
	}
	if expectedConvID == "" {
		return "", "", "", false, errors.New("acp fork: expected_conversation_id is required")
	}
	if b.conversationID != "" && b.conversationID != expectedConvID {
		return "", "", "", false, fmt.Errorf("acp fork: conversation changed (expected %q, active %q)", expectedConvID, b.conversationID)
	}
	savedPath := ""
	if saved != nil {
		savedPath = saved.Conv.TranscriptPath
	}
	srcPath := cmp.Or(b.transcriptPath, savedPath)
	if srcPath == "" {
		return "", "", "", false, errors.New("acp fork: source transcript path is missing")
	}
	if _, err := os.Stat(srcPath); err != nil {
		return "", "", "", false, fmt.Errorf("acp fork: source transcript unavailable: %w", err)
	}
	forkedACPID, err := b.forkSession(ctx)
	if err != nil {
		return "", "", "", false, err
	}
	// Capture a consistent byte-length boundary under transcriptMu right after
	// forkSession completes so concurrent appendRecord writes cannot produce
	// torn lines or leak post-fork turns into the cloned transcript.
	b.transcriptMu.Lock()
	fi, statErr := os.Stat(srcPath)
	var snapSize int64
	if statErr == nil {
		snapSize = fi.Size()
	}
	b.transcriptMu.Unlock()
	if statErr != nil {
		return "", "", "", false, fmt.Errorf("acp fork: stat source transcript: %w", statErr)
	}
	makoDir, err := d.configDir()
	if err != nil {
		return "", "", "", false, err
	}
	convID := conversationUUID()
	dstPath := acp.LogPath(makoDir, convID)
	w, err := acp.OpenWriter(dstPath, convID, forkedACPID, info.GetProject(), info.GetAgent(), b.protoVersion)
	if err != nil {
		return "", "", "", false, err
	}
	if copyErr := copyACPTranscriptBody(srcPath, snapSize, w); copyErr != nil {
		_ = w.Close()
		_ = os.Remove(dstPath)
		return "", "", "", false, fmt.Errorf("acp fork: copy transcript: %w", copyErr)
	}
	if closeErr := w.Close(); closeErr != nil {
		_ = os.Remove(dstPath)
		return "", "", "", false, fmt.Errorf("acp fork: close transcript: %w", closeErr)
	}
	return convID, dstPath, forkedACPID, false, nil
}

func copyACPTranscriptBody(srcPath string, limit int64, dst *acp.Writer) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if limit >= 0 {
		r = io.LimitReader(f, limit)
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var rec acp.Record
		if err := json.Unmarshal(raw, &rec); err != nil {
			return fmt.Errorf("line %d: malformed transcript record: %w", lineNum, err)
		}
		if rec.Type == "header" {
			continue
		}
		if rec.Type == "" {
			return fmt.Errorf("line %d: transcript record missing type", lineNum)
		}
		if err := dst.Append(rec); err != nil {
			return err
		}
	}
	return sc.Err()
}
