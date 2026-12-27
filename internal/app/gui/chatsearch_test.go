package gui

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// chatLog is a conversation's log, a message at each offset from 0, read as
// the daemon reads one: the latest of a span, page at a time.
type chatLog struct {
	texts []string
	page  int
}

func (l chatLog) read(req *protocol.ReadChat) *protocol.Chat {
	end := len(l.texts)
	if req.GetBefore() > 0 {
		end = min(int(req.GetBefore()), end)
	}
	start := max(end-l.page, int(req.GetAfter()), 0)
	out := &protocol.Chat{Supported: true, Conversation: "c", Start: int64(start), Digest: uint64(len(l.texts))}
	if req.GetSeen() == out.Digest && req.GetSeen() > 0 {
		return &protocol.Chat{Digest: out.Digest, Unchanged: true}
	}
	for i, text := range l.texts[start:end] {
		out.Messages = append(out.Messages, &protocol.ChatMessage{Role: "assistant", Text: text, At: int64(start + i + 1)})
	}
	return out
}

// searchProbe shows the sidebar in a window, with chats of logs.
func searchProbe(t *testing.T, plugins int, logs map[string]*chatLog) (*model, *ggui.WindowProbe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	var infos []*protocol.SessionInfo
	for id := range logs {
		infos = append(infos, &protocol.SessionInfo{Id: id, Project: "/w/x", Agent: "claude", Name: "Chat " + id, Caps: protocol.CapChat, State: protocol.StateRunning})
	}
	signal.Set(m.sessions.Sessions, infos)
	m.chatSearch.read = func(_ context.Context, req *protocol.ReadChat, done func(*protocol.Chat, error)) {
		m.post(func() { done(logs[req.GetSessionId()].read(req), nil) })
	}
	var list []*protocol.PluginInfo
	for i := range plugins {
		list = append(list, sidebarPlugin(fmt.Sprintf("p%d", i), fmt.Sprintf("Page %d", i)))
	}
	m.setPlugins(list)
	w := ggui.NewWindowProbe(func() ggui.Widget { return sidebar(m) }, ggui.Sz(300, 900))
	t.Cleanup(w.Close)
	m.post = w.Window().Post
	w.Run(16*time.Millisecond, 5)
	return m, w
}

func gesture(w *ggui.WindowProbe, at ggui.Point, steps ...ggui.Point) {
	phase := ggui.ScrollPhaseBegan
	for _, d := range steps {
		w.TrackpadGesture(at, d, phase)
		phase = ggui.ScrollPhaseChanged
		w.Step(16 * time.Millisecond)
	}
	w.TrackpadGesture(at, ggui.Point{}, ggui.ScrollPhaseEnded)
	for range 40 {
		w.Step(16 * time.Millisecond)
	}
}

func overPages(t *testing.T, w *ggui.WindowProbe) ggui.Point {
	t.Helper()
	f, ok := w.Find(T("Needs you"))
	if !ok {
		t.Fatal("no pages")
	}
	return f.Rect.Center()
}

// Two fingers down over the pages open the search, ready to type in, and
// up over it or Escape puts it away. Other scrolls do not.
func TestPullingDownOpensTheSearch(t *testing.T) {
	down := []ggui.Point{{Y: 10}, {Y: 20}, {Y: 25}}
	for name, c := range map[string]struct {
		plugins int
		steps   []ggui.Point
		open    bool
	}{
		"down":               {2, down, true},
		"down, pages scroll": {9, down, true},
		"one slow frame":     {2, []ggui.Point{{Y: 60}}, true},
		"short":              {2, []ggui.Point{{Y: 8}, {Y: 8}}, false},
		"and back":           {2, []ggui.Point{{Y: 20}, {Y: 30}, {Y: -45}}, false},
		"up":                 {2, []ggui.Point{{Y: -20}, {Y: -40}}, false},
		"across":             {2, []ggui.Point{{X: 40, Y: 6}, {X: 60, Y: 20}, {X: 60, Y: 30}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, w := searchProbe(t, c.plugins, nil)
			at := overPages(t, w)
			gesture(w, at, c.steps...)
			if got := signal.Peek(m.chatSearch.open); got != c.open {
				t.Fatalf("open %v", got)
			}
			if !c.open {
				if got := overPages(t, w); got != at {
					t.Fatalf("the pages rest at %v, not %v", got, at)
				}
				return
			}
			w.Text("word")
			w.Run(16*time.Millisecond, 5)
			if got := signal.Peek(m.chatSearch.query); got != "word" {
				t.Fatalf("typed %q", got)
			}
			if name == "down" {
				w.Key("escape")
				w.Run(16*time.Millisecond, 40)
			} else {
				f, _ := w.Find(T("Search chats"))
				gesture(w, f.Rect.Center(), ggui.Pt(0, -15), ggui.Pt(0, -30))
			}
			if signal.Peek(m.chatSearch.open) || signal.Peek(m.chatSearch.query) != "" {
				t.Fatal("the search is still there")
			}
			if got := overPages(t, w); got != at {
				t.Fatalf("the pages came back at %v, not %v", got, at)
			}
		})
	}
}

