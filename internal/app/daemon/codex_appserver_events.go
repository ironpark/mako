package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (d *Daemon) runCodexBridge(s *session.Session, b *codexBridge) {
	defer func() {
		b.releaseTaskBridge(s)
		if d.removeCodexBridge(s.ID(), b) {
			d.refreshSessionDynamicCaps(s)
		}
	}()
	var daemonDone <-chan struct{}
	if d.ctx != nil {
		daemonDone = d.ctx.Done()
	}
	for {
		client, epoch, swapped, restarting := b.activeStream()
		if client == nil {
			if !restarting {
				return
			}
			select {
			case <-swapped:
				continue
			case <-b.ctx.Done():
				return
			case <-s.Done():
				if s.Detached() {
					b.Detach()
				} else {
					b.Close()
				}
				return
			case <-daemonDone:
				if b.hasCore() {
					b.Detach()
				} else {
					b.Close()
				}
				return
			}
		}
		notifs := client.Notifications()
		for {
			select {
			case n, ok := <-notifs:
				if !ok {
					if b.shouldContinueAfterEOF(epoch) {
						goto nextClient
					}
					b.failSideWaiters(errors.New("codex app-server: disconnected"))
					return
				}
				if !b.isCurrentEpoch(epoch) {
					goto nextClient
				}
				d.handleCodexNotification(s, b, n, epoch)
			case <-swapped:
				goto nextClient
			case <-b.ctx.Done():
				return
			case <-s.Done():
				if s.Detached() {
					b.Detach()
				} else {
					b.Close()
				}
				return
			case <-daemonDone:
				if b.hasCore() {
					b.Detach()
				} else {
					b.Close()
				}
				return
			}
		}
	nextClient:
	}
}

