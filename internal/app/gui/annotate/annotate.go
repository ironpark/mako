// Package annotate is what is drawn on an image before it is sent: strokes,
// shapes, text and comments pinned to its pixels, the history of making
// them, and how they are painted.
//
// Every position is in the image's own pixels, from its top left, whatever
// size it shows at: the same items are painted on the editor's canvas, on
// a thumbnail and into the file sent, and their positions are what an agent
// is told.
package annotate

import (
	"image/color"
	"math"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
)

// Kind says what an Item is, and so what its Points mean. Files keep it by
// its number, so a new one goes last.
type Kind uint8

const (
	Comment   Kind = iota // one point, or two opposite corners of a region
	Pen                   // the points the line goes through
	Highlight             // as Pen
	Arrow                 // from the first point to the second
	Rect                  // two opposite corners
	Ellipse               // two opposite corners of its box
	Text                  // the top left of its first line
)

// Item is one thing drawn. An Item is a value: one that is part of a
// History is never changed, only replaced.
type Item struct {
	ID     int // unique in its History, given by Add
	Kind   Kind
	Color  color.NRGBA // unused by a Comment
	Weight Weight      // unused by a Comment
	Points []ggui.Point
	Text   string // of a Text or a Comment
}

// Weight is how heavy a line, or how large a text, is. Files keep it as they
// do a Kind.
type Weight uint8

const (
	Thin Weight = iota
	Medium
	Thick
)

// Sizes are in units of a thousandth of the image's long side, so that what
// is drawn looks the same on a small image and on a large one.
var (
	lineWidths = [...]float64{2.5, 4.5, 9}
	textSizes  = [...]float64{19, 27, 42}
)

const (
	highlightWidth = 5  // times the line's width
	pinRadius      = 15 // of a comment's pin
	pinHeight      = 25 // from its centre to the point it marks
	lineHeight     = 1.3
)

// Unit is the length, in an image's pixels, sizes are multiples of.
func Unit(size ggui.Size) float64 { return max(size.W, size.H, 1) / 1000 }

// LineWidth is how wide the item's line is on an image of size.
func (it Item) LineWidth(size ggui.Size) float64 {
	w := lineWidths[min(int(it.Weight), len(lineWidths)-1)] * Unit(size)
	if it.Kind == Highlight {
		w *= highlightWidth
	}
	return w
}

// TextSize is how large text of weight w is on an image of size.
func TextSize(w Weight, size ggui.Size) float64 {
	return textSizes[min(int(w), len(textSizes)-1)] * Unit(size)
}

// Region reports whether the item is a comment on an area, not a point.
func (it Item) Region() bool { return it.Kind == Comment && len(it.Points) > 1 }

// TwoPoint reports whether the item is set by two points, which can each be
// moved on their own.
func (it Item) TwoPoint() bool {
	switch it.Kind {
	case Arrow, Rect, Ellipse:
		return true
	}
	return it.Region()
}

// Box is the smallest rectangle holding the item's points; a Text's is the
// one its lines take.
func (it Item) Box(size ggui.Size) ggui.Rect {
	if len(it.Points) == 0 {
		return ggui.Rect{}
	}
	if it.Kind == Text {
		style := textStyle(it, size)
		var w float64
		lines := strings.Split(it.Text, "\n")
		for _, l := range lines {
			w = max(w, measure(l, style))
		}
		return ggui.Rct(it.Points[0], ggui.Sz(w, float64(len(lines))*style.Size*lineHeight))
	}
	lo, hi := it.Points[0], it.Points[0]
	for _, p := range it.Points[1:] {
		lo = ggui.Pt(min(lo.X, p.X), min(lo.Y, p.Y))
		hi = ggui.Pt(max(hi.X, p.X), max(hi.Y, p.Y))
	}
	return ggui.Rct(lo, ggui.Sz(hi.X-lo.X, hi.Y-lo.Y))
}

// Pin is the centre of a comment's numbered pin: over the point it marks,
// or under one too near the top, or at a region's corner.
func (it Item) Pin(size ggui.Size) ggui.Point {
	if it.Region() {
		return it.Box(size).Origin
	}
	p, u := it.Points[0], Unit(size)
	if p.Y < (pinHeight+pinRadius)*u {
		return ggui.Pt(p.X, p.Y+pinHeight*u)
	}
	return ggui.Pt(p.X, p.Y-pinHeight*u)
}

// PinRadius is how large a comment's pin is on an image of size.
func PinRadius(size ggui.Size) float64 { return pinRadius * Unit(size) }

