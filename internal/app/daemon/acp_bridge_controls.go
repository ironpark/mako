package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Prompt dispatch & turn cancellation ----------------------------------------

func (b *acpBridge) sendPrompt(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if b.ctx.Err() != nil {
		return errors.New("acp session is closed")
	}

	if b.protoVersion == "v1" {
		// ACP v1 executes one turn at a time; enqueue FIRST before mutating
		// transcript/streaming buffers so queued prompts never corrupt an
		// in-flight turn's output or write phantom records on full queue.
		select {
		case b.v1Queue <- text:
			return nil
		case <-b.ctx.Done():
			return errors.New("acp session is closed")
		default:
			return errors.New("acp prompt queue is full")
		}
	}

	// ACP v2 accepts prompts asynchronously and reports turn completion via
	// state_update (running -> idle).
	b.beginTurnState(ctx, text)
	promptCtx, cancel := context.WithTimeout(b.ctx, acpInitTimeout)
	defer cancel()
	if _, err := b.agent.V2.Prompt(promptCtx, &acp2.PromptRequest{
		SessionID: acp2.SessionID(b.acpSessionID),
		Prompt:    []acp2.ContentBlock{acp2.TextBlock(text)},
	}); err != nil {
		b.handlePromptError(err)
		return err
	}
	return nil
}

func (b *acpBridge) beginTurnState(ctx context.Context, text string) {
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
		Type: "user",
		ID:   conversationUUID(),
		Text: text,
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
	b.stateMu.Unlock()
}

func (b *acpBridge) runV1TurnQueue() {
	for {
		select {
		case <-b.ctx.Done():
			return
		case text := <-b.v1Queue:
			b.executeV1Turn(text)
		}
	}
}

