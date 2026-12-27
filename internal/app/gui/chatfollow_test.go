package gui

import (
	"fmt"
	"math/rand"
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

// followedChat is a chat that grows by turns of random kinds and lengths.
type followedChat struct {
	m     *model
	state *chatState
	r     *rand.Rand
	msgs  []*protocol.ChatMessage
}

func newFollowedChat(t *testing.T, seed int64) *followedChat {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", State: protocol.StateRunning}})
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	c := &followedChat{m: m, state: state, r: rand.New(rand.NewSource(seed))}
	c.grow(80)
	return c
}

func (c *followedChat) grow(n int) {
	for range n {
		i := len(c.msgs)
		msg := &protocol.ChatMessage{Role: "user", Text: fmt.Sprintf("turn %d", i)}
		switch c.r.Intn(3) {
		case 1:
			msg = &protocol.ChatMessage{Role: "assistant", Text: strings.Repeat(fmt.Sprintf("para %d words here.\n\n", i), 1+c.r.Intn(30))}
		case 2:
			msg = &protocol.ChatMessage{Role: "tool", Id: fmt.Sprint(i), Tool: "shell", Kind: protocol.ToolShell, Text: "ls"}
		}
		c.msgs = append(c.msgs, msg)
	}
	signal.Set(c.state.result, chatResult{Loaded: true, Chat: &protocol.Chat{
		Supported: true, Conversation: "c", Messages: append([]*protocol.ChatMessage(nil), c.msgs...),
	}})
}

// feed is the chat's feed, scrolled by scroll.
func (c *followedChat) feed(scroll *widget.ScrollController) ggui.Widget {
	_, turns := conversationTurns(c.state, false)
	_, feed := chatFeed(c.m, "s", c.state, turns, widget.EmptyBox(), scroll, nil)
	return feed
}

func behind(scroll *widget.ScrollController) float64 { return scroll.MaxOffset() - scroll.Offset() }

// A chat opened again after its agent went on shows the latest, and stays
// there as more comes, whatever the turns' heights turn out to be. Once left
// behind, the feed falls further back until the way to the latest shows.
func TestChatStaysAtTheLatest(t *testing.T) {
	// Seeds whose turns moved the window up by more than the feed's end.
	for _, seed := range []int64{20, 28} {
		c := newFollowedChat(t, seed)
		for visit := range 3 {
			p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(c.m, "s", 1) }, ggui.Sz(900, 700))
			for range c.r.Intn(3) {
				p.Frame()
			}
			c.grow(12)
			for step := range 5 {
				if step > 0 {
					c.grow(1 + c.r.Intn(3))
				}
				p.Settle(2 * time.Second)
				if b, ok := p.Semantics().Find(ggui.RoleButton, T("Latest")); ok && !b.Rect.Empty() {
					t.Errorf("seed %d, visit %d, step %d: left behind the latest", seed, visit, step)
				}
			}
			p.Close()
			c.grow(15)
		}
	}
}

// A reader who scrolled back is left there; on the way to the latest, more
// coming in does not leave them short of it.
func TestChatScrolledBack(t *testing.T) {
	c := newFollowedChat(t, 1)
	scroll := &widget.ScrollController{}
	p := ggui.ProbeBuilder(func() ggui.Widget { return c.feed(scroll) }, ggui.Sz(900, 700))
	defer p.Close()
	p.Settle(time.Second)
	p.ScrollPixels(ggui.Pt(450, 350), ggui.Pt(0, 300), ggui.Mods{})
	p.Settle(time.Second)
	if behind(scroll) < 200 {
		t.Fatalf("scrolled back %.1f", behind(scroll))
	}
	c.grow(6)
	p.Settle(time.Second)
	if behind(scroll) < 200 {
		t.Fatal("a reader who scrolled back was taken to the latest")
	}
	c.m.toLatest(c.state, scroll)
	p.Frame()
	if !scroll.Animating() {
		t.Fatal("not on the way to the latest")
	}
	c.grow(6)
	p.Settle(2 * time.Second)
	if d := behind(scroll); d > 0.5 {
		t.Fatalf("%.1f short of the latest", d)
	}
}

