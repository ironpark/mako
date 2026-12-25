package gui

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/uikit"
	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Side chats (/side and /btw): a lightweight per-session side panel chat for
// quick off-topic questions ("which file owns the retry logic?") without
// interrupting an active turn, touching the main composer's draft, or adding
// exchanges to the main session history. Any useful answer can be sent straight
// back into the main composer with one click.

const (
	defaultSidePanelWidth    = 340
	minSidePanelWidth        = 260
	maxSidePanelWidth        = 520
	minClampedSidePanelWidth = 200
	maxSidePanelShare        = 0.45
)

// clampSidePanelWidth computes the rendered width for sideChatPanel given the
// user's desired width and the available parent pane width. In narrow panes or
// split panes it automatically clamps so the main chat pane retains reasonable
// room and never overflows.
func clampSidePanelWidth(desired, parentMaxW float64) float64 {
	w := desired
	if w < minSidePanelWidth {
		w = defaultSidePanelWidth
	}
	w = min(w, maxSidePanelWidth)
	if math.IsInf(parentMaxW, 1) {
		return w
	}
	if parentMaxW <= 0 {
		return 0
	}
	capW := max(minClampedSidePanelWidth, parentMaxW*maxSidePanelShare)
	capW = min(capW, parentMaxW)
	return min(w, capW)
}

// sidePanelFrame clamps a chat side panel's width to the available parent width
// and optionally slides it open/closed from the right edge using a 0..1 tween
// without rebuilding or reflowing the inner widget tree.
type sidePanelFrame struct {
	desired    float64
	width      ggui.Readable[float64]
	minW       float64
	open       ggui.Readable[bool]
	shown      *ggui.TweenValue[float64]
	lastShownW *float64
	full, w    float64
	child      ggui.Widget
}

func (f *sidePanelFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	desired := f.desired
	if f.width != nil {
		desired = signal.Get(f.width)
	}
	if f.minW > 0 {
		desired = max(desired, f.minW)
	}
	f.full = clampSidePanelWidth(desired, c.MaxW)
	share := 1.0
	if f.shown != nil {
		share = signal.Get(f.shown)
		if env.ReducedMotion() && f.open != nil {
			share = 0
			if signal.Get(f.open) {
				share = 1
			}
		}
	}
	f.w = f.full * share
	if f.lastShownW != nil {
		*f.lastShownW = f.w
	}
	if f.w < 0.5 {
		return c.Constrain(ggui.Sz(0, c.MaxH))
	}
	ggui.MeasureWidget(f.child, ggui.Constraints{
		MinW: f.full,
		MaxW: f.full,
		MinH: c.MinH,
		MaxH: c.MaxH,
	}, env)
	return c.Constrain(ggui.Sz(f.w, c.MaxH))
}

func (f *sidePanelFrame) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if f.w < 0.5 {
		return
	}
	dst.Clip(ggui.Rect{Origin: r.Origin, Size: ggui.Sz(f.w, r.Size.H)}).
		Paint(f.child, ggui.Rect{Origin: r.Origin, Size: ggui.Sz(f.full, r.Size.H)})
}

type sideChatEntry struct {
	ID        uint64
	Question  string
	Answer    string
	Mode      string
	Err       string
	Note      string `json:"-"`
	Injection string `json:"-"`
	Loading   bool
}

type sideQuestionState struct {
	open       *ggui.StateValue[bool]
	asking     *ggui.StateValue[bool] // kept in sync with open for input focus & callers
	draft      *ggui.StateValue[string]
	loading    *ggui.StateValue[bool]
	question   *ggui.StateValue[string] // latest question
	answer     *ggui.StateValue[string] // latest answer
	mode       *ggui.StateValue[string] // latest mode
	err        *ggui.StateValue[string] // latest error
	entries    *ggui.StateValue[[]sideChatEntry]
	panelWidth *ggui.StateValue[float64]

	lastShownW float64

	focus   ggui.FocusRef
	cancel  context.CancelFunc
	gen     uint64
	nextID  uint64
	history *sideHistoryFile
	btw     *ompBTWPanelState
}

