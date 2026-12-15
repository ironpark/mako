package acpbridge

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
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Prompt dispatch & turn cancellation ----------------------------------------

// HeadlessLabel identifies ACP bridges in turn-control error messages.
func (b *Bridge) HeadlessLabel() string { return "ACP" }

// SubmitUserTurn submits a user prompt with prompt attachment resolution.
func (b *Bridge) SubmitUserTurn(ctx context.Context, text string) (bridgehost.DeliveryStatus, error) {
	return b.dispatchPromptStatus(ctx, text, true)
}

// InterruptTurn cancels the active turn, pending approvals, and queued prompts.
func (b *Bridge) InterruptTurn(ctx context.Context) (bridgehost.DeliveryStatus, error) {
	b.cancelTurn(ctx)
	return bridgehost.DeliveryAccepted, nil
}

// DeliverPrompt submits a non-interactive prompt (for example, an inter-agent
// message, handoff prompt, or session notice) without attachment expansion.
func (b *Bridge) DeliverPrompt(ctx context.Context, text string) (bridgehost.DeliveryStatus, error) {
	return b.dispatchPromptStatus(ctx, text, false)
}

// SendPrompt submits a non-interactive prompt and returns only the error.
func (b *Bridge) SendPrompt(ctx context.Context, text string) error {
	return b.dispatchPrompt(ctx, text, false)
}

// SendUserPrompt submits a user prompt with attachment expansion and returns only the error.
func (b *Bridge) SendUserPrompt(ctx context.Context, text string) error {
	return b.dispatchPrompt(ctx, text, true)
}

func classifyACPPromptError(err error) bridgehost.DeliveryStatus {
	if err == nil {
		return bridgehost.DeliveryAccepted
	}
	if _, ok := errors.AsType[*acpgo.RequestError](err); ok {
		return bridgehost.DeliveryUnsentError
	}
	if errors.Is(err, acpgo.ErrTurnInProgress) {
		return bridgehost.DeliveryUnsentError
	}
	msg := err.Error()
	if strings.Contains(msg, "encode params for ") || strings.Contains(msg, "encode jsonrpc message:") {
		return bridgehost.DeliveryUnsentError
	}
	return bridgehost.DeliveryUncertain
}

func (b *Bridge) dispatchPrompt(ctx context.Context, text string, resolveAttachments bool) error {
	_, err := b.dispatchPromptStatus(ctx, text, resolveAttachments)
	return err
}