// The pages stay under the open field, and work, until something is typed;
// cleared, they are back.
func TestPagesStayUnderTheSearchUntilTyping(t *testing.T) {
	m, w := searchProbe(t, 2, map[string]*chatLog{"a": {page: 2, texts: []string{"The pelican lands"}}})
	at := overPages(t, w)
	gesture(w, at, ggui.Pt(0, 30), ggui.Pt(0, 40))
	field, ok := w.Find(T("Search chats"))
	if !ok || !signal.Peek(m.chatSearch.open) {
		t.Fatal("the search is not open")
	}
	under := overPages(t, w)
	if under.Y <= at.Y || under.Y <= field.Rect.Origin.Y+field.Rect.Size.H {
		t.Fatalf("the pages are at %v, from %v, with the field at %v", under, at, field.Rect)
	}
	w.Text("pelican")
	w.Run(16*time.Millisecond, 40)
	if _, ok := w.Find(T("Needs you")); ok {
		t.Fatal("the pages show through what is found")
	}
	for range len("pelican") {
		w.Key("backspace")
	}
	w.Run(16*time.Millisecond, 40)
	if got := overPages(t, w); got != under {
		t.Fatalf("the pages came back at %v, not %v", got, under)
	}
	page, ok := w.Find("Page 1")
	if !ok {
		t.Fatal("no page to open")
	}
	was := signal.Peek(m.chrome.SidebarPage)
	w.Click(page.Rect.Center())
	w.Run(16*time.Millisecond, 5)
	if got := signal.Peek(m.chrome.SidebarPage); got == was {
		t.Fatalf("the page under the field does not open: %v", got)
	}
}

// Pages scrolled down scroll back up first, and the agents below are no
// place to pull from.
func TestPullStartsAtTheTopOfThePages(t *testing.T) {
	m, w := searchProbe(t, 9, nil)
	at := overPages(t, w)
	gesture(w, at, ggui.Pt(0, -30), ggui.Pt(0, -30))
	if m.chrome.menuScroll.Offset() == 0 {
		t.Fatal("the pages do not scroll")
	}
	gesture(w, at, ggui.Pt(0, 40), ggui.Pt(0, 60))
	if signal.Peek(m.chatSearch.open) {
		t.Fatal("scrolling the pages back opened the search")
	}
	gesture(w, ggui.Pt(150, 700), ggui.Pt(0, 40), ggui.Pt(0, 60))
	if signal.Peek(m.chatSearch.open) {
		t.Fatal("a scroll over the agents opened the search")
	}
	gesture(w, at, ggui.Pt(0, 40), ggui.Pt(0, 60))
	if !signal.Peek(m.chatSearch.open) {
		t.Fatal("at their top the pages do not pull")
	}
}

// Two fingers up over the pages, where the search was pulled from, put it
// away; over what is found, or the agents below, they do not.
func TestSwipeUpOverThePagesClosesTheSearch(t *testing.T) {
	up := []ggui.Point{{Y: -15}, {Y: -30}}
	for _, plugins := range []int{2, 9} {
		m, w := searchProbe(t, plugins, nil)
		at := overPages(t, w)
		gesture(w, at, ggui.Pt(0, 30), ggui.Pt(0, 40))
		gesture(w, ggui.Pt(150, 700), up...)
		if !signal.Peek(m.chatSearch.open) {
			t.Fatal("a scroll over the agents closed the search")
		}
		w.Text("word")
		w.Run(16*time.Millisecond, 40)
		gesture(w, at.Add(ggui.Pt(0, 60)), up...)
		if !signal.Peek(m.chatSearch.open) {
			t.Fatal("a scroll over what is found closed the search")
		}
		for range len("word") {
			w.Key("backspace")
		}
		w.Run(16*time.Millisecond, 40)
		gesture(w, overPages(t, w), up...)
		if signal.Peek(m.chatSearch.open) {
			t.Fatalf("with %d plugins the search is still there", plugins)
		}
		if got := overPages(t, w); got != at {
			t.Fatalf("the pages came back at %v, not %v", got, at)
		}
	}
}

// A gentle swipe up (< swipeSlop first step) over scrollable pages closes the
// search without stranding the pages off top, and swiping up over scrolled
// pages (mid-way or at the foot) also puts the search away.
func TestGentleSwipeUpReopensInOnePullAndClosesWhenScrolled(t *testing.T) {
	m, w := searchProbe(t, 9, nil)
	at := overPages(t, w)
	gesture(w, at, ggui.Pt(0, 30), ggui.Pt(0, 40))
	if !signal.Peek(m.chatSearch.open) {
		t.Fatal("initial pull did not open search")
	}
	openAt := overPages(t, w)
	gesture(w, openAt, ggui.Pt(0, -2), ggui.Pt(0, -20), ggui.Pt(0, -30))
	if signal.Peek(m.chatSearch.open) {
		t.Fatal("gentle swipe up did not close search")
	}
	if off := m.chrome.menuScroll.Offset(); off != 0 {
		t.Fatalf("pages left scrolled at %.2f after gentle swipe up", off)
	}
	gesture(w, overPages(t, w), ggui.Pt(0, 30), ggui.Pt(0, 40))
	if !signal.Peek(m.chatSearch.open) {
		t.Fatal("next pull down did not reopen search after gentle swipe up")
	}

	// Scroll mid-way and to the foot of the pages: swiping up over the visible
	// pages still closes the search.
	maxOff := m.chrome.menuScroll.MaxOffset()
	if maxOff <= 0 {
		t.Fatal("pages did not become scrollable")
	}
	for _, tc := range []struct {
		name string
		off  float64
	}{
		{"midway", maxOff / 2},
		{"bottom", maxOff},
	} {
		if !signal.Peek(m.chatSearch.open) {
			m.chatSearch.show()
			w.Run(16*time.Millisecond, 40)
		}
		m.chrome.menuScroll.JumpTo(tc.off)
		w.Run(16*time.Millisecond, 5)
		gesture(w, openAt, ggui.Pt(0, -15), ggui.Pt(0, -30))
		if signal.Peek(m.chatSearch.open) {
			t.Fatalf("swipe up at %s (offset %.1f/%.1f) did not close search", tc.name, tc.off, maxOff)
		}
	}
}

