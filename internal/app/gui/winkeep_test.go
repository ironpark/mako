package gui

import (
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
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

// Splitting a 2-tab stack into two 1-tab solo stacks and merging them back
// keeps each block built once while updating its SoloState reactively.
func TestSplitAndMergePreservesBlockInstancesAndUpdatesSolo(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	twoTabLayout := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","stack":["mako.files","mako.agents"],"size":360,"collapsible":true}]}}`

	built := map[string]int{}
	soloSeen := map[string]bool{}
	instrument := func(name string) func(*model, map[string]any, blockPlace) blockView {
		return func(_ *model, _ map[string]any, at blockPlace) blockView {
			built[name]++
			body := ggui.Reactive(func() ggui.Widget {
				soloSeen[name] = at.isSolo()
				state := "tabbed"
				if soloSeen[name] {
					state = "solo"
				}
				return widget.Text(name + ":" + state)
			})
			return blockView{Body: body}
		}
	}

	m, p := windowProbe(t, windowView, func(m *model) {
		m.layout.blocks.defs[filesTab].Build = instrument(filesTab)
		m.layout.blocks.defs[agentsTab].Build = instrument(agentsTab)
		withLayout(t, twoTabLayout)(m)
	})
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	// Activate both tabs once so both blocks mount in tabbed mode.
	p.Frame()
	signal.Set(m.chrome.DetailTab, agentsTab)
	for range 2 {
		p.Frame()
	}
	if built[filesTab] != 1 || built[agentsTab] != 1 {
		t.Fatalf("initial builds = %v, want 1 each", built)
	}
	if soloSeen[filesTab] || soloSeen[agentsTab] {
		t.Fatalf("expected tabbed soloSeen=false, got %v", soloSeen)
	}

	// Split mako.agents below details -> both stacks become 1-tab solo stacks.
	m.splitStackBlock(layoutdoc.DetailsNode, agentsTab, layoutdoc.DetailsNode, false)
	for range 3 {
		p.Frame()
	}
	if built[filesTab] != 1 || built[agentsTab] != 1 {
		t.Fatalf("split rebuilt blocks: built = %v, want 1 each", built)
	}
	if !soloSeen[filesTab] || !soloSeen[agentsTab] {
		t.Fatalf("expected soloSeen=true after split, got %v", soloSeen)
	}
	if !strings.Contains(p.Semantics().String(), "mako.files:solo") || !strings.Contains(p.Semantics().String(), "mako.agents:solo") {
		t.Fatalf("expected reactive solo bodies after split:\n%s", p.Semantics())
	}

	// Merge mako.agents back into the top stack -> collapses back to 2-tab stack.
	det := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	m.moveStackBlock(det.Children[1].ID, agentsTab, det.Children[0].ID, -1)
	for range 3 {
		p.Frame()
	}
	if built[filesTab] != 1 || built[agentsTab] != 1 {
		t.Fatalf("merge rebuilt blocks: built = %v, want 1 each", built)
	}
	if soloSeen[agentsTab] {
		t.Fatalf("expected agents soloSeen=false after merge, got %v", soloSeen)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Files"); !ok {
		t.Fatalf("expected Files tab button restored after merge:\n%s", p.Semantics())
	}
}

// Splitting an unvisited tab into a standalone stack before it has ever been
// mounted initializes it with solo=true and renders its solo dock header.
func TestSplitUnvisitedTabGetsSoloHeaderAndStandalone(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	twoTabLayout := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","stack":["mako.files","mako.agents"],"active":0,"size":360,"collapsible":true}]}}`

	built := map[string]int{}
	soloInit := map[string]bool{}
	soloLive := map[string]bool{}
	instrument := func(name string) func(*model, map[string]any, blockPlace) blockView {
		return func(_ *model, _ map[string]any, at blockPlace) blockView {
			built[name]++
			soloInit[name] = at.Solo
			body := ggui.Reactive(func() ggui.Widget {
				soloLive[name] = at.isSolo()
				state := "tabbed"
				if soloLive[name] {
					state = "solo"
				}
				return widget.Text(name + ":" + state)
			})
			return blockView{Body: body}
		}
	}

	m, p := windowProbe(t, windowView, func(m *model) {
		m.layout.blocks.defs[filesTab].Build = instrument(filesTab)
		m.layout.blocks.defs[agentsTab].Build = instrument(agentsTab)
		withLayout(t, twoTabLayout)(m)
	})
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	// Only Files is active initially; Agents has NEVER been visited or mounted.
	p.Frame()
	if built[filesTab] != 1 || built[agentsTab] != 0 {
		t.Fatalf("expected only Files built initially, got %v", built)
	}

	// Split the unvisited Agents tab into a bottom solo stack.
	m.splitStackBlock(layoutdoc.DetailsNode, agentsTab, layoutdoc.DetailsNode, false)
	for range 3 {
		p.Frame()
	}
	if built[filesTab] != 1 || built[agentsTab] != 1 {
		t.Fatalf("unexpected build counts after unvisited split: %v", built)
	}
	if !soloInit[agentsTab] || !soloLive[agentsTab] {
		t.Fatalf("unvisited split tab mounted stale placement: soloInit=%v soloLive=%v", soloInit[agentsTab], soloLive[agentsTab])
	}
	sem := p.Semantics().String()
	if !strings.Contains(sem, "mako.agents:solo") {
		t.Fatalf("expected unvisited tab body in solo mode:\n%s", sem)
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, "Agents"); !ok {
		t.Fatalf("expected solo dock header title for unvisited split tab:\n%s", sem)
	}
}