// A nudge up, as a finger resting on a trackpad gives, does not leave the
// latest: less than a row, the feed goes back to its last line by itself;
// more, it stays where it was put, and goes there as more comes in.
func TestNudgeStaysAtTheLatest(t *testing.T) {
	for _, px := range []float64{1, 30, 100} {
		c := newFollowedChat(t, 1)
		scroll := &widget.ScrollController{}
		p := ggui.NewWindowProbe(func() ggui.Widget { return c.feed(scroll) }, ggui.Sz(900, 700))
		settleChat(p)
		p.Trackpad(ggui.Pt(450, 300), ggui.Pt(0, px))
		settleChat(p)
		want := px
		if px < followSnap {
			want = 0
		}
		if d := behind(scroll); d < want-0.5 || d > want+0.5 {
			t.Errorf("nudged %.0f with nothing new: %.1f from the end", px, d)
		}
		for range 3 {
			c.grow(2)
			settleChat(p)
			if d := behind(scroll); d > 0.5 {
				t.Errorf("nudged %.0f: %.1f short of the latest", px, d)
			}
		}
		p.Close()
	}
}

// Scrolling up slowly as the agent writes gets away from the latest, and
// stays where it got to.
func TestSlowScrollLeavesTheLatest(t *testing.T) {
	c := newFollowedChat(t, 1)
	scroll := &widget.ScrollController{}
	p := ggui.NewWindowProbe(func() ggui.Widget { return c.feed(scroll) }, ggui.Sz(900, 700))
	defer p.Close()
	settleChat(p)
	from := scroll.Offset()
	for range 50 {
		p.Trackpad(ggui.Pt(450, 300), ggui.Pt(0, 4))
		c.grow(1)
		p.Step(20 * time.Millisecond)
	}
	if up := from - scroll.Offset(); up < 190 {
		t.Fatalf("scrolled up 200, moved %.0f", up)
	}
	at := scroll.Offset()
	c.grow(6)
	settleChat(p)
	if d := scroll.Offset() - at; d < -0.5 || d > 0.5 {
		t.Fatalf("moved %.1f after scrolling away", d)
	}
}

// A nudge is not taken back while the fingers rest on the trackpad.
func TestNudgeWaitsForTheFingers(t *testing.T) {
	c := newFollowedChat(t, 1)
	scroll := &widget.ScrollController{}
	p := ggui.NewWindowProbe(func() ggui.Widget { return c.feed(scroll) }, ggui.Sz(900, 700))
	defer p.Close()
	settleChat(p)
	at := ggui.Pt(450, 300)
	p.TrackpadGesture(at, ggui.Pt(0, 15), ggui.ScrollPhaseBegan)
	p.Step(20 * time.Millisecond)
	p.TrackpadGesture(at, ggui.Pt(0, 15), ggui.ScrollPhaseChanged)
	settleChat(p)
	if d := behind(scroll); d < 29.5 || d > 30.5 {
		t.Fatalf("%.1f from the end with the fingers resting 30 up", d)
	}
	p.TrackpadGesture(at, ggui.Point{}, ggui.ScrollPhaseEnded)
	settleChat(p)
	if d := behind(scroll); d > 0.5 {
		t.Fatalf("%.1f short of the latest once the fingers lifted", d)
	}
}

