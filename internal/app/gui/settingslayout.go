package gui

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// A settings page uses a wide window's room: past settingsTwoCol its
// sections stand in two columns (twoColumns, responsiveGrid), and past
// settingsWide a list stands beside what is chosen in it (listBeside).
// Narrower, everything is one column.

const (
	// settingsMaxWidth is the widest a page's content runs.
	settingsMaxWidth = 1600
	// settingsWide is the content width from which listBeside lays its list
	// beside its detail.
	settingsWide = 860
	// settingsTwoCol is the content width from which a page's sections stand
	// in two side-by-side columns.
	settingsTwoCol = 980
	// settingsColumnGap is the horizontal gap between side-by-side columns.
	settingsColumnGap = 24
	// pageGap is the room between a page's head and its sections, and
	// between them.
	pageGap = 28
	// sectionGap is the room between a heading and its cards, and between
	// the cards.
	sectionGap = 10
)

// page is a settings page's sections, one under another.
func page(sections ...ggui.Widget) ggui.Widget {
	return surface.Widget(&settingsColumn{sections: sections})
}

// settingsColumn is a page's sections. One with nothing to show takes no
// room, nor a gap.
type settingsColumn struct {
	sections []ggui.Widget
	rects    []ggui.Rect
}

func (s *settingsColumn) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := c.MaxW
	s.rects = s.rects[:0]
	var y float64
	for _, sec := range s.sections {
		h := ggui.MeasureWidget(sec, ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}, env).H
		if h > 0 && y > 0 {
			y += pageGap
		}
		s.rects = append(s.rects, ggui.Rct(ggui.Pt(0, y), ggui.Sz(w, h)))
		y += h
	}
	return c.Constrain(ggui.Sz(w, y))
}

func (s *settingsColumn) Paint(dst *ggui.Canvas, r ggui.Rect) {
	for i, sec := range s.sections {
		at := s.rects[i]
		dst.Paint(sec, ggui.Rct(ggui.Pt(r.Origin.X+at.Origin.X, r.Origin.Y+at.Origin.Y), at.Size))
	}
}

// section is a heading over its cards.
func section(title string, children ...ggui.Widget) ggui.Widget {
	return widget.Column(
		widget.Box(muted(widget.Text(title).Size(12.5))).Pad(0, 4),
		widget.Column(children...).Gap(sectionGap).Stretch(),
	).Gap(sectionGap).Stretch()
}

// twoColumns places items in a single column below settingsTwoCol, and in
// two side-by-side columns at or above it. left and right name the indices
// of items in each wide column so every child widget is created once and
// keeps its state across window resizes.
func twoColumns(items []ggui.Widget, left, right []int) ggui.Widget {
	return surface.Widget(&twoColLayout{
		breakpoint: settingsTwoCol,
		colGap:     settingsColumnGap,
		rowGap:     pageGap,
		items:      items,
		left:       left,
		right:      right,
	})
}

type twoColLayout struct {
	breakpoint  float64
	colGap      float64
	rowGap      float64
	items       []ggui.Widget
	left, right []int

	wide  bool
	rects []ggui.Rect
}

func (l *twoColLayout) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := c.MaxW
	if len(l.rects) != len(l.items) {
		l.rects = make([]ggui.Rect, len(l.items))
	}
	l.wide = w >= l.breakpoint
	if !l.wide {
		var y float64
		childC := ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}
		for i, item := range l.items {
			if i > 0 {
				y += l.rowGap
			}
			sz := ggui.MeasureWidget(item, childC, env)
			l.rects[i] = ggui.Rct(ggui.Pt(0, y), ggui.Sz(w, sz.H))
			y += sz.H
		}
		return c.Constrain(ggui.Sz(w, y))
	}
	colW := max((w-l.colGap)/2, 0)
	childC := ggui.Constraints{MinW: colW, MaxW: colW, MaxH: ggui.Unbounded}
	var leftY, rightY float64
	for k, idx := range l.left {
		if k > 0 {
			leftY += l.rowGap
		}
		sz := ggui.MeasureWidget(l.items[idx], childC, env)
		l.rects[idx] = ggui.Rct(ggui.Pt(0, leftY), ggui.Sz(colW, sz.H))
		leftY += sz.H
	}
	for k, idx := range l.right {
		if k > 0 {
			rightY += l.rowGap
		}
		sz := ggui.MeasureWidget(l.items[idx], childC, env)
		l.rects[idx] = ggui.Rct(ggui.Pt(colW+l.colGap, rightY), ggui.Sz(colW, sz.H))
		rightY += sz.H
	}
	return c.Constrain(ggui.Sz(w, max(leftY, rightY)))
}