func (d *Daemon) handleCodexNotification(s *session.Session, b *codexBridge, n appserver.Notification, epoch uint64) {
	if !b.isCurrentEpoch(epoch) {
		return
	}
	defer d.observeCodexAuthNotification(s, b, n, epoch)
	switch n.Method {
	case "thread/started":
		var p appserver.ThreadStartedNotification
		if json.Unmarshal(n.Params, &p) != nil || p.Thread.ID == "" {
			return
		}
		if p.Thread.Ephemeral || p.Thread.IsSubagent() {
			b.mu.Lock()
			if b.epoch == epoch {
				b.ignored[p.Thread.ID] = true
			}
			b.mu.Unlock()
			return
		}
		b.waitSideFork(epoch)
		b.mu.Lock()
		if b.epoch != epoch || b.ignored[p.Thread.ID] {
			b.mu.Unlock()
			return
		}
		var (
			reportUsage *protocol.Usage
			shouldFlush bool
		)
		if p.Thread.ID == b.tid {
			if p.Thread.Path != "" && b.pendingPath == "" {
				b.pendingPath = p.Thread.Path
			}
			u := &protocol.Usage{}
			if p.Thread.Model != "" && !b.modelDirty {
				b.model = p.Thread.Model
				u.Model = p.Thread.Model
			}
			if p.Thread.ReasoningEffort != "" && !b.effortDirty {
				b.effort = p.Thread.ReasoningEffort
				u.Effort = p.Thread.ReasoningEffort
			}
			if !u.IsZero() {
				reportUsage = u
			}
			shouldFlush = b.modelDirty || b.effortDirty || b.modeDirty
			b.mu.Unlock()
			if reportUsage != nil && b.isCurrentEpoch(epoch) {
				s.Report(reportUsage)
				d.live.notifyChanged(s.ID())
			}
			if shouldFlush {
				go b.flushPendingSettings(s, epoch)
			}
			d.maybeBindCodexThread(s, b, epoch)
			return
		}
		// User switched to a new top-level conversation inside the TUI (e.g. /new).
		if b.tid != "" {
			b.abandoned[b.tid] = true
		}
		delete(b.abandoned, p.Thread.ID)
		b.tid = p.Thread.ID
		b.pendingPath = p.Thread.Path
		b.subscribed = false
		b.bound = false
		b.settleTurnLocked()
		b.fgItems = map[string]bool{}
		b.fgProcesses = map[string]bool{}
		u := &protocol.Usage{}
		if p.Thread.Model != "" && !b.modelDirty {
			b.model = p.Thread.Model
			u.Model = p.Thread.Model
		}
		if p.Thread.ReasoningEffort != "" && !b.effortDirty {
			b.effort = p.Thread.ReasoningEffort
			u.Effort = p.Thread.ReasoningEffort
		}
		if !u.IsZero() {
			reportUsage = u
		}
		shouldFlush = b.modelDirty || b.effortDirty || b.modeDirty
		b.mu.Unlock()
		if b.isCurrentEpoch(epoch) {
			if reportUsage != nil {
				s.Report(reportUsage)
				d.live.notifyChanged(s.ID())
			}
			s.ClearGoal()
			if p.Thread.Goal != nil {
				canEdit, canClear := b.goalActionCapabilities()
				if goal := appserver.MapThreadGoal(p.Thread.Goal, p.Thread.ID, canEdit, canClear, time.Now()); goal != nil {
					s.ReportBridgeGoal(goal)
				}
			}
		}
		if shouldFlush {
			go b.flushPendingSettings(s, epoch)
		}
		b.rebindTaskBridge(s, epoch)
		d.maybeBindCodexThread(s, b, epoch)
		b.scheduleBackgroundRefresh(s)

	case "thread/status/changed":
		var p appserver.ThreadStatusChangedNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID == "" {
			return
		}
		b.mu.Lock()
		if b.epoch != epoch {
			b.mu.Unlock()
			return
		}
		curTID := b.tid
		subscribed := b.subscribed
		ignored := b.ignored[p.ThreadID]
		abandoned := b.abandoned[p.ThreadID]
		b.mu.Unlock()

		if ignored {
			return
		}

		// Detect in-TUI /resume to another top-level thread, verifying it is neither
		// ephemeral nor a subagent before switching, and never re-switching back to
		// an abandoned previous thread merely because it went idle.
		if p.ThreadID != curTID {
			b.waitSideFork(epoch)
			b.mu.Lock()
			sameEpoch := b.epoch == epoch
			curTID = b.tid
			ignored = b.ignored[p.ThreadID]
			abandoned = b.abandoned[p.ThreadID]
			b.mu.Unlock()
			if !sameEpoch || ignored {
				return
			}
		}
		if p.ThreadID != curTID {
			if p.Status.Type != "active" && (p.Status.Type != "idle" || abandoned) {
				return
			}
			if !d.maybeSwitchCodexThread(s, b, p.ThreadID, p.Status.Type, epoch) {
				return
			}
			curTID = p.ThreadID
			b.mu.Lock()
			subscribed = b.subscribed
			b.mu.Unlock()
		}

		if p.ThreadID == curTID && (p.Status.Type == "active" || p.Status.Type == "idle") {
			if !subscribed {
				d.trySubscribeCodexThread(s, b, p.ThreadID, epoch)
			}
			d.maybeBindCodexThread(s, b, epoch)
		}
		if !b.isCurrentEpoch(epoch) || p.ThreadID != b.threadID() {
			return
		}

		seq := b.seqFor(n.EmittedAtMs)
		switch p.Status.Type {
		case "active":
			b.mu.Lock()
			if b.epoch == epoch && !b.turnActive {
				b.noteTurnStartedLocked("")
			}
			b.mu.Unlock()
			if slices.Contains(p.Status.ActiveFlags, "waitingOnApproval") || slices.Contains(p.Status.ActiveFlags, "waitingOnUserInput") {
				s.ReportToolStatus(protocol.AgentWaiting, seq)
			} else {
				// Use ReportToolStatus so mid-turn active updates never withdraw a
				// live PermissionRequest approval dialog.
				s.ReportToolStatus(protocol.AgentWorking, seq)
			}
		case "idle":
			b.mu.Lock()
			aborting := b.aborting != nil
			wasActive := b.turnActive
			step := cmp.Or(b.activeTurn, "turn")
			if b.epoch == epoch {
				b.settleTurnLocked()
			}
			b.mu.Unlock()
			if aborting && wasActive {
				d.live.take(livePost{Session: s.ID(), Step: step, End: true})
				s.ReportStatus(protocol.AgentIdle, seq)
			} else if s.Info().GetStatus() == protocol.AgentWaiting {
				// Clear AgentWaiting once approval/input resolves without clobbering AgentDone.
				s.ReportStatus(protocol.AgentIdle, seq)
			}
		case "systemError":
			b.mu.Lock()
			wasActive := b.turnActive
			step := cmp.Or(b.activeTurn, "turn")
			if b.epoch == epoch {
				b.settleTurnLocked()
			}
			b.mu.Unlock()
			if wasActive {
				d.live.take(livePost{Session: s.ID(), Step: step, End: true})
			}
			if s.Info().GetStatus() != protocol.AgentDone {
				s.ReportStatus(protocol.AgentIdle, seq)
			}
		}

	case "turn/started":
		var p appserver.TurnNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		if w := b.sideWaiter(p.ThreadID); w != nil {
			w.setTurnID(p.Turn.ID)
			return
		}
		if p.ThreadID != b.threadID() {
			return
		}
		step := cmp.Or(p.Turn.ID, "turn")
		b.mu.Lock()
		if b.epoch != epoch {
			b.mu.Unlock()
			return
		}
		b.resetTurnLocked(step)
		b.noteTurnStartedLocked(p.Turn.ID)
		b.mu.Unlock()
		d.maybeBindCodexThread(s, b, epoch)
		s.ReportStatus(protocol.AgentWorking, b.seqFor(n.EmittedAtMs))
		d.live.take(livePost{Session: s.ID(), Step: step})

	case "item/started":
		var p appserver.ItemNotification
		if json.Unmarshal(n.Params, &p) != nil || p.Item.ID == "" {
			return
		}
		if w := b.sideWaiter(p.ThreadID); w != nil {
			if !isCodexSideAllowedItemType(p.Item.Type) {
				b.failSideToolAttempt(b.currentClient(), w, p.ThreadID, p.TurnID, p.Item.Type)
			}
			return
		}
		if p.ThreadID != b.threadID() {
			return
		}
		b.mu.Lock()
		if b.epoch != epoch {
			b.mu.Unlock()
			return
		}
		step := cmp.Or(p.TurnID, b.activeTurn, "turn")
		idx := b.blockIndexLocked(p.Item.ID)
		var pieces []livePiece
		switch p.Item.Type {
		case "reasoning":
			if !b.thinkingSeen[p.Item.ID] {
				b.thinkingSeen[p.Item.ID] = true
				pieces = append(pieces, livePiece{Kind: "thinking", Index: idx})
			}
		case "commandExecution":
			b.fgItems[p.Item.ID] = true
			if p.Item.ProcessID != "" {
				b.fgProcesses[p.Item.ProcessID] = true
			}
			pieces = append(pieces, livePiece{Kind: "tool", Index: idx, Tool: "Bash"})
			if p.Item.Command != "" {
				pieces = append(pieces, livePiece{Kind: "input", Index: idx, Text: p.Item.Command})
			}
		case "fileChange":
			pieces = append(pieces, livePiece{Kind: "tool", Index: idx, Tool: "Edit"})
		case "mcpToolCall":
			pieces = append(pieces, livePiece{Kind: "tool", Index: idx, Tool: cmp.Or(p.Item.Tool, p.Item.Server, "mcp")})
		case "webSearch":
			pieces = append(pieces, livePiece{Kind: "tool", Index: idx, Tool: "WebSearch"})
			if p.Item.Query != "" {
				pieces = append(pieces, livePiece{Kind: "input", Index: idx, Text: p.Item.Query})
			}
		case "collabAgentToolCall":
			pieces = append(pieces, livePiece{Kind: "tool", Index: idx, Tool: cmp.Or(p.Item.Tool, "Agent")})
		}
		b.mu.Unlock()
		if len(pieces) > 0 {
			d.live.take(livePost{Session: s.ID(), Step: step, Pieces: pieces})
		}

	case "item/agentMessage/delta":
		var p appserver.AgentMessageDeltaNotification
		if json.Unmarshal(n.Params, &p) != nil || p.Delta == "" {
			return
		}
		if w := b.sideWaiter(p.ThreadID); w != nil {
			w.appendDelta(p.Delta)
			return
		}
		if p.ThreadID != b.threadID() {
			return
		}
		b.mu.Lock()
		if b.epoch != epoch {
			b.mu.Unlock()
			return
		}
		step := cmp.Or(p.TurnID, b.activeTurn, "turn")
		idx := b.blockIndexLocked(cmp.Or(p.ItemID, "msg"))
		b.mu.Unlock()
		d.live.take(livePost{
			Session: s.ID(),
			Step:    step,
			Pieces:  []livePiece{{Kind: "text", Index: idx, Text: p.Delta}},
		})

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p appserver.ReasoningDeltaNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() {
			return
		}
		itemID := cmp.Or(p.ItemID, "reasoning")
		b.mu.Lock()
		if b.epoch != epoch || b.thinkingSeen[itemID] {
			b.mu.Unlock()
			return
		}
		b.thinkingSeen[itemID] = true
		step := cmp.Or(p.TurnID, b.activeTurn, "turn")
		idx := b.blockIndexLocked(itemID)
		b.mu.Unlock()
		d.live.take(livePost{
			Session: s.ID(),
			Step:    step,
			Pieces:  []livePiece{{Kind: "thinking", Index: idx}},
		})

	case "item/completed":
		var p appserver.ItemNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		if w := b.sideWaiter(p.ThreadID); w != nil {
			switch {
			case p.Item.Type == "agentMessage":
				if p.Item.Text != "" {
					w.setFinal(p.Item.Text)
				}
			case !isCodexSideAllowedItemType(p.Item.Type):
				b.failSideToolAttempt(b.currentClient(), w, p.ThreadID, p.TurnID, p.Item.Type)
			}
			return
		}
		if p.ThreadID != b.threadID() {
			return
		}
		if p.Item.Type == "commandExecution" {
			b.mu.Lock()
			if b.epoch == epoch {
				delete(b.fgItems, p.Item.ID)
				if p.Item.ProcessID != "" {
					delete(b.fgProcesses, p.Item.ProcessID)
				}
			}
			b.mu.Unlock()
			b.scheduleBackgroundRefresh(s)
		}

	case "turn/completed":
		var p appserver.TurnNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		if w := b.sideWaiter(p.ThreadID); w != nil {
			if p.Turn.Status != "" && p.Turn.Status != "completed" {
				w.finish(errors.New("codex side turn ended with status " + p.Turn.Status))
			} else {
				w.finish(nil)
			}
			return
		}
		if p.ThreadID != b.threadID() {
			return
		}
		d.completeCodexTurn(s, b, epoch, p.Turn.ID, p.Turn.Status == "completed", n.EmittedAtMs)

	case "thread/tokenUsage/updated":
		var p appserver.ThreadTokenUsageNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.threadID() {
			return
		}
		u := tokenUsageToProto(p.TokenUsage)
		if !u.IsZero() {
			s.Report(u)
		}

	case "account/updated":
		var p appserver.AccountUpdatedNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		d.handleCodexAccountUpdated(b, p, epoch)

	case "account/rateLimits/updated":
		var p appserver.AccountRateLimitsUpdatedNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		u := &protocol.Usage{}
		applyRateLimits(u, p.RateLimits)
		if !u.IsZero() && b.isCurrentEpoch(epoch) {
			s.Report(u)
		}

	case "thread/settings/updated":
		var p appserver.ThreadSettingsUpdatedNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID == "" {
			return
		}
		hasServiceTier := p.ThreadSettings.ServiceTier != nil || threadSettingsHasServiceTier(n.Params)
		var fast bool
		if p.ThreadSettings.ServiceTier != nil {
			fast = appserver.IsFastServiceTier(*p.ThreadSettings.ServiceTier)
		}
		u := &protocol.Usage{}
		applyThreadMetadata(u, p.ThreadSettings.Model, p.ThreadSettings.Effort, p.ThreadSettings.ApprovalPolicy, p.ThreadSettings.SandboxPolicy, p.ThreadSettings.CollaborationMode)
		approval := parseCodexApproval(p.ThreadSettings.ApprovalPolicy)
		sandboxStr := normalizeCodexSandbox(p.ThreadSettings.SandboxPolicy)
		var collabMode string
		if p.ThreadSettings.CollaborationMode != nil {
			collabMode = strings.TrimSpace(p.ThreadSettings.CollaborationMode.Mode)
		}
		b.mu.Lock()
		sameEpoch := b.epoch == epoch
		curTID := b.tid
		if sameEpoch && curTID != "" && p.ThreadID == curTID {
			if hasServiceTier {
				b.fastMode = fast
				b.serviceTierOverride = appserver.ServiceTierForFastMode(fast)
				b.serviceTierDirty = false
			}
			if u.GetModel() != "" {
				b.model = u.GetModel()
				b.modelOverride = u.GetModel()
				b.modelDirty = false
			}
			if u.GetEffort() != "" {
				b.effort = u.GetEffort()
				b.effortOverride = u.GetEffort()
				b.effortDirty = false
			}
			if approval != "" {
				b.approvalPolicy = approval
			}
			if sandboxStr != "" {
				b.sandboxMode = sandboxStr
			}
			if collabMode != "" {
				b.collabMode = collabMode
			}
			if u.GetPermissionMode() != "" {
				b.permissionMode = u.GetPermissionMode()
				b.modeOverride = u.GetPermissionMode()
				b.modeDirty = false
			}
		}
		b.mu.Unlock()
		if !sameEpoch || curTID == "" || p.ThreadID != curTID {
			return
		}
		if hasServiceTier && b.isCurrentEpoch(epoch) {
			s.ReportFastMode(fast)
		}
		if hasServiceTier {
			u.FastMode = new(fast)
		}
		if !u.IsZero() && b.isCurrentEpoch(epoch) {
			s.Report(u)
			d.live.notifyChanged(s.ID())
		}

	case "thread/goal/updated":
		var p appserver.ThreadGoalUpdatedNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		b.mu.Lock()
		sameEpoch := b.epoch == epoch
		curTID := b.tid
		b.mu.Unlock()
		if !sameEpoch || curTID == "" {
			return
		}
		if tid := p.ResolvedThreadID(); tid != "" && tid != curTID {
			return
		}
		observed := time.Now()
		if n.EmittedAtMs > 0 {
			observed = time.UnixMilli(n.EmittedAtMs)
		}
		canEdit, canClear := b.goalActionCapabilities()
		if goal := appserver.MapGoalUpdated(p, curTID, canEdit, canClear, observed); goal != nil && b.isCurrentEpoch(epoch) {
			s.ReportBridgeGoal(goal)
		}

	case "thread/goal/cleared":
		var p appserver.ThreadGoalClearedNotification
		if json.Unmarshal(n.Params, &p) != nil {
			return
		}
		b.mu.Lock()
		sameEpoch := b.epoch == epoch
		curTID := b.tid
		b.mu.Unlock()
		if !sameEpoch || curTID == "" {
			return
		}
		if tid := p.ResolvedThreadID(); tid != "" && tid != curTID {
			return
		}
		observed := time.Now()
		if n.EmittedAtMs > 0 {
			observed = time.UnixMilli(n.EmittedAtMs)
		}
		if goal := appserver.MapGoalCleared(p, curTID, observed); goal != nil && b.isCurrentEpoch(epoch) {
			s.ReportBridgeGoal(goal)
		}

	default:
		if n.Method == "codex/event" || strings.HasPrefix(n.Method, "codex/event/") {
			var p struct {
				ThreadID       string `json:"threadId"`
				ThreadIDSnake  string `json:"thread_id"`
				ConversationID string `json:"conversationId"`
				ConvIDSnake    string `json:"conversation_id"`
				Msg            struct {
					Type           string `json:"type"`
					TurnID         string `json:"turn_id"`
					TurnIDV2       string `json:"turnId"`
					ThreadID       string `json:"thread_id"`
					ThreadIDV2     string `json:"threadId"`
					ConversationID string `json:"conversation_id"`
					ConvIDV2       string `json:"conversationId"`
				} `json:"msg"`
			}
			if json.Unmarshal(n.Params, &p) != nil || p.Msg.Type == "" {
				return
			}
			evTID := cmp.Or(
				p.ThreadID, p.ThreadIDSnake, p.ConversationID, p.ConvIDSnake,
				p.Msg.ThreadID, p.Msg.ThreadIDV2, p.Msg.ConversationID, p.Msg.ConvIDV2,
			)
			if evTID != "" && evTID != b.threadID() {
				return
			}
			turnID := cmp.Or(p.Msg.TurnID, p.Msg.TurnIDV2)
			switch p.Msg.Type {
			case "task_started":
				b.mu.Lock()
				if b.epoch == epoch {
					b.noteTurnStartedLocked(turnID)
				}
				b.mu.Unlock()
			case "task_complete":
				d.completeCodexTurn(s, b, epoch, turnID, true, n.EmittedAtMs)
			case "turn_aborted":
				d.completeCodexTurn(s, b, epoch, turnID, false, n.EmittedAtMs)
			}
		}
	}
}