// A wheel turned slowly, a notch of 40 px at a time as on macOS, leaves the
// latest, whether or not the agent writes meanwhile; turned back to the end,
// the feed follows again.
func TestSlowWheelLeavesTheLatest(t *testing.T) {
	for _, writes := range []bool{false, true} {
		c := newFollowedChat(t, 1)
		scroll := &widget.ScrollController{}
		p := ggui.NewWindowProbe(func() ggui.Widget { return c.feed(scroll) }, ggui.Sz(900, 700))
		settleChat(p)
		from := scroll.Offset()
		for range 10 {
			p.Wheel(ggui.Pt(450, 300), ggui.Pt(0, 1), 40)
			settleChat(p)
			if writes {
				c.grow(1)
				settleChat(p)
			}
		}
		if up := from - scroll.Offset(); up < 399 || up > 401 {
			t.Errorf("writes=%v: 10 notches of 40 moved %.0f up", writes, up)
		}
		for range 400 {
			if behind(scroll) <= 0.5 {
				break
			}
			p.Wheel(ggui.Pt(450, 300), ggui.Pt(0, -3), 40)
			settleChat(p)
		}
		for range 3 {
			c.grow(2)
			settleChat(p)
			if d := behind(scroll); d > 0.5 {
				t.Errorf("writes=%v: %.1f short of the latest after coming back", writes, d)
			}
		}
		p.Close()
	}
}

// Slow discrete mouse-wheel notches (e.g. macOS 40px per notch, below
// followSnap) must not snap back to the bottom between notches.
func TestSlowMouseWheelLeavesTheLatest(t *testing.T) {
	c := newFollowedChat(t, 1)
	scroll := &widget.ScrollController{}
	p := ggui.NewWindowProbe(func() ggui.Widget { return c.feed(scroll) }, ggui.Sz(900, 700))
	defer p.Close()
	settleChat(p)
	for range 10 {
		p.Wheel(ggui.Pt(450, 300), ggui.Pt(0, 1), 40)
		p.Step(700 * time.Millisecond)
	}
	if d := behind(scroll); d < 300 {
		t.Fatalf("slow mouse-wheel notches stayed %.1f from end, want >= 300", d)
	}
}

// Explicit find navigation landing within followSnap of the end stays
// anchored after followPause and through new messages until the reader scrolls.
func TestFindNearEndDoesNotSnapAway(t *testing.T) {
	c := newFollowedChat(t, 1)
	scroll := &widget.ScrollController{}
	finder := &chatFinder{scroll: scroll, marks: map[string]rowMark{}}
	p := ggui.NewWindowProbe(func() ggui.Widget {
		_, turns := conversationTurns(c.state, false)
		_, feed := chatFeed(c.m, "s", c.state, turns, widget.EmptyBox(), scroll, finder)
		return c.m.themed(feed)
	}, ggui.Sz(900, 700))
	defer p.Close()
	settleChat(p)

	// Simulate find revealing a match 40px from the bottom (inside followSnap).
	finder.pinned = true
	scroll.JumpTo(scroll.MaxOffset() - 40)
	settleChat(p)
	if d := behind(scroll); d < 35 {
		t.Fatalf("find match near end snapped to %.1f from end, want ~40", d)
	}
	// New messages arriving should also leave the pinned find target in place.
	c.grow(2)
	settleChat(p)
	if d := behind(scroll); d < 35 {
		t.Fatalf("find match near end moved to %.1f from end after growth", d)
	}
	// Once the reader scrolls back to the end, normal following resumes.
	p.Trackpad(ggui.Pt(450, 300), ggui.Pt(0, -1000))
	settleChat(p)
	if d := behind(scroll); d > 0.5 {
		t.Fatalf("after scrolling to end: %.1f from end", d)
	}
}

// Coming back to the window takes a chat scrolled back to its latest
// message with the setting on, and leaves it with the setting off.
func TestReturnToLatestSetting(t *testing.T) {
	c := newFollowedChat(t, 1)
	scroll := &widget.ScrollController{}
	p := ggui.NewWindowProbe(func() ggui.Widget {
		returnToLatest(c.m, c.state, scroll)
		return c.feed(scroll)
	}, ggui.Sz(900, 700))
	defer p.Close()
	settle := func() {
		for range 60 {
			p.Step(20 * time.Millisecond)
		}
	}
	comeBack := func() {
		scroll.JumpTo(scroll.MaxOffset() - 500)
		settle()
		p.SetFocused(false)
		c.grow(4)
		settle()
		p.SetFocused(true)
		settle()
	}
	p.SetFocused(true)
	settle()
	comeBack()
	if behind(scroll) < 400 {
		t.Fatal("went to the latest with the setting off")
	}
	signal.Update(c.m.Prefs, func(p prefs) prefs { p.ReturnToLatest = true; return p })
	comeBack()
	if d := behind(scroll); d > 0.5 {
		t.Fatalf("%.1f short of the latest with the setting on", d)
	}
}

