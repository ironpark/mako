package gui

import (
	"fmt"
	"image/color"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ggstaxx/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// listed is each group of l by its key, with its sessions' IDs.
func listed(l agentList) [][]string {
	var out [][]string
	for _, g := range l.groups {
		ids := []string{pick(g.Pinned, "pinned", g.Key)}
		out = append(out, append(ids, g.IDs...))
	}
	return out
}

// The agents are those of the scope picked, filtered by status, which is
// counted over the scope, and grouped; pinned ones come first wherever
// they are.
func TestAgentsListedByScopeStatusAndGroup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "here", Name: "studio", Source: "self"}, {Id: "box", Name: "box"}})
	run := func(id, node, dir, status string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: node, Project: dir, Agent: "claude", State: protocol.StateRunning, Status: status}
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		run("a1", "box", "/w/a", protocol.AgentWorking),
		run("a2", "here", "/w/a", protocol.AgentWaiting),
		run("a3", "here", "/w/a", ""),
		run("b1", "here", "/w/b", protocol.AgentWorking),
	})
	signal.Update(m.Spaces, func(l spaceList) spaceList { l.Pinned = []string{"b1"}; return l })
	st := newSidebarState(m)
	m.setScope(scopeKey{Section: dirKey("box", "/w/a")})
	// The clones of a folder with no remote are sections of their own:
	// the scope is box's.
	l := m.listAgents(st, 0, agentView{Group: agentGroupNone})
	if got := listed(l); !slices.EqualFunc(got, [][]string{{"pinned", "b1"}, {"", "a1"}}, slices.Equal) {
		t.Fatalf("box's /w/a lists %v", got)
	}
	m.setScope(scopeKey{Section: dirKey("here", "/w/a")})
	l = m.listAgents(st, 0, agentView{Group: agentGroupStatus})
	if got := listed(l); !slices.EqualFunc(got, [][]string{{"pinned", "b1"}, {"0", "a2"}, {"3", "a3"}}, slices.Equal) {
		t.Fatalf("by status %v", got)
	}
	if l.counts[""] != 2 || l.counts["waiting"] != 1 || l.counts["working"] != 0 {
		t.Fatalf("counts %v", l.counts)
	}
	l = m.listAgents(st, 0, agentView{Group: agentGroupNone, Filter: "working"})
	if got := listed(l); !slices.EqualFunc(got, [][]string{{"pinned", "b1"}}, slices.Equal) {
		t.Fatalf("working %v", got)
	}
	// With nothing picked, every agent of the space, this machine's
	// first, each saying its project.
	m.setScope(scopeKey{})
	l = m.listAgents(st, 0, agentView{Group: agentGroupMachine})
	if got := listed(l); !slices.EqualFunc(got, [][]string{{"pinned", "b1"}, {"here", "a2", "a3"}, {"box", "a1"}}, slices.Equal) {
		t.Fatalf("by machine %v", got)
	}
	if l.where["a1"] != "a" {
		t.Fatalf("a1 says %q", l.where["a1"])
	}
}

// By project, the agents' groups come as the project tree lists the projects:
// those pinned first, then by owner, those of none last.
func TestAgentsGroupedInTheOrderOfTheTree(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	run := func(id, dir, owner string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: "here", Project: dir, Owner: owner, Agent: "claude", State: protocol.StateRunning}
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		run("loose", "/w/Alone", ""),
		run("zed", "/w/app", "github.com/zed"),
		run("acme", "/w/server", "github.com/acme"),
		run("pin", "/w/tools", "github.com/zed"),
	})
	st := newSidebarState(m)
	order := func(pins ...scopeKey) []string {
		signal.Update(m.Spaces, func(l spaceList) spaceList { l.PinnedProjects = pins; return l })
		return m.listAgents(st, 0, agentView{Group: agentGroupFolder}).ids()
	}
	if got := order(); !slices.Equal(got, []string{"acme", "zed", "pin", "loose"}) {
		t.Fatalf("by owner: %v", got)
	}
	if got := order(scopeKey{Section: dirKey("here", "/w/tools")}, scopeKey{Section: dirKey("here", "/w/Alone")}); !slices.Equal(got, []string{"pin", "loose", "acme", "zed"}) {
		t.Fatalf("with two pinned: %v", got)
	}
	// A pin of a folder shows the folder alone at the top.
	if got := order(scopeKey{Section: dirKey("here", "/w/tools"), Root: "r"}); !slices.Equal(got, []string{"acme", "zed", "pin", "loose"}) {
		t.Fatalf("with a folder pinned: %v", got)
	}
}

