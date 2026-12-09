package daemon

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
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
			if id := pickOptionByKind(options, "reject_once", "reject_always"); id != "" {
				return id, false
			}
			return "", true
		}
		if dec.Action == policy.ActionAllow && !shellUnsafe && !(isMutating && b.isReadOnlyMode()) {
			if id := pickOptionByKind(options, "allow_once", "allow_always"); id != "" {
				return id, false
			}
		}
	}

	// 2. Honor session YOLO permission only when no policy rule matched, rules
	// were readable, shell fields are unambiguous/valid, and the session is not
	// in a read-only/plan mode for mutating or shell operations.
	if perr == nil && !dec.Matched && !shellUnsafe && b.launch.Permission == agentspec.PermissionYOLO && !(isMutating && b.isReadOnlyMode()) {
		if id := pickOptionByKind(options, "allow_once", "allow_always"); id != "" {
			return id, false
		}
	}

	// 3. Surface interactive approval card in Mako (serialized so concurrent
	// RequestPermission calls do not supersede and cancel each other).
	s := b.session()
	if s == nil {
		if id := pickOptionByKind(options, "reject_once", "reject_always"); id != "" {
			return id, false
		}
		return "", true
	}

	b.permMu.Lock()
	defer b.permMu.Unlock()
	if ctx.Err() != nil {
		return "", true
	}

	var protoOpts []*protocol.ApprovalOption
	for _, opt := range options {
		// Expose allow_always as an extra option button alongside Mako's default Allow/Deny buttons.
		if opt.kind == "allow_always" {
			protoOpts = append(protoOpts, &protocol.ApprovalOption{
				Id:    opt.id,
				Rules: []string{cmp.Or(opt.name, "Always allow")},
			})
		}
	}
	shownInput := buildACPApprovalInput(kind, detail, shellPerm, fields, canon, rawInput)
	ans := b.d.approvals.askACP(ctx, s, displayTool, kind, detail, shownInput, protoOpts)
	if ans.Cancelled {
		return "", true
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
			if opt.id == ans.Option {
				if opt.kind == "allow_once" || opt.kind == "allow_always" {
					recordApprovedGrant()
				}
				return opt.id, false
			}
		}
	}
	if ans.Decision == protocol.DecisionAllow {
		if id := pickOptionByKind(options, "allow_once", "allow_always"); id != "" {
			recordApprovedGrant()
			return id, false
		}
		if len(options) > 0 {
			if options[0].kind == "allow_once" || options[0].kind == "allow_always" {
				recordApprovedGrant()
			}
			return options[0].id, false
		}
		return "", true
	}
	if id := pickOptionByKind(options, "reject_once", "reject_always"); id != "" {
		return id, false
	}
	return "", true
}

func pickOptionByKind(options []acpPermOption, kinds ...string) string {
	for _, want := range kinds {
		for _, opt := range options {
			if opt.kind == want {
				return opt.id
			}
		}
	}
	return ""
}

// ACP v1 Client callbacks ----------------------------------------------------

type acpV1Client struct {
	bridge *acpBridge
}

