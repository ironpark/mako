package gui

import (
	"math"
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
			v := &layoutDraw{m: m, kept: kept, docName: m.shownLayoutNameNow()}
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

// spaceWindowDetailsPanel draws the right details panel of a Space window
// using the Space's layout document (Files, Source Control, Agents, plugins,
// etc.), or an active sidebar page's aside.
func spaceWindowDetailsPanel(m *model, sw *spaceWindowState) ggui.Widget {
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		kept := &keptNodes{scope: ggui.CurrentScope(), kept: map[string]*keptNode{}}
		build.OnCleanup(kept.disposeAll)
		src := ggui.Derived(func(read ggui.Read) spaceWinSourceKey { return m.spaceWinSource(sw.spaceID) })
		return ggui.Remount(src, func(_ ggui.Build, s spaceWinSourceKey) ggui.Widget {
			d := m.spaceWinDocFor(sw, s)
			sw.syncNodeStates(d, s.name, signal.Peek(m.Prefs))
			kept.pass++
			n := d.Node(layoutdoc.DetailsNode)
			if n == nil || !n.Sized() {
				kept.sweep()
				return widget.EmptyBox()
			}
			ownVis := ggui.Derived(func(read ggui.Read) bool {
				if !read.Get(sw.detailsOpenState()) {
					return false
				}
				if sw.sidebarPage != nil && activeAside(m, sw.sidebarPage) != "" {
					return false
				}
				return true
			})
			v := &layoutDraw{m: m, kept: kept, sw: sw, docName: s.name, vis: ownVis}
			var own ggui.Widget
			if n.Kind == layoutdoc.KindBlock {
				own = v.blockNode(nil, n, true).widget
			} else {
				own = v.node(n, false)
			}
			kept.sweep()
			body := own
			if sw.sidebarPage != nil {
				body = ggui.Remount(activeAsideDerived(m, sw.sidebarPage), func(_ ggui.Build, name string) ggui.Widget {
					if name == "" {
						return own
					}
					return asidePanelViewIn(m, name, sw)
				})
			}
			open := ggui.Derived(func(read ggui.Read) bool {
				if sw.sidebarPage != nil && activeAside(m, sw.sidebarPage) != "" {
					return true
				}
				return read.Get(sw.detailsOpenState())
			})
			return ggui.If(open, func() ggui.Widget {
				return widget.Row(
					spaceWindowDetailsEdge(sw),
					widget.Box(body).BindWidth(sw.detailsWidthState()),
				).Stretch()
			})
		})
	})
}

// layoutDraw draws one document.
type layoutDraw struct {
	m       *model
	kept    *keptNodes
	sw      *spaceWindowState
	docName string
	vis     ggui.Readable[bool]
}