// A section's look is drawn from its ID, one of the shapes in a colour,
// the same each time, until one is picked; one picked that is not offered
// falls back to the drawn one.
func TestProjectLooks(t *testing.T) {
	drawn := lookOf(nil, "repo:github.com/x/y")
	if drawn != lookOf(nil, "repo:github.com/x/y") || !slices.Contains(lookShapes, drawn.Icon) || drawn.Color == "gray" {
		t.Fatalf("drawn %+v", drawn)
	}
	own := lookOf(map[string]projectLook{"k": {Icon: "rocket", Color: "gray"}}, "k")
	if own.Icon != "rocket" || own.Color != "gray" {
		t.Fatalf("picked %+v", own)
	}
	if bad := lookOf(map[string]projectLook{"k": {Icon: "nope", Color: "nope"}}, "k"); bad != lookOf(nil, "k") {
		t.Fatalf("unknown look %+v", bad)
	}
	for range 50 {
		if l := randomLook(); !slices.Contains(lookShapes, l.Icon) || l.Color == "gray" {
			t.Fatalf("random %+v", l)
		}
	}
	for _, ic := range lookIcons {
		if !hasIcon(ic.Icon) {
			t.Fatalf("no icon %s", ic.Icon)
		}
	}
}

// A detailed agent row's machine and ID show whole or not at all: with
// room for both they show, with less only the machine does, and on a
// narrow sidebar neither, rather than crowd into the folder and branch.
func TestAgentMetaDropsIDThenMachineWhenNarrow(t *testing.T) {
	s := &protocol.SessionInfo{Id: "82a1c2a4dd802b47", Branch: "feat/ssh-remote-agents"}
	tag := agentTag{Where: "mako", Host: "MacBook-Pro-178.local", OS: "darwin"}
	hostAndID, host, id := "MacBook-Pro-178.local ·", "MacBook-Pro-178.local", "82a1c2a4"
	for _, tc := range []struct {
		width           float64
		shown, notShown []string
	}{
		{600, []string{"mako", hostAndID, id, "feat/ssh-remote-agents"}, []string{host}},
		{350, []string{"mako", host, "feat/ssh-remote-agents"}, []string{hostAndID, id}},
		{180, []string{"mako", "feat/ssh-remote-agents"}, []string{hostAndID, host, id}},
	} {
		p := ggui.ProbeBuilder(func() ggui.Widget { return agentMeta(s, tag) }, ggui.Sz(tc.width, 40))
		p.Frame()
		sem := p.Semantics()
		for _, text := range tc.shown {
			if _, ok := sem.Find(ggui.RoleText, text); !ok {
				t.Errorf("at %v wide, %q is missing", tc.width, text)
			}
		}
		for _, text := range tc.notShown {
			if _, ok := sem.Find(ggui.RoleText, text); ok {
				t.Errorf("at %v wide, %q still shows", tc.width, text)
			}
		}
		p.Close()
	}
}

// agentsProbe is the main window's agents list of m, alone.
func agentsProbe(m *model) *ggui.Probe {
	return ggui.ProbeBuilder(func() ggui.Widget { return m.themed(agentsPanel(m, newSidebarState(m), 0)) }, ggui.Sz(340, 900))
}