func (b *acpBridge) executeV1Turn(text string) {
	b.beginTurnState(b.ctx, text)

	turnCtx, cancel := context.WithCancel(b.ctx)
	b.turnMu.Lock()
	b.turnCancel = cancel
	b.turnMu.Unlock()
	defer func() {
		cancel()
		b.turnMu.Lock()
		b.turnCancel = nil
		b.turnMu.Unlock()
	}()

	turn, err := b.v1Sess.Prompt(turnCtx, acp1.TextBlock(text))
	if err != nil {
		b.handlePromptError(err)
		return
	}
	resp, err := turn.Wait()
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
	// Drain any queued v1 prompts so cancelling aborts pending work cleanly.
	for {
		select {
		case <-b.v1Queue:
		default:
			goto drained
		}
	}
drained:
	// Send session/cancel first, then release any blocked RequestPermission with
	// ACP's cancelled outcome (per spec).
	cancelCtx, cancel := context.WithTimeout(ctx, acpCancelTimeout)
	defer cancel()
	if b.agent != nil && b.agent.V2 != nil {
		_ = b.agent.V2.CancelSession(cancelCtx, &acp2.CancelSessionNotification{
			SessionID: acp2.SessionID(b.acpSessionID),
		})
	} else if b.v1Sess != nil {
		_ = b.v1Sess.Cancel(cancelCtx)
	}
	b.d.approvals.cancelSession(b.sessionID)
	b.d.secretAsks.abortSession(b.sessionID)

	b.turnMu.Lock()
	tc := b.turnCancel
	b.turnMu.Unlock()
	if tc != nil {
		tc()
	}
	b.flushOpenMessage()
	b.d.live.clear(b.sessionID)
	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	if s := b.session(); s != nil {
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

func (b *acpBridge) handlePromptError(err error) {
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
		return b.sendSetConfigOption(ctx, modeOpt.configID, mode)
	}
	if b.agent.V1 != nil && hasLegacy {
		if _, err := b.agent.V1.SetSessionMode(ctx, &acp1.SetSessionModeRequest{
			SessionID: acp1.SessionID(b.acpSessionID),
			ModeID:    acp1.SessionModeID(mode),
		}); err != nil {
			return err
		}
		b.cfgMu.Lock()
		b.currentMode = mode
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
			SessionID: acp2.SessionID(b.acpSessionID),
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
		SessionID: acp1.SessionID(b.acpSessionID),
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

func extractSelectValues(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var flat []struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(raw, &flat) == nil {
		var vals []string
		for _, item := range flat {
			if item.Value != "" {
				vals = append(vals, item.Value)
			}
		}
		if len(vals) > 0 {
			return vals
		}
	}
	var grouped []struct {
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &grouped) == nil {
		var vals []string
		for _, g := range grouped {
			for _, item := range g.Options {
				if item.Value != "" {
					vals = append(vals, item.Value)
				}
			}
		}
		return vals
	}
	return nil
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
		choice := acpConfigChoice{
			configID: string(sel.ID),
			current:  string(sel.CurrentValue),
			values:   extractSelectValues(sel.Options.RawJSON()),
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
		choice := acpConfigChoice{
			configID: string(sel.ConfigID),
			current:  string(sel.CurrentValue),
			values:   extractSelectValues(sel.Options.RawJSON()),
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
	b.syncSessionControls()
}

func (b *acpBridge) syncSessionControls() {
	s := b.session()
	if s == nil {
		return
	}
	b.cfgMu.RLock()
	modes := b.modeOpt.values
	if len(modes) == 0 {
		modes = b.legacyModes
	}
	models := slices.Clone(b.modelOpt.values)
	efforts := slices.Clone(b.effortOpt.values)
	curMode := cmp.Or(b.modeOpt.current, b.currentMode)
	curModel := b.modelOpt.current
	curEffort := b.effortOpt.current
	b.cfgMu.RUnlock()

	if len(modes) > 0 {
		s.SetDynamicModes(slices.Clone(modes))
	}
	if len(models) > 0 {
		s.SetDynamicModels(models)
	}
	if len(efforts) > 0 {
		s.SetDynamicEfforts(efforts)
	}
	if curModel != "" || curEffort != "" || curMode != "" {
		s.Report(&protocol.Usage{
			Model:          curModel,
			Effort:         curEffort,
			PermissionMode: curMode,
		})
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
	b.stateMu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && b.curText.Len() > 0 {
		prevText := b.curText.String()
		prevID := b.curMsgID
		b.curText.Reset()
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
		b.curMsgID = msgID
		b.stateMu.Unlock()
		b.appendRecord(acp.Record{Type: "assistant", ID: prevID, Text: prevText})
		b.stateMu.Lock()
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

	b.d.live.take(livePost{
		Session: b.sessionID,
		Step:    step,
		Pieces:  []livePiece{{Kind: "text", Index: idx, Text: delta}},
	})
	if s := b.session(); s != nil {
		s.FeedVirtual([]byte(strings.ReplaceAll(delta, "\n", "\r\n")))
	}
}

func (b *acpBridge) replaceAssistantText(msgID, fullText string) {
	if b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && b.curText.Len() > 0 {
		prevText := b.curText.String()
		prevID := b.curMsgID
		b.curText.Reset()
		b.stateMu.Unlock()
		b.appendRecord(acp.Record{Type: "assistant", ID: prevID, Text: prevText})
		b.stateMu.Lock()
	}
	b.curMsgID = msgID
	b.curText.Reset()
	b.curText.WriteString(fullText)
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	step := b.curStep
	idx := b.textIdx
	b.stateMu.Unlock()

	if fullText != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "text", Index: idx, Text: fullText}},
		})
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
	b.curText.Reset()
	b.curThought.Reset()
	b.curMsgID = ""
	b.stateMu.Unlock()

	if strings.TrimSpace(text) != "" {
		b.appendRecord(acp.Record{
			Type: "assistant",
			ID:   cmp.Or(msgID, conversationUUID()),
			Text: text,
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
	isTerminalStatus := status == "completed" || status == "failed"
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
			Error:    status == "failed",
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
