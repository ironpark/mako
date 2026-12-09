package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	btwHistoryTurns = 48
	btwHistoryBytes = 256 << 10
)

type sideHistoryFile struct {
	path   string
	writer fileWriter
}

func (sq *sideQuestionState) loadHistory(info *protocol.SessionInfo) {
	if sq.history != nil || !isOMPStructuredSession(info) || isOMPRPCSession(info) {
		return
	}
	key := sha256.Sum256([]byte(info.GetNodeId() + "\x00" + info.GetId()))
	path, err := configFile(filepath.Join("gui-btw", hex.EncodeToString(key[:])+".json"))
	if err != nil {
		log.Printf("mako: locate BTW history: %v", err)
		return
	}
	sq.history = &sideHistoryFile{path: path, writer: fileWriter{what: "BTW history"}}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		log.Printf("mako: read BTW history: %v", err)
		return
	}
	defer f.Close()
	var history []sideChatEntry
	// JSON can expand each byte of a question or answer into a six-byte escape.
	if err := json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&history); err != nil {
		log.Printf("mako: decode BTW history: %v", err)
		return
	}
	history = completedBTWHistory(history)
	for _, e := range history {
		sq.nextID = max(sq.nextID, e.ID)
	}
	sq.entries.Set(history)
}

func (sq *sideQuestionState) saveHistory() {
	if sq.history == nil {
		return
	}
	body, err := json.Marshal(completedBTWHistory(ggui.Peek(sq.entries)))
	if err != nil {
		log.Printf("mako: encode BTW history: %v", err)
		return
	}
	sq.history.writer.write(sq.history.path, body)
}

func completedBTWHistory(entries []sideChatEntry) []sideChatEntry {
	var history []sideChatEntry
	remaining := btwHistoryBytes
	for _, entry := range slices.Backward(entries) {
		if entry.Loading || entry.Err != "" || entry.Answer == "" {
			continue
		}
		size := len(entry.Question) + len(entry.Answer)
		if len(history) == btwHistoryTurns || size > remaining {
			break
		}
		remaining -= size
		history = append(history, entry)
	}
	slices.Reverse(history)
	return history
}

type ompBTWPanelState struct {
	session      ompview.BTWSession
	topics       *ggui.StateValue[[]ompview.BTWTopic]
	selected     *ggui.StateValue[string]
	suggest      *ggui.StateValue[bool]
	requesting   *ggui.StateValue[bool]
	actionError  *ggui.StateValue[string]
	historyError *ggui.StateValue[string]

	choseTopic  bool
	refreshing  bool
	needHistory bool
	nextPoll    time.Time
	mutation    uint64
	cursor      ompview.BTWCursor
}

func (sq *sideQuestionState) nativeBTW(conversation string) *ompBTWPanelState {
	if sq.btw == nil || sq.btw.session.ConversationID != conversation {
		sq.btw = &ompBTWPanelState{
			session:      ompview.BTWSession{ConversationID: conversation},
			topics:       ggui.State([]ompview.BTWTopic(nil)),
			selected:     ggui.State(""),
			suggest:      ggui.State(false),
			requesting:   ggui.State(false),
			actionError:  ggui.State(""),
			historyError: ggui.State(""),
			needHistory:  true,
		}
	}
	return sq.btw
}

func (p *ompBTWPanelState) selectTopic(id string) {
	p.choseTopic = true
	p.selected.Set(id)
	p.actionError.Set("")
}

func (p *ompBTWPanelState) updateTurn(change ompview.BTWChange) {
	topics := ggui.Peek(p.topics)
	i := slices.IndexFunc(topics, func(t ompview.BTWTopic) bool { return t.ID == change.TopicID })
	if i < 0 {
		if change.Index != 0 {
			p.needHistory = true
			return
		}
		p.topics.Set(append([]ompview.BTWTopic{{ID: change.TopicID, Turns: []ompview.BTWTurn{change.Turn}}}, topics...))
		return
	}
	prev := topics[i].Turns
	if change.Index > len(prev) {
		p.needHistory = true
		return
	}
	if change.Index < len(prev)-1 {
		return
	}
	// History may have more text or a terminal result before a running event
	// reaches this panel.
	if change.Index == len(prev)-1 {
		old, latest := prev[change.Index], change.Turn
		if latest == old || latest.CreatedAt < old.CreatedAt || latest.CreatedAt == old.CreatedAt &&
			latest.Status == ompview.BTWRunning &&
			(old.Status != ompview.BTWRunning || len(latest.Answer) < len(old.Answer)) {
			return
		}
	}
	next := slices.Clone(topics)
	turns := make([]ompview.BTWTurn, change.Index+1)
	copy(turns, prev)
	turns[change.Index] = change.Turn
	next[i].Turns = turns
	p.topics.Set(next)
}

