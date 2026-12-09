package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Only readFrames owns the streamed message and its live projection. The native
// transcript is OMP's own JSONL, which ReadChat also reads after the agent exits.
func (b *ompRPCBridge) readFrames() {
	defer close(b.readDone)
	defer b.d.noteOMPRPCTranscript(b)
	var live ompRPCLiveMessage
	var stopReason omprpc.StopReason
	for frame := range b.client.Frames() {
		if b.ctx.Err() != nil {
			continue
		}
		b.ompQueueEvent(frame)
		select {
		case <-b.initialized:
			b.ompSubagentsEvent(frame)
			b.ompModelsEvent(frame)
			b.ompBTWEvent(frame)
			b.ompWorkEvent(frame)
			b.ompMediaEvent(frame)
		default:
		}
		switch ev := frame.Value.(type) {
		case omprpc.AgentStartEvent:
			stopReason = ""
			b.session.ClearAuthErrorNow()
			b.session.SetStatus(protocol.AgentWorking)
		case omprpc.AgentEndEvent:
			b.finishLiveMessage(&live)
			b.d.noteOMPRPCTranscript(b)
			if !ompAgentEndsTurn(ev) {
				continue
			}
			if stopReason == "" && len(ev.Messages) != 0 {
				if msg, ok := ev.Messages[len(ev.Messages)-1].Value.(omprpc.AssistantMessage); ok {
					stopReason = msg.StopReason
				}
			}
			if stopReason == omprpc.StopReasonAborted || stopReason == omprpc.StopReasonError {
				b.session.SetStatus(protocol.AgentIdle)
			} else if b.session.ReportTurnEnd(max(time.Now().UnixNano(), b.session.StatusWatermark()+1)) {
				go b.d.turnDoneHooks(b.session)
			}
		case omprpc.MessageStartEvent:
			if _, ok := ev.Message.Value.(omprpc.AssistantMessage); ok {
				b.finishLiveMessage(&live)
				live.id = ompRPCValue(ev.MessageID)
			}
		case omprpc.MessageUpdateEvent:
			b.updateLiveMessage(&live, ev)
		case omprpc.MessageEndEvent:
			if msg, ok := ev.Message.Value.(omprpc.AssistantMessage); ok {
				b.completeLiveMessage(&live, ompRPCValue(ev.MessageID), msg)
				stopReason = msg.StopReason
			}
			b.d.noteOMPRPCTranscript(b)
		case omprpc.PromptResultEvent:
			if ev.Status == omprpc.PromptStatusError && ev.Error != nil {
				b.session.PostNotice("OMP prompt failed", truncateUTF8(ev.Error.Message, 1200))
			}
		case omprpc.CommandOutputEvent:
			if b.ompLoginNoticesPrivate() {
				continue
			}
			if text := strings.TrimSpace(ev.Text); text != "" {
				b.feedVirtual("\n" + text + "\n")
				b.session.PostNotice("OMP command", truncateUTF8(text, 1200))
			}
		case omprpc.SessionInfoUpdateEvent:
			select {
			case <-b.initialized:
				if ev.SessionID == b.sessionID {
					b.session.SetAutoTitle(ompRPCValue(ev.Title))
				} else {
					b.requestRefresh(false)
				}
			default:
			}
		case omprpc.ConfigUpdateEvent, omprpc.ModelChangedEvent:
			b.requestRefresh(true)
		case omprpc.ThinkingLevelChangedEvent:
			b.requestRefresh(false)
		case omprpc.NoticeEvent:
			if !b.ompLoginNoticesPrivate() {
				b.session.PostNotice("OMP", truncateUTF8(ev.Message, 1200))
			}
		case omprpc.ExtensionUiRequest:
			if !b.ompLoginUI(ev) {
				b.handleExtensionUI(ev)
			}
		case omprpc.BtwRecordEvent:
			b.recordSideQuestion(ev.Record)
		case omprpc.UnknownNotification:
			// A dialog added by a newer OMP must not leave an extension waiting.
			if ev.Type == "extension_ui_request" {
				var request struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(ev.Raw, &request) == nil && request.ID != "" {
					b.rejectDialog(request.ID)
				}
			}
		}
	}
	b.finishLiveMessage(&live)
}

func ompAgentEndsTurn(ev omprpc.AgentEndEvent) bool {
	if ev.Yielded != nil && *ev.Yielded {
		return true
	}
	if ev.IsTerminal != nil {
		return *ev.IsTerminal
	}
	return ev.Yielded == nil
}

