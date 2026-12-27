package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// The shortcuts in the agents list stay where they are, in line, as the
// pointer comes over a row, whose buttons then show, and as it is clicked.
func TestShortcutsStayPutUnderThePointer(t *testing.T) {
	for _, compact := range []bool{true, false} {
		m := newShortcutsTestModel(t)
		signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
		m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentCompact = agentSortName, compact })
		p := newShortcutsProbe(t, m)
		m.newLaunch(newSession{NodeID: "n1", Project: "/w/app"})

		labels := agentSlotLabels(signal.Peek(m.Prefs), nil)[:3]
		painted := map[string]float64{}
		p.OnInspect(func(f *inspect.Frame) {
			f.DescribeAll()
			clear(painted)
			for _, n := range f.Nodes {
				if n.Name == "Text" {
					painted[n.Label] = n.Rect.Origin.X
				}
			}
		})
		p.Frame()
		want := painted[labels[0]]
		check := func(when string) {
			t.Helper()
			for range 3 {
				p.Frame()
				for _, label := range labels {
					if x, ok := painted[label]; !ok || x != want {
						t.Fatalf("compact %v, %s: %s is at %v, %v, want %v", compact, when, label, x, ok, want)
					}
				}
			}
		}
		check("at rest")
		row, ok := p.FindSemantics(ggui.RoleButton, "ant")
		if !ok {
			t.Fatalf("no row:\n%s", p.Semantics())
		}
		at := row.Rect.Origin.Add(ggui.Pt(60, row.Rect.Size.H/2))
		p.Move(at)
		check("hovered")
		if _, ok := p.FindSemantics(ggui.RoleButton, "Close ant"); !ok {
			t.Fatalf("no buttons on hover:\n%s", p.Semantics())
		}
		p.Press(at)
		check("pressed")
		p.Release(at)
		check("clicked")
		if got := m.layout.peekActiveTab(); got != "ant000000" {
			t.Fatalf("the click went to %q", got)
		}
		p.Move(at.Add(ggui.Pt(1, 0)))
		check("moved on")
	}
}

// In a compact, ungrouped list with a long project name at narrow sidebar
// widths, the optional project tag shrinks before the shortcut label is
// clipped.
func TestCompactNarrowRowKeepsShortcutFullWidth(t *testing.T) {
	for _, width := range []float64{220, 260, sidebarWidth} {
		m := newShortcutsTestModel(t)
		sessions := slotSessions("ant", "bee")
		for _, s := range sessions {
			s.Project = "/w/extra-long-project-name-sample"
		}
		signal.Set(m.sessions.Sessions, sessions)
		m.setAgentView(func(p *prefs) {
			p.AgentGroup = agentGroupNone
			p.AgentSort = agentSortName
			p.AgentCompact = true
		})

		// Measure the unclipped shortcut width at a generous sidebar width first.
		var wideW float64
		measure := func(w float64) (hintW float64, ok bool) {
			p := ggui.NewProbe(m.themed(agentsPanel(m, newSidebarState(m), 0)), ggui.Sz(w, 600))
			t.Cleanup(p.Close)
			labels := agentSlotLabels(signal.Peek(m.Prefs), nil)
			p.OnInspect(func(f *inspect.Frame) {
				f.DescribeAll()
				for _, n := range f.Nodes {
					if n.Name == "Text" && n.Label == labels[0] {
						hintW, ok = n.Rect.Size.W, true
					}
				}
			})
			p.Frame()
			return hintW, ok
		}
		wideW, ok := measure(420)
		if !ok || wideW <= 0 {
			t.Fatalf("width %v: baseline shortcut label not painted", width)
		}
		gotW, ok := measure(width)
		if !ok || gotW < wideW-0.5 {
			t.Fatalf("width %v: shortcut label clipped to %.2f px (want %.2f px)", width, gotW, wideW)
		}
	}
}
