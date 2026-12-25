package gui

import (
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// windowView draws the window's layout document, again from the top when
// it changes. The default document draws the window as it was before
// there was one: see internal/layoutdoc.
func windowView(m *model) ggui.Widget {
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		kept := &keptNodes{scope: ggui.CurrentScope(), kept: map[string]*keptNode{}}
		build.OnCleanup(kept.disposeAll)
		return ggui.Remount(m.layout.ShownDoc, func(_ ggui.Build, d *layoutdoc.Doc) ggui.Widget {
			v := &layoutDraw{m: m, kept: kept}
			kept.pass++
			body := v.node(d.Root, true)
			kept.sweep()
			return surface.Widget(&workspaceFrame{child: body, chrome: m.chrome, adaptive: standardPanels(d.Root)})
		})
	})
}

// Leave custom layout documents in control of their own sizing.
func standardPanels(root *layoutdoc.Node) bool {
	if root.Kind != layoutdoc.KindRow || len(root.Children) != 3 || root.Children[1].Grow == 0 {
		return false
	}
	a, b := root.Children[0], root.Children[2]
	return a.Collapsible && b.Collapsible && a.Sized() && b.Sized() &&
		(a.ID == layoutdoc.SidebarNode && b.ID == layoutdoc.DetailsNode || a.ID == layoutdoc.DetailsNode && b.ID == layoutdoc.SidebarNode)
}

type workspaceFrame struct {
	child    ggui.Widget
	chrome   *chromeState
	adaptive bool
}

func (w *workspaceFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	const minWorkspace = 396
	budget := float64(ggui.Unbounded)
	if w.adaptive {
		budget = max(c.MaxW-minWorkspace, 0)
	}
	signal.Set(w.chrome.panelBudget, budget)
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *workspaceFrame) Paint(dst *ggui.Canvas, r ggui.Rect) { dst.Paint(w.child, r) }

// leadingNode is the ID of the first child in d's root row, or "" when
// d's root is not a non-empty row.
func leadingNode(d *layoutdoc.Doc) string {
	if d == nil || d.Root == nil || d.Root.Kind != layoutdoc.KindRow || len(d.Root.Children) == 0 {
		return ""
	}
	return d.Root.Children[0].ID
}

// sidebarsSwapped reports whether d's root row places the details panel
// before the sidebar panel.
func sidebarsSwapped(d *layoutdoc.Doc) bool {
	if d == nil || d.Root == nil || d.Root.Kind != layoutdoc.KindRow {
		return false
	}
	sidebar, details := -1, -1
	for i, c := range d.Root.Children {
		switch c.ID {
		case layoutdoc.SidebarNode:
			sidebar = i
		case layoutdoc.DetailsNode:
			details = i
		}
	}
	return sidebar >= 0 && details >= 0 && details < sidebar
}

// leadingPanelOpen reports whether any panel before the growing child in
// d's root row is open (and thus occupying the window's left edge).
func (m *model) leadingPanelOpen(d *layoutdoc.Doc) bool {
	if d == nil || d.Root == nil || d.Root.Kind != layoutdoc.KindRow {
		return false
	}
	for _, c := range d.Root.Children {
		if c.Grow > 0 {
			return false
		}
		if standardPanels(d.Root) {
			return m.chrome.panelVisible(c.ID == layoutdoc.DetailsNode)
		}
		if !c.Sized() || !c.Collapsible || signal.Get(m.nodeState(c).open) {
			return true
		}
	}
	return false
}

// layoutDraw draws one document.
type layoutDraw struct {
	m    *model
	kept *keptNodes
}

func (v *layoutDraw) node(n *layoutdoc.Node, root bool) ggui.Widget {
	switch n.Kind {
	case layoutdoc.KindRow, layoutdoc.KindColumn:
		return v.line(n, root)
	case layoutdoc.KindStack:
		return v.stack(n)
	case layoutdoc.KindPanes:
		return v.kept.node(n, leafKey(n), func(*keptNode) ggui.Widget { return workspaceCenterView(v.m) }).widget
	}
	return v.blockNode(nil, n, true).widget
}