func (c *acpV1Client) SessionUpdate(_ context.Context, params *acp1.SessionNotification) error {
	if params == nil || !c.bridge.ownsUpdate(string(params.SessionID)) {
		return nil
	}
	b := c.bridge
	switch u := params.Update.Variant().(type) {
	case acp1.SessionUpdateAgentMessageChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			b.appendAssistantDelta(string(u.GetMessageID()), text)
		} else if img, ok := u.Content.Variant().(acp1.ContentBlockImage); ok {
			b.appendAssistantImage(string(u.GetMessageID()), img.MIMEType, img.Data)
		}
	case acp1.SessionUpdateAgentThoughtChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			b.appendThoughtDelta(text)
		}
	case acp1.SessionUpdateToolCall:
		locs := make([]string, 0, len(u.Locations))
		for _, loc := range u.Locations {
			locs = append(locs, loc.Path)
		}
		contentText, termID := renderV1ToolContent(u.Content)
		b.emitToolUpdate(
			string(u.ToolCallID), u.GetName(), u.Title, string(u.GetKind()), string(u.GetStatus()),
			u.RawInput, u.RawOutput, locs, contentText, termID, false,
		)
	case acp1.SessionUpdateToolCallUpdate:
		locs := make([]string, 0, len(u.Locations))
		for _, loc := range u.Locations {
			locs = append(locs, loc.Path)
		}
		contentText, termID := renderV1ToolContent(u.Content)
		b.emitToolUpdate(
			string(u.ToolCallID), u.GetName(), u.GetTitle(), string(u.GetKind()), string(u.GetStatus()),
			u.RawInput, u.RawOutput, locs, contentText, termID, false,
		)
	case acp1.SessionUpdatePlan:
		entries := make([]acp.PlanEntry, 0, len(u.Entries))
		for _, e := range u.Entries {
			entries = append(entries, acp.PlanEntry{
				Content:  e.Content,
				Priority: string(e.Priority),
				Status:   string(e.Status),
			})
		}
		b.recordPlan("plan", entries)
	case acp1.SessionUpdatePlanUpdate:
		switch p := u.Plan.Variant().(type) {
		case acp1.PlanUpdateContentItems:
			entries := make([]acp.PlanEntry, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, acp.PlanEntry{
					Content:  e.Content,
					Priority: string(e.Priority),
					Status:   string(e.Status),
				})
			}
			b.recordPlan(string(p.PlanID), entries)
		case acp1.PlanUpdateContentMarkdown:
			if strings.TrimSpace(p.Content) != "" {
				b.recordPlan(string(p.PlanID), []acp.PlanEntry{{Content: p.Content, Status: "in_progress"}})
			}
		}
	case acp1.SessionUpdateAvailableCommandsUpdate:
		b.applyV1Commands(u.AvailableCommands)
	case acp1.SessionUpdateCurrentModeUpdate:
		b.cfgMu.Lock()
		b.currentMode = string(u.CurrentModeID)
		if b.modeOpt.configID != "" {
			b.modeOpt.current = string(u.CurrentModeID)
		}
		b.cfgMu.Unlock()
		b.syncSessionControls()
	case acp1.SessionUpdateConfigOptionUpdate:
		b.applyV1ConfigOptions(u.ConfigOptions)
	case acp1.SessionUpdateSessionInfoUpdate:
		if title := strings.TrimSpace(u.GetTitle()); title != "" {
			b.d.setSessionAutoTitleForRun(b.run, b.sessionID, title)
		}
	case acp1.SessionUpdateUsageUpdate:
		costUSD := 0.0
		if c := u.GetCost(); c != nil && strings.EqualFold(c.Currency, "USD") {
			costUSD = c.Amount
		}
		b.recordContextUsage(u.Used, u.Size, costUSD)
	case acp1.SessionUpdateNotice:
		if s := b.session(); s != nil && !b.replaying.Load() {
			s.PostNotice(u.Title, u.GetDescription())
		}
	case acp1.SessionUpdateCompactionUpdate:
		if s := b.session(); s != nil && !b.replaying.Load() {
			switch u.Status {
			case acp1.CompactionStatusInProgress:
				s.ReportToolStatus(protocol.AgentCompacting, b.nextSeq())
			case acp1.CompactionStatusCompleted, acp1.CompactionStatusFailed, acp1.CompactionStatusCancelled:
				s.ReportToolStatus(protocol.AgentWorking, b.nextSeq())
			}
		}
	case acp1.SessionUpdatePromptSuggestionsUpdate:
		if !b.replaying.Load() {
			if len(u.Suggestions) > 0 {
				b.d.live.setSuggestion(b.sessionID, acp1.JoinTexts(u.Suggestions[0].Prompt))
			} else {
				b.d.live.clearSuggestion(b.sessionID)
			}
		}
	case acp1.SessionUpdateSubagentUpdate:
		var running *bool
		if st, ok := u.State.Get(); ok {
			switch st.Variant().(type) {
			case acp1.StateUpdateRunning:
				v := true
				running = &v
			case acp1.StateUpdateIdle:
				v := false
				running = &v
			}
		}
		b.recordSubagent(string(u.SessionID), u.GetTitle(), u.GetDescription(), running)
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