// scrollBack scrolls the chat p shows back by px.
func scrollBack(p *ggui.WindowProbe, px float64) {
	for range int(px / 100) {
		p.Trackpad(ggui.Pt(450, 300), ggui.Pt(0, 100))
		p.Step(20 * time.Millisecond)
	}
	settleChat(p)
}

func settleChat(p *ggui.WindowProbe) {
	for range 40 {
		p.Step(20 * time.Millisecond)
	}
}

func scrolledBack(p *ggui.WindowProbe) bool {
	b, ok := p.Find(T("Latest"))
	return ok && !b.Rect.Empty()
}

// Sending a message shows it, however far back the reader is, with the
// setting off too.
func TestSendingGoesToTheLatest(t *testing.T) {
	for seed := range int64(12) {
		c := newFollowedChat(t, seed)
		p := ggui.NewWindowProbe(func() ggui.Widget { return chatView(c.m, "s", 1) }, ggui.Sz(900, 700))
		settleChat(p)
		scrollBack(p, 900+float64(seed)*300)
		if !scrolledBack(p) {
			t.Fatalf("seed %d: not scrolled back", seed)
		}
		c.m.notePending("s", "a new message")
		c.m.finishComposerPrompt("s", c.state, "", "a new message")
		settleChat(p)
		if scrolledBack(p) {
			t.Errorf("seed %d: the message sent is out of view", seed)
		}
		p.Close()
	}
}

// Coming back to the window takes a subagent's conversation to its latest
// message as it does the session's, by the same setting.
func TestReturnToLatestInSubagent(t *testing.T) {
	for _, on := range []bool{false, true} {
		c := newFollowedChat(t, 1)
		signal.Update(c.m.Prefs, func(p prefs) prefs { p.ReturnToLatest = on; return p })
		// The feed's head is painted as far above the window as the feed
		// is scrolled.
		top := 0.0
		head := surface.Widget(&paintHook{child: widget.Text("head"), fn: func(_ *ggui.Canvas, r ggui.Rect) { top = r.Origin.Y }})
		p := ggui.NewWindowProbe(func() ggui.Widget { return agentConversation(c.m, "s", c.state, head) }, ggui.Sz(900, 700))
		p.SetFocused(true)
		settleChat(p)
		latest := top
		scrollBack(p, 1500)
		if top < latest+1000 {
			t.Fatalf("not scrolled back: from %.0f to %.0f", latest, top)
		}
		p.SetFocused(false)
		settleChat(p)
		p.SetFocused(true)
		settleChat(p)
		back := top
		p.Trackpad(ggui.Pt(450, 300), ggui.Pt(0, -1e6))
		settleChat(p)
		if atLatest := back-top < 1; atLatest != on {
			t.Errorf("setting on %v: %.0f short of the latest", on, back-top)
		}
		p.Close()
	}
}