// Typing finds the word in every chat, however far back, and Enter goes to
// the message picked.
func TestSearchFindsAWordInEveryChat(t *testing.T) {
	old := &chatLog{page: 2, texts: []string{"The Pelican\nlands", "b", "c", "d", "e", "f", "g"}}
	m, w := searchProbe(t, 2, map[string]*chatLog{"old": old, "none": {page: 2, texts: []string{"a", "b", "c"}}})
	gesture(w, overPages(t, w), ggui.Pt(0, 30), ggui.Pt(0, 40))
	w.Text("pelican")
	deadline := time.Now().Add(5 * time.Second)
	view := func() chatSearchView { return signal.Peek(m.chatSearch.view) }
	for view().Query != "pelican" || view().Reading || len(view().Found) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("found %+v", view())
		}
		w.Step(16 * time.Millisecond)
	}
	if f := view().Found; len(f) != 1 || f[0].ID != "old" || f[0].Count != 1 {
		t.Fatalf("found %+v", f)
	}
	w.Run(16*time.Millisecond, 3)
	if _, ok := w.Find("The Pelican lands"); !ok {
		t.Fatal("the message is not listed")
	}
	w.Key("down")
	w.Step(16 * time.Millisecond)
	w.Key("enter")
	w.Step(16 * time.Millisecond)
	if signal.Peek(m.chatSearch.open) || m.layout.peekActiveTab() != "old" {
		t.Fatalf("shows %q", m.layout.peekActiveTab())
	}
	if seek := signal.Peek(m.chatState("old").seek); seek.Needle != "pelican" || seek.Words.Text != old.texts[0] {
		t.Fatalf("goes to %+v", seek)
	}
}

// However a log grows between reads that stop partway, what is searched is
// each message once, in order.
func TestSearchedChatHoldsTheLogOnce(t *testing.T) {
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 1))
		log := chatLog{page: 1 + r.IntN(4)}
		var c searchedChat
		for range 6 {
			for range r.IntN(9) {
				log.texts = append(log.texts, fmt.Sprint(len(log.texts)))
			}
			if got := log.read(&protocol.ReadChat{Seen: c.digest}); !got.GetUnchanged() {
				c.takeLatest(got)
			}
			for steps := r.IntN(12); steps > 0 && !c.complete(); steps-- {
				if !c.takeOlder(log.read(&protocol.ReadChat{Before: c.cursor, After: c.wholeEnd})) {
					t.Fatalf("seed %d: stuck at %d", seed, c.cursor)
				}
			}
		}
		for !c.complete() {
			c.takeOlder(log.read(&protocol.ReadChat{Before: c.cursor, After: c.wholeEnd}))
		}
		var got []string
		for _, page := range slices.Backward(c.pages()) {
			for _, w := range page {
				got = append(got, w.Text)
			}
		}
		if !slices.Equal(got, log.texts) {
			t.Fatalf("seed %d: %v, want %v", seed, got, log.texts)
		}
	}
}

func FuzzFoundSnippet(f *testing.F) {
	f.Add("one two three", "two")
	f.Add(strings.Repeat("긴 문장 ", 40)+"İstanbul\n\nx", "istanbul")
	f.Fuzz(func(t *testing.T, text, needle string) {
		s := foundSnippet(text, needle)
		if strings.ContainsAny(s.String(), "\n\r\t") {
			t.Fatalf("more than a line: %q", s)
		}
		if lo, _ := indexFold(text, needle, 0); lo >= 0 && strings.TrimSpace(needle) != "" && strings.TrimSpace(s.match) == "" {
			t.Fatalf("no match in %q", s)
		}
	})
}

// A chat opened at a message found reads back to it, and scrolls there.
func TestChatGoesToTheMessageFound(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Project: "/w/x", Agent: "claude", Caps: protocol.CapChat}})
	log := chatLog{page: 60}
	for i := range 120 {
		log.texts = append(log.texts, fmt.Sprintf("message number %d.", i))
	}
	state := m.chatState("s")
	latest := log.read(&protocol.ReadChat{})
	signal.Set(state.result, chatResult{Chat: latest, Loaded: true})
	var find *chatFinder
	var scroll *widget.ScrollController
	w := ggui.NewWindowProbe(func() ggui.Widget {
		return ggui.Component(func(ggui.Build) ggui.Widget {
			_, turns := conversationTurns(state, false)
			scroll = &widget.ScrollController{}
			find = &chatFinder{turns: turns, scroll: scroll, marks: map[string]rowMark{}}
			_, feed := chatFeed(m, "s", state, turns, widget.EmptyBox(), nil, find)
			followSeek(m, "s", state, find, nil)
			return widget.Stack(feed, surface.Widget(&afterPaint{fn: find.painted})).Expand()
		})
	}, ggui.Sz(700, 500))
	t.Cleanup(w.Close)
	m.post = w.Window().Post
	hit := chatWords{Role: "assistant", Text: log.texts[7], At: 8, Start: 0}
	signal.Set(state.seek, chatSeek{Words: hit, Needle: "number 7", Until: time.Now().Add(time.Minute)})
	w.Run(16*time.Millisecond, 5)
	if signal.Peek(state.seek) == (chatSeek{}) {
		t.Fatal("gave up before the message was read")
	}
	older := log.read(&protocol.ReadChat{Before: latest.GetStart()})
	signal.Set(state.older, chatPages{Messages: older.GetMessages(), Start: older.GetStart(), End: latest.GetStart()})
	for range 60 {
		w.Step(16 * time.Millisecond)
	}
	if signal.Peek(state.seek) != (chatSeek{}) || find.pending != nil {
		t.Fatalf("still seeking %+v, %+v", signal.Peek(state.seek), find.pending)
	}
	turn := chatMatches(signal.Peek(find.turns), "number 7.")[0].key
	if at := find.marks[turn]; at.serial != find.serial-1 || at.at.Origin.Y < 0 || at.at.Origin.Y > 450 {
		t.Fatalf("the message is at %+v in paint %d", at, find.serial-1)
	}
	if got := find.area.SelectedText(); got != "number 7" {
		t.Fatalf("marked %q", got)
	}
}

