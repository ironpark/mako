package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// In the narrowest sidebar the agents' heading keeps its buttons, and the
// filter its cells, side by side in the sidebar.
func TestAgentsHeadingFitsANarrowSidebar(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", Agent: "claude", State: protocol.StateRunning}})
	// Larger text stands in for a wide interface font.
	signal.Update(m.appearance, func(a windowAppearance) windowAppearance { a.scale = 1.25; return a })
	p := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(sidebar(m)) }, ggui.Sz(minSidebarWidth, 900))
	t.Cleanup(p.Close)
	p.Frame()
	find := func(role ggui.Role, name string) ggui.Rect {
		t.Helper()
		n, ok := p.Semantics().Find(role, name)
		if !ok || n.Offscreen {
			t.Fatalf("no %q in view:\n%s", name, p.Semantics())
		}
		return n.Rect
	}
	// A rectangle is cut where the sidebar ends: a button that runs past
	// it is narrower than it is high.
	if add := find(ggui.RoleButton, "New session").Size; add.W < add.H {
		t.Errorf("New session is cut to %v", add)
	}
	end := 0.0
	for _, f := range agentFilters {
		r := find(ggui.RoleButton, agentFilterLabels[f])
		if r.Origin.X < end {
			t.Errorf("%s starts at %v, under the cell that ends at %v", agentFilterLabels[f], r.Origin.X, end)
		}
		end = r.Origin.X + r.Size.W
	}
}
