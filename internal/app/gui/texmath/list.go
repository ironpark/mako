package texmath

import (
	"encoding/json"
	"image/color"
)

// List is a formula laid out, as what to draw where, in ems: Width wide,
// Height above its baseline and Depth below.
type List struct {
	Items                []Item
	Width, Height, Depth float64
}

// Item is one thing drawn, of the Type that says which fields it has: a
// GlyphPath is the character CharCode in Font at Scale ems, its baseline
// starting at X, Y; a Line is Width long and Thickness thick about Y; a
// Rect is Width by Height; a Path is Commands from X, Y, filled or stroked.
type Item struct {
	Type      string
	X, Y      float64
	Scale     float64
	Font      string
	CharCode  rune `json:"char_code"`
	Color     Color
	Width     float64
	Height    float64
	Thickness float64
	Dashed    bool
	Fill      bool
	Commands  []Command
}

// Command is a step of a Path's outline, of the Type that says which
// points it has: MoveTo and LineTo go to X, Y; QuadTo bends there by X1,
// Y1 and CubicTo by X2, Y2 as well; Close goes back to where it started.
type Command struct {
	Type                 string
	X, Y, X1, Y1, X2, Y2 float64
}

// Color is what an Item is drawn in: the colour the TeX gives it, or Ink
// for what it gives none, which is drawn in the colour of the text around
// the formula.
type Color struct {
	Ink bool
	color.NRGBA
}

// ink is the colour RaTeX is told to give what the TeX gives none (INK, in
// the crate), which says so: no formula asks for it.
var ink = color.NRGBA{1, 2, 3, 0xff}

// UnmarshalJSON reads a colour as RaTeX writes it, each part 0 to 1.
func (c *Color) UnmarshalJSON(data []byte) error {
	var v struct{ R, G, B, A float64 }
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	part := func(f float64) uint8 { return uint8(min(max(f, 0), 1)*255 + 0.5) }
	c.NRGBA = color.NRGBA{part(v.R), part(v.G), part(v.B), part(v.A)}
	c.Ink = c.NRGBA == ink
	return nil
}
