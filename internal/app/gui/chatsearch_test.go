package gui

import (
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
	m.chatSearch.read = func(req *protocol.ReadChat, done func(*protocol.Chat, error)) {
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
		for _, w := range slices.Concat(c.whole, c.rest, c.latest) {
			got = append(got, w.Text)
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
			_, feed := chatFeed(m, "s", state, turns, widget.EmptyBox(), find)
			followSeek(m, "s", state, find)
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
					_, feed := chatFeed(c.m, "s", c.state, turns, widget.EmptyBox(), find)
					followSeek(c.m, "s", c.state, find)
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