// Each row of the agents list follows its own agent, and the list what moves
// its rows. Whatever changes, in whatever order, the list on show looks as one
// built anew would.
func TestAgentRowsShowWhatAListBuiltAnewWould(t *testing.T) {
	useEnglish(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()
	for seed := range uint64(6) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 14))
			m := newShortcutsTestModel(t)
			signal.Update(m.Prefs, func(p prefs) prefs { p.Language = "en"; return p })
			signal.Set(m.sessions.Minute, now)
			signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Name: "here", Revision: protocol.Revision}})
			signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Name: "here", Source: "self"}, {Id: "n2", Name: "there"}})
			spawned := 0
			spawn := func() *protocol.SessionInfo {
				spawned++
				return &protocol.SessionInfo{Id: fmt.Sprintf("s%07d", spawned), NodeId: "n1", Agent: "claude", Project: "/w/a", State: protocol.StateRunning}
			}
			var first []*protocol.SessionInfo
			for range 6 {
				first = append(first, spawn())
			}
			signal.Set(m.sessions.Sessions, first)
			of := func(words ...string) string { return words[r.IntN(len(words))] }
			edit := func(fn func(s *protocol.SessionInfo)) {
				next := slices.Clone(signal.Peek(m.sessions.Sessions))
				if len(next) == 0 {
					return
				}
				i := r.IntN(len(next))
				next[i] = proto.CloneOf(next[i])
				fn(next[i])
				signal.Set(m.sessions.Sessions, next)
			}
			someone := func() string {
				if list := signal.Peek(m.sessions.Sessions); len(list) > 0 {
					return list[r.IntN(len(list))].GetId()
				}
				return ""
			}
			changes := map[string]func(){
				"status": func() {
					edit(func(s *protocol.SessionInfo) {
						s.Status = of("", protocol.AgentIdle, protocol.AgentWorking, protocol.AgentWaiting, protocol.AgentDone, protocol.AgentError)
					})
				},
				"name":   func() { edit(func(s *protocol.SessionInfo) { s.Name = of("", "ant", "bee", "cow") }) },
				"branch": func() { edit(func(s *protocol.SessionInfo) { s.Branch = of("", "main", "fix") }) },
				"agent":  func() { edit(func(s *protocol.SessionInfo) { s.Agent = of("claude", "codex", "shell") }) },
				"folder": func() { edit(func(s *protocol.SessionInfo) { s.Project = of("/w/a", "/w/b", "/w/c") }) },
				"node":   func() { edit(func(s *protocol.SessionInfo) { s.NodeId = of("n1", "n2") }) },
				"ended": func() {
					edit(func(s *protocol.SessionInfo) { s.State = of(protocol.StateRunning, protocol.StateExited) })
				},
				"approval": func() {
					edit(func(s *protocol.SessionInfo) {
						s.Approval = pick(r.IntN(2) == 0, nil, &protocol.Approval{Id: "a", Tool: "Bash"})
					})
				},
				"tasks": func() {
					edit(func(s *protocol.SessionInfo) {
						s.Tasks = pick(r.IntN(2) == 0, nil, []*protocol.BackgroundTask{{Id: "t", Command: "make", Running: true}})
					})
				},
				"job": func() {
					edit(func(s *protocol.SessionInfo) {
						s.JobProgress = &protocol.JobProgress{Done: 1, Total: uint32(1 + r.IntN(4)), At: protocol.Time(now), LeftMs: int64(r.IntN(3)) * 600_000}
					})
				},
				"opened": func() {
					signal.Set(m.sessions.Sessions, append(slices.Clone(signal.Peek(m.sessions.Sessions)), spawn()))
				},
				"gone": func() {
					id := someone()
					signal.Set(m.sessions.Sessions, slices.DeleteFunc(slices.Clone(signal.Peek(m.sessions.Sessions)), func(s *protocol.SessionInfo) bool { return s.GetId() == id }))
				},
				"title": func() {
					titles := maps.Clone(signal.Peek(m.sessions.Titles))
					titles[someone()] = of("reading", "writing")
					signal.Set(m.sessions.Titles, titles)
				},
				"printed": func() {
					printed := maps.Clone(signal.Peek(m.sessions.Printed))
					printed[someone()] = now.Add(-time.Duration(r.IntN(9)) * time.Minute)
					signal.Set(m.sessions.Printed, printed)
				},
				"unread": func() {
					unread := maps.Clone(signal.Peek(m.sessions.Unread))
					id := someone()
					unread[id] = !unread[id]
					m.sessions.setUnread(unread)
				},
				"pin": func() { m.togglePin(someone()) },
				"node name": func() {
					signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Name: "here", Source: "self"}, {Id: "n2", Name: of("there", "yonder"), Os: of("", "linux")}})
				},
				"this machine": func() {
					signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: of("n1", "n2"), Revision: protocol.Revision}})
				},
				"shown": func() { m.selectSession(someone()) },
				"view": func() {
					m.setAgentView(func(p *prefs) {
						p.AgentGroup, p.AgentSort = agentGroups[r.IntN(len(agentGroups))], agentSorts[r.IntN(len(agentSorts))]
						p.AgentCompact = r.IntN(2) == 0
						p.AgentFilter = agentFilters[r.IntN(len(agentFilters))]
					})
				},
				"order": func() { m.arrangeAgents([]string{someone()}) },
				"spawned by": func() {
					by := someone()
					edit(func(s *protocol.SessionInfo) { s.ParentSessionId = pick(r.IntN(3) == 0, "", by) })
				},
				"team folded": func() { m.foldTeam(someone(), r.IntN(3) > 0) },
				"scope":       func() { m.setScope(scopeKey{Section: of("", dirKey("n1", "/w/a"), dirKey("n1", "/w/b"))}) },
				"rename": func() {
					if id := someone(); r.IntN(2) == 0 && id != "" {
						m.askRenameIn("", id)
					} else {
						signal.Set(m.overlays.Renaming, renameAsk{})
					}
				},
			}
			names := slices.Sorted(maps.Keys(changes))
			p := agentsProbe(m)
			defer p.Close()
			p.Frame()
			var done []string
			for range 60 {
				name := names[r.IntN(len(names))]
				done = append(done, name)
				changes[name]()
				p.Settle(time.Second)
				anew := agentsProbe(m)
				anew.Settle(time.Second)
				got, want := paintedBy(p), paintedBy(anew)
				anew.Close()
				for i := range max(len(got), len(want)) {
					if i >= len(got) || i >= len(want) || got[i] != want[i] {
						from := max(i-3, 0)
						t.Fatalf("after %q the list paints\n%s\nand one built anew\n%s", done,
							strings.Join(got[min(from, len(got)):min(i+3, len(got))], "\n"), strings.Join(want[min(from, len(want)):min(i+3, len(want))], "\n"))
					}
				}
			}
		})
	}
}

