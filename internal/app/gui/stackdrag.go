package gui

import (
	"encoding/json"
	"fmt"
	"image/color"
	"maps"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// stackTabDrag is carried while dragging a tab from a KindStack (such as the
// right sidebar's details stack or one half of a vertically split sidebar).
type stackTabDrag struct {
	Owner   string // "" for main window, sw.spaceID for a Space window
	StackID string
	BlockID string
	Block   string
	Label   string
}

func stackOwner(sw *spaceWindowState) string {
	if sw != nil {
		return sw.spaceID
	}
	return ""
}

type stackTabHit struct {
	rect ggui.Rect
	idx  int
}

type stackTabHits struct {
	rect ggui.Rect
	tabs []stackTabHit
}

func (h *stackTabHits) wrapScope(child ggui.Widget) ggui.Widget {
	return ggui.FromFuncs(
		func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(child, c, env) },
		func(dst *ggui.Canvas, r ggui.Rect) {
			if dst.TakesInput() {
				h.rect = r
				h.tabs = h.tabs[:0]
			}
			dst.Paint(child, r)
		},
	)
}

func (h *stackTabHits) wrapTab(child ggui.Widget, idx int) ggui.Widget {
	return ggui.FromFuncs(
		func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(child, c, env) },
		func(dst *ggui.Canvas, r ggui.Rect) {
			if dst.TakesInput() {
				if vis := dst.Visible(r); !vis.Empty() {
					h.tabs = append(h.tabs, stackTabHit{rect: vis, idx: idx})
				}
			}
			dst.Paint(child, r)
		},
	)
}

func (h *stackTabHits) indexAt(localAt ggui.Point, fallback int) (int, bool) {
	// Keyboard (Shift+F10/Enter/Space) and accessibility actions invoke
	// ContextMenuAt with localAt == (0, content.H); resolve those to the
	// selected tab while keeping pointer clicks on empty strip space silent.
	if h.rect.Size.H > 0 && localAt.Y >= h.rect.Size.H {
		return fallback, fallback >= 0
	}
	pt := h.rect.Origin.Add(localAt)
	for _, t := range h.tabs {
		if t.rect.Contains(pt) {
			return t.idx, true
		}
	}
	return -1, false
}

// reactiveUnderline paints a 2px bottom accent bar when active is true without
// rebuilding the wrapped button/DragSource on tab selection changes.
type reactiveUnderline struct {
	child   ggui.Widget
	active  ggui.Readable[bool]
	on, off color.Color
}

func (u *reactiveUnderline) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	u.on = ggui.ResolveColor(skin.AccentBright, env)
	u.off = ggui.ResolveColor(skin.Surface0, env)
	return ggui.MeasureWidget(u.child, c, env)
}

func (u *reactiveUnderline) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(u.child, r)
	col := u.off
	if signal.Get(u.active) {
		col = u.on
	}
	dst.FillRect(ggui.Rect{Origin: ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-2), Size: ggui.Sz(r.Size.W, 2)}, col)
}

// stackTabs draws a KindStack's tab strip identically to panelTabs when idle,
// while letting the user drag any tab to reorder it within the stack, move it
// to another stack, or drag it onto a stack's body to split top/bottom.
// Third-party plugin tabs get their own compact glyph before the label, and
// right-clicking any tab opens its context menu via a single shared ContextMenuAt.
func stackTabs(m *model, n *layoutdoc.Node, chosen ggui.Readable[int], choose func(int), labels []string, menus []func() []ui.MenuEntry) ggui.Widget {
	return stackTabsIn(m, nil, n, chosen, choose, labels, menus)
}

