package annotate

import (
	"image"
	"image/color"
	"math"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
)

// FuzzHistory edits a history as data says, and holds it to a plain list of
// the states it went through: what it shows, what can be undone and redone,
// and that no state seen earlier is changed by a later edit.
func FuzzHistory(f *testing.F) {
	f.Add([]byte{0, 0, 4, 0, 5, 1, 4, 4, 3, 2})
	f.Add([]byte{0, 1, 0, 0, 0, 2, 1, 4, 4, 0, 5})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 200 {
			data = data[:200]
		}
		var h *History
		states, at := [][]Item{nil}, 0
		var seen []*History
		var were [][]Item
		used := map[int]bool{}
		for i, b := range data {
			now := states[at]
			pick := -1
			if len(now) > 0 {
				pick = now[int(b>>3)%len(now)].ID
			}
			var next []Item
			edited := false
			switch b % 6 {
			case 0:
				it := Item{Kind: Kind(b>>3) % (Text + 1), Points: []ggui.Point{ggui.Pt(float64(i), 0), ggui.Pt(0, 1)}}
				h = h.Add(it)
				it.ID = h.Items()[len(h.Items())-1].ID
				if used[it.ID] || it.ID == 0 {
					t.Fatalf("step %d gave ID %d again", i, it.ID)
				}
				used[it.ID] = true
				next, edited = append(slices.Clone(now), it), true
			case 1:
				h = h.Remove(func(it Item) bool { return it.ID == pick })
				next, edited = slices.DeleteFunc(slices.Clone(now), func(it Item) bool { return it.ID == pick }), pick >= 0
			case 2:
				h = h.Clear()
				edited = len(now) > 0
			case 3:
				it, ok := h.Find(pick)
				if ok != (pick >= 0) {
					t.Fatalf("step %d found item %d: %v", i, pick, ok)
				}
				if ok {
					it = it.Moved(ggui.Pt(1, 2))
					next, edited = slices.Clone(now), true
					next[slices.IndexFunc(next, func(o Item) bool { return o.ID == pick })] = it
				}
				h = h.Replace(it)
			case 4:
				h, at = h.Undo(), max(at-1, 0)
			case 5:
				h, at = h.Redo(), min(at+1, len(states)-1)
			}
			if edited {
				states = append(states[:at+1:at+1], next)
				at++
			}
			if got := h.Items(); len(got) != len(states[at]) || len(got) > 0 && !reflect.DeepEqual(got, states[at]) {
				t.Fatalf("step %d (%d) shows %v, want %v", i, b%6, got, states[at])
			}
			if h.CanUndo() != (at > 0) || h.CanRedo() != (at < len(states)-1) {
				t.Fatalf("step %d: undo %v redo %v at %d of %d", i, h.CanUndo(), h.CanRedo(), at, len(states))
			}
			seen, were = append(seen, h), append(were, slices.Clone(h.Items()))
		}
		for i, h := range seen {
			if len(were[i]) > 0 && !reflect.DeepEqual(h.Items(), were[i]) {
				t.Fatalf("the state after step %d was changed by a later edit", i)
			}
		}
	})
}

