package gui

import (
	"fmt"
	"image/color"
	"math"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// An image attached to a draft opens to be drawn on and commented: the
// image viewer, with an annotator over its canvas. What is drawn stays
// apart from the image, with the whole history of it, until the message is
// sent; see marks.go.

// annotateTool is what the pointer does on the image.
type annotateTool uint8

const (
	toolComment annotateTool = iota // what an image opens with
	toolSelect
	toolPen
	toolHighlight
	toolArrow
	toolRect
	toolEllipse
	toolText
	toolErase
)

// annotateTools are the tools in the order of their buttons, each with the
// key that picks it.
var annotateTools = []struct {
	tool  annotateTool
	icon  string
	label string
	key   string
	kind  annotate.Kind // what it draws, if it does
}{
	{toolComment, "message-square", i18n.N("Comment"), "C", annotate.Comment},
	{toolSelect, "mouse-pointer-2", i18n.N("Select and move"), "V", 0},
	{toolPen, "pencil", i18n.N("Pen"), "P", annotate.Pen},
	{toolHighlight, "highlighter", i18n.N("Highlighter"), "H", annotate.Highlight},
	{toolArrow, "move-up-right", i18n.N("Arrow"), "A", annotate.Arrow},
	{toolRect, "square", i18n.N("Rectangle"), "R", annotate.Rect},
	{toolEllipse, "circle", i18n.N("Ellipse"), "O", annotate.Ellipse},
	{toolText, "type", i18n.N("Text"), "T", annotate.Text},
	{toolErase, "eraser", i18n.N("Eraser"), "E", 0},
}

func (t annotateTool) kind() annotate.Kind {
	for _, d := range annotateTools {
		if d.tool == t {
			return d.kind
		}
	}
	return annotate.Comment
}

// annotateInks are the colours to draw in: far apart, and seen on most
// screenshots.
var annotateInks = []struct {
	label string
	color color.NRGBA
}{
	{i18n.N("Red"), color.NRGBA{0xF1, 0x2E, 0x2F, 0xFF}},
	{i18n.N("Yellow"), color.NRGBA{0xFF, 0xC2, 0x2E, 0xFF}},
	{i18n.N("Green"), color.NRGBA{0x29, 0x9F, 0x51, 0xFF}},
	{i18n.N("Blue"), color.NRGBA{0x25, 0x63, 0xEB, 0xFF}},
	{i18n.N("Black"), color.NRGBA{0x18, 0x18, 0x1B, 0xFF}},
	{i18n.N("White"), color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}},
}

var annotateWeights = []struct {
	label  string
	weight annotate.Weight
	height float64
}{
	{i18n.N("Thin"), annotate.Thin, 2},
	{i18n.N("Medium"), annotate.Medium, 4},
	{i18n.N("Thick"), annotate.Thick, 8},
}

var (
	annotateUndo = []ggui.Chord{ggui.MustChord("cmd+z")}
	annotateRedo = []ggui.Chord{ggui.MustChord("cmd+shift+z"), ggui.MustChord("cmd+y")}
	annotateDrop = []ggui.Chord{ggui.MustChord("backspace"), ggui.MustChord("delete")}
	annotateKeys = func() map[annotateTool]ggui.Chord {
		keys := map[annotateTool]ggui.Chord{}
		for _, t := range annotateTools {
			keys[t.tool] = ggui.MustChord(strings.ToLower(t.key))
		}
		return keys
	}()
)

// annotator edits one marked image on the canvas it is shown on.
type annotator struct {
	m      *model
	canvas *imageCanvas
	image  *markedImage
	ready  bool // the image is read, and marks can go where they are put

	tool     *ggui.StateValue[annotateTool]
	ink      *ggui.StateValue[color.NRGBA]
	weight   *ggui.StateValue[annotate.Weight]
	selected *ggui.StateValue[int] // the ID of the item selected, 0 for none
	typing   *ggui.StateValue[*annotationText]

	drag  *annotateDrag
	space bool // held, to pan with any tool

	editor     ggui.Widget // the field of what is being typed
	editorSize ggui.Size
}