func stackTabsIn(m *model, sw *spaceWindowState, n *layoutdoc.Node, chosen ggui.Readable[int], choose func(int), labels []string, menus []func() []ui.MenuEntry) ggui.Widget {
	return ggui.Component(func(ggui.Build) ggui.Widget {
		owner := stackOwner(sw)
		hits := &stackTabHits{}

		cells := make([]ggui.Widget, len(labels))
		for i, label := range labels {
			idx := i
			child := n.Children[i]
			selected := ggui.Map(chosen, func(cur int) bool { return cur == idx })
			bare := withoutIcon(m, child.Block)
			type tabLook struct{ current, bare bool }
			look := ggui.Derived(func(read ggui.Read) tabLook {
				return tabLook{current: read.Get(selected), bare: read.Get(bare)}
			})
			face := ggui.View(look, func(l tabLook) ggui.Widget {
				isCur := l.current
				fg := skin.Muted
				if isCur {
					fg = skin.Fg
				}
				var content []ggui.Widget
				if !l.bare && isThirdPartyPluginBlock(m, child.Block) {
					content = append(content, blockIcon(m, child.Block, 12, fg))
				}
				if glyph := tabGlyph(child.Block, isCur); glyph != nil {
					content = append(content, glyph)
				}
				content = append(content, widget.Text(label).Size(13).Color(fg).NoWrap())
				return widget.Box(widget.Row(content...).Gap(5).Align(widget.AlignCenter)).Height(headerHeight)
			})
			btn := ui.ButtonWith(face, func(ggui.UI) { choose(idx) }).Ghost().Pad(0, 9).Radius(0).Name(label)
			var cell ggui.Widget = surface.Widget(&reactiveUnderline{child: btn, active: selected})

			// Show a crisp vertical accent bar on the left or right side of the
			// hovered tab while another stack tab is dragged over it.
			hoverSide := ggui.State(0) // -1 left, 0 none, +1 right
			marked := &stackTabDropMark{child: cell, side: hoverSide}
			isSelf := func(d stackTabDrag) bool {
				return d.StackID == n.ID && d.BlockID == child.ID
			}
			// Accept self-drops as a clean no-op instead of rejecting them; rejecting
			// would let the drop fall through to the outer strip DropZone and move
			// the dragged tab to the end of the strip.
			zone := widget.DropZone(surface.Widget(marked), func(d widget.Dropped[stackTabDrag]) {
				signal.Set(hoverSide, 0)
				m.setStackDraggingIn(sw, false)
				if isSelf(d.Value) {
					return
				}
				target := idx
				if d.Size.W > 0 && d.Pos.X >= d.Size.W/2 {
					target = idx + 1
				}
				m.moveStackBlockIn(sw, d.Value.StackID, d.Value.BlockID, n.ID, target)
			}).Accept(func(d stackTabDrag) bool {
				return d.BlockID != "" && d.Owner == owner
			}).OnOver(func(d widget.Dropped[stackTabDrag]) {
				if isSelf(d.Value) {
					signal.Set(hoverSide, 0)
					return
				}
				if d.Size.W > 0 && d.Pos.X >= d.Size.W/2 {
					signal.Set(hoverSide, 1)
				} else {
					signal.Set(hoverSide, -1)
				}
			}).OnHover(func(over bool) {
				if !over {
					signal.Set(hoverSide, 0)
				}
			})

			drag := widget.DragSource(zone, stackTabDrag{
				Owner:   owner,
				StackID: n.ID,
				BlockID: child.ID,
				Block:   child.Block,
				Label:   label,
			}).OnDragStart(func() {
				m.setStackDraggingIn(sw, true)
			}).OnDragEnd(func(bool) {
				m.setStackDraggingIn(sw, false)
			})
			cells[i] = hits.wrapTab(drag, idx)
		}
		strip := widget.Box(widget.Scroll(widget.Row(cells...)).Horizontal().Bar(color.Transparent)).Height(headerHeight).Pad(0, 4)
		// Dropping onto empty space in the tab strip appends the dragged tab to this stack.
		dropStrip := widget.DropZone(strip, func(d widget.Dropped[stackTabDrag]) {
			m.setStackDraggingIn(sw, false)
			m.moveStackBlockIn(sw, d.Value.StackID, d.Value.BlockID, n.ID, len(n.Children))
		}).Accept(func(d stackTabDrag) bool {
			return d.BlockID != "" && d.Owner == owner
		})
		return ui.ContextMenuAt(hits.wrapScope(dropStrip), func(localAt ggui.Point) []ui.MenuEntry {
			idx, ok := hits.indexAt(localAt, signal.Peek(chosen))
			if !ok || idx < 0 || idx >= len(n.Children) {
				return nil
			}
			var menuFn func() []ui.MenuEntry
			if idx < len(menus) {
				menuFn = menus[idx]
			}
			return tabContextMenuItemsIn(m, sw, n, n.Children[idx], menuFn)
		})
	})
}

