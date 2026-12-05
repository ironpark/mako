package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/internal/wire/ompview"
)

// OMP owns the history. Keep only the latest event and its live text between reads.
type ompRPCBTWUIState struct {
	mu      sync.Mutex
	cursor  ompview.BTWCursor
	latest  *ompview.BTWChange
	text    strings.Builder
	changed bool
}

func (b *ompRPCBridge) ompBTWEvent(frame omprpc.RpcServerFrame) {
	s := &b.btwUI
	switch ev := frame.Value.(type) {
	case omprpc.SessionInfoUpdateEvent:
		if ev.SessionID != b.sessionID {
			s.mu.Lock()
			s.changed = true
			s.latest = nil
			s.text.Reset()
			s.mu.Unlock()
		}
	case omprpc.BtwRecordEvent:
		change := ompBTWChange(ev.Record)
		if ev.Inject != nil {
			change.Turn.Injection = *ev.Inject
		}
		s.mu.Lock()
		if s.changed {
			s.mu.Unlock()
			return
		}
		if s.cursor.Epoch == 0 {
			s.cursor.Epoch = time.Now().UnixNano()
		}
		s.latest = &change
		s.text.Reset()
		if change.Turn.Status == ompview.BTWRunning {
			s.text.WriteString(change.Turn.Answer)
		}
		s.cursor.Records++
		s.cursor.Version++
		s.mu.Unlock()
	case omprpc.BtwDeltaEvent:
		s.mu.Lock()
		if s.latest != nil && s.latest.TopicID == ev.RecordID && s.latest.Turn.Status == ompview.BTWRunning {
			s.text.WriteString(ev.Delta)
			s.cursor.Version++
		}
		s.mu.Unlock()
	}
}

func (b *ompRPCBridge) ompBTWAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	s := &b.btwUI
	switch op {
	case "history":
		var req ompview.BTWSession
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if err := b.checkBTWConversation(req); err != nil {
			return nil, err
		}
		if err := b.verifyBTWNativeConversation(ctx); err != nil {
			return nil, err
		}
		// Read the cursor before the RPC: the next poll must see any event that
		// arrived while OMP was reading the history.
		s.mu.Lock()
		cursor := s.cursor
		s.mu.Unlock()
		records, err := b.commands.GetBtwHistory(ctx)
		if err != nil {
			return nil, err
		}
		if err := b.checkBTWConversation(req); err != nil {
			return nil, err
		}
		topics := make([]ompview.BTWTopic, len(records))
		for i, record := range records {
			topics[i] = ompBTWTopic(record)
		}
		return ompview.BTWHistory{Cursor: cursor, Topics: topics}, nil
	case "snapshot":
		var req ompview.BTWSnapshotRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if err := b.checkBTWConversation(req.BTWSession); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		out := ompview.BTWSnapshot{Cursor: s.cursor}
		if req.Cursor == s.cursor || s.latest == nil {
			return out, nil
		}
		change := *s.latest
		if change.Turn.Status == ompview.BTWRunning {
			change.Turn.Answer = s.text.String()
		}
		out.Change = &change
		return out, nil
	case "start":
		var req ompview.BTWStart
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if err := b.checkBTWConversation(req.BTWSession); err != nil {
			return nil, err
		}
		question := strings.TrimSpace(req.Question)
		if question == "" || len(question) > maxSideQuestionBytes {
			return nil, fmt.Errorf("side question must be between 1 and %d bytes", maxSideQuestionBytes)
		}
		release, acquired := b.d.sideQuestions.acquire(b.session.ID())
		if !acquired {
			return nil, errors.New("a side question is already in progress for this session")
		}
		defer release()
		if err := b.verifyBTWNativeConversation(ctx); err != nil {
			return nil, err
		}
		if err := b.d.admitOMPRPCPrompt(b); err != nil {
			return nil, err
		}
		cmd := omprpc.BtwCommand{Question: question}
		if req.TopicID != "" {
			cmd.RecordID = &req.TopicID
		}
		if req.Suggest {
			cmd.Inject = &req.Suggest
		}
		record, err := b.commands.Btw(ctx, cmd)
		if err != nil {
			return nil, err
		}
		return ompBTWChange(record), nil
	case "cancel":
		var req ompview.BTWCancel
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if err := b.checkBTWConversation(req.BTWSession); err != nil {
			return nil, err
		}
		if req.TopicID == "" || req.Turn < 0 {
			return nil, errors.New("a side question topic and turn are required")
		}
		s.mu.Lock()
		latest := s.latest
		matches := latest != nil && latest.TopicID == req.TopicID && latest.Index == req.Turn &&
			latest.Turn.Status == ompview.BTWRunning && latest.Turn.CreatedAt == req.CreatedAt
		s.mu.Unlock()
		if !matches {
			return false, nil
		}
		return b.commands.BtwCancel(ctx, omprpc.BtwCancelCommand{RecordID: &req.TopicID})
	default:
		return nil, fmt.Errorf("unknown side question action %q", op)
	}
}