func (c *acpV1Client) RequestPermission(ctx context.Context, params *acp1.RequestPermissionRequest) (*acp1.RequestPermissionResponse, error) {
	if params == nil {
		return acp1.PermissionCancelled(), nil
	}
	tc := params.ToolCall
	locs := make([]string, 0, len(tc.Locations))
	for _, loc := range tc.Locations {
		locs = append(locs, loc.Path)
	}
	opts := make([]acpPermOption, 0, len(params.Options))
	for _, o := range params.Options {
		opts = append(opts, acpPermOption{
			id:   string(o.OptionID),
			name: o.Name,
			kind: string(o.Kind),
		})
	}
	toolName, acpKind, title, rawInput, mergedLocs := c.bridge.mergeToolCallForPermission(
		string(tc.ToolCallID), tc.GetName(), string(tc.GetKind()), tc.GetTitle(), tc.RawInput, locs,
	)
	selected, cancelled := c.bridge.resolvePermission(
		ctx, toolName, acpKind, title, rawInput, mergedLocs, opts,
	)
	if cancelled || selected == "" {
		return acp1.PermissionCancelled(), nil
	}
	return acp1.PermissionSelected(acp1.PermissionOptionID(selected)), nil
}

func renderV1ToolContent(items []acp1.ToolCallContent) (text string, termID string) {
	var parts []string
	for _, item := range items {
		switch v := item.Variant().(type) {
		case acp1.ToolCallContentContent:
			if t := renderV1ContentBlock(v.Content); t != "" {
				parts = append(parts, t)
			}
		case acp1.ToolCallContentDiff:
			parts = append(parts, acp.FormatDiff(v.Path, v.GetOldText(), v.NewText))
		case acp1.ToolCallContentTerminal:
			termID = string(v.TerminalID)
		}
	}
	return strings.Join(parts, "\n"), termID
}

// ACP v2 Client callbacks ----------------------------------------------------

type acpV2Client struct {
	bridge *acpBridge
}

