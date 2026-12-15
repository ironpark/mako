package blockview

import (
	"fmt"
	"image/color"
	"math"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// dagGraphRow is one row's slice of a DAG graph: the lane its dot sits in,
// the colour its dot is, how many lanes the row spans, and the line
// segments passing through it.
type dagGraphRow struct {
	Col   int
	Color int
	Lanes int
	Lines []dagGraphLine
}

type dagGraphLine struct {
	From, To int
	Lower    bool // from the dot to the bottom; else from the top to the dot
	// Join is that a lower line ends in a lane another line already runs
	// in: it keeps to its own lane and turns into the other at the row's
	// end, where a line to a lane it opens turns as it leaves the dot.
	Join bool
	// Color is the line's colour, by its branch: a lane keeps one while
	// the same line of commits runs in it.
	Color int
}

// dagGraph lays DAG rows out in topological lanes, children before their
// parents: each lane carries the row id it waits for, a row takes the lane
// waiting for it, and hands that lane to its first parent. A lane opened
// for a new line of commits takes a colour of its own, one its neighbours
// do not have where it can.
func dagGraph(items []*protocol.UiRow) []dagGraphRow {
	rows := make([]dagGraphRow, len(items))
	var lanes []string
	var colors []int
	nextColor := 0
	free := func(ls []string, not int) int {
		for i, id := range ls {
			if id == "" && i != not {
				return i
			}
		}
		return len(ls)
	}
	put := func(ls []string, i int, id string) []string {
		for len(ls) <= i {
			ls = append(ls, "")
		}
		ls[i] = id
		return ls
	}
	// open gives lane i, in the lanes ls, a colour for a new line.
	open := func(ls []string, i int) {
		for len(colors) <= i {
			colors = append(colors, 0)
		}
		near := func(c int) bool {
			for _, k := range []int{i - 1, i + 1} {
				if k >= 0 && k < len(ls) && k < len(colors) && ls[k] != "" && colors[k] == c {
					return true
				}
			}
			return false
		}
		c := nextColor % len(dagLaneColors)
		for range len(dagLaneColors) {
			if !near(c) {
				break
			}
			c = (c + 1) % len(dagLaneColors)
		}
		colors[i] = c
		nextColor = c + 1
	}
	for n, r := range items {
		row := &rows[n]
		rid := r.GetId()
		col := slices.Index(lanes, rid)
		incoming := col >= 0
		if !incoming {
			col = free(lanes, -1)
			lanes = put(lanes, col, rid)
			open(lanes, col)
		}
		row.Col, row.Color = col, colors[col]
		next := slices.Clone(lanes)
		for i, h := range lanes {
			switch {
			case h == "":
			case h == rid:
				if i != col || incoming {
					row.Lines = append(row.Lines, dagGraphLine{From: i, To: col, Color: colors[i]})
				}
				next[i] = "" // every child's line ends at the dot
			default:
				row.Lines = append(row.Lines,
					dagGraphLine{From: i, To: i, Color: colors[i]},
					dagGraphLine{From: i, To: i, Lower: true, Color: colors[i]})
			}
		}
		for k, p := range r.GetParents() {
			j := slices.Index(next, p)
			if k == 0 && j > col {
				// The first parent is awaited in a lane right of this one:
				// this line keeps its lane and its colour, and the other
				// line turns into it as it leaves this row.
				for li := range row.Lines {
					if l := &row.Lines[li]; l.Lower && l.From == j && l.To == j {
						l.To, l.Join = col, true
					}
				}
				next[j] = ""
				j = -1
			}
			join := j >= 0
			color := colors[col]
			if j < 0 {
				j = col
				if k > 0 || next[col] != "" {
					j = free(next, col)
				}
				next = put(next, j, p)
				if j != col {
					open(next, j)
					color = colors[j]
				}
			}
			row.Lines = append(row.Lines, dagGraphLine{From: col, To: j, Lower: true, Join: join && j != col, Color: color})
		}
		for len(next) > 0 && next[len(next)-1] == "" {
			next = next[:len(next)-1]
		}
		row.Lanes = max(len(lanes), len(next), col+1)
		lanes = next
	}
	return rows
}

// dagLaneColors tell the graph's lines apart, readable on light and dark.
var dagLaneColors = []color.Color{
	skin.Hex(0x3B82F6), skin.Hex(0x22C55E), skin.Hex(0xF59E0B), skin.Hex(0xA855F7), skin.Hex(0xEC4899), skin.Hex(0x06B6D4),
}

const (
	dagLaneWidth = 12
	dagRowHeight = 54 // a row's, without a detail beneath it
	dagDotY      = 19 // the dot's centre, from the row's top
	dagMinLanes  = 2  // the graph is at least this wide, so plain histories line up
	dagMaxLanes  = 16 // lanes beyond are drawn in the last
	dagLineWidth = 2  // the lines' width
	dagDotRadius = 5
	dagMergeDot  = 4    // a merge commit's dot, smaller: where lines meet, not work done
	dagBand      = 22   // how tall a turn between lanes is at most
	dagWidthPart = 0.16 // how much of a row the graph may take before its outer lanes fold
	dagMinShown  = 4    // lanes the graph keeps however narrow the row
)

// dagGraphWidth is how many lanes wide the graph of rows is: its widest
// row's, no fewer than dagMinLanes and no more than dagMaxLanes, the same
// for every row so that their text starts at one column.
func dagGraphWidth(rows []dagGraphRow) int {
	w := dagMinLanes
	for _, r := range rows {
		w = max(w, r.Lanes)
	}
	return min(w, dagMaxLanes)
}

// dagGraphCell paints one row's slice of the DAG graph: as tall as the row
// is, its detail included, the dot at a fixed depth from the top. A graph
// wider than the row has room for folds its outer lanes into its last.
type dagGraphCell struct {
	row    dagGraphRow
	lanes  int         // how many lanes wide the graph is
	shown  int         // how many lanes the row has room for, set at layout
	strong bool        // emphasized node (e.g. HEAD), drawn as a hollow ring
	merge  bool        // a merge commit, its dot smaller
	bg     color.Color // the row's background: under the dot's halo and in a ring's centre
	hole   color.Color // bg as the theme in force has it
	faint  color.Color // a folded lane's colour, as the theme in force has it
}

func (g *dagGraphCell) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	g.hole = ggui.ResolveColor(g.bg, env)
	g.faint = uitheme.Fade(ggui.ResolveColor(skin.ExtraMuted, env), float64(0x99)/255)
	g.shown = max(g.lanes, 1)
	if !math.IsInf(c.MaxW, 0) && c.MaxW > 0 {
		room := int((c.MaxW*dagWidthPart - 4) / dagLaneWidth)
		g.shown = min(g.shown, max(room, dagMinShown))
	}
	return c.Constrain(ggui.Sz(float64(g.shown)*dagLaneWidth+4, dagRowHeight))
}

