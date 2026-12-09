package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Prompt dispatch & turn cancellation ----------------------------------------

func (b *acpBridge) sendPrompt(ctx context.Context, text string) error {
	return b.dispatchPrompt(ctx, text, false)
}

func (b *acpBridge) sendUserPrompt(ctx context.Context, text string) error {
	return b.dispatchPrompt(ctx, text, true)
}

func (b *acpBridge) dispatchPrompt(ctx context.Context, text string, resolveAttachments bool) error {
	_, err := b.dispatchPromptStatus(ctx, text, resolveAttachments)
	return err
}

func (b *acpBridge) dispatchPromptStatus(ctx context.Context, text string, resolveAttachments bool) (DeliveryStatus, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return DeliveryAccepted, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return DeliveryUnsentError, ctx.Err()
	}
	if b.ctx.Err() != nil {
		return DeliveryUnsentError, errors.New("acp session is closed")
	}

	if b.protoVersion == "v1" {
		// ACP v1 executes one turn at a time; enqueue FIRST before mutating
		// transcript/streaming buffers so queued prompts never corrupt an
		// in-flight turn's output or write phantom records on full queue.
		q := acpQueuedPrompt{text: text, resolveAttachments: resolveAttachments}
		if b.v1Sess != nil {
			q.state = &atomic.Int32{}
			q.dispatched = make(chan acpDispatchResult, 1)
		}
		select {
		case b.v1Queue <- q:
		case <-b.ctx.Done():
			return DeliveryUnsentError, errors.New("acp session is closed")
		default:
			return DeliveryUnsentError, fmt.Errorf("%w: acp prompt queue is full", errDeliveryTransient)
		}
		if q.dispatched == nil {
			return DeliveryAccepted, nil
		}
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		awaitClosed := func() (DeliveryStatus, error) {
			select {
			case res := <-q.dispatched:
				return res.status, res.err
			default:
				if q.state.Load() == acpPromptCancelled {
					res := <-q.dispatched
					return res.status, res.err
				}
				return DeliveryUncertain, errors.New("acp session is closed")
			}
		}
		select {
		case res := <-q.dispatched:
			return res.status, res.err
		case <-b.ctx.Done():
			if q.state.CompareAndSwap(acpPromptQueued, acpPromptCancelled) {
				return DeliveryUnsentError, errors.New("acp session is closed")
			}
			return awaitClosed()
		case <-ctxDone:
			if q.state.CompareAndSwap(acpPromptQueued, acpPromptCancelled) {
				return DeliveryUnsentError, ctx.Err()
			}
			// executeV1Turn already claimed q and is dispatching it now.
			select {
			case res := <-q.dispatched:
				return res.status, res.err
			case <-b.ctx.Done():
				return awaitClosed()
			}
		}
	}

	// ACP v2 accepts prompts asynchronously and reports turn completion via
	// state_update (running -> idle). Serialize prompt submission so concurrent
	// senders (composer + inter-agent delivery) preserve wire/transcript order.
	b.v2PromptMu.Lock()
	defer b.v2PromptMu.Unlock()

	if ctx != nil && ctx.Err() != nil {
		return DeliveryUnsentError, ctx.Err()
	}
	if b.ctx.Err() != nil || b.agent == nil || b.agent.V2 == nil {
		return DeliveryUnsentError, errors.New("acp session is closed")
	}

	blocks, images := b.buildV2PromptBlocks(text, resolveAttachments)
	if err := b.beginTurnState(ctx, text, images); err != nil {
		b.handlePromptError(err)
		return DeliveryUnsentError, err
	}
	promptCtx, cancel := context.WithTimeout(b.ctx, acpInitTimeout)
	defer cancel()
	if ctx != nil {
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
	}
	if _, err := b.agent.V2.Prompt(promptCtx, &acp2.PromptRequest{
		SessionID: acp2.SessionID(b.acpSessionID.Load()),
		Prompt:    blocks,
	}); err != nil {
		b.handlePromptError(err)
		return classifyACPPromptError(err), err
	}
	return DeliveryAccepted, nil
}

func (b *acpBridge) beginTurnState(ctx context.Context, text string, images []string) error {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	return b.commitTurnStateLocked(ctx, text, images)
}