func (v *layoutDraw) withVis(cond ggui.Readable[bool]) *layoutDraw {
	next := *v
	if v.vis == nil {
		next.vis = cond
		return &next
	}
	prev := v.vis
	next.vis = ggui.Derived(func(read ggui.Read) bool {
		return read.Get(prev) && read.Get(cond)
	})
	return &next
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
// Placement (solo vs tabbed, enclosing stack ID) is passed via live signals on
// keptNode so blocks survive solo <-> tabbed transitions and stack moves
// without rebuilding their Body or losing scroll/form state.
func (v *layoutDraw) blockNode(stackNode, child *layoutdoc.Node, solo bool) *keptNode {
	return v.kept.panelBlock(stackNode, child, solo, func(kn *keptNode) ggui.Widget {
		return v.renderBlockNode(kn)
	})
}

// renderBlockNode draws a kept block node inside its placement chrome (reactive
// solo dock header vs tabbed page for chromePanel, bare Body for chromeBare).
// For plugin/agent blocks it reacts to v.m.blocks.rev so missing blocks
// seamlessly appear once registered.
func (v *layoutDraw) renderBlockNode(kn *keptNode) ggui.Widget {
	curChild := signal.Peek(kn.childNode)
	build := func() ggui.Widget {
		c := signal.Peek(kn.childNode)
		def, ok := v.m.layout.blocks.lookup(c.Block)
		if !ok {
			kn.menu = nil
			if isDynamicBlock(c.Block) {
				return missingPluginBlock(v.m, c.Block)
			}
			return missingBlock(c.Block)
		}
		at := blockPlace{
			Solo:        signal.Peek(kn.solo),
			SoloState:   kn.solo,
			SpaceWindow: v.sw,
		}
		bv := def.Build(v.m, c.Props, at)
		kn.menu = bv.Menu
		if def.Chrome == chromePanel {
			return panelChromeIn(v.m, v.sw, kn.solo, kn.stackNode, kn.childNode, def, bv)
		}
		return bv.Body
	}
	if def, ok := v.m.layout.blocks.lookup(curChild.Block); (ok && def.Dynamic) || (!ok && isDynamicBlock(curChild.Block)) {
		return ggui.View(v.m.layout.blocks.revOf(curChild.Block), func(int) ggui.Widget { return build() })
	}
	return build()
}

type colSizedEntry struct {
	st     *nodeState
	open   ggui.Readable[bool]
	drawer *drawer
}

// colBudget tracks a vertical layout column's available height so sized split
// panes cannot be dragged past the column height (crushing growing panes to
// zero or saving oversized heights) and proportionally share room when the
// window shrinks.
type colBudget struct {
	height   float64
	gapTotal float64
	growers  int
	fixed    []float64
	sized    []colSizedEntry
}

func (b *colBudget) availableForSized() float64 {
	if b == nil || b.height <= 0 {
		return math.Inf(1)
	}
	fixed := b.gapTotal + float64(b.growers)*minPanelSize
	for _, h := range b.fixed {
		fixed += h
	}
	return max(0, b.height-fixed)
}

func (b *colBudget) capFor(st *nodeState, reduced, peek bool) float64 {
	budget := b.availableForSized()
	if math.IsInf(budget, 0) {
		return budget
	}
	readFloat := func(r ggui.Readable[float64]) float64 {
		if peek {
			return signal.Peek(r)
		}
		return signal.Get(r)
	}
	readBool := func(r ggui.Readable[bool]) bool {
		if peek {
			return signal.Peek(r)
		}
		return signal.Get(r)
	}
	var closingOccupied, totalReq, myReq, myShare float64
	for _, e := range b.sized {
		f := 1.0
		if e.drawer != nil {
			f = e.drawer.share(reduced, peek)
		}
		if f < 0.001 {
			continue
		}
		raw := readFloat(e.st.size) + panelEdgeWidth
		if !readBool(e.open) {
			closingFull := raw
			if e.drawer != nil && e.drawer.lastFull > 0 && closingFull > e.drawer.lastFull {
				closingFull = e.drawer.lastFull
			}
			closingOccupied += closingFull * f
			continue
		}
		req := raw * f
		totalReq += req
		if e.st == st {
			myReq = req
			myShare = f
		}
	}
	openBudget := max(0, budget-closingOccupied)
	if myReq == 0 || myShare <= 0 || totalReq <= openBudget || totalReq <= 0 {
		return math.Inf(1)
	}
	return (openBudget * (myReq / totalReq)) / myShare
}

func (b *colBudget) dragLimit(st *nodeState) float64 {
	budget := b.availableForSized()
	if math.IsInf(budget, 0) {
		return st.hi
	}
	var other float64
	for _, e := range b.sized {
		if e.st == st {
			continue
		}
		f := 1.0
		if e.drawer != nil {
			f = e.drawer.share(false, true)
		}
		if f < 0.001 {
			continue
		}
		raw := signal.Peek(e.st.size) + panelEdgeWidth
		if !signal.Peek(e.open) {
			closingFull := raw
			if e.drawer != nil && e.drawer.lastFull > 0 && closingFull > e.drawer.lastFull {
				closingFull = e.drawer.lastFull
			}
			other += closingFull * f
			continue
		}
		other += min(raw, b.capFor(e.st, false, true)) * f
	}
	return min(st.hi, max(0, budget-other-panelEdgeWidth))
}

func (b *colBudget) visibleSize(st *nodeState) float64 {
	raw := signal.Peek(st.size)
	cap := b.capFor(st, false, true)
	if math.IsInf(cap, 0) {
		return raw
	}
	return max(0, min(raw, cap-panelEdgeWidth))
}

// syncVisibleSiblings locks every open sibling sized pane's live signal to its
// currently visible height (without writing Prefs) before the first drag delta
// on a constrained column so proportional scaling does not jump when only one
// pane's requested size changes.
func (b *colBudget) syncVisibleSiblings(dragged *nodeState) {
	if b == nil {
		return
	}
	type snap struct {
		st  *nodeState
		vis float64
	}
	var updates []snap
	for _, e := range b.sized {
		if e.st == dragged || !signal.Peek(e.open) {
			continue
		}
		vis := b.visibleSize(e.st)
		if vis != signal.Peek(e.st.size) {
			updates = append(updates, snap{st: e.st, vis: vis})
		}
	}
	for _, u := range updates {
		signal.Set(u.st.size, u.vis)
	}
}

type colSizer struct {
	child  ggui.Widget
	budget *colBudget
	fixed  []ggui.Widget
}

func (s *colSizer) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if !math.IsInf(c.MaxH, 0) && c.MaxH > 0 {
		s.budget.height = c.MaxH
		// Pre-measure rigid non-sized children so sized drawers placed before
		// or after them see exact fixed heights on the first layout pass.
		loose := ggui.Constraints{MinW: c.MaxW, MaxW: c.MaxW, MaxH: ggui.Unbounded}
		for i, w := range s.fixed {
			s.budget.fixed[i] = ggui.MeasureWidget(w, loose, env).H
		}
	} else {
		s.budget.height = 0
	}
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *colSizer) Paint(dst *ggui.Canvas, r ggui.Rect) { dst.Paint(s.child, r) }

