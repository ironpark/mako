package gui

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The sidebar's search finds words in the conversations of every session
// listed, in all spaces. It is pulled down over the sidebar's pages; see
// searchpull.go. While it is open it reads the conversations through, the
// latest messages of each first, and what it finds grows as they come in.

const (
	// chatSearchReads is how many conversations are read at a time.
	chatSearchReads = 3
	// chatSearchKept is how many of a conversation's messages found are
	// listed, the latest, and chatSearchShown how many before it is unfolded.
	chatSearchKept, chatSearchShown = 50, 3
	// chatSeekWait is how long a chat opened at a message looks for it.
	chatSeekWait = 20 * time.Second
)

// chatWords is a message searched, and the start of the read it came in.
type chatWords struct {
	Role, Text string
	At, Start  int64
}

// searchedChat is what has been read of a conversation, as three parts of
// its log: whole, from its beginning up to wholeEnd; then what is not read
// yet, up to cursor; then rest, up to latestStart; and the latest messages.
type searchedChat struct {
	conversation        string
	digest              uint64
	whole, rest, latest []chatWords
	wholeEnd            int64
	cursor, latestStart int64
}

// takeLatest puts in the latest messages, and reports whether what was read
// before still stands.
func (c *searchedChat) takeLatest(chat *protocol.Chat) {
	start := chat.GetStart()
	if chat.GetConversation() != c.conversation || start < c.wholeEnd {
		*c = searchedChat{conversation: chat.GetConversation()}
	}
	if start != c.latestStart {
		// The latest moved on: what is between is read anew.
		c.rest, c.cursor = nil, start
	}
	c.latestStart, c.digest, c.latest = start, chat.GetDigest(), wordsOf(chat)
	c.settle()
}

// takeOlder puts in the messages before cursor, and reports whether the read
// got anywhere.
func (c *searchedChat) takeOlder(chat *protocol.Chat) bool {
	if chat.GetStart() >= c.cursor {
		return false
	}
	c.rest, c.cursor = slices.Concat(wordsOf(chat), c.rest), chat.GetStart()
	c.settle()
	return true
}

func (c *searchedChat) settle() {
	if c.cursor <= c.wholeEnd {
		c.whole, c.rest = slices.Concat(c.whole, c.rest), nil
		c.wholeEnd, c.cursor = c.latestStart, c.latestStart
	}
}

func (c *searchedChat) complete() bool { return c.wholeEnd == c.latestStart }

func wordsOf(chat *protocol.Chat) []chatWords {
	var out []chatWords
	for _, msg := range chat.GetMessages() {
		if r := msg.GetRole(); (r == "user" || r == "assistant") && strings.TrimSpace(msg.GetText()) != "" {
			out = append(out, chatWords{Role: r, Text: msg.GetText(), At: msg.GetAt(), Start: chat.GetStart()})
		}
	}
	return out
}

// chatFound is a conversation the search found: by its title, its words, or
// both. Hits are the messages, latest first, and Count how many there are.
type chatFound struct {
	ID      string
	InTitle bool
	Hits    []chatWords
	Count   int
}

// chatSearched is a conversation as a search goes through it.
type chatSearched struct {
	id, title string
	parts     [3][]chatWords
}

// searchChats finds needle in chats, those with the latest message found
// first, after those whose title has it.
func searchChats(ctx context.Context, chats []chatSearched, needle string) []chatFound {
	match := gitref.NewFoldMatcher(needle)
	var out []chatFound
	for _, c := range chats {
		f := chatFound{ID: c.id}
		if lo, _ := match.Index(c.title, 0); lo >= 0 {
			f.InTitle = true
		}
		for _, part := range slices.Backward(c.parts[:]) {
			for _, w := range slices.Backward(part) {
				if ctx.Err() != nil {
					return nil
				}
				if lo, _ := match.Index(w.Text, 0); lo < 0 {
					continue
				}
				if f.Count++; len(f.Hits) < chatSearchKept {
					f.Hits = append(f.Hits, w)
				}
			}
		}
		if f.InTitle || f.Count > 0 {
			out = append(out, f)
		}
	}
	slices.SortStableFunc(out, func(a, b chatFound) int {
		if a.InTitle != b.InTitle {
			return pick(a.InTitle, -1, 1)
		}
		return int(max(min(b.latest()-a.latest(), 1), -1))
	})
	return out
}

