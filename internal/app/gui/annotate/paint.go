package annotate

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strconv"
	"strings"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
)

const (
	pinBorder     = 2.5
	haloWidth     = 2.5
	highlightFade = 0.4
	erasedFade    = 0.25
)

var (
	// PinColor is a comment's, the accent, which reads on light and dark alike.
	PinColor = color.NRGBA{0x20, 0x74, 0x4A, 0xFF}
	white    = color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
	black    = color.NRGBA{0x18, 0x18, 0x1B, 0xFF}
)

// View is where an image shows on a canvas: its size in its own pixels,
// where its top left is, and how long one of its pixels is.
type View struct {
	Size   ggui.Size
	Origin ggui.Point
	Scale  float64
}

// To is where the image's point p shows.
func (v View) To(p ggui.Point) ggui.Point {
	return ggui.Pt(v.Origin.X+p.X*v.Scale, v.Origin.Y+p.Y*v.Scale)
}

// From is the image's point showing at p.
func (v View) From(p ggui.Point) ggui.Point {
	return ggui.Pt((p.X-v.Origin.X)/v.Scale, (p.Y-v.Origin.Y)/v.Scale)
}

func (v View) rect(r ggui.Rect) ggui.Rect {
	return ggui.Rct(v.To(r.Origin), ggui.Sz(r.Size.W*v.Scale, r.Size.H*v.Scale))
}

// Paint paints items as v shows the image, those faded (none for a nil one)
// as about to go, and leaves out the text whose ID is hidden, which is
// being edited.
func Paint(dst *ggui.Canvas, items []Item, v View, hidden int, faded func(Item) bool) {
	n := 0
	for _, it := range ordered(items) {
		if it.Kind == Comment {
			n++
		}
		if len(it.Points) == 0 || hidden != 0 && it.ID == hidden {
			continue
		}
		if it.TwoPoint() && len(it.Points) < 2 {
			continue // pressed, and not drawn out yet
		}
		fade := 1.0
		if faded != nil && faded(it) {
			fade = erasedFade
		}
		if it.Kind == Comment {
			paintComment(dst, it, n, v, fade)
		} else {
			paintMark(dst, it, v, fade)
		}
	}
}

func paintMark(dst *ggui.Canvas, it Item, v View, fade float64) {
	line := ggui.StrokeStyle{Width: it.LineWidth(v.Size) * v.Scale, Cap: ggui.CapRound}
	col := withAlpha(it.Color, fade)
	var path ggui.Path
	switch it.Kind {
	case Pen, Highlight:
		if it.Kind == Highlight {
			col = withAlpha(it.Color, fade*highlightFade)
		}
		if len(it.Points) == 1 {
			dst.FillCircle(v.To(it.Points[0]), line.Width/2, col)
			return
		}
		// Through the middle of each pair of points, bent at the points:
		// smooth, however far apart the pointer was seen.
		p := v.To(it.Points[0])
		path.MoveTo(p.X, p.Y)
		for i := 1; i < len(it.Points)-1; i++ {
			c, next := v.To(it.Points[i]), v.To(it.Points[i+1])
			path.QuadTo(c.X, c.Y, (c.X+next.X)/2, (c.Y+next.Y)/2)
		}
		p = v.To(it.Points[len(it.Points)-1])
		path.LineTo(p.X, p.Y)
	case Arrow:
		a, b := v.To(it.Points[0]), v.To(it.Points[1])
		head := arrowHead(it.LineWidth(v.Size), Unit(v.Size)) * v.Scale
		angle := math.Atan2(b.Y-a.Y, b.X-a.X)
		path.MoveTo(a.X, a.Y)
		path.LineTo(b.X, b.Y)
		path.MoveTo(b.X-head*math.Cos(angle-.5), b.Y-head*math.Sin(angle-.5))
		path.LineTo(b.X, b.Y)
		path.LineTo(b.X-head*math.Cos(angle+.5), b.Y-head*math.Sin(angle+.5))
	case Rect:
		path.RoundRect(v.rect(it.Box(v.Size)), 3*Unit(v.Size)*v.Scale)
	case Ellipse:
		ellipse(&path, v.rect(it.Box(v.Size)))
	case Text:
		paintText(dst, it, v, fade)
		return
	}
	dst.StrokePathStyle(&path, line, col)
}