// annotationText is a comment or a text being typed, new or there already.
type annotationText struct {
	item  annotate.Item
	isNew bool
	text  *ggui.StateValue[string]
	focus ggui.FocusRef
	input *widget.TextInputWidget // the field's, once it shows
}

// annotateDrag is what a press on the image has done so far.
type annotateDrag struct {
	pan    bool
	erased map[int]bool // by the eraser, let go of as it lifts
	last   ggui.Point   // where the eraser was seen last, on screen

	// item is the one drawn, moved or reshaped, as it is now.
	item  annotate.Item
	isNew bool
	was   annotate.Item // before it was moved
	point int           // the point moved, or -1 for all of it
	from  ggui.Point    // where the press was, on the image
	moved bool          // further than a click does
}

func newAnnotator(m *model, canvas *imageCanvas, img *markedImage) *annotator {
	a := &annotator{
		m: m, canvas: canvas, image: img,
		tool:     ggui.State(toolComment),
		ink:      ggui.State(annotateInks[0].color),
		weight:   ggui.State(annotate.Medium),
		selected: ggui.State(0),
		typing:   ggui.State[*annotationText](nil),
	}
	a.editor = ggui.View(a.typing, a.typingField)
	return a
}

func (a *annotator) history() *annotate.History { return signal.Peek(a.image.history) }

func (a *annotator) commit(h *annotate.History) {
	signal.Set(a.image.history, h)
	if _, ok := h.Find(signal.Peek(a.selected)); !ok {
		signal.Set(a.selected, 0)
	}
	a.repaint()
}

func (a *annotator) repaint() { ggui.Invalidate(a.canvas.env) }

func (a *annotator) view() annotate.View { return a.canvas.view }

// settleText ends the typing of a text before the image is scaled: its
// field is as large as the text was when it opened. A comment's is not.
func (a *annotator) settleText() {
	if t := signal.Peek(a.typing); t != nil && t.item.Kind == annotate.Text {
		a.finishTyping(true)
	}
}

// Commands --------------------------------------------------------------------

// Each leaves the keys with the image, a click on its button having taken
// them: Space moves it, and does not press the button again.

func (a *annotator) undo()  { a.change((*annotate.History).Undo) }
func (a *annotator) redo()  { a.change((*annotate.History).Redo) }
func (a *annotator) clear() { a.change((*annotate.History).Clear) }

func (a *annotator) change(to func(*annotate.History) *annotate.History) {
	a.finishTyping(true)
	a.commit(to(a.history()))
	ggui.RequestFocus(a.canvas)
}

func (a *annotator) pick(t annotateTool) {
	a.finishTyping(true)
	signal.Set(a.tool, t)
	if t != toolSelect {
		signal.Set(a.selected, 0)
	}
	ggui.RequestFocus(a.canvas)
	a.repaint()
}

// restyle gives the item selected, unless it is a comment, what change sets.
func (a *annotator) restyle(change func(*annotate.Item)) {
	a.finishTyping(true)
	ggui.RequestFocus(a.canvas)
	it, ok := a.history().Find(signal.Peek(a.selected))
	if !ok || it.Kind == annotate.Comment {
		return
	}
	was := it
	if change(&it); it.Color != was.Color || it.Weight != was.Weight {
		a.commit(a.history().Replace(it))
	}
}

func (a *annotator) removeSelected() {
	if id := signal.Peek(a.selected); id != 0 {
		a.remove(id)
	}
}

func (a *annotator) remove(id int) {
	a.commit(a.history().Remove(func(it annotate.Item) bool { return it.ID == id }))
}

// Typing ----------------------------------------------------------------------

// typeIn opens a field for it's text on the image.
func (a *annotator) typeIn(it annotate.Item, isNew bool) {
	t := &annotationText{item: it, isNew: isNew, text: ggui.State(it.Text)}
	signal.Set(a.selected, it.ID)
	signal.Set(a.typing, t)
	t.focus.Focus()
	a.repaint()
}