func newSideQuestionState() *sideQuestionState {
	return &sideQuestionState{
		open:       ggui.State(false),
		asking:     ggui.State(false),
		draft:      ggui.State(""),
		loading:    ggui.State(false),
		question:   ggui.State(""),
		answer:     ggui.State(""),
		mode:       ggui.State(""),
		err:        ggui.State(""),
		entries:    ggui.State([]sideChatEntry(nil)).WithEqual(slices.Equal),
		panelWidth: ggui.State(float64(defaultSidePanelWidth)),
	}
}

// canAskSideQuestion reports whether info can answer a side chat question
// either natively (CapSideQuestion) or through a read-only transcript fallback
// (CapChat), returning a human-readable reason when unavailable. On
// RevisionProviderParity (>= 77) nodes, read-only fallback requires at least
// one agent advertising CapNoToolsOneShot on the owning node.
func canAskSideQuestion(conn connState, nodes []*protocol.Node, info *protocol.SessionInfo, local []string) (ok bool, reason string) {
	if info == nil {
		return false, ""
	}
	if isOMPRPCSession(info) {
		if info.GetState() != protocol.StateRunning {
			return false, T("No active session")
		}
		if !nodeSupportsRevision(conn, nodes, info.GetNodeId(), protocol.RevisionOMPRPCControls) {
			return false, T("Update this node's daemon to use side chats.")
		}
		return true, ""
	}
	native := hasCap(info, protocol.CapSideQuestion)
	if !native && !sessionChatCapable(nodes, info) {
		return false, T("This agent does not support side chats.")
	}
	if info.GetNodeId() != "" && len(nodes) > 0 {
		hasRev := false
		if self := conn.Self; self != nil && self.GetId() == info.GetNodeId() {
			hasRev = self.GetRevision() >= protocol.RevisionSideQuestion
		} else {
			for _, n := range nodes {
				if n.GetId() == info.GetNodeId() {
					hasRev = n.GetRevision() >= protocol.RevisionSideQuestion
					break
				}
			}
		}
		if !hasRev {
			return false, T("Update this node's daemon to use side chats.")
		}
	}
	if !native && nodeSupportsRevision(conn, nodes, info.GetNodeId(), protocol.RevisionProviderParity) {
		if len(nodeOneShotTargets(conn, nodes, info.GetNodeId(), local, true)) == 0 {
			return false, T("This agent does not support side chats.")
		}
	}
	return true, ""
}

// sideQuestionCapable reports whether session id can answer a side chat
// question either natively (CapSideQuestion) or through a read-only transcript
// fallback (CapChat), returning a human-readable reason when unavailable.
func (m *model) sideQuestionCapable(id string) (ok bool, reason string) {
	s, found := m.session(id)
	if !found {
		return false, ""
	}
	return canAskSideQuestion(m.sessions.peekConn(), m.sessions.peekNodes(), s, m.sessions.peekAgents())
}

// parseSideQuestionCommand checks whether draft starts with `/side` or `/btw`
// for any agent. matched is true for both bare `/side` / `/btw` (empty
// question, which opens and focuses the side chat panel) and `/side <question>`.
func parseSideQuestionCommand(draft string) (question string, matched bool) {
	cmd := strings.TrimSpace(draft)
	if !strings.HasPrefix(cmd, "/") {
		return "", false
	}
	if i := strings.IndexFunc(cmd, unicode.IsSpace); i >= 0 {
		cmd, question = cmd[:i], strings.TrimSpace(cmd[i:])
	}
	switch strings.ToLower(cmd) {
	case "/side", "/btw":
		return question, true
	default:
		return "", false
	}
}