func (f chatFound) latest() int64 {
	if len(f.Hits) == 0 {
		return 0
	}
	return f.Hits[0].At
}

// chatSearchView is what the search shows: what it found for Query, and
// whether conversations are still being read.
type chatSearchView struct {
	Query   string
	Found   []chatFound
	Reading bool
}

// chatSearch is the sidebar's search. Its fields are the UI goroutine's.
type chatSearch struct {
	m     *model
	open  *ggui.StateValue[bool]
	query *ggui.StateValue[string]
	typed ggui.Readable[bool] // whether query has any words
	view  *ggui.StateValue[chatSearchView]
	// unfolded are the conversations showing every message found, and sel
	// the row the arrows picked.
	unfolded *ggui.StateValue[string]
	sel      *ggui.StateValue[int]
	focus    ggui.FocusRef

	read    func(req *protocol.ReadChat, done func(*protocol.Chat, error))
	chats   map[string]*searchedChat
	turn    int // counts the openings: a read of one before is let go
	queue   []string
	reading int

	stop    context.CancelFunc // of the search under way, if any
	stale   bool               // more was read since it began
	targets []func()           // what each row does, in order
}

func newChatSearch(m *model) *chatSearch {
	s := &chatSearch{
		m: m, open: ggui.State(false), query: ggui.State(""),
		view: ggui.State(chatSearchView{}).WithEqual(deepEqual), unfolded: ggui.State(""), sel: ggui.State(0),
		chats: map[string]*searchedChat{},
	}
	s.typed = ggui.Map(s.query, func(q string) bool { return strings.TrimSpace(q) != "" })
	s.read = func(req *protocol.ReadChat, done func(*protocol.Chat, error)) {
		fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Chat, error) {
			return readChat(ctx, c, req)
		}, done)
	}
	return s
}

// show opens the search, its field ready to type in, and begins to read.
func (s *chatSearch) show() {
	if signal.Peek(s.open) {
		return
	}
	s.turn++
	s.queue, s.reading = nil, 0
	listed := map[string]bool{}
	nodes := s.m.sessions.peekNodes()
	for _, info := range s.m.sessions.peekList() {
		if sessionChatCapable(nodes, info) {
			listed[info.GetId()] = true
			s.queue = append(s.queue, info.GetId())
		}
	}
	for id := range s.chats {
		if !listed[id] {
			delete(s.chats, id)
		}
	}
	signal.Set(s.open, true)
	s.focus.Focus()
	for range chatSearchReads {
		s.readNext()
	}
	s.refresh()
}

// hide closes the search, and gives the keyboard it had back to the pane.
func (s *chatSearch) hide() {
	if !signal.Peek(s.open) {
		return
	}
	s.turn++
	s.queue, s.reading = nil, 0
	s.cancel()
	signal.Set(s.open, false)
	signal.Set(s.query, "")
	signal.Set(s.unfolded, "")
	signal.Set(s.view, chatSearchView{})
	if s.focus.Focused() {
		s.m.requestPaneKeyboardFocus("", s.m.ws.layoutKey, s.m.layout.peekFocusGroup())
	}
}

