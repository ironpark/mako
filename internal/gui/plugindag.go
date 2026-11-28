package gui

import (
	"fmt"
	"image/color"
	"math"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/gui/skin"
	"github.com/ironpark/mako/internal/protocol"
)

// dagGraphRow is one row's slice of a DAG graph: the lane its dot sits in,
// how many lanes the row spans, and the line segments passing through it.
type dagGraphRow struct {
	Col   int
	Lanes int
	Lines []dagGraphLine
}

type dagGraphLine struct {
	From, To int
	Lower    bool // from the dot to the bottom; else from the top to the dot
	// Join is that a lower line ends in a lane another line already runs
	// in: it keeps to its own lane and turns into the other at the row's
	// end, where a line to a lane it opens turns at the dot.
	Join bool
}

// dagGraph lays DAG rows out in topological lanes, children before their
// parents: each lane carries the row id it waits for, a row takes the lane
// waiting for it, and hands that lane to its first parent.
func dagGraph(items []*protocol.UiRow) []dagGraphRow {
	rows := make([]dagGraphRow, len(items))
	var lanes []string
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
	for n, r := range items {
		row := &rows[n]
		rid := r.GetId()
		col := slices.Index(lanes, rid)
		incoming := col >= 0
		if !incoming {
			col = free(lanes, -1)
			lanes = put(lanes, col, rid)
		}
		row.Col = col
		next := slices.Clone(lanes)
		for i, h := range lanes {
			switch {
			case h == "":
			case h == rid:
				if i != col || incoming {
					row.Lines = append(row.Lines, dagGraphLine{From: i, To: col})
				}
				next[i] = "" // every child's line ends at the dot
			default:
				row.Lines = append(row.Lines, dagGraphLine{From: i, To: i}, dagGraphLine{From: i, To: i, Lower: true})
			}
		}
		for k, p := range r.GetParents() {
			j := slices.Index(next, p)
			join := j >= 0
			if j < 0 {
				j = col
				if k > 0 || next[col] != "" {
					j = free(next, col)
				}
				next = put(next, j, p)
			}
			row.Lines = append(row.Lines, dagGraphLine{From: col, To: j, Lower: true, Join: join && j != col})
		}
		for len(next) > 0 && next[len(next)-1] == "" {
			next = next[:len(next)-1]
		}
		row.Lanes = max(len(lanes), len(next), col+1)
		lanes = next
	}
	return rows
}

// dagLaneColors tell the graph's lanes apart, readable on light and dark.
var dagLaneColors = []color.Color{
	skin.Hex(0x3B82F6), skin.Hex(0x22C55E), skin.Hex(0xF59E0B), skin.Hex(0xA855F7), skin.Hex(0xEC4899), skin.Hex(0x06B6D4),
}

const (
	dagLaneWidth = 12
	dagRowHeight = 54 // a row's, without a detail beneath it
	dagDotY      = 19 // the dot's centre, from the row's top
	dagMinLanes  = 2  // a row's graph is at least this wide, so plain histories line up
	dagMaxLanes  = 8  // lanes beyond are left out
	dagLineWidth = 2  // the lines' width
	dagDotRadius = 5
	dagTurn      = 10 // the radius a line turns between lanes by
)

// dagGraphWidth is how many lanes a row's graph is wide: its own, no
// fewer than dagMinLanes and no more than dagMaxLanes, so that a row's
// text starts where its own lines end rather than where the widest row's
// do, which in a narrow panel leaves it no room.
func dagGraphWidth(r dagGraphRow) int {
	return min(max(r.Lanes, dagMinLanes), dagMaxLanes)
}

// dagGraphCell paints one row's slice of the DAG graph: as tall as the row
// is, its detail included, the dot at a fixed depth from the top.
type dagGraphCell struct {
	row    dagGraphRow
	lanes  int         // how many lanes wide the graph is
	strong bool        // emphasized node (e.g. HEAD), drawn as a hollow ring
	hole   color.Color // background colour resolved at layout for halo and ring center
}

func (g *dagGraphCell) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	g.hole = ggui.ResolveColor(skin.SolidBg, env)
	return c.Constrain(ggui.Sz(float64(max(g.lanes, 1))*dagLaneWidth+4, dagRowHeight))
}