// openSideQuestion opens and focuses the side chat panel for session id
// without modifying the session's main composer draft.
func (m *model) openSideQuestion(id string) {
	if id == "" || !isSessionTab(id) {
		return
	}
	ok, reason := m.sideQuestionCapable(id)
	if !ok {
		if reason != "" && m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Side chat unavailable"), reason))
		}
		return
	}
	state := m.chatState(id)
	sq := state.side
	info, _ := m.session(id)
	sq.loadHistory(info)
	signal.Set(state.thread.peer, "") // one panel at the side at a time
	signal.Set(sq.open, true)
	signal.Set(sq.asking, true)
	signal.Set(sq.err, "")
	sq.focus.Focus()
}

func (sq *sideQuestionState) close() {
	if sq == nil {
		return
	}
	sq.gen++
	if sq.cancel != nil {
		sq.cancel()
		sq.cancel = nil
	}
}

// handleSideQuestionEscape closes the side chat panel for session id when open.
func (m *model) handleSideQuestionEscape(id string) bool {
	if id == "" {
		return false
	}
	state := m.sessions.chatOf(id)
	if state == nil || state.side == nil || !signal.Peek(state.side.open) {
		return false
	}
	m.dismissSideQuestion(id)
	return true
}

// Hiding native BTW stops watching the panel, not the question. Legacy side
// chats still cancel their blocking request on dismiss.
func (m *model) dismissSideQuestion(id string) {
	state := m.sessions.chatOf(id)
	if state == nil || state.side == nil {
		return
	}
	sq := state.side
	signal.Set(sq.open, false)
	signal.Set(sq.asking, false)
	if info, _ := m.session(id); isOMPRPCSession(info) {
		return
	}
	wasLoading := signal.Peek(sq.loading)
	sq.close()
	signal.Set(sq.loading, false)
	if wasLoading {
		signal.Update(sq.entries, func(prev []sideChatEntry) []sideChatEntry {
			next := slices.Clone(prev)
			for i, n := range slices.Backward(next) {
				if n.Loading {
					next = slices.Delete(next, i, i+1)
				}
			}
			return next
		})
	}
}

// Start a fresh native topic without deleting history; clear the legacy
// thread and cancel its blocking request.
func (m *model) clearSideChat(id string) {
	state := m.sessions.chatOf(id)
	if state == nil || state.side == nil {
		return
	}
	sq := state.side
	if info, _ := m.session(id); isOMPRPCSession(info) {
		sq.nativeBTW(info.GetConversationId()).selectTopic("")
		sq.focus.Focus()
		return
	}
	sq.close()
	signal.Set(sq.loading, false)
	signal.Set(sq.draft, "")
	signal.Set(sq.question, "")
	signal.Set(sq.answer, "")
	signal.Set(sq.mode, "")
	signal.Set(sq.err, "")
	signal.Set(sq.entries, nil)
	sq.saveHistory()
	sq.focus.Focus()
}

// submitSideQuestion submits the side chat input's draft for session id.
func (m *model) submitSideQuestion(id string) {
	state := m.chatState(id)
	sq := state.side
	q := strings.TrimSpace(signal.Peek(sq.draft))
	if q == "" || signal.Peek(sq.loading) {
		return
	}
	if capable, _ := m.sideQuestionCapable(id); !capable {
		return
	}
	if info, _ := m.session(id); isOMPRPCSession(info) {
		p := sq.nativeBTW(info.GetConversationId())
		if _, active := activeBTWTurn(signal.Peek(p.topics)); active || signal.Peek(p.requesting) {
			return
		}
	}
	signal.Set(sq.draft, "")
	m.askSideQuestion(id, q)
}

// sideHistoryOf extracts prior completed side-chat exchanges (oldest first)
// to pass as multi-turn context on AskSideQuestion.
func sideHistoryOf(entries []sideChatEntry) []*protocol.SideChatTurn {
	var out []*protocol.SideChatTurn
	bytesLeft := 256 << 10
	for _, e := range slices.Backward(entries) {
		if e.Loading || e.Err != "" || strings.TrimSpace(e.Answer) == "" {
			continue
		}
		bytes := len(e.Question) + len(e.Answer)
		if len(out) >= 20 {
			break
		}
		if bytes > bytesLeft {
			continue
		}
		bytesLeft -= bytes
		out = append(out, &protocol.SideChatTurn{
			Question: e.Question,
			Answer:   e.Answer,
		})
	}
	slices.Reverse(out)
	return out
}

