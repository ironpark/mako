package gui

import (
	"cmp"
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
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The sidebar's search finds words in the conversations of every session
// listed, in all spaces. It is pulled down over the sidebar's pages, see
// searchpull.go, or opened by its shortcut or the command palette. Once
// something is typed it reads the conversations through, the latest messages
// of every one first and then a page further back of each in turn, and what
// it finds grows as they come in.

const (
	// chatSearchReads is how many conversations are read at a time.
	chatSearchReads = 3
	// chatSearchKept is how many of a conversation's messages found are
	// listed, the latest, and chatSearchShown how many before it is unfolded.
	chatSearchKept, chatSearchShown = 50, 3
	// chatSeekWait is how long a chat opened at a message looks for it.
	chatSeekWait = 20 * time.Second
	// chatSearchKeep is how long what was read is kept once the search is
	// closed, for one opened again soon.
	chatSearchKeep = 5 * time.Minute
)

// chatWords is a message searched, and the start of the read it came in.
type chatWords struct {
	Role, Text, ID string
	At, Start      int64
}

// is reports whether msg is the message w: by its ID where the log gives
// both one, else by what it says and when.
func (w chatWords) is(msg *protocol.ChatMessage) bool {
	if msg.GetRole() != w.Role {
		return false
	}
	if id := msg.GetId(); id != "" && w.ID != "" {
		return id == w.ID
	}
	return msg.GetAt() == w.At && msg.GetText() == w.Text
}

// searchedChat is what has been read of a conversation, as three parts of
// its log: whole, from its beginning up to wholeEnd; then what is not read
// yet, up to cursor; then rest, up to latestStart; and the latest messages.
// Each part is the pages it was read in: whole's from the oldest, rest's from
// the latest, so that a page read is added at the end of either.
type searchedChat struct {
	conversation        string
	digest              uint64
	whole, rest         [][]chatWords
	latest              []chatWords
	wholeEnd            int64
	cursor, latestStart int64
}

// takeLatest puts in the latest messages, letting go of what was read before
// if it no longer stands.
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
// got anywhere: one of another conversation does not.
func (c *searchedChat) takeOlder(chat *protocol.Chat) bool {
	if chat.GetConversation() != c.conversation || chat.GetStart() >= c.cursor {
		return false
	}
	c.rest, c.cursor = append(c.rest, wordsOf(chat)), chat.GetStart()
	c.settle()
	return true
}

func (c *searchedChat) settle() {
	if c.cursor <= c.wholeEnd {
		for _, page := range slices.Backward(c.rest) {
			c.whole = append(c.whole, page)
		}
		c.rest = nil
		c.wholeEnd, c.cursor = c.latestStart, c.latestStart
	}
}

func (c *searchedChat) complete() bool { return c.wholeEnd == c.latestStart }

// pages are what has been read, the latest page first. They stay as they are
// while more is read.
func (c *searchedChat) pages() [][]chatWords {
	whole := slices.Clone(c.whole)
	slices.Reverse(whole)
	return slices.Concat([][]chatWords{c.latest}, c.rest, whole)
}

func wordsOf(chat *protocol.Chat) []chatWords {
	var out []chatWords
	for _, msg := range chat.GetMessages() {
		if r := msg.GetRole(); (r == "user" || r == "assistant") && strings.TrimSpace(msg.GetText()) != "" {
			out = append(out, chatWords{Role: r, Text: msg.GetText(), ID: msg.GetId(), At: msg.GetAt(), Start: chat.GetStart()})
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
	pages     [][]chatWords // the latest first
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
		for _, page := range c.pages {
			for _, w := range slices.Backward(page) {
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

// chatSearchView is what the search shows: what it found for Query, whether
// conversations are still being read, and whether some could not be.
type chatSearchView struct {
	Query   string
	Found   []chatFound
	Reading bool
	Unread  bool
}

// chatRowKey tells a row of the results from the others, wherever it moves
// to as more is found: a chat's own by Chat alone, a message's by its Words
// too, and by Nth among the chat's messages just like it.
type chatRowKey struct {
	Chat  string
	Words chatWords // without Start, which is another in another read
	Nth   int
	More  bool // the row that unfolds the chat
}

// chatRow is a row of the results.
type chatRow struct {
	key  chatRowKey
	chat chatFound
	hit  *chatWords // the message, in a message's row
	more int        // how many messages the row unfolds, if it does
}

// chatRows are the rows of found, with the messages of the chat unfolded all
// listed.
func chatRows(found []chatFound, unfolded string) []chatRow {
	var rows []chatRow
	for _, f := range found {
		rows = append(rows, chatRow{key: chatRowKey{Chat: f.ID}, chat: f})
		hits := f.Hits
		if unfolded != f.ID && len(hits) > chatSearchShown {
			hits = hits[:chatSearchShown]
		}
		alike := map[chatWords]int{}
		for i := range hits {
			words := hits[i]
			words.Start = 0
			rows = append(rows, chatRow{key: chatRowKey{Chat: f.ID, Words: words, Nth: alike[words]}, chat: f, hit: &hits[i]})
			alike[words]++
		}
		if more := len(f.Hits) - len(hits); more > 0 {
			rows = append(rows, chatRow{key: chatRowKey{Chat: f.ID, More: true}, chat: f, more: more})
		}
	}
	return rows
}

// chatRowAt is where the row picked is in rows: its chat's own row once it is
// gone, and the first row when that is gone too, or none was picked.
func chatRowAt(rows []chatRow, picked chatRowKey) int {
	for _, key := range []chatRowKey{picked, {Chat: picked.Chat}} {
		if i := slices.IndexFunc(rows, func(r chatRow) bool { return r.key == key }); i >= 0 {
			return i
		}
	}
	return 0
}

// chatRead is a read to come of a conversation: of its latest messages, or
// of the page before what has been read.
type chatRead struct {
	id    string
	older bool
}

// chatSearch is the sidebar's search. Its fields are the UI goroutine's.
type chatSearch struct {
	m     *model
	open  *ggui.StateValue[bool]
	query *ggui.StateValue[string]
	typed ggui.Readable[bool] // whether query has any words
	view  *ggui.StateValue[chatSearchView]
	// unfolded is the conversation showing every message found, and picked
	// the row the arrows picked, the first until they do.
	unfolded *ggui.StateValue[string]
	picked   *ggui.StateValue[chatRowKey]
	focus    ggui.FocusRef
	input    *widget.TextInputWidget // the field's, once built
	scroll   widget.ScrollController
	// revealSeq advances only when the user moves or unfolds the pick, so
	// streaming results do not pull a scrolled list back, while moving to
	// row 0 still reveals it.
	revealSeq   uint64
	revealedSeq uint64

	// read asks the daemon for a conversation, until ctx is done.
	read   func(ctx context.Context, req *protocol.ReadChat, done func(*protocol.Chat, error))
	chats  map[string]*searchedChat
	forget *time.Timer // lets go of chats, once closed a while

	// reads is done once the reading it is of is over, as the search closes;
	// nil before it begins. A reply that comes later is let go.
	reads     context.Context
	stopReads context.CancelFunc
	queue     []chatRead
	reading   int
	queued    map[string]bool // sessions already queued or read in this search
	unread    map[string]bool // the conversations that could not be read

	stop  context.CancelFunc // of the search under way, if any
	stale bool               // more was read since it began
}

func newChatSearch(m *model) *chatSearch {
	s := &chatSearch{
		m: m, open: ggui.State(false), query: ggui.State(""),
		view: ggui.State(chatSearchView{}).WithEqual(deepEqual), unfolded: ggui.State(""), picked: ggui.State(chatRowKey{}),
		chats: map[string]*searchedChat{},
	}
	s.typed = ggui.Map(s.query, func(q string) bool { return strings.TrimSpace(q) != "" })
	s.read = func(reads context.Context, req *protocol.ReadChat, done func(*protocol.Chat, error)) {
		offUI(m, 15*time.Second, func(ctx context.Context) (*protocol.Chat, error) {
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			defer context.AfterFunc(reads, stop)()
			c, err := m.link.client(ctx)
			if err != nil {
				return nil, err
			}
			return readChat(ctx, c, req)
		}, done)
	}
	return s
}

// openChatSearch opens the search from anywhere in the main window, bringing
// out the sidebar it is in.
func (m *model) openChatSearch() {
	m.showSidebar()
	m.chatSearch.show()
}

// showSidebar brings out the main window's sidebar, from the settings too.
func (m *model) showSidebar() {
	m.settings.leaveSettings()
	if !signal.Untrack(func() bool { return m.chrome.panelVisible(false) }) {
		m.chrome.toggleSidebar()
	}
}

// show opens the search, its field ready to type in.
func (s *chatSearch) show() {
	s.focus.Focus()
	if signal.Peek(s.open) {
		return
	}
	if s.forget != nil {
		s.forget.Stop()
	}
	signal.Set(s.open, true)
}

// hide closes the search, and gives the keyboard it had back to the pane.
func (s *chatSearch) hide() {
	if !signal.Peek(s.open) {
		return
	}
	// The field tells by itself: focus tells by where the field shows, which
	// is nowhere yet as it begins to come out.
	focused := s.input != nil && s.input.Focused()
	s.close()
	if focused {
		s.focusPane()
	}
}

// dismiss closes the search from an explicit user control (Escape or Cancel)
// and hands the keyboard back to the pane.
func (s *chatSearch) dismiss() {
	if !signal.Peek(s.open) {
		return
	}
	s.close()
	s.focusPane()
}

func (s *chatSearch) focusPane() {
	s.m.requestPaneKeyboardFocus("", s.m.ws.layoutKey, s.m.layout.peekFocusGroup())
}

// close closes the search, and lets go of its reads.
func (s *chatSearch) close() {
	s.cancel()
	if s.stopReads != nil {
		s.stopReads()
	}
	s.reads, s.stopReads, s.queue, s.reading, s.queued, s.unread = nil, nil, nil, 0, nil, nil
	s.scroll.JumpTo(0)
	s.revealedSeq = s.revealSeq
	signal.Set(s.open, false)
	signal.Set(s.query, "")
	signal.Set(s.unfolded, "")
	signal.Set(s.picked, chatRowKey{})
	signal.Set(s.view, chatSearchView{})
	if post := s.m.post; post != nil {
		s.forget = time.AfterFunc(chatSearchKeep, func() {
			post(func() {
				if !signal.Peek(s.open) {
					clear(s.chats)
				}
			})
		})
	}
}

// leaveDaemon closes the search and forgets what it read, which is of the
// daemon the window leaves.
func (s *chatSearch) leaveDaemon() {
	s.hide()
	clear(s.chats)
	s.m.sessions.forEachChat(func(st *chatState) {
		if signal.Peek(st.seek) != (chatSeek{}) {
			signal.Set(st.seek, chatSeek{})
		}
	})
}

// begin queues reads for any listed chat-capable sessions not yet queued in
// this search, and when retryUnread is set also retries sessions whose prior
// read failed. It reports whether the queued or cached set changed.
func (s *chatSearch) begin(retryUnread bool) bool {
	changed := false
	if s.reads == nil {
		s.reads, s.stopReads = context.WithCancel(context.Background())
		s.queued = map[string]bool{}
		s.unread = map[string]bool{}
		changed = true
	}
	listed := map[string]bool{}
	nodes := s.m.sessions.peekNodes()
	for _, info := range s.m.sessions.peekList() {
		if !sessionChatCapable(nodes, info) {
			continue
		}
		id := info.GetId()
		listed[id] = true
		if !s.queued[id] || (retryUnread && s.unread[id]) {
			delete(s.unread, id)
			s.queued[id] = true
			s.queue = append(s.queue, chatRead{id: id})
			changed = true
		}
	}
	for id := range s.chats {
		if !listed[id] {
			delete(s.chats, id)
			changed = true
		}
	}
	for id := range s.queued {
		if !listed[id] {
			delete(s.queued, id)
			changed = true
		}
	}
	for id := range s.unread {
		if !listed[id] {
			delete(s.unread, id)
			changed = true
		}
	}
	s.readMore()
	return changed
}

// readMore takes reads off the queue, as many as may be out at a time.
func (s *chatSearch) readMore() {
	for s.reading < chatSearchReads && len(s.queue) > 0 {
		next := s.queue[0]
		s.queue = s.queue[1:]
		if info, ok := s.m.session(next.id); ok {
			s.reading++
			s.readPage(info, next)
		}
	}
}

// readPage does the read next, of session info. What is before it, if
// anything, goes to the end of the queue, behind the other conversations.
func (s *chatSearch) readPage(info *protocol.SessionInfo, next chatRead) {
	chat := s.chats[next.id]
	if chat == nil {
		chat = &searchedChat{}
		s.chats[next.id] = chat
	}
	req := &protocol.ReadChat{NodeId: s.m.remoteID(info.GetNodeId()), SessionId: next.id}
	if next.older {
		req.Before, req.After = chat.cursor, chat.wholeEnd
	} else {
		req.Seen = chat.digest
	}
	reads := s.reads
	s.read(reads, req, func(got *protocol.Chat, err error) {
		if reads.Err() != nil {
			return
		}
		s.reading--
		switch {
		case err != nil:
			s.unread[next.id] = true
		case next.older && got.GetConversation() != chat.conversation:
			// The session began another meanwhile: that one is read instead.
			*chat = searchedChat{}
			s.queue = append(s.queue, chatRead{id: next.id})
		case next.older && !chat.takeOlder(got):
			s.unread[next.id] = true
		default:
			if !next.older && !got.GetUnchanged() {
				chat.takeLatest(got)
			}
			if !chat.complete() {
				s.queue = append(s.queue, chatRead{id: next.id, older: true})
			}
		}
		s.readMore()
		s.refresh()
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
	s.scroll.JumpTo(0)
	s.revealedSeq = s.revealSeq
	signal.Set(s.unfolded, "")
	signal.Set(s.picked, chatRowKey{})
	if signal.Peek(s.typed) {
		s.begin(true)
	}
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
			c.pages = read.pages()
		}
		chats = append(chats, c)
	}
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	offUI(s.m, time.Minute, func(context.Context) ([]chatFound, error) {
		return searchChats(ctx, chats, needle), nil
	}, func(found []chatFound, _ error) {
		if ctx.Err() != nil {
			// Stopped for another, if only once it was done: s.stop is that
			// one's now.
			return
		}
		again := s.stale
		s.cancel()
		found = slices.DeleteFunc(found, func(f chatFound) bool {
			_, listed := s.m.session(f.ID)
			return !listed // gone meanwhile
		})
		signal.Set(s.view, chatSearchView{Query: needle, Found: found, Reading: s.reading > 0, Unread: len(s.unread) > 0})
		if again {
			s.refresh()
		}
	})
}

// openChat goes to a conversation, at a message found for needle if there is
// one.
func (s *chatSearch) openChat(id string, hit *chatWords, needle string) {
	if _, ok := s.m.session(id); !ok {
		s.refresh() // gone since it was found
		return
	}
	s.close()
	s.m.selectSession(id)
	if hit != nil {
		// The message is in the conversation, not on the terminal's screen,
		// nor in the subagent's that was open.
		s.m.setChatMode(id, true)
		state := s.m.chatState(id)
		signal.Set(state.agent, "")
		var targetPane paneRef
		owner := ""
		if key := s.m.ws.layoutKey; key != "" {
			targetPane = paneRef{Key: key, GroupID: s.m.layout.peekFocusGroup()}
			if s.m.isPaneDetached(targetPane) {
				owner = paneWindowOwner(targetPane)
			}
		}
		signal.Set(state.seek, chatSeek{
			Words:  *hit,
			Needle: needle,
			Until:  time.Now().Add(chatSeekWait),
			Owner:  owner,
			Pane:   targetPane,
		})
	}
	s.focusPane()
}

// field is the search's field, with the way out of it.
func (s *chatSearch) field() ggui.Widget {
	field := s.m.bindKeymapTextField(
		ui.TextField(s.query).Placeholder(T("Search chats")).Name(T("Search chats")).OnChange(func(string) { s.changed() }),
		nil, s.key)
	s.input = field.Input()
	return widget.Box(widget.Row(
		widget.Expanded(s.focus.Attach(field)),
		ui.ButtonWith(widget.Text(T("Cancel")).Size(12.5).NoWrap(), signal.Action(s.dismiss)).Ghost().Pad(5, 6).Radius(6).Name(T("Cancel")),
	).Gap(4).Align(widget.AlignCenter)).Pad(8, 6, 6, 10)
}

func (s *chatSearch) key(ev ggui.KeyEvent) bool {
	if ev.Kind == ggui.KeyRelease || ev.Mods != (ggui.Mods{}) {
		return false
	}
	// What was found for other words than those typed is not what Enter is
	// pressed for.
	var rows []chatRow
	v := signal.Peek(s.view)
	if v.Query == strings.TrimSpace(signal.Peek(s.query)) {
		rows = chatRows(v.Found, signal.Peek(s.unfolded))
	}
	at := chatRowAt(rows, signal.Peek(s.picked))
	step := func(to int) {
		if to >= 0 && to < len(rows) {
			s.revealSeq++
			signal.Set(s.picked, rows[to].key)
		}
	}
	switch ev.Key {
	case ggui.KeyEscape:
		s.dismiss()
	case ggui.KeyArrowDown:
		step(at + 1)
	case ggui.KeyArrowUp:
		step(at - 1)
	case ggui.KeyEnter, ggui.KeyNumpadEnter:
		if at < len(rows) {
			s.run(rows[at], v)
		}
	default:
		return false
	}
	return true
}

// run does what row, of view v, is for: goes to its chat or message, or
// unfolds the chat, picking the first message that brings out.
func (s *chatSearch) run(row chatRow, v chatSearchView) {
	if !signal.Peek(s.open) || v.Query == "" || v.Query != strings.TrimSpace(signal.Peek(s.query)) {
		return
	}
	if row.more == 0 {
		s.openChat(row.chat.ID, row.hit, v.Query)
		return
	}
	signal.Set(s.unfolded, row.chat.ID)
	rows := chatRows(v.Found, row.chat.ID)
	if idx := chatRowAt(rows, chatRowKey{Chat: row.chat.ID}) + 1 + chatSearchShown; idx < len(rows) {
		s.revealSeq++
		signal.Set(s.picked, rows[idx].key)
	}
}

// results lists what was found, under the chats it is in.
func (s *chatSearch) results() ggui.Widget {
	signal.Watch(s.m.sessions.Sessions, func([]*protocol.SessionInfo) {
		if signal.Peek(s.open) && signal.Peek(s.typed) && s.begin(false) {
			s.refresh()
		}
	})
	note := func(text string) ggui.Widget {
		return widget.Box(muted(widget.Text(text).Size(12.5))).Pad(10, 14)
	}
	return skin.Scroll(ggui.Reactive(func() ggui.Widget {
		v, unfolded := signal.Get(s.view), signal.Get(s.unfolded)
		if v.Query == "" {
			return widget.EmptyBox() // nothing typed, or on its way
		}
		var list []ggui.Widget
		switch {
		case len(v.Found) == 0 && v.Reading:
			list = append(list, widget.Box(widget.Center(ui.Spinner().Size(16))).Height(60))
		case len(v.Found) == 0:
			list = append(list, note(T("Nothing found.")))
		}
		rows := chatRows(v.Found, unfolded)
		at := ggui.Map(s.picked, func(picked chatRowKey) int { return chatRowAt(rows, picked) })
		titles := s.m.sessions.peekTitles()
		for i, r := range rows {
			name, content, indent := "", ggui.Widget(nil), 32.0
			switch {
			case r.more > 0:
				name = Tf("%d more", r.more)
				content = widget.Row(muted(widget.Text(name).Size(12)), widget.Spacer())
			case r.hit != nil:
				who := pick(r.hit.Role == "user", T("You"), T("Agent"))
				if r.hit.At > 0 {
					who += " · " + ago(time.UnixMilli(r.hit.At))
				}
				name = foundSnippet(r.hit.Text, v.Query).String()
				content = widget.Column(
					foundText(r.hit.Text, v.Query, true).Size(12).MaxLines(2),
					widget.Text(who).Size(11).Color(skin.ExtraMuted).NoWrap().Ellipsis(),
				).Gap(2).Stretch()
			default:
				info, _ := s.m.session(r.chat.ID)
				name, indent = sessionTitle(info, titles[r.chat.ID]), 10
				head := []ggui.Widget{
					agentGlyph(info.GetAgent(), skin.Muted).Size(14),
					widget.Expanded(foundText(name, v.Query, false).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
				}
				if r.chat.Count > 0 {
					head = append(head, widget.Text(countLabel(r.chat.Count)).Size(11).Color(skin.ExtraMuted).NoWrap())
				}
				content = widget.Row(head...).Gap(8).Align(widget.AlignCenter)
			}
			picked := ggui.Map(at, func(at int) bool { return at == i })
			list = append(list, foundRow(name, content, indent, picked, func(dst *ggui.Canvas, rect ggui.Rect) {
				if s.revealSeq > s.revealedSeq {
					s.revealedSeq = s.revealSeq
					dst.RequestReveal(rect)
				}
			}, func() { s.run(r, v) }))
			last := i == len(rows)-1 || rows[i+1].key.Chat != r.chat.ID
			if last && unfolded == r.chat.ID && r.chat.Count > len(r.chat.Hits) {
				list = append(list, widget.Box(muted(widget.Text(Tf("Only the latest %d are listed.", len(r.chat.Hits))).Size(11.5))).Pad(4, 10, 6, 32))
			}
		}
		if len(v.Found) > 0 && v.Reading {
			list = append(list, widget.Box(widget.Center(ui.Spinner().Size(14))).Height(32))
		}
		if v.Unread {
			list = append(list, note(T("Some chats could not be read.")))
		}
		return widget.Box(widget.Column(list...).Gap(1).Stretch()).Pad(0, 8, 8, 8)
	})).Controller(&s.scroll)
}

// countLabel is how many messages of a chat were found.
func countLabel(n int) string {
	if n > 999 {
		return "999+"
	}
	return strconv.Itoa(n)
}

// foundRow is a row of the results, filled while the arrows have it picked
// and brought into view when reveal requests it.
func foundRow(name string, content ggui.Widget, indent float64, picked ggui.Readable[bool], reveal func(*ggui.Canvas, ggui.Rect), run func()) ggui.Widget {
	btn := ui.ButtonWith(content, signal.Action(run)).Ghost().Pad(5, 10, 5, indent).Radius(7).Name(name)
	return ggui.View(picked, func(on bool) ggui.Widget {
		if !on {
			return btn
		}
		box := widget.Box(btn).Fill(skin.SidebarSel).Radius(7)
		return surface.Widget(&onPaint{child: box, fn: reveal})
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
	Owner  string  // target window owner ("" = main window)
	Pane   paneRef // target pane when set; zero matches any pane in Owner
}

// seekTarget identifies the mounted chatView's window and pane.
type seekTarget struct {
	owner string
	pane  paneRef
	ready bool
}

func (s chatSeek) matches(where seekTarget) bool {
	if s.Owner != where.owner {
		return false
	}
	return s.Pane == (paneRef{}) || s.Pane == where.pane
}

// captureSeekTarget records windowOwnerKey and paneRefKey from Layout env so
// followSeek only consumes seeks targeted at this mounted view.
type captureSeekTarget struct {
	child  ggui.Widget
	target *ggui.StateValue[seekTarget]
}

func (c *captureSeekTarget) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	owner, _ := env.Get(windowOwnerKey)
	ref, _ := env.Get(paneRefKey)
	next := seekTarget{owner: owner, pane: ref, ready: true}
	if signal.Peek(c.target) != next {
		signal.Set(c.target, next)
	}
	return ggui.MeasureWidget(c.child, cs, env)
}

func (c *captureSeekTarget) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(c.child, r)
}

// followSeek takes the chat id to the message its state seeks, reading older
// ones until it is there, when this view matches the seek's target window/pane.
func followSeek(m *model, id string, state *chatState, find *chatFinder, target *ggui.StateValue[seekTarget]) {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		seek, loaded := read.Get(state.seek), read.Get(state.result).Loaded
		where := seekTarget{ready: true}
		if target != nil {
			where = read.Get(target)
		}
		read.Get(state.older)
		read.Get(find.turns)
		if seek != (chatSeek{}) && loaded && where.ready && seek.matches(where) && m.post != nil {
			alive := true
			m.post(func() {
				if alive {
					m.seekMessageFor(id, state, find, where)
				}
			})
			return func() { alive = false }
		}
		return nil
	})
}

func (m *model) seekMessage(id string, state *chatState, find *chatFinder) {
	m.seekMessageFor(id, state, find, seekTarget{ready: true})
}

func (m *model) seekMessageFor(id string, state *chatState, find *chatFinder, where seekTarget) {
	seek := signal.Peek(state.seek)
	if seek == (chatSeek{}) || !seek.matches(where) {
		return
	}
	if time.Now().After(seek.Until) {
		signal.Set(state.seek, chatSeek{})
		return
	}
	for _, t := range slices.Backward(signal.Peek(find.turns)) {
		if len(t.Messages) == 0 || t.Sending {
			continue
		}
		if seek.Words.is(cmp.Or(t.Command, t.Messages[0])) {
			signal.Set(state.seek, chatSeek{})
			find.show(seek.Needle, t.Key)
			return
		}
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