func (g *dagGraphCell) Paint(dst *ggui.Canvas, r ggui.Rect) {
	fold := func(lane int) int { return min(lane, g.shown-1) }
	x := func(lane int) float64 {
		return r.Origin.X + 2 + float64(fold(lane))*dagLaneWidth + dagLaneWidth/2
	}
	top, mid, bottom := r.Origin.Y, r.Origin.Y+dagDotY, r.Origin.Y+r.Size.H
	band := min(bottom-mid, dagBand)
	// A lane running straight through both halves is drawn as one continuous
	// line so no seam appears at the dot's depth.
	through := map[int]bool{}
	for _, l := range g.row.Lines {
		if l.Lower && l.From == l.To && slices.Contains(g.row.Lines, dagGraphLine{From: l.From, To: l.To, Color: l.Color}) {
			through[l.From] = true
		}
	}
	for _, l := range g.row.Lines {
		col := dagLaneColor(l.Color)
		if l.From >= g.shown || l.To >= g.shown {
			// A folded lane's line is a faint trace in the last lane.
			col = g.faint
		}
		a, b := x(l.From), x(l.To)
		switch {
		case l.From == l.To && through[l.From]:
			if !l.Lower { // the lower half is drawn with the upper
				dst.StrokeLine(ggui.Pt(a, top), ggui.Pt(a, bottom), dagLineWidth, col)
			}
		case !l.Lower:
			// Down into the dot, turning across on the way where it comes
			// from another lane.
			strokeDagS(dst, ggui.Pt(a, top), ggui.Pt(b, mid), col)
		case a == b:
			dst.StrokeLine(ggui.Pt(a, mid), ggui.Pt(a, bottom), dagLineWidth, col)
		case l.Join:
			// Down its own lane, turning into the other's as the row ends.
			dst.StrokeLine(ggui.Pt(a, mid), ggui.Pt(a, bottom-band), dagLineWidth, col)
			strokeDagS(dst, ggui.Pt(a, bottom-band), ggui.Pt(b, bottom), col)
		default:
			// Out of the dot across to the lane it opens, and down it.
			strokeDagS(dst, ggui.Pt(a, mid), ggui.Pt(b, mid+band), col)
			dst.StrokeLine(ggui.Pt(b, mid+band), ggui.Pt(b, bottom), dagLineWidth, col)
		}
	}
	dot := ggui.Pt(x(g.row.Col), mid)
	col := dagLaneColor(g.row.Color)
	if g.row.Col >= g.shown {
		col = g.faint
	}
	radius := float64(dagDotRadius)
	if g.merge && !g.strong {
		radius = dagMergeDot
	}
	// A halo of the row's background sets the dot off from the lines it joins.
	dst.FillCircle(dot, radius+1.5, g.hole)
	dst.FillCircle(dot, radius, col)
	if g.strong {
		dst.FillCircle(dot, radius-2, g.hole)
	}
}