// isDynamicBlock reports whether a block name comes from a plugin or an agent,
// whose registration may appear or disappear at runtime.
func isDynamicBlock(name string) bool {
	return strings.HasPrefix(name, "plugin:") || strings.HasPrefix(name, "agent:")
}

// blockNode is the kept part of a block, in stackNode or on its own.
func (v *layoutDraw) blockNode(stackNode, child *layoutdoc.Node, solo bool) *keptNode {
	in := ""
	if solo && stackNode != nil { // its header moves it out of the stack by ID
		in = stackNode.ID
	}
	return v.kept.node(child, leafKey(child, solo, in), func(kn *keptNode) ggui.Widget {
		return v.renderBlockNode(stackNode, child, blockPlace{Solo: solo}, func(fn func() []ui.MenuEntry) { kn.menu = fn })
	})
}

// renderBlockNode draws a block node inside its placement chrome (solo dock
// header when at.Solo and chromePanel, tabbed page when !at.Solo and
// chromePanel, bare Body for chromeBare). For plugin/agent blocks it reacts to
// v.m.blocks.rev so missing blocks seamlessly appear once registered.
// If onMenu is non-nil, it receives the built blockView's Menu callback.
func (v *layoutDraw) renderBlockNode(stackNode, child *layoutdoc.Node, at blockPlace, onMenu func(func() []ui.MenuEntry)) ggui.Widget {
	build := func() ggui.Widget {
		def, ok := v.m.layout.blocks.lookup(child.Block)
		if !ok {
			if onMenu != nil {
				onMenu(nil)
			}
			if isDynamicBlock(child.Block) {
				return missingPluginBlock(v.m, child.Block)
			}
			return missingBlock(child.Block)
		}
		bv := def.Build(v.m, child.Props, at)
		if onMenu != nil {
			onMenu(bv.Menu)
		}
		if def.Chrome == chromePanel {
			if at.Solo {
				return soloPanel(v.m, stackNode, child, def, bv)
			}
			return tabbedPage(bv)
		}
		return bv.Body
	}
	if def, ok := v.m.layout.blocks.lookup(child.Block); (ok && def.Dynamic) || (!ok && isDynamicBlock(child.Block)) {
		return ggui.View(v.m.layout.blocks.revOf(child.Block), func(int) ggui.Widget { return build() })
	}
	return build()
}

// line draws a row or a column: a sized child as a panel that slides and
// resizes, a growing one sharing the room left, the rest as tall or wide
// as they are. A line divides two children neither of which is a panel,
// whose edge is one. A line other than the root is drawn on the
// workspace's surface; the root is not, so that the window's backdrop
// shows through the sidebar.
func (v *layoutDraw) line(n *layoutdoc.Node, root bool) ggui.Widget {
	vertical := n.Kind == layoutdoc.KindColumn
	kids := make([]ggui.Widget, 0, 2*len(n.Children))
	grown := false
	for i, c := range n.Children {
		if i > 0 && !c.Sized() && !n.Children[i-1].Sized() {
			kids = append(kids, pick(vertical, hline(), vline()))
		}
		switch {
		case c.Sized():
			kids = append(kids, v.panel(c, vertical, grown, root && !vertical && i == 0))
		case c.Grow > 0:
			grown = true
			if c.Grow == 1 {
				kids = append(kids, widget.Expanded(v.node(c, false)))
			} else {
				kids = append(kids, widget.Flex(v.node(c, false), c.Grow))
			}
		default:
			kids = append(kids, v.node(c, false))
		}
	}
	var w ggui.Widget
	if vertical {
		col := widget.Column(kids...).Stretch()
		if n.Gap > 0 {
			col = col.Gap(n.Gap)
		}
		w = col
	} else {
		row := widget.Row(kids...).Stretch()
		if n.Gap > 0 {
			row = row.Gap(n.Gap)
		}
		w = row
	}
	if root {
		return w
	}
	return widget.Box(w).Fill(skin.Surface0)
}