func (c *acpV2Client) SessionUpdate(_ context.Context, params *acp2.UpdateSessionNotification) error {
	if params == nil || !c.bridge.ownsUpdate(string(params.SessionID)) {
		return nil
	}
	b := c.bridge
	switch u := params.Update.Variant().(type) {
	case acp2.SessionUpdateAgentMessageChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			b.appendAssistantDelta(string(u.MessageID), text)
		} else if img, ok := u.Content.Variant().(acp2.ContentBlockImage); ok {
			b.appendAssistantImage(string(u.MessageID), string(img.MIMEType), img.Data)
		}
	case acp2.SessionUpdateAgentMessage:
		if blocks, ok := u.Content.Get(); ok {
			var imgs []string
			for _, blk := range blocks {
				if img, ok := blk.Variant().(acp2.ContentBlockImage); ok && img.Data != "" {
					if path, err := agent.KeepImage(string(img.MIMEType), img.Data); err == nil && path != "" && !slices.Contains(imgs, path) {
						imgs = append(imgs, path)
					}
				}
			}
			b.replaceAssistantText(string(u.MessageID), acp2.JoinTexts(blocks), imgs)
		}
	case acp2.SessionUpdateAgentThoughtChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			b.appendThoughtDelta(text)
		}
	case acp2.SessionUpdateAgentThought:
		if blocks, ok := u.Content.Get(); ok {
			b.replaceThoughtText(acp2.JoinTexts(blocks))
		}
	case acp2.SessionUpdateStateUpdate:
		b.handleV2StateUpdate(u.Value)
	case acp2.SessionUpdateToolCallUpdate:
		locs := make([]string, 0, len(u.GetLocations()))
		for _, loc := range u.GetLocations() {
			locs = append(locs, string(loc.Path))
		}
		contentText, termID := renderV2ToolContent(u.GetContent())
		b.emitToolUpdate(
			string(u.ToolCallID), u.GetName(), u.GetTitle(), string(u.GetKind()), string(u.GetStatus()),
			u.RawInput, u.RawOutput, locs, contentText, termID, false,
		)
	case acp2.SessionUpdateToolCallContentChunk:
		contentText, termID := renderV2ToolContent([]acp2.ToolCallContent{u.Content})
		b.emitToolUpdate(string(u.ToolCallID), "", "", "", "", nil, nil, nil, contentText, termID, true)
	case acp2.SessionUpdateTerminalUpdate:
		if !b.replaying.Load() {
			b.handleV2TerminalUpdate(u)
		}
	case acp2.SessionUpdateTerminalOutputChunk:
		if !b.replaying.Load() {
			if raw, err := base64.StdEncoding.DecodeString(u.Data); err == nil && len(raw) > 0 {
				b.stateMu.Lock()
				tid := string(u.TerminalID)
				tb := b.v2Terms[tid]
				if tb == nil {
					tb = &strings.Builder{}
					b.v2Terms[tid] = tb
					b.v2TermOrder = append(b.v2TermOrder, tid)
					b.pruneV2TermsLocked()
				}
				if room := acpMaxToolOutputSize - tb.Len(); room > 0 {
					tb.WriteString(truncateUTF8(string(raw), room))
				}
				b.stateMu.Unlock()
			}
		}
	case acp2.SessionUpdatePlanUpdate:
		switch p := u.Plan.Variant().(type) {
		case acp2.PlanUpdateContentItems:
			entries := make([]acp.PlanEntry, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, acp.PlanEntry{
					Content:  e.Content,
					Priority: string(e.Priority),
					Status:   string(e.Status),
				})
			}
			b.recordPlan(string(p.PlanID), entries)
		case acp2.PlanUpdateContentMarkdown:
			if strings.TrimSpace(p.Content) != "" {
				b.recordPlan(string(p.PlanID), []acp.PlanEntry{{Content: p.Content, Status: "in_progress"}})
			}
		}
	case acp2.SessionUpdateAvailableCommandsUpdate:
		b.applyV2Commands(u.AvailableCommands)
	case acp2.SessionUpdateConfigOptionUpdate:
		b.applyV2ConfigOptions(u.ConfigOptions)
	case acp2.SessionUpdateSessionInfoUpdate:
		if title := strings.TrimSpace(u.GetTitle()); title != "" {
			b.d.setSessionAutoTitleForRun(b.run, b.sessionID, title)
		}
	case acp2.SessionUpdateUsageUpdate:
		costUSD := 0.0
		if cost := u.GetCost(); cost != nil && strings.EqualFold(cost.Currency, "USD") {
			costUSD = cost.Amount
		}
		b.recordContextUsage(u.Used, u.Size, costUSD)
	case acp2.SessionUpdateNotice:
		if s := b.session(); s != nil && !b.replaying.Load() {
			s.PostNotice(u.Title, u.GetDescription())
		}
	case acp2.SessionUpdateCompactionUpdate:
		if s := b.session(); s != nil && !b.replaying.Load() {
			switch u.GetStatus() {
			case acp2.CompactionStatusInProgress:
				s.ReportToolStatus(protocol.AgentCompacting, b.nextSeq())
			case acp2.CompactionStatusCompleted, acp2.CompactionStatusFailed, acp2.CompactionStatusCancelled:
				s.ReportToolStatus(protocol.AgentWorking, b.nextSeq())
			}
		}
	case acp2.SessionUpdatePromptSuggestionsUpdate:
		if !b.replaying.Load() {
			if len(u.Suggestions) > 0 {
				b.d.live.setSuggestion(b.sessionID, acp2.JoinTexts(u.Suggestions[0].Prompt))
			} else {
				b.d.live.clearSuggestion(b.sessionID)
			}
		}
	case acp2.SessionUpdateSubagentUpdate:
		var running *bool
		if st, ok := u.State.Get(); ok {
			switch st.Variant().(type) {
			case acp2.StateUpdateRunning:
				v := true
				running = &v
			case acp2.StateUpdateIdle:
				defer b.requestCheckpoint()
				v := false
				running = &v
			}
		}
		b.recordSubagent(string(u.SessionID), u.GetTitle(), u.GetDescription(), running)
	}
	return nil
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

func (b *acpBridge) handleV2TerminalUpdate(u acp2.SessionUpdateTerminalUpdate) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	tid := string(u.TerminalID)
	if out := u.GetOutput(); out != nil && out.Data != "" {
		if raw, err := base64.StdEncoding.DecodeString(out.Data); err == nil {
			tb := &strings.Builder{}
			tb.WriteString(truncateUTF8Tail(string(raw), acpMaxToolOutputSize))
			if _, exists := b.v2Terms[tid]; !exists {
				b.v2TermOrder = append(b.v2TermOrder, tid)
			}
			b.v2Terms[tid] = tb
			b.pruneV2TermsLocked()
		}
	}
	if es := u.GetExitStatus(); es != nil && es.ExitCode != nil {
		v := int32(*es.ExitCode)
		b.v2TermCodes[tid] = &v
	}
}