func (l *twoColLayout) Paint(dst *ggui.Canvas, r ggui.Rect) {
	ox, oy := r.Origin.X, r.Origin.Y
	for i, item := range l.items {
		cr := l.rects[i]
		dst.Paint(item, ggui.Rct(ggui.Pt(ox+cr.Origin.X, oy+cr.Origin.Y), cr.Size))
	}
}

// responsiveGrid lays items in one column below breakpoint and in cols
// equal-width columns at or above it.
func responsiveGrid(breakpoint float64, cols int, colGap, rowGap float64, items ...ggui.Widget) ggui.Widget {
	return responsiveColumns(func(w float64) int {
		if w >= breakpoint {
			return cols
		}
		return 1
	}, colGap, rowGap, items...)
}

// responsiveColumns lays items in a number of equal-width columns chosen
// by colsFor from the available width, keeping each child widget alive
// across resizes.
func responsiveColumns(colsFor func(w float64) int, colGap, rowGap float64, items ...ggui.Widget) ggui.Widget {
	return surface.Widget(&responsiveGridLayout{
		colsFor: colsFor,
		colGap:  colGap,
		rowGap:  rowGap,
		items:   items,
	})
}

type responsiveGridLayout struct {
	colsFor func(w float64) int
	colGap  float64
	rowGap  float64
	items   []ggui.Widget

	rects []ggui.Rect
}

func (g *responsiveGridLayout) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := c.MaxW
	if len(g.rects) != len(g.items) {
		g.rects = make([]ggui.Rect, len(g.items))
	}
	cols := max(g.colsFor(w), 1)
	if cols == 1 {
		var y float64
		childC := ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}
		for i, item := range g.items {
			if i > 0 {
				y += g.rowGap
			}
			sz := ggui.MeasureWidget(item, childC, env)
			g.rects[i] = ggui.Rct(ggui.Pt(0, y), ggui.Sz(w, sz.H))
			y += sz.H
		}
		return c.Constrain(ggui.Sz(w, y))
	}
	colW := max((w-g.colGap*float64(cols-1))/float64(cols), 0)
	childC := ggui.Constraints{MinW: colW, MaxW: colW, MaxH: ggui.Unbounded}
	var y float64
	for rowStart := 0; rowStart < len(g.items); rowStart += cols {
		if rowStart > 0 {
			y += g.rowGap
		}
		var rowH float64
		rowEnd := min(rowStart+cols, len(g.items))
		for i := rowStart; i < rowEnd; i++ {
			col := i - rowStart
			sz := ggui.MeasureWidget(g.items[i], childC, env)
			g.rects[i] = ggui.Rct(ggui.Pt(float64(col)*(colW+g.colGap), y), ggui.Sz(colW, sz.H))
			rowH = max(rowH, sz.H)
		}
		y += rowH
	}
	return c.Constrain(ggui.Sz(w, y))
}

func (g *responsiveGridLayout) Paint(dst *ggui.Canvas, r ggui.Rect) {
	ox, oy := r.Origin.X, r.Origin.Y
	for i, item := range g.items {
		cr := g.rects[i]
		dst.Paint(item, ggui.Rct(ggui.Pt(ox+cr.Origin.X, oy+cr.Origin.Y), cr.Size))
	}
}

// listBesideMinWidth and listBesideMaxWidth bound the width of a
// listBeside's list as the page widens.
const (
	listBesideMinWidth = 320
	listBesideMaxWidth = 440
)

// listBeside lays list beside detail, what is chosen in it, where there is
// the room, and narrow, the list with what is chosen unfolded in it,
// where there is not.
func listBeside(list, detail, narrow ggui.Widget) ggui.Widget {
	return surface.Widget(&listBesideLayout{list: list, detail: detail, narrow: narrow})
}

type listBesideLayout struct {
	list, detail, narrow ggui.Widget

	wide           bool
	listW, detailW float64
	listH, detailH float64
	gap            float64
	narrowH        float64
}

func (l *listBesideLayout) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := c.MaxW
	l.wide = w >= settingsWide
	if !l.wide {
		l.narrowH = ggui.MeasureWidget(l.narrow, ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}, env).H
		return c.Constrain(ggui.Sz(w, l.narrowH))
	}
	l.gap = pick[float64](w >= settingsTwoCol, settingsColumnGap, 20)
	l.listW = min(max(w*0.30, listBesideMinWidth), listBesideMaxWidth)
	l.detailW = max(w-l.listW-l.gap, 0)
	l.listH = ggui.MeasureWidget(l.list, ggui.Constraints{MinW: l.listW, MaxW: l.listW, MaxH: ggui.Unbounded}, env).H
	l.detailH = ggui.MeasureWidget(l.detail, ggui.Constraints{MinW: l.detailW, MaxW: l.detailW, MaxH: ggui.Unbounded}, env).H
	return c.Constrain(ggui.Sz(w, max(l.listH, l.detailH)))
}