// Opening a second view of the same session (such as in a Space window) must
// not count as a send or discard older pages loaded in the first view.
func TestSecondChatMountKeepsOlderPages(t *testing.T) {
	for _, on := range []bool{false, true} {
		c := newFollowedChat(t, 1)
		signal.Update(c.m.Prefs, func(p prefs) prefs { p.ReturnToLatest = on; return p })
		p1 := ggui.NewWindowProbe(func() ggui.Widget { return chatView(c.m, "s", 1) }, ggui.Sz(900, 700))
		p1.SetFocused(true)
		settleChat(p1)
		older := make([]*protocol.ChatMessage, 10)
		for i := range older {
			older[i] = &protocol.ChatMessage{Role: "user", Text: fmt.Sprintf("older %d", i)}
		}
		signal.Set(c.state.older, chatPages{Start: 0, End: 10, Messages: older})
		p2 := ggui.NewWindowProbe(func() ggui.Widget { return chatView(c.m, "s", 2) }, ggui.Sz(900, 700))
		p2.SetFocused(true)
		settleChat(p2)
		if got := len(signal.Peek(c.state.older).Messages); got != len(older) {
			t.Errorf("ReturnToLatest=%v: second mount cleared older pages (%d, want %d)", on, got, len(older))
		}
		p2.Close()
		p1.Close()
	}
}