// A message found is gone to from the latest too, where the feed would keep
// the reader, whatever the turns' heights turn out to be.
func TestMessageFoundIsNotLeftForTheLatest(t *testing.T) {
	for seed := range int64(25) {
		for _, first := range []bool{true, false} {
			c := newFollowedChat(t, seed)
			c.msgs[20] = &protocol.ChatMessage{Role: "assistant", Text: "Here the pelican lands."}
			c.grow(1)
			scroll := &widget.ScrollController{}
			var find *chatFinder
			w := ggui.NewWindowProbe(func() ggui.Widget {
				return ggui.Component(func(ggui.Build) ggui.Widget {
					_, turns := conversationTurns(c.state, false)
					find = &chatFinder{turns: turns, scroll: scroll, marks: map[string]rowMark{}}
					_, feed := chatFeed(c.m, "s", c.state, turns, widget.EmptyBox(), nil, find)
					followSeek(c.m, "s", c.state, find, nil)
					return widget.Stack(feed, surface.Widget(&afterPaint{fn: find.painted})).Expand()
				})
			}, ggui.Sz(700, 500))
			c.m.post = w.Window().Post
			run := func(n int) {
				for range n {
					w.Step(16 * time.Millisecond)
				}
			}
			if !first {
				run(30)
			}
			signal.Set(c.state.seek, chatSeek{Words: chatWords{Role: "assistant", Text: c.msgs[20].GetText()}, Needle: "pelican", Until: time.Now().Add(time.Minute)})
			run(3)
			c.grow(2) // the agent goes on meanwhile
			run(40)
			at := find.marks[chatMatches(signal.Peek(find.turns), "pelican")[0].key]
			if at.serial != find.serial-1 || at.at.Origin.Y < -5 || at.at.Origin.Y > 470 || find.area.SelectedText() != "pelican" {
				t.Errorf("seed %d, on opening %v: at %+v in paint %d, marked %q, %v of %v", seed, first, at, find.serial-1, find.area.SelectedText(), scroll.Offset(), scroll.MaxOffset())
			}
			w.Close()
		}
	}
}

// heldSearch is a search of chats a, b, c… of the model it returns, which has
// no window: what is posted waits in posts, and reads wait in reads.
type heldRead struct {
	ctx  context.Context
	req  *protocol.ReadChat
	done func(*protocol.Chat, error)
}

type heldSearch struct {
	*chatSearch
	posts chan func()
	reads []heldRead
}

func newHeldSearch(t *testing.T, chats int) *heldSearch {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	s := &heldSearch{chatSearch: m.chatSearch, posts: make(chan func(), 100)}
	m.post = func(fn func()) { s.posts <- fn }
	var infos []*protocol.SessionInfo
	for i := range chats {
		id := string(rune('a' + i))
		infos = append(infos, &protocol.SessionInfo{Id: id, Project: "/w/" + id, Agent: "claude", Name: "Chat " + id, Caps: protocol.CapChat, State: protocol.StateRunning})
	}
	signal.Set(m.sessions.Sessions, infos)
	s.read = func(ctx context.Context, req *protocol.ReadChat, done func(*protocol.Chat, error)) {
		s.reads = append(s.reads, heldRead{ctx, req, done})
	}
	return s
}

func (s *heldSearch) typeIn(query string) {
	signal.Set(s.query, query)
	s.changed()
}

// posted is the next function posted, not run yet.
func (s *heldSearch) posted(t *testing.T) func() {
	t.Helper()
	select {
	case fn := <-s.posts:
		return fn
	case <-time.After(10 * time.Second):
		t.Fatal("nothing posted")
		return nil
	}
}

// settle runs searches until none is under way.
func (s *heldSearch) settle(t *testing.T) {
	t.Helper()
	for s.stop != nil {
		s.posted(t)()
	}
}

// answer replies to the read out longest.
func (s *heldSearch) answer(chat *protocol.Chat, err error) heldRead {
	r := s.reads[0]
	s.reads = s.reads[1:]
	r.done(chat, err)
	return r
}

func saying(conversation string, start int64, texts ...string) *protocol.Chat {
	out := &protocol.Chat{Supported: true, Conversation: conversation, Start: start, Digest: uint64(start) + 1}
	for i, text := range texts {
		out.Messages = append(out.Messages, &protocol.ChatMessage{Role: "assistant", Text: text, At: start + int64(i) + 1})
	}
	return out
}