// readNext reads the next conversation of the queue: its latest messages if
// they changed, then the rest of it, back to its beginning.
func (s *chatSearch) readNext() {
	if len(s.queue) == 0 {
		return
	}
	id := s.queue[0]
	s.queue = s.queue[1:]
	info, ok := s.m.session(id)
	if !ok {
		s.readNext()
		return
	}
	turn := s.turn
	s.reading++
	next := func() {
		s.reading--
		s.readNext()
		s.refresh()
	}
	node := s.m.remoteID(info.GetNodeId())
	chat := s.chats[id]
	if chat == nil {
		chat = &searchedChat{}
		s.chats[id] = chat
	}
	var older func()
	older = func() {
		if chat.complete() {
			next()
			return
		}
		s.read(&protocol.ReadChat{NodeId: node, SessionId: id, Before: chat.cursor, After: chat.wholeEnd}, func(got *protocol.Chat, err error) {
			switch {
			case turn != s.turn:
			case err != nil || !chat.takeOlder(got):
				next()
			default:
				s.refresh()
				older()
			}
		})
	}
	s.read(&protocol.ReadChat{NodeId: node, SessionId: id, Seen: chat.digest}, func(got *protocol.Chat, err error) {
		switch {
		case turn != s.turn:
			return
		case err != nil:
			next()
			return
		case !got.GetUnchanged():
			chat.takeLatest(got)
			s.refresh()
		}
		older()
	})
}

func (s *chatSearch) cancel() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	s.stale = false
}

// changed searches for new words, in place of the search under way.
func (s *chatSearch) changed() {
	s.cancel()
	signal.Set(s.unfolded, "")
	signal.Set(s.sel, 0)
	s.refresh()
}

// refresh searches what has been read for what is typed, off the UI's
// goroutine; more read meanwhile is searched once that is done.
func (s *chatSearch) refresh() {
	if !signal.Peek(s.open) {
		return
	}
	if s.stop != nil {
		s.stale = true
		return
	}
	needle := strings.TrimSpace(signal.Peek(s.query))
	if needle == "" {
		signal.Set(s.view, chatSearchView{})
		return
	}
	titles := s.m.sessions.peekTitles()
	var chats []chatSearched
	for _, info := range s.m.sessions.peekList() {
		c := chatSearched{id: info.GetId(), title: sessionTitle(info, titles[info.GetId()])}
		if read := s.chats[c.id]; read != nil {
			c.parts = [3][]chatWords{read.whole, read.rest, read.latest}
		}
		chats = append(chats, c)
	}
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	offUI(s.m, time.Minute, func(context.Context) ([]chatFound, error) {
		found := searchChats(ctx, chats, needle)
		return found, ctx.Err()
	}, func(found []chatFound, err error) {
		if err != nil {
			return // stopped for another
		}
		again := s.stale
		s.cancel()
		signal.Set(s.view, chatSearchView{Query: needle, Found: found, Reading: s.reading > 0})
		if again {
			s.refresh()
		}
	})
}

// openChat goes to a conversation, at a message found if there is one.
func (s *chatSearch) openChat(id string, hit *chatWords) {
	needle := strings.TrimSpace(signal.Peek(s.query))
	s.hide()
	s.m.selectSession(id)
	if hit == nil {
		return
	}
	// The message is in the conversation, not on the terminal's screen, nor
	// in the subagent's that was open.
	s.m.setChatMode(id, true)
	state := s.m.chatState(id)
	signal.Set(state.agent, "")
	signal.Set(state.seek, chatSeek{Words: *hit, Needle: needle, Until: time.Now().Add(chatSeekWait)})
}

// field is the search's field, with the way out of it.
func (s *chatSearch) field() ggui.Widget {
	field := s.m.bindKeymapTextField(
		ui.TextField(s.query).Placeholder(T("Search chats")).Name(T("Search chats")).OnChange(func(string) { s.changed() }),
		nil, s.key)
	return widget.Box(widget.Row(
		widget.Expanded(s.focus.Attach(field)),
		ui.ButtonWith(widget.Text(T("Cancel")).Size(12.5).NoWrap(), signal.Action(s.hide)).Ghost().Pad(5, 6).Radius(6).Name(T("Cancel")),
	).Gap(4).Align(widget.AlignCenter)).Pad(8, 6, 6, 10)
}

func (s *chatSearch) key(ev ggui.KeyEvent) bool {
	if ev.Kind == ggui.KeyRelease || ev.Mods != (ggui.Mods{}) {
		return false
	}
	at := signal.Peek(s.sel)
	switch ev.Key {
	case ggui.KeyEscape:
		s.hide()
	case ggui.KeyArrowDown:
		signal.Set(s.sel, min(at+1, max(len(s.targets)-1, 0)))
	case ggui.KeyArrowUp:
		signal.Set(s.sel, max(at-1, 0))
	case ggui.KeyEnter, ggui.KeyNumpadEnter:
		if at < len(s.targets) {
			s.targets[at]()
		}
	default:
		return false
	}
	return true
}