// finishTyping closes the field, if one is open, and keeps what was typed
// or drops it. An item left with no text is one never made, or, for a text,
// one taken away; a comment's keeps what it said.
func (a *annotator) finishTyping(keep bool) {
	t := signal.Peek(a.typing)
	if t == nil {
		return
	}
	if t.input != nil {
		// A syllable still being composed is part of the text. The field
		// ends it as it loses the keyboard, which for a press elsewhere
		// is only after the press.
		t.input.HandleKey(ggui.KeyEvent{Kind: ggui.KeyBlur})
	}
	signal.Set(a.typing, nil)
	it := t.item
	it.Text = strings.TrimSpace(signal.Peek(t.text))
	h := a.history()
	switch {
	case !keep, it.Text == t.item.Text:
	case it.Text == "" && it.Kind == annotate.Text && !t.isNew:
		h = h.Remove(func(o annotate.Item) bool { return o.ID == it.ID })
	case it.Text == "":
	case t.isNew:
		h = h.Add(it)
	default:
		h = h.Replace(it)
	}
	a.commit(h)
	ggui.RequestFocus(a.canvas)
}

// commentWidth is how wide the box a comment is typed in is.
const commentWidth = 268

func (a *annotator) typingField(t *annotationText) ggui.Widget {
	if t == nil {
		return widget.EmptyBox()
	}
	onKey := func(ev ggui.KeyEvent) bool {
		switch {
		case ev.Key == ggui.KeyEscape && plainKey(ev):
			a.finishTyping(false)
			return true
		case (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter) && !ev.Mods.Shift:
			a.finishTyping(true)
			return true
		}
		return false
	}
	claim := func(ev ggui.KeyEvent) bool { return ev.Key == ggui.KeyEscape && plainKey(ev) }
	if t.item.Kind == annotate.Text {
		// Typed where it will be, as it will look.
		input := a.m.bindKeymapTextInput(widget.TextInput(t.text).Multiline().NoWrap().
			Style(annotate.TextStyle(t.item, a.view())).Name(T("Text on the image")), claim, onKey)
		t.input = input
		return t.focus.Attach(input)
	}
	field := a.m.bindKeymapTextField(ui.TextField(t.text).Lines(2).Placeholder(T("Comment on this spot")).Name(T("Comment")), claim, onKey)
	t.input = field.Input()
	remove := iconButton("trash-2", T("Delete comment"), func() {
		a.finishTyping(false)
		if !t.isNew {
			a.remove(t.item.ID)
		}
	})
	return widget.Box(widget.Column(
		widget.Box(t.focus.Attach(inlineField(field))).MaxHeight(composerMaxHeight),
		widget.Row(
			widget.Expanded(widget.Padding(a.placeText(t.item), 0, 0, 0, 6)),
			remove,
			ui.Button(T("Save"), func(ggui.UI) { a.finishTyping(true) }).Pad(5, 12).Radius(8),
		).Gap(4).Align(widget.AlignCenter),
	).Gap(4).Stretch()).Width(commentWidth).Fill(skin.Surface0).Border(1, skin.BorderAccent).Radius(12).Pad(8).
		Shadow(ggui.ShadowStyle{Offset: ggui.Pt(0, 8), Blur: 28, Color: color.NRGBA{A: 0x44}})
}

// placeText says where on the image a comment is.
func (a *annotator) placeText(it annotate.Item) ggui.Widget {
	return muted(widget.Text(placeOf(it, a.image.size)).Font(ggui.DefaultMonoFont()).Size(11).NoWrap().Ellipsis())
}

// Canvas ----------------------------------------------------------------------

func (a *annotator) layout(c ggui.Constraints, env ggui.Env) {
	a.editorSize = ggui.MeasureWidget(a.editor, c.Loosen(), env)
}

// items are those to show: as they are, with the one in hand as it is now.
func (a *annotator) items() []annotate.Item {
	items := a.history().Items()
	var now annotate.Item
	isNew := false
	if t := signal.Peek(a.typing); t != nil && t.isNew && t.item.Kind == annotate.Comment {
		now, isNew = t.item, true
	} else if d := a.drag; d != nil && len(d.item.Points) > 0 {
		now, isNew = d.item, d.isNew
	} else {
		return items
	}
	out := make([]annotate.Item, 0, len(items)+1)
	for _, it := range items {
		if it.ID == now.ID && !isNew {
			it = now
		}
		out = append(out, it)
	}
	if isNew {
		out = append(out, now)
	}
	return out
}