var errBTWConversationChanged = errors.New("the OMP side question conversation changed")

func (b *ompRPCBridge) checkBTWConversation(req ompview.BTWSession) error {
	b.btwUI.mu.Lock()
	changed := b.btwUI.changed
	b.btwUI.mu.Unlock()
	if req.ConversationID == "" || req.ConversationID != b.sessionID || changed {
		return errBTWConversationChanged
	}
	return nil
}

func (b *ompRPCBridge) verifyBTWNativeConversation(ctx context.Context) error {
	state, err := b.commands.GetState(ctx)
	if err != nil {
		return err
	}
	if state.SessionID != b.sessionID || ompRPCValue(state.SessionFile) != b.sessionFile {
		return errBTWConversationChanged
	}
	return nil
}

func ompBTWChange(record omprpc.BtwHistoryRecord) ompview.BTWChange {
	return ompview.BTWChange{
		TopicID: record.ID,
		Index:   len(record.FollowUps),
		Turn:    ompBTWTurn(ompRPCLatestBtwTurn(record)),
	}
}

func ompBTWTopic(record omprpc.BtwHistoryRecord) ompview.BTWTopic {
	turns := make([]ompview.BTWTurn, 1+len(record.FollowUps))
	turns[0] = ompBTWTurn(omprpc.BtwHistoryTurn{
		Question: record.Question, Answer: record.Answer, Status: record.Status,
		CreatedAt: record.CreatedAt, Error: record.Error,
	})
	for i, turn := range record.FollowUps {
		turns[i+1] = ompBTWTurn(turn)
	}
	return ompview.BTWTopic{ID: record.ID, Turns: turns}
}

func ompBTWTurn(turn omprpc.BtwHistoryTurn) ompview.BTWTurn {
	answer := turn.Answer
	var injection string
	if turn.Status == omprpc.BtwStatusComplete {
		answer, injection = ompBTWSplitInjection(answer)
	}
	return ompview.BTWTurn{
		Question: turn.Question, Answer: answer, Injection: injection,
		Status: ompview.BTWStatus(turn.Status), CreatedAt: turn.CreatedAt, Error: ompRPCValue(turn.Error),
	}
}

func ompBTWSplitInjection(answer string) (text, injection string) {
	// Saved history has no separate injection field. Like OMP's BTW history,
	// use its last closed block and leave an unclosed block as answer text.
	const open, close = "<inject>", "</inject>"
	lastClose := strings.LastIndex(answer, close)
	if lastClose < 0 {
		return answer, ""
	}
	start := strings.LastIndex(answer[:lastClose], open)
	if start < 0 {
		return answer, ""
	}
	body := start + len(open)
	end := body + strings.Index(answer[body:], close)
	injection = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, textutil.StripANSI(answer[body:end])))
	if injection == "" {
		return answer, ""
	}
	return strings.TrimSpace(answer[:start] + answer[end+len(close):]), injection
}