// A search done just as new words are typed leaves the one for those alone,
// and Enter meanwhile opens nothing found for the old words.
func TestSearchOvertakenIsLetGo(t *testing.T) {
	s := newHeldSearch(t, 2)
	s.show()
	s.typeIn("chat a")
	overtaken := s.posted(t)
	s.typeIn("chat b")
	overtaken()
	if s.stop == nil {
		t.Fatal("the search under way was stopped")
	}
	if v := signal.Peek(s.view); v.Query == "chat a" {
		t.Fatalf("shows %+v", v)
	}
	s.settle(t)
	if v := signal.Peek(s.view); v.Query != "chat b" || len(v.Found) != 1 || v.Found[0].ID != "b" {
		t.Fatalf("shows %+v", v)
	}
	s.typeIn("chat a")
	s.key(ggui.KeyEvent{Key: ggui.KeyEnter})
	if !signal.Peek(s.open) || s.m.layout.peekActiveTab() == "b" {
		t.Fatal("Enter opened what was found for other words")
	}
	s.settle(t)
	s.key(ggui.KeyEvent{Key: ggui.KeyEnter})
	if signal.Peek(s.open) || s.m.layout.peekActiveTab() != "a" {
		t.Fatalf("Enter shows %q", s.m.layout.peekActiveTab())
	}
}

// Nothing is read before something is typed; then every chat's latest
// messages come before any chat's older ones, a few reads at a time.
func TestSearchReadsTheLatestOfEveryChatFirst(t *testing.T) {
	s := newHeldSearch(t, 6)
	s.show()
	if len(s.reads) > 0 {
		t.Fatal("reads before anything is typed")
	}
	s.typeIn("x")
	var order []string
	for len(s.reads) > 0 {
		if len(s.reads) > chatSearchReads {
			t.Fatalf("%d reads at a time", len(s.reads))
		}
		req := s.reads[0].req
		start := int64(20)
		if req.GetBefore() > 0 {
			start = req.GetBefore() - 10
		}
		order = append(order, fmt.Sprint(req.GetSessionId(), start))
		s.answer(saying("c", start, "x"), nil)
	}
	want := strings.Fields("a20 b20 c20 d20 e20 f20 a10 b10 c10 d10 e10 f10 a0 b0 c0 d0 e0 f0")
	if !slices.Equal(order, want) {
		t.Fatalf("read %v, want %v", order, want)
	}
	s.settle(t)
	if v := signal.Peek(s.view); v.Reading || v.Unread || len(v.Found) != 6 || v.Found[0].Count != 3 {
		t.Fatalf("shows %+v", v)
	}
}

// Closing the search calls its reads off, and what still comes of them is let
// go; the daemon left takes what was read with it.
func TestSearchClosedLetsGoOfItsReads(t *testing.T) {
	for name, end := range map[string]func(*heldSearch){
		"closed":      func(s *heldSearch) { s.hide() },
		"daemon left": func(s *heldSearch) { s.m.leaveWorkspace() },
	} {
		t.Run(name, func(t *testing.T) {
			s := newHeldSearch(t, 5)
			s.show()
			s.typeIn("x")
			s.answer(saying("c", 0, "x"), nil)
			old := s.reads
			end(s)
			if signal.Peek(s.open) || signal.Peek(s.view).Query != "" {
				t.Fatal("the search is still there")
			}
			if kept := len(s.chats) > 0; kept != (name == "closed") {
				t.Fatalf("kept %v", s.chats)
			}
			s.reads = nil
			s.show()
			s.typeIn("x")
			for _, r := range old {
				if r.ctx.Err() == nil {
					t.Fatal("a read goes on")
				}
				r.done(saying("c", 0, "of the old one"), nil)
			}
			if s.reading != chatSearchReads || len(s.reads) != chatSearchReads {
				t.Fatalf("%d reads out, %d counted", len(s.reads), s.reading)
			}
			for id, chat := range s.chats {
				if slices.ContainsFunc(chat.latest, func(w chatWords) bool { return w.Text == "of the old one" }) {
					t.Fatalf("%s took a reply to a read called off", id)
				}
			}
		})
	}
}

// A chat gone since it was found is not gone to.
func TestSearchDoesNotOpenAChatGone(t *testing.T) {
	s := newHeldSearch(t, 1)
	s.show()
	s.typeIn("chat")
	s.settle(t)
	signal.Set(s.m.sessions.Sessions, nil)
	s.key(ggui.KeyEvent{Key: ggui.KeyEnter})
	if !signal.Peek(s.open) || s.m.layout.peekActiveTab() == "a" {
		t.Fatal("went to a session that is gone")
	}
	s.settle(t)
	if v := signal.Peek(s.view); len(v.Found) > 0 {
		t.Fatalf("still lists %+v", v.Found)
	}
}

// Chats that could not be read are owned up to, not passed off as holding
// nothing.
func TestSearchSaysWhatItCouldNotRead(t *testing.T) {
	s := newHeldSearch(t, 2)
	s.show()
	s.typeIn("pelican")
	s.answer(nil, errors.New("timed out"))
	s.answer(saying("c", 0, "a pelican"), nil)
	s.settle(t)
	if v := signal.Peek(s.view); !v.Unread || v.Reading || len(v.Found) != 1 {
		t.Fatalf("shows %+v", v)
	}
}

