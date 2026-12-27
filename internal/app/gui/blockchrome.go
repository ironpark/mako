package gui

import (
	"image/color"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// Unified panel chrome: solo panels (one-child KindStack or bare chromePanel
// KindBlock) get a single dock header at headerHeight carrying drag grip, icon,
// title (or lifted toolbar when TitleInTools), Tools, Accessory, and ⋯ menu.
// Tabbed stacks (len > 1) keep the tab strip (with right-click context menus
// and third-party package glyphs) and draw a slim Tools/Accessory strip above
// Body when present, with no outer card border.

// gripDots paints a compact 2×3 vertical drag grip, visible only while hovered.
type gripDots struct {
	visible ggui.Readable[bool]
	fg      color.Color
}

func (g *gripDots) Layout(_ ggui.Constraints, env ggui.Env) ggui.Size {
	g.fg = ggui.ResolveColor(skin.ExtraMuted, env)
	return ggui.Sz(8, 14)
}

func (g *gripDots) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if !signal.Get(g.visible) {
		return
	}
	const dot = 2.0
	xs := [2]float64{r.Origin.X + 1, r.Origin.X + 5}
	ys := [3]float64{r.Origin.Y + 2, r.Origin.Y + 6, r.Origin.Y + 10}
	for _, y := range ys {
		for _, x := range xs {
			dst.FillRoundRect(ggui.Rct(ggui.Pt(x, y), ggui.Sz(dot, dot)), dot/2, g.fg)
		}
	}
}

// isThirdPartyPluginBlock reports whether blockName belongs to a third-party
// (non-bundled) plugin.
func isThirdPartyPluginBlock(m *model, blockName string) bool {
	rest, ok := strings.CutPrefix(blockName, "plugin:")
	if !ok {
		return false
	}
	pid, _, ok := strings.Cut(rest, "/")
	if !ok || pid == "" {
		return false
	}
	return !m.isBundledPlugin(pid)
}

// blockLabel returns the display title for a block node. Reactive when
// def.Label reads model state.
func blockLabel(m *model, def *blockDef, blockName string) string {
	switch {
	case def == nil:
		return blockName
	case def.Label != nil:
		return def.Label(m)
	case def.Title != "":
		return T(def.Title)
	default:
		return blockName
	}
}

// soloHeaderIcon is a block's icon in its header: a plugin's as the plugin
// has it now, another's as the block is defined.
func soloHeaderIcon(m *model, def *blockDef) ggui.Widget {
	if pluginIDFromBlock(def.Name) != "" {
		return blockIcon(m, def.Name, 14, skin.Muted)
	}
	return pluginIcon(def.Icon).Size(14).Color(skin.Muted)
}

// otherStacksIn returns all KindStack nodes in doc whose ID differs from
// excludeStackID, in document walk order.
func otherStacksIn(doc *layoutdoc.Doc, excludeStackID string) []*layoutdoc.Node {
	if doc == nil || doc.Root == nil {
		return nil
	}
	var out []*layoutdoc.Node
	doc.Root.Walk(nil, func(path []*layoutdoc.Node) bool {
		n := path[len(path)-1]
		if n.Kind == layoutdoc.KindStack && n.ID != excludeStackID {
			out = append(out, n)
		}
		return true
	})
	return out
}

// stackMenuLabel builds a readable name for a destination stack in Move to ▸.
func stackMenuLabel(m *model, st *layoutdoc.Node) string {
	names := make([]string, 0, len(st.Children))
	for _, c := range st.Children {
		def, _ := m.layout.blocks.lookup(c.Block)
		names = append(names, blockLabel(m, def, c.Block))
	}
	if len(names) == 0 {
		return st.ID
	}
	return strings.Join(names, ", ")
}

// closeBlockAction closes child from the layout document using its registered
// OnClose hook (e.g. removePluginBlock for dynamic plugin/agent blocks), or
// closeLayoutBlock for built-in blocks.
func closeBlockAction(m *model, child *layoutdoc.Node) { closeBlockActionIn(m, nil, child) }

func closeBlockActionIn(m *model, sw *spaceWindowState, child *layoutdoc.Node) {
	if child == nil {
		return
	}
	if def, ok := m.layout.blocks.lookup(child.Block); ok && def.OnClose != nil {
		def.OnClose(m, sw, child)
		return
	}
	if isDynamicBlock(child.Block) {
		m.removePluginBlockIn(sw, child.Block)
		return
	}
	m.closeLayoutBlockIn(sw, child.ID)
}

// collapseNearestCollapsible toggles the nearest collapsible ancestor (or self)
// of blockID in the active layout document.
func (m *model) collapseNearestCollapsible(blockID string) {
	m.collapseNearestCollapsibleIn(nil, blockID)
}