func (b *Bridge) dispatchPromptStatus(ctx context.Context, text string, resolveAttachments bool) (bridgehost.DeliveryStatus, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return bridgehost.DeliveryAccepted, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return bridgehost.DeliveryUnsentError, ctx.Err()
	}
	if b.ctx.Err() != nil {
		return bridgehost.DeliveryUnsentError, errors.New("acp session is closed")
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
			return bridgehost.DeliveryUnsentError, errors.New("acp session is closed")
		default:
			return bridgehost.DeliveryUnsentError, fmt.Errorf("%w: acp prompt queue is full", bridgehost.ErrDeliveryTransient)
		}
		if q.dispatched == nil {
			return bridgehost.DeliveryAccepted, nil
		}
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		awaitClosed := func() (bridgehost.DeliveryStatus, error) {
			select {
			case res := <-q.dispatched:
				return res.status, res.err
			default:
				if q.state.Load() == acpPromptCancelled {
					res := <-q.dispatched
					return res.status, res.err
				}
				return bridgehost.DeliveryUncertain, errors.New("acp session is closed")
			}
		}
		select {
		case res := <-q.dispatched:
			return res.status, res.err
		case <-b.ctx.Done():
			if q.state.CompareAndSwap(acpPromptQueued, acpPromptCancelled) {
				return bridgehost.DeliveryUnsentError, errors.New("acp session is closed")
			}
			return awaitClosed()
		case <-ctxDone:
			if q.state.CompareAndSwap(acpPromptQueued, acpPromptCancelled) {
				return bridgehost.DeliveryUnsentError, ctx.Err()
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
		return bridgehost.DeliveryUnsentError, ctx.Err()
	}
	if b.ctx.Err() != nil || b.agent == nil || b.agent.V2 == nil {
		return bridgehost.DeliveryUnsentError, errors.New("acp session is closed")
	}

	blocks, images := b.buildV2PromptBlocks(text, resolveAttachments)
	if err := b.beginTurnState(ctx, text, images); err != nil {
		b.handlePromptError(err)
		return bridgehost.DeliveryUnsentError, err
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
	return bridgehost.DeliveryAccepted, nil
}

func (b *Bridge) beginTurnState(ctx context.Context, text string, images []string) error {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	return b.commitTurnStateLocked(ctx, text, images)
}

func (b *Bridge) commitTurnStateLocked(ctx context.Context, text string, images []string) error {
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
		b.hooks().ClearSuggestion(b.sessionID)
		b.hooks().CheckpointTurn(ctx, s, seq, agent.Event{Prompt: text})
	}

	b.appendRecord(acp.Record{
		Type:   "user",
		ID:     bridgehost.NewUUID(),
		Text:   text,
		Images: slices.Clone(images),
	})

	b.mu.Lock()
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	b.textIdx = 0
	b.thoughtIdx = 1
	b.toolBlockIdx = 2
	b.curMsgID = ""
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.mu.Unlock()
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

func (b *Bridge) dispatchV1Turn(turnCtx context.Context, text string, images []string, blocks []acp1.ContentBlock) (*acp1.Turn, bridgehost.DeliveryStatus, error) {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()

	// Prepare clean turn state and capture the pre-turn code checkpoint BEFORE
	// sending the prompt so fast agents cannot stream updates into a buffer
	// about to be reset or edit files before the checkpoint runs.
	b.flushOpenMessage()
	s := b.session()
	seq := b.nextSeq()
	if s != nil {
		b.hooks().CheckpointTurn(b.ctx, s, seq, agent.Event{Prompt: text})
	}
	b.mu.Lock()
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	b.textIdx = 0
	b.thoughtIdx = 1
	b.toolBlockIdx = 2
	b.curMsgID = ""
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.mu.Unlock()

	// Hold transcriptMu across v1Sess.Prompt and writing the user record so
	// (a) pre-write Prompt errors never write a phantom user record, and
	// (b) incoming session/update records cannot land in the transcript before
	// the user record. v1Sess.Prompt only encodes and queues onto the write
	// channel without waiting for notifications or responses.
	b.transcriptMu.Lock()
	turn, err := b.v1Sess.Prompt(turnCtx, blocks...)
	if err != nil {
		b.transcriptMu.Unlock()
		return nil, bridgehost.DeliveryUnsentError, err
	}
	b.replayRecords = nil
	if w := b.logWriter.Load(); w != nil {
		if werr := w.Append(acp.Record{
			Type:   "user",
			ID:     bridgehost.NewUUID(),
			Text:   text,
			Images: slices.Clone(images),
		}); werr != nil {
			b.runtime().Logger().Warn("acp transcript append failed", "session", b.sessionID, "type", "user", "err", werr)
		}
	}
	b.transcriptMu.Unlock()

	if s != nil {
		s.ReportStatus(protocol.AgentWorking, seq)
		s.ClearAuthErrorNow()
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[1;36m>\x1b[0m %s\r\n", text)))
		b.hooks().ClearSuggestion(b.sessionID)
	}

	if b.checkpointReady.Load() {
		p, err := b.checkpointLocked()
		if err != nil {
			return turn, bridgehost.DeliveryUncertain, err
		}
		if err := b.stdio.SendACPCheckpoint(p); err != nil {
			return turn, bridgehost.DeliveryUncertain, err
		}
	}
	return turn, bridgehost.DeliveryAccepted, nil
}

func (b *Bridge) runV1TurnQueue() {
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

func (b *Bridge) executeV1Turn(q acpQueuedPrompt) {
	if q.state != nil && !q.state.CompareAndSwap(acpPromptQueued, acpPromptDispatching) {
		return
	}
	b.mu.Lock()
	startGen := b.cancelGen
	b.mu.Unlock()

	blocks, images := b.buildV1PromptBlocks(q.text, q.resolveAttachments)

	turnCtx, cancel := context.WithCancel(b.ctx)
	b.mu.Lock()
	if b.cancelGen != startGen || b.ctx.Err() != nil {
		b.mu.Unlock()
		cancel()
		q.finish(bridgehost.DeliveryUnsentError, errors.New("acp turn cancelled"))
		return
	}
	b.turnCancel = cancel
	b.mu.Unlock()
	defer func() {
		cancel()
		b.mu.Lock()
		b.turnCancel = nil
		b.mu.Unlock()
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
	b.hooks().EndTurn(b.sessionID, seq)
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
		b.hooks().RefreshActivity(s)
		if resp != nil && resp.StopReason == acp1.StopReasonCancelled {
			s.ReportStatus(protocol.AgentIdle, seq)
		} else if s.ReportTurnEnd(seq) && b.box == nil {
			go b.hooks().TurnDone(s)
		}
	}
}

func (b *Bridge) cancelTurn(ctx context.Context) {
	// Bump cancel generation first so an in-progress executeV1Turn building
	// attachments aborts before starting its prompt, and drain queued v1 prompts.
	b.mu.Lock()
	b.cancelGen++
	tc := b.turnCancel
	b.mu.Unlock()

	for {
		select {
		case q := <-b.v1Queue:
			if q.state == nil || q.state.CompareAndSwap(acpPromptQueued, acpPromptCancelled) {
				q.finish(bridgehost.DeliveryUnsentError, errors.New("acp turn cancelled"))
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
		_ = acpproto.CancelSession(cancelCtx, b.agent, nil, b.acpSessionID.Load())
	} else if tc != nil {
		// Cancelling turnCtx triggers acp1.ClientSession's AfterFunc which sends
		// session/cancel once (avoiding duplicate session/cancel notifications).
		tc()
	} else if b.v1Sess != nil {
		_ = acpproto.CancelSession(cancelCtx, b.agent, b.v1Sess, b.acpSessionID.Load())
	}
	// Release the restored v1 turn gate only AFTER draining v1Queue and sending
	// session/cancel so runV1TurnQueue cannot race ahead with a stale prompt.
	if b.restoredTurn != nil {
		b.restoredTurnDone.Do(func() { close(b.restoredTurn) })
	}
	b.hooks().CancelApprovals(b.sessionID)
	b.hooks().AbortSecretAsks(b.sessionID)
	b.killActiveTerminals()

	b.flushOpenMessage()
	b.hooks().ClearLive(b.sessionID)
	seq := b.nextSeq()
	b.hooks().EndTurn(b.sessionID, seq)
	if s := b.session(); s != nil {
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

func (b *Bridge) handlePromptError(err error) {
	if b.detached.Load() {
		return
	}
	b.flushOpenMessage()
	b.hooks().ClearLive(b.sessionID)
	seq := b.nextSeq()
	b.hooks().EndTurn(b.sessionID, seq)
	s := b.session()
	if s == nil {
		return
	}
	if msg, ok := acpproto.IsAuthRequiredError(err); ok {
		s.ReportAuthError(&protocol.AuthError{
			Kind:     "auth",
			Summary:  fmt.Sprintf("%s requires authentication", b.agentName),
			Guidance: cmp.Or(msg, "Authenticate the ACP agent and retry."),
		}, seq)
	} else {
		s.PostNotice(fmt.Sprintf("%s error", b.agentName), err.Error())
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[31m[error] %s\x1b[0m\r\n", err.Error())))
	}
	s.ReportStatus(protocol.AgentIdle, seq)
}

// Dynamic configuration & slash commands -------------------------------------

func (b *Bridge) Configure(ctx context.Context, mode, model, effort string) error {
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

func (b *Bridge) configureBestEffort(ctx context.Context, mode, model, effort string) error {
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

func (b *Bridge) setMode(ctx context.Context, mode string) error {
	b.mu.RLock()
	modeOpt := b.modeOpt
	hasLegacy := len(b.legacyModes) > 0
	b.mu.RUnlock()

	if modeOpt.configID != "" {
		if err := b.sendSetConfigOption(ctx, modeOpt.configID, mode); err != nil {
			return err
		}
		b.mu.Lock()
		b.userMode = mode
		b.mu.Unlock()
		b.requestCheckpoint()
		return nil
	}
	if b.agent.V1 != nil && hasLegacy {
		if err := acpproto.SetLegacyMode(ctx, b.agent, b.acpSessionID.Load(), mode); err != nil {
			return err
		}
		b.mu.Lock()
		b.currentMode = mode
		b.userMode = mode
		b.mu.Unlock()
		b.syncSessionControls()
		return nil
	}
	return fmt.Errorf("agent %q does not expose session modes", b.agentName)
}

func (b *Bridge) setConfigChoice(ctx context.Context, which, value string) error {
	b.mu.RLock()
	var opt acpConfigChoice
	if which == "model" {
		opt = b.modelOpt
	} else {
		opt = b.effortOpt
	}
	b.mu.RUnlock()
	if opt.configID == "" {
		return fmt.Errorf("agent %q does not expose %s selection", b.agentName, which)
	}
	return b.sendSetConfigOption(ctx, opt.configID, value)
}

func (b *Bridge) sendSetConfigOption(ctx context.Context, configID, value string) error {
	opts, err := acpproto.SetConfigOption(ctx, b.agent, b.acpSessionID.Load(), configID, value)
	if err != nil {
		return err
	}
	b.applyConfigOptions(opts)
	return nil
}

func toProtoChoice(c acpConfigChoice) acpproto.ConfigChoice {
	var items []acpproto.SelectItem
	if len(c.items) > 0 {
		items = make([]acpproto.SelectItem, len(c.items))
		for i, it := range c.items {
			items[i] = acpproto.SelectItem{Value: it.value, Name: it.name}
		}
	}
	return acpproto.ConfigChoice{
		ConfigID: c.configID,
		Current:  c.current,
		Items:    items,
		Values:   c.values,
	}
}

func fromProtoChoice(c acpproto.ConfigChoice) acpConfigChoice {
	var items []acpSelectItem
	if len(c.Items) > 0 {
		items = make([]acpSelectItem, len(c.Items))
		for i, it := range c.Items {
			items[i] = acpSelectItem{value: it.Value, name: it.Name}
		}
	}
	return acpConfigChoice{
		configID: c.ConfigID,
		current:  c.Current,
		items:    items,
		values:   c.Values,
	}
}

func (b *Bridge) applyLegacyModes(ids []string, current string) {
	b.mu.Lock()
	b.legacyModes = ids
	b.currentMode = current
	b.mu.Unlock()
	b.syncSessionControls()
}

func (b *Bridge) applyV1Modes(modes *acp1.SessionModeState) {
	if ids, cur, ok := acpproto.NormalizeV1Modes(modes); ok {
		b.applyLegacyModes(ids, cur)
	}
}

func (b *Bridge) discoveredModels() []agent.ModelInfo {
	b.mu.RLock()
	models := buildACPModelInfos(b.modelOpt, b.effortOpt)
	b.mu.RUnlock()
	return models
}

func (b *Bridge) applyConfigOptions(opts []acpproto.ConfigOption) {
	if len(opts) == 0 {
		return
	}
	b.mu.Lock()
	modeOpt := toProtoChoice(b.modeOpt)
	modelOpt := toProtoChoice(b.modelOpt)
	effortOpt := toProtoChoice(b.effortOpt)
	curMode := b.currentMode
	acpproto.ApplyConfigOptions(opts, &modeOpt, &modelOpt, &effortOpt, &curMode)
	b.modeOpt = fromProtoChoice(modeOpt)
	b.modelOpt = fromProtoChoice(modelOpt)
	b.effortOpt = fromProtoChoice(effortOpt)
	b.currentMode = curMode
	b.mu.Unlock()
	b.recordConfiguredModelCatalog()
	b.syncSessionControls()
}

func (b *Bridge) applyV1ConfigOptions(opts []acp1.SessionConfigOption) {
	b.applyConfigOptions(acpproto.NormalizeV1ConfigOptions(opts))
}

func (b *Bridge) applyV2ConfigOptions(opts []acp2.SessionConfigOption) {
	b.applyConfigOptions(acpproto.NormalizeV2ConfigOptions(opts))
}

func (b *Bridge) recordConfiguredModelCatalog() {
	if b.mgr != nil && b.profile == "" && b.mgr.shouldRecordCatalog(b.agentName) {
		b.mgr.RecordModelCatalog(b.agentName, b.launch, b.discoveredModels())
	}
}

func (b *Bridge) syncSessionControls() {
	defer b.requestCheckpoint()
	s := b.session()
	if s == nil {
		return
	}
	b.mu.Lock()
	modes := b.modeOpt.values
	if len(modes) == 0 {
		modes = b.legacyModes
	}
	models := slices.Clone(b.modelOpt.values)
	efforts := slices.Clone(b.effortOpt.values)
	publishCatalog := b.mgr.shouldPublishCatalog(b.agentName)
	var catalog []agent.ModelInfo
	if publishCatalog {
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
	b.mu.Unlock()

	if len(modes) > 0 {
		s.SetDynamicModes(slices.Clone(modes))
	}
	if len(models) > 0 {
		s.SetDynamicModels(models)
	}
	if publishCatalog {
		s.SetDynamicModelCatalog(bridgehost.ToProtoModels(catalog))
	}
	if len(efforts) > 0 {
		s.SetDynamicEfforts(efforts)
	}
	if store := b.store(); b.run != nil && store != nil {
		store.RunReportProvider(b.run, sessionstore.ProviderUpdate{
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

func (b *Bridge) applyCommands(cmds []acpproto.Command) {
	out := acpproto.ToProtocolCommands(cmds)
	b.mu.Lock()
	b.commands = out
	b.mu.Unlock()
	b.requestCheckpoint()
}

func (b *Bridge) applyV1Commands(cmds []acp1.AvailableCommand) {
	b.applyCommands(acpproto.NormalizeV1Commands(cmds))
}

func (b *Bridge) applyV2Commands(cmds []acp2.AvailableCommand) {
	b.applyCommands(acpproto.NormalizeV2Commands(cmds))
}

func (b *Bridge) AvailableCommands() *protocol.Commands {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := &protocol.Commands{Commands: make([]*protocol.Command, len(b.commands))}
	copy(out.Commands, b.commands)
	return out
}

// Streaming & transcript helpers ---------------------------------------------

func (b *Bridge) skipReplay() bool {
	return b.replaying.Load() && !b.hydrating.Load()
}

func appendCappedUTF8(buf *strings.Builder, delta string, maxBytes int) {
	if maxBytes <= 0 {
		buf.WriteString(delta)
		return
	}
	room := maxBytes - buf.Len()
	if room <= 0 {
		return
	}
	if len(delta) > room {
		delta = truncateUTF8(delta, room)
	}
	buf.WriteString(delta)
}

func (b *Bridge) appendHydratedUserDelta(msgID, delta string) {
	if delta == "" || !b.hydrating.Load() {
		return
	}
	b.flushOpenMessage()
	var flushed *acp.Record
	b.mu.Lock()
	if msgID != "" && b.curUserMsgID != "" && msgID != b.curUserMsgID && b.curUserText.Len() > 0 {
		flushed = &acp.Record{
			Type: "user",
			ID:   b.curUserMsgID,
			Text: b.curUserText.String(),
		}
		b.curUserText.Reset()
		b.curUserMsgID = msgID
	} else if msgID != "" && b.curUserMsgID == "" {
		b.curUserMsgID = msgID
	}
	appendCappedUTF8(&b.curUserText, delta, acpMaxHydratedRecordText)
	b.mu.Unlock()
	if flushed != nil {
		b.appendRecord(*flushed)
	}
}

func (b *Bridge) replaceHydratedUserText(msgID, fullText string) {
	if !b.hydrating.Load() {
		return
	}
	b.flushOpenMessage()
	if len(fullText) > acpMaxHydratedRecordText {
		fullText = truncateUTF8(fullText, acpMaxHydratedRecordText) + "…"
	}
	var flushed *acp.Record
	b.mu.Lock()
	if msgID != "" && b.curUserMsgID != "" && msgID != b.curUserMsgID && b.curUserText.Len() > 0 {
		flushed = &acp.Record{
			Type: "user",
			ID:   b.curUserMsgID,
			Text: b.curUserText.String(),
		}
		b.curUserText.Reset()
	}
	b.curUserMsgID = msgID
	b.curUserText.Reset()
	b.curUserText.WriteString(fullText)
	b.mu.Unlock()
	if flushed != nil {
		b.appendRecord(*flushed)
	}
}

func (b *Bridge) flushOpenUserMessage() {
	b.mu.Lock()
	text := b.curUserText.String()
	msgID := b.curUserMsgID
	b.curUserText.Reset()
	b.curUserMsgID = ""
	b.mu.Unlock()

	if strings.TrimSpace(text) != "" {
		b.appendRecord(acp.Record{
			Type: "user",
			ID:   cmp.Or(msgID, bridgehost.NewUUID()),
			Text: text,
		})
	}
}

func (b *Bridge) finishHydration(ok bool) {
	if ok {
		b.flushOpenUserMessage()
		b.flushOpenMessage()
		b.mu.Lock()
		b.tools = map[string]*acpToolState{}
		b.curStep = ""
		b.mu.Unlock()
		return
	}
	b.mu.Lock()
	b.curUserText.Reset()
	b.curUserMsgID = ""
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.curMsgID = ""
	b.curStep = ""
	b.tools = map[string]*acpToolState{}
	b.mu.Unlock()
	b.discardHydratedRecords()
}

func (b *Bridge) appendAssistantDelta(msgID, delta string) {
	if delta == "" || b.skipReplay() {
		return
	}
	if b.hydrating.Load() {
		b.flushOpenUserMessage()
	}
	var flushed *acp.Record
	b.mu.Lock()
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
	if b.hydrating.Load() {
		appendCappedUTF8(&b.curText, delta, acpMaxHydratedRecordText)
	} else {
		b.curText.WriteString(delta)
	}
	step := b.curStep
	idx := b.textIdx
	b.mu.Unlock()

	if flushed != nil {
		b.appendRecord(*flushed)
	}
	if b.replaying.Load() {
		return
	}
	b.hooks().TakeLive(bridgehost.LivePost{
		Session: b.sessionID,
		Step:    step,
		Pieces:  []bridgehost.LivePiece{{Kind: "text", Index: idx, Text: delta}},
	})
	if s := b.session(); s != nil {
		s.FeedVirtual([]byte(strings.ReplaceAll(delta, "\n", "\r\n")))
	}
}

func (b *Bridge) replaceAssistantText(msgID, fullText string, images []string) {
	if b.skipReplay() {
		return
	}
	if b.hydrating.Load() {
		b.flushOpenUserMessage()
		if len(fullText) > acpMaxHydratedRecordText {
			fullText = truncateUTF8(fullText, acpMaxHydratedRecordText) + "…"
		}
	}
	var flushed *acp.Record
	b.mu.Lock()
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
	b.mu.Unlock()

	if flushed != nil {
		b.appendRecord(*flushed)
	}
	if b.replaying.Load() {
		return
	}
	if fullText != "" {
		b.hooks().TakeLive(bridgehost.LivePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []bridgehost.LivePiece{{Kind: "text", Index: idx, Text: fullText}},
		})
		if s := b.session(); s != nil {
			s.FeedVirtual([]byte(strings.ReplaceAll(fullText, "\n", "\r\n")))
		}
	}
}

func (b *Bridge) appendThoughtDelta(delta string) {
	if delta == "" || b.replaying.Load() {
		return
	}
	b.mu.Lock()
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curThought.WriteString(delta)
	snippet := bridgehost.LastNonEmptyLine(b.curThought.String())
	step := b.curStep
	idx := b.thoughtIdx
	b.mu.Unlock()

	if snippet != "" {
		b.hooks().TakeLive(bridgehost.LivePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []bridgehost.LivePiece{{Kind: "thinking", Index: idx, Text: snippet}},
		})
	}
}

func (b *Bridge) replaceThoughtText(fullText string) {
	if b.replaying.Load() {
		return
	}
	b.mu.Lock()
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curThought.Reset()
	b.curThought.WriteString(fullText)
	snippet := bridgehost.LastNonEmptyLine(fullText)
	step := b.curStep
	idx := b.thoughtIdx
	b.mu.Unlock()

	if snippet != "" {
		b.hooks().TakeLive(bridgehost.LivePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []bridgehost.LivePiece{{Kind: "thinking", Index: idx, Text: snippet}},
		})
	}
}

func (b *Bridge) flushOpenMessage() {
	b.mu.Lock()
	text := b.curText.String()
	msgID := b.curMsgID
	imgs := slices.Clone(b.curImages)
	b.curText.Reset()
	b.curThought.Reset()
	b.curImages = nil
	b.curMsgID = ""
	b.mu.Unlock()

	if strings.TrimSpace(text) != "" || len(imgs) > 0 {
		b.appendRecord(acp.Record{
			Type:   "assistant",
			ID:     cmp.Or(msgID, bridgehost.NewUUID()),
			Text:   text,
			Images: imgs,
		})
	}
}

func (b *Bridge) finishLiveStep() {
	b.mu.Lock()
	step := b.curStep
	b.mu.Unlock()
	if step != "" {
		b.hooks().TakeLive(bridgehost.LivePost{Session: b.sessionID, Step: step, End: true})
	}
}

func (b *Bridge) emitToolUpdate(
	id, name, title, acpKind, status string,
	rawInput, rawOutput []byte,
	locations []string,
	contentText string,
	termID string,
	appendContent bool,
) {
	if id == "" || b.skipReplay() {
		return
	}
	if b.hydrating.Load() {
		b.flushOpenUserMessage()
	}
	// Flush preceding assistant text so transcript ordering preserves text -> tool -> text.
	b.flushOpenMessage()

	b.mu.Lock()
	if b.tools == nil {
		b.tools = map[string]*acpToolState{}
	}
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
	b.mu.Unlock()

	if needEmitCall {
		b.appendRecord(acp.Record{
			Type:   "tool_call",
			ID:     id,
			Tool:   toolDisplay,
			Kind:   kind,
			Detail: detail,
			Text:   inputJSON,
		})
		if !b.replaying.Load() {
			pieces := []bridgehost.LivePiece{{Kind: "tool", Index: toolIdx, Tool: toolDisplay}}
			if detail != "" {
				pieces = append(pieces, bridgehost.LivePiece{Kind: "input", Index: toolIdx, Text: detail})
			}
			b.hooks().TakeLive(bridgehost.LivePost{Session: b.sessionID, Step: step, Pieces: pieces})
			if s := b.session(); s != nil {
				s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[33m[%s]\x1b[0m %s\r\n", toolDisplay, detail)))
			}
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
		b.mu.Lock()
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
		b.mu.Unlock()
		if !b.replaying.Load() {
			b.hooks().TakeLive(bridgehost.LivePost{Session: b.sessionID, Step: step, End: true})
		}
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

func (b *Bridge) recordTokenUsage(in, cached, out uint64) {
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

func (b *Bridge) recordContextUsage(used, size uint64, costUSD float64) {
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

func (b *Bridge) recordPlan(planID string, entries []acp.PlanEntry) {
	if len(entries) == 0 || b.skipReplay() {
		return
	}
	if b.hydrating.Load() {
		b.flushOpenUserMessage()
		b.flushOpenMessage()
	}
	b.appendRecord(acp.Record{
		Type:    "plan",
		ID:      cmp.Or(planID, "plan"),
		Entries: entries,
	})
}

func (b *Bridge) recordSubagent(id, title, desc string, running *bool) {
	if id == "" || b.skipReplay() {
		return
	}
	if b.hydrating.Load() {
		b.flushOpenUserMessage()
		b.flushOpenMessage()
	}
	b.appendRecord(acp.Record{
		Type:        "subagent",
		ID:          id,
		Kind:        title,
		Description: cmp.Or(desc, title),
		Running:     running,
	})
	if !b.replaying.Load() {
		if s := b.session(); s != nil && running != nil {
			s.ReportSubagent(b.conversationID, id, *running, b.nextSeq())
		}
	}
}