type ompRPCLiveMessage struct {
	id       string
	step     string
	text     map[int64]int
	thinking map[int64]string
}

func (b *ompRPCBridge) updateLiveMessage(live *ompRPCLiveMessage, ev omprpc.MessageUpdateEvent) {
	b.matchLiveMessage(live, ompRPCValue(ev.MessageID))
	switch event := ev.AssistantMessageEvent.Value.(type) {
	case omprpc.AssistantTextDeltaEvent:
		b.liveText(live, event.ContentIndex, event.Delta)
	case omprpc.AssistantTextEndEvent:
		b.liveTextRemainder(live, event.ContentIndex, event.Content)
	case omprpc.AssistantThinkingDeltaEvent:
		if live.thinking == nil {
			live.thinking = make(map[int64]string)
		}
		tail := truncateUTF8Tail(live.thinking[event.ContentIndex]+event.Delta, 480)
		live.thinking[event.ContentIndex] = tail
		if snippet := bridgehost.LastNonEmptyLine(tail); snippet != "" {
			b.postLive(live, livePiece{Kind: "thinking", Index: int32(event.ContentIndex), Text: snippet})
		}
	case omprpc.AssistantToolCallEndEvent:
		b.postLive(live, livePiece{Kind: "tool", Index: int32(event.ContentIndex), Tool: event.ToolCall.Name})
	}
}

func (b *ompRPCBridge) completeLiveMessage(live *ompRPCLiveMessage, id string, msg omprpc.AssistantMessage) {
	b.matchLiveMessage(live, id)
	for index, part := range msg.Content {
		if content, ok := part.Value.(omprpc.TextContent); ok {
			b.liveTextRemainder(live, int64(index), content.Text)
		}
	}
	b.finishLiveMessage(live)
}

func (b *ompRPCBridge) matchLiveMessage(live *ompRPCLiveMessage, id string) {
	if id != "" && id != live.id {
		b.finishLiveMessage(live)
		live.id = id
	}
}

func (b *ompRPCBridge) liveTextRemainder(live *ompRPCLiveMessage, index int64, text string) {
	if sent := live.text[index]; sent < len(text) {
		b.liveText(live, index, text[sent:])
	}
}

func (b *ompRPCBridge) liveText(live *ompRPCLiveMessage, index int64, delta string) {
	if delta == "" {
		return
	}
	if live.text == nil {
		live.text = make(map[int64]int)
	}
	live.text[index] += len(delta)
	b.postLive(live, livePiece{Kind: "text", Index: int32(index), Text: delta})
	b.feedVirtual(delta)
}

func (b *ompRPCBridge) feedVirtual(text string) {
	b.session.FeedVirtual([]byte(strings.ReplaceAll(text, "\n", "\r\n")))
}

func (b *ompRPCBridge) postLive(live *ompRPCLiveMessage, piece livePiece) {
	if live.step == "" {
		live.step = "omp-rpc:" + conversationUUID()
	}
	b.d.live.take(livePost{Session: b.session.ID(), Step: live.step, Pieces: []livePiece{piece}})
}

func (b *ompRPCBridge) finishLiveMessage(live *ompRPCLiveMessage) {
	if live.step != "" {
		b.d.live.take(livePost{Session: b.session.ID(), Step: live.step, End: true})
	}
	if len(live.text) != 0 {
		b.feedVirtual("\n")
	}
	*live = ompRPCLiveMessage{}
}

type ompRPCBtwWait struct {
	question string
	id       string
	record   *omprpc.BtwHistoryRecord
	changed  chan struct{}
}

func (b *ompRPCBridge) recordSideQuestion(record omprpc.BtwHistoryRecord) {
	b.btwMu.Lock()
	defer b.btwMu.Unlock()
	wait := b.btwActive
	if wait == nil || (wait.id != "" && wait.id != record.ID) || ompRPCLatestBtwTurn(record).Question != wait.question {
		return
	}
	wait.record = &record
	select {
	case wait.changed <- struct{}{}:
	default:
	}
}