// panel draws a sized child of a line: as wide (or tall) as its state
// says, with an edge on the side toward the line's growing child that
// drags to resize it, sliding shut and open when it is collapsible.
// trailing says it comes after the growing child: on the right, or at
// the bottom. leading says it sits at the window's top-left corner.
// A block is built in a component of its own, which owns what it makes.
func (v *layoutDraw) panel(n *layoutdoc.Node, vertical, trailing, leading bool) ggui.Widget {
	st := v.m.nodeState(n)
	var open ggui.Readable[bool] = ggui.Const(true)
	if n.Collapsible {
		open = st.open
	}
	arrange := func(b blockView) ggui.Widget {
		edge := v.edge(st, b.Edge, vertical, trailing)
		content := b.Body
		if leading && n.ID != layoutdoc.SidebarNode && n.Block != layoutdoc.BlockSidebar {
			content = underTitlebar(v.m, content)
		}
		body := widget.Expanded(content)
		if vertical {
			return widget.Column(pick(trailing, []ggui.Widget{edge, body}, []ggui.Widget{body, edge})...).Stretch()
		}
		return widget.Row(pick(trailing, []ggui.Widget{edge, body}, []ggui.Widget{body, edge})...).Stretch()
	}
	var child ggui.Widget
	if n.Kind == layoutdoc.KindBlock {
		build := func(*keptNode) ggui.Widget {
			if !isDynamicBlock(n.Block) {
				if def, ok := v.m.layout.blocks.lookup(n.Block); ok {
					bv := def.Build(v.m, n.Props, blockPlace{Solo: true})
					body := bv.Body
					if def.Chrome == chromePanel {
						body = soloPanel(v.m, nil, n, def, bv)
					}
					return arrange(blockView{Body: body, Edge: bv.Edge})
				}
			}
			return arrange(blockView{Body: v.renderBlockNode(nil, n, blockPlace{Solo: true}, nil)})
		}
		if n.ID == layoutdoc.SidebarNode || n.ID == layoutdoc.DetailsNode {
			child = v.kept.node(n, leafKey(n, vertical, trailing, leading), build).widget
		} else { // its edge is of a state made anew with each document
			child = ggui.Component(func(ggui.Build) ggui.Widget { return build(nil) })
		}
	} else {
		child = arrange(blockView{Body: v.node(n, false)})
	}
	if n.ID == layoutdoc.DetailsNode {
		// A sidebar page's aside stands in the right panel while the page
		// is open (see asideOf). What the panel holds is built once and
		// kept, so it comes back as it was left.
		own := child
		child = ggui.Remount(activeAsideDerived(v.m, v.m.chrome.SidebarPage), func(_ ggui.Build, name string) ggui.Widget {
			if name == "" {
				return own
			}
			return arrange(blockView{Body: asidePanelView(v.m, name)})
		})
		child = surface.Widget(&panelKeys{m: v.m, child: child})
	}
	var limit ggui.Readable[float64] = ggui.Const(float64(ggui.Unbounded))
	if !vertical && n.Collapsible && (n.ID == layoutdoc.SidebarNode || n.ID == layoutdoc.DetailsNode) {
		open = ggui.Derived(func(read ggui.Read) bool { return v.m.chrome.panelVisible(n.ID == layoutdoc.DetailsNode) })
		limit = v.m.chrome.panelBudget
	}
	width := ggui.Combine(st.size, limit, func(s, maxWidth float64) float64 { return min(s+panelEdgeWidth, maxWidth) })
	d := newDrawer(child, open, width, trailing)
	d.vertical = vertical
	return surface.Widget(d)
}

// edge is a panel's edge: a line along the side toward the growing child
// on face, the block's or the workspace's surface, which drags to resize
// the panel, keeping the size when the drag ends.
func (v *layoutDraw) edge(st *nodeState, face func(ggui.Widget, bool) ggui.Widget, vertical, trailing bool) ggui.Widget {
	var line ggui.Widget
	switch {
	case vertical && trailing:
		line = widget.Column(hline(), widget.Spacer()).Stretch()
	case vertical:
		line = widget.Column(widget.Spacer(), hline()).Stretch()
	case trailing:
		line = widget.Row(vline(), widget.Spacer()).Stretch()
	default:
		line = widget.Row(widget.Spacer(), vline()).Stretch()
	}
	if face == nil {
		face = func(line ggui.Widget, vertical bool) ggui.Widget { return edgeBox(line, vertical).Fill(skin.Surface0) }
	}
	return resizeEdge(v.m, face(line, vertical), st, pick(trailing, -1.0, 1.0), vertical)
}

