package gui

import (
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

// lookUpField is an editor whose words can be looked up, as a lookUpArea's
// can. The press stays the editor's, which has the focus and the input
// method, so a word looked up is kept selected while the press is held.
type lookUpField struct {
	m       *model
	window  *ggui.Window // nil under a Probe
	input   *widget.TextInputWidget
	child   ggui.Widget // what shows input
	painted bool
	looked  lookedUpWord
}

// lookedUpWord is a word looked up in an editor, and the press that did.
type lookedUpWord struct {
	down uint64
	text string // all the editor held
	at   textWord
}

func newLookUpField(m *model, input *widget.TextInputWidget, child ggui.Widget) *lookUpField {
	return &lookUpField{m: m, window: ggui.CurrentWindow(), input: input, child: child}
}

func (f *lookUpField) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(f.child, c, env)
}

func (f *lookUpField) Baseline() (float64, bool) { return ggui.BaselineOf(f.child) }

func (f *lookUpField) Paint(dst *ggui.Canvas, r ggui.Rect) {
	f.keepSelected()
	if dst.TakesInput() {
		dst.HitWithin(r, f)
		f.lookUp(dst, r)
		f.painted = true
	}
	dst.Paint(f.child, r)
}

func (f *lookUpField) repaint() {
	if f.window != nil {
		f.window.Repaint()
	}
}

// HandlePointerWithin notes each press headed for the editor.
func (f *lookUpField) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind == ggui.PointerDown && f.m.lookUps.note(ev, f.window, f.input.HitID()) {
		f.repaint()
	}
	return false
}

// keepSelected selects the word looked up again if the press that did has
// since dragged the selection, up to the frame it is let go in.
func (f *lookUpField) keepSelected() {
	if f.looked.down == 0 {
		return
	}
	now := f.input.EditingState()
	if f.m.lookUps.press.down != f.looked.down || now.Text != f.looked.text {
		f.looked = lookedUpWord{}
		return
	}
	if w := f.looked.at; now.Anchor != w.lo || now.Caret != w.hi {
		f.input.Select(w.lo, w.hi)
	}
}

// lookUp looks up the word under a force click still held in the editor.
func (f *lookUpField) lookUp(dst *ggui.Canvas, r ggui.Rect) {
	l := &f.m.lookUps
	if !l.holds(dst, r, f.window, f.input.HitID()) || l.forced.down != l.press.down || f.input.IsDisabled() {
		return
	}
	if !f.painted {
		f.repaint() // rebuilt under the press, and yet to be painted
		return
	}
	size := dst.Size()
	force, ok := l.claim(size)
	if !ok {
		return
	}
	text, w, box, ok := wordPainted(f.input, l.press.pos)
	if !ok {
		return
	}
	l.taken = l.press.down
	f.looked = lookedUpWord{down: l.press.down, text: text, at: w}
	f.input.Select(w.lo, w.hi)
	f.m.post(func() { force.show(text[w.lo:w.hi], box, size) })
}

// wordPainted is the word of input painted at pos, in the text it is of,
// and where it is painted. A word broken over two lines is none: there is
// no one place to show it.
func wordPainted(input *widget.TextInputWidget, pos ggui.Point) (text string, w textWord, box ggui.Rect, ok bool) {
	// An editor says where its characters are only while something reads the
	// screen. This is that, for one description; what a screen reader asks
	// for is counted apart, and stays.
	if !ggui.AccessibilityDetail() {
		ggui.SetAccessibilityDetail(true)
		defer ggui.SetAccessibilityDetail(false)
	}
	said := input.Describe()
	for _, line := range said.Runs {
		if len(line.Stops) == 0 || !line.Rect.Contains(pos) {
			continue
		}
		x := pos.X - line.Rect.Origin.X
		near := line.Stops[0]
		for _, s := range line.Stops[1:] {
			if math.Abs(s.X-x) < math.Abs(near.X-x) {
				near = s
			}
		}
		for _, w := range wordsBeside(said.Value, near.Byte) {
			if w.lo < line.Start || w.hi > line.End {
				continue
			}
			// Right-to-left text has the word's first offset at its right.
			from, to := math.Inf(1), math.Inf(-1)
			for _, s := range line.Stops {
				if s.Byte >= w.lo && s.Byte <= w.hi {
					from, to = min(from, s.X), max(to, s.X)
				}
			}
			box := ggui.Rct(line.Rect.Origin.Add(ggui.Pt(from, 0)), ggui.Sz(to-from, line.Rect.Size.H))
			if box.Contains(pos) {
				return said.Value, w, box, true
			}
		}
	}
	return "", textWord{}, ggui.Rect{}, false
}
