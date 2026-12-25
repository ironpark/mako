package gui

import (
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// An agent's block coming, moving and closing builds that block and no
// other: the sidebar, the header, a plugin's panel and the panel's own tabs
// stay as they were built.
func TestLayoutChangeKeepsOtherBlocks(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(testScope(func() { followWindowLayout(m) }))
	built := map[string]int{}
	plain := func(name string) func(*model, map[string]any, blockPlace) blockView {
		return func(*model, map[string]any, blockPlace) blockView {
			built[name]++
			return blockView{Body: ggui.Component(func(ggui.Build) ggui.Widget { return missingBlock(name) })}
		}
	}
	const own = "plugin:own/panel"
	m.layout.blocks.replaceOf("plugin:", []blockDef{{Name: own, Title: "Own", Build: plain(own)}})
	m.placePluginBlock(own, "right-stack")
	for name, def := range m.layout.blocks.defs {
		if name != own {
			def.Build = plain(name)
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return windowView(m) }, ggui.Sz(1400, 800))
	t.Cleanup(p.Close)
	p.Frame()
	first := maps.Clone(built)
	if first[own] == 0 || first[layoutdoc.BlockSidebar] == 0 {
		t.Fatalf("not drawn: %v", first)
	}
	for _, step := range []struct {
		name string
		do   func()
	}{
		{"open", func() { m.setAgentBlocks([]*protocol.AgentBlock{agentFormBlock()}) }},
		{"split", func() { m.splitStackBlock(layoutdoc.DetailsNode, agentForm, layoutdoc.DetailsNode, false) }},
		{"close", func() { m.setAgentBlocks(nil) }},
	} {
		step.do()
		p.Frame()
		if !maps.Equal(built, first) {
			t.Errorf("%s built others again: %v, at first %v", step.name, built, first)
		}
		first = maps.Clone(built)
	}
}

// The conversation beside an agent's block is not read again, nor followed
// anew, as the block comes, moves and closes.
func TestLayoutChangeKeepsTheChat(t *testing.T) {
	var reads atomic.Int32
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeReadChat {
			return false
		}
		reads.Add(1)
		return s.Send(protocol.TypeChat, env.GetId(), &protocol.Chat{Supported: true, Conversation: "c", Digest: 1,
			Messages: []*protocol.ChatMessage{{Role: "user", Text: "hello there"}}}) == nil
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "omp", NodeId: "local", Project: "/tmp",
		Caps: protocol.CapOMPRPC | protocol.CapChat, State: protocol.StateRunning}})
	link := newFakeLink()
	conn, err := newTermConn("s", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	m.sessions.setConn("s", conn)
	signal.Set(m.sessions.Attached, []string{"s"})
	signal.Set(m.layout.Tabs, []string{"s"})
	signal.Update(m.layout.Layout, func(l *layoutNode) *layoutNode {
		l = l.clone()
		l.Group.Tabs, l.Group.Active = []string{"s"}, "s"
		return l
	})
	signal.Set(m.layout.Selected, "s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return windowView(m) }, ggui.Sz(1400, 800))
	t.Cleanup(func() { m.post = nil; p.Close(); close(link.in); conn.Close() })
	m.post = p.Post
	settle := func() int32 {
		for range 20 {
			p.Frame()
			time.Sleep(5 * time.Millisecond)
		}
		return reads.Load()
	}
	m.loadChat("s", m.chatState("s"))
	first := settle()
	if !strings.Contains(p.Semantics().String(), "hello there") {
		t.Fatalf("no conversation:\n%s", p.Semantics())
	}
	m.setAgentBlocks([]*protocol.AgentBlock{agentFormBlock()})
	settle()
	m.splitStackBlock(layoutdoc.DetailsNode, agentForm, layoutdoc.DetailsNode, false)
	settle()
	m.setAgentBlocks(nil)
	if got := settle(); got != first {
		t.Fatalf("the conversation was read %d more times", got-first)
	}
}