// paintedBy is what p paints: every widget, where, with its text and colors.
func paintedBy(p *ggui.Probe) []string {
	var painted []string
	p.OnInspect(func(f *inspect.Frame) {
		painted = nil
		f.DescribeAll()
		for i, n := range f.Nodes {
			if n.Name == "Component" {
				continue // which tells how often it was rebuilt
			}
			painted = append(painted, fmt.Sprintf("%s %q %.1f %v", n.Name, n.Label, n.Rect, f.Source.Fields(i)))
		}
	})
	p.Frame()
	p.OnInspect(func(*inspect.Frame) {})
	return painted
}

// The list is built anew for what its headings and drops go by, a session's
// folder and repository, and not for what its row follows.
func TestAgentListChangesWithWhereItsAgentsAre(t *testing.T) {
	m := newShortcutsTestModel(t)
	st := newSidebarState(m)
	at := func(edit func(*protocol.SessionInfo)) agentList {
		s := &protocol.SessionInfo{Id: "a", NodeId: "n1", Agent: "claude", Project: "/w/a", Repo: "/w/a", State: protocol.StateRunning}
		edit(s)
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		return signal.Untrack(func() agentList { return m.listAgents(st, 0, agentView{Group: agentGroupNone}) })
	}
	before := at(func(*protocol.SessionInfo) {})
	for name, c := range map[string]struct {
		edit func(*protocol.SessionInfo)
		same bool
	}{
		"status":  {func(s *protocol.SessionInfo) { s.Status = protocol.AgentWorking }, true},
		"name":    {func(s *protocol.SessionInfo) { s.Name = "ant" }, true},
		"branch":  {func(s *protocol.SessionInfo) { s.Branch = "fix" }, true},
		"machine": {func(s *protocol.SessionInfo) { s.NodeId = "n2" }, false},
		"folder":  {func(s *protocol.SessionInfo) { s.Project = "/w/b" }, false},
		"clone":   {func(s *protocol.SessionInfo) { s.Repo = "/w" }, false},
		"owner":   {func(s *protocol.SessionInfo) { s.Owner = "github.com/ant" }, false},
		"remote":  {func(s *protocol.SessionInfo) { s.Remote = "github.com/ant/a" }, false},
	} {
		if got := before.sameRows(at(c.edit)); got != c.same {
			t.Errorf("with another %s the list is the same: %v, want %v", name, got, c.same)
		}
	}
}

// An agent's status is one row's to show: what a change of it costs grows
// little with how many agents are listed.
func TestAStatusRebuildsOneAgentRow(t *testing.T) {
	cost := func(n int) float64 {
		m := newShortcutsTestModel(t)
		working := slices.Repeat([]*protocol.SessionInfo{nil}, n)
		for i := range working {
			working[i] = &protocol.SessionInfo{Id: fmt.Sprintf("s%07d", i), NodeId: "n1", Agent: "claude", Project: fmt.Sprintf("/w/p%d", i%5), State: protocol.StateRunning, Status: protocol.AgentWorking}
		}
		idle := slices.Clone(working)
		idle[0] = proto.CloneOf(working[0])
		idle[0].Status = protocol.AgentIdle
		signal.Set(m.sessions.Sessions, working)
		p := agentsProbe(m)
		defer p.Close()
		p.Frame()
		i := 0
		return testing.AllocsPerRun(10, func() {
			i++
			signal.Set(m.sessions.Sessions, pick(i%2 == 0, working, idle))
			p.Frame()
		})
	}
	if few, many := cost(20), cost(200); many > 4*few {
		t.Fatalf("a status change allocates %.0f times with 20 agents listed and %.0f with 200", few, many)
	}
}