func (a *annotator) paint(dst, clip *ggui.Canvas, r ggui.Rect) {
	v := a.view()
	typing := signal.Peek(a.typing)
	hidden := 0
	if typing != nil && typing.item.Kind == annotate.Text {
		hidden = typing.item.ID
	}
	image := clip.Clip(ggui.Rct(v.Origin, ggui.Sz(v.Size.W*v.Scale, v.Size.H*v.Scale)))
	annotate.Paint(image, a.items(), v, hidden, func(it annotate.Item) bool { return a.drag != nil && a.drag.erased[it.ID] })
	if typing == nil {
		a.paintSelection(clip, v)
		a.shortcuts(dst)
		return
	}
	a.paintEditor(dst, r, typing, v)
}

func (a *annotator) paintSelection(dst *ggui.Canvas, v annotate.View) {
	id := signal.Peek(a.selected)
	if id == 0 {
		return
	}
	for _, it := range a.items() {
		if it.ID != id {
			continue
		}
		ring := ggui.ResolveColor(skin.DotDone, a.canvas.env)
		if it.Kind == annotate.Comment && !it.Region() {
			dst.StrokeCircle(v.To(it.Pin(v.Size)), annotate.PinRadius(v.Size)*v.Scale+5, 1.5, ring)
			return
		}
		b := it.Box(v.Size)
		at := v.To(b.Origin)
		dst.StrokeRoundRect(ggui.Rct(ggui.Pt(at.X-5, at.Y-5), ggui.Sz(b.Size.W*v.Scale+10, b.Size.H*v.Scale+10)), 3, 1.5, ring)
		if it.TwoPoint() {
			for _, p := range it.Points {
				dst.FillCircle(v.To(p), handleRadius, color.White)
				dst.StrokeCircle(v.To(p), handleRadius, 1.5, ring)
			}
		}
	}
}

// handleRadius is how large the dots that reshape an item are, and
// handleReach how near one a press takes it.
const (
	handleRadius = 5.5
	handleReach  = 12
)

func (a *annotator) shortcuts(dst *ggui.Canvas) {
	for tool, chord := range annotateKeys {
		dst.Shortcut(chord, func() { a.pick(tool) })
	}
	for _, c := range annotateUndo {
		dst.Shortcut(c, a.undo)
	}
	for _, c := range annotateRedo {
		dst.Shortcut(c, a.redo)
	}
	if signal.Peek(a.selected) != 0 {
		for _, c := range annotateDrop {
			dst.Shortcut(c, a.removeSelected)
		}
		dst.OnEscape(func() { signal.Set(a.selected, 0); a.repaint() })
	}
}

// inertGround takes the presses beside a field's controls, which would
// otherwise fall through to the image.
type inertGround struct{}

func (inertGround) HandlePointer(ev ggui.PointerEvent) bool { return ev.Kind != ggui.PointerScroll }

// paintEditor paints the field: a text's over the image where the text
// goes, a comment's beside its pin, on the side there is room.
func (a *annotator) paintEditor(dst *ggui.Canvas, r ggui.Rect, t *annotationText, v annotate.View) {
	size := a.editorSize
	if t.item.Kind == annotate.Text {
		at := v.To(t.item.Points[0])
		room := r.Origin.X + r.Size.W - at.X
		dst.Paint(a.editor, ggui.Rct(at, ggui.Sz(max(room, 40), size.H)))
		return
	}
	const gap = 8
	pin, reach := v.To(t.item.Pin(v.Size)), annotate.PinRadius(v.Size)*v.Scale+gap
	right := r.Origin.X + r.Size.W - gap - size.W
	bottom := r.Origin.Y + r.Size.H - gap - size.H
	x, y := pin.X+reach, pin.Y-20
	if x > right {
		x = pin.X - reach - size.W
	}
	if x < r.Origin.X+gap { // no room on either side: under it
		x, y = pin.X-size.W/2, max(pin.Y, v.To(t.item.Points[0]).Y)+reach
	}
	at := ggui.Pt(max(r.Origin.X+gap, min(right, x)), max(r.Origin.Y+gap, min(bottom, y)))
	box := ggui.Rct(at, size)
	dst.HitPointer(box, inertGround{})
	dst.Paint(a.editor, box)
}