// FuzzItem holds what is drawn to where it is taken: an item is hit at every
// point it goes through, moves with its marks, and paints no further than
// extent says, which is all Render reads back; and a point on screen is the
// same point of the image there and back.
func FuzzItem(f *testing.F) {
	f.Add(uint8(0), 10.0, 10.0, 200.0, 90.0, 0.5)
	f.Add(uint8(5), 300.0, 5.0, 2.0, 700.0, 3.0)
	f.Add(uint8(3), 50.0, 50.0, 50.0, 50.0, 0.01)
	f.Fuzz(func(t *testing.T, kind uint8, x0, y0, x1, y1, scale float64) {
		size := ggui.Sz(1200, 800)
		clamp := func(v, hi float64) float64 {
			if math.IsNaN(v) {
				return 0
			}
			return max(0, min(hi, v))
		}
		a, b := ggui.Pt(clamp(x0, size.W), clamp(y0, size.H)), ggui.Pt(clamp(x1, size.W), clamp(y1, size.H))
		it := Item{ID: 1, Kind: Kind(kind) % (Text + 1), Points: []ggui.Point{a, b}, Text: "note\ntwo"}
		if it.Kind == Text {
			it.Points = it.Points[:1]
		}
		on := it.Points
		if it.Kind == Ellipse { // through the ends of its axes, not its box's corners
			c := it.Box(size)
			on = []ggui.Point{ggui.Pt(c.Origin.X, c.Center().Y), ggui.Pt(c.Center().X, c.Origin.Y)}
		}
		if it.Kind == Comment {
			on = append(slices.Clone(on), it.Pin(size))
		}
		in := it.Moved(ggui.Pt(x1, y0)).Within(size)
		if box := in.Box(size); !math.IsNaN(x1+y0) && math.Abs(x1)+math.Abs(y0) < 1e9 &&
			(box.Origin.X < -1e-6 || box.Origin.Y < -1e-6 || box.Origin.X+box.Size.W > size.W+1e-6 || box.Origin.Y+box.Size.H > size.H+1e-6) {
			t.Fatalf("%+v brought back onto the image is at %v", it, box)
		}
		d := ggui.Pt(7, -3)
		reach := it.extent(size)
		for _, p := range on {
			if !it.Hit(p, size, 1) {
				t.Fatalf("%+v is not hit at %v, on it", it, p)
			}
			if !it.Moved(d).Hit(p.Add(d), size, 1) {
				t.Fatalf("%+v moved is not hit at %v moved", it, p)
			}
			if p.X < reach.Origin.X || p.Y < reach.Origin.Y || p.X > reach.Origin.X+reach.Size.W || p.Y > reach.Origin.Y+reach.Size.H {
				t.Fatalf("%+v goes through %v, past its extent %v", it, p, reach)
			}
			v := View{Size: size, Origin: ggui.Pt(-40, 25), Scale: max(.01, clamp(scale, 32))}
			if q := v.From(v.To(p)); math.Hypot(q.X-p.X, q.Y-p.Y) > 1e-6 {
				t.Fatalf("%v came back from the screen as %v", p, q)
			}
		}
	})
}