func BenchmarkAgentStatusChange(b *testing.B) {
	for _, n := range []int{10, 50, 200, 500} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			b.Setenv("MAKO_HOME", b.TempDir())
			m := newModel(config.Default(), "")
			working := make([]*protocol.SessionInfo, n)
			for i := range working {
				working[i] = &protocol.SessionInfo{Id: fmt.Sprintf("s%07d", i), NodeId: "n1", Agent: "claude", Project: fmt.Sprintf("/w/p%d", i%20), State: protocol.StateRunning, Status: protocol.AgentWorking}
			}
			idle := slices.Clone(working)
			idle[0] = proto.CloneOf(working[0])
			idle[0].Status = protocol.AgentIdle
			signal.Set(m.sessions.Sessions, working)
			p := agentsProbe(m)
			defer p.Close()
			p.Frame()
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				signal.Set(m.sessions.Sessions, pick(i%2 == 0, idle, working))
				p.Frame()
			}
		})
	}
}

// On an opaque sidebar, agentsPanel fades overflowing lists with a direct
// bottom gradient scrim (zero offscreen layers) so working bot avatars and
// breathing activity dots offload cleanly to the compositor. On a transparent
// sidebar (behind-UI backdrop), it falls back to Canvas.FadeEdges only while
// more rows lie below the viewport.
func TestAgentsPanelFadeLayersAndOffload(t *testing.T) {
	t.Run("one space", func(t *testing.T) { testAgentsPanelFade(t, spaceList{}) })
	t.Run("dots of two spaces", func(t *testing.T) {
		testAgentsPanelFade(t, spaceList{Spaces: []space{{ID: "sp-other", Name: "Other"}}})
	})
}

func testAgentsPanelFade(t *testing.T, spaces spaceList) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	makeModel := func(n int) *model {
		m := newShortcutsTestModel(t)
		signal.Update(m.Prefs, func(p prefs) prefs { p.BotAvatar.Enabled = true; return p })
		sessions := make([]*protocol.SessionInfo, n)
		for i := range n {
			sessions[i] = &protocol.SessionInfo{
				Id: fmt.Sprintf("s%07d", i), NodeId: "n1", Agent: "claude",
				Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentWorking,
			}
		}
		signal.Set(m.sessions.Sessions, sessions)
		signal.Set(m.Spaces, spaces)
		return m
	}

	// 1. Opaque sidebar, overflowing list with working rows across both the
	// middle and the bottom 40px fade band: zero offscreen layers and full
	// compositor offload (0 FPS idle).
	m := makeModel(20)
	img := ggfx.NewImage(300, 360)
	defer img.Deallocate()
	p := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(agentsPanel(m, newSidebarState(m), 0)) }, ggui.Sz(300, 360))
	p.Draw(img)
	if got := p.Layers(); got != 0 {
		p.Close()
		t.Fatalf("opaque overflowing agentsPanel used %d offscreen layers, want 0", got)
	}
	p.Close()

	wp := ggui.NewWindowProbe(func() ggui.Widget { return m.themed(agentsPanel(m, newSidebarState(m), 0)) }, ggui.Sz(300, 360))
	defer wp.Close()
	wp.SetMotionCaps(ggui.MotionCaps{Tracks: true, Frames: true, ClipFade: true, ResidentSprites: true})
	var layers []ggui.MotionLayer
	wp.SetMotionHook(func(l []ggui.MotionLayer) bool { layers = slices.Clone(l); return true })
	wp.Step(0)
	// Advance past botavatar's seeded LoopStart intro so every visible working
	// SVG enters its infinite compositor loop.
	var fr ggui.WindowFrame
	for range 120 {
		now = now.Add(16 * time.Millisecond)
		fr = wp.Step(16 * time.Millisecond)
		if !fr.Next && fr.Wake.IsZero() && len(layers) >= 4 {
			break
		}
	}
	if len(layers) < 4 {
		t.Fatalf("working avatars + activityDots in overflowing agentsPanel published %d compositor layers, want >= 4", len(layers))
	}
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("offloaded working rows in agentsPanel still requested Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
	if idle := wp.Idle(16*time.Millisecond, 5*time.Second); len(idle) != 0 {
		t.Fatalf("offloaded overflowing agentsPanel ran %d frames during 5s idle, want 0", len(idle))
	}

	// 2. Transparent sidebar (behind-UI window backdrop): zero layers when
	// short or scrolled to bottom, one FadeEdges layer while overflowing.
	clearSidebar := func(w ggui.Widget) ggui.Widget {
		return ggui.WithEnv(func(env ggui.Env) ggui.Env {
			t := uitheme.From(env)
			return t.SetColor(skin.Sidebar, color.RGBA{}).Apply(env)
		}, w)
	}
	shortM := makeModel(2)
	ps := ggui.ProbeBuilder(func() ggui.Widget {
		return shortM.themed(clearSidebar(agentsPanel(shortM, newSidebarState(shortM), 0)))
	}, ggui.Sz(300, 360))
	ps.Draw(img)
	if got := ps.Layers(); got != 0 {
		ps.Close()
		t.Fatalf("transparent short agentsPanel used %d layers, want 0", got)
	}
	ps.Close()

	longM := makeModel(20)
	pl := ggui.ProbeBuilder(func() ggui.Widget {
		return longM.themed(clearSidebar(agentsPanel(longM, newSidebarState(longM), 0)))
	}, ggui.Sz(300, 360))
	defer pl.Close()
	pl.Draw(img)
	if got := pl.Layers(); got != 1 {
		t.Fatalf("transparent overflowing agentsPanel used %d layers, want 1 FadeEdges layer", got)
	}
	longM.chrome.agentScrolls[0].JumpTo(longM.chrome.agentScrolls[0].MaxOffset())
	pl.Draw(img)
	if got := pl.Layers(); got != 0 {
		t.Fatalf("transparent agentsPanel scrolled to bottom used %d layers, want 0", got)
	}
}