// A session that begins another conversation while its log is read back is
// read from the new one's latest, the two not mixed.
func TestSearchFollowsAConversationReplaced(t *testing.T) {
	s := newHeldSearch(t, 1)
	s.show()
	s.typeIn("x")
	s.answer(saying("old", 20, "old x"), nil)
	s.answer(saying("new", 10, "new x"), nil)
	if r := s.reads[0].req; r.GetBefore() != 0 || r.GetSeen() != 0 {
		t.Fatalf("asks for %v", r)
	}
	s.answer(saying("new", 10, "new y"), nil)
	s.answer(saying("new", 0, "new x"), nil)
	var got []string
	for _, page := range s.chats["a"].pages() {
		for _, w := range page {
			got = append(got, w.Text)
		}
	}
	if want := []string{"new y", "new x"}; !slices.Equal(got, want) || len(s.reads) > 0 {
		t.Fatalf("holds %v, want %v", got, want)
	}
}

// Going to a message found in another project leaves the keyboard for the
// pane it is shown in.
func TestFoundChatTakesTheKeys(t *testing.T) {
	s := newHeldSearch(t, 2)
	s.m.selectSession("a")
	was := s.m.ws.layoutKey
	s.show()
	s.openChat("b", &chatWords{Role: "assistant", Text: "x"}, "x")
	if s.m.ws.layoutKey == was {
		t.Fatal("both chats are in one layout")
	}
	if want := (paneRef{Key: s.m.ws.layoutKey, GroupID: s.m.layout.peekFocusGroup()}); s.m.layout.pendingPaneFocus != want {
		t.Fatalf("the keys go to %+v, want %+v", s.m.layout.pendingPaneFocus, want)
	}
}

// However the results change, the row picked stays the one picked while it is
// there, and there is always one to go on from.
func TestPickedRowStaysPicked(t *testing.T) {
	for seed := range uint64(500) {
		r := rand.New(rand.NewPCG(seed, 2))
		var found []chatFound
		for i := range 1 + r.IntN(5) {
			f := chatFound{ID: string(rune('a' + i)), InTitle: true}
			for range r.IntN(7) {
				// Few texts and no times: messages just alike.
				f.Hits = append(f.Hits, chatWords{Role: "user", Text: fmt.Sprint(r.IntN(3)), Start: r.Int64()})
			}
			f.Count = len(f.Hits)
			found = append(found, f)
		}
		unfolded := pick(r.IntN(2) == 0, "a", "")
		rows := chatRows(found, unfolded)
		for i, row := range rows {
			if at := chatRowAt(rows, row.key); at != i {
				t.Fatalf("seed %d: row %d is taken for row %d", seed, i, at)
			}
		}
		picked := rows[r.IntN(len(rows))]
		// Read again, the messages are of other reads.
		for i := range found {
			for j := range found[i].Hits {
				found[i].Hits[j].Start++
			}
		}
		r.Shuffle(len(found), func(i, j int) { found[i], found[j] = found[j], found[i] })
		if rows = chatRows(found, unfolded); rows[chatRowAt(rows, picked.key)].key != picked.key {
			t.Fatalf("seed %d: %+v is lost", seed, picked.key)
		}
		found = found[:r.IntN(len(found)+1)]
		if rows = chatRows(found, ""); len(rows) > 0 {
			at := rows[chatRowAt(rows, picked.key)]
			if slices.ContainsFunc(rows, func(r chatRow) bool { return r.chat.ID == picked.chat.ID }) && at.chat.ID != picked.chat.ID {
				t.Fatalf("seed %d: left %s for %s", seed, picked.chat.ID, at.chat.ID)
			}
		}
	}
}

// Unfolding a chat from its row goes on from the first message it brings out.
func TestUnfoldingPicksTheNextMessage(t *testing.T) {
	s := newHeldSearch(t, 1)
	s.show()
	s.typeIn("x")
	s.answer(saying("c", 0, "x0", "x1", "x2", "x3", "x4"), nil)
	s.settle(t)
	for range chatSearchShown + 5 { // no further than the last row
		s.key(ggui.KeyEvent{Key: ggui.KeyArrowDown})
	}
	s.key(ggui.KeyEvent{Key: ggui.KeyEnter})
	if got := signal.Peek(s.picked).Words.Text; got != "x1" || signal.Peek(s.unfolded) != "a" {
		t.Fatalf("picked %q", got)
	}
}

// A message is known by its ID where there is one, and is gone to only while
// the search for it still stands.
func TestSeekOfAMessage(t *testing.T) {
	words := chatWords{Role: "user", Text: "go on", ID: "2"}
	for _, c := range []struct {
		msg  *protocol.ChatMessage
		want bool
	}{
		{&protocol.ChatMessage{Role: "user", Text: "go on", Id: "2"}, true},
		{&protocol.ChatMessage{Role: "user", Text: "go on", Id: "1"}, false},
		{&protocol.ChatMessage{Role: "user", Text: "go on"}, true},
		{&protocol.ChatMessage{Role: "user", Text: "go on", At: 5}, false},
		{&protocol.ChatMessage{Role: "assistant", Text: "go on", Id: "2"}, false},
	} {
		if got := words.is(c.msg); got != c.want {
			t.Errorf("%v: %v", c.msg, got)
		}
	}

	s := newHeldSearch(t, 1)
	state := s.m.chatState("a")
	turns := ggui.State([]chatTurnItem{{Key: "k", Messages: []*protocol.ChatMessage{{Role: "user", Text: "go on", Id: "2"}}}})
	for _, late := range []bool{true, false} {
		find := &chatFinder{turns: turns, scroll: &widget.ScrollController{}, marks: map[string]rowMark{}}
		signal.Set(state.seek, chatSeek{Words: words, Needle: "go", Until: time.Now().Add(pick(late, -time.Second, time.Minute))})
		s.m.seekMessage("a", state, find)
		if signal.Peek(state.seek) != (chatSeek{}) || (find.pending == nil) != late {
			t.Errorf("late %v: goes to %+v", late, find.pending)
		}
	}
}