func dagLaneColor(c int) color.Color { return dagLaneColors[c%len(dagLaneColors)] }

// strokeDagS draws a line from a to b: straight down where they share a
// lane, else an S curve leaving and arriving upright.
func strokeDagS(dst *ggui.Canvas, a, b ggui.Point, c color.Color) {
	if a.X == b.X {
		dst.StrokeLine(a, b, dagLineWidth, c)
		return
	}
	m := (a.Y + b.Y) / 2
	var p ggui.Path
	p.MoveTo(a.X, a.Y)
	p.CubicTo(a.X, m, b.X, m, b.X, b.Y)
	dst.StrokePath(&p, dagLineWidth, c)
}

// dagRowEntry pairs one protocol row with its precomputed lane geometry so
// widget.Each can keep a stable slice signal backed by blockForm. detail
// is what the dag shows beneath the row, when it is the selected one.
type dagRowEntry struct {
	idx    int
	row    *protocol.UiRow
	graph  dagGraphRow
	lanes  int
	detail []*protocol.UiNode
}

// dagViewState holds persistent row and scroll offset signals for one dag node
// in a blockForm so unrelated BlockUpdates do not jump the commit history scroll.
type dagViewState struct {
	entries *ggui.StateValue[[]dagRowEntry]
	offset  *ggui.StateValue[float64]
}

func equalDagEntry(a, b dagRowEntry) bool {
	return a.lanes == b.lanes &&
		a.graph.Col == b.graph.Col &&
		a.graph.Lanes == b.graph.Lanes &&
		slices.Equal(a.graph.Lines, b.graph.Lines) &&
		proto.Equal(a.row, b.row) &&
		slices.EqualFunc(a.detail, b.detail, func(x, y *protocol.UiNode) bool { return proto.Equal(x, y) })
}

func equalDagEntries(a, b []dagRowEntry) bool { return slices.EqualFunc(a, b, equalDagEntry) }