// stackTabDropMark paints a 2px vertical accent bar on the left or right edge
// of its child when a dragged stack tab hovers over it, without changing layout
// dimensions or semantics when idle.
type stackTabDropMark struct {
	child  ggui.Widget
	side   *ggui.StateValue[int]
	accent color.Color
}

func (w *stackTabDropMark) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.accent = ggui.ResolveColor(skin.AccentBright, env)
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *stackTabDropMark) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(w.child, r)
	side := signal.Get(w.side)
	if side == 0 {
		return
	}
	barW := 2.0
	x := r.Origin.X
	if side > 0 {
		x = r.Origin.X + r.Size.W - barW
	}
	dst.FillRect(ggui.Rct(ggui.Pt(x, r.Origin.Y+4), ggui.Sz(barW, max(r.Size.H-8, 2))), w.accent)
}

// stackDropZones overlays a KindStack's body while a stack tab is being dragged,
// offering Top/Bottom vertical split zones and a Center merge zone.
type stackDropZones struct {
	zones [3]*widget.DropZoneWidget[stackTabDrag] // 0=top, 1=bottom, 2=center
	edges [3]dropEdge
	hint  *ggui.StateValue[dropEdge]
	shade ggui.Widget
	rects [3]ggui.Rect
}

const stackEdgeShare = 0.32

func newStackDropZonesIn(m *model, sw *spaceWindowState, n *layoutdoc.Node) *stackDropZones {
	owner := stackOwner(sw)
	z := &stackDropZones{
		edges: [3]dropEdge{dropTop, dropBottom, dropCenter},
		hint:  ggui.State(dropEdge(-1)),
	}
	for i, edge := range z.edges {
		e := edge
		z.zones[i] = widget.DropZone(widget.EmptyBox(), func(d widget.Dropped[stackTabDrag]) {
			m.setStackDraggingIn(sw, false)
			switch e {
			case dropTop:
				m.splitStackBlockIn(sw, d.Value.StackID, d.Value.BlockID, n.ID, true)
			case dropBottom:
				m.splitStackBlockIn(sw, d.Value.StackID, d.Value.BlockID, n.ID, false)
			case dropCenter:
				m.moveStackBlockIn(sw, d.Value.StackID, d.Value.BlockID, n.ID, -1)
			}
		}).Accept(func(d stackTabDrag) bool {
			if d.BlockID == "" || d.Owner != owner {
				return false
			}
			if n.Kind == layoutdoc.KindBlock {
				// Bare panel block: reject dropping itself onto itself.
				return !(d.StackID == "" && d.BlockID == n.ID)
			}
			if e == dropCenter {
				return d.StackID != n.ID
			}
			// Cannot split a single-tab stack with its own sole tab.
			return !(d.StackID == n.ID && len(n.Children) <= 1)
		}).OnHover(func(over bool) {
			if over {
				signal.Set(z.hint, e)
			} else if signal.Peek(z.hint) == e {
				signal.Set(z.hint, -1)
			}
		})
	}
	z.shade = surface.Widget(&dropShade{hint: z.hint})
	return z
}