func (a *annotator) cursor() ggui.CursorShape {
	if a.space {
		return ggui.CursorShapeMove
	}
	switch signal.Peek(a.tool) {
	case toolSelect:
		if _, ok := a.itemAt(a.canvas.last, nil); ok {
			return ggui.CursorShapeMove
		}
		return ggui.CursorShapeDefault
	case toolText:
		return ggui.CursorShapeText
	case toolComment:
		if _, ok := a.itemAt(a.canvas.last, isComment); ok {
			return ggui.CursorShapePointer
		}
	}
	return ggui.CursorShapeCrosshair
}

func isComment(it annotate.Item) bool { return it.Kind == annotate.Comment }
func isText(it annotate.Item) bool    { return it.Kind == annotate.Text }

// hitSlack is how far from a line, on screen, a press still takes it.
const hitSlack = 6

func (a *annotator) itemAt(pos ggui.Point, want func(annotate.Item) bool) (annotate.Item, bool) {
	v := a.view()
	if v.Scale <= 0 {
		return annotate.Item{}, false
	}
	return annotate.At(a.history().Items(), v.From(pos), v.Size, hitSlack/v.Scale, want)
}

// onImage is p moved onto the image, if it is off it.
func onImage(p ggui.Point, size ggui.Size) ggui.Point {
	return ggui.Pt(max(0, min(size.W, p.X)), max(0, min(size.H, p.Y)))
}

// pointer handles ev, or reports false for what moves the image instead:
// the viewer's own panning and zooming.
func (a *annotator) pointer(ev ggui.PointerEvent) bool {
	v := a.view()
	if v.Scale <= 0 || !a.ready {
		return false
	}
	switch ev.Kind {
	case ggui.PointerDown:
		a.press(ev, v)
		return a.drag == nil || !a.drag.pan
	case ggui.PointerDrag:
		if a.drag != nil && a.drag.pan {
			return false
		}
		a.dragTo(ev, v)
		return true
	case ggui.PointerUp:
		d := a.drag
		if d == nil || d.pan {
			a.drag = nil
			return false
		}
		a.dragTo(ev, v) // a quick drag is let go of further than it was seen
		a.release(d)
		return true
	case ggui.PointerCancel:
		d := a.drag
		a.drag = nil
		if d != nil {
			a.repaint()
		}
		return d != nil && !d.pan
	case ggui.PointerTap:
		if ev.Button == ggui.MouseButtonLeft && signal.Peek(a.tool) == toolSelect && a.doubleTap(ev.Pos) {
			if it, ok := a.itemAt(ev.Pos, func(it annotate.Item) bool { return isComment(it) || isText(it) }); ok {
				a.typeIn(it, false)
			}
		}
		return true
	}
	return false
}

// doubleTap reports whether a tap at pos is the second of two.
func (a *annotator) doubleTap(pos ggui.Point) bool {
	c, now := a.canvas, ggui.ClockTime()
	second := now.Sub(c.lastTapAt) <= doubleTap && math.Hypot(pos.X-c.lastTap.X, pos.Y-c.lastTap.Y) <= 8
	c.lastTap, c.lastTapAt = pos, now
	return second
}