// arrowHead is how long the sides of an arrow's head are.
func arrowHead(width, unit float64) float64 { return 3*width + 8*unit }

func ellipse(p *ggui.Path, r ggui.Rect) {
	const k = 0.5522847498307936 // a quarter circle's handle
	c, rx, ry := r.Center(), r.Size.W/2, r.Size.H/2
	p.MoveTo(c.X+rx, c.Y)
	p.CubicTo(c.X+rx, c.Y+k*ry, c.X+k*rx, c.Y+ry, c.X, c.Y+ry)
	p.CubicTo(c.X-k*rx, c.Y+ry, c.X-rx, c.Y+k*ry, c.X-rx, c.Y)
	p.CubicTo(c.X-rx, c.Y-k*ry, c.X-k*rx, c.Y-ry, c.X, c.Y-ry)
	p.CubicTo(c.X+k*rx, c.Y-ry, c.X+rx, c.Y-k*ry, c.X+rx, c.Y)
	p.Close()
}

func textStyle(it Item, size ggui.Size) ggui.TextStyle {
	return ggui.TextStyle{Size: TextSize(it.Weight, size), Weight: ggui.WeightSemibold, LineHeight: lineHeight}
}

// TextStyle is how a Text item is set at the scale v shows it at, for the
// field it is typed into.
func TextStyle(it Item, v View) ggui.TextStyle {
	st := textStyle(it, v.Size)
	st.Size *= v.Scale
	st.Color = it.Color
	return st
}

func measure(s string, st ggui.TextStyle) float64 { return (*ggui.Canvas)(nil).TextStyleWidth(s, st) }

// halo is the ways a text is offset to outline it.
var halo = [...]ggui.Point{{X: 1}, {X: -1}, {Y: 1}, {Y: -1}, {X: .7, Y: .7}, {X: -.7, Y: .7}, {X: .7, Y: -.7}, {X: -.7, Y: -.7}}

// paintText outlines the text in white, or black for a light one, so it
// reads over whatever the image has under it.
func paintText(dst *ggui.Canvas, it Item, v View, fade float64) {
	st := TextStyle(it, v)
	around := st
	around.Color = withAlpha(white, fade)
	if luma(it.Color) > 0.6 {
		around.Color = withAlpha(black, fade)
	}
	st.Color = withAlpha(it.Color, fade)
	w := haloWidth * Unit(v.Size) * v.Scale
	at := v.To(it.Points[0])
	for i, l := range strings.Split(it.Text, "\n") {
		p := ggui.Pt(at.X, at.Y+(float64(i)*lineHeight+(lineHeight-glyphHeight)/2)*st.Size)
		for _, d := range halo {
			dst.DrawTextStyle(l, around, ggui.Pt(p.X+d.X*w, p.Y+d.Y*w))
		}
		dst.DrawTextStyle(l, st, p)
	}
}

// glyphHeight is about how tall a line of glyphs is, in its size.
const glyphHeight = 1.2

func paintComment(dst *ggui.Canvas, it Item, n int, v View, fade float64) {
	u := Unit(v.Size) * v.Scale
	pin := v.To(it.Pin(v.Size))
	col, edge := withAlpha(PinColor, fade), withAlpha(white, fade)
	tip := v.To(it.Points[0])
	if it.Region() {
		box := v.rect(it.Box(v.Size))
		dst.FillRect(box, withAlpha(PinColor, .14*fade))
		dashed(dst, box, 2*u, 7*u, 5*u, col)
	}
	shape := func(grow float64, c color.Color) {
		if !it.Region() {
			way := math.Copysign(1, tip.Y-pin.Y)
			w, y := (8+grow)*u, pin.Y+way*11*u
			var tail ggui.Path
			tail.MoveTo(pin.X-w, y)
			tail.LineTo(tip.X, tip.Y+way*grow*u)
			tail.LineTo(pin.X+w, y)
			tail.Close()
			dst.FillPath(&tail, c)
		}
		dst.FillCircle(pin, (pinRadius+grow)*u, c)
	}
	shape(pinBorder, edge)
	shape(0, col)
	label := strconv.Itoa(n)
	st := ggui.TextStyle{Size: 17 * u, Weight: ggui.WeightBold, Color: edge}
	dst.DrawTextStyle(label, st, ggui.Pt(pin.X-dst.TextStyleWidth(label, st)/2, pin.Y-st.Size*glyphHeight/2))
}