func activeBTWTurn(topics []ompview.BTWTopic) (ompview.BTWCancel, bool) {
	for _, topic := range topics {
		i := len(topic.Turns) - 1
		if turn := topic.Turns[i]; turn.Status == ompview.BTWRunning {
			return ompview.BTWCancel{TopicID: topic.ID, Turn: i, CreatedAt: turn.CreatedAt}, true
		}
	}
	return ompview.BTWCancel{}, false
}

func (m *model) watchOMPBTW(id string, state *chatState) {
	sq := state.side
	type source struct {
		conversation string
		running      bool
		connected    bool
	}
	from := ggui.Derived(func() source {
		info, _ := sessionIn(m.sessions.list(), id)
		self := m.sessions.conn()
		return source{
			conversation: info.GetConversationId(),
			running:      m.ompRPCControls(id),
			connected:    self.OK,
		}
	})
	ggui.Effect(func() ggui.Cleanup {
		if !sq.open.Get() || state.agent.Get() != "" {
			return nil
		}
		src := from.Get()
		if !src.running || !src.connected || src.conversation == "" {
			return nil
		}
		p := sq.nativeBTW(src.conversation)
		p.needHistory = true
		p.nextPoll = time.Time{}
		mounted := true
		visible := func() bool { return mounted && sq.btw == p && ggui.Peek(sq.open) }
		refresh := func() {
			if visible() {
				m.refreshOMPBTW(id, p, visible)
			}
		}
		ggui.UntrackDo(refresh)
		stop := m.every(250*time.Millisecond, refresh)
		return func() {
			mounted = false
			stop()
		}
	})
}

func (m *model) refreshOMPBTW(id string, p *ompBTWPanelState, visible func() bool) {
	if p.refreshing || ggui.Peek(p.requesting) || time.Now().Before(p.nextPoll) {
		return
	}
	p.refreshing = true
	mutation := p.mutation
	complete := func(err error) bool {
		p.refreshing = false
		if !visible() || mutation != p.mutation {
			return false
		}
		p.nextPoll = time.Now().Add(1500 * time.Millisecond)
		if err != nil {
			p.historyError.Set(nodeErr(err))
			return false
		}
		p.historyError.Set("")
		return true
	}
	fastWhileRunning := func() {
		if _, active := activeBTWTurn(ggui.Peek(p.topics)); active {
			p.nextPoll = time.Time{}
		}
	}
	if p.needHistory {
		ompAction(m, id, "btw.history", p.session, func(history ompview.BTWHistory, err error) {
			if !complete(err) {
				return
			}
			p.needHistory = false
			p.cursor = history.Cursor
			p.topics.Set(history.Topics)
			if !p.choseTopic && len(history.Topics) != 0 {
				p.selectTopic(history.Topics[0].ID)
			} else if selected := ggui.Peek(p.selected); selected != "" &&
				slices.IndexFunc(history.Topics, func(t ompview.BTWTopic) bool { return t.ID == selected }) < 0 {
				p.selectTopic("")
			}
			fastWhileRunning()
		})
		return
	}
	ompAction(m, id, "btw.snapshot", ompview.BTWSnapshotRequest{BTWSession: p.session, Cursor: p.cursor}, func(res ompview.BTWSnapshot, err error) {
		if !complete(err) {
			return
		}
		if res.Change != nil {
			p.updateTurn(*res.Change)
		}
		// Reconcile missed lifecycle records or a restarted bridge against
		// OMP's full history, rather than guessing what changed.
		if p.cursor.Epoch != 0 && res.Cursor.Epoch != p.cursor.Epoch || res.Cursor.Records > p.cursor.Records+1 {
			p.needHistory = true
		}
		if p.needHistory {
			p.nextPoll = time.Time{}
		}
		p.cursor = res.Cursor
		fastWhileRunning()
	})
}