func (b *acpBridge) handleV2StateUpdate(st acp2.StateUpdate) {
	if b.replaying.Load() {
		return
	}
	s := b.session()
	switch v := st.Variant().(type) {
	case acp2.StateUpdateRunning:
		if s != nil {
			s.ReportStatus(protocol.AgentWorking, b.nextSeq())
		}
	case acp2.StateUpdateIdle:
		defer b.requestCheckpoint()
		b.flushOpenMessage()
		b.finishLiveStep()
		seq := b.nextSeq()
		b.d.turns.end(b.sessionID, seq)

		var usage *acp2.Usage
		cancelled := false
		var errObj *acp2.Error
		switch iv := v.Value.Variant().(type) {
		case acp2.IdleStateUpdateEndTurn:
			usage = iv.GetUsage()
		case acp2.IdleStateUpdateMaxTokens:
			usage = iv.GetUsage()
		case acp2.IdleStateUpdateMaxTurnRequests:
			usage = iv.GetUsage()
		case acp2.IdleStateUpdateCancelled:
			usage = iv.GetUsage()
			cancelled = true
		case acp2.IdleStateUpdateError:
			usage = iv.GetUsage()
			errObj = iv.GetError()
		case acp2.IdleStateUpdateRefusal:
			usage = iv.GetUsage()
		}
		if usage != nil {
			b.recordTokenUsage(usage.InputTokens, usage.GetCachedReadTokens(), usage.OutputTokens)
		}
		if s == nil {
			return
		}
		b.d.refreshActivity(s)
		if errObj != nil {
			if errObj.Code == acp2.ErrorCodeAuthenticationRequired {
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
		if cancelled {
			s.ReportStatus(protocol.AgentIdle, seq)
		} else if s.ReportTurnEnd(seq) && b.box == nil {
			go b.d.turnDoneHooks(s)
		}
	}
}

func (c *acpV2Client) RequestPermission(ctx context.Context, params *acp2.RequestPermissionRequest) (*acp2.RequestPermissionResponse, error) {
	if params == nil {
		return acp2.PermissionCancelled(), nil
	}
	var (
		toolName, acpKind, title string
		rawInput                 []byte
		locs                     []string
	)
	title = params.Title
	if !params.Subject.IsZero() {
		switch subj := params.Subject.Variant().(type) {
		case acp2.RequestPermissionSubjectToolCall:
			tc := subj.ToolCall
			for _, loc := range tc.GetLocations() {
				locs = append(locs, string(loc.Path))
			}
			toolName, acpKind, title, rawInput, locs = c.bridge.mergeToolCallForPermission(
				string(tc.ToolCallID), tc.GetName(), string(tc.GetKind()), cmp.Or(tc.GetTitle(), title), tc.RawInput, locs,
			)
		case acp2.RequestPermissionSubjectCommand:
			toolName = "command"
			acpKind = "execute"
			if title == "" {
				title = subj.Command
			}
			rawInput, _ = json.Marshal(map[string]any{
				"command": subj.Command,
				"cwd":     string(subj.Cwd),
			})
		}
	}
	opts := make([]acpPermOption, 0, len(params.Options))
	for _, o := range params.Options {
		opts = append(opts, acpPermOption{
			id:   string(o.OptionID),
			name: o.Name,
			kind: string(o.Kind),
		})
	}
	selected, cancelled := c.bridge.resolvePermission(ctx, toolName, acpKind, title, rawInput, locs, opts)
	if cancelled || selected == "" {
		return acp2.PermissionCancelled(), nil
	}
	return acp2.PermissionSelected(acp2.PermissionOptionID(selected)), nil
}

func renderV2ToolContent(items []acp2.ToolCallContent) (text string, termID string) {
	var parts []string
	for _, item := range items {
		switch v := item.Variant().(type) {
		case acp2.ToolCallContentContent:
			if t := renderV2ContentBlock(v.Content); t != "" {
				parts = append(parts, t)
			}
		case acp2.ToolCallContentDiff:
			if patch := v.GetPatch(); patch != nil && patch.Text != "" {
				parts = append(parts, patch.Text)
			} else if len(v.Changes) > 0 {
				var lines []string
				for _, ch := range v.Changes {
					switch c := ch.Variant().(type) {
					case acp2.DiffChangeAdd:
						lines = append(lines, "add "+string(c.Path))
					case acp2.DiffChangeModify:
						lines = append(lines, "modify "+string(c.Path))
					case acp2.DiffChangeDelete:
						lines = append(lines, "delete "+string(c.Path))
					case acp2.DiffChangeMove:
						lines = append(lines, fmt.Sprintf("move %s -> %s", c.OldPath, c.Path))
					case acp2.DiffChangeCopy:
						lines = append(lines, fmt.Sprintf("copy %s -> %s", c.OldPath, c.Path))
					}
				}
				if len(lines) > 0 {
					parts = append(parts, strings.Join(lines, "\n"))
				}
			}
		case acp2.ToolCallContentTerminal:
			termID = string(v.TerminalID)
		}
	}
	return strings.Join(parts, "\n"), termID
}

func renderV1ContentBlock(blk acp1.ContentBlock) string {
	switch c := blk.Variant().(type) {
	case acp1.ContentBlockText:
		return c.Text
	case acp1.ContentBlockResource:
		var tr acp1.TextResourceContents
		if json.Unmarshal(c.Resource.RawJSON(), &tr) == nil && tr.Text != "" {
			return tr.Text
		}
	case acp1.ContentBlockResourceLink:
		label := cmp.Or(c.GetTitle(), c.Name, c.URI)
		if c.URI != "" && label != c.URI {
			return fmt.Sprintf("%s (%s)", label, c.URI)
		}
		return label
	}
	return ""
}

func renderV2ContentBlock(blk acp2.ContentBlock) string {
	switch c := blk.Variant().(type) {
	case acp2.ContentBlockText:
		return c.Text
	case acp2.ContentBlockResource:
		var tr acp2.TextResourceContents
		if json.Unmarshal(c.Resource.RawJSON(), &tr) == nil && tr.Text != "" {
			return tr.Text
		}
	case acp2.ContentBlockResourceLink:
		label := cmp.Or(c.GetTitle(), c.Name, c.URI)
		if c.URI != "" && label != c.URI {
			return fmt.Sprintf("%s (%s)", label, c.URI)
		}
		return label
	}
	return ""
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

// startACPSession starts a headless session backed by an ACP bridge.
//
// The headless Session and its MCP peer are registered BEFORE calling
// startACPBridge (and rolled back on failure) so ACP agents that connect to
// Mako's built-in MCP server during session/new complete the MCP handshake
// without deadlocking on peer.ready, and so early crash/update events always
// observe a live Session.
func (d *Daemon) startACPSession(
	ctx context.Context,
	lease *sessionstore.Lease,
	launchDef sessionstore.Definition,
	launchPlace sessionstore.Place,
	req *protocol.OpenSession,
	launch *agentspec.Launch,
	previous *sessionstore.Record,
	existed bool,
	extraDirs []string,
	sandboxHome string,
) (*session.Session, error) {
	id := lease.SessionID()
	parent, parentNode := launchDef.ParentID, launchDef.ParentNodeID

	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}
	mcpServers, cleanup := d.resolveACPMCPServers(ctx, launch, id, parent)
	if parentNode != "" {
		d.projectAgents.setParentNode(id, parentNode)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, err
	}

	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(id, req.GetAgent(), launch.Sandbox, sandboxRoots(req.GetProject(), extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			cleanup()
			return nil, err
		}
		box = spec
		prevCleanup := cleanup
		cleanup = func() {
			prevCleanup()
			removeTemp()
		}
	}

	makoDir, err := d.configDir()
	if err != nil {
		cleanup()
		return nil, err
	}
	conversationID := ""
	prevTranscript := ""
	prevACPID := ""
	prevForceFresh := false
	if existed && previous != nil {
		conversationID = previous.Conv.ConversationID
		prevTranscript = previous.Conv.TranscriptPath
		prevACPID = previous.Conv.ACPSessionID
		prevForceFresh = previous.Outbox.ForceFresh
	}
	if conversationID == "" {
		conversationID = conversationUUID()
	}
	transcriptPath := ""
	if acp.IsLogPath(prevTranscript) {
		transcriptPath = prevTranscript
	} else {
		transcriptPath = acp.LogPath(makoDir, conversationID)
	}
	resumeACPID := ""
	if existed && !prevForceFresh {
		resumeACPID = prevACPID
	}
	rewound, _ := ctx.Value(rewindStart{}).(bool)
	omp := req.GetAgent() == "omp"
	if omp && existed && !prevForceFresh && resumeACPID == "" {
		cleanup()
		return nil, errors.New("cannot resume OMP ACP: missing saved ACP session ID")
	}
	requireResume := resumeACPID != "" && (omp || rewound)

	var bridgeRef atomic.Pointer[acpBridge]
	var runRef atomic.Pointer[sessionstore.Run]
	s, err := session.StartHeadless(session.Spec{
		ID:                   id,
		NodeID:               d.config().NodeID,
		Agent:                req.GetAgent(),
		Profile:              req.GetProfile(),
		Project:              req.GetProject(),
		Command:              launch.Command,
		Shown:                launch.Shown,
		Env:                  launch.Env,
		Cols:                 uint16(req.GetCols()),
		Rows:                 uint16(req.GetRows()),
		Worktree:             req.GetWorktree(),
		OnChange:             d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnLifecycleEvent:     d.pluginLifecycleEvent,
		Caps:                 acp.Caps,
		OnProcessDown: func() {
			if r := runRef.Load(); r != nil {
				d.storeSessions().EndRunExec(r, sessionstore.ErrExecEnded)
			}
		},
		OnDetach: func() error {
			if b := bridgeRef.Load(); b != nil {
				return b.Detach()
			}
			return nil
		},
		OnClose: func() error {
			if b := bridgeRef.Load(); b != nil {
				return b.Close()
			}
			return nil
		},
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	s.SetConversation(conversationID, transcriptPath)
	if existed && previous != nil {
		s.SetName(previous.Meta.Name)
		s.SetAutoTitle(previous.Meta.AutoTitle)
		s.SetTitle(previous.Meta.Title)
	}

	var initialExec sessionstore.ExecState
	if launch.Sandbox != "" {
		initialExec.ExemptADBPorts = normalizeExemptADBPorts(d.sessionBorrowedADBPorts(id))
	}
	if d.coreBinary != "" && len(launch.Command) > 0 {
		initialExec.RunID = newSessionID()
	}

	// Invariant I1: BeginRun writes ONLY runs[id] (PhaseStarting) without
	// mutating Record. AbortRun cleanly deletes runs[id] on any failure.
	var run *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, launchDef, launchPlace, initialExec)
		return berr
	}); err != nil {
		_ = s.Close()
		cleanup()
		return nil, err
	}
	runRef.Store(run)
	committed := false
	defer func() {
		if !committed && run != nil {
			_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.AbortRun(lease, run)
			})
		}
	}()

	d.sessions.add(s)
	peer := d.projectAgents.activate(s)
	rollbackSession := func() {
		d.sessions.remove(id)
		_ = s.Close()
		cleanup()
	}

	bridge, err := d.startACPBridge(
		ctx, s, run, id, req.GetAgent(), req.GetProfile(), req.GetProject(), extraDirs, *launch, box,
		mcpServers, conversationID, transcriptPath, resumeACPID, requireResume,
	)
	if err != nil {
		rollbackSession()
		return nil, err
	}
	bridgeRef.Store(bridge)
	startupModel := launch.Model
	if req.GetAgent() == "omp" && resumeACPID != "" {
		startupModel = ""
	} else if !existed && req.GetAgent() == "omp" && req.GetModel() != "" {
		if err := bridge.requireStartupModel(ctx, startupModel); err != nil {
			bridge.deleteEphemeralSession()
			rollbackSession()
			return nil, err
		}
		startupModel = ""
	}
	conversationID = bridge.conversationID
	transcriptPath = bridge.transcriptPath

	// Re-apply latest concurrent Meta (e.g. user rename during ACP init).
	if latestRec, ok := d.storeSessions().Get(id); ok {
		if latestRec.Meta.Name != "" {
			s.SetName(latestRec.Meta.Name)
		}
		if latestRec.Meta.AutoTitle != "" && s.AutoTitle() == "" {
			s.SetAutoTitle(latestRec.Meta.AutoTitle)
		}
		if latestRec.Meta.Title != "" && s.Info().GetTitle() == "" {
			s.SetTitle(latestRec.Meta.Title)
		}
	}

	liveInfo := s.Info()
	finalExec := run.Exec()
	if d.coreBinary != "" {
		cm := bridge.coreMeta
		finalExec.RunID = bridge.runID
		finalExec.AgentPID = bridge.agentPID
		finalExec.ACP = &cm
		if bridge.coreMeta.ConnectionID != "" {
			finalExec.ACPInit, _ = bridge.checkpointInitRaw()
		}
	}

	var committedRec *sessionstore.Record
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var cerr error
		committedRec, cerr = tx.CommitRun(lease, run, sessionstore.CommitRunOpts{
			Def: launchDef,
			InitialMeta: sessionstore.Meta{
				Name:      liveInfo.GetName(),
				AutoTitle: liveInfo.GetAutoTitle(),
				Title:     liveInfo.GetTitle(),
			},
			Place: launchPlace,
			Conv: sessionstore.Conversation{
				ConversationID: conversationID,
				TranscriptPath: transcriptPath,
				ACPSessionID:   bridge.acpSessionID.Load(),
			},
			Provider: sessionstore.ProviderState{
				Controls: liveInfo.GetControls(),
				Goal:     liveInfo.GetGoal(),
				FastMode: liveInfo.GetFastMode(),
				Cols:     liveInfo.GetCols(),
				Rows:     liveInfo.GetRows(),
			},
			Exec:            finalExec,
			Session:         s,
			ClearForceFresh: true,
		})
		return cerr
	}); err != nil {
		_ = bridge.Close()
		rollbackSession()
		return nil, err
	}
	committed = true
	if committedRec != nil && committedRec.Meta.Name != s.Info().GetName() {
		s.SetName(committedRec.Meta.Name)
	}

	d.setACPBridge(id, bridge)
	cleanupDone := d.registerSessionCleanup(s)
	d.pluginSessionStarted(s)
	bridge.attach(s)

	// Apply startup model/effort/mode RPCs strictly outside store locks.
	bridge.applyStartupConfig(ctx, startupModel)

	if peer != nil {
		go d.deliverAgentMessages(peer)
	}
	d.trackConversation(s)
	if parent != "" && parentNode == "" {
		d.reportProjectAgent(s, parent)
		go d.followProjectAgent(s, parent)
	}
	d.log.Info("acp session started", "id", id, "agent", req.GetAgent(), "protocol", bridge.protoVersion, "project", req.GetProject())

	if startsSession(ctx, existed) && launch.Sandbox == "" {
		d.sessionStartHooks(s)
	}
	d.postWireLiveSession(s, committedRec, run, func() {
		_ = bridge.Close()
		d.removeACPBridge(id, bridge)
		cleanup()
	}, cleanupDone)
	return s, nil
}