func (b *acpBridge) commitTurnStateLocked(ctx context.Context, text string, images []string) error {
	b.transcriptMu.Lock()
	b.replayRecords = nil
	b.transcriptMu.Unlock()
	b.flushOpenMessage()

	s := b.session()
	seq := b.nextSeq()
	if s != nil {
		s.ReportStatus(protocol.AgentWorking, seq)
		s.ClearAuthErrorNow()
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[1;36m>\x1b[0m %s\r\n", text)))
		b.d.live.clearSuggestion(b.sessionID)
		b.d.checkpointTurn(ctx, s, seq, agent.Event{Prompt: text})
	}

	b.appendRecord(acp.Record{
		Type:   "user",
		ID:     conversationUUID(),
		Text:   text,
		Images: slices.Clone(images),
	})

	b.stateMu.Lock()
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	b.textIdx = 0
	b.thoughtIdx = 1
	b.toolBlockIdx = 2
	b.curMsgID = ""
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.stateMu.Unlock()
	// Publish the user record and new open turn before the agent can receive
	// the prompt, including when it goes offline before its first update.
	if b.checkpointReady.Load() {
		p, err := b.checkpointLocked()
		if err != nil {
			return err
		}
		return b.stdio.SendACPCheckpoint(p)
	}
	return nil
}

func (b *acpBridge) dispatchV1Turn(turnCtx context.Context, text string, images []string, blocks []acp1.ContentBlock) (*acp1.Turn, DeliveryStatus, error) {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()

	// Prepare clean turn state and capture the pre-turn code checkpoint BEFORE
	// sending the prompt so fast agents cannot stream updates into a buffer
	// about to be reset or edit files before the checkpoint runs.
	b.flushOpenMessage()
	s := b.session()
	seq := b.nextSeq()
	if s != nil {
		b.d.checkpointTurn(b.ctx, s, seq, agent.Event{Prompt: text})
	}
	b.stateMu.Lock()
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	b.textIdx = 0
	b.thoughtIdx = 1
	b.toolBlockIdx = 2
	b.curMsgID = ""
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.stateMu.Unlock()

	// Hold transcriptMu across v1Sess.Prompt and writing the user record so
	// (a) pre-write Prompt errors never write a phantom user record, and
	// (b) incoming session/update records cannot land in the transcript before
	// the user record. v1Sess.Prompt only encodes and queues onto the write
	// channel without waiting for notifications or responses.
	b.transcriptMu.Lock()
	turn, err := b.v1Sess.Prompt(turnCtx, blocks...)
	if err != nil {
		b.transcriptMu.Unlock()
		return nil, DeliveryUnsentError, err
	}
	b.replayRecords = nil
	if w := b.logWriter.Load(); w != nil {
		if werr := w.Append(acp.Record{
			Type:   "user",
			ID:     conversationUUID(),
			Text:   text,
			Images: slices.Clone(images),
		}); werr != nil {
			b.d.log.Warn("acp transcript append failed", "session", b.sessionID, "type", "user", "err", werr)
		}
	}
	b.transcriptMu.Unlock()

	if s != nil {
		s.ReportStatus(protocol.AgentWorking, seq)
		s.ClearAuthErrorNow()
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[1;36m>\x1b[0m %s\r\n", text)))
		b.d.live.clearSuggestion(b.sessionID)
	}

	if b.checkpointReady.Load() {
		p, err := b.checkpointLocked()
		if err != nil {
			return turn, DeliveryUncertain, err
		}
		if err := b.stdio.SendACPCheckpoint(p); err != nil {
			return turn, DeliveryUncertain, err
		}
	}
	return turn, DeliveryAccepted, nil
}

func (b *acpBridge) runV1TurnQueue() {
	if b.restoredTurn != nil {
		select {
		case <-b.restoredTurn:
		case <-b.ctx.Done():
			return
		}
	}
	for {
		select {
		case <-b.ctx.Done():
			return
		case q := <-b.v1Queue:
			b.executeV1Turn(q)
		}
	}
}

func (b *acpBridge) executeV1Turn(q acpQueuedPrompt) {
	if q.state != nil && !q.state.CompareAndSwap(acpPromptQueued, acpPromptDispatching) {
		return
	}
	b.turnMu.Lock()
	startGen := b.cancelGen
	b.turnMu.Unlock()

	blocks, images := b.buildV1PromptBlocks(q.text, q.resolveAttachments)

	turnCtx, cancel := context.WithCancel(b.ctx)
	b.turnMu.Lock()
	if b.cancelGen != startGen || b.ctx.Err() != nil {
		b.turnMu.Unlock()
		cancel()
		q.finish(DeliveryUnsentError, errors.New("acp turn cancelled"))
		return
	}
	b.turnCancel = cancel
	b.turnMu.Unlock()
	defer func() {
		cancel()
		b.turnMu.Lock()
		b.turnCancel = nil
		b.turnMu.Unlock()
	}()

	turn, status, err := b.dispatchV1Turn(turnCtx, q.text, images, blocks)
	q.finish(status, err)
	if err != nil {
		if turn == nil {
			b.handlePromptError(err)
			return
		}
		// Prompt was already dispatched before checkpoint failed: keep waiting
		// for turn completion so bridge state stays synchronized.
	}
	resp, err := turn.Wait()
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	if b.detached.Load() {
		return
	}
	b.applied = max(b.applied, b.promptReplySeq)
	b.promptReplySeq = 0
	defer b.requestCheckpoint()
	b.flushOpenMessage()
	b.finishLiveStep()

	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	if err != nil {
		if errors.Is(err, context.Canceled) || turnCtx.Err() != nil {
			if s := b.session(); s != nil {
				s.ReportStatus(protocol.AgentIdle, seq)
			}
			return
		}
		b.handlePromptError(err)
		return
	}

	if resp != nil && resp.Usage != nil {
		b.recordTokenUsage(resp.Usage.InputTokens, resp.Usage.GetCachedReadTokens(), resp.Usage.OutputTokens)
	}
	if s := b.session(); s != nil {
		b.d.refreshActivity(s)
		if resp != nil && resp.StopReason == acp1.StopReasonCancelled {
			s.ReportStatus(protocol.AgentIdle, seq)
		} else if s.ReportTurnEnd(seq) && b.box == nil {
			go b.d.turnDoneHooks(s)
		}
	}
}

func (b *acpBridge) cancelTurn(ctx context.Context) {
	// Bump cancel generation first so an in-progress executeV1Turn building
	// attachments aborts before starting its prompt, and drain queued v1 prompts.
	b.turnMu.Lock()
	b.cancelGen++
	tc := b.turnCancel
	b.turnMu.Unlock()

	for {
		select {
		case q := <-b.v1Queue:
			if q.state == nil || q.state.CompareAndSwap(acpPromptQueued, acpPromptCancelled) {
				q.finish(DeliveryUnsentError, errors.New("acp turn cancelled"))
			}
		default:
			goto drained
		}
	}
drained:
	// Send session/cancel first, then release any blocked RequestPermission with
	// ACP's cancelled outcome (per spec) and interrupt active client terminals.
	cancelCtx, cancel := context.WithTimeout(ctx, acpCancelTimeout)
	defer cancel()
	if b.agent != nil && b.agent.V2 != nil {
		_ = b.agent.V2.CancelSession(cancelCtx, &acp2.CancelSessionNotification{
			SessionID: acp2.SessionID(b.acpSessionID.Load()),
		})
	} else if tc != nil {
		// Cancelling turnCtx triggers acp1.ClientSession's AfterFunc which sends
		// session/cancel once (avoiding duplicate session/cancel notifications).
		tc()
	} else if b.v1Sess != nil {
		_ = b.v1Sess.Cancel(cancelCtx)
	}
	// Release the restored v1 turn gate only AFTER draining v1Queue and sending
	// session/cancel so runV1TurnQueue cannot race ahead with a stale prompt.
	if b.restoredTurn != nil {
		b.restoredTurnDone.Do(func() { close(b.restoredTurn) })
	}
	b.d.approvals.cancelSession(b.sessionID)
	b.d.secretAsks.abortSession(b.sessionID)
	b.killActiveTerminals()

	b.flushOpenMessage()
	b.d.live.clear(b.sessionID)
	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	if s := b.session(); s != nil {
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

func (b *acpBridge) handlePromptError(err error) {
	if b.detached.Load() {
		return
	}
	b.flushOpenMessage()
	b.d.live.clear(b.sessionID)
	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	s := b.session()
	if s == nil {
		return
	}
	var reqErr *acpgo.RequestError
	if errors.As(err, &reqErr) && int(reqErr.Code) == int(acp1.ErrorCodeAuthenticationRequired) {
		s.ReportAuthError(&protocol.AuthError{
			Kind:     "auth",
			Summary:  fmt.Sprintf("%s requires authentication", b.agentName),
			Guidance: cmp.Or(reqErr.Message, "Authenticate the ACP agent and retry."),
		}, seq)
	} else {
		s.PostNotice(fmt.Sprintf("%s error", b.agentName), err.Error())
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[31m[error] %s\x1b[0m\r\n", err.Error())))
	}
	s.ReportStatus(protocol.AgentIdle, seq)
}

// Dynamic configuration & slash commands -------------------------------------

func (b *acpBridge) configure(ctx context.Context, mode, model, effort string) error {
	if mode != "" {
		if err := b.setMode(ctx, mode); err != nil {
			return err
		}
	}
	if model != "" {
		if err := b.setConfigChoice(ctx, "model", model); err != nil {
			return err
		}
	}
	if effort != "" {
		if err := b.setConfigChoice(ctx, "effort", effort); err != nil {
			return err
		}
	}
	if b.checkpointReady.Load() {
		return b.sendCheckpoint()
	}
	return nil
}

func (b *acpBridge) configureBestEffort(ctx context.Context, mode, model, effort string) error {
	var errs []error
	if mode != "" {
		if err := b.setMode(ctx, mode); err != nil {
			errs = append(errs, err)
		}
	}
	if model != "" {
		if err := b.setConfigChoice(ctx, "model", model); err != nil {
			errs = append(errs, err)
		}
	}
	if effort != "" {
		if err := b.setConfigChoice(ctx, "effort", effort); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (b *acpBridge) setMode(ctx context.Context, mode string) error {
	b.cfgMu.RLock()
	modeOpt := b.modeOpt
	hasLegacy := len(b.legacyModes) > 0
	b.cfgMu.RUnlock()

	if modeOpt.configID != "" {
		if err := b.sendSetConfigOption(ctx, modeOpt.configID, mode); err != nil {
			return err
		}
		b.cfgMu.Lock()
		b.userMode = mode
		b.cfgMu.Unlock()
		b.requestCheckpoint()
		return nil
	}
	if b.agent.V1 != nil && hasLegacy {
		if _, err := b.agent.V1.SetSessionMode(ctx, &acp1.SetSessionModeRequest{
			SessionID: acp1.SessionID(b.acpSessionID.Load()),
			ModeID:    acp1.SessionModeID(mode),
		}); err != nil {
			return err
		}
		b.cfgMu.Lock()
		b.currentMode = mode
		b.userMode = mode
		b.cfgMu.Unlock()
		b.syncSessionControls()
		return nil
	}
	return fmt.Errorf("agent %q does not expose session modes", b.agentName)
}

func (b *acpBridge) setConfigChoice(ctx context.Context, which, value string) error {
	b.cfgMu.RLock()
	var opt acpConfigChoice
	if which == "model" {
		opt = b.modelOpt
	} else {
		opt = b.effortOpt
	}
	b.cfgMu.RUnlock()
	if opt.configID == "" {
		return fmt.Errorf("agent %q does not expose %s selection", b.agentName, which)
	}
	return b.sendSetConfigOption(ctx, opt.configID, value)
}

func (b *acpBridge) sendSetConfigOption(ctx context.Context, configID, value string) error {
	if b.agent.V2 != nil {
		req := acp2.NewSetSessionConfigOptionRequest(acp2.SetSessionConfigOptionRequestID{
			SessionID: acp2.SessionID(b.acpSessionID.Load()),
			ConfigID:  acp2.SessionConfigID(configID),
			Value:     acp2.SessionConfigValueID(value),
		})
		resp, err := b.agent.V2.SetSessionConfigOption(ctx, &req)
		if err != nil {
			return err
		}
		if resp != nil {
			b.applyV2ConfigOptions(resp.ConfigOptions)
		}
		return nil
	}
	req := acp1.NewSetSessionConfigOptionRequest(acp1.SetSessionConfigOptionRequestUntagged{
		SessionID: acp1.SessionID(b.acpSessionID.Load()),
		ConfigID:  acp1.SessionConfigID(configID),
		Value:     acp1.SessionConfigValueID(value),
	})
	resp, err := b.agent.V1.SetSessionConfigOption(ctx, &req)
	if err != nil {
		return err
	}
	if resp != nil {
		b.applyV1ConfigOptions(resp.ConfigOptions)
	}
	return nil
}

func (b *acpBridge) applyV1Modes(modes *acp1.SessionModeState) {
	if modes == nil {
		return
	}
	ids := make([]string, 0, len(modes.AvailableModes))
	for _, m := range modes.AvailableModes {
		if id := string(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	b.cfgMu.Lock()
	b.legacyModes = ids
	b.currentMode = string(modes.CurrentModeID)
	b.cfgMu.Unlock()
	b.syncSessionControls()
}

func extractSelectItems(raw []byte) ([]acpSelectItem, []string) {
	if len(raw) == 0 {
		return nil, nil
	}
	var flat []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	}
	if json.Unmarshal(raw, &flat) == nil {
		var items []acpSelectItem
		var vals []string
		for _, item := range flat {
			if item.Value != "" {
				items = append(items, acpSelectItem{value: item.Value, name: item.Name})
				vals = append(vals, item.Value)
			}
		}
		if len(vals) > 0 {
			return items, vals
		}
	}
	var grouped []struct {
		Options []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &grouped) == nil {
		var items []acpSelectItem
		var vals []string
		for _, g := range grouped {
			for _, item := range g.Options {
				if item.Value != "" {
					items = append(items, acpSelectItem{value: item.Value, name: item.Name})
					vals = append(vals, item.Value)
				}
			}
		}
		return items, vals
	}
	return nil, nil
}

func (b *acpBridge) discoveredModels() []agent.ModelInfo {
	b.cfgMu.RLock()
	models := buildACPModelInfos(b.modelOpt, b.effortOpt)
	b.cfgMu.RUnlock()
	return models
}

func (b *acpBridge) applyV1ConfigOptions(opts []acp1.SessionConfigOption) {
	if len(opts) == 0 {
		return
	}
	b.cfgMu.Lock()
	for _, opt := range opts {
		sel, ok := opt.Variant().(acp1.SessionConfigOptionSelect)
		if !ok {
			continue
		}
		items, vals := extractSelectItems(sel.Options.RawJSON())
		choice := acpConfigChoice{
			configID: string(sel.ID),
			current:  string(sel.CurrentValue),
			items:    items,
			values:   vals,
		}
		switch sel.GetCategory() {
		case acp1.SessionConfigOptionCategoryMode:
			b.modeOpt = choice
			b.currentMode = choice.current
		case acp1.SessionConfigOptionCategoryModel:
			b.modelOpt = choice
		case acp1.SessionConfigOptionCategoryThoughtLevel:
			b.effortOpt = choice
		default:
			lowerID := strings.ToLower(string(sel.ID))
			switch {
			case lowerID == "mode" && b.modeOpt.configID == "":
				b.modeOpt = choice
				b.currentMode = choice.current
			case lowerID == "model" && b.modelOpt.configID == "":
				b.modelOpt = choice
			case (lowerID == "effort" || lowerID == "thought_level" || lowerID == "reasoning_effort") && b.effortOpt.configID == "":
				b.effortOpt = choice
			}
		}
	}
	b.cfgMu.Unlock()
	b.recordConfiguredModelCatalog()
	b.syncSessionControls()
}

func (b *acpBridge) applyV2ConfigOptions(opts []acp2.SessionConfigOption) {
	if len(opts) == 0 {
		return
	}
	b.cfgMu.Lock()
	for _, opt := range opts {
		sel, ok := opt.Variant().(acp2.SessionConfigOptionSelect)
		if !ok {
			continue
		}
		items, vals := extractSelectItems(sel.Options.RawJSON())
		choice := acpConfigChoice{
			configID: string(sel.ConfigID),
			current:  string(sel.CurrentValue),
			items:    items,
			values:   vals,
		}
		switch sel.GetCategory() {
		case acp2.SessionConfigOptionCategoryMode:
			b.modeOpt = choice
			b.currentMode = choice.current
		case acp2.SessionConfigOptionCategoryModel:
			b.modelOpt = choice
		case acp2.SessionConfigOptionCategoryThoughtLevel:
			b.effortOpt = choice
		default:
			lowerID := strings.ToLower(string(sel.ConfigID))
			switch {
			case lowerID == "mode" && b.modeOpt.configID == "":
				b.modeOpt = choice
				b.currentMode = choice.current
			case lowerID == "model" && b.modelOpt.configID == "":
				b.modelOpt = choice
			case (lowerID == "effort" || lowerID == "thought_level" || lowerID == "reasoning_effort") && b.effortOpt.configID == "":
				b.effortOpt = choice
			}
		}
	}
	b.cfgMu.Unlock()
	b.recordConfiguredModelCatalog()
	b.syncSessionControls()
}

func (b *acpBridge) recordConfiguredModelCatalog() {
	if b.d != nil && b.profile == "" && (b.agentName != "omp" || agentspec.IsACP(b.agentName, b.d.followed().agents)) {
		b.d.recordACPModelCatalog(b.agentName, b.launch, b.discoveredModels())
	}
}

func (b *acpBridge) syncSessionControls() {
	defer b.requestCheckpoint()
	s := b.session()
	if s == nil {
		return
	}
	b.cfgMu.Lock()
	modes := b.modeOpt.values
	if len(modes) == 0 {
		modes = b.legacyModes
	}
	models := slices.Clone(b.modelOpt.values)
	efforts := slices.Clone(b.effortOpt.values)
	var catalog []agent.ModelInfo
	if b.agentName == "omp" {
		catalog = buildACPModelInfos(b.modelOpt, b.effortOpt)
	}
	curMode := cmp.Or(b.modeOpt.current, b.currentMode)
	curModel := b.modelOpt.current
	curEffort := b.effortOpt.current
	usageChanged := (curModel != "" || curEffort != "" || curMode != "") &&
		(curModel != b.lastUsageModel || curEffort != b.lastUsageEffort || curMode != b.lastUsageMode)
	if usageChanged {
		b.lastUsageModel = curModel
		b.lastUsageEffort = curEffort
		b.lastUsageMode = curMode
	}
	b.cfgMu.Unlock()

	if len(modes) > 0 {
		s.SetDynamicModes(slices.Clone(modes))
	}
	if len(models) > 0 {
		s.SetDynamicModels(models)
	}
	if b.agentName == "omp" {
		s.SetDynamicModelCatalog(toProtoModels(catalog))
	}
	if len(efforts) > 0 {
		s.SetDynamicEfforts(efforts)
	}
	if b.run != nil && b.d != nil {
		b.d.storeSessions().RunReportProvider(b.run, sessionstore.ProviderUpdate{
			Controls:    s.Info().GetControls(),
			SetControls: true,
		})
	}
	if curModel != "" || curEffort != "" || curMode != "" {
		s.Report(&protocol.Usage{
			Model:          curModel,
			Effort:         curEffort,
			PermissionMode: curMode,
		})
		if usageChanged && !b.replaying.Load() {
			b.appendRecord(acp.Record{
				Type:           "usage",
				Model:          curModel,
				Effort:         curEffort,
				PermissionMode: curMode,
			})
		}
	}
}

func (b *acpBridge) applyV1Commands(cmds []acp1.AvailableCommand) {
	out := make([]*protocol.Command, 0, len(cmds))
	for _, c := range cmds {
		if c.Name == "" {
			continue
		}
		args := ""
		if in := c.GetInput(); in != nil {
			args = in.Hint
		}
		out = append(out, &protocol.Command{
			Name:        strings.TrimPrefix(c.Name, "/"),
			Description: c.Description,
			Args:        args,
			Source:      "acp",
		})
	}
	b.stateMu.Lock()
	b.commands = out
	b.stateMu.Unlock()
	b.requestCheckpoint()
}

func (b *acpBridge) applyV2Commands(cmds []acp2.AvailableCommand) {
	out := make([]*protocol.Command, 0, len(cmds))
	for _, c := range cmds {
		cmd, ok := c.Variant().(acp2.AvailableCommandCommand)
		if !ok || cmd.Name == "" {
			continue
		}
		args := ""
		if in, ok := cmd.Input.Variant().(acp2.AvailableCommandInputText); ok {
			args = in.Hint
		}
		out = append(out, &protocol.Command{
			Name:        strings.TrimPrefix(cmd.Name, "/"),
			Description: cmd.Description,
			Args:        args,
			Source:      "acp",
		})
	}
	b.stateMu.Lock()
	b.commands = out
	b.stateMu.Unlock()
	b.requestCheckpoint()
}

func (b *acpBridge) availableCommands() *protocol.Commands {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	out := &protocol.Commands{Commands: make([]*protocol.Command, len(b.commands))}
	copy(out.Commands, b.commands)
	return out
}

// Streaming & transcript helpers ---------------------------------------------

func (b *acpBridge) appendAssistantDelta(msgID, delta string) {
	if delta == "" || b.replaying.Load() {
		return
	}
	var flushed *acp.Record
	b.stateMu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && (b.curText.Len() > 0 || len(b.curImages) > 0) {
		flushed = &acp.Record{
			Type:   "assistant",
			ID:     b.curMsgID,
			Text:   b.curText.String(),
			Images: slices.Clone(b.curImages),
		}
		b.curText.Reset()
		b.curImages = nil
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
		b.curMsgID = msgID
	} else if msgID != "" && b.curMsgID == "" {
		b.curMsgID = msgID
	}
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curText.WriteString(delta)
	step := b.curStep
	idx := b.textIdx
	b.stateMu.Unlock()

	if flushed != nil {
		b.appendRecord(*flushed)
	}
	b.d.live.take(livePost{
		Session: b.sessionID,
		Step:    step,
		Pieces:  []livePiece{{Kind: "text", Index: idx, Text: delta}},
	})
	if s := b.session(); s != nil {
		s.FeedVirtual([]byte(strings.ReplaceAll(delta, "\n", "\r\n")))
	}
}

func (b *acpBridge) replaceAssistantText(msgID, fullText string, images []string) {
	if b.replaying.Load() {
		return
	}
	var flushed *acp.Record
	b.stateMu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && (b.curText.Len() > 0 || len(b.curImages) > 0) {
		flushed = &acp.Record{
			Type:   "assistant",
			ID:     b.curMsgID,
			Text:   b.curText.String(),
			Images: slices.Clone(b.curImages),
		}
		b.curText.Reset()
		b.curImages = nil
	}
	b.curMsgID = msgID
	b.curText.Reset()
	b.curText.WriteString(fullText)
	b.curImages = slices.Clone(images)
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	step := b.curStep
	idx := b.textIdx
	b.stateMu.Unlock()

	if flushed != nil {
		b.appendRecord(*flushed)
	}
	if fullText != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "text", Index: idx, Text: fullText}},
		})
		if s := b.session(); s != nil {
			s.FeedVirtual([]byte(strings.ReplaceAll(fullText, "\n", "\r\n")))
		}
	}
}

func (b *acpBridge) appendThoughtDelta(delta string) {
	if delta == "" || b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curThought.WriteString(delta)
	snippet := lastNonEmptyLine(b.curThought.String())
	step := b.curStep
	idx := b.thoughtIdx
	b.stateMu.Unlock()

	if snippet != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "thinking", Index: idx, Text: snippet}},
		})
	}
}

func (b *acpBridge) replaceThoughtText(fullText string) {
	if b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curThought.Reset()
	b.curThought.WriteString(fullText)
	snippet := lastNonEmptyLine(fullText)
	step := b.curStep
	idx := b.thoughtIdx
	b.stateMu.Unlock()

	if snippet != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "thinking", Index: idx, Text: snippet}},
		})
	}
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for _, line := range slices.Backward(lines) {
		if l := strings.TrimSpace(line); l != "" {
			if len(l) > 240 {
				return truncateUTF8(l, 240) + "…"
			}
			return l
		}
	}
	return ""
}