func (b *ompRPCBridge) btw(ctx context.Context, question, recordID string) (string, string, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return "", "", errors.New("OMP side question is empty")
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	wait := &ompRPCBtwWait{question: question, id: recordID, changed: make(chan struct{}, 1)}
	b.btwMu.Lock()
	if b.btwActive != nil {
		b.btwMu.Unlock()
		return "", "", errors.New("an OMP side question is already running")
	}
	b.btwActive = wait
	b.btwMu.Unlock()
	defer func() {
		b.btwMu.Lock()
		b.btwActive = nil
		b.btwMu.Unlock()
	}()

	if err := b.d.admitOMPRPCPrompt(b); err != nil {
		return "", "", err
	}
	cmd := omprpc.BtwCommand{Question: question}
	if recordID != "" {
		cmd.RecordID = &recordID
	}
	// A fresh topic's ID is assigned by OMP. Keep admission alive briefly on
	// caller cancellation so we can cancel the new record without guessing an ID.
	admitCtx, cancelAdmit := context.WithTimeout(b.ctx, 8*time.Second)
	admitted, err := b.commands.Btw(admitCtx, cmd)
	cancelAdmit()
	if err != nil {
		b.btwMu.Lock()
		seen := wait.record
		b.btwMu.Unlock()
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			if seen != nil {
				b.cancelSideQuestion(seen.ID)
			} else if recordID != "" {
				b.cancelSideQuestion(recordID)
			}
		}
		return "", "", err
	}
	if admitted.ID == "" {
		return "", "", errors.New("OMP did not return a side question record ID")
	}
	b.btwMu.Lock()
	wait.id = admitted.ID
	b.btwMu.Unlock()
	if err := ctx.Err(); err != nil {
		b.cancelSideQuestion(admitted.ID)
		return "", admitted.ID, err
	}
	initial := ompRPCLatestBtwTurn(admitted)
	if initial.Status != omprpc.BtwStatusRunning {
		return ompRPCSideAnswer(admitted.ID, initial)
	}
	match := func(record *omprpc.BtwHistoryRecord) (omprpc.BtwHistoryTurn, bool) {
		if record == nil || record.ID != admitted.ID || len(record.FollowUps) != len(admitted.FollowUps) {
			return omprpc.BtwHistoryTurn{}, false
		}
		turn := ompRPCLatestBtwTurn(*record)
		return turn, turn.CreatedAt == initial.CreatedAt && turn.Status != omprpc.BtwStatusRunning
	}

	// The terminal event contains the whole answer. History reconciles a
	// missing event without ever returning a different topic or an earlier turn.
	poll := time.NewTicker(3 * time.Second)
	defer poll.Stop()
	for {
		select {
		case <-wait.changed:
			b.btwMu.Lock()
			record := wait.record
			b.btwMu.Unlock()
			if turn, ok := match(record); ok {
				return ompRPCSideAnswer(admitted.ID, turn)
			}
		case <-poll.C:
			probe, cancel := context.WithTimeout(ctx, time.Second)
			records, err := b.commands.GetBtwHistory(probe)
			cancel()
			if err == nil {
				for _, record := range records {
					if turn, ok := match(&record); ok {
						return ompRPCSideAnswer(admitted.ID, turn)
					}
				}
			}
		case <-ctx.Done():
			b.cancelSideQuestion(admitted.ID)
			return "", admitted.ID, ctx.Err()
		case <-b.ctx.Done():
			return "", admitted.ID, omprpc.ErrClosed
		}
	}
}

func (b *ompRPCBridge) cancelSideQuestion(recordID string) {
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
	defer cancel()
	_, _ = b.commands.BtwCancel(ctx, omprpc.BtwCancelCommand{RecordID: &recordID})
}

func ompRPCLatestBtwTurn(r omprpc.BtwHistoryRecord) omprpc.BtwHistoryTurn {
	if n := len(r.FollowUps); n > 0 {
		return r.FollowUps[n-1]
	}
	return omprpc.BtwHistoryTurn{Question: r.Question, Answer: r.Answer, Status: r.Status, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, Error: r.Error}
}

func ompRPCSideAnswer(id string, turn omprpc.BtwHistoryTurn) (string, string, error) {
	if turn.Status == omprpc.BtwStatusComplete && strings.TrimSpace(turn.Answer) != "" {
		return strings.TrimSpace(turn.Answer), id, nil
	}
	if detail := ompRPCValue(turn.Error); detail != "" {
		return "", id, fmt.Errorf("OMP side question %s: %s", turn.Status, detail)
	}
	if turn.Status == omprpc.BtwStatusComplete {
		return "", id, errors.New("OMP side question returned an empty answer")
	}
	return "", id, fmt.Errorf("OMP side question %s", turn.Status)
}