// askSideQuestion sends question (with prior side-chat history) to the
// daemon's AskSideQuestion RPC for session id without touching the session's
// main composer draft, pending queue, or conversation history.
func (m *model) askSideQuestion(id, question string) {
	question = strings.TrimSpace(question)
	if question == "" {
		return
	}
	info, ok := m.session(id)
	if !ok {
		return
	}
	if capable, _ := m.sideQuestionCapable(id); !capable {
		return
	}
	state := m.chatState(id)
	sq := state.side
	if isOMPRPCSession(info) {
		m.askOMPBTW(id, info, sq, question)
		return
	}
	sq.loadHistory(info)
	sq.gen++
	gen := sq.gen
	if sq.cancel != nil {
		sq.cancel()
		sq.cancel = nil
	}

	history := sideHistoryOf(signal.Peek(sq.entries))

	sq.nextID++
	entryID := sq.nextID
	signal.Update(sq.entries, func(prev []sideChatEntry) []sideChatEntry {
		next := make([]sideChatEntry, 0, len(prev)+1)
		for _, e := range prev {
			if !e.Loading {
				next = append(next, e)
			}
		}
		return append(next, sideChatEntry{
			ID:       entryID,
			Question: question,
			Loading:  true,
		})
	})

	signal.Set(sq.open, true)
	signal.Set(sq.asking, true)
	signal.Set(sq.question, question)
	signal.Set(sq.answer, "")
	signal.Set(sq.mode, "")
	signal.Set(sq.err, "")
	signal.Set(sq.loading, true)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	sq.cancel = cancel

	req := &protocol.AskSideQuestion{
		NodeId:    m.remoteID(info.GetNodeId()),
		SessionId: id,
		Question:  question,
		History:   history,
	}
	signal.Async(func() (*protocol.SideQuestionAnswer, error) {
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.AskSideQuestion(ctx, req)
	}, func(res *protocol.SideQuestionAnswer, err error) {
		if !m.sessions.isCurrentChat(id, state) || sq.gen != gen {
			return
		}
		sq.cancel = nil
		signal.Set(sq.loading, false)
		if err != nil {
			errMsg := nodeErr(err)
			signal.Set(sq.err, errMsg)
			signal.Update(sq.entries, func(prev []sideChatEntry) []sideChatEntry {
				next := slices.Clone(prev)
				for i := range next {
					if next[i].ID == entryID {
						next[i].Loading = false
						next[i].Err = errMsg
						break
					}
				}
				return next
			})
			return
		}
		ans := strings.TrimSpace(res.GetAnswer())
		mode := res.GetMode()
		signal.Set(sq.answer, ans)
		signal.Set(sq.mode, mode)
		signal.Update(sq.entries, func(prev []sideChatEntry) []sideChatEntry {
			next := slices.Clone(prev)
			for i := range next {
				if next[i].ID == entryID {
					next[i].Loading = false
					next[i].Answer = ans
					next[i].Mode = mode
					next[i].Err = ""
					break
				}
			}
			return next
		})
		sq.saveHistory()
	})
}

// sendSideAnswerToComposer inserts a side-chat answer into session id's main
// composer draft on purpose and focuses the main composer.
func (m *model) sendSideAnswerToComposer(id, answer string) {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return
	}
	state := m.chatState(id)
	existing := strings.TrimRight(signal.Peek(state.draft), " \t\n")
	if existing == "" {
		signal.Set(state.draft, answer)
	} else {
		signal.Set(state.draft, existing+"\n\n"+answer)
	}
	state.composerFocus.Focus()
}