// dagState is the dag's rows as its list shows them: detail, the dag's
// children, goes with the row selected.
func (f *blockForm) dagState(id string, rows []*protocol.UiRow, selected string, detail []*protocol.UiNode) *dagViewState {
	if f.dags == nil {
		f.dags = map[string]*dagViewState{}
	}
	graph := dagGraph(rows)
	lanes := dagGraphWidth(graph)
	entries := make([]dagRowEntry, len(rows))
	for i, r := range rows {
		entries[i] = dagRowEntry{idx: i, row: r, graph: graph[i], lanes: lanes}
		if selected != "" && r.GetId() == selected {
			entries[i].detail = detail
		}
	}
	if st, ok := f.dags[id]; ok {
		signal.Set(st.entries, entries)
		return st
	}
	st := &dagViewState{
		entries: ggui.State(entries).WithEqual(equalDagEntries),
		offset:  ggui.State(0.0),
	}
	f.dags[id] = st
	return st
}

// dagNode renders a virtualized data-driven DAG (commit graph) node. Its
// children are the detail of the row its value selects, shown beneath that
// row, the graph's lines running on beside it.
func (v *treeView) dagNode(n *protocol.UiNode, bare bool) ggui.Widget {
	rows := n.GetRows()
	if len(rows) == 0 {
		if note := n.GetText(); note != "" {
			return widget.Box(muted(widget.Text(note).Size(12.5))).Pad(14, 16)
		}
		return widget.EmptyBox()
	}
	id := n.GetId()
	ds := v.form.dagState(id, rows, n.GetValue(), n.GetChildren())
	sel := v.form.local(id+"\x00sel", n.GetValue())

	list := widget.VirtualList(ds.entries, func(e dagRowEntry) int { return e.idx }, func(_ ggui.Build, _ int, item ggui.Source[dagRowEntry]) ggui.Widget {
		// A row is drawn again when what it shows changes: its detail
		// comes and goes with the selection.
		return ggui.View(item, func(e dagRowEntry) ggui.Widget {
			return v.dagRowWidget(n, e, sel, bare)
		})
	}).Stretch().ItemEqual(equalDagEntry).EstimatedExtent(dagRowHeight)

	var out ggui.Widget = skin.Scroll(widget.Padding(list, 0, 0, 4, 0)).
		Key(v.block + "\x00" + v.scope + "\x00dag\x00" + id).
		BindOffset(ds.offset).
		Gutter()
	if h := n.GetMaxHeight(); h > 0 {
		out = widget.Box(out).MaxHeight(h)
	}
	return v.maybeDragDrop(out, n, bare)
}