func (b *ompRPCBridge) handleExtensionUI(event omprpc.ExtensionUiRequest) {
	switch ev := event.Value.(type) {
	case omprpc.ConfirmUiRequest:
		b.runDialog(ev.ID, ev.Timeout, &protocol.Approval{Tool: ev.Title, Detail: ev.Message}, func(reply *protocol.AnswerApproval) omprpc.RpcInboundVariant {
			switch reply.GetDecision() {
			case protocol.DecisionAllow:
				return omprpc.ConfirmUiResponse{ID: ev.ID, Confirmed: true}
			case protocol.DecisionDeny:
				return omprpc.ConfirmUiResponse{ID: ev.ID, Confirmed: false}
			default:
				return nil
			}
		})
	case omprpc.SelectUiRequest:
		if ev.SelectionMarker != nil || len(ev.Options) == 0 {
			b.rejectDialog(ev.ID)
			return
		}
		question := &protocol.Question{Question: ev.Title, Options: make([]*protocol.QuestionOption, 0, len(ev.Options))}
		for i, label := range ev.Options {
			option := &protocol.QuestionOption{Label: label}
			if i < len(ev.OptionDetails) {
				option.Description = ompRPCValue(ev.OptionDetails[i].Description)
			}
			question.Options = append(question.Options, option)
		}
		b.runDialog(ev.ID, ev.Timeout, &protocol.Approval{Tool: "OMP selection", Kind: protocol.ToolQuestion, Questions: []*protocol.Question{question}}, func(reply *protocol.AnswerApproval) omprpc.RpcInboundVariant {
			if reply.GetDecision() != protocol.DecisionAllow || len(reply.GetAnswers()) != 1 {
				return nil
			}
			picked := reply.GetAnswers()[0].GetPicked()
			if len(picked) != 1 || picked[0] < 0 || int(picked[0]) >= len(ev.Options) {
				return nil
			}
			return omprpc.ValueUiResponse{ID: ev.ID, Value: ev.Options[picked[0]]}
		})
	case omprpc.AskUiRequest:
		if len(ev.Questions) == 0 {
			b.rejectDialog(ev.ID)
			return
		}
		questions := make([]*protocol.Question, 0, len(ev.Questions))
		for _, q := range ev.Questions {
			question := &protocol.Question{Question: q.Question, Header: ompRPCValue(q.Header), MultiSelect: q.Multi}
			for _, option := range q.Options {
				question.Options = append(question.Options, &protocol.QuestionOption{Label: option.Label, Description: ompRPCValue(option.Description)})
			}
			questions = append(questions, question)
		}
		b.runDialog(ev.ID, ev.Timeout, &protocol.Approval{Tool: "OMP question", Kind: protocol.ToolQuestion, Questions: questions}, func(reply *protocol.AnswerApproval) omprpc.RpcInboundVariant {
			if reply.GetDecision() != protocol.DecisionAllow || !agent.Answered(questions, reply.GetAnswers()) {
				return nil
			}
			answers := make([]omprpc.AskAnswer, 0, len(questions))
			for i, answer := range reply.GetAnswers() {
				q := ev.Questions[i]
				out := omprpc.AskAnswer{ID: q.ID, SelectedOptions: make([]string, 0, len(answer.GetPicked()))}
				if picks := answer.GetPicked(); !q.Multi && len(picks) > 1 {
					return nil
				}
				for _, picked := range answer.GetPicked() {
					if picked < 0 || int(picked) >= len(q.Options) {
						return nil
					}
					out.SelectedOptions = append(out.SelectedOptions, q.Options[picked].Label)
				}
				if text := strings.TrimSpace(answer.GetText()); text != "" {
					if !q.Multi && len(out.SelectedOptions) != 0 {
						return nil
					}
					out.CustomInput = &text
				}
				answers = append(answers, out)
			}
			return omprpc.AnswersUiResponse{ID: ev.ID, Answers: answers}
		})
	case omprpc.InputUiRequest:
		if ompRPCValue(ev.Secret) {
			b.rejectDialog(ev.ID)
			return
		}
		b.handleOMPTextDialog(ev.ID, ev.Timeout, &protocol.OMPFormField{
			Kind: protocol.OMPFormField_KIND_TEXT, Label: ev.Title, Placeholder: ompRPCValue(ev.Placeholder),
		})
	case omprpc.EditorUiRequest:
		b.handleOMPTextDialog(ev.ID, nil, &protocol.OMPFormField{
			Kind: protocol.OMPFormField_KIND_TEXTAREA, Label: ev.Title, Initial: ompRPCValue(ev.Prefill), Rows: 5,
		})
	case omprpc.FormUiRequest:
		b.handleOMPForm(ev)
	case omprpc.CancelUiRequest:
		b.uiMu.Lock()
		cancel := b.uiRequests[ev.TargetID]
		b.uiMu.Unlock()
		if cancel != nil {
			cancel()
		}
	case omprpc.NotifyUiRequest:
		b.session.PostNotice("OMP", truncateUTF8(ev.Message, 1200))
	case omprpc.SetTitleUiRequest:
		b.session.SetAutoTitle(ev.Title)
	case omprpc.OpenUrlUiRequest:
		b.session.PostNotice("OMP requested a browser", "Open OMP in a terminal to finish the request.")
	}
}