func (d *Daemon) handleCodexAccountUpdated(b *codexBridge, p appserver.AccountUpdatedNotification, epoch uint64) {
	if b == nil || !b.isCurrentEpoch(epoch) {
		return
	}
	reporter := b.getUsageReporter()
	if reporter == nil {
		return
	}
	split, serverEnv := b.getLaunchSplitAndEnv()
	if split.ExternalRemote {
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown})
		return
	}
	if split.OSS || split.LocalProvider != "" {
		prov := cmp.Or(split.LocalProvider, "oss")
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{
			Kind:     appserver.CodexAuthExternalProv,
			Provider: prov,
			Via:      appserver.ExternalProviderLabel(prov),
		})
		return
	}

	mode := p.Mode()
	switch mode {
	case "":
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn})
	case "apikey":
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthAPIKey,
			AuthMethod:  mode,
			AccountType: "apiKey",
			Via:         "an API key",
		})
	case "bedrockApiKey", "bedrockAccessKeys":
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{
			Kind:        appserver.CodexAuthExternalProv,
			AuthMethod:  mode,
			AccountType: "amazonBedrock",
			Provider:    "bedrock",
			Via:         "Amazon Bedrock",
		})
	case "headers":
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{
			Kind:       appserver.CodexAuthUnsupported,
			AuthMethod: mode,
			Via:        "request headers",
		})
	case "chatgpt", "chatgptAuthTokens", "personalAccessToken", "agentIdentity":
		if profAuth := appserver.InspectProfileAuth(split.Profile, split.ProfileInvalid, split.ServerArgs, serverEnv); profAuth != nil {
			reporter.ResolveImmediate(epoch, *profAuth)
			return
		}
		client := b.currentClient()
		if client == nil {
			reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown})
			return
		}
		modelProvider := b.getModelProvider()
		reporter.StartAsyncResolve(b.ctx, epoch, true, func(ctx context.Context) appserver.EffectiveAuth {
			auth, err := appserver.ResolveEffectiveAuth(ctx, client, modelProvider)
			if err != nil {
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
			}
			return auth
		})
	default:
		reporter.ResolveImmediate(epoch, appserver.EffectiveAuth{
			Kind:       appserver.CodexAuthUnsupported,
			AuthMethod: mode,
			Via:        mode,
		})
	}
}