func (m *model) collapseNearestCollapsibleIn(sw *spaceWindowState, blockID string) {
	if sw != nil {
		doc := m.spaceWinDocPeek(sw)
		if doc != nil {
			docName := m.spacesNow().layoutNameOf(sw.spaceID)
			path := doc.PathTo(func(n *layoutdoc.Node) bool { return n.ID == blockID })
			for _, p := range slices.Backward(path) {
				if !p.Collapsible {
					continue
				}
				if p.ID == layoutdoc.DetailsNode {
					signal.Update(sw.detailsOpenState(), func(open bool) bool { return !open })
					return
				}
				signal.Update(m.nodeStateIn(sw, docName, p).open, func(open bool) bool { return !open })
				return
			}
		}
		signal.Update(sw.detailsOpenState(), func(open bool) bool { return !open })
		return
	}
	doc := m.layout.peekWinDoc()
	if doc == nil {
		return
	}
	path := doc.PathTo(func(n *layoutdoc.Node) bool { return n.ID == blockID })
	for _, p := range slices.Backward(path) {
		if p.Collapsible {
			signal.Update(m.nodeState(p).open, func(open bool) bool { return !open })
			return
		}
	}
}

// tabContextMenuItems returns the right-click context menu entries for a tab
// inside a multi-tab stack.
func tabContextMenuItems(m *model, stackNode, child *layoutdoc.Node, blockMenu func() []ui.MenuEntry) []ui.MenuEntry {
	return tabContextMenuItemsIn(m, nil, stackNode, child, blockMenu)
}

func tabContextMenuItemsIn(m *model, sw *spaceWindowState, stackNode, child *layoutdoc.Node, blockMenu func() []ui.MenuEntry) []ui.MenuEntry {
	items := []ui.MenuEntry{
		ui.MenuItem(T("Move to split above"), func(ggui.UI) {
			m.splitStackBlockIn(sw, stackNode.ID, child.ID, stackNode.ID, true)
		}),
		ui.MenuItem(T("Move to split below"), func(ggui.UI) {
			m.splitStackBlockIn(sw, stackNode.ID, child.ID, stackNode.ID, false)
		}),
	}
	if blockMenu != nil {
		if extra := blockMenu(); len(extra) > 0 {
			items = append(items, ui.MenuSeparator())
			items = append(items, extra...)
		}
	}
	items = append(items,
		ui.MenuSeparator(),
		ui.MenuItem(T("Close panel"), func(ggui.UI) { closeBlockActionIn(m, sw, child) }),
	)
	return items
}

// dropBorder paints a 1px accent outline around child while over is true,
// avoiding rebuilding the header widget tree on drag hover transitions.
type dropBorder struct {
	child  ggui.Widget
	over   ggui.Readable[bool]
	accent color.Color
}

func (b *dropBorder) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	b.accent = ggui.ResolveColor(skin.AccentBright, env)
	return ggui.MeasureWidget(b.child, c, env)
}

func (b *dropBorder) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(b.child, r)
	if signal.Get(b.over) {
		inset := ggui.Rct(r.Origin.Add(ggui.Pt(0.5, 0.5)), ggui.Sz(max(0, r.Size.W-1), max(0, r.Size.H-1)))
		dst.StrokeRoundRect(inset, 0, 1, b.accent)
	}
}

// soloHeader builds the unified dock header for a standalone panel block
// (one-child KindStack or bare chromePanel KindBlock) at headerHeight:
//
//	[⠿grip + icon + title (omitted when TitleInTools) | Tools | Accessory | ⋯]
//
// The grip/title handle is a DragSource[stackTabDrag] (StackID == "" for bare
// blocks, lazily wrapped via wrapInStack on move/split). Double-clicking the
// handle collapses a collapsible ancestor drawer. The whole header is a DropZone
// so dropping another tab turns the solo panel back into a tabbed stack.
func soloHeader(m *model, stackNode, child *layoutdoc.Node, def *blockDef, bv blockView) ggui.Widget {
	return soloHeaderIn(m, nil, stackNode, child, def, bv)
}