func (z *stackDropZones) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := c.Max()
	w, h := size.W, size.H
	eh := h * stackEdgeShare
	z.rects[0] = ggui.Rct(ggui.Pt(0, 0), ggui.Sz(w, eh))
	z.rects[1] = ggui.Rct(ggui.Pt(0, h-eh), ggui.Sz(w, eh))
	z.rects[2] = ggui.Rct(ggui.Pt(0, eh), ggui.Sz(w, max(h-2*eh, 0)))
	for i, zone := range z.zones {
		zone.Layout(ggui.Tight(z.rects[i].Size), env)
	}
	ggui.MeasureWidget(z.shade, ggui.Tight(size), env)
	return size
}

func (z *stackDropZones) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(z.shade, r)
	for i, zone := range z.zones {
		at := z.rects[i]
		at.Origin = at.Origin.Add(r.Origin)
		dst.Paint(zone, at)
	}
}

// firstStackIn returns n if it is a KindStack, or the first KindStack nested
// under n (e.g., when details has been split into a column of stacks).
func firstStackIn(n *layoutdoc.Node) *layoutdoc.Node {
	if n == nil {
		return nil
	}
	if n.Kind == layoutdoc.KindStack {
		return n
	}
	for _, c := range n.Children {
		if st := firstStackIn(c); st != nil {
			return st
		}
	}
	return nil
}

// syncStackActiveOf copies the initiating window's live selected tab onto a
// single stack being mutated so sibling stacks in shared layouts keep their
// own per-window selections untouched.
func (m *model) syncStackActiveOf(doc *layoutdoc.Doc, sw *spaceWindowState, docName, stackID string) {
	if doc == nil || stackID == "" {
		return
	}
	n := doc.Node(stackID)
	if n == nil || n.Kind != layoutdoc.KindStack {
		return
	}
	var st *nodeState
	if sw != nil {
		st = sw.nodeStates[n.ID]
	} else {
		st = m.layout.winStates[n.ID]
	}
	if st == nil || (n.ID != layoutdoc.SidebarNode && n.ID != layoutdoc.DetailsNode && (st.kind != layoutdoc.KindStack || st.sizeKey != layoutSizeKey(docName, n.ID))) {
		return
	}
	if cur := signal.Peek(st.active); cur != "" {
		n.Active = layoutdoc.StackIndex(n, cur)
	}
}

func uniqueLayoutNodeID(doc *layoutdoc.Doc, base string) string {
	if doc.Node(base) == nil {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if doc.Node(cand) == nil {
			return cand
		}
	}
}

func (m *model) commitLayoutDoc(docName string, next *layoutdoc.Doc, revealBlock string) {
	m.commitLayoutDocIn(nil, docName, next, revealBlock)
}

