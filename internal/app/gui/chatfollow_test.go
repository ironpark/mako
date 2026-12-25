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
	_, feed := chatFeed(c.m, "s", c.state, turns, widget.EmptyBox(), &chatFinder{turns: turns, scroll: scroll, marks: map[string]rowMark{}})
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