func (a *annotator) press(ev ggui.PointerEvent, v annotate.View) {
	a.drag = nil
	if signal.Peek(a.typing) != nil {
		a.finishTyping(true) // a press away from the field only closes it
		return
	}
	if a.space || ev.Button == ggui.MouseButtonMiddle {
		a.drag = &annotateDrag{pan: true}
		return
	}
	if ev.Button != ggui.MouseButtonLeft {
		return
	}
	defer a.repaint()
	p := onImage(v.From(ev.Pos), v.Size)
	// A press beside the image makes nothing, but for one so near its edge
	// that the edge is meant.
	edge := v.To(p)
	offImage := math.Hypot(edge.X-ev.Pos.X, edge.Y-ev.Pos.Y) > hitSlack
	tool := signal.Peek(a.tool)
	switch tool {
	case toolSelect:
		if it, ok := a.history().Find(signal.Peek(a.selected)); ok && it.TwoPoint() {
			for i, q := range it.Points {
				if at := v.To(q); math.Hypot(at.X-ev.Pos.X, at.Y-ev.Pos.Y) <= handleReach {
					a.drag = &annotateDrag{item: it, was: it, point: i, from: p}
					return
				}
			}
		}
		it, ok := a.itemAt(ev.Pos, nil)
		signal.Set(a.selected, it.ID)
		if ok {
			a.drag = &annotateDrag{item: it, was: it, point: -1, from: p}
		} else {
			a.drag = &annotateDrag{pan: true}
		}
		return
	case toolErase:
		a.drag = &annotateDrag{erased: map[int]bool{}, last: ev.Pos}
		a.erase(ev.Pos)
		return
	case toolText:
		if it, ok := a.itemAt(ev.Pos, isText); ok {
			a.typeIn(it, false)
			return
		}
		if offImage {
			a.drag = &annotateDrag{pan: true}
			return
		}
		weight := signal.Peek(a.weight)
		p.Y -= annotate.TextSize(weight, v.Size) * .65 // its line centred on the press
		it := annotate.Item{Kind: annotate.Text, Color: signal.Peek(a.ink), Weight: weight, Points: []ggui.Point{p}}
		a.typeIn(it.Within(v.Size), true)
		return
	case toolComment:
		if it, ok := a.itemAt(ev.Pos, isComment); ok {
			a.typeIn(it, false)
			return
		}
	}
	if offImage {
		a.drag = &annotateDrag{pan: true}
		return
	}
	it := annotate.Item{Kind: tool.kind(), Color: signal.Peek(a.ink), Weight: signal.Peek(a.weight), Points: []ggui.Point{p}}
	a.drag = &annotateDrag{item: it, isNew: true, from: p}
}

// erase takes what is on the way to pos from where the eraser was: a quick
// swipe is seen only here and there.
func (a *annotator) erase(pos ggui.Point) {
	d := a.drag
	way := pos.Sub(d.last)
	steps := max(1, int(math.Ceil(math.Hypot(way.X, way.Y)/hitSlack)))
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		p := d.last.Add(ggui.Pt(way.X*t, way.Y*t))
		if it, ok := a.itemAt(p, func(it annotate.Item) bool { return !d.erased[it.ID] }); ok {
			d.erased[it.ID] = true
		}
	}
	d.last = pos
}

// clickSlop is how far, on screen, a press may move and still be a click.
const clickSlop = 5

func (a *annotator) dragTo(ev ggui.PointerEvent, v annotate.View) {
	d := a.drag
	if d == nil {
		return
	}
	defer a.repaint()
	if d.erased != nil {
		a.erase(ev.Pos)
		return
	}
	p := onImage(v.From(ev.Pos), v.Size)
	if !d.moved {
		from, freehand := v.To(d.from), d.isNew && (d.item.Kind == annotate.Pen || d.item.Kind == annotate.Highlight)
		if d.moved = freehand || math.Hypot(ev.Pos.X-from.X, ev.Pos.Y-from.Y) > clickSlop; !d.moved {
			return
		}
	}
	switch {
	case !d.isNew && d.point >= 0:
		d.item = d.was.WithPoint(d.point, p)
	case !d.isNew:
		d.item = d.was.Moved(p.Sub(d.from)).Within(v.Size)
	case d.item.Kind == annotate.Pen || d.item.Kind == annotate.Highlight:
		if last := d.item.Points[len(d.item.Points)-1]; last != p {
			d.item.Points = append(d.item.Points, p)
		}
	default:
		if ev.Mods.Shift && (d.item.Kind == annotate.Rect || d.item.Kind == annotate.Ellipse) {
			side := max(math.Abs(p.X-d.from.X), math.Abs(p.Y-d.from.Y))
			p = ggui.Pt(d.from.X+math.Copysign(side, p.X-d.from.X), d.from.Y+math.Copysign(side, p.Y-d.from.Y))
		}
		d.item.Points = []ggui.Point{d.from, p}
	}
}