// extent is all the item paints.
func (it Item) extent(size ggui.Size) ggui.Rect {
	u := Unit(size)
	b := it.Box(size)
	grow := it.LineWidth(size)
	switch it.Kind {
	case Arrow:
		grow += arrowHead(it.LineWidth(size), u)
	case Text:
		grow = 2 * haloWidth * u
	case Comment:
		grow = 3 * u
		pin, r := it.Pin(size), (pinRadius+pinBorder)*u
		b = union(b, ggui.Rct(ggui.Pt(pin.X-r, pin.Y-r), ggui.Sz(2*r, 2*r)))
	}
	return ggui.Rct(ggui.Pt(b.Origin.X-grow, b.Origin.Y-grow), ggui.Sz(b.Size.W+2*grow, b.Size.H+2*grow))
}

func union(a, b ggui.Rect) ggui.Rect {
	x, y := min(a.Origin.X, b.Origin.X), min(a.Origin.Y, b.Origin.Y)
	return ggui.Rct(ggui.Pt(x, y), ggui.Sz(
		max(a.Origin.X+a.Size.W, b.Origin.X+b.Size.W)-x,
		max(a.Origin.Y+a.Size.H, b.Origin.Y+b.Size.H)-y))
}

// Moved is the item moved by d.
func (it Item) Moved(d ggui.Point) Item {
	it.Points = slices.Clone(it.Points)
	for i, p := range it.Points {
		it.Points[i] = p.Add(d)
	}
	return it
}

// Within is the item moved no further than it takes to have its box on an
// image of size, or the box's top left when it is larger than the image.
func (it Item) Within(size ggui.Size) Item {
	b := it.Box(size)
	d := ggui.Pt(
		max(0, min(b.Origin.X, size.W-b.Size.W))-b.Origin.X,
		max(0, min(b.Origin.Y, size.H-b.Size.H))-b.Origin.Y)
	if d == (ggui.Point{}) {
		return it
	}
	return it.Moved(d)
}

// WithPoint is the item with its point i at p.
func (it Item) WithPoint(i int, p ggui.Point) Item {
	it.Points = slices.Clone(it.Points)
	it.Points[i] = p
	return it
}

// Hit reports whether p, give or take slack, is on what the item draws: on
// the line of a shape rather than in it, so what is inside can be reached.
func (it Item) Hit(p ggui.Point, size ggui.Size, slack float64) bool {
	if len(it.Points) == 0 {
		return false
	}
	tol := slack + it.LineWidth(size)/2
	switch it.Kind {
	case Pen, Highlight:
		prev := it.Points[0]
		for _, q := range it.Points {
			if distance(p, prev, q) <= tol {
				return true
			}
			prev = q
		}
		return false
	case Arrow:
		return distance(p, it.Points[0], it.Points[1]) <= tol
	case Text:
		b := it.Box(size)
		return p.X >= b.Origin.X-slack && p.X <= b.Origin.X+b.Size.W+slack &&
			p.Y >= b.Origin.Y-slack && p.Y <= b.Origin.Y+b.Size.H+slack
	case Ellipse:
		b := it.Box(size)
		rx, ry := max(b.Size.W/2, 1), max(b.Size.H/2, 1)
		c := b.Center()
		return math.Abs(math.Hypot((p.X-c.X)/rx, (p.Y-c.Y)/ry)-1)*min(rx, ry) <= tol
	case Comment:
		pin := it.Pin(size)
		if math.Hypot(p.X-pin.X, p.Y-pin.Y) <= PinRadius(size)+slack {
			return true
		}
		if !it.Region() {
			return false
		}
	}
	b := it.Box(size)
	x0, y0, x1, y1 := b.Origin.X, b.Origin.Y, b.Origin.X+b.Size.W, b.Origin.Y+b.Size.H
	corners := [...]ggui.Point{ggui.Pt(x0, y0), ggui.Pt(x1, y0), ggui.Pt(x1, y1), ggui.Pt(x0, y1)}
	for i, q := range corners {
		if distance(p, q, corners[(i+1)%4]) <= tol {
			return true
		}
	}
	return false
}

// distance is how far p is from the segment ab.
func distance(p, a, b ggui.Point) float64 {
	dx, dy := b.X-a.X, b.Y-a.Y
	var t float64
	if l := dx*dx + dy*dy; l > 0 {
		t = max(0, min(1, ((p.X-a.X)*dx+(p.Y-a.Y)*dy)/l))
	}
	return math.Hypot(p.X-a.X-t*dx, p.Y-a.Y-t*dy)
}

// ordered is items as they are painted: comments over everything else.
func ordered(items []Item) []Item {
	out := make([]Item, 0, len(items))
	for _, it := range items {
		if it.Kind != Comment {
			out = append(out, it)
		}
	}
	return append(out, Comments(items)...)
}