func (d *Daemon) completeCodexTurn(s *session.Session, b *codexBridge, epoch uint64, turnID string, completed bool, emittedAtMs int64) {
	b.mu.Lock()
	if b.epoch != epoch {
		b.mu.Unlock()
		return
	}
	if b.isStaleTurnLocked(turnID) {
		b.mu.Unlock()
		return
	}
	if !b.markTurnCompletedLocked(turnID) {
		b.settleTurnLocked()
		b.mu.Unlock()
		return
	}
	step := cmp.Or(turnID, b.activeTurn, "turn")
	b.settleTurnLocked()
	b.fgItems = map[string]bool{}
	b.fgProcesses = map[string]bool{}
	b.mu.Unlock()

	d.live.take(livePost{Session: s.ID(), Step: step, End: true})
	d.maybeBindCodexThread(s, b, epoch)
	b.scheduleBackgroundRefresh(s)
	seq := b.seqFor(emittedAtMs)
	if completed {
		d.refreshActivity(s)
		// Told once, whether this or Codex's Stop hook tells of it first.
		if s.ReportTurnEnd(seq) {
			d.turnDoneHooks(s)
		}
	} else {
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

func (d *Daemon) maybeSwitchCodexThread(s *session.Session, b *codexBridge, threadID, statusType string, epoch uint64) bool {
	client := b.currentClient()
	if client == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
	defer cancel()
	res, err := client.ThreadRead(ctx, threadID, false)
	if err != nil {
		return false
	}
	if res.Thread.Ephemeral || res.Thread.IsSubagent() {
		b.mu.Lock()
		if b.epoch == epoch {
			b.ignored[threadID] = true
		}
		b.mu.Unlock()
		return false
	}
	var (
		reportFast  bool
		fastModeVal bool
		switchUsage = &protocol.Usage{}
	)
	b.mu.Lock()
	if b.epoch != epoch {
		b.mu.Unlock()
		return false
	}
	if b.abandoned[threadID] && statusType != "active" {
		b.mu.Unlock()
		return false
	}
	if b.tid != "" && b.tid != threadID {
		b.abandoned[b.tid] = true
	}
	delete(b.abandoned, threadID)
	b.tid = threadID
	b.pendingPath = res.Thread.Path
	b.subscribed = false
	b.bound = false
	if res.Thread.Model != "" && !b.modelDirty {
		b.model = res.Thread.Model
		b.modelOverride = res.Thread.Model
		switchUsage.Model = res.Thread.Model
	}
	if res.Thread.ReasoningEffort != "" && !b.effortDirty {
		b.effort = res.Thread.ReasoningEffort
		b.effortOverride = res.Thread.ReasoningEffort
		switchUsage.Effort = res.Thread.ReasoningEffort
	}
	if res.ServiceTier != "" && !b.serviceTierDirty {
		fastModeVal = appserver.IsFastServiceTier(res.ServiceTier)
		b.fastMode = fastModeVal
		b.serviceTierOverride = appserver.ServiceTierForFastMode(fastModeVal)
		reportFast = true
		switchUsage.FastMode = new(fastModeVal)
	}
	b.settleTurnLocked()
	b.fgItems = map[string]bool{}
	b.fgProcesses = map[string]bool{}
	b.mu.Unlock()
	if b.isCurrentEpoch(epoch) {
		if !switchUsage.IsZero() && s != nil {
			s.Report(switchUsage)
			d.live.notifyChanged(s.ID())
		}
		if reportFast && s != nil {
			s.ReportFastMode(fastModeVal)
		}
		s.ClearGoal()
		if res.Thread.Goal != nil {
			canEdit, canClear := b.goalActionCapabilities()
			if goal := appserver.MapThreadGoal(res.Thread.Goal, threadID, canEdit, canClear, time.Now()); goal != nil {
				s.ReportBridgeGoal(goal)
			}
		}
	}
	b.rebindTaskBridge(s, epoch)
	b.scheduleBackgroundRefresh(s)
	return true
}

func (d *Daemon) trySubscribeCodexThread(s *session.Session, b *codexBridge, threadID string, epoch uint64) {
	client := b.currentClient()
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
	defer cancel()
	res, err := resumeCodexThread(ctx, client, appserver.ThreadResumeParams{
		ThreadID:     threadID,
		ExcludeTurns: true,
	})
	if err != nil {
		return
	}
	var (
		reportFast  bool
		fastModeVal bool
		u           = &protocol.Usage{}
	)
	meta := &protocol.Usage{}
	applyThreadMetadata(meta, res.Model, res.ReasoningEffort, res.ApprovalPolicy, res.Sandbox, res.CollaborationMode)
	approval := parseCodexApproval(res.ApprovalPolicy)
	sandboxStr := normalizeCodexSandbox(res.Sandbox)
	var collabMode string
	if res.CollaborationMode != nil {
		collabMode = strings.TrimSpace(res.CollaborationMode.Mode)
	}
	b.mu.Lock()
	if b.epoch == epoch && b.tid == threadID {
		b.subscribed = true
		if res.Thread.Path != "" {
			b.pendingPath = res.Thread.Path
		}
		if meta.GetModel() != "" && !b.modelDirty {
			b.model = meta.GetModel()
			b.modelOverride = meta.GetModel()
			u.Model = meta.GetModel()
		}
		if meta.GetEffort() != "" && !b.effortDirty {
			b.effort = meta.GetEffort()
			b.effortOverride = meta.GetEffort()
			u.Effort = meta.GetEffort()
		}
		if !b.modeDirty {
			if approval != "" {
				b.approvalPolicy = approval
			}
			if sandboxStr != "" {
				b.sandboxMode = sandboxStr
			}
			if collabMode != "" {
				b.collabMode = collabMode
			}
			if meta.GetPermissionMode() != "" {
				b.permissionMode = meta.GetPermissionMode()
				b.modeOverride = meta.GetPermissionMode()
				u.PermissionMode = meta.GetPermissionMode()
			}
		}
		if res.ServiceTier != "" && !b.serviceTierDirty {
			fastModeVal = appserver.IsFastServiceTier(res.ServiceTier)
			b.fastMode = fastModeVal
			b.serviceTierOverride = appserver.ServiceTierForFastMode(fastModeVal)
			reportFast = true
		}
	}
	b.mu.Unlock()
	if reportFast {
		u.FastMode = new(fastModeVal)
	}
	if !u.IsZero() && s != nil && b.isCurrentEpoch(epoch) {
		s.Report(u)
		d.live.notifyChanged(s.ID())
	}
	if reportFast && s != nil && b.isCurrentEpoch(epoch) {
		s.ReportFastMode(fastModeVal)
	}
	if res.Thread.Goal != nil && s != nil && b.isCurrentEpoch(epoch) && b.threadID() == threadID {
		canEdit, canClear := b.goalActionCapabilities()
		if goal := appserver.MapThreadGoal(res.Thread.Goal, threadID, canEdit, canClear, time.Now()); goal != nil {
			s.ReportBridgeGoal(goal)
		}
	}
}

// maybeBindCodexThread binds the active thread's ConversationId and rollout path
// once its rollout file actually exists on disk and verifies.
func (d *Daemon) maybeBindCodexThread(s *session.Session, b *codexBridge, epoch uint64) {
	b.mu.Lock()
	if b.epoch != epoch {
		b.mu.Unlock()
		return
	}
	tid := b.tid
	path := b.pendingPath
	bound := b.bound
	client := b.client
	b.mu.Unlock()
	if tid == "" || bound {
		return
	}
	if path == "" && client != nil {
		ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
		res, err := client.ThreadRead(ctx, tid, false)
		cancel()
		if err == nil && res.Thread.Path != "" {
			path = res.Thread.Path
			b.mu.Lock()
			if b.epoch == epoch && b.tid == tid {
				b.pendingPath = path
			}
			b.mu.Unlock()
		}
	}
	verified := verifiedTranscriptPath(s, tid, path)
	if verified == "" {
		return
	}
	if err := d.bindConversation(s, tid, verified); err == nil {
		b.mu.Lock()
		same := b.epoch == epoch && b.tid == tid
		if same {
			b.bound = true
		}
		b.mu.Unlock()
		if same {
			b.scheduleBackgroundRefresh(s)
		}
	}
}

func verifiedTranscriptPath(s *session.Session, threadID, path string) string {
	if path == "" || s == nil {
		return ""
	}
	info := s.Info()
	info.ConversationId = threadID
	if transcript.Verify(info, path) == nil {
		return path
	}
	return ""
}

func tokenUsageToProto(tu appserver.ThreadTokenUsage) *protocol.Usage {
	input := max(tu.Total.InputTokens-tu.Total.CachedInputTokens, 0)
	u := &protocol.Usage{
		Input:       input,
		CachedInput: tu.Total.CachedInputTokens,
		Output:      tu.Total.OutputTokens,
		Context:     tu.Last.InputTokens,
	}
	if tu.ModelContextWindow != nil && *tu.ModelContextWindow > 0 {
		u.Window = *tu.ModelContextWindow
	}
	return u
}

func applyRateLimits(u *protocol.Usage, snap appserver.RateLimitSnapshot) {
	for _, w := range []*appserver.RateLimitWindow{snap.Primary, snap.Secondary} {
		if w != nil && w.WindowDurationMins > 0 {
			u.SetLimit(&protocol.RateLimit{
				Minutes: w.WindowDurationMins,
				Used:    w.UsedPercent,
				Resets:  w.ResetsAt,
			})
		}
	}
}

func applyThreadMetadata(u *protocol.Usage, model, effort string, rawApproval, rawSandbox json.RawMessage, collab *appserver.CollaborationMode) {
	if model != "" {
		u.Model = model
	}
	if effort == "" && collab != nil && collab.Settings.ReasoningEffort != nil {
		effort = strings.TrimSpace(*collab.Settings.ReasoningEffort)
	}
	if effort != "" {
		u.Effort = effort
	}
	var collabMode string
	if collab != nil {
		collabMode = collab.Mode
	}
	if mode := codexPermissionMode(parseCodexApproval(rawApproval), normalizeCodexSandbox(rawSandbox), collabMode); mode != "" {
		u.PermissionMode = mode
	}
}

func mergeEnvSlice(base []string, overrides map[string]string) []string {
	return agent.BuildChildEnv(base, overrides)
}