// resizeEdge has edge drag st's size within its bounds: larger as it
// moves the way dir says, 1 for right or down, and kept in the settings
// when the drag ends.
func resizeEdge(m *model, edge ggui.Widget, st *nodeState, dir float64, vertical bool) ggui.Widget {
	var from, start, limit float64
	along := func(p ggui.Point) float64 { return pick(vertical, p.Y, p.X) }
	return widget.Pointer(edge).Cursor(pick(vertical, ggui.CursorShapeNSResize, ggui.CursorShapeEWResize)).
		OnDown(func(ev ggui.PointerEvent) {
			limit = st.hi
			// Start from the visible edge even if a wider size was saved.
			if !vertical && (st.size == m.chrome.SidebarWidth || st.size == m.chrome.DetailsWidth) {
				limit = min(limit, signal.Peek(m.chrome.panelBudget)-panelEdgeWidth)
				signal.Set(m.chrome.preferDetails, st.size == m.chrome.DetailsWidth)
			}
			from, start = along(ev.Pos), min(signal.Peek(st.size), limit)
		}).
		OnDrag(func(ev ggui.PointerEvent) {
			signal.Set(st.size, max(st.lo, min(start+dir*(along(ev.Pos)-from), limit)))
		}).
		OnUp(func(ggui.PointerEvent) {
			s := signal.Peek(st.size)
			signal.Update(m.Prefs, func(p prefs) prefs { st.keep(&p, s); return p })
		})
}

// stack draws a stack: when it holds a single panel block it renders the
// unified solo dock header; with two or more children it draws the tab strip
// over the active page. Each block is built once, so it keeps its scroll and
// open folders across tabs.
func (v *layoutDraw) stack(n *layoutdoc.Node) ggui.Widget {
	if len(n.Children) == 1 {
		return v.blockNode(n, n.Children[0], true).widget
	}
	st := v.m.nodeState(n)
	pages := make([]ggui.Widget, len(n.Children))
	menuRefs := make([]func() []ui.MenuEntry, len(n.Children))
	for i, c := range n.Children {
		page := v.blockNode(n, c, false)
		pages[i] = page.widget
		menuRefs[i] = func() []ui.MenuEntry {
			if page.menu != nil {
				return page.menu()
			}
			return nil
		}
	}
	shown := ggui.Map(st.active, func(name string) int { return layoutdoc.StackIndex(n, name) })
	labels := ggui.Derived(func(read ggui.Read) []string {
		read.Get(v.m.layout.blocks.rev) // a plugin's block's title comes with it
		out := make([]string, len(n.Children))
		for i, c := range n.Children {
			def, _ := v.m.layout.blocks.lookup(c.Block)
			out[i] = blockLabel(v.m, def, c.Block)
		}
		return out
	}).WithEqual(slices.Equal)
	choose := func(i int) { signal.Set(st.active, n.Children[i].Block) }
	beside := func(by int) int { return signal.Peek(shown) + by }
	swipe := newPageSwipe(v.m,
		func(by int) bool { return beside(by) >= 0 && beside(by) < len(n.Children) },
		func(by int) { choose(beside(by)) })
	body := widget.Stack(
		swipe.areaOverWeb(v.m, swipePages(swipe, shown, pages)),
		ggui.If(v.m.layout.StackDragging, func() ggui.Widget { return surface.Widget(newStackDropZones(v.m, n)) }),
	).Expand()
	return widget.Box(widget.Column(
		ggui.View(labels, func(l []string) ggui.Widget { return stackTabs(v.m, n, shown, choose, l, menuRefs) }),
		hline(),
		widget.Expanded(body),
	).Stretch()).Fill(skin.Surface0)
}