// dagRowWidget builds one row of a dag node: its lane graph cell, primary
// text and ref badges, the detail line with the meta and its badges at the
// end, selection highlight, tap event, optional row context menu, and,
// for the selected row, the dag's detail beneath.
func (v *treeView) dagRowWidget(n *protocol.UiNode, e dagRowEntry, sel *ggui.StateValue[string], bare bool) ggui.Widget {
	r, g := e.row, e.graph
	rowID := r.GetId()
	var top []ggui.Widget
	if r.GetIcon() != "" {
		top = append(top, pluginIcon(r.GetIcon()).Size(12).Color(toneColor(cmpTone(r.GetTone(), "muted"))))
	}
	subject := widget.Text(r.GetText()).Size(13).Weight(ggui.WeightSemibold).Color(toneColor(r.GetTone())).NoWrap().Ellipsis()
	top = append(top, widget.Expanded(subject))
	if bs := r.GetBadges(); len(bs) > 0 {
		top = append(top, renderDagBadges(bs)...)
	}

	var lines []ggui.Widget
	lines = append(lines, widget.Row(top...).Gap(6).Align(widget.AlignCenter))
	if r.GetDetail() != "" || r.GetMeta() != "" || len(r.GetMetaBadges()) > 0 {
		var bottom []ggui.Widget
		bottom = append(bottom, widget.Expanded(widget.Text(r.GetDetail()).Size(12).Color(skin.Muted).NoWrap().Ellipsis()))
		for _, b := range r.GetMetaBadges() {
			bottom = append(bottom, renderMetaBadge(b))
		}
		if r.GetMeta() != "" {
			bottom = append(bottom, widget.Text(r.GetMeta()).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted).NoWrap())
		}
		lines = append(lines, widget.Row(bottom...).Gap(6).Align(widget.AlignCenter))
	}
	textCol := widget.Box(widget.Column(lines...).Gap(3).Stretch()).Height(dagRowHeight).Pad(9, 0, 8, 0)

	nodeID := n.GetId()
	rowName := cmpTone(r.GetText(), rowID)
	choose := func() {
		if bare || n.GetDisabled() {
			return
		}
		signal.Set(sel, rowID)
		if n.GetChange() {
			v.send(nodeID, protocol.UiChange, rowID)
		}
	}
	// The row is drawn anew as it is picked: its dot's halo is the row's
	// background, lit when picked.
	var kids []ggui.Widget
	for _, c := range e.detail {
		kids = append(kids, v.nodeLayout(c, false, false, true))
	}
	chosen := ggui.Map(sel, func(cur string) bool { return cur != "" && cur == rowID })
	row := ggui.View(chosen, func(on bool) ggui.Widget {
		bg := skin.SolidBg
		if on {
			bg = skin.Surface1
		}
		cell := &dagGraphCell{row: g, lanes: e.lanes, strong: r.GetStrong(), merge: len(r.GetParents()) > 1, bg: bg}
		var body ggui.Widget
		if len(kids) == 0 {
			body = ui.ButtonWith(
				widget.Box(widget.Row(surface.Widget(cell), widget.Expanded(textCol)).Gap(8).Align(widget.AlignStart)).Pad(0, 4, 0, 14),
				signal.Action(choose)).Ghost().Pad(0).Radius(0).Name(rowName)
		} else {
			// The detail is the row's own, under its text: the graph's lines
			// run on beside it, and its controls are theirs, not the row's.
			head := ui.ButtonWith(textCol, signal.Action(choose)).Ghost().Pad(0).Radius(0).Name(rowName)
			right := widget.Column(head, widget.Padding(widget.Column(kids...).Gap(6).Stretch(), 0, 0, 10, 0)).Stretch()
			body = widget.Box(widget.Row(surface.Widget(cell), widget.Expanded(right)).Gap(8).Stretch()).Pad(0, 4, 0, 14)
		}
		box := widget.Box(body)
		if on {
			box = box.Fill(skin.Surface1)
		}
		return box
	})

	if !bare && n.GetContextMenu() != "" {
		return v.withContextMenu(row, n, rowID, cmpTone(r.GetMeta(), rowName))
	}
	return row
}

// renderMetaBadge renders a badge of a row's second line: an icon alone a
// mark, a text without a variant a quiet note in its tone, and any other
// badge as a badge is.
func renderMetaBadge(b *protocol.UiBadge) ggui.Widget {
	if b.GetVariant() == "" && b.GetText() != "" {
		fg := toneColor(cmpTone(b.GetTone(), "muted"))
		lbl := widget.Text(b.GetText()).Size(11).Color(fg).NoWrap()
		if b.GetIcon() == "" {
			return lbl
		}
		return widget.Row(pluginIcon(b.GetIcon()).Size(12).Color(fg), lbl).Gap(3).Align(widget.AlignCenter)
	}
	return renderBadgeIn(b, true)
}

// renderDagBadges renders up to 2 trailing badges on a DAG row plus a "+N"
// overflow indicator when more are present, matching native refBadges().
func renderDagBadges(badges []*protocol.UiBadge) []ggui.Widget {
	out := make([]ggui.Widget, 0, min(len(badges), 3))
	for i, b := range badges {
		if i == 2 {
			out = append(out, muted(widget.Text(fmt.Sprintf("+%d", len(badges)-i)).Size(10.5)))
			break
		}
		out = append(out, renderBadgeIn(b, true))
	}
	return out
}