// sideQuestionButton is the composer bar chip that toggles the /side side chat
// panel without disturbing the main composer's draft.
func sideQuestionButton(m *model, id string, state *chatState, disabled ggui.Readable[bool]) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		info, _ := sessionIn(m.sessions.list(), id)
		command := sideChatCommand(info)
		capable, reason := canAskSideQuestion(m.sessions.conn(), m.sessions.nodes(), info, m.sessions.agents())
		if !capable {
			if reason == "" {
				return widget.EmptyBox()
			}
			if info == nil || (!hasCap(info, protocol.CapSideQuestion) && !hasCap(info, protocol.CapChat)) {
				return widget.EmptyBox()
			}
			return ui.Tooltip(
				widget.Box(widget.Row(
					icon("sparkles").Size(14).Color(skin.ExtraMuted),
					widget.Text(command).Size(12).Color(skin.ExtraMuted).NoWrap(),
				).Gap(4).Align(widget.AlignCenter)).Pad(4, 6),
				reason,
			)
		}
		open := signal.Get(state.side.open)
		count := len(signal.Get(state.side.entries))
		if isOMPRPCSession(info) && state.side.btw != nil {
			count = len(signal.Get(state.side.btw.topics))
		}
		glyphColor := skin.Muted
		if open {
			glyphColor = skin.AccentBright
		}
		label := command
		if count > 0 && !open {
			label += " · " + itoa(count)
		}
		chip := widget.Row(
			icon("sparkles").Size(14).Color(glyphColor),
			widget.Text(label).Size(12).Weight(ggui.WeightMedium).Color(glyphColor).NoWrap(),
		).Gap(4).Align(widget.AlignCenter)
		var btn ggui.Widget = ui.ButtonWith(chip, func(turn ggui.UI) {
			if turn.Peek(state.side.open) {
				m.dismissSideQuestion(id)
				return
			}
			m.openSideQuestion(id)
		}).Ghost().Pad(4, 6).Radius(8).Name(T("Open side chat")).BindDisabled(disabled)
		if open {
			btn = uikit.Washed(btn, skin.AccentBright, 8)
		}
		tip := T("Open side chat panel (/side or /btw) without interrupting the turn")
		if chord := m.shortcutChord("side_question"); chord != "" {
			tip += " (" + chordLabel(chord) + ")"
		}
		return ui.Tooltip(btn, tip)
	})
}