// No row is under the spaces' dots to be seen or clicked beside them, and the
// list still scrolls to its end under a row dragged to its foot.
func TestAgentsEndAboveTheSpaceDots(t *testing.T) {
	useEnglish(t)
	m := noProjectModel(t)
	var sessions []*protocol.SessionInfo
	for i := range 40 {
		sessions = append(sessions, idleIn(fmt.Sprintf("agent%02d", i), "/w/a"))
	}
	signal.Set(m.sessions.Sessions, sessions)
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupNone, true })
	p := newShortcutsProbe(t, m)
	m.newSpace("Other")
	m.setSpace(allSpace)
	settle := func() {
		for range 30 {
			p.Advance(16 * time.Millisecond)
			p.Frame()
		}
	}
	settle()
	var foot float64
	var rows []ggui.Found
	for _, f := range p.FindAll(ggui.RoleButton) {
		if strings.HasPrefix(f.Label, "agent") && f.Rect.Origin.X < 200 {
			rows = append(rows, f)
		}
		if f.Label == "Other" && f.Rect.Origin.X < 300 {
			foot = max(foot, f.Rect.Origin.Y)
		}
	}
	scroll := m.chrome.agentScrolls[m.spacesNow().Space]
	if len(rows) == 0 || foot == 0 || scroll.MaxOffset() < 100 {
		t.Fatalf("%d rows, the dots at %v, the list scrolls %v:\n%s", len(rows), foot, scroll.MaxOffset(), p.Semantics().String())
	}
	x := rows[0].Rect.Origin.X + 20
	active := m.layout.peekActiveTab()
	for y := foot + spaceDotsSide/2 - 6; y < foot+spaceDotsSide+spaceDotsFoot; y += 3 {
		p.Click(ggui.Pt(x, y))
		p.Frame()
		if got := m.layout.peekActiveTab(); got != active {
			t.Fatalf("beside the dots at %v, %v down, a click went to %q", foot, y, got)
		}
	}

	from := rows[0].Center()
	p.Press(from)
	for i := 1; i <= 10; i++ {
		p.Move(ggui.Pt(from.X, from.Y+(foot-4-from.Y)*float64(i)/10))
		p.Frame()
	}
	for range 400 {
		p.Advance(16 * time.Millisecond)
		p.Frame()
	}
	if got, end := scroll.Offset(), scroll.MaxOffset(); got < end-(agentListFoot-spaceDotsCover)-1 {
		t.Errorf("held at the foot, the row scrolled the list by %v of %v", got, end)
	}
	p.Release(ggui.Pt(from.X, foot-4))
	p.Frame()
}