func (m *model) commitLayoutDocIn(sw *spaceWindowState, docName string, next *layoutdoc.Doc, revealBlock string, resetSizeIDs ...string) {
	if err := next.Check(m.layout.blocks); err != nil {
		m.tellWindowDoc(err)
		return
	}
	prevSaved := m.savedLayoutDoc(docName)
	saved := m.layout.arrange(docName, next)
	body, err := json.Marshal(saved)
	if err != nil {
		return
	}

	// Prune saved layout sizes for removed nodes and explicitly reset split IDs
	// transactionally after validation succeeds so reused generated IDs never
	// inherit stale sizes from an earlier split.
	var clearKeys []string
	curSizes := signal.Peek(m.Prefs).LayoutSizes
	if len(curSizes) > 0 {
		addClear := func(id string) {
			if id == "" || id == layoutdoc.SidebarNode || id == layoutdoc.DetailsNode {
				return
			}
			k := layoutSizeKey(docName, id)
			if _, ok := curSizes[k]; ok && !slices.Contains(clearKeys, k) {
				clearKeys = append(clearKeys, k)
			}
		}
		for _, id := range resetSizeIDs {
			addClear(id)
		}
		if prevSaved != nil && prevSaved.Root != nil {
			prevSaved.Root.Walk(nil, func(path []*layoutdoc.Node) bool {
				n := path[len(path)-1]
				if n.Sized() && saved.Node(n.ID) == nil {
					addClear(n.ID)
				}
				return true
			})
		}
		if len(clearKeys) > 0 {
			signal.Update(m.Prefs, func(p prefs) prefs {
				p.LayoutSizes = maps.Clone(p.LayoutSizes)
				for _, k := range clearKeys {
					delete(p.LayoutSizes, k)
				}
				if len(p.LayoutSizes) == 0 {
					p.LayoutSizes = nil
				}
				return p
			})
		}
	}

	m.setWindowLayout(docName, body)
	if m.spacesNow().shownLayoutName() == docName {
		if st := m.layout.peekStage(); st == nil || st.GetDocument() != docName {
			was := m.layout.peekWinDoc()
			preserveActive := sw != nil
			m.showWindowLayoutWith(winSource{body: string(body)}, preserveActive)
			if saved != next && m.layout.peekWinDoc() == was {
				// Agents' blocks may move with the document saved the same.
				m.layout.drawWindowDoc(saved, docName, signal.Peek(m.Prefs), preserveActive)
			}
		}
	}
	if sw != nil {
		sw.syncNodeStates(next, docName, signal.Peek(m.Prefs))
		if revealBlock != "" {
			path := next.BlockPath(revealBlock)
			for i, node := range path {
				if node.ID == layoutdoc.DetailsNode {
					signal.Set(sw.detailsOpenState(), true)
				} else if node.Collapsible {
					signal.Set(m.nodeStateIn(sw, docName, node).open, true)
				}
				if node.Kind == layoutdoc.KindStack && i+1 < len(path) {
					signal.Set(m.nodeStateIn(sw, docName, node).active, path[i+1].Block)
				}
			}
		}
		return
	}
	if revealBlock != "" {
		m.revealBlock(revealBlock)
	}
}

// wrapInStack materializes a KindStack around a bare KindBlock node in doc,
// transferring the block's Size, Grow, and Collapsible onto the new stack so
// moveStackBlock and splitStackBlock treat bare panel blocks identically to
// one-child stacks. If blockID is already a KindStack or already inside a
// KindStack, that stack is returned unchanged.
func wrapInStack(doc *layoutdoc.Doc, blockID string) *layoutdoc.Node {
	if doc == nil || blockID == "" {
		return nil
	}
	path := doc.PathTo(func(n *layoutdoc.Node) bool { return n.ID == blockID })
	if len(path) < 2 {
		return nil
	}
	parent, blk := path[len(path)-2], path[len(path)-1]
	if blk.Kind == layoutdoc.KindStack {
		return blk
	}
	if blk.Kind != layoutdoc.KindBlock {
		return nil
	}
	if parent.Kind == layoutdoc.KindStack {
		return parent
	}
	idx := slices.Index(parent.Children, blk)
	if idx < 0 {
		return nil
	}
	st := &layoutdoc.Node{
		Kind:        layoutdoc.KindStack,
		ID:          uniqueLayoutNodeID(doc, blk.ID+"-stack"),
		Size:        blk.Size,
		Grow:        blk.Grow,
		Collapsible: blk.Collapsible,
		Children:    []*layoutdoc.Node{blk},
		Active:      0,
	}
	blk.Size, blk.Grow, blk.Collapsible = 0, 0, false
	parent.Children[idx] = st
	return st
}

// closeLayoutBlock removes a block node from the active layout document,
// collapsing any emptied stack or single-child split column, and commits it.
func (m *model) closeLayoutBlock(id string) { m.closeLayoutBlockIn(nil, id) }