func (b *acpBridge) flushOpenMessage() {
	b.stateMu.Lock()
	text := b.curText.String()
	msgID := b.curMsgID
	imgs := slices.Clone(b.curImages)
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.curMsgID = ""
	b.stateMu.Unlock()

	if strings.TrimSpace(text) != "" || len(imgs) > 0 {
		b.appendRecord(acp.Record{
			Type:   "assistant",
			ID:     cmp.Or(msgID, conversationUUID()),
			Text:   text,
			Images: imgs,
		})
	}
}

func (b *acpBridge) finishLiveStep() {
	b.stateMu.Lock()
	step := b.curStep
	b.stateMu.Unlock()
	if step != "" {
		b.d.live.take(livePost{Session: b.sessionID, Step: step, End: true})
	}
}

func (b *acpBridge) emitToolUpdate(
	id, name, title, acpKind, status string,
	rawInput, rawOutput []byte,
	locations []string,
	contentText string,
	termID string,
	appendContent bool,
) {
	if id == "" || b.replaying.Load() {
		return
	}
	// Flush preceding assistant text so transcript ordering preserves text -> tool -> text.
	b.flushOpenMessage()

	b.stateMu.Lock()
	st := b.tools[id]
	if st == nil {
		st = &acpToolState{id: id}
		b.tools[id] = st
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
		st.locations = locations
	}
	if len(rawInput) > 0 {
		if m := agent.Fields(rawInput); len(m) > 0 {
			st.rawInput = m
		}
	}
	if termID != "" {
		st.termID = termID
	}
	if contentText != "" {
		if !appendContent {
			st.content.Reset()
		}
		if room := acpMaxToolOutputSize - st.content.Len(); room > 0 {
			if st.content.Len() > 0 && appendContent {
				st.content.WriteByte('\n')
				room--
			}
			if room > 0 {
				if len(contentText) > room {
					contentText = truncateUTF8(contentText, room)
				}
				st.content.WriteString(contentText)
			}
		}
	}

	kind, canon := acp.NormalizeTool(st.acpKind, cmp.Or(st.title, st.name), st.rawInput, st.locations)
	st.makoKind = kind
	detail := acp.DetailForCall(kind, canon, cmp.Or(st.title, st.name), st.locations)
	st.detail = detail
	toolDisplay := cmp.Or(st.name, st.title, st.acpKind, "tool")

	needEmitCall := !st.emitted
	if needEmitCall {
		st.emitted = true
	}
	isTerminalStatus := status == "completed" || status == "failed" || status == "cancelled"
	needEmitResult := isTerminalStatus && !st.finished
	if needEmitResult {
		st.finished = true
	}

	var inputJSON string
	if needEmitCall && len(canon) > 0 {
		if raw, err := json.Marshal(canon); err == nil {
			inputJSON = string(raw)
		}
	}
	accumulatedOut := st.content.String()
	trackedTermID := st.termID
	var v2TermOut string
	var v2TermCode *int32
	if trackedTermID != "" {
		if tb := b.v2Terms[trackedTermID]; tb != nil {
			v2TermOut = tb.String()
		}
		v2TermCode = b.v2TermCodes[trackedTermID]
	}
	if needEmitResult {
		// Release buffered output/input payloads once persisted to avoid unbounded memory growth.
		st.content.Reset()
		st.rawInput = nil
		st.locations = nil
		if trackedTermID != "" {
			delete(b.v2Terms, trackedTermID)
			delete(b.v2TermCodes, trackedTermID)
		}
		if len(b.tools) > 128 {
			for tid, entry := range b.tools {
				if entry.finished && tid != id {
					delete(b.tools, tid)
				}
			}
		}
	}

	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	step := b.curStep
	toolIdx := b.toolBlockIdx
	b.toolBlockIdx++
	b.stateMu.Unlock()

	if needEmitCall {
		b.appendRecord(acp.Record{
			Type:   "tool_call",
			ID:     id,
			Tool:   toolDisplay,
			Kind:   kind,
			Detail: detail,
			Text:   inputJSON,
		})
		pieces := []livePiece{{Kind: "tool", Index: toolIdx, Tool: toolDisplay}}
		if detail != "" {
			pieces = append(pieces, livePiece{Kind: "input", Index: toolIdx, Text: detail})
		}
		b.d.live.take(livePost{Session: b.sessionID, Step: step, Pieces: pieces})
		if s := b.session(); s != nil {
			s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[33m[%s]\x1b[0m %s\r\n", toolDisplay, detail)))
		}
	}

	if needEmitResult {
		outText := accumulatedOut
		var exitCode *int32
		if trackedTermID != "" {
			if outText == "" && v2TermOut != "" {
				outText = v2TermOut
			}
			if v2TermCode != nil {
				exitCode = v2TermCode
			} else if tOut, tCode := b.terminalSnapshot(acp1.TerminalID(trackedTermID)); tOut != "" || tCode != nil {
				if outText == "" {
					outText = tOut
				}
				exitCode = tCode
			}
		}
		if outText == "" && len(rawOutput) > 0 {
			outText = formatRawJSON(rawOutput)
		}
		b.appendRecord(acp.Record{
			Type:     "tool_result",
			ID:       id,
			Tool:     toolDisplay,
			Kind:     kind,
			Detail:   detail,
			Text:     outText,
			Error:    status == "failed" || status == "cancelled",
			ExitCode: exitCode,
		})
		b.stateMu.Lock()
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
		b.stateMu.Unlock()
		b.d.live.take(livePost{Session: b.sessionID, Step: step, End: true})
	}
}

func formatRawJSON(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if len(s) > acpMaxToolOutputSize {
			return truncateUTF8(s, acpMaxToolOutputSize) + "…"
		}
		return s
	}
	if len(trimmed) > acpMaxToolOutputSize {
		return truncateUTF8(trimmed, acpMaxToolOutputSize) + "…"
	}
	return trimmed
}

func (b *acpBridge) recordTokenUsage(in, cached, out uint64) {
	if in == 0 && cached == 0 && out == 0 {
		return
	}
	b.appendRecord(acp.Record{
		Type:        "usage",
		Input:       int64(in),
		CachedInput: int64(cached),
		Output:      int64(out),
	})
}

func (b *acpBridge) recordContextUsage(used, size uint64, costUSD float64) {
	if b.replaying.Load() {
		return
	}
	b.appendRecord(acp.Record{
		Type:    "usage",
		Context: int64(used),
		Window:  int64(size),
		CostUSD: costUSD,
	})
	if s := b.session(); s != nil {
		s.Report(&protocol.Usage{
			Context: int64(used),
			Window:  int64(size),
			CostUsd: costUSD,
		})
	}
}

func (b *acpBridge) recordPlan(planID string, entries []acp.PlanEntry) {
	if len(entries) == 0 || b.replaying.Load() {
		return
	}
	b.appendRecord(acp.Record{
		Type:    "plan",
		ID:      cmp.Or(planID, "plan"),
		Entries: entries,
	})
}

func (b *acpBridge) recordSubagent(id, title, desc string, running *bool) {
	if id == "" || b.replaying.Load() {
		return
	}
	b.appendRecord(acp.Record{
		Type:        "subagent",
		ID:          id,
		Kind:        title,
		Description: cmp.Or(desc, title),
		Running:     running,
	})
	if s := b.session(); s != nil && running != nil {
		s.ReportSubagent(b.conversationID, id, *running, b.nextSeq())
	}
}