// dashed outlines r with dashes.
func dashed(dst *ggui.Canvas, r ggui.Rect, width, dash, gap float64, col color.Color) {
	x0, y0, x1, y1 := r.Origin.X, r.Origin.Y, r.Origin.X+r.Size.W, r.Origin.Y+r.Size.H
	var path ggui.Path
	side := func(ax, ay, bx, by float64) {
		l := math.Hypot(bx-ax, by-ay)
		if l == 0 || dash+gap <= 0 {
			return
		}
		for at := 0.0; at < l; at += dash + gap {
			to := min(at+dash, l)
			path.MoveTo(ax+(bx-ax)*at/l, ay+(by-ay)*at/l)
			path.LineTo(ax+(bx-ax)*to/l, ay+(by-ay)*to/l)
		}
	}
	side(x0, y0, x1, y0)
	side(x1, y0, x1, y1)
	side(x1, y1, x0, y1)
	side(x0, y1, x0, y0)
	dst.StrokePath(&path, width, col)
}

func withAlpha(c color.NRGBA, a float64) color.NRGBA {
	c.A = uint8(math.Round(float64(c.A) * a))
	return c
}

func luma(c color.NRGBA) float64 {
	return (0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)) / 255
}

// tileSide is the longest side of the pieces Render paints in: well within
// any GPU's largest texture, and small enough to leave out most of a large
// image with little on it.
const tileSide = 1024

// Layer is part of what is drawn on an image, alone on a clear ground, at
// the image's own scale.
type Layer struct {
	At     image.Point
	Pixels *image.RGBA
}

// Render paints items at the image's own scale, only where they are. It
// draws on the GPU and so runs on the UI goroutine; Flatten need not.
func Render(items []Item, size ggui.Size) []Layer {
	extents := make([]image.Rectangle, len(items))
	for i, it := range items {
		r := it.extent(size)
		extents[i] = image.Rect(
			int(math.Floor(r.Origin.X)), int(math.Floor(r.Origin.Y)),
			int(math.Ceil(r.Origin.X+r.Size.W)), int(math.Ceil(r.Origin.Y+r.Size.H)))
	}
	var out []Layer
	for _, r := range tiles(extents, image.Rect(0, 0, int(size.W), int(size.H))) {
		img := ggfx.NewImage(r.Dx(), r.Dy())
		Paint(&ggui.Canvas{Image: img}, items, View{Size: size, Origin: ggui.Pt(float64(-r.Min.X), float64(-r.Min.Y)), Scale: 1}, 0, nil)
		px := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
		img.ReadPixels(px.Pix)
		img.Deallocate()
		out = append(out, Layer{At: r.Min, Pixels: px})
	}
	return out
}

// tiles are the parts of bounds that hold all of extents within it: apart,
// each no longer than tileSide, and with none where nothing is.
func tiles(extents []image.Rectangle, bounds image.Rectangle) []image.Rectangle {
	var out []image.Rectangle
	for y := bounds.Min.Y; y < bounds.Max.Y; y += tileSide {
		for x := bounds.Min.X; x < bounds.Max.X; x += tileSide {
			tile := image.Rect(x, y, x+tileSide, y+tileSide).Intersect(bounds)
			var held image.Rectangle
			for _, r := range extents {
				held = held.Union(r.Intersect(tile))
			}
			if !held.Empty() {
				out = append(out, held)
			}
		}
	}
	return out
}

// Flatten is src with layers over it; where nothing is drawn its pixels are
// as they were.
func Flatten(src image.Image, layers []Layer) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), src, b.Min, draw.Src)
	for _, l := range layers {
		draw.Draw(out, l.Pixels.Bounds().Add(l.At), l.Pixels, image.Point{}, draw.Over)
	}
	return out
}