func (m *model) closeLayoutBlockIn(sw *spaceWindowState, id string) {
	if id == "" {
		return
	}
	docName, doc := m.layoutToEditIn(sw)
	var closedBlock string
	if n := doc.Node(id); n != nil {
		closedBlock = n.Block
	}
	next := doc.Clone()
	if path := next.PathTo(func(n *layoutdoc.Node) bool { return n.ID == id }); len(path) >= 2 && path[len(path)-2].Kind == layoutdoc.KindStack {
		m.syncStackActiveOf(next, sw, docName, path[len(path)-2].ID)
	}
	if !removeNodeAndCollapse(next, id) {
		return
	}
	if closedBlock != "" {
		m.evictCachedBlock(closedBlock)
	}
	m.commitLayoutDocIn(sw, docName, next, "")
}

// moveStackBlock reorders blockID within fromStackID, or moves it from
// fromStackID into toStackID at targetIndex (-1 appends). Emptying a split
// stack automatically collapses its parent column back into a single stack.
// Bare panel blocks (fromStackID == "" or toStackID naming a KindBlock) are
// wrapped in a stack lazily before moving.
func (m *model) moveStackBlock(fromStackID, blockID, toStackID string, targetIndex int) {
	m.moveStackBlockIn(nil, fromStackID, blockID, toStackID, targetIndex)
}

func (m *model) moveStackBlockIn(sw *spaceWindowState, fromStackID, blockID, toStackID string, targetIndex int) {
	docName, doc := m.layoutToEditIn(sw)
	next := doc.Clone()

	var from *layoutdoc.Node
	if fromStackID == "" {
		from = wrapInStack(next, blockID)
	} else {
		from = next.Node(fromStackID)
		if from != nil && from.Kind == layoutdoc.KindBlock {
			from = wrapInStack(next, from.ID)
		}
	}
	to := next.Node(toStackID)
	if to != nil && to.Kind == layoutdoc.KindBlock {
		to = wrapInStack(next, to.ID)
	}
	if from == nil || to == nil || from.Kind != layoutdoc.KindStack || to.Kind != layoutdoc.KindStack {
		return
	}
	m.syncStackActiveOf(next, sw, docName, from.ID)
	if to != from {
		m.syncStackActiveOf(next, sw, docName, to.ID)
	}
	srcIdx := slices.IndexFunc(from.Children, func(c *layoutdoc.Node) bool { return c.ID == blockID })
	if srcIdx < 0 {
		return
	}

	if from == to {
		if targetIndex < 0 || targetIndex > len(from.Children) {
			targetIndex = len(from.Children)
		}
		if srcIdx < targetIndex {
			targetIndex--
		}
		if srcIdx == targetIndex {
			return
		}
		blk := from.Children[srcIdx]
		from.Children = slices.Delete(from.Children, srcIdx, srcIdx+1)
		from.Children = slices.Insert(from.Children, targetIndex, blk)
		from.Active = targetIndex
		m.commitLayoutDocIn(sw, docName, next, blk.Block)
		return
	}

	blk := from.Children[srcIdx]
	from.Children = slices.Delete(from.Children, srcIdx, srcIdx+1)
	if len(from.Children) > 0 && from.Active >= len(from.Children) {
		from.Active = len(from.Children) - 1
	} else if from.Active > srcIdx {
		from.Active--
	}

	if targetIndex < 0 || targetIndex > len(to.Children) {
		targetIndex = len(to.Children)
	}
	to.Children = slices.Insert(to.Children, targetIndex, blk)
	to.Active = targetIndex

	if len(from.Children) == 0 {
		removeEmptyNodeAndCollapse(next, from)
	}
	m.commitLayoutDocIn(sw, docName, next, blk.Block)
}

// splitStackBlock moves blockID from fromStackID into a new KindStack placed
// above or below targetStackID inside a vertical column with a draggable
// horizontal resize divider. Bare panel blocks are lazily wrapped in a stack.
func (m *model) splitStackBlock(fromStackID, blockID, targetStackID string, above bool) {
	m.splitStackBlockIn(nil, fromStackID, blockID, targetStackID, above)
}