func (a *annotator) release(d *annotateDrag) {
	a.drag = nil
	h := a.history()
	switch {
	case d.erased != nil:
		h = h.Remove(func(it annotate.Item) bool { return d.erased[it.ID] })
	case !d.isNew:
		if d.moved {
			h = h.Replace(d.item)
		}
	case d.item.Kind == annotate.Comment:
		a.typeIn(d.item, true)
		return
	case d.item.TwoPoint() && len(d.item.Points) < 2: // a click draws no shape
	default:
		h = h.Add(d.item)
	}
	a.commit(h)
}

// key takes Space, held to pan, until it is let go of or the keys go
// elsewhere.
func (a *annotator) key(ev ggui.KeyEvent) {
	space := a.space
	switch {
	case ev.Kind == ggui.KeyBlur, ev.Kind == ggui.KeyRelease && ev.Key == ggui.KeySpace:
		space = false
	case ev.Kind == ggui.KeyPress && ev.Key == ggui.KeySpace:
		space = true
	}
	if space != a.space {
		a.space = space
		a.repaint()
	}
}

// Chrome ----------------------------------------------------------------------

// annotateBar is the row of tools over the image.
func annotateBar(a *annotator) ggui.Widget {
	var tools, inks, weights []ggui.Widget
	for _, t := range annotateTools {
		tools = append(tools, ggui.ViewOf(a.tool, func(now annotateTool) bool { return now == t.tool }, func(on bool) ggui.Widget {
			glyph, ground := icon(t.icon), color.Color(color.Transparent)
			if on {
				glyph, ground = glyph.Color(uitheme.PrimaryFg), uitheme.Primary
			}
			button := ui.ButtonWith(glyph, func(ggui.UI) { a.pick(t.tool) }).Ghost().Selected(on).Pad(7).Radius(8).Name(T(t.label))
			return ui.Tooltip(widget.Box(button).Fill(ground).Radius(8), T(t.label)).Shortcut(t.key)
		}))
	}
	for _, k := range annotateInks {
		inks = append(inks, ggui.ViewOf(a.ink, func(now color.NRGBA) bool { return now == k.color }, func(on bool) ggui.Widget {
			dot := widget.Box(widget.EmptyBox().Size(16, 16)).Fill(k.color).Radius(8).Border(1, skin.BorderAccent)
			return a.option(dot, on, T(k.label), func() {
				signal.Set(a.ink, k.color)
				a.restyle(func(it *annotate.Item) { it.Color = k.color })
			})
		}))
	}
	for _, w := range annotateWeights {
		weights = append(weights, ggui.ViewOf(a.weight, func(now annotate.Weight) bool { return now == w.weight }, func(on bool) ggui.Widget {
			line := widget.Box(widget.Center(widget.Box(widget.EmptyBox().Size(14, w.height)).Fill(skin.Fg).Radius(4))).Size(16, 16)
			return a.option(line, on, T(w.label), func() {
				signal.Set(a.weight, w.weight)
				a.restyle(func(it *annotate.Item) { it.Weight = w.weight })
			})
		}))
	}
	rule := func() ggui.Widget { return widget.Box(vline()).Height(20).Pad(0, 6) }
	pick := widget.Row(append(append(append(append(tools, rule()), inks...), rule()), weights...)...).Gap(2).Align(widget.AlignCenter)
	can := func(what func(*annotate.History) bool) ggui.Readable[bool] {
		return ggui.Map(a.image.history, func(h *annotate.History) bool { return !what(h) })
	}
	act := func(glyph, label, key string, off ggui.Readable[bool], fn func()) ggui.Widget {
		tip := ui.Tooltip(ui.ButtonWith(icon(glyph), signal.Action(fn)).Ghost().Pad(7).Radius(8).Name(label).BindDisabled(off), label)
		if key != "" {
			tip = tip.Shortcut(key)
		}
		return tip
	}
	return widget.Row(
		widget.Expanded(widget.Scroll(pick).Horizontal().Bar(nil).FadeEdges(12)),
		act("undo-2", T("Undo"), "⌘Z", can((*annotate.History).CanUndo), a.undo),
		act("redo-2", T("Redo"), "⇧⌘Z", can((*annotate.History).CanRedo), a.redo),
		act("trash-2", T("Clear all marks"), "", can(func(h *annotate.History) bool { return len(h.Items()) > 0 }), a.clear),
	).Gap(2).Align(widget.AlignCenter)
}

