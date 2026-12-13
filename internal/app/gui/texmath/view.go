package texmath

import (
	"embed"
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

// fontFiles are KaTeX's fonts, which RaTeX lays formulas out in.
//
//go:embed fonts/KaTeX_*.ttf
var fontFiles embed.FS

// fonts are KaTeX's, by the name RaTeX has for each, as "Math-Italic";
// nil for a name that is not one of them, which RaTeX gives what KaTeX's
// fonts lack, a formula's Korean or an emoji: the interface's font draws it.
var fonts = map[string]*ggui.Font{}

// font is the font RaTeX names. A font is loaded on the window's
// goroutine, which lays formulas' views out.
func font(name string) *ggui.Font {
	if f, ok := fonts[name]; ok {
		return f
	}
	var f *ggui.Font
	if data, err := fontFiles.ReadFile("fonts/KaTeX_" + name + ".ttf"); err == nil {
		if f, err = ggui.LoadFont(data); err == nil {
			f.NoFallback()
		}
	}
	fonts[name] = f
	return f
}

// View is the formula l drawn at size, its em as a Text's Size is, which
// the text scale around it multiplies as it does the text's; what the TeX
// gives no colour is in ink. It is a widget as large as the formula, on
// its baseline in a line of text.
func View(l *List, size float64, ink color.Color) *ViewWidget {
	return &ViewWidget{list: l, size: size, ink: ink}
}

// ViewWidget draws a formula laid out; see View.
type ViewWidget struct {
	list     *List
	name     string
	size, em float64 // em is size at the text scale it was laid out under
	ink, col color.Color
	// ascents are how far under its line's top each item's glyph has its
	// baseline: text is drawn from the top, and a glyph is placed by the
	// baseline.
	ascents []float64
}

// face is a font at a size.
type face struct {
	font *ggui.Font
	size float64
}

// Layout implements ggui.Widget.
func (v *ViewWidget) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	v.col = ggui.ResolveColor(v.ink, env)
	v.em = v.size * env.TextScale()
	v.ascents = v.ascents[:0]
	seen := map[face]float64{}
	for i := range v.list.Items {
		it := &v.list.Items[i]
		if it.Type != "GlyphPath" {
			v.ascents = append(v.ascents, 0)
			continue
		}
		f := face{font(it.Font), it.Scale * v.em}
		a, ok := seen[f]
		if !ok {
			// A font's ascent is the baseline of a text in it, laid out in
			// no environment: one with a line height would lead the line.
			t := widget.Text("x").Size(f.size)
			if f.font != nil {
				t = t.Font(f.font)
			}
			t.Layout(ggui.Loose(ggui.Sz(1e6, 1e6)), ggui.Env{})
			a, _ = ggui.BaselineOf(t)
			seen[f] = a
		}
		v.ascents = append(v.ascents, a)
	}
	return c.Constrain(ggui.Sz(v.list.Width*v.em, (v.list.Height+v.list.Depth)*v.em))
}

// Baseline implements ggui.Baseliner: a line of text sets the formula on it.
func (v *ViewWidget) Baseline() (float64, bool) { return v.list.Height * v.em, true }

// Named has the formula read out as name, its TeX say: drawn, it has no
// words of its own.
func (v *ViewWidget) Named(name string) *ViewWidget {
	v.name = name
	return v
}

// Paint implements ggui.Widget.
func (v *ViewWidget) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if v.name != "" {
		dst.Leaf(r, ggui.SemanticsNode{Role: ggui.RoleImage, Name: v.name})
	}
	em := v.em
	at := func(x, y float64) ggui.Point { return ggui.Pt(r.Origin.X+x*em, r.Origin.Y+y*em) }
	// No thinner than a pixel of the screen: a rule thinner than one is grey.
	hairline := 1 / dst.Scale()
	for i := range v.list.Items {
		it := &v.list.Items[i]
		var col color.Color = it.Color.NRGBA
		if it.Color.Ink {
			col = v.col
		}
		switch it.Type {
		case "GlyphPath":
			p := at(it.X, it.Y)
			dst.DrawText(string(it.CharCode), font(it.Font), it.Scale*em, ggui.Pt(p.X, p.Y-v.ascents[i]), col)
		case "Line":
			t, w := max(it.Thickness*em, hairline), it.Width*em
			p := at(it.X, it.Y)
			p.Y -= t / 2
			if !it.Dashed {
				dst.FillRect(ggui.Rct(p, ggui.Sz(w, t)), col)
				break
			}
			for x := 0.0; x < w; x += 6 * t {
				dst.FillRect(ggui.Rct(ggui.Pt(p.X+x, p.Y), ggui.Sz(min(3*t, w-x), t)), col)
			}
		case "Rect":
			dst.FillRect(ggui.Rct(at(it.X, it.Y), ggui.Sz(it.Width*em, it.Height*em)), col)
		case "Path":
			path := v.path(it, at)
			if it.Fill {
				dst.FillPath(path, col)
			} else {
				dst.StrokePath(path, max(0.04*em, hairline), col)
			}
		}
	}
}

// path is a Path item's outline where at puts it.
func (v *ViewWidget) path(it *Item, at func(x, y float64) ggui.Point) *ggui.Path {
	path := &ggui.Path{}
	for _, c := range it.Commands {
		p := at(it.X+c.X, it.Y+c.Y)
		p1, p2 := at(it.X+c.X1, it.Y+c.Y1), at(it.X+c.X2, it.Y+c.Y2)
		switch c.Type {
		case "MoveTo":
			path.MoveTo(p.X, p.Y)
		case "LineTo":
			path.LineTo(p.X, p.Y)
		case "QuadTo":
			path.QuadTo(p1.X, p1.Y, p.X, p.Y)
		case "CubicTo":
			path.CubicTo(p1.X, p1.Y, p2.X, p2.Y, p.X, p.Y)
		case "Close":
			path.Close()
		}
	}
	return path
}