// results lists what was found, under the chats it is in.
func (s *chatSearch) results() ggui.Widget {
	note := func(text string) ggui.Widget {
		return widget.Box(muted(widget.Text(text).Size(12.5))).Pad(10, 14)
	}
	return skin.Scroll(ggui.Reactive(func() ggui.Widget {
		v, unfolded := signal.Get(s.view), signal.Get(s.unfolded)
		s.targets = nil
		switch {
		case v.Query == "":
			return widget.EmptyBox() // nothing typed, or on its way
		case len(v.Found) == 0 && v.Reading:
			return widget.Box(widget.Center(ui.Spinner().Size(16))).Height(60)
		case len(v.Found) == 0:
			return note(T("Nothing found."))
		}
		titles := s.m.sessions.peekTitles()
		var rows []ggui.Widget
		for _, f := range v.Found {
			info, ok := s.m.session(f.ID)
			if !ok {
				continue
			}
			title := sessionTitle(info, titles[f.ID])
			head := []ggui.Widget{
				agentGlyph(info.GetAgent(), skin.Muted).Size(14),
				widget.Expanded(foundText(title, v.Query, false).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
			}
			if f.Count > 0 {
				head = append(head, widget.Text(countLabel(f.Count)).Size(11).Color(skin.ExtraMuted).NoWrap())
			}
			rows = append(rows, s.row(title, widget.Row(head...).Gap(8).Align(widget.AlignCenter), 10, func() { s.openChat(f.ID, nil) }))
			hits := f.Hits
			if unfolded != f.ID && len(hits) > chatSearchShown {
				hits = hits[:chatSearchShown]
			}
			for _, hit := range hits {
				lines := []ggui.Widget{foundText(hit.Text, v.Query, true).Size(12).MaxLines(2)}
				who := pick(hit.Role == "user", T("You"), T("Agent"))
				if hit.At > 0 {
					who += " · " + ago(time.UnixMilli(hit.At))
				}
				lines = append(lines, widget.Text(who).Size(11).Color(skin.ExtraMuted).NoWrap().Ellipsis())
				rows = append(rows, s.row(foundSnippet(hit.Text, v.Query).String(), widget.Column(lines...).Gap(2).Stretch(), 32, func() { s.openChat(f.ID, &hit) }))
			}
			if more := len(f.Hits) - len(hits); more > 0 {
				rows = append(rows, s.row(Tf("%d more", more), widget.Row(muted(widget.Text(Tf("%d more", more)).Size(12)), widget.Spacer()), 32, func() { signal.Set(s.unfolded, f.ID) }))
			}
		}
		if v.Reading {
			rows = append(rows, widget.Box(widget.Center(ui.Spinner().Size(14))).Height(32))
		}
		return widget.Box(widget.Column(rows...).Gap(1).Stretch()).Pad(0, 8, 8, 8)
	}))
}

// countLabel is how many messages of a chat were found.
func countLabel(n int) string {
	if n > 999 {
		return "999+"
	}
	return strconv.Itoa(n)
}

// row is a row of the results, filled while the arrows have it picked.
func (s *chatSearch) row(name string, content ggui.Widget, indent float64, run func()) ggui.Widget {
	i := len(s.targets)
	s.targets = append(s.targets, run)
	btn := ui.ButtonWith(content, signal.Action(run)).Ghost().Pad(5, 10, 5, indent).Radius(7).Name(name)
	return ggui.View(ggui.Map(s.sel, func(at int) bool { return at == i }), func(on bool) ggui.Widget {
		if !on {
			return btn
		}
		box := widget.Box(btn).Fill(skin.SidebarSel).Radius(7)
		return surface.Widget(&onPaint{child: box, fn: func(dst *ggui.Canvas, r ggui.Rect) {
			if i > 0 { // the first is picked before the arrows are touched
				dst.RequestReveal(r)
			}
		}})
	})
}

// snippet is the words around a match, on one line.
type snippet struct{ before, match, after string }

func (s snippet) String() string { return s.before + s.match + s.after }

// foundSnippet is text around the first match of needle in it, so that the
// match is in sight in a row as narrow as the sidebar's.
func foundSnippet(text, needle string) snippet {
	const before, after = 28, 160
	lo, hi := indexFold(text, needle, 0)
	if lo < 0 {
		return snippet{before: oneLine(clipRunes(text, before+after))}
	}
	from := lo
	for n := 0; from > 0 && n < before; n++ {
		_, size := utf8.DecodeLastRuneInString(text[:from])
		from -= size
	}
	lead := text[from:lo]
	if from > 0 {
		// Not from the middle of a word, unless it is the only one.
		if i := strings.IndexFunc(lead, unicode.IsSpace); i >= 0 {
			lead = strings.TrimLeftFunc(lead[i:], unicode.IsSpace)
		}
		lead = "…" + lead
	}
	return snippet{oneLine(lead), oneLine(text[lo:hi]), oneLine(clipRunes(text[hi:], after))}
}

func clipRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// oneLine is s with each run of white space a space.
func oneLine(s string) string {
	out := strings.Join(strings.Fields(s), " ")
	if out == "" {
		return pick(s == "", "", " ")
	}
	if r, _ := utf8.DecodeRuneInString(s); unicode.IsSpace(r) {
		out = " " + out
	}
	if r, _ := utf8.DecodeLastRuneInString(s); unicode.IsSpace(r) {
		out += " "
	}
	return out
}

// foundText is text with the first match of needle in it marked: around the
// match alone if clip is set.
func foundText(text, needle string, clip bool) *widget.RichTextWidget {
	s := snippet{before: text}
	if clip {
		s = foundSnippet(text, needle)
	} else if lo, hi := indexFold(text, needle, 0); lo >= 0 {
		s = snippet{text[:lo], text[lo:hi], text[hi:]}
	}
	col := skin.Fg
	return widget.RichText(
		widget.Span(s.before).Color(col),
		widget.Span(s.match).Color(skin.AccentBright).Weight(ggui.WeightSemibold),
		widget.Span(s.after).Color(col),
	)
}

// chatSeek is a message a chat is to go to once it is read back that far,
// and the words to mark in it. The zero value is none.
type chatSeek struct {
	Words  chatWords
	Needle string
	Until  time.Time
}

// followSeek takes the chat id to the message its state seeks, reading older
// ones until it is there.
func followSeek(m *model, id string, state *chatState, find *chatFinder) {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		seek, loaded := read.Get(state.seek), read.Get(state.result).Loaded
		read.Get(state.older)
		read.Get(find.turns)
		if seek != (chatSeek{}) && loaded && m.post != nil {
			m.post(func() { m.seekMessage(id, state, find) })
		}
		return nil
	})
}

func (m *model) seekMessage(id string, state *chatState, find *chatFinder) {
	seek := signal.Peek(state.seek)
	if seek == (chatSeek{}) {
		return
	}
	for _, t := range slices.Backward(signal.Peek(find.turns)) {
		if len(t.Messages) != 1 || t.Sending {
			continue
		}
		if msg := t.Messages[0]; msg.GetRole() == seek.Words.Role && msg.GetAt() == seek.Words.At && msg.GetText() == seek.Words.Text {
			signal.Set(state.seek, chatSeek{})
			find.show(seek.Needle, t.Key)
			return
		}
	}
	if time.Now().After(seek.Until) {
		signal.Set(state.seek, chatSeek{})
		return
	}
	start := signal.Peek(state.result).Chat.GetStart()
	if older := signal.Peek(state.older); older.End > 0 {
		start = older.Start
	}
	if start > seek.Words.Start {
		m.loadOlder(id, state)
	}
	// Else what is on show is from before the message: a read is on its way.
}
