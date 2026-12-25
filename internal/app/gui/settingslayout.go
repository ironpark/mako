package gui

import (
	"cmp"
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// A settings page is one column of sections. With room for it a list stands
// beside what is chosen in it (listBeside).

const (
	// settingsWide is the content width from which listBeside lays its list
	// beside its detail.
	settingsWide = 860
	// pageGap is the room between a page's head and its sections, and
	// between them.
	pageGap = 28
	// sectionGap is the room between a heading and its cards, and between
	// the cards.
	sectionGap = 10
	// rowInset is how far a row that hangs on the one over it stands in.
	rowInset = 20
	// fieldWidth is the width of a text field or a choice at the end of a
	// row, and numberWidth of a number's.
	fieldWidth  = 240
	numberWidth = 140
)

// page is a settings page's sections, one under another.
func page(sections ...ggui.Widget) ggui.Widget {
	return surface.Widget(&settingsColumn{items: sections, gap: pageGap})
}

// settingsColumn is a page's sections, or a card's rows. One with nothing
// to show takes no room, nor a gap or a hairline.
type settingsColumn struct {
	items []ggui.Widget
	gap   float64
	ruled bool    // a hairline between items
	inset float64 // the room at the items' left, which hairlines cross

	rects []ggui.Rect
	rules []float64 // the hairlines' tops
	line  color.Color
}

func (s *settingsColumn) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := c.MaxW
	s.line = skin.Border.Resolve(env)
	s.rects, s.rules = s.rects[:0], s.rules[:0]
	var y float64
	for _, item := range s.items {
		iw := max(w-s.inset, 0)
		h := ggui.MeasureWidget(item, ggui.Constraints{MinW: iw, MaxW: iw, MaxH: ggui.Unbounded}, env).H
		if h > 0 && y > 0 {
			if s.ruled {
				s.rules = append(s.rules, y)
				y++
			}
			y += s.gap
		}
		s.rects = append(s.rects, ggui.Rct(ggui.Pt(s.inset, y), ggui.Sz(iw, h)))
		y += h
	}
	return c.Constrain(ggui.Sz(w, y))
}

func (s *settingsColumn) Paint(dst *ggui.Canvas, r ggui.Rect) { s.paintRows(dst, r) }

func (s *settingsColumn) paintRows(dst *ggui.Canvas, r ggui.Rect) {
	for _, y := range s.rules {
		dst.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+y), ggui.Sz(r.Size.W, 1)), s.line)
	}
	for i, item := range s.items {
		if at := s.rects[i]; at.Size.H > 0 {
			dst.Paint(item, ggui.Rct(r.Origin.Add(at.Origin), at.Size))
		}
	}
}

// rowsUnder are the rows of a card that mean something only while on, the
// setting of the row over them, is set. They stand in under it, and are away
// while it is not, unless a search led to one of them.
func rowsUnder(on ggui.Readable[bool], rows ...ggui.Widget) ggui.Widget {
	return ggui.View(on, func(on bool) ggui.Widget {
		return surface.Widget(&dependentRows{on: on, settingsColumn: settingsColumn{items: rows, ruled: true, inset: rowInset}})
	})
}

type dependentRows struct {
	settingsColumn
	on     bool
	sought bool
}

// soughtKey is where the row a search led to says that it is one of those
// being laid out.
var soughtKey = ggui.NewEnvKey[*bool]("settings sought")

func (d *dependentRows) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	d.sought = false
	if !d.on {
		if title, _ := env.Get(settingsTargetKey); title == "" {
			d.rects, d.rules = nil, nil
			return ggui.Sz(c.MaxW, 0)
		}
		env = env.With(soughtKey, &d.sought)
	}
	size := d.settingsColumn.Layout(c, env)
	if !d.on && !d.sought {
		d.rects, d.rules = nil, nil
		return ggui.Sz(c.MaxW, 0)
	}
	return size
}

func (d *dependentRows) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if len(d.rects) > 0 {
		d.paintRows(dst, r)
	}
}

// section is a heading over its cards, or without one, title "", cards that
// belong together.
func section(title string, children ...ggui.Widget) ggui.Widget {
	if title == "" {
		return widget.Column(children...).Gap(sectionGap).Stretch()
	}
	return widget.Column(
		widget.Text(title).Size(14).Weight(ggui.WeightSemibold),
		widget.Column(children...).Gap(sectionGap).Stretch(),
	).Gap(sectionGap).Stretch()
}

// footnote is what there is to say of a whole card, under it.
func footnote(text string) ggui.Widget { return muted(widget.Text(text).Size(12.5)) }

// badge is a word about what it stands beside, in a line of its tone.
func badge(text string, tone color.Color) ggui.Widget {
	return widget.Box(widget.Text(text).Size(11).Color(tone).NoWrap()).Pad(1, 7).Radius(5).Border(1, tone)
}

// segmented draws g as one control: a groove, with the choice raised in it.
func segmented[T comparable](g *ui.ToggleGroupWidget[T]) ggui.Widget {
	return widget.Box(raisedOption(g.Size(ui.ButtonSmall).Variant(segment).Spacing(.5))).Pad(2).Fill(skin.SegmentTrack).Radius(8)
}