func (m *model) askOMPBTW(id string, info *protocol.SessionInfo, sq *sideQuestionState, question string) {
	p := sq.nativeBTW(info.GetConversationId())
	sq.open.Set(true)
	sq.asking.Set(true)
	restore := func() {
		if draft := ggui.Peek(sq.draft); draft != "" {
			sq.draft.Set(question + "\n\n" + draft)
		} else {
			sq.draft.Set(question)
		}
	}
	if _, active := activeBTWTurn(ggui.Peek(p.topics)); active || ggui.Peek(p.requesting) {
		restore()
		p.actionError.Set(T("A side question is already running."))
		return
	}
	p.mutation++
	p.requesting.Set(true)
	p.actionError.Set("")
	req := ompview.BTWStart{
		BTWSession: p.session,
		Question:   question,
		TopicID:    ggui.Peek(p.selected),
		Suggest:    ggui.Peek(p.suggest),
	}
	ompAction(m, id, "btw.start", req, func(change ompview.BTWChange, err error) {
		if !m.currentBTWSession(id, sq, p) {
			return
		}
		p.requesting.Set(false)
		p.nextPoll = time.Time{}
		if err != nil {
			p.actionError.Set(nodeErr(err))
			restore()
			return
		}
		p.updateTurn(change)
		if ggui.Peek(p.selected) == req.TopicID {
			p.selectTopic(change.TopicID)
		}
	})
}

func (m *model) cancelOMPBTW(id string, sq *sideQuestionState, p *ompBTWPanelState, req ompview.BTWCancel) {
	if ggui.Peek(p.requesting) {
		return
	}
	p.requesting.Set(true)
	p.actionError.Set("")
	req.BTWSession = p.session
	ompAction(m, id, "btw.cancel", req, func(_ bool, err error) {
		if !m.currentBTWSession(id, sq, p) {
			return
		}
		p.requesting.Set(false)
		p.nextPoll = time.Time{}
		if err != nil {
			p.actionError.Set(nodeErr(err))
		}
	})
}

func (m *model) currentBTWSession(id string, sq *sideQuestionState, p *ompBTWPanelState) bool {
	state := m.sessions.chatOf(id)
	info, _ := m.session(id)
	return sq.btw == p && state != nil && state.side == sq && info.GetConversationId() == p.session.ConversationID
}

func btwTopicPicker(sq *sideQuestionState, p *ompBTWPanelState, topics []ompview.BTWTopic) ggui.Widget {
	ids := make([]string, 1, 1+len(topics))
	names := make(map[string]string, len(topics))
	for _, topic := range topics {
		ids = append(ids, topic.ID)
		line, _, _ := strings.Cut(strings.TrimSpace(topic.Turns[0].Question), "\n")
		names[topic.ID] = line
	}
	bind := ggui.Bind(p.selected.Get, func(id string) {
		p.selectTopic(id)
		sq.focus.Focus()
	})
	return ui.Select(bind).Options(ids).Name(T("Side chat topics")).Format(func(id string) string {
		if id == "" {
			return T("New topic")
		}
		return names[id]
	})
}

func btwTopicEntries(topics []ompview.BTWTopic, selected string) []sideChatEntry {
	for _, topic := range topics {
		if topic.ID != selected {
			continue
		}
		entries := make([]sideChatEntry, len(topic.Turns))
		for i, turn := range topic.Turns {
			e := sideChatEntry{
				ID: uint64(i + 1), Question: turn.Question, Answer: turn.Answer,
				Mode: protocol.SideQuestionModeOMP, Loading: turn.Status == ompview.BTWRunning,
				Err: turn.Error, Injection: turn.Injection,
			}
			switch turn.Status {
			case ompview.BTWCancelled:
				e.Note = T("Side question canceled.")
			case ompview.BTWInterrupted:
				e.Note = T("Side question interrupted.")
			case ompview.BTWError:
				if e.Err == "" {
					e.Err = T("Side question failed.")
				}
			}
			entries[i] = e
		}
		return entries
	}
	return nil
}

func btwPanelMessages(p *ompBTWPanelState) ggui.Widget {
	var rows []ggui.Widget
	if err := p.historyError.Get(); err != "" {
		rows = append(rows, widget.Text(err).Size(12).Selectable())
	} else if p.topics.Get() == nil {
		rows = append(rows, muted(widget.Text(T("Loading side chat history…")).Size(12)))
	}
	if err := p.actionError.Get(); err != "" {
		rows = append(rows, widget.Text(err).Size(12).Selectable())
	}
	return widget.Column(rows...).Gap(4).Stretch()
}