// A long drawing keeps every step to undo without a copy of all it holds
// for each.
func TestALongDrawingIsKeptOnce(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var h *History
	const strokes = 5000
	for range strokes {
		h = h.Add(Item{Kind: Pen, Points: []ggui.Point{{}, {X: 1}}})
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if held := int64(after.HeapAlloc) - int64(before.HeapAlloc); held > 8<<20 {
		t.Errorf("%d strokes hold %d MiB", strokes, held>>20)
	}
	for range strokes {
		h = h.Undo()
	}
	if len(h.Items()) != 0 || h.CanUndo() {
		t.Errorf("%d left with every stroke undone", len(h.Items()))
	}
}

// FuzzTiles holds the parts of an image Render draws to all it has to: every
// pixel marked is in just one of them.
func FuzzTiles(f *testing.F) {
	f.Add(3000, 2500, 900, 1000, 300, 60, 2990, 10, 80, 2400)
	f.Add(1, 1, -5, -5, 20, 20, 0, 0, 0, 0)
	f.Fuzz(func(t *testing.T, w, h, x0, y0, w0, h0, x1, y1, w1, h1 int) {
		mod := func(v, n int) int { return (v%n + n) % n }
		bounds := image.Rect(0, 0, 1+mod(w, 5000), 1+mod(h, 5000))
		extents := []image.Rectangle{
			image.Rect(0, 0, mod(w0, 3000), mod(h0, 3000)).Add(image.Pt(x0%6000, y0%6000)),
			image.Rect(0, 0, mod(w1, 3000), mod(h1, 3000)).Add(image.Pt(x1%6000, y1%6000)),
		}
		out := tiles(extents, bounds)
		for i, a := range out {
			if a.Empty() || !a.In(bounds) || a.Dx() > tileSide || a.Dy() > tileSide {
				t.Fatalf("tile %v of %v", a, bounds)
			}
			for _, b := range out[i+1:] {
				if a.Overlaps(b) {
					t.Fatalf("tiles %v and %v overlap", a, b)
				}
			}
		}
		for _, r := range extents {
			r, area := r.Intersect(bounds), 0
			for _, a := range out {
				s := a.Intersect(r)
				area += s.Dx() * s.Dy()
			}
			if area != r.Dx()*r.Dy() {
				t.Fatalf("%v has %d of its %d pixels in %v", r, area, r.Dx()*r.Dy(), out)
			}
		}
	})
}

// A shape is taken by its line, so what it surrounds can be reached; a
// comment, over everything else, before what it is on.
func TestWhatIsUnderThePointer(t *testing.T) {
	size := ggui.Sz(1000, 1000)
	items := []Item{
		{ID: 1, Kind: Comment, Points: []ggui.Point{ggui.Pt(300, 300)}},
		{ID: 2, Kind: Rect, Points: []ggui.Point{ggui.Pt(100, 100), ggui.Pt(500, 500)}},
		{ID: 3, Kind: Rect, Points: []ggui.Point{ggui.Pt(300, 275), ggui.Pt(900, 900)}},
	}
	for _, c := range []struct {
		at   ggui.Point
		want int
	}{
		{ggui.Pt(300, 275), 1}, // the pin, and the corner of the later rectangle
		{ggui.Pt(100, 200), 2},
		{ggui.Pt(700, 275), 3},
		{ggui.Pt(200, 200), 0}, // inside 2, on nothing
	} {
		if it, _ := At(items, c.at, size, 2, nil); it.ID != c.want {
			t.Errorf("at %v is item %d, want %d", c.at, it.ID, c.want)
		}
	}
	if it, ok := At(items, ggui.Pt(300, 275), size, 2, func(it Item) bool { return it.Kind == Rect }); !ok || it.ID != 3 {
		t.Errorf("the rectangle under the pin is item %d, %v", it.ID, ok)
	}
}

// Only what is under a mark changes in the image sent, and an image whose
// bounds do not start at the origin is not shifted.
func TestFlattenChangesOnlyWhatIsMarked(t *testing.T) {
	src := image.NewNRGBA(image.Rect(5, 7, 45, 37))
	for i := range src.Pix {
		src.Pix[i] = byte(i*31) | 1
		if i%4 == 3 {
			src.Pix[i] = 0xFF
		}
	}
	red := color.RGBA{0xFF, 0, 0, 0xFF}
	mark := image.NewRGBA(image.Rect(0, 0, 10, 10))
	mark.SetRGBA(2, 3, red)
	out := Flatten(src, []Layer{{At: image.Pt(20, 10), Pixels: mark}})
	if out.Bounds() != image.Rect(0, 0, 40, 30) {
		t.Fatalf("bounds %v", out.Bounds())
	}
	for y := range 30 {
		for x := range 40 {
			want := color.RGBAModel.Convert(src.At(x+5, y+7))
			if x == 22 && y == 13 {
				want = red
			}
			if got := out.At(x, y); got != want {
				t.Fatalf("pixel %d,%d is %v, want %v", x, y, got, want)
			}
		}
	}
}

// Items a file kept are drawn on as any, and one without its points, which
// could not be drawn, is left out.
func TestHistoryOfItemsKept(t *testing.T) {
	p := ggui.Pt(1, 2)
	h := HistoryOf([]Item{
		{ID: 7, Kind: Pen, Points: []ggui.Point{p}},
		{ID: 7, Kind: Arrow, Points: []ggui.Point{p}},
		{ID: 9, Kind: Text},
		{ID: 3, Kind: Text + 1, Points: []ggui.Point{p, p}},
		{ID: 7, Kind: Rect, Points: []ggui.Point{p, p}},
	})
	if h.CanUndo() || len(h.Items()) != 2 || h.Items()[1].Kind != Rect {
		t.Fatalf("items %+v", h.Items())
	}
	h = h.Add(Item{Kind: Comment, Points: []ggui.Point{p}})
	seen := map[int]bool{}
	for _, it := range h.Items() {
		seen[it.ID] = true
	}
	if len(seen) != 3 || len(h.Undo().Items()) != 2 {
		t.Errorf("IDs %v, undone %+v", seen, h.Undo().Items())
	}
}
