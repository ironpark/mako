package gui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const agentForm = "agent:s1/form"

func agentFormBlock() *protocol.AgentBlock {
	return &protocol.AgentBlock{Name: agentForm, SessionId: "s1", Agent: "claude", Title: "Order form", Index: -1}
}

// pickInTabMenu right-clicks the tab and picks item in its menu.
func pickInTabMenu(t *testing.T, p *ggui.Probe, tab, item string) {
	t.Helper()
	at, ok := p.Find(tab)
	if !ok {
		t.Fatalf("no tab %q:\n%s", tab, p.Semantics())
	}
	p.ClickButton(at.Center(), ggui.MouseButtonRight)
	p.Frame()
	at, ok = p.Find(item)
	if !ok {
		t.Fatalf("no %q in the menu:\n%s", item, p.Semantics())
	}
	p.Click(at.Center())
}

// splitOrder is the blocks of each stack of the right panel, top first.
func splitOrder(m *model) [][]string {
	var out [][]string
	det := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	if det.Kind == layoutdoc.KindStack {
		det = &layoutdoc.Node{Children: []*layoutdoc.Node{det}}
	}
	for _, st := range det.Children {
		var names []string
		for _, c := range st.Children {
			names = append(names, c.Block)
		}
		out = append(out, names)
	}
	return out
}

// An agent's tab splits off above and below from its menu, is never saved
// in the document, and the right panel is whole again once it closes.
func TestSplitAgentBlockFromItsTab(t *testing.T) {
	for _, c := range []struct {
		item  string
		stack int
	}{{"Move to split above", 0}, {"Move to split below", 1}} {
		t.Run(c.item, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			m := newModel(config.Default(), "")
			t.Cleanup(testScope(func() { followWindowLayout(m) }))
			was := splitOrder(m)
			m.setAgentBlocks([]*protocol.AgentBlock{agentFormBlock()})
			p := ggui.ProbeBuilder(func() ggui.Widget { return windowView(m) }, ggui.Sz(1400, 800))
			t.Cleanup(p.Close)
			p.Frame()
			pickInTabMenu(t, p, "Order form", c.item)
			p.Frame()

			got := splitOrder(m)
			if len(got) != 2 || !slices.Equal(got[c.stack], []string{agentForm}) || !slices.Equal(got[1-c.stack], was[0]) {
				t.Fatalf("stacks %v", got)
			}
			if _, saved := m.activeLayoutDoc(); saved.BlockPath(agentForm) != nil || saved.Node(layoutdoc.DetailsNode).Kind != layoutdoc.KindStack {
				t.Fatal("the saved document changed with an agent's block")
			}
			// The user's own tabs move while it is split off, and it stays.
			own := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode).Children[1-c.stack]
			m.moveStackBlock(own.ID, own.Children[0].ID, own.ID, len(own.Children))
			moved := append(slices.Clone(was[0][1:]), was[0][0])
			if got = splitOrder(m); len(got) != 2 || !slices.Equal(got[1-c.stack], moved) {
				t.Fatalf("after a move: %v", got)
			}
			if _, saved := m.activeLayoutDoc(); saved.Node(layoutdoc.DetailsNode).Children[len(moved)-1].Block != was[0][0] {
				t.Fatal("the move was not saved")
			}
			// Another block coming leaves it where the user put it.
			other := &protocol.AgentBlock{Name: "agent:s1/other", SessionId: "s1", Title: "Other", Index: -1}
			m.setAgentBlocks([]*protocol.AgentBlock{agentFormBlock(), other})
			if got = splitOrder(m); len(got) != 2 || !slices.Contains(got[c.stack], agentForm) {
				t.Fatalf("after another block came: %v", got)
			}
			m.setAgentBlocks(nil)
			if got = splitOrder(m); len(got) != 1 || !slices.Equal(got[0], moved) {
				t.Fatalf("after closing: %v", got)
			}
		})
	}
}