// Without a trackpad the shortcut and the command palette open the search,
// the sidebar hidden or not, ready to type in; Escape gives the keyboard to the
// pane. The shortcut is pressed in a text box, as off macOS a terminal keeps it.
func TestSearchOpensByKeyAndPalette(t *testing.T) {
	for name, open := range map[string]func(*model, *ggui.Probe){
		"key": func(_ *model, p *ggui.Probe) {
			focusBox(p)
			p.Key("cmd+shift+k")
		},
		"key, sidebar hidden": func(m *model, p *ggui.Probe) {
			signal.Set(m.chrome.SidebarOpen, false)
			probeFrames(p, 30)
			focusBox(p)
			p.Key("cmd+shift+k")
		},
		"palette": func(m *model, p *ggui.Probe) {
			m.openPalette()
			probeFrames(p, 30)
			p.Text("Search chats")
			probeFrames(p, 3)
			p.Key("enter")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, p, s1, _ := panelBoxProbe(t)
			m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
			probeFrames(p, 3)
			open(m, p)
			probeFrames(p, 30)
			p.Text("pelican")
			probeFrames(p, 30)
			if got := signal.Peek(m.chatSearch.query); got != "pelican" || s1.typed() != "" {
				t.Fatalf("the search holds %q, the terminal was sent %q", got, s1.typed())
			}
			p.Key("escape")
			probeFrames(p, 30)
			p.Text("ls")
			probeFrames(p, 3)
			if signal.Peek(m.chatSearch.open) || s1.typed() != "ls" {
				t.Fatalf("the terminal was sent %q after the search closed", s1.typed())
			}
		})
	}
}

// Clicking Cancel moves focus onto the button before closing, yet still hands
// the keyboard back to the pane.
func TestSearchCancelClickRestoresPaneFocus(t *testing.T) {
	m, p, s1, _ := panelBoxProbe(t)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	probeFrames(p, 3)
	m.openChatSearch()
	for range 30 {
		p.Advance(16 * time.Millisecond)
		p.Frame()
	}
	p.Text("pelican")
	probeFrames(p, 5)
	btn, ok := p.Find(T("Cancel"))
	if !ok {
		t.Fatal("Cancel button not found")
	}
	p.Click(btn.Rect.Center())
	for range 30 {
		p.Advance(16 * time.Millisecond)
		p.Frame()
	}
	p.Text("ls")
	probeFrames(p, 3)
	if signal.Peek(m.chatSearch.open) || s1.typed() != "ls" {
		t.Fatalf("open=%v, terminal typed %q, want ls", signal.Peek(m.chatSearch.open), s1.typed())
	}
}

// Navigating back up to row 0 reveals it, narrowing a query resets scroll to
// the top, and streaming result updates do not snap a manual scroll back.
func TestSearchScrollResetAndRowZeroReveal(t *testing.T) {
	logs := map[string]*chatLog{}
	for i := range 24 {
		id := fmt.Sprintf("c%02d", i)
		msg := "hello world"
		if i < 2 {
			msg = "helloz match"
		}
		logs[id] = &chatLog{page: 2, texts: []string{msg}}
	}
	m, w := searchProbe(t, 2, logs)
	m.openChatSearch()
	w.Run(16*time.Millisecond, 30)
	w.Text("hello")
	deadline := time.Now().Add(5 * time.Second)
	for {
		v := signal.Peek(m.chatSearch.view)
		if v.Query == "hello" && !v.Reading && len(v.Found) == 24 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for hello results: %+v", v)
		}
		w.Step(16 * time.Millisecond)
	}
	w.Run(16*time.Millisecond, 3)

	// Arrow down deep into the list so it scrolls.
	for range 30 {
		w.Key("down")
		w.Step(16 * time.Millisecond)
	}
	w.Run(16*time.Millisecond, 3)
	if off := m.chatSearch.scroll.Offset(); off <= 0 {
		t.Fatalf("expected positive scroll offset after moving down, got %v", off)
	}

	// Arrow all the way back up to row 0; row 0 must be revealed at the top.
	for range 30 {
		w.Key("up")
		w.Step(16 * time.Millisecond)
	}
	w.Run(16*time.Millisecond, 3)
	if off := m.chatSearch.scroll.Offset(); off > 1 {
		t.Fatalf("expected row 0 revealed near top after arrowing back up, got offset %v", off)
	}

	// Scroll down again, then simulate a streaming view update: scroll must stay.
	for range 30 {
		w.Key("down")
		w.Step(16 * time.Millisecond)
	}
	w.Run(16*time.Millisecond, 3)
	m.chatSearch.scroll.JumpTo(120)
	w.Run(16*time.Millisecond, 2)
	scrolled := m.chatSearch.scroll.Offset()
	v := signal.Peek(m.chatSearch.view)
	v.Reading = true
	signal.Set(m.chatSearch.view, v)
	w.Run(16*time.Millisecond, 3)
	if got := m.chatSearch.scroll.Offset(); got != scrolled {
		t.Fatalf("streaming update pulled scroll from %v to %v", scrolled, got)
	}

	// Narrow the query: scroll must reset to 0 so the newly selected row 0 is visible.
	w.Text("z")
	deadline = time.Now().Add(5 * time.Second)
	for {
		v := signal.Peek(m.chatSearch.view)
		if v.Query == "helloz" && !v.Reading && len(v.Found) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for helloz results: %+v", v)
		}
		w.Step(16 * time.Millisecond)
	}
	w.Run(16*time.Millisecond, 3)
	if off := m.chatSearch.scroll.Offset(); off != 0 {
		t.Fatalf("expected scroll offset 0 after narrowing query, got %v", off)
	}
}