// Comments are the comments among items, in the order of their numbers,
// which start at 1.
func Comments(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == Comment {
			out = append(out, it)
		}
	}
	return out
}

// At is the topmost of items at p that want takes, any for a nil want.
func At(items []Item, p ggui.Point, size ggui.Size, slack float64, want func(Item) bool) (Item, bool) {
	for _, it := range slices.Backward(ordered(items)) {
		if (want == nil || want(it)) && it.Hit(p, size, slack) {
			return it, true
		}
	}
	return Item{}, false
}

// History is every state an image's items went through, and the one they
// are in. A History is never changed: each edit makes a new one, and a nil
// one has nothing drawn and nothing to undo.
type History struct {
	steps []state
	at    int
	last  int // the ID given last
}

// state is the items of one step. Those that only add to the ones before
// share an array with them, so a long drawing takes room for each stroke
// once and not again for every later step: used is how much of the array is
// taken, by whichever state holds the most of it.
type state struct {
	items []Item
	used  *int
}

func (s state) with(it Item) state {
	n := len(s.items)
	if s.used == nil || *s.used != n || cap(s.items) == n {
		grown := make([]Item, n, 2*n+8)
		copy(grown, s.items)
		s = state{items: grown, used: new(int)}
	}
	*s.used = n + 1
	s.items = append(s.items, it)
	return s
}

// HistoryOf is the history of items drawn before, as a file kept them, with
// nothing to undo. Those without the points their kind needs are left out.
func HistoryOf(items []Item) *History {
	h := &History{}
	var kept []Item
	for _, it := range items {
		need := 1
		if it.Kind == Arrow || it.Kind == Rect || it.Kind == Ellipse {
			need = 2
		}
		if it.Kind > Text || len(it.Points) < need {
			continue
		}
		h.last++
		it.ID = h.last
		kept = append(kept, it)
	}
	h.steps = []state{{items: kept}}
	return h
}

func (h *History) now() History {
	if h == nil {
		return History{steps: []state{{}}}
	}
	return *h
}

// Items are the items as they are now; the caller does not change them.
func (h *History) Items() []Item { s := h.now(); return slices.Clip(s.steps[s.at].items) }

func (h *History) CanUndo() bool { return h.now().at > 0 }
func (h *History) CanRedo() bool { s := h.now(); return s.at < len(s.steps)-1 }

func (h *History) Undo() *History { return h.step(-1) }
func (h *History) Redo() *History { return h.step(1) }

func (h *History) step(by int) *History {
	s := h.now()
	if to := s.at + by; to < 0 || to >= len(s.steps) {
		return h
	}
	s.at += by
	return &s
}

// commit makes to the latest state, dropping those undone.
func (h *History) commit(to state) *History {
	s := h.now()
	s.steps = append(slices.Clip(s.steps[:s.at+1]), to)
	s.at++
	return &s
}

// Add draws it, giving it an ID.
func (h *History) Add(it Item) *History {
	s := h.now()
	it.ID = s.last + 1
	next := h.commit(s.steps[s.at].with(it))
	next.last = it.ID
	return next
}

// Replace puts it in the place of the item with its ID.
func (h *History) Replace(it Item) *History {
	i := slices.IndexFunc(h.Items(), func(o Item) bool { return o.ID == it.ID })
	if i < 0 {
		return h
	}
	items := slices.Clone(h.Items())
	items[i] = it
	return h.commit(state{items: items})
}

// Remove takes away the items gone takes, in one step.
func (h *History) Remove(gone func(Item) bool) *History {
	items := slices.DeleteFunc(slices.Clone(h.Items()), gone)
	if len(items) == len(h.Items()) {
		return h
	}
	return h.commit(state{items: items})
}

// Clear takes everything away, in one step.
func (h *History) Clear() *History { return h.Remove(func(Item) bool { return true }) }

// Stretched is the history of the same marks on the image at another size:
// each step's, moved as far across it and down it as they were.
func (h *History) Stretched(from, to ggui.Size) *History {
	if h == nil || from == to || from.W <= 0 || from.H <= 0 {
		return h
	}
	s := *h
	s.steps = make([]state, len(h.steps))
	for i, step := range h.steps {
		items := slices.Clone(step.items)
		for j := range items {
			points := slices.Clone(items[j].Points)
			for k, p := range points {
				points[k] = ggui.Pt(p.X*to.W/from.W, p.Y*to.H/from.H)
			}
			items[j].Points = points
		}
		s.steps[i] = state{items: items}
	}
	return &s
}

// Find is the item with id.
func (h *History) Find(id int) (Item, bool) {
	i := slices.IndexFunc(h.Items(), func(o Item) bool { return o.ID == id })
	if i < 0 {
		return Item{}, false
	}
	return h.Items()[i], true
}
