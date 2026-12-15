package gui

import (
	"reflect"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A document's sizes are defaults: a width this device kept wins over
// them, the sidebar's and the right panel's where gui.json always kept
// them, and none kept is 0 there, the document's.
func TestSizesKeptOnTheDeviceOverrideTheDocuments(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	if signal.Peek(m.chrome.SidebarWidth) != sidebarWidth || signal.Peek(m.chrome.DetailsWidth) != detailsWidth {
		t.Fatalf("widths %v and %v with none kept", signal.Peek(m.chrome.SidebarWidth), signal.Peek(m.chrome.DetailsWidth))
	}
	if p := signal.Peek(m.Prefs); p.SidebarWidth != 0 || p.DetailsWidth != 0 {
		t.Fatalf("the defaults were kept as the device's: %v, %v", p.SidebarWidth, p.DetailsWidth)
	}

	t.Setenv("MAKO_HOME", t.TempDir())
	if err := savePrefs(prefs{DetailsWidth: 333, LayoutSizes: map[string]float64{"bottom": 250, "gone": -1}}.normalized()); err != nil {
		t.Fatal(err)
	}
	m = newModel(config.Default(), "")
	withLayout(t, `{"version":1,"root":{"id":"window","row":[
		{"id":"sidebar","block":"mako.sidebar","size":600,"collapsible":true},
		{"id":"workspace","column":[{"panes":"main","grow":1},{"id":"bottom","block":"mako.git","size":200}],"grow":1},
		{"id":"details","stack":["mako.files"],"size":400}]}}`)(m)
	doc := m.layout.peekWinDoc()
	if signal.Peek(m.chrome.SidebarWidth) != maxSidebarWidth {
		t.Errorf("the sidebar is %v wide, not its widest for a document's 600", signal.Peek(m.chrome.SidebarWidth))
	}
	if signal.Peek(m.chrome.DetailsWidth) != 333 {
		t.Errorf("the right panel is %v wide, not as kept", signal.Peek(m.chrome.DetailsWidth))
	}
	bottom := m.nodeState(doc.Node("bottom"))
	if signal.Peek(bottom.size) != 250 {
		t.Errorf("the bottom block is %v tall, not as kept", signal.Peek(bottom.size))
	}
	if _, ok := signal.Peek(m.Prefs).LayoutSizes["gone"]; ok {
		t.Error("a size below 0 was kept")
	}

	// Dragged, a size is kept by the node's ID; the document is not
	// written.
	signal.Update(m.Prefs, func(p prefs) prefs { bottom.keep(&p, 180); return p })
	if signal.Peek(m.Prefs).LayoutSizes["bottom"] != 180 || doc.Node("bottom").Size != 200 {
		t.Fatalf("kept %v, document %v", signal.Peek(m.Prefs).LayoutSizes, doc.Node("bottom").Size)
	}

	// Another document moves the sizes not kept, and only those.
	signal.Update(m.Prefs, func(p prefs) prefs { p.LayoutSizes = nil; return p })
	next := layoutdoc.Default()
	next.Root.Children[0].Size = 300
	next.Root.Children[2].Size = 500
	m.setWindowDoc(next)
	if signal.Peek(m.chrome.SidebarWidth) != 300 || signal.Peek(m.chrome.DetailsWidth) != 333 {
		t.Fatalf("widths %v and %v after another document", signal.Peek(m.chrome.SidebarWidth), signal.Peek(m.chrome.DetailsWidth))
	}
}

// The sidebar's edge drags its width, kept in gui.json's sidebar_width as
// before, and its width stays within its bounds.
func TestDraggingAnEdgeKeepsTheSize(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := windowProbe(t, windowView, nil)
	at := ggui.Pt(sidebarWidth+panelEdgeWidth/2, 400)
	p.Press(at)
	p.Move(ggui.Pt(at.X+30, at.Y))
	p.Release(ggui.Pt(at.X+30, at.Y))
	if signal.Peek(m.chrome.SidebarWidth) != sidebarWidth+30 || signal.Peek(m.Prefs).SidebarWidth != sidebarWidth+30 {
		t.Fatalf("width %v, kept %v", signal.Peek(m.chrome.SidebarWidth), signal.Peek(m.Prefs).SidebarWidth)
	}
	p.Press(ggui.Pt(sidebarWidth+30+panelEdgeWidth/2, 400))
	p.Move(ggui.Pt(1200, 400))
	p.Release(ggui.Pt(1200, 400))
	if signal.Peek(m.chrome.SidebarWidth) != maxSidebarWidth {
		t.Fatalf("dragged past its widest to %v", signal.Peek(m.chrome.SidebarWidth))
	}
}

// Resetting the layout shows the default document at once, whether the
// daemon is there to hear of it or not: the space shown goes back to the
// default document, and, showing it, the default to the built-in one; a
// change staged is turned down.
func TestResettingTheLayoutShowsTheDefault(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	withLayout(t, `{"version":1,"root":{"id":"r","row":[{"panes":"main","grow":1},"mako.git"]}}`)(m)
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Spaces = []space{{ID: "work", Name: "Work", Layout: "focus"}}
		l.WindowLayouts["focus"] = l.WindowLayouts[layoutdoc.DefaultName]
		return l
	})
	m.setSpace(1)
	signal.Set(m.layout.LayoutStage, &protocol.LayoutStage{Id: "s", Document: "focus", Phase: protocol.LayoutKeep})
	m.resetWindowDoc()
	l := signal.Peek(m.Spaces)
	if l.Spaces[0].Layout != "" || l.WindowLayouts[layoutdoc.DefaultName] == nil || m.layout.peekStage() != nil {
		t.Fatalf("reset in a space of a document of its own: %+v, stage %v", l, m.layout.peekStage())
	}
	m.resetWindowDoc()
	m.showWindowLayout(winSource{body: string(signal.Peek(m.Spaces).WindowLayouts[layoutdoc.DefaultName])})
	if l := signal.Peek(m.Spaces); l.WindowLayouts[layoutdoc.DefaultName] != nil || l.WindowLayouts["focus"] == nil || !reflect.DeepEqual(m.layout.peekWinDoc(), layoutdoc.Default()) {
		t.Fatalf("reset of the default: %v", l.WindowLayouts)
	}
}