func (l *listBesideLayout) Paint(dst *ggui.Canvas, r ggui.Rect) {
	x, y, w := r.Origin.X, r.Origin.Y, r.Size.W
	if !l.wide {
		dst.Paint(l.narrow, ggui.Rct(ggui.Pt(x, y), ggui.Sz(w, l.narrowH)))
		return
	}
	dst.Paint(l.list, ggui.Rct(ggui.Pt(x, y), ggui.Sz(l.listW, l.listH)))
	dst.Paint(l.detail, ggui.Rct(ggui.Pt(x+l.listW+l.gap, y), ggui.Sz(l.detailW, l.detailH)))
}

// listItem is a row of a listBeside's list: what it shows, marked while
// it is the one chosen, which a tap chooses.
func listItem(content ggui.Widget, chosen ggui.Readable[bool], choose func(), name string) ggui.Widget {
	button := ui.ButtonWith(content, signal.Action(choose)).Ghost().Pad(8, 10).Radius(7).Name(name)
	return ggui.View(chosen, func(on bool) ggui.Widget {
		if on {
			return widget.Box(button).Fill(skin.SidebarSel).Radius(7)
		}
		return button
	})
}

// detailCard is the card listBeside shows what is chosen in: its
// heading over its fields.
func detailCard(head, body ggui.Widget) ggui.Widget {
	return widget.Box(widget.Column(head, hline(), body).Gap(14).Stretch()).Pad(18, 22).
		Fill(skin.Surface1).Border(1, skin.Border).Radius(10)
}

// addField is how a list's page adds to it: a name typed and Add, and
// what went wrong under them. Compact, for listBeside's list, it
// puts its title over the field rather than beside it.
func addField(title, hint, placeholder, fieldName string, name, note *ggui.StateValue[string], add func(), compact bool) ggui.Widget {
	field := ui.TextField(name).Placeholder(placeholder).Name(fieldName).OnSubmit(func(string) { add() })
	button := ui.Button(T("Add"), signal.Action(add)).Outline()
	hasNote := ggui.Map(note, func(s string) bool { return s != "" })
	noteText := ggui.If(hasNote, func() ggui.Widget { return widget.TextOf(note).Size(12).Color(skin.DotDown) })
	if compact {
		return widget.Box(widget.Column(
			ui.Tooltip(widget.Text(title).Size(13), hint),
			widget.Row(widget.Expanded(field), button).Gap(8),
			noteText,
		).Gap(8).Stretch()).Pad(12, 14)
	}
	return widget.Column(
		row(title, hint, widget.Row(widget.Box(field).Width(160), button).Gap(8)),
		ggui.If(hasNote, func() ggui.Widget { return widget.Box(noteText).Pad(0, 16, 12, 16) }),
	).Stretch()
}

// settingPair keeps the control at its natural width. If that would leave
// too little room to read the label, the control moves below it.
type settingPair struct {
	label, control         ggui.Widget
	labelRect, controlRect ggui.Rect
}

func (p *settingPair) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	const minLabel, gap, runGap = 168, 24, 8
	control := ggui.MeasureWidget(p.control, c.Loosen(), env)
	width := c.MaxW - control.W - gap
	stack := width < minLabel
	if stack {
		width = c.MaxW
	}
	label := ggui.MeasureWidget(p.label, ggui.Constraints{MinW: width, MaxW: width, MaxH: c.MaxH}, env)
	h := max(label.H, control.H)
	p.labelRect = ggui.Rct(ggui.Pt(0, (h-label.H)/2), label)
	p.controlRect = ggui.Rct(ggui.Pt(c.MaxW-control.W, (h-control.H)/2), control)
	if stack {
		p.labelRect.Origin = ggui.Pt(0, 0)
		p.controlRect.Origin = ggui.Pt(0, label.H+runGap)
		h = label.H + runGap + control.H
	}
	return c.Constrain(ggui.Sz(c.MaxW, h))
}

func (p *settingPair) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(p.label, ggui.Rct(r.Origin.Add(p.labelRect.Origin), p.labelRect.Size))
	dst.Paint(p.control, ggui.Rct(r.Origin.Add(p.controlRect.Origin), p.controlRect.Size))
}
