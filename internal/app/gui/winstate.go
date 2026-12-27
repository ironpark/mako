package gui

import (
	"maps"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// What a document sets is the window's defaults; what this device made of
// them is kept apart, by node ID, and is never written into the document:
// whether a collapsible node is open, the size its edge was dragged to,
// and the tab a stack shows. The sidebar's and the right panel's are kept
// as they were before the document, in the model's fields and gui.json's
// sidebar_width and details_width, so a window of an older build reads the
// same widths; every other node's size is kept in gui.json's layout_sizes.
// A size of 0 is none kept: the document's applies.

// nodeState is a node's state on this device.
type nodeState struct {
	kind    string
	sizeKey string
	open    *ggui.StateValue[bool]
	size    *ggui.StateValue[float64]
	active  *ggui.StateValue[string] // a stack's block shown
	lo, hi  float64                  // the size an edge drags within
	kept    func(p prefs) float64    // the size kept, 0 for none
	keep    func(p *prefs, size float64)
}

// layoutSizeKey scopes a node's saved size in Prefs.LayoutSizes by layout
// document name, keeping bare node IDs for the default layout so existing
// gui.json files stay compatible while named Space layouts stay isolated.
func layoutSizeKey(docName, id string) string {
	if docName == "" || docName == layoutdoc.DefaultName {
		return id
	}
	return docName + ":" + id
}

func newDynamicNodeState(n *layoutdoc.Node, docName string, p prefs) *nodeState {
	key := layoutSizeKey(docName, n.ID)
	st := &nodeState{
		kind:    n.Kind,
		sizeKey: key,
		open:    ggui.State(true),
		active:  ggui.State(n.ActiveBlock()),
		lo:      minPanelSize,
		hi:      maxPanelSize,
		kept:    func(p prefs) float64 { return p.LayoutSizes[key] },
		keep: func(p *prefs, size float64) {
			p.LayoutSizes = maps.Clone(p.LayoutSizes)
			if p.LayoutSizes == nil {
				p.LayoutSizes = map[string]float64{}
			}
			p.LayoutSizes[key] = size
		},
	}
	st.size = ggui.State(st.resting(n, p))
	return st
}

func stackHasBlock(n *layoutdoc.Node, block string) bool {
	if n == nil || n.Kind != layoutdoc.KindStack || block == "" {
		return false
	}
	for _, c := range n.Children {
		if c.Block == block {
			return true
		}
	}
	return false
}

// The bounds an edge drags a node's size within, but for the sidebar's
// and the right panel's, which keep their own.
const minPanelSize, maxPanelSize = 80, 1600

// builtinNodeStates are the states of the sidebar and the right panel,
// the model's own, whatever document places them.
func (m *model) builtinNodeStates() map[string]*nodeState {
	return map[string]*nodeState{
		layoutdoc.SidebarNode: {open: m.chrome.SidebarOpen, size: m.chrome.SidebarWidth, active: ggui.State(""), lo: minSidebarWidth, hi: maxSidebarWidth,
			kept: func(p prefs) float64 { return p.SidebarWidth },
			keep: func(p *prefs, w float64) { p.SidebarWidth = w }},
		layoutdoc.DetailsNode: {open: m.chrome.DetailsOpen, size: m.chrome.DetailsWidth, active: m.chrome.DetailTab, lo: minDetailsWidth, hi: maxDetailsWidth,
			kept: func(p prefs) float64 { return p.DetailsWidth },
			keep: func(p *prefs, w float64) { p.DetailsWidth = w }},
	}
}

// nodeState is n's state, made the first time it is asked for.
func (m *model) nodeState(n *layoutdoc.Node) *nodeState {
	return m.layout.nodeState(n, m.shownLayoutNameNow(), signal.Peek(m.Prefs))
}

// resting is the size n takes until its edge is dragged: the one kept, or
// the document's, within the edge's bounds.
func (st *nodeState) resting(n *layoutdoc.Node, p prefs) float64 {
	size := st.kept(p)
	if size == 0 {
		size = n.Size
	}
	return min(max(size, st.lo), st.hi)
}

// restingSize is the size the node of the ID takes until its edge is
// dragged, or fallback when the document does not size it.
func (m *model) restingSize(id string, fallback float64) float64 {
	return m.layout.restingSize(id, m.shownLayoutNameNow(), signal.Peek(m.Prefs), fallback)
}

// setWindowDoc shows d: the sizes not dragged on this device follow it,
// a stack shows d's active tab where d changed the stack or what it
// showed is gone, and surviving per-device node states are preserved.
func (m *model) setWindowDoc(d *layoutdoc.Doc) {
	m.layout.setWindowDoc(d, m.shownLayoutNameNow(), signal.Peek(m.Prefs), false)
}

// changedStack says whether stack n differs from what it was, p: its
// blocks or the one it shows first.
func changedStack(p, n *layoutdoc.Node) bool {
	if p == nil || p.Kind != n.Kind || p.Active != n.Active || len(p.Children) != len(n.Children) {
		return true
	}
	for i, c := range n.Children {
		if p.Children[i].Block != c.Block {
			return true
		}
	}
	return false
}

// blockShown says whether the window shows the block: placed by the
// document, every collapsible node it is in open, and every stack showing
// it. Read in an effect, it follows them all.
func (m *model) blockShown(name string) bool {
	path := m.layout.winDoc().BlockPath(name)
	if path == nil {
		return false
	}
	for i, n := range path {
		if n.Collapsible && (n.ID == layoutdoc.SidebarNode || n.ID == layoutdoc.DetailsNode) && !m.chrome.panelVisible(n.ID == layoutdoc.DetailsNode) {
			return false
		}
		if n.Collapsible && !signal.Get(m.nodeState(n).open) {
			return false
		}
		// A sidebar page's aside stands in the right panel, over what it holds.
		if n.ID == layoutdoc.DetailsNode && n.Sized() && activeAside(m, m.chrome.SidebarPage) != "" {
			return false
		}
		if n.Kind == layoutdoc.KindStack && n.Children[layoutdoc.StackIndex(n, signal.Get(m.nodeState(n).active))] != path[i+1] {
			return false
		}
	}
	return true
}

// blockShownIn says whether sw (or the main window when sw == nil) currently
// shows the block. Read in an effect, it tracks panel visibility and active
// stack tabs.
func (m *model) blockShownIn(sw *spaceWindowState, name string) bool {
	if sw == nil {
		return m.blockShown(name)
	}
	if !signal.Get(sw.detailsOpenState()) {
		return false
	}
	if sw.sidebarPage != nil && activeAside(m, sw.sidebarPage) != "" {
		return false
	}
	src := m.spaceWinSource(sw.spaceID)
	doc := m.spaceWinDocFor(sw, src)
	path := doc.BlockPath(name)
	if path == nil {
		doc = layoutdoc.Default()
		path = doc.BlockPath(name)
	}
	if path == nil {
		return false
	}
	// Only blocks under DetailsNode are hosted in a Space window's details panel.
	inDetails := false
	for i, n := range path {
		if n.ID == layoutdoc.DetailsNode {
			inDetails = true
		}
		if !inDetails {
			continue
		}
		if n.ID != layoutdoc.DetailsNode && n.Collapsible && !signal.Get(m.nodeStateIn(sw, src.name, n).open) {
			return false
		}
		if n.Kind == layoutdoc.KindStack && i+1 < len(path) &&
			n.Children[layoutdoc.StackIndex(n, signal.Get(m.nodeStateIn(sw, src.name, n).active))] != path[i+1] {
			return false
		}
	}
	return inDetails
}

// revealBlock shows the block wherever the document placed it: the nodes
// it is in opened, and its stack showing it.
func (m *model) revealBlock(name string) {
	// One open as the sidebar page, or beside it as its aside, moves to its
	// panel rather than show twice.
	if signal.Untrack(func() bool { return onSidebarPage(m, name) }) {
		m.clearSidebarPage()
	}
	for _, n := range signal.Peek(m.layout.WinDoc).BlockPath(name) {
		if n.ID == layoutdoc.SidebarNode || n.ID == layoutdoc.DetailsNode {
			signal.Set(m.chrome.preferDetails, n.ID == layoutdoc.DetailsNode)
		}
	}
	m.layout.revealBlock(name, m.shownLayoutNameNow(), signal.Peek(m.Prefs))
}