func soloHeaderIn(m *model, sw *spaceWindowState, stackNode, child *layoutdoc.Node, def *blockDef, bv blockView) ggui.Widget {
	return ggui.Component(func(ggui.Build) ggui.Widget {
		owner := stackOwner(sw)
		stackID := ""
		dropTargetID := child.ID
		if stackNode != nil {
			stackID = stackNode.ID
			dropTargetID = stackNode.ID
		}

		hovered := ggui.State(false)
		dropOver := ggui.State(false)
		var lastTap time.Time

		titleInTools := bv.titleInToolsOf
		if titleInTools == nil {
			titleInTools = ggui.Const(bv.TitleInTools)
		}

		handle := ggui.Reactive(func() ggui.Widget {
			label := blockLabel(m, def, child.Block)
			hideTitle := signal.Get(titleInTools)
			parts := []ggui.Widget{surface.Widget(&gripDots{visible: hovered})}
			if !hideTitle {
				if def != nil && def.Icon != "" {
					parts = append(parts, soloHeaderIcon(m, def))
				}
				parts = append(parts, widget.Text(label).Size(13).Weight(ggui.WeightMedium).Color(skin.Fg).NoWrap().Ellipsis())
			}
			face := widget.Box(widget.Row(parts...).Gap(5).Align(widget.AlignCenter)).Pad(4, 4, 4, 2)
			interactive := widget.Pointer(face).
				Cursor(ggui.CursorShapeMove).
				OnHover(func(over bool) { signal.Set(hovered, over) }).
				OnTap(func(ggui.UI) {
					now := time.Now()
					if !lastTap.IsZero() && now.Sub(lastTap) < 400*time.Millisecond {
						lastTap = time.Time{}
						m.collapseNearestCollapsibleIn(sw, child.ID)
						return
					}
					lastTap = now
				})
			return widget.DragSource(interactive, stackTabDrag{
				Owner:   owner,
				StackID: stackID,
				BlockID: child.ID,
				Block:   child.Block,
				Label:   label,
			}).OnDragStart(func() {
				m.setStackDraggingIn(sw, true)
			}).OnDragEnd(func(bool) {
				m.setStackDraggingIn(sw, false)
			})
		})

		overflow := ggui.Reactive(func() ggui.Widget {
			signal.Get(m.layout.blocks.rev)
			var others []*layoutdoc.Node
			if sw != nil {
				// In a Space window, only stacks hosted inside DetailsNode are visible.
				if det := m.spaceWinDocIn(sw).Node(layoutdoc.DetailsNode); det != nil {
					others = otherStacksIn(&layoutdoc.Doc{Root: det}, stackID)
				}
			} else {
				others = otherStacksIn(m.layout.winDoc(), stackID)
			}
			hasSibling := len(others) > 0
			var items []ui.MenuEntry
			if len(others) <= 1 {
				var siblingID string
				if hasSibling {
					siblingID = others[0].ID
				}
				items = append(items,
					ui.MenuItem(T("Split above"), func(ggui.UI) {
						if siblingID != "" {
							m.splitStackBlockIn(sw, stackID, child.ID, siblingID, true)
						}
					}).Disabled(!hasSibling),
					ui.MenuItem(T("Split below"), func(ggui.UI) {
						if siblingID != "" {
							m.splitStackBlockIn(sw, stackID, child.ID, siblingID, false)
						}
					}).Disabled(!hasSibling),
				)
			} else {
				aboveItems := make([]ui.MenuEntry, 0, len(others))
				belowItems := make([]ui.MenuEntry, 0, len(others))
				for _, st := range others {
					targetID := st.ID
					lbl := stackMenuLabel(m, st)
					aboveItems = append(aboveItems, ui.MenuItem(lbl, func(ggui.UI) {
						m.splitStackBlockIn(sw, stackID, child.ID, targetID, true)
					}))
					belowItems = append(belowItems, ui.MenuItem(lbl, func(ggui.UI) {
						m.splitStackBlockIn(sw, stackID, child.ID, targetID, false)
					}))
				}
				items = append(items,
					ui.Submenu(T("Split above"), aboveItems...),
					ui.Submenu(T("Split below"), belowItems...),
				)
			}
			if hasSibling {
				moveItems := make([]ui.MenuEntry, 0, len(others))
				for _, st := range others {
					targetID := st.ID
					moveItems = append(moveItems, ui.MenuItem(stackMenuLabel(m, st), func(ggui.UI) {
						m.moveStackBlockIn(sw, stackID, child.ID, targetID, -1)
					}))
				}
				items = append(items, ui.Submenu(T("Move to"), moveItems...))
			}
			if bv.Menu != nil {
				if extra := bv.Menu(); len(extra) > 0 {
					items = append(items, ui.MenuSeparator())
					items = append(items, extra...)
				}
			}
			items = append(items,
				ui.MenuSeparator(),
				ui.MenuItem(T("Close panel"), func(ggui.UI) { closeBlockActionIn(m, sw, child) }),
			)
			return iconMenu(ui.MenuWith(icon("sliders-horizontal").Size(14).Color(skin.Muted), items...).Name(T("Menu")), 6)
		})

		var middle ggui.Widget = widget.Spacer()
		if bv.Tools != nil {
			if bv.hasTools != nil {
				middle = widget.Expanded(ggui.If(bv.hasTools, func() ggui.Widget {
					return bv.Tools
				}).Else(func() ggui.Widget {
					return widget.EmptyBox()
				}))
			} else {
				middle = widget.Expanded(bv.Tools)
			}
		}

		rowItems := []ggui.Widget{handle, middle}
		if bv.Accessory != nil {
			rowItems = append(rowItems, bv.Accessory)
		}
		rowItems = append(rowItems, overflow)

		box := widget.Box(widget.Row(rowItems...).Gap(6).Align(widget.AlignCenter)).
			BindHeight(m.headerHeightVal()).Pad(0, 6, 0, 6)
		bar := surface.Widget(&dropBorder{child: box, over: dropOver})

		return widget.DropZone(bar, func(d widget.Dropped[stackTabDrag]) {
			signal.Set(dropOver, false)
			m.setStackDraggingIn(sw, false)
			m.moveStackBlockIn(sw, d.Value.StackID, d.Value.BlockID, dropTargetID, -1)
		}).Accept(func(d stackTabDrag) bool {
			return d.BlockID != "" && d.Owner == owner && !(d.StackID == stackID && d.BlockID == child.ID)
		}).OnHover(func(over bool) {
			signal.Set(dropOver, over)
		})
	})
}