func (m *model) splitStackBlockIn(sw *spaceWindowState, fromStackID, blockID, targetStackID string, above bool) {
	docName, doc := m.layoutToEditIn(sw)
	next := doc.Clone()

	var from *layoutdoc.Node
	if fromStackID == "" {
		from = wrapInStack(next, blockID)
	} else {
		from = next.Node(fromStackID)
		if from != nil && from.Kind == layoutdoc.KindBlock {
			from = wrapInStack(next, from.ID)
		}
	}
	target := next.Node(targetStackID)
	if target != nil && target.Kind == layoutdoc.KindBlock {
		target = wrapInStack(next, target.ID)
	}
	if from == nil || target == nil || from.Kind != layoutdoc.KindStack || target.Kind != layoutdoc.KindStack {
		return
	}
	if from == target && len(from.Children) <= 1 {
		return
	}
	m.syncStackActiveOf(next, sw, docName, from.ID)
	if target != from {
		m.syncStackActiveOf(next, sw, docName, target.ID)
	}
	srcIdx := slices.IndexFunc(from.Children, func(c *layoutdoc.Node) bool { return c.ID == blockID })
	if srcIdx < 0 {
		return
	}

	path := next.PathTo(func(x *layoutdoc.Node) bool { return x == target })
	if len(path) < 2 {
		return
	}
	parent := path[len(path)-2]
	targetIdx := slices.Index(parent.Children, target)
	if targetIdx < 0 {
		return
	}

	// If moving a solo stack directly above/below an adjacent sibling in the same
	// column where it already sits, treat it as a no-op so its ID and saved size
	// are preserved.
	if parent.Kind == layoutdoc.KindColumn && from != target && len(from.Children) == 1 {
		if fromIdx := slices.Index(parent.Children, from); fromIdx >= 0 {
			if (above && fromIdx == targetIdx-1) || (!above && fromIdx == targetIdx+1) {
				return
			}
		}
	}

	blk := from.Children[srcIdx]
	from.Children = slices.Delete(from.Children, srcIdx, srcIdx+1)
	if len(from.Children) > 0 {
		if from.Active == srcIdx && from.Active >= len(from.Children) {
			from.Active = len(from.Children) - 1
		} else if from.Active > srcIdx {
			from.Active--
		}
	}

	var resetSizeIDs []string
	if parent.Kind == layoutdoc.KindColumn {
		splitSize := 260.0
		if target.Size > 0 {
			curSize := target.Size
			if live := signal.Peek(m.nodeStateIn(sw, docName, target).size); live > 0 {
				curSize = live
			}
			splitSize = max(minPanelSize, curSize/2)
			target.Size = splitSize
			resetSizeIDs = append(resetSizeIDs, target.ID)
		}
		newStack := &layoutdoc.Node{
			Kind:     layoutdoc.KindStack,
			ID:       uniqueLayoutNodeID(next, target.ID+"-split"),
			Size:     splitSize,
			Children: []*layoutdoc.Node{blk},
			Active:   0,
		}
		resetSizeIDs = append(resetSizeIDs, newStack.ID)
		ins := targetIdx
		if !above {
			ins = targetIdx + 1
		}
		parent.Children = slices.Insert(parent.Children, ins, newStack)
	} else {
		// Wrap target in a KindColumn that inherits target's outer ID, Size,
		// Grow and Collapsible so Cmd+Shift+D, width resizing, and DetailsOpen
		// keep controlling the entire right sidebar seamlessly.
		outerID := target.ID
		col := &layoutdoc.Node{
			Kind:        layoutdoc.KindColumn,
			ID:          outerID,
			Size:        target.Size,
			Grow:        target.Grow,
			Collapsible: target.Collapsible,
		}
		target.Size, target.Grow, target.Collapsible = 0, 0, false
		topID := uniqueLayoutNodeID(next, outerID+"-top")
		bottomID := uniqueLayoutNodeID(next, outerID+"-bottom")

		newStack := &layoutdoc.Node{
			Kind:     layoutdoc.KindStack,
			Children: []*layoutdoc.Node{blk},
			Active:   0,
		}
		if above {
			newStack.ID = topID
			newStack.Grow = 1
			target.ID = bottomID
			target.Size = 320
			col.Children = []*layoutdoc.Node{newStack, target}
		} else {
			target.ID = topID
			target.Grow = 1
			newStack.ID = bottomID
			newStack.Size = 320
			col.Children = []*layoutdoc.Node{target, newStack}
		}
		resetSizeIDs = append(resetSizeIDs, bottomID)
		parent.Children[targetIdx] = col
	}

	if len(from.Children) == 0 {
		removeEmptyNodeAndCollapse(next, from)
	}
	m.commitLayoutDocIn(sw, docName, next, blk.Block, resetSizeIDs...)
}