func (b *ompRPCBridge) cancelDialogs() {
	b.uiMu.Lock()
	defer b.uiMu.Unlock()
	for _, cancel := range b.uiRequests {
		cancel()
	}
}

func (b *ompRPCBridge) runDialog(id string, timeout *int64, approval *protocol.Approval, respond func(*protocol.AnswerApproval) omprpc.RpcInboundVariant) {
	select {
	case <-b.initialized:
	default:
		// The front-end cannot answer a card before launch publishes the session.
		b.rejectDialog(id)
		return
	}
	d := 5 * time.Minute
	if ms := ompRPCValue(timeout); ms > 0 && ms < d.Milliseconds() {
		d = time.Duration(ms) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(b.ctx, d)
	b.uiMu.Lock()
	if _, exists := b.uiRequests[id]; exists {
		b.uiMu.Unlock()
		cancel()
		b.d.log.Warn("ignoring duplicate OMP extension UI dialog", "session", b.session.ID(), "id", id)
		return
	}
	b.uiRequests[id] = cancel
	b.uiMu.Unlock()
	b.uiWG.Go(func() {
		defer cancel()
		defer func() {
			b.uiMu.Lock()
			delete(b.uiRequests, id)
			b.uiMu.Unlock()
		}()
		reply := b.waitDialog(ctx, approval)
		var result omprpc.RpcInboundVariant
		if ctx.Err() == nil {
			result = respond(reply)
		}
		if result == nil {
			result = omprpc.CancelUiResponse{ID: id}
		}
		b.sendDialog(result)
	})
}

func (b *ompRPCBridge) rejectDialog(id string) {
	b.uiWG.Go(func() {
		b.sendDialog(omprpc.CancelUiResponse{ID: id})
	})
}

func (b *ompRPCBridge) sendDialog(response omprpc.RpcInboundVariant) {
	if b.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
	defer cancel()
	defer b.boundWrite(ctx)()
	_ = b.client.Send(response)
}

func (b *ompRPCBridge) waitDialog(ctx context.Context, approval *protocol.Approval) *protocol.AnswerApproval {
	s := b.session
	a := &b.d.approvals
	approval.Id, approval.Since = approvalID(), timestamppb.Now()
	p := &pendingApproval{session: s, reply: make(chan *protocol.AnswerApproval, 1), hasQuestions: len(approval.Questions) > 0}
	a.mu.Lock()
	if a.pending == nil {
		a.pending = make(map[string]*pendingApproval)
	}
	a.pending[approval.Id] = p
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, approval.Id)
		a.mu.Unlock()
	}()
	for ctx.Err() == nil {
		changed := s.Changed()
		previous := protocol.AgentStatus(s.Info().GetStatus())
		seq, withdrawn, ok, busy := s.HoldFreeApproval(approval)
		if busy {
			select {
			case <-ctx.Done():
				return nil
			case <-p.reply:
				return nil
			case <-s.Done():
				return nil
			case <-changed:
				continue
			}
		}
		if !ok {
			return nil
		}
		defer s.FinishApproval(seq, approval.Id, previous)
		select {
		case reply := <-p.reply:
			return reply
		case <-ctx.Done():
		case <-s.Done():
		case <-withdrawn:
		}
		return nil
	}
	return nil
}