// Clicking a row left over from an earlier query while the new query is in
// flight must not open that stale result.
func TestSearchIgnoresStaleRowClick(t *testing.T) {
	s := newHeldSearch(t, 1)
	s.show()
	s.typeIn("hello")
	s.answer(saying("c", 0, "hello world"), nil)
	s.settle(t)
	oldView := signal.Peek(s.view)
	rows := chatRows(oldView.Found, "")
	if len(rows) < 2 {
		t.Fatalf("expected hit row, got %+v", rows)
	}
	// Type a new query without letting the new view settle yet.
	signal.Set(s.query, "helloz")
	s.run(rows[1], oldView)
	if !signal.Peek(s.open) {
		t.Fatal("stale row click closed the search")
	}
	if seek := signal.Peek(s.m.chatState("a").seek); seek != (chatSeek{}) {
		t.Fatalf("stale row click set seek %+v", seek)
	}
}

// Sessions arriving after typing begins, and chats whose prior read failed,
// are queued on subsequent queries rather than staying permanently unread.
func TestSearchReadsNewAndRetriedSessions(t *testing.T) {
	s := newHeldSearch(t, 0)
	s.show()
	s.typeIn("pelican")
	if len(s.reads) != 0 {
		t.Fatalf("unexpected reads before sessions exist: %d", len(s.reads))
	}
	// Session "a" arrives and fails once.
	signal.Set(s.m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "a", Project: "/w/a", Agent: "claude", Caps: protocol.CapChat, State: protocol.StateRunning},
	})
	s.typeIn("pelicans")
	if len(s.reads) != 1 || s.reads[0].req.GetSessionId() != "a" {
		t.Fatalf("expected read for newly arrived session a, got %d", len(s.reads))
	}
	s.answer(nil, errors.New("boom"))
	s.settle(t)
	if !signal.Peek(s.view).Unread {
		t.Fatal("expected Unread after failure")
	}
	// Session "b" also arrives; clearing and retyping reads b and retries a.
	signal.Set(s.m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "a", Project: "/w/a", Agent: "claude", Caps: protocol.CapChat, State: protocol.StateRunning},
		{Id: "b", Project: "/w/b", Agent: "claude", Caps: protocol.CapChat, State: protocol.StateRunning},
	})
	s.typeIn("")
	s.typeIn("pelican")
	if len(s.reads) != 2 {
		t.Fatalf("expected 2 reads (retry a + new b), got %d", len(s.reads))
	}
	s.answer(saying("ca", 0, "a pelican"), nil)
	s.answer(saying("cb", 0, "b pelican"), nil)
	s.settle(t)
	if v := signal.Peek(s.view); v.Unread || len(v.Found) != 2 {
		t.Fatalf("expected both chats found with Unread=false, got %+v", v)
	}
}

// A seek targeted at one window/pane is ignored by another window showing the
// same chat, and leaving the workspace clears any pending seek.
func TestSeekScopedToTargetWindowAndClearedOnLeave(t *testing.T) {
	s := newHeldSearch(t, 1)
	state := s.m.chatState("a")
	words := chatWords{Role: "user", Text: "go on", ID: "2"}
	turns := ggui.State([]chatTurnItem{{Key: "k", Messages: []*protocol.ChatMessage{{Role: "user", Text: "go on", Id: "2"}}}})

	mainTarget := seekTarget{owner: "", pane: paneRef{Key: "all|project:a", GroupID: 1}, ready: true}
	spaceTarget := seekTarget{owner: "sp1", pane: paneRef{Key: "sp1|project:a", GroupID: 1}, ready: true}
	findMain := &chatFinder{turns: turns, scroll: &widget.ScrollController{}, marks: map[string]rowMark{}}
	findSpace := &chatFinder{turns: turns, scroll: &widget.ScrollController{}, marks: map[string]rowMark{}}

	signal.Set(state.seek, chatSeek{
		Words:  words,
		Needle: "go",
		Until:  time.Now().Add(time.Minute),
		Owner:  mainTarget.owner,
		Pane:   mainTarget.pane,
	})
	// Space window ticks first and must not steal or clear the main window's seek.
	s.m.seekMessageFor("a", state, findSpace, spaceTarget)
	if findSpace.pending != nil || signal.Peek(state.seek) == (chatSeek{}) {
		t.Fatalf("space window stole seek: pending=%+v seek=%+v", findSpace.pending, signal.Peek(state.seek))
	}
	// Main window consumes it.
	s.m.seekMessageFor("a", state, findMain, mainTarget)
	if findMain.pending == nil || signal.Peek(state.seek) != (chatSeek{}) {
		t.Fatalf("main window failed to consume seek: pending=%+v seek=%+v", findMain.pending, signal.Peek(state.seek))
	}

	// Leaving the workspace clears any pending seek.
	signal.Set(state.seek, chatSeek{Words: words, Needle: "go", Until: time.Now().Add(time.Minute)})
	s.m.leaveWorkspace()
	if got := signal.Peek(state.seek); got != (chatSeek{}) {
		t.Fatalf("leaveWorkspace left pending seek %+v", got)
	}
}