// option is one colour or weight to pick, ringed while it is picked.
func (a *annotator) option(w ggui.Widget, on bool, label string, fn func()) ggui.Widget {
	ring := pick[color.Color](on, skin.Fg, color.Transparent)
	return ui.Tooltip(ui.ButtonWith(widget.Box(w).Border(2, ring).Radius(12).Pad(2), signal.Action(fn)).
		Ghost().Pad(2).Radius(12).Selected(on).Name(label), label)
}

// commentsWidth is how wide the list of comments beside the image is.
const commentsWidth = 264

// annotateComments lists the comments beside the image, and takes no room
// while there are none.
func annotateComments(a *annotator) ggui.Widget {
	return ggui.View(a.image.history, func(h *annotate.History) ggui.Widget {
		comments := annotate.Comments(h.Items())
		if len(comments) == 0 {
			return widget.EmptyBox()
		}
		rows := []ggui.Widget{widget.Padding(widget.Text(T("Comments")).Size(12).Weight(ggui.WeightMedium), 6, 8)}
		for i, it := range comments {
			number := widget.Box(widget.Center(widget.Text(fmt.Sprint(i+1)).Size(11).Weight(ggui.WeightSemibold).Color(color.White))).
				Size(20, 20).Fill(annotate.PinColor).Radius(10)
			row := widget.Row(number, widget.Expanded(widget.Column(
				widget.Text(it.Text).Size(13), a.placeText(it),
			).Gap(2).Stretch())).Gap(8)
			rows = append(rows, ggui.ViewOf(a.selected, func(id int) bool { return id == it.ID }, func(on bool) ggui.Widget {
				open := func(ggui.UI) {
					a.finishTyping(true)
					if now, ok := a.history().Find(it.ID); ok {
						a.typeIn(now, false)
					}
				}
				return widget.Box(ui.ButtonWith(row, open).Ghost().Start().Selected(on).Pad(8).Radius(8).
					Name(Tf("Comment %d: %s", i+1, it.Text))).Fill(pick[color.Color](on, skin.Surface2, color.Transparent)).Radius(8)
			}))
		}
		return widget.Box(skin.Scroll(widget.Column(rows...).Gap(2).Stretch())).Width(commentsWidth).Pad(0, 0, 0, 6)
	})
}

// markedThumb paints an image's marks over its thumbnail.
type markedThumb struct {
	child ggui.Widget
	image *markedImage
}

func (t *markedThumb) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(t.child, c, env)
}

func (t *markedThumb) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(t.child, r)
	if items := signal.Get(t.image.history).Items(); len(items) > 0 && t.image.size.W > 0 {
		annotate.Paint(dst.Clip(r), items, annotate.View{Size: t.image.size, Origin: r.Origin, Scale: r.Size.W / t.image.size.W}, 0, nil)
	}
}

// taggedCell places tag in the bottom-left corner of child when it fits.
type taggedCell struct {
	child, tag ggui.Widget
	tagSize    ggui.Size
}

func (t *taggedCell) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	t.tagSize = ggui.MeasureWidget(t.tag, c.Loosen(), env)
	return ggui.MeasureWidget(t.child, c, env)
}

func (t *taggedCell) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(t.child, r)
	if t.tagSize.W+8 <= r.Size.W && t.tagSize.H+8 <= r.Size.H {
		dst.Paint(t.tag, ggui.Rct(ggui.Pt(r.Origin.X+4, r.Origin.Y+r.Size.H-t.tagSize.H-4), t.tagSize))
	}
}
