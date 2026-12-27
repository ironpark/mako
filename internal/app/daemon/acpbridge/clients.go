package acpbridge

import (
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
	"time"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Shared permission handling (policy + YOLO + interactive approval card) -----

// ResolvePermission evaluates policy, YOLO mode, and interactive approval for
// an ACP permission request and returns the selected option ID or cancelled.
func (b *Bridge) ResolvePermission(
	ctx context.Context,
	toolName, acpKind, title string,
	rawInput []byte,
	locations []string,
	options []acpproto.PermOption,
) (selectedID string, cancelled bool) {
	dec := b.resolvePermissionProto(ctx, acpproto.PermissionRequest{
		ToolName:  toolName,
		ACPKind:   acpKind,
		Title:     title,
		RawInput:  rawInput,
		Locations: locations,
		Options:   options,
	})
	return dec.SelectedID, dec.Cancelled
}

func (b *Bridge) handlePermissionRequest(ctx context.Context, req acpproto.PermissionRequest) acpproto.PermissionDecision {
	req.ToolName, req.ACPKind, req.Title, req.RawInput, req.Locations = b.mergeToolCallForPermission(
		req.ToolCallID, req.ToolName, req.ACPKind, req.Title, req.RawInput, req.Locations,
	)
	return b.resolvePermissionProto(ctx, req)
}

func (b *Bridge) resolvePermissionProto(ctx context.Context, req acpproto.PermissionRequest) acpproto.PermissionDecision {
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
		b.runtime().Logger().Warn("acp permission: policy rules unreadable", "session", b.sessionID, "err", perr)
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
		if dec.Action == policy.ActionAllow && !shellUnsafe && !(isMutating && b.IsReadOnlyMode()) {
			if id := acpproto.PickOptionByKind(options, acpproto.PermKindAllowOnce, acpproto.PermKindAllowAlways); id != "" {
				return acpproto.PermissionDecision{SelectedID: id}
			}
		}
	}

	// 2. Honor session YOLO permission only when no policy rule matched, rules
	// were readable, shell fields are unambiguous/valid, and the session is not
	// in a read-only/plan mode for mutating or shell operations.
	if perr == nil && !dec.Matched && !shellUnsafe && b.launch.Permission == agentspec.PermissionYOLO && !(isMutating && b.IsReadOnlyMode()) {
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
	ans := b.hooks().AskApproval(ctx, s, displayTool, kind, detail, shownInput, protoOpts)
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
		b.RecordPermGrantWithFields(kind, fields, canon)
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
	bridge *Bridge
}

func (c *acpV1Client) SessionUpdate(ctx context.Context, params *acp1.SessionNotification) error {
	upd, ok := acpproto.NormalizeV1Update(params)
	if !ok {
		return nil
	}
	return c.bridge.HandleSessionUpdate(ctx, upd)
}

func (c *acpV1Client) RequestPermission(ctx context.Context, params *acp1.RequestPermissionRequest) (*acp1.RequestPermissionResponse, error) {
	return acpproto.HandleV1Permission(ctx, params, c.bridge.handlePermissionRequest), nil
}

type acpV2Client struct {
	bridge *Bridge
}

func (c *acpV2Client) SessionUpdate(ctx context.Context, params *acp2.UpdateSessionNotification) error {
	upd, ok := acpproto.NormalizeV2Update(params)
	if !ok {
		return nil
	}
	return c.bridge.HandleSessionUpdate(ctx, upd)
}

func (c *acpV2Client) RequestPermission(ctx context.Context, params *acp2.RequestPermissionRequest) (*acp2.RequestPermissionResponse, error) {
	return acpproto.HandleV2Permission(ctx, params, c.bridge.handlePermissionRequest), nil
}

// handleSessionUpdate applies a version-neutral ACP update normalized from
// either ACP v1 or ACP v2.
func (b *Bridge) HandleSessionUpdate(_ context.Context, upd acpproto.SessionUpdate) error {
	if !b.ownsUpdate(upd.SessionID) {
		return nil
	}
	switch u := upd.Body.(type) {
	case acpproto.UserMessageChunk:
		if b.hydrating.Load() {
			b.appendHydratedUserDelta(u.MessageID, u.Text)
		}
	case acpproto.UserMessageReplace:
		if b.hydrating.Load() {
			b.replaceHydratedUserText(u.MessageID, u.Text)
		}
	case acpproto.AgentMessageChunk:
		b.appendAssistantDelta(u.MessageID, u.Text)
	case acpproto.AgentMessageImage:
		b.appendAssistantImage(u.MessageID, u.MIMEType, u.Data)
	case acpproto.AgentMessageReplace:
		if b.replaying.Load() && !b.hydrating.Load() {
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
		b.mu.Lock()
		b.currentMode = u.ModeID
		if b.modeOpt.configID != "" {
			b.modeOpt.current = u.ModeID
		}
		b.mu.Unlock()
		b.syncSessionControls()
	case acpproto.ConfigOptionsUpdate:
		b.applyConfigOptions(u.Options)
	case acpproto.SessionInfoUpdate:
		if u.Title != "" {
			b.hooks().SetAutoTitle(b.run, b.sessionID, u.Title)
		}
	case acpproto.TokenUsage:
		b.recordTokenUsage(u)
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
				b.hooks().SetSuggestion(b.sessionID, u.First)
			} else {
				b.hooks().ClearSuggestion(b.sessionID)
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
func (b *Bridge) mergeToolCallForPermission(
	toolCallID, name, acpKind, title string,
	rawInput []byte,
	locations []string,
) (mName, mKind, mTitle string, mRawInput []byte, mLocs []string) {
	if toolCallID == "" {
		return name, acpKind, title, rawInput, locations
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tools == nil {
		b.tools = map[string]*acpToolState{}
	}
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

func (b *Bridge) pruneV2TermsLocked() {
	const maxV2Terms = 64
	for len(b.v2TermOrder) > maxV2Terms {
		evict := b.v2TermOrder[0]
		b.v2TermOrder = b.v2TermOrder[1:]
		delete(b.v2Terms, evict)
		delete(b.v2TermCodes, evict)
	}
}

func (b *Bridge) handleTerminalUpdate(u acpproto.TerminalUpdate) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.v2Terms == nil {
		b.v2Terms = map[string]*strings.Builder{}
	}
	if b.v2TermCodes == nil {
		b.v2TermCodes = map[string]*int32{}
	}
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

func (b *Bridge) handleTerminalOutputChunk(u acpproto.TerminalOutputChunk) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.v2Terms == nil {
		b.v2Terms = map[string]*strings.Builder{}
	}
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

func (b *Bridge) handleStateUpdate(st acpproto.StateUpdate) {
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
	b.hooks().EndTurn(b.sessionID, seq)

	if s == nil {
		return
	}
	b.hooks().RefreshActivity(s)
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
		go b.hooks().TurnDone(s)
	}
}

// One-shot ACP execution (RunAgentPrompt / mako.ask) -------------------------

// RunOneShot executes a single non-interactive ACP prompt in an isolated
// temporary workspace and deletes the ephemeral ACP session when done.
func (m *Manager) RunOneShot(
	ctx context.Context,
	req *protocol.RunAgentPrompt,
	format string,
	cl launchgate.CheckedLaunch,
	runID string,
	defaultTimeout time.Duration,
) (*protocol.AgentPromptResult, error) {
	if !cl.Valid() {
		return nil, errors.New("acp one-shot: unchecked launch")
	}
	agentName := cl.Agent()
	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}

	if cl.Sandbox() != "" {
		if m.sandboxer == nil {
			return nil, errors.New("acp one-shot: sandboxer unavailable")
		}
		var removeTemp func()
		var err error
		cl, removeTemp, err = cl.MaterializeSandbox(m.sandboxer, runID)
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
	convID := bridgehost.NewUUID()
	logPath := filepath.Join(tempDir, convID+acp.LogExt)

	// One-shot runs with no interactive UI: policies are evaluated (allow/deny),
	// YOLO is honored unless stripped, and any unapproved interactive prompt is
	// rejected immediately so the call never blocks indefinitely.
	bridge, err := m.Start(
		runCtx, nil, nil, runID, cl,
		nil, convID, logPath, "", false, false,
	)
	if err != nil {
		return nil, err
	}
	defer func() {
		bridge.DeleteEphemeralSession()
		_ = bridge.Close()
	}()

	// Ensure a timeout/cancellation tears down the bridge even if a v1 agent
	// ignores session/cancel.
	stopTimeoutGuard := context.AfterFunc(runCtx, func() { _ = bridge.Close() })
	defer stopTimeoutGuard()

	// Apply requested startup model, effort, or mode if advertised.
	bridge.ApplyStartupConfig(runCtx, bridge.launch.Model)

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
		return nil, wrapACPOneShotError(agentName, err)
	}
	return &protocol.AgentPromptResult{
		Output: strings.TrimSpace(outText),
		Format: format,
	}, nil
}

func wrapACPOneShotError(agentName string, err error) error {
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
func (m *Manager) RewindSession(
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
	b := m.Get(sessionID)
	if b == nil {
		return "", "", "", false, fmt.Errorf("acp fork requires a running %q session", info.GetAgent())
	}
	if expectedConvID == "" {
		return "", "", "", false, errors.New("acp fork: expected_conversation_id is required")
	}
	if convID := b.ConversationID(); convID != "" && convID != expectedConvID {
		return "", "", "", false, fmt.Errorf("acp fork: conversation changed (expected %q, active %q)", expectedConvID, b.ConversationID())
	}
	savedPath := ""
	if saved != nil {
		savedPath = saved.Conv.TranscriptPath
	}
	srcPath := cmp.Or(b.TranscriptPath(), savedPath)
	if srcPath == "" {
		return "", "", "", false, errors.New("acp fork: source transcript path is missing")
	}
	if _, err := os.Stat(srcPath); err != nil {
		return "", "", "", false, fmt.Errorf("acp fork: source transcript unavailable: %w", err)
	}
	forkedACPID, err := b.ForkSession(ctx)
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
	makoDir, err := m.runtime().GetConfigDir()
	if err != nil {
		return "", "", "", false, err
	}
	convID := bridgehost.NewUUID()
	dstPath := acp.LogPath(makoDir, convID)
	w, err := acp.OpenWriter(dstPath, convID, forkedACPID, info.GetProject(), info.GetAgent(), b.protoVersion)
	if err != nil {
		return "", "", "", false, err
	}
	if copyErr := b.copyTranscriptBody(srcPath, snapSize, w); copyErr != nil {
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

// copyTranscriptBody copies the records of a transcript but for its header. A
// line that is none, as a write cut short leaves, is left out as it is of the
// chat.
func (b *Bridge) copyTranscriptBody(srcPath string, limit int64, dst *acp.Writer) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	reader := agent.BorrowReader(io.LimitReader(f, limit))
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()
	for lineNum := 1; ; lineNum++ {
		line, readErr := agent.ReadRecord(reader, &long)
		_, tooLong := agent.SkippedRecord(readErr)
		if readErr != nil && readErr != io.EOF && !tooLong {
			return readErr
		}
		var rec acp.Record
		switch line = bytes.TrimSpace(line); {
		case tooLong:
			b.runtime().Logger().Warn("acp fork: transcript record left out", "path", srcPath, "line", lineNum, "err", readErr)
		case len(line) == 0:
		case json.Unmarshal(line, &rec) != nil || rec.Type == "":
			b.runtime().Logger().Warn("acp fork: unreadable transcript line left out", "path", srcPath, "line", lineNum)
		case rec.Type != "header":
			if err := dst.Append(rec); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return nil
		}
	}
}
