package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// An agent's block goes as the right panel's last tab, shown, over the
// document, never into it; where the user allowed it elsewhere, there;
// and with no agents' blocks the document drawn is the document itself.
func TestAgentBlocksAreOverlaid(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	base := m.layout.peekWinDoc()
	if m.overlaid(base) != base {
		t.Fatal("no blocks changed the document")
	}
	m.setAgentBlocks([]*protocol.AgentBlock{{Name: "agent:s1/form", SessionId: "s1", Agent: "claude", Title: "Order"}})
	d := m.layout.peekWinDoc()
	path := d.BlockPath("agent:s1/form")
	if len(path) < 2 || path[len(path)-2].ID != layoutdoc.DetailsNode {
		t.Fatalf("placed at %v", path)
	}
	if signal.Peek(m.chrome.DetailTab) != "agent:s1/form" {
		t.Fatalf("the right panel shows %q", signal.Peek(m.chrome.DetailTab))
	}
	if m.layout.winBase.BlockPath("agent:s1/form") != nil || base.BlockPath("agent:s1/form") != nil {
		t.Fatal("the document itself holds the block")
	}
	if _, ok := m.layout.blocks.lookup("agent:s1/form"); !ok {
		t.Fatal("the block is not registered")
	}
	m.setAgentBlocks([]*protocol.AgentBlock{
		{Name: "agent:s1/form", SessionId: "s1"},
		{Name: "agent:s1/board", SessionId: "s1", Document: "default", Parent: "workspace", Index: -1, Size: 180},
	})
	d = m.layout.peekWinDoc()
	if path := d.BlockPath("agent:s1/board"); len(path) < 2 || path[len(path)-2].ID != "workspace" || path[len(path)-1].Size != 180 {
		t.Fatalf("placed at %v", path)
	}
	// Placed in another document than the one drawn, it goes to the right
	// panel.
	if op := placeOp(d, &protocol.AgentBlock{Name: "agent:s1/x", Document: "other", Parent: "workspace"}, "default"); op.Parent != layoutdoc.DetailsNode {
		t.Fatalf("%+v", op)
	}
	m.setAgentBlocks(nil)
	d = m.layout.peekWinDoc()
	if d.BlockPath("agent:s1/form") != nil || d.BlockPath("agent:s1/board") != nil {
		t.Fatal("closed blocks stayed")
	}
	if _, ok := m.layout.blocks.lookup("agent:s1/form"); ok {
		t.Fatal("a closed block stayed registered")
	}
}

// An agent's block is framed with its agent and session, not a plugin.
func TestAgentBlockFrame(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	tree := &protocol.UiNode{Kind: "column", Children: []*protocol.UiNode{
		{Id: "/name", Kind: "input", Text: "Your name"},
		{Id: "/send", Kind: "button", Text: "Send", Tap: true},
	}}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return blockFrame(m, "agent:1a2b3c4d5e6f/order", blockOrigin{session: "1a2b3c4d5e6f", agent: "claude"}, "Order", blockScopeState{},
			&protocol.BlockUpdate{SessionId: "1a2b3c4d5e6f", Agent: "claude", State: protocol.PluginRunning, Tree: tree}, blockview.NewForm())
	}, ggui.Sz(400, 300))
	defer p.Close()
	if !p.Settle(time.Second) {
		t.Fatal("agent block frame did not settle")
	}
	sem := p.Semantics().String()
	for _, want := range []string{"Order", "Agent", "claude · 1a2b3c4d", "Send"} {
		if !strings.Contains(sem, want) {
			t.Errorf("no %q in:\n%s", want, sem)
		}
	}
	if strings.Contains(sem, "Plugin") {
		t.Error("an agent's block is framed as a plugin's")
	}
}

// A block's fields keep what the user set across updates, give way to a
// value the tree gives anew, and are what an event carries.
func TestBlockFormKeepsFields(t *testing.T) {
	f := blockview.NewForm()
	f.Redraw()
	name := f.Field("/name", "")
	signal.Set(name, "Ada")
	signal.Set(f.Field("/gift", "false"), "true")
	f.Redraw()
	if signal.Get(f.Field("/name", "")) != "Ada" {
		t.Fatal("an update lost what was typed")
	}
	f.Field("/gift", "false")
	if v := f.Values(); v["/name"] != "Ada" || v["/gift"] != "true" || len(v) != 2 {
		t.Fatalf("%v", v)
	}
	f.Redraw()
	if signal.Get(f.Field("/name", "Grace")) != "Grace" {
		t.Fatal("a value the tree gave anew did not replace the field")
	}
	if v := f.Values(); len(v) != 1 {
		t.Fatalf("a field no longer drawn is sent: %v", v)
	}
}

// Close panel in the menu of an agent's tab has the daemon close the block:
// the document does not hold it, so there is nothing there to take out.
func TestCloseAgentBlockFromItsTab(t *testing.T) {
	events := make(chan *protocol.BlockEvent, 1)
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeBlockEvent {
			return false
		}
		ev, _ := protocol.Body[*protocol.BlockEvent](env)
		events <- ev
		return s.Send(protocol.TypePluginDone, env.GetId(), &protocol.PluginDone{}) == nil
	})
	m.post = func(fn func()) { fn() }
	const block = "agent:s1/form"
	m.setAgentBlocks([]*protocol.AgentBlock{{Name: block, SessionId: "s1", Agent: "claude", Title: "Order form", Index: -1}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return windowView(m) }, ggui.Sz(1400, 800))
	t.Cleanup(p.Close)
	p.Frame()
	tab, ok := p.Find("Order form")
	if !ok {
		t.Fatalf("no tab:\n%s", p.Semantics())
	}
	p.ClickButton(tab.Center(), ggui.MouseButtonRight)
	p.Frame()
	item, ok := p.Find("Close panel")
	if !ok {
		t.Fatalf("no menu:\n%s", p.Semantics())
	}
	p.Click(item.Center())
	select {
	case ev := <-events:
		if ev.GetBlock() != block || ev.GetKind() != protocol.UiClose {
			t.Fatalf("%v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close panel did nothing")
	}
}
