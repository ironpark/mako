package codexbridge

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
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (m *Manager) runBridge(s *session.Session, b *Bridge) {
	defer func() {
		b.releaseTaskBridge(s)
		if m.Remove(s.ID(), b) {
			m.hooks.RefreshDynamicCaps(s)
		}
	}()
	var daemonDone <-chan struct{}
	if lt := m.runtime().Lifetime; lt != nil {
		daemonDone = lt.Done()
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
				if b.HasCore() {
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
				m.HandleNotification(s, b, n, epoch)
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
				if b.HasCore() {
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

func (m *Manager) HandleNotification(s *session.Session, b *Bridge, n appserver.Notification, epoch uint64) {
	if !b.isCurrentEpoch(epoch) {
		return
	}
	defer m.ObserveAuthNotification(s, b, n, epoch)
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
				m.hooks.NotifyLiveChanged(s.ID())
			}
			if shouldFlush {
				go b.flushPendingSettings(s, epoch)
			}
			m.maybeBindThread(s, b, epoch)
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
				m.hooks.NotifyLiveChanged(s.ID())
			}
			s.ClearGoal()
			if p.Thread.Goal != nil {
				canEdit, canClear := b.GoalActionCapabilities()
				if goal := appserver.MapThreadGoal(p.Thread.Goal, p.Thread.ID, canEdit, canClear, time.Now()); goal != nil {
					s.ReportBridgeGoal(goal)
				}
			}
		}
		if shouldFlush {
			go b.flushPendingSettings(s, epoch)
		}
		b.RebindTaskBridge(s, epoch)
		m.maybeBindThread(s, b, epoch)
		b.ScheduleBackgroundRefresh(s)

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
			if !m.maybeSwitchThread(s, b, p.ThreadID, p.Status.Type, epoch) {
				return
			}
			curTID = p.ThreadID
			b.mu.Lock()
			subscribed = b.subscribed
			b.mu.Unlock()
		}

		if p.ThreadID == curTID && (p.Status.Type == "active" || p.Status.Type == "idle") {
			if !subscribed {
				m.trySubscribeThread(s, b, p.ThreadID, epoch)
			}
			m.maybeBindThread(s, b, epoch)
		}
		if !b.isCurrentEpoch(epoch) || p.ThreadID != b.ThreadID() {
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
			told := func() {}
			if b.epoch == epoch {
				// Idle can release the abort waiter before turn/completed.
				if aborting && wasActive {
					b.interrupts++
					b.holdQueueLocked()
				}
				told = b.endTurnLocked()
			}
			b.mu.Unlock()
			if aborting && wasActive {
				m.hooks.TakeLive(bridgehost.LivePost{Session: s.ID(), Step: step, End: true})
				s.ReportStatus(protocol.AgentIdle, seq)
			} else if s.Info().GetStatus() == protocol.AgentWaiting {
				// Clear AgentWaiting once approval/input resolves without clobbering AgentDone.
				s.ReportStatus(protocol.AgentIdle, seq)
			}
			told()
		case "systemError":
			b.mu.Lock()
			wasActive := b.turnActive
			step := cmp.Or(b.activeTurn, "turn")
			told := func() {}
			if b.epoch == epoch {
				told = b.endTurnLocked()
			}
			b.mu.Unlock()
			if wasActive {
				m.hooks.TakeLive(bridgehost.LivePost{Session: s.ID(), Step: step, End: true})
			}
			if s.Info().GetStatus() != protocol.AgentDone {
				s.ReportStatus(protocol.AgentIdle, seq)
			}
			told()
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
		if p.ThreadID != b.ThreadID() {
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
		m.maybeBindThread(s, b, epoch)
		seq := b.seqFor(n.EmittedAtMs)
		s.ReportTold("", time.Unix(0, seq))
		s.ReportStatus(protocol.AgentWorking, seq)
		m.hooks.TakeLive(bridgehost.LivePost{Session: s.ID(), Step: step})

	case "item/started":
		var p appserver.ItemNotification
		if json.Unmarshal(n.Params, &p) != nil || p.Item.ID == "" {
			return
		}
		if w := b.sideWaiter(p.ThreadID); w != nil {
			if !isCodexSideAllowedItemType(p.Item.Type) {
				b.failSideToolAttempt(b.CurrentClient(), w, p.ThreadID, p.TurnID, p.Item.Type)
			}
			return
		}
		if p.ThreadID != b.ThreadID() {
			return
		}
		b.mu.Lock()
		if b.epoch != epoch {
			b.mu.Unlock()
			return
		}
		step := cmp.Or(p.TurnID, b.activeTurn, "turn")
		idx := b.blockIndexLocked(p.Item.ID)
		var pieces []bridgehost.LivePiece
		switch p.Item.Type {
		case "userMessage":
			b.beganWithLocked(p.Item)
		case "reasoning":
			if !b.thinkingSeen[p.Item.ID] {
				b.thinkingSeen[p.Item.ID] = true
				pieces = append(pieces, bridgehost.LivePiece{Kind: "thinking", Index: idx})
			}
		case "commandExecution":
			b.fgItems[p.Item.ID] = true
			if p.Item.ProcessID != "" {
				b.fgProcesses[p.Item.ProcessID] = true
			}
			pieces = append(pieces, bridgehost.LivePiece{Kind: "tool", Index: idx, Tool: "Bash"})
			if p.Item.Command != "" {
				pieces = append(pieces, bridgehost.LivePiece{Kind: "input", Index: idx, Text: p.Item.Command})
			}
		case "fileChange":
			pieces = append(pieces, bridgehost.LivePiece{Kind: "tool", Index: idx, Tool: "Edit"})
		case "mcpToolCall":
			pieces = append(pieces, bridgehost.LivePiece{Kind: "tool", Index: idx, Tool: cmp.Or(p.Item.Tool, p.Item.Server, "mcp")})
		case "webSearch":
			pieces = append(pieces, bridgehost.LivePiece{Kind: "tool", Index: idx, Tool: "WebSearch"})
			if p.Item.Query != "" {
				pieces = append(pieces, bridgehost.LivePiece{Kind: "input", Index: idx, Text: p.Item.Query})
			}
		case "collabAgentToolCall":
			pieces = append(pieces, bridgehost.LivePiece{Kind: "tool", Index: idx, Tool: cmp.Or(p.Item.Tool, "Agent")})
		}
		b.mu.Unlock()
		if len(pieces) > 0 {
			m.hooks.TakeLive(bridgehost.LivePost{Session: s.ID(), Step: step, Pieces: pieces})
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
		if p.ThreadID != b.ThreadID() {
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
		m.hooks.TakeLive(bridgehost.LivePost{
			Session: s.ID(),
			Step:    step,
			Pieces:  []bridgehost.LivePiece{{Kind: "text", Index: idx, Text: p.Delta}},
		})

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p appserver.ReasoningDeltaNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.ThreadID() {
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
		m.hooks.TakeLive(bridgehost.LivePost{
			Session: s.ID(),
			Step:    step,
			Pieces:  []bridgehost.LivePiece{{Kind: "thinking", Index: idx}},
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
				b.failSideToolAttempt(b.CurrentClient(), w, p.ThreadID, p.TurnID, p.Item.Type)
			}
			return
		}
		if p.ThreadID != b.ThreadID() {
			return
		}
		if p.Item.Type == "agentMessage" {
			b.mu.Lock()
			step := cmp.Or(p.TurnID, b.activeTurn, "turn")
			idx, known := b.itemIndices[cmp.Or(p.Item.ID, "msg")]
			current := b.epoch == epoch && !b.isStaleTurnLocked(p.TurnID)
			b.mu.Unlock()
			if current && known {
				m.hooks.TakeLive(bridgehost.LivePost{Session: s.ID(), Step: step, CompletedBefore: idx + 1})
			}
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
			b.ScheduleBackgroundRefresh(s)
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
		if p.ThreadID != b.ThreadID() {
			return
		}
		m.completeTurn(s, b, epoch, p.Turn.ID, p.Turn.Status, n.EmittedAtMs)

	case "thread/tokenUsage/updated":
		var p appserver.ThreadTokenUsageNotification
		if json.Unmarshal(n.Params, &p) != nil || p.ThreadID != b.ThreadID() {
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
		m.handleAccountUpdated(b, p, epoch)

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
		ApplyThreadMetadata(u, p.ThreadSettings.Model, p.ThreadSettings.Effort, p.ThreadSettings.ApprovalPolicy, p.ThreadSettings.SandboxPolicy, p.ThreadSettings.CollaborationMode)
		approval := ParseApproval(p.ThreadSettings.ApprovalPolicy)
		sandboxStr := NormalizeSandbox(p.ThreadSettings.SandboxPolicy)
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
			m.hooks.NotifyLiveChanged(s.ID())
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
		canEdit, canClear := b.GoalActionCapabilities()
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
			if evTID != "" && evTID != b.ThreadID() {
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
				m.completeTurn(s, b, epoch, turnID, "completed", n.EmittedAtMs)
			case "turn_aborted":
				m.completeTurn(s, b, epoch, turnID, "interrupted", n.EmittedAtMs)
			}
		}
	}
}

func (m *Manager) handleAccountUpdated(b *Bridge, p appserver.AccountUpdatedNotification, epoch uint64) {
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
		client := b.CurrentClient()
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

func (m *Manager) completeTurn(s *session.Session, b *Bridge, epoch uint64, turnID, status string, emittedAtMs int64) {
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
	// Some servers send turn/completed without the last item/completed.
	completedBefore := b.nextBlock
	if status == "interrupted" {
		b.interrupts++
		b.holdQueueLocked()
	}
	defer b.endTurnLocked()()
	b.fgItems = map[string]bool{}
	b.fgProcesses = map[string]bool{}
	b.mu.Unlock()

	m.hooks.TakeLive(bridgehost.LivePost{Session: s.ID(), Step: step, End: true, CompletedBefore: completedBefore})
	m.maybeBindThread(s, b, epoch)
	b.ScheduleBackgroundRefresh(s)
	seq := b.seqFor(emittedAtMs)
	if status == "completed" {
		m.hooks.RefreshActivity(s)
		// Told once, whether this or Codex's Stop hook tells of it first.
		if s.ReportTurnEnd(seq) {
			m.hooks.TurnDone(s)
		}
	} else {
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

func (m *Manager) maybeSwitchThread(s *session.Session, b *Bridge, threadID, statusType string, epoch uint64) bool {
	client := b.CurrentClient()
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
	b.holdQueueLocked()
	b.fgItems = map[string]bool{}
	b.fgProcesses = map[string]bool{}
	b.mu.Unlock()
	if b.isCurrentEpoch(epoch) {
		if !switchUsage.IsZero() && s != nil {
			s.Report(switchUsage)
			m.hooks.NotifyLiveChanged(s.ID())
		}
		if reportFast && s != nil {
			s.ReportFastMode(fastModeVal)
		}
		s.ClearGoal()
		if res.Thread.Goal != nil {
			canEdit, canClear := b.GoalActionCapabilities()
			if goal := appserver.MapThreadGoal(res.Thread.Goal, threadID, canEdit, canClear, time.Now()); goal != nil {
				s.ReportBridgeGoal(goal)
			}
		}
	}
	b.RebindTaskBridge(s, epoch)
	b.ScheduleBackgroundRefresh(s)
	return true
}

func (m *Manager) trySubscribeThread(s *session.Session, b *Bridge, threadID string, epoch uint64) {
	client := b.CurrentClient()
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
	defer cancel()
	res, err := ResumeThread(ctx, client, appserver.ThreadResumeParams{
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
	ApplyThreadMetadata(meta, res.Model, res.ReasoningEffort, res.ApprovalPolicy, res.Sandbox, res.CollaborationMode)
	approval := ParseApproval(res.ApprovalPolicy)
	sandboxStr := NormalizeSandbox(res.Sandbox)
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
		m.hooks.NotifyLiveChanged(s.ID())
	}
	if reportFast && s != nil && b.isCurrentEpoch(epoch) {
		s.ReportFastMode(fastModeVal)
	}
	if res.Thread.Goal != nil && s != nil && b.isCurrentEpoch(epoch) && b.ThreadID() == threadID {
		canEdit, canClear := b.GoalActionCapabilities()
		if goal := appserver.MapThreadGoal(res.Thread.Goal, threadID, canEdit, canClear, time.Now()); goal != nil {
			s.ReportBridgeGoal(goal)
		}
	}
}

// maybeBindCodexThread binds the active thread's ConversationId and rollout path
// once its rollout file actually exists on disk and verifies.
func (m *Manager) maybeBindThread(s *session.Session, b *Bridge, epoch uint64) {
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
	if err := m.hooks.BindConversation(s, tid, verified); err == nil {
		b.mu.Lock()
		same := b.epoch == epoch && b.tid == tid
		if same {
			b.bound = true
		}
		b.mu.Unlock()
		if same {
			b.ScheduleBackgroundRefresh(s)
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

func ApplyThreadMetadata(u *protocol.Usage, model, effort string, rawApproval, rawSandbox json.RawMessage, collab *appserver.CollaborationMode) {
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
	if mode := appserver.PermissionMode(ParseApproval(rawApproval), NormalizeSandbox(rawSandbox), collabMode); mode != "" {
		u.PermissionMode = mode
	}
}

func MergeEnvSlice(base []string, overrides map[string]string) []string {
	return agent.BuildChildEnv(base, overrides)
}