// One-shot ACP execution (RunAgentPrompt / mako.ask) -------------------------

func (d *Daemon) runACPOneShot(
	ctx context.Context,
	req *protocol.RunAgentPrompt,
	agentName, format string,
	launch *agentspec.Launch,
	workDir string,
	extraDirs []string,
	runID, sandboxHome string,
) (*protocol.AgentPromptResult, error) {
	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, defaultOneShotTimeout)
		defer cancel()
	}

	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(runID, agentName, launch.Sandbox, sandboxRoots(workDir, extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			return nil, err
		}
		defer removeTemp()
		box = spec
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
		runCtx, nil, nil, runID, agentName, "", workDir, extraDirs, *launch, box,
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

	var outText string
	if bridge.protoVersion == "v2" {
		v2Sess := bridge.agent.V2.Session(acp2.SessionID(bridge.acpSessionID.Load()))
		turn := v2Sess.UntilIdle(runCtx)
		if _, err := v2Sess.Prompt(runCtx, acp2.TextBlock(promptText)); err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		text, _, err := turn.Text()
		if err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		outText = text
	} else {
		turn, err := bridge.v1Sess.Prompt(runCtx, acp1.TextBlock(promptText))
		if err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		text, _, err := turn.Text()
		if err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		outText = text
	}
	return &protocol.AgentPromptResult{
		Output: strings.TrimSpace(outText),
		Format: format,
	}, nil
}

func (d *Daemon) wrapACPOneShotError(agentName string, err error) error {
	var reqErr *acpgo.RequestError
	if errors.As(err, &reqErr) && int(reqErr.Code) == int(acp1.ErrorCodeAuthenticationRequired) {
		return &protocol.CodedError{
			Code:    protocol.CodeAuthError,
			Message: fmt.Sprintf("%s requires authentication: %s", agentName, reqErr.Message),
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