// raisedOption has the option chosen in group stand off the others: ggui
// fills it with the theme's Muted.
func raisedOption(group ggui.Widget) ggui.Widget {
	return ggui.WithEnv(func(env ggui.Env) ggui.Env {
		t := uitheme.From(env)
		t.Muted = skin.SegmentThumb.Resolve(env)
		return t.Apply(env)
	}, group)
}

// segment is an option of a segmented control, plain until it is chosen.
var segment = ui.NewVariant("segment", func(t *uitheme.Theme) ui.ButtonStyle {
	return ui.ButtonStyle{Hover: uitheme.Fade(t.Fg, .05), Label: t.Fg}
})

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
	listBesideMinWidth = 252
	listBesideMaxWidth = 340
	listBesideGap      = 24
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
	narrowH        float64
}

func (l *listBesideLayout) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w := c.MaxW
	l.wide = w >= settingsWide
	if !l.wide {
		l.narrowH = ggui.MeasureWidget(l.narrow, ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}, env).H
		return c.Constrain(ggui.Sz(w, l.narrowH))
	}
	l.listW = min(max(w*0.26, listBesideMinWidth), listBesideMaxWidth)
	l.detailW = max(w-l.listW-listBesideGap, 0)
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
	dst.Paint(l.detail, ggui.Rct(ggui.Pt(x+l.listW+listBesideGap, y), ggui.Sz(l.detailW, l.detailH)))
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

// listGroup names the items of a listBeside's list that follow it.
func listGroup(title string) ggui.Widget {
	return widget.Box(muted(widget.Text(title).Size(12)).NoWrap()).Pad(10, 10, 4, 10)
}

// entry is what an item of a list shows: its name and marks over what it is
// for, in two lines at most.
func entry(name ggui.Widget, marks []ggui.Widget, about func() string) ggui.Widget {
	return widget.Column(
		widget.Row(append([]ggui.Widget{widget.Shrinkable(name)}, marks...)...).Gap(6).Align(widget.AlignCenter),
		ggui.Reactive(func() ggui.Widget {
			text := about()
			if text == "" {
				return widget.EmptyBox()
			}
			return muted(widget.Text(text).Size(12)).MaxLines(2).Ellipsis()
		}),
	).Gap(2).Stretch()
}

// openingItem is an item of a list with no room beside it: content, which
// opens body under it.
func openingItem(content ggui.Widget, isOpen ggui.Readable[bool], toggle func(ggui.UI), name string, body func() ggui.Widget) ggui.Widget {
	return widget.Column(
		ui.ButtonWith(widget.Row(widget.Expanded(content), chevron(isOpen, 13, skin.ExtraMuted)).Gap(10).Align(widget.AlignCenter), toggle).
			Ghost().Pad(8, 10).Radius(7).Name(name),
		reveal(isOpen, func() ggui.Widget { return widget.Padding(body(), 6, 10, 14, 10) }),
	).Stretch()
}

// detail is what is chosen in a listBeside's list: its heading over its
// fields.
func detail(head, body ggui.Widget) ggui.Widget {
	return widget.Column(widget.Box(head).MinHeight(34), body).Gap(12).Stretch()
}

// fold is a row of a card that opens on more: its title over a summary of
// what is in it.
type fold struct {
	glyph   string // none stands before the title when empty
	title   string
	name    string // what it is called, the title when empty
	summary func() string
	open    ggui.Readable[bool]
	toggle  func(ggui.UI)
	body    func() ggui.Widget
}

func (f fold) view() ggui.Widget {
	var face []ggui.Widget
	inset := 0.0
	if f.glyph != "" {
		face = append(face, widget.Box(widget.Center(icon(f.glyph).Size(16).Color(skin.Muted))).Width(20))
		inset = 30 // in line with the title
	}
	face = append(face, widget.Expanded(widget.Column(
		widget.Row(widget.Text(f.title).Size(13.5).NoWrap(), chevron(f.open, 13, skin.ExtraMuted)).Gap(6).Align(widget.AlignCenter),
		ggui.Reactive(func() ggui.Widget { return muted(widget.Text(f.summary()).Size(12).NoWrap().Ellipsis()) }),
	).Gap(3).Stretch()))
	return ruled(
		surface.Widget(&settingsRow{title: f.title, child: ui.ButtonWith(widget.Row(face...).Gap(10).Align(widget.AlignCenter), f.toggle).
			Ghost().Start().Pad(10, 16).Radius(9).Name(cmp.Or(f.name, f.title))}),
		reveal(f.open, func() ggui.Widget {
			return surface.Widget(&settingsColumn{ruled: true, inset: inset, items: []ggui.Widget{f.body()}})
		}),
	)
}

// foldRow is a fold that open holds open.
func foldRow(open *ggui.StateValue[bool], title string, summary func() string, body func() ggui.Widget) ggui.Widget {
	return fold{title: title, summary: summary, open: open, toggle: func(turn ggui.UI) { turn.Update(open, func(on bool) bool { return !on }) }, body: body}.view()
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
		).Gap(8).Stretch()).Pad(8, 10)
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