// soloPanel draws a standalone panel block: dockHeader, hairline divider, and
// Body overlaid with stack drop zones while a tab drag is active.
func soloPanel(m *model, stackNode, child *layoutdoc.Node, def *blockDef, bv blockView) ggui.Widget {
	return soloPanelIn(m, nil, stackNode, child, def, bv)
}

func soloPanelIn(m *model, sw *spaceWindowState, stackNode, child *layoutdoc.Node, def *blockDef, bv blockView) ggui.Widget {
	return panelChromeIn(m, sw, ggui.Const(true), ggui.Const(stackNode), ggui.Const(child), def, bv)
}

// panelChromeIn frames a chromePanel block around a stable Body widget so
// transitioning between solo (dock header + drop zones) and tabbed (optional
// slim toolbar above Body) swaps only the lightweight header and overlay
// without unmounting Body or rebuilding the block.
func panelChromeIn(m *model, sw *spaceWindowState, solo ggui.Readable[bool], stackNode, childNode ggui.Readable[*layoutdoc.Node], def *blockDef, bv blockView) ggui.Widget {
	header := ggui.Reactive(func() ggui.Widget {
		if signal.Get(solo) {
			return widget.Column(
				soloHeaderIn(m, sw, signal.Get(stackNode), signal.Get(childNode), def, bv),
				hline(),
			).Stretch()
		}
		return tabbedPageHeader(bv)
	})
	soloDragging := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(solo) && read.Get(m.stackDraggingState(sw))
	})
	body := widget.Stack(
		bv.Body,
		ggui.If(soloDragging, func() ggui.Widget {
			return ggui.Reactive(func() ggui.Widget {
				target := signal.Get(stackNode)
				if target == nil {
					target = signal.Get(childNode)
				}
				if target == nil {
					return widget.EmptyBox()
				}
				return surface.Widget(newStackDropZonesIn(m, sw, target))
			})
		}),
	).Expand()
	return widget.Box(widget.Column(header, widget.Expanded(body)).Stretch()).Fill(skin.Surface0)
}

// tabbedPageHeader draws the optional slim bar for Tools and Accessory above
// Body inside a multi-tab stack, or EmptyBox when the block has neither.
func tabbedPageHeader(bv blockView) ggui.Widget {
	if bv.Tools == nil && bv.Accessory == nil {
		return widget.EmptyBox()
	}
	var items []ggui.Widget
	if bv.Tools != nil {
		items = append(items, widget.Expanded(bv.Tools))
	} else {
		items = append(items, widget.Spacer())
	}
	if bv.Accessory != nil {
		items = append(items, bv.Accessory)
	}
	row := widget.Row(items...).Gap(6).Align(widget.AlignCenter)
	titleInTools := bv.titleInToolsOf
	if titleInTools == nil {
		titleInTools = ggui.Const(bv.TitleInTools)
	}
	header := func() ggui.Widget {
		if signal.Get(titleInTools) {
			// The plugin's own toolbar heads its page: room above it
			// under the tab strip, its sides those of the body's lines
			// below, and no line between them, the two one header.
			return widget.Box(row).Height(tabBarHeight+8).Pad(10, 10, 4, 10)
		}
		return widget.Column(widget.Box(row).Height(tabBarHeight).Pad(0, 6, 0, 12), hline()).Stretch()
	}
	if bv.hasTools != nil {
		return ggui.If(bv.hasTools, func() ggui.Widget { return ggui.Reactive(header) })
	}
	return ggui.Reactive(header)
}