func (g *dagGraphCell) Paint(dst *ggui.Canvas, r ggui.Rect) {
	x := func(lane int) float64 { return r.Origin.X + 2 + float64(lane)*dagLaneWidth + dagLaneWidth/2 }
	top, mid, bottom := r.Origin.Y, r.Origin.Y+dagDotY, r.Origin.Y+r.Size.H
	// A lane running straight through both halves is drawn as one continuous
	// line so no seam appears at the dot's depth.
	through := map[int]bool{}
	for _, l := range g.row.Lines {
		if l.Lower && l.From == l.To && slices.Contains(g.row.Lines, dagGraphLine{From: l.From, To: l.To}) {
			through[l.From] = true
		}
	}
	for _, l := range g.row.Lines {
		if l.From >= dagMaxLanes || l.To >= dagMaxLanes {
			continue
		}
		switch {
		case l.From == l.To && through[l.From]:
			if !l.Lower { // the lower half is drawn with the upper
				dst.StrokeLine(ggui.Pt(x(l.From), top), ggui.Pt(x(l.From), bottom), dagLineWidth, dagLaneColor(l.From))
			}
		case l.From == l.To && l.Lower:
			dst.StrokeLine(ggui.Pt(x(l.From), mid), ggui.Pt(x(l.From), bottom), dagLineWidth, dagLaneColor(l.From))
		case l.From == l.To:
			dst.StrokeLine(ggui.Pt(x(l.From), top), ggui.Pt(x(l.From), mid), dagLineWidth, dagLaneColor(l.From))
		case l.Lower && l.Join:
			// Down its own lane, into the other's at the row's end.
			strokeDagTurn(dst, ggui.Pt(x(l.From), mid), ggui.Pt(x(l.To), bottom), true, dagLaneColor(l.From))
		case l.Lower:
			// Out of the dot, down the lane it opens.
			strokeDagTurn(dst, ggui.Pt(x(l.From), mid), ggui.Pt(x(l.To), bottom), false, dagLaneColor(l.To))
		default:
			// A lane ending at the dot: down it, into the dot.
			strokeDagTurn(dst, ggui.Pt(x(l.From), top), ggui.Pt(x(l.To), mid), true, dagLaneColor(l.From))
		}
	}
	if g.row.Col >= dagMaxLanes {
		return
	}
	dot, col := ggui.Pt(x(g.row.Col), mid), dagLaneColor(g.row.Col)
	// Background halo sets the dot off from the lane lines it joins.
	dst.FillCircle(dot, dagDotRadius+1.5, g.hole)
	dst.FillCircle(dot, dagDotRadius, col)
	if g.strong {
		dst.FillCircle(dot, dagDotRadius-2, g.hole)
	}
}

func dagLaneColor(lane int) color.Color { return dagLaneColors[lane%len(dagLaneColors)] }

// strokeDagTurn draws a line from a to b in two legs joined by a rounded
// corner: down a's lane and then across into b (downFirst), or across from
// a and then down b's lane.
func strokeDagTurn(dst *ggui.Canvas, a, b ggui.Point, downFirst bool, col color.Color) {
	if a.X == b.X {
		dst.StrokeLine(a, b, dagLineWidth, col)
		return
	}
	dx, dy := b.X-a.X, b.Y-a.Y
	r := min(dagTurn, math.Abs(dx), math.Abs(dy))
	sx := 1.0
	if dx < 0 {
		sx = -1
	}
	var p ggui.Path
	p.MoveTo(a.X, a.Y)
	if downFirst {
		p.LineTo(a.X, b.Y-r)
		p.QuadTo(a.X, b.Y, a.X+sx*r, b.Y)
		p.LineTo(b.X, b.Y)
	} else {
		p.LineTo(b.X-sx*r, a.Y)
		p.QuadTo(b.X, a.Y, b.X, a.Y+r)
		p.LineTo(b.X, b.Y)
	}
	dst.StrokePath(&p, dagLineWidth, col)
}

// dagRowEntry pairs one protocol row with its precomputed lane geometry so
// widget.Each can keep a stable slice signal backed by blockForm. detail
// is what the dag shows beneath the row, when it is the selected one.
type dagRowEntry struct {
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
	entries := make([]dagRowEntry, len(rows))
	for i, r := range rows {
		entries[i] = dagRowEntry{row: r, graph: graph[i], lanes: dagGraphWidth(graph[i])}
		if selected != "" && r.GetId() == selected {
			entries[i].detail = detail
		}
	}
	if st, ok := f.dags[id]; ok {
		st.entries.Set(entries)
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
		return widget.Box()
	}
	id := n.GetId()
	ds := v.form.dagState(id, rows, n.GetValue(), n.GetChildren())
	sel := v.form.local(id+"\x00sel", n.GetValue())

	list := widget.Each(ds.entries, func(item widget.EachItem[dagRowEntry]) ggui.Widget {
		// A row is drawn again when what it shows changes: its detail
		// comes and goes with the selection.
		return ggui.View(item.Value, func(e dagRowEntry) ggui.Widget {
			return v.dagRowWidget(n, e, sel, bare)
		})
	}).Stretch().ItemEqual(equalDagEntry).EstimatedExtent(dagRowHeight)

	var out ggui.Widget = widget.Scroll(widget.Padding(list, 0, 0, 4, 0)).
		Key(v.block + "\x00" + v.scope + "\x00dag\x00" + id).
		BindOffset(ds.offset).
		Bar(skin.Surface3)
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
		sel.Set(rowID)
		if n.GetChange() {
			v.send(nodeID, protocol.UiChange, rowID)
		}
	}
	cell := &dagGraphCell{row: g, lanes: e.lanes, strong: r.GetStrong()}

	var body ggui.Widget
	if len(e.detail) == 0 {
		body = ui.ButtonOf(
			widget.Box(widget.Row(cell, widget.Expanded(textCol)).Gap(8).Align(widget.AlignStart)).Pad(0, 12, 0, 14),
			choose).Ghost().Pad(0).Radius(0).Name(rowName)
	} else {
		// The detail is the row's own, under its text: the graph's lines
		// run on beside it, and its controls are theirs, not the row's.
		kids := make([]ggui.Widget, 0, len(e.detail))
		for _, c := range e.detail {
			kids = append(kids, v.nodeLayout(c, false, false, true))
		}
		head := ui.ButtonOf(textCol, choose).Ghost().Pad(0).Radius(0).Name(rowName)
		right := widget.Column(head, widget.Padding(widget.Column(kids...).Gap(6).Stretch(), 0, 0, 10, 0)).Stretch()
		body = widget.Box(widget.Row(cell, widget.Expanded(right)).Gap(8).Stretch()).Pad(0, 12, 0, 14)
	}

	chosen := ggui.Map(sel, func(cur string) bool { return cur != "" && cur == rowID })
	row := ggui.View(chosen, func(on bool) ggui.Widget {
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