// Where the user moved an agent's block is forgotten once the block closes,
// though another stays open, and gives way to a place the user allows its
// agent later.
func TestAgentBlockMoveIsForgotten(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(testScope(func() { followWindowLayout(m) }))
	other := &protocol.AgentBlock{Name: "agent:s1/other", SessionId: "s1", Title: "Other", Index: -1}
	split := func() {
		t.Helper()
		m.splitStackBlock(layoutdoc.DetailsNode, agentForm, layoutdoc.DetailsNode, false)
		if got := splitOrder(m); len(got) != 2 {
			t.Fatalf("not split off: %v", got)
		}
	}
	m.setAgentBlocks([]*protocol.AgentBlock{agentFormBlock(), other})
	split()
	m.setAgentBlocks([]*protocol.AgentBlock{other})
	m.setAgentBlocks([]*protocol.AgentBlock{other, agentFormBlock()})
	if got := splitOrder(m); len(got) != 1 {
		t.Fatalf("shown anew, it is where the last one was moved: %v", got)
	}

	split()
	placed := agentFormBlock()
	placed.Document, placed.Parent, placed.Index = layoutdoc.DefaultName, m.layout.peekWinDoc().Root.ID, 0
	m.setAgentBlocks([]*protocol.AgentBlock{other, placed})
	if first := m.layout.peekWinDoc().Root.Children[0]; first.Block != agentForm {
		t.Fatalf("not where its agent was allowed to put it: %v", splitOrder(m))
	}
}

// Closing an agent's tab takes it away in the next frame, says nothing in
// its place, and goes back to the tab shown before it came. A listing made
// before the daemon closed it does not bring it back.
func TestClosingAgentBlockIsClean(t *testing.T) {
	closed := make(chan struct{}, 1)
	refuse := false
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeBlockEvent {
			return false
		}
		defer func() { closed <- struct{}{} }()
		if refuse {
			return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "no"}) == nil
		}
		return s.Send(protocol.TypePluginDone, env.GetId(), &protocol.PluginDone{}) == nil
	})
	var gone func(*protocol.BlockUpdate)
	prev := watchBlockFunc
	watching := make(chan struct{}, 8)
	watchBlockFunc = func(ctx context.Context, block, _, _ string, _ bool, fn func(*protocol.BlockUpdate)) error {
		if block == agentForm {
			gone = fn
			fn(&protocol.BlockUpdate{Block: block, Seq: 1, State: protocol.PluginRunning, Tree: &protocol.UiNode{Kind: "text", Text: "Which size?"}})
			watching <- struct{}{}
		}
		<-ctx.Done()
		return errors.New("done")
	}
	t.Cleanup(func() { watchBlockFunc = prev })

	stack := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	before := stack.Children[len(stack.Children)-1].Block
	if before == stack.ActiveBlock() {
		t.Fatal("the test needs a tab that is not the document's own")
	}
	signal.Set(m.chrome.DetailTab, before)
	p := ggui.ProbeBuilder(func() ggui.Widget { return windowView(m) }, ggui.Sz(1400, 800))
	t.Cleanup(func() { m.post = nil; p.Close() })
	m.post = p.Post
	p.Frame()
	open := []*protocol.AgentBlock{agentFormBlock()}
	show := func() {
		t.Helper()
		m.setAgentBlocks(open)
		p.Frame()
		<-watching
		p.Frame()
		if !strings.Contains(p.Semantics().String(), "Which size?") {
			t.Fatalf("not shown:\n%s", p.Semantics())
		}
	}
	clean := func(when string) {
		t.Helper()
		for range 5 {
			p.Frame()
			s := p.Semantics().String()
			if strings.Contains(s, "This block was closed") || strings.Contains(s, "Order form") {
				t.Fatalf("%s, a frame still draws the panel:\n%s", when, s)
			}
			if got := signal.Peek(m.chrome.DetailTab); got != before {
				t.Fatalf("%s, the panel shows %q, not %q", when, got, before)
			}
		}
	}

	show()
	gone(&protocol.BlockUpdate{Block: agentForm, Seq: 2, Gone: true}) // its agent closes it
	clean("closed by its agent")
	m.setAgentBlocks(nil)
	clean("listed as closed")

	show()
	pickInTabMenu(t, p, "Order form", "Close panel")
	clean("closed by the user")
	<-closed
	m.setAgentBlocks(open)
	clean("with a listing from before")
	time.Sleep(50 * time.Millisecond) // the daemon's answer comes in
	p.Frame()
	m.setAgentBlocks(nil)
	clean("listed as closed")

	// One the daemon would not close comes back rather than hide for good.
	show()
	refuse = true
	pickInTabMenu(t, p, "Order form", "Close panel")
	<-closed
	deadline := time.Now().Add(5 * time.Second)
	for m.layout.peekWinDoc().BlockPath(agentForm) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		p.Frame()
		m.setAgentBlocks(open)
	}
	if m.layout.peekWinDoc().BlockPath(agentForm) == nil {
		t.Fatal("a panel not closed stayed hidden")
	}
}