func itoa(n int) string {
	if n <= 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// sideChatPanel renders the lightweight collapsible right-hand side chat panel
// for session id inside Chat. Its conversation never touches or pollutes the
// main session history, and every answer offers Copy and Send to composer.
func sideChatPanel(m *model, id string, state *chatState) ggui.Widget {
	sq := state.side
	m.watchOMPBTW(id, state)
	// Keep drag anchor outside Reactive so resizing panelWidth never resets it.
	var dragFrom, dragStart float64
	edge := widget.Pointer(widget.Box(vline()).Width(panelEdgeWidth)).
		Cursor(ggui.CursorShapeEWResize).
		OnDown(func(ev ggui.PointerEvent) { dragFrom, dragStart = ev.Pos.X, signal.Peek(sq.panelWidth) }).
		OnDrag(func(ev ggui.PointerEvent) {
			signal.Set(sq.panelWidth, min(max(dragStart-(ev.Pos.X-dragFrom), minSidePanelWidth), maxSidePanelWidth))
		})
	return ggui.Component(func(ggui.Build) ggui.Widget {
		// Keep open/close tween in the component's reactive owner so opening/closing
		// side chat slides smoothly from the right edge without rebuilding or reflowing.
		openShare := ggui.Map(sq.open, func(o bool) float64 {
			if o {
				return 1
			}
			return 0
		})
		shown := ggui.TweenOf(openShare, drawerDuration).Easing(ggui.EaseOut)

		return ggui.Reactive(func() ggui.Widget {
			info, _ := sessionIn(m.sessions.list(), id)
			var p *ompBTWPanelState
			var activeQuestion ompview.BTWCancel
			var entries []sideChatEntry
			active := false
			unavailable := false
			loading := signal.Get(sq.loading)
			if isOMPRPCSession(info) {
				p = sq.nativeBTW(info.GetConversationId())
				topics := signal.Get(p.topics)
				activeQuestion, active = activeBTWTurn(topics)
				entries = btwTopicEntries(topics, signal.Get(p.selected))
				loading = active || signal.Get(p.requesting)
				unavailable = !m.ompRPCControls(id)
			} else {
				entries = signal.Get(sq.entries)
			}
			// Compatibility bridge: if tests or callers populate sq.question/sq.answer
			// directly without going through askSideQuestion, synthesize an entry.
			if p == nil && len(entries) == 0 {
				q := strings.TrimSpace(signal.Get(sq.question))
				a := strings.TrimSpace(signal.Get(sq.answer))
				e := strings.TrimSpace(signal.Get(sq.err))
				loading := signal.Get(sq.loading)
				if q != "" || a != "" || e != "" || loading {
					entries = []sideChatEntry{{
						ID:       1,
						Question: q,
						Answer:   a,
						Mode:     signal.Get(sq.mode),
						Err:      e,
						Loading:  loading,
					}}
				}
			}
			headerItems := []ggui.Widget{
				icon("sparkles").Size(14).Color(skin.AccentBright),
				widget.Text(T("Side chat")).Size(13).Weight(ggui.WeightSemibold).Color(skin.Fg).NoWrap(),
				widget.Box(widget.Text(sideChatCommand(info)).Size(11).Font(ggui.DefaultMonoFont()).Color(skin.Muted).NoWrap()).
					Fill(skin.Surface2).Radius(4).Pad(1, 5),
				widget.Spacer(),
			}
			if p != nil {
				headerItems = append(headerItems, ui.Tooltip(
					ui.ButtonWith(icon("plus").Size(13).Color(skin.Muted), func(ggui.UI) { m.clearSideChat(id) }).
						Ghost().Pad(4).Radius(6).Name(T("New topic")),
					T("New topic"),
				))
			} else if len(entries) > 0 {
				headerItems = append(headerItems, ui.Tooltip(
					ui.ButtonWith(icon("trash-2").Size(13).Color(skin.Muted), func(ggui.UI) { m.clearSideChat(id) }).
						Ghost().Pad(4).Radius(6).Name(T("Clear side chat")),
					T("Clear side chat"),
				))
			}
			headerItems = append(headerItems, ui.Tooltip(
				ui.ButtonWith(icon("x").Size(13).Color(skin.Muted), func(ggui.UI) { m.dismissSideQuestion(id) }).
					Ghost().Pad(4).Radius(6).Name(T("Close side chat")),
				T("Close"),
			))
			headerRows := []ggui.Widget{
				widget.Row(headerItems...).Gap(6).Align(widget.AlignCenter),
				widget.Text(T("Off-topic · not added to main history")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis(),
			}
			if p != nil {
				headerRows = append(headerRows, btwTopicPicker(sq, p, signal.Get(p.topics)), btwPanelMessages(p))
			}
			header := widget.Box(widget.Column(headerRows...).Gap(4).Stretch()).Pad(10, 12)

			host := sessionPageHost(m, id, "side-chat.md")

			var feed ggui.Widget
			if len(entries) == 0 {
				feed = widget.Center(widget.Box(widget.Column(
					icon("sparkles").Size(22).Color(skin.ExtraMuted),
					widget.Text(T("Quick off-topic questions")).Size(13.5).Weight(ggui.WeightMedium).Color(skin.Fg),
					widget.Text(T("Ask about files, symbols, or ideas without interrupting or polluting the main session. Bring any useful answer into the main composer with one click.")).Size(12).Color(skin.Muted),
				).Gap(6).Align(widget.AlignCenter)).Pad(20).MaxWidth(280))
			} else {
				rows := make([]ggui.Widget, 0, len(entries))
				for _, entry := range entries {
					rows = append(rows, sideChatEntryView(m, id, host, entry))
				}
				feed = lookUpWords(m, widget.SelectionArea(
					skin.Scroll(widget.Box(widget.Column(rows...).Gap(12).Stretch()).Pad(10, 12)).FollowEnd(),
				))
			}

			field := m.bindKeymapTextField(
				ui.TextField(sq.draft).Lines(2).
					Placeholder(T("Ask a side question…")).
					Name(T("Side chat input")),
				nil,
				func(ev ggui.KeyEvent) bool {
					if ev.Kind != ggui.KeyPress {
						return false
					}
					switch {
					case ev.Key == ggui.KeyEscape:
						return m.handleSideQuestionEscape(id)
					case (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter) && !ev.Mods.Shift && !ev.Mods.Alt:
						m.submitSideQuestion(id)
						return true
					}
					return false
				},
			)
			sendDisabled := ggui.Derived(func(read ggui.Read) bool {
				return loading || unavailable || strings.TrimSpace(read.Get(sq.draft)) == ""
			})
			sendBtn := roundButton("arrow-up", T("Ask"), func() { m.submitSideQuestion(id) }, sendDisabled)
			switch {
			case p != nil && active:
				sendBtn = ui.Tooltip(
					ui.ButtonWith(icon("square").Size(14).Color(skin.Muted), func(ggui.UI) {
						m.cancelOMPBTW(id, sq, p, activeQuestion)
					}).Ghost().Pad(6).Radius(8).Name(T("Cancel")).Disabled(unavailable || signal.Get(p.requesting)),
					T("Cancel"),
				)
			case p != nil && loading:
				sendBtn = ui.Spinner().Size(16)
			case loading:
				sendBtn = ui.Tooltip(
					ui.ButtonWith(icon("square").Size(14).Color(skin.Muted), func(turn ggui.UI) {
						sq.close()
						turn.Set(sq.loading, false)
						turn.Update(sq.entries, func(prev []sideChatEntry) []sideChatEntry {
							next := slices.Clone(prev)
							for i, n := range slices.Backward(next) {
								if n.Loading {
									next = slices.Delete(next, i, i+1)
								}
							}
							return next
						})
					}).Ghost().Pad(6).Radius(8).Name(T("Cancel")),
					T("Cancel"),
				)
			}
			composerBox := widget.Box(
				widget.Row(
					widget.Expanded(sq.focus.Attach(chatText(m, composerField(m, field)))),
					sendBtn,
				).Gap(8).Align(widget.AlignEnd),
			).Fill(skin.Surface1).Border(1, skin.Border).Radius(12).Pad(8, 10)
			footerRows := []ggui.Widget{composerBox}
			if p != nil {
				footerRows = append(footerRows, ui.Checkbox(p.suggest, T("Suggest a steering prompt")))
				if active && activeQuestion.TopicID != signal.Get(p.selected) {
					footerRows = append(footerRows, muted(widget.Text(T("A side question is running in another topic.")).Size(11.5)))
				}
			}
			footer := widget.Box(widget.Column(footerRows...).Gap(6).Stretch()).Pad(8, 10, 10, 10)

			panelBody := widget.Box(widget.Column(
				header,
				hline(),
				widget.Expanded(chatText(m, feed)),
				hline(),
				footer,
			).Stretch()).Fill(skin.Surface0)

			return surface.Widget(&sidePanelFrame{
				width:      sq.panelWidth,
				open:       sq.open,
				shown:      shown,
				lastShownW: &sq.lastShownW,
				child:      widget.Row(edge, widget.Expanded(panelBody)).Stretch(),
			})
		})
	})
}

func sideChatEntryView(m *model, id string, host pageHost, entry sideChatEntry) ggui.Widget {
	var parts []ggui.Widget
	if entry.Question != "" {
		qBubble := widget.Box(widget.Text(entry.Question).Size(12.5).Color(skin.Fg).Selectable()).
			Fill(skin.Surface2).Radius(10).Pad(7, 10)
		parts = append(parts, widget.Row(widget.Spacer(), qBubble).Stretch())
	}

	if entry.Loading {
		parts = append(parts, widget.Row(
			ui.Spinner().Size(13),
			muted(widget.Text(T("Asking side question…")).Size(12).NoWrap()),
		).Gap(8).Align(widget.AlignCenter))
	}

	if entry.Err != "" {
		q := entry.Question
		parts = append(parts, widget.Box(widget.Column(
			widget.Text(entry.Err).Size(12).Color(skin.DotDown).Selectable(),
			widget.Row(
				ui.Button(T("Try again"), func(ggui.UI) {
					if q != "" {
						m.askSideQuestion(id, q)
					} else {
						m.openSideQuestion(id)
					}
				}).Outline().Pad(3, 8).Radius(6),
			),
		).Gap(6).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(8, 10))
	}
	if entry.Note != "" {
		parts = append(parts, muted(widget.Text(entry.Note).Size(12)))
	}

	if entry.Answer != "" {
		ans := entry.Answer
		var ansRows []ggui.Widget
		if label := sideModeLabel(entry.Mode); label != "" {
			ansRows = append(ansRows, widget.Row(
				widget.Box(widget.Text(label).Size(10.5).Color(skin.Muted).NoWrap()).
					Fill(skin.Surface2).Radius(4).Pad(1, 5),
				widget.Spacer(),
			))
		}
		ansRows = append(ansRows, mdview.Column(host, ans))

		copied := ggui.State(false)
		copyBtn := ggui.View(copied, func(done bool) ggui.Widget {
			lbl := T("Copy")
			glyph := "copy"
			if done {
				lbl = T("Copied")
				glyph = "check"
			}
			return ui.ButtonWith(
				widget.Row(icon(glyph).Size(12).Color(skin.Muted), widget.Text(lbl).Size(11.5).Color(skin.Muted).NoWrap()).Gap(4).Align(widget.AlignCenter),
				func(turn ggui.UI) {
					ggui.CurrentClipboard().Write(ans)
					turn.Set(copied, true)
					time.AfterFunc(1500*time.Millisecond, func() { m.post(func() { signal.Set(copied, false) }) })
				},
			).Ghost().Pad(3, 7).Radius(6).Name(T("Copy"))
		})
		toComposerBtn := ui.ButtonWith(
			widget.Row(icon("send-horizontal").Size(12).Color(skin.Fg), widget.Text(T("Send to composer")).Size(11.5).NoWrap()).Gap(4).Align(widget.AlignCenter),
			func(ggui.UI) { m.sendSideAnswerToComposer(id, ans) },
		).Outline().Pad(3, 8).Radius(6).Name(T("Send to composer"))
		ansRows = append(ansRows, widget.Wrap(copyBtn, toComposerBtn).Gap(6).RunGap(4).Align(widget.AlignCenter))

		parts = append(parts, widget.Box(widget.Column(ansRows...).Gap(8).Stretch()).
			Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(9, 11))
	}
	if entry.Injection != "" {
		parts = append(parts, widget.Box(widget.Column(
			widget.Text(T("Suggested steering prompt")).Size(11.5).Weight(ggui.WeightMedium).Color(skin.Fg),
			widget.Text(entry.Injection).Size(12).Color(skin.Muted).Selectable(),
			widget.Row(ui.Button(T("Insert steering prompt"), func(ggui.UI) {
				m.sendSideAnswerToComposer(id, entry.Injection)
			}).Outline().Pad(3, 8).Radius(6)),
		).Gap(6).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(8, 10))
	}

	return widget.Column(parts...).Gap(6).Stretch()
}

func sideModeLabel(mode string) string {
	switch mode {
	case protocol.SideQuestionModeOMP:
		return T("OMP (read-only)")
	case protocol.SideQuestionModeFallback:
		return T("Read-only fallback")
	case protocol.SideQuestionModeAppServer:
		return T("Ephemeral thread")
	default:
		return ""
	}
}

func sideChatCommand(s *protocol.SessionInfo) string {
	if isOMPStructuredSession(s) {
		return "/btw"
	}
	return "/side"
}