// line draws a row or a column: a sized child as a panel that slides and
// resizes, a growing one sharing the room left, the rest as tall or wide
// as they are. A line divides two children neither of which is a panel,
// whose edge is one. A line other than the root is drawn on the
// workspace's surface; the root is not, so that the window's backdrop
// shows through the sidebar.
func (v *layoutDraw) line(n *layoutdoc.Node, root bool) ggui.Widget {
	vertical := n.Kind == layoutdoc.KindColumn
	var budget *colBudget
	var fixedWidgets []ggui.Widget
	if vertical {
		hasSized := false
		for _, c := range n.Children {
			if c.Sized() {
				hasSized = true
				break
			}
		}
		if hasSized {
			budget = &colBudget{}
		}
	}
	trackFixed := func(w ggui.Widget) ggui.Widget {
		if budget != nil {
			budget.fixed = append(budget.fixed, 0)
			fixedWidgets = append(fixedWidgets, w)
		}
		return w
	}
	kids := make([]ggui.Widget, 0, 2*len(n.Children))
	grown := false
	for i, c := range n.Children {
		if i > 0 && !c.Sized() && !n.Children[i-1].Sized() {
			div := pick(vertical, hline(), vline())
			if vertical {
				div = trackFixed(div)
			}
			kids = append(kids, div)
		}
		switch {
		case c.Sized():
			kids = append(kids, v.panel(c, vertical, grown, root && !vertical && i == 0, budget))
		case c.Grow > 0:
			grown = true
			if budget != nil {
				budget.growers++
			}
			if c.Grow == 1 {
				kids = append(kids, widget.Expanded(v.node(c, false)))
			} else {
				kids = append(kids, widget.Flex(v.node(c, false), c.Grow))
			}
		default:
			kids = append(kids, trackFixed(v.node(c, false)))
		}
	}
	if budget != nil && n.Gap > 0 && len(kids) > 1 {
		budget.gapTotal = n.Gap * float64(len(kids)-1)
	}
	var w ggui.Widget
	if vertical {
		col := widget.Column(kids...).Stretch()
		if n.Gap > 0 {
			col = col.Gap(n.Gap)
		}
		if budget != nil {
			w = surface.Widget(&colSizer{child: col, budget: budget, fixed: fixedWidgets})
		} else {
			w = col
		}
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
func (v *layoutDraw) panel(n *layoutdoc.Node, vertical, trailing, leading bool, budget *colBudget) ggui.Widget {
	st := v.m.nodeStateIn(v.sw, v.docName, n)
	var open ggui.Readable[bool] = ggui.Const(true)
	if n.Collapsible {
		open = st.open
	}
	var limit ggui.Readable[float64] = ggui.Const(float64(ggui.Unbounded))
	if v.sw == nil && !vertical && n.Collapsible && (n.ID == layoutdoc.SidebarNode || n.ID == layoutdoc.DetailsNode) {
		open = ggui.Derived(func(read ggui.Read) bool { return v.m.chrome.panelVisible(n.ID == layoutdoc.DetailsNode) })
		limit = v.m.chrome.panelBudget
	}
	inner := v
	if n.Collapsible {
		inner = inner.withVis(open)
	}
	if v.sw == nil && n.ID == layoutdoc.DetailsNode {
		inner = inner.withVis(ggui.Derived(func(read ggui.Read) bool {
			return activeAside(v.m, v.m.chrome.SidebarPage) == ""
		}))
	}
	arrange := func(b blockView) ggui.Widget {
		edge := v.edge(st, b.Edge, vertical, trailing, budget)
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
		if def, ok := v.m.layout.blocks.lookup(n.Block); ok && !def.Dynamic && def.Chrome == chromeBare && !vertical {
			child = v.kept.node(n, leafKey(n, vertical, trailing, leading), func(*keptNode) ggui.Widget {
				bv := def.Build(v.m, n.Props, blockPlace{Solo: true, SpaceWindow: v.sw})
				return arrange(blockView{Body: bv.Body, Edge: bv.Edge})
			}).widget
		} else {
			kn := inner.blockNode(nil, n, true)
			child = arrange(blockView{Body: kn.widget})
		}
	} else {
		child = arrange(blockView{Body: inner.node(n, false)})
	}
	if v.sw == nil && n.ID == layoutdoc.DetailsNode {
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
	width := ggui.Combine(st.size, limit, func(s, maxWidth float64) float64 { return min(s+panelEdgeWidth, maxWidth) })
	d := newDrawer(child, open, width, trailing)
	d.vertical = vertical
	if vertical && budget != nil {
		budget.sized = append(budget.sized, colSizedEntry{st: st, open: open, drawer: d})
		d.maxSize = func(reduced bool) float64 { return budget.capFor(st, reduced, false) }
	}
	return surface.Widget(d)
}

// edge is a panel's edge: a line along the side toward the growing child
// on face, the block's or the workspace's surface, which drags to resize
// the panel, keeping the size when the drag ends.
func (v *layoutDraw) edge(st *nodeState, face func(ggui.Widget, bool) ggui.Widget, vertical, trailing bool, budget *colBudget) ggui.Widget {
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
	return resizeEdge(v.m, face(line, vertical), st, pick(trailing, -1.0, 1.0), vertical, budget)
}

// resizeEdge has edge drag st's size within its bounds: larger as it
// moves the way dir says, 1 for right or down, and kept in the settings
// when the drag ends.
func resizeEdge(m *model, edge ggui.Widget, st *nodeState, dir float64, vertical bool, budget *colBudget) ggui.Widget {
	var from, start, limit float64
	var moved bool
	along := func(p ggui.Point) float64 { return pick(vertical, p.Y, p.X) }
	return widget.Pointer(edge).Cursor(pick(vertical, ggui.CursorShapeNSResize, ggui.CursorShapeEWResize)).
		OnDown(func(ev ggui.PointerEvent) {
			moved = false
			limit = st.hi
			// Start from the visible edge even if a wider size was saved.
			if !vertical && (st.size == m.chrome.SidebarWidth || st.size == m.chrome.DetailsWidth) {
				limit = min(limit, signal.Peek(m.chrome.panelBudget)-panelEdgeWidth)
				signal.Set(m.chrome.preferDetails, st.size == m.chrome.DetailsWidth)
				from, start = along(ev.Pos), min(signal.Peek(st.size), limit)
				return
			}
			if vertical && budget != nil {
				limit = budget.dragLimit(st)
				from, start = along(ev.Pos), min(budget.visibleSize(st), limit)
				return
			}
			from, start = along(ev.Pos), min(signal.Peek(st.size), limit)
		}).
		OnDrag(func(ev ggui.PointerEvent) {
			delta := along(ev.Pos) - from
			// ggui dispatches PointerDrag on held frames with no movement; wait
			// for actual displacement so holding a constrained divider never
			// mutates or persists a temporarily capped size.
			if !moved {
				if math.Abs(delta) < 0.5 {
					return
				}
				moved = true
				if vertical && budget != nil {
					budget.syncVisibleSiblings(st)
				}
			}
			lo := min(st.lo, limit)
			signal.Set(st.size, max(lo, min(start+dir*delta, limit)))
		}).
		OnUp(func(ggui.PointerEvent) {
			if !moved {
				return
			}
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
	active := v.m.nodeStateIn(v.sw, v.docName, n).active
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
	shown := ggui.Map(active, func(name string) int { return layoutdoc.StackIndex(n, name) })
	labels := ggui.Derived(func(read ggui.Read) []string {
		read.Get(v.m.layout.blocks.rev) // a plugin's block's title comes with it
		out := make([]string, len(n.Children))
		for i, c := range n.Children {
			def, _ := v.m.layout.blocks.lookup(c.Block)
			out[i] = blockLabel(v.m, def, c.Block)
		}
		return out
	}).WithEqual(slices.Equal)
	choose := func(i int) { signal.Set(active, n.Children[i].Block) }
	beside := func(by int) int { return signal.Peek(shown) + by }
	swipe := newPageSwipe(v.m,
		func(by int) bool { return beside(by) >= 0 && beside(by) < len(n.Children) },
		func(by int) { choose(beside(by)) })
	win := v.m.window
	if v.sw != nil {
		win = v.sw.win
	}
	body := widget.Stack(
		swipe.areaOverWebIn(v.m, win, v.vis, swipePages(swipe, shown, pages)),
		ggui.If(v.m.stackDraggingState(v.sw), func() ggui.Widget { return surface.Widget(newStackDropZonesIn(v.m, v.sw, n)) }),
	).Expand()
	return widget.Box(widget.Column(
		ggui.View(labels, func(l []string) ggui.Widget { return stackTabsIn(v.m, v.sw, n, shown, choose, l, menuRefs) }),
		hline(),
		widget.Expanded(body),
	).Stretch()).Fill(skin.Surface0)
}