// Sending a message cancels any pending search seek so loading the sought
// turn later cannot yank the reader back up away from their new message.
func TestSendingCancelsPendingSearchSeek(t *testing.T) {
	c := newFollowedChat(t, 1)
	p := ggui.NewWindowProbe(func() ggui.Widget { return chatView(c.m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	settleChat(p)
	scrollBack(p, 1200)
	signal.Set(c.state.seek, chatSeek{
		Needle: "turn 0",
		Words:  chatWords{Start: 0, Role: "user", Text: "turn 0"},
		Until:  time.Now().Add(time.Minute),
	})
	c.m.notePending("s", "a new message")
	c.m.finishComposerPrompt("s", c.state, "", "a new message")
	settleChat(p)
	if got := signal.Peek(c.state.seek); got != (chatSeek{}) {
		t.Fatalf("pending search seek survived send: %+v", got)
	}
	if scrolledBack(p) {
		t.Fatal("chat did not stay at latest after send with pending seek")
	}
}

// Unmounting the last mounted view of a conversation releases its cached
// older scrollback pages and idle subagent transcript, while keeping them
// alive as long as another view is still following the same session or a
// search seek is targeting it.
func TestInactiveChatReleasesOlderPagesOnUnmount(t *testing.T) {
	c := newFollowedChat(t, 1)
	show1 := ggui.State(true)
	show2 := ggui.State(true)
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Row(
			widget.Expanded(ggui.Remount(show1, func(_ ggui.Build, on bool) ggui.Widget {
				if !on {
					return widget.EmptyBox()
				}
				return chatView(c.m, "s", 1)
			})),
			widget.Expanded(ggui.Remount(show2, func(_ ggui.Build, on bool) ggui.Widget {
				if !on {
					return widget.EmptyBox()
				}
				return chatView(c.m, "s", 2)
			})),
		).Stretch()
	}, ggui.Sz(1200, 700))
	defer p.Close()
	c.m.post = p.Window().Post
	settleChat(p)

	older := make([]*protocol.ChatMessage, 12)
	for i := range older {
		older[i] = &protocol.ChatMessage{Role: "user", Text: fmt.Sprintf("older %d", i)}
	}
	signal.Set(c.state.older, chatPages{Start: 0, End: 12, Messages: older})
	c.m.agentState("s", "sub-1")
	if c.state.followers != 2 {
		t.Fatalf("followers = %d, want 2 with two mounted views", c.state.followers)
	}

	// Unmounting only one view leaves the second view following: older stays.
	signal.Set(show2, false)
	settleChat(p)
	if c.state.followers != 1 {
		t.Fatalf("followers = %d, want 1 after unmounting second view", c.state.followers)
	}
	if got := len(signal.Peek(c.state.older).Messages); got != len(older) {
		t.Fatalf("older pages dropped while second view still mounted: got %d, want %d", got, len(older))
	}

	// Unmounting the last view while a seek is pending preserves older.
	signal.Set(c.state.seek, chatSeek{
		Needle: "older 0",
		Words:  chatWords{Start: 0, Role: "user", Text: "older 0"},
		Until:  time.Now().Add(time.Minute),
	})
	signal.Set(show1, false)
	settleChat(p)
	if c.state.followers != 0 {
		t.Fatalf("followers = %d, want 0 after unmounting all views", c.state.followers)
	}
	if got := len(signal.Peek(c.state.older).Messages); got != len(older) {
		t.Fatalf("older pages dropped during pending seek: got %d, want %d", got, len(older))
	}

	// Once the seek clears, sweeping inactive chats drops older pages and idle subagent state.
	signal.Set(c.state.seek, chatSeek{})
	c.m.trimInactiveChats()
	if got := signal.Peek(c.state.older); got.End != 0 || len(got.Messages) != 0 {
		t.Fatalf("inactive chat kept older pages after trim: %+v", got)
	}
	if c.state.sub != nil {
		t.Fatal("inactive chat kept idle subagent state after trim")
	}

	// Remount, populate older pages, then unmount cleanly: cleanup releases them automatically.
	signal.Set(show1, true)
	settleChat(p)
	signal.Set(c.state.older, chatPages{Start: 0, End: 12, Messages: older})
	c.m.agentState("s", "sub-2")
	signal.Set(show1, false)
	settleChat(p)
	if got := signal.Peek(c.state.older); got.End != 0 || len(got.Messages) != 0 {
		t.Fatalf("unmounting last view did not release older pages: %+v", got)
	}
	if c.state.sub != nil {
		t.Fatal("unmounting last view did not release idle subagent state")
	}
}

// Inactive chat transcripts (state.result) are bounded by inactiveChatCacheCap
// and inactiveChatTTL while preserving user drafts and active mounted chats.
func TestTrimInactiveChatsBoundsAndExpiresTranscripts(t *testing.T) {
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	prevNow := chatNow
	chatNow = func() time.Time { return now }
	t.Cleanup(func() { chatNow = prevNow })

	m := newModel(config.Default(), "")
	populate := func(id string, active bool) *chatState {
		st := m.chatState(id)
		signal.Set(st.result, chatResult{
			Loaded: true,
			Chat:   &protocol.Chat{Supported: true, Conversation: id, Messages: []*protocol.ChatMessage{{Role: "assistant", Text: "hello " + id}}},
		})
		signal.Set(st.draft, "draft-"+id)
		st.lastUsed = chatUseClock.Add(1)
		if active {
			st.followers = 1
		} else {
			st.inactiveSince = now
		}
		return st
	}

	active := populate("active", true)
	var idle []*chatState
	for i := range inactiveChatCacheCap + 3 {
		idle = append(idle, populate(fmt.Sprintf("idle-%d", i), false))
	}

	m.trimInactiveChats()

	// Active chat and the newest inactiveChatCacheCap idle chats stay warm.
	if signal.Peek(active.result).Chat == nil {
		t.Fatal("active chat transcript was evicted")
	}
	for i := range 3 {
		if got := signal.Peek(idle[i].result); got.Chat != nil || got.Loaded {
			t.Fatalf("oldest idle chat %d was not evicted: %+v", i, got)
		}
		if got := signal.Peek(idle[i].draft); got != fmt.Sprintf("draft-idle-%d", i) {
			t.Fatalf("evicting transcript lost draft: got %q", got)
		}
	}
	for i := 3; i < len(idle); i++ {
		if signal.Peek(idle[i].result).Chat == nil {
			t.Fatalf("recent idle chat %d was evicted prematurely", i)
		}
	}

	// Advancing past inactiveChatTTL evicts the remaining idle transcripts too.
	now = now.Add(inactiveChatTTL)
	m.trimInactiveChats()
	for i := 3; i < len(idle); i++ {
		if got := signal.Peek(idle[i].result); got.Chat != nil || got.Loaded {
			t.Fatalf("expired idle chat %d was not evicted after TTL: %+v", i, got)
		}
	}
	if signal.Peek(active.result).Chat == nil {
		t.Fatal("active chat transcript was evicted after TTL")
	}
}