// removeNodeAndCollapse removes the node with id from doc, removing any stack
// that becomes empty and unwrapping any single-child split column back into
// its surviving child.
func removeNodeAndCollapse(doc *layoutdoc.Doc, id string) bool {
	path := doc.PathTo(func(n *layoutdoc.Node) bool { return n.ID == id })
	if len(path) < 2 {
		return false
	}
	parent, leaf := path[len(path)-2], path[len(path)-1]
	idx := slices.Index(parent.Children, leaf)
	if idx < 0 {
		return false
	}
	parent.Children = slices.Delete(parent.Children, idx, idx+1)
	if parent.Kind == layoutdoc.KindStack {
		if len(parent.Children) == 0 {
			removeEmptyNodeAndCollapse(doc, parent)
		} else if parent.Active >= len(parent.Children) {
			parent.Active = len(parent.Children) - 1
		} else if parent.Active > idx {
			parent.Active--
		}
	}
	return true
}

// removeEmptyNodeAndCollapse deletes an emptied stack from its parent and
// unwraps any resulting single-child split column while preserving the outer
// column's ID, Size, Grow, and Collapsible settings (e.g. "details").
func removeEmptyNodeAndCollapse(doc *layoutdoc.Doc, empty *layoutdoc.Node) {
	path := doc.PathTo(func(n *layoutdoc.Node) bool { return n == empty })
	if len(path) < 2 {
		return
	}
	parent := path[len(path)-2]
	idx := slices.Index(parent.Children, empty)
	if idx < 0 {
		return
	}
	parent.Children = slices.Delete(parent.Children, idx, idx+1)

	// If parent is a split column with only one remaining child, unwrap it so
	// the surviving stack reclaims the column's ID (such as "details") and size.
	if parent.Kind == layoutdoc.KindColumn && len(parent.Children) == 1 && len(path) >= 3 && parent.ID != "workspace" {
		grand := path[len(path)-3]
		pIdx := slices.Index(grand.Children, parent)
		if pIdx >= 0 {
			only := parent.Children[0]
			only.ID = parent.ID
			only.Size = parent.Size
			only.Grow = parent.Grow
			only.Collapsible = parent.Collapsible
			grand.Children[pIdx] = only
		}
		return
	}

	// Ensure a remaining multi-child column always has a growing child so the
	// sized sibling's horizontal resize divider stays attached to a growing pane.
	if parent.Kind == layoutdoc.KindColumn && len(parent.Children) >= 2 {
		hasGrow := false
		for _, c := range parent.Children {
			if c.Grow > 0 {
				hasGrow = true
				break
			}
		}
		if !hasGrow {
			parent.Children[0].Size = 0
			parent.Children[0].Collapsible = false
			parent.Children[0].Grow = 1
		}
	}
}
