package texmath

import (
	"image/color"
	"math"
	"testing"

	"github.com/ironpark/ggui"
)

// A formula's view is as large as the formula at its size, with its
// baseline; and every glyph of it is drawn in a font there is, KaTeX's or,
// for what KaTeX's lack, the interface's, from the top of a line of that
// font.
func TestViewDrawsTheFormulaInKaTeXFonts(t *testing.T) {
	const size = 20
	l := laidOut(t, `x + \mathbb{R} \mathcal{L} \mathfrak{g} \mathsf{s} \mathtt{t} \mathscr{S} \mathbf{b} \boldsymbol{\alpha} \textit{i} \sum \int \Bigg( \sqrt{y} \text{가}`, true)
	v := View(l, size, color.White)
	p := ggui.NewProbe(v, ggui.Sz(800, 200)).Loose()
	defer p.Close()
	if got := p.Frame(); math.Abs(got.W-l.Width*size) > 0.01 || math.Abs(got.H-(l.Height+l.Depth)*size) > 0.01 {
		t.Errorf("the view is %v, the formula %.2f by %.2f", got, l.Width*size, (l.Height+l.Depth)*size)
	}
	if b, ok := v.Baseline(); !ok || math.Abs(b-l.Height*size) > 0.01 {
		t.Errorf("the view's baseline is %.2f, the formula's %.2f", b, l.Height*size)
	}
	used := map[string]bool{}
	for i, it := range l.Items {
		if it.Type != "GlyphPath" {
			continue
		}
		used[it.Font] = true
		if font(it.Font) == nil && it.CharCode < 0x2e80 {
			t.Errorf("%q (U+%04X) is in %q, which is no font of KaTeX's", it.CharCode, it.CharCode, it.Font)
		}
		// Under three ems even in the fonts of the largest brackets, which
		// stand tall.
		if a, em := v.ascents[i], it.Scale*size; !(a > 0.5*em && a < 3*em) {
			t.Errorf("%q at %.1f px is drawn %.2f under its line's top", it.CharCode, em, a)
		}
	}
	if len(used) < 10 {
		t.Errorf("the formula is in %d fonts: %v", len(used), used)
	}

	// The interface scaled, the formula grows with the text around it.
	big := View(l, size, color.White)
	zoomed := ggui.NewProbe(ggui.Provide(ggui.TextScaleKey, 1.5, big), ggui.Sz(1600, 400)).Loose()
	defer zoomed.Close()
	got := zoomed.Frame()
	b, _ := big.Baseline()
	if math.Abs(got.W-l.Width*size*1.5) > 0.01 || math.Abs(got.H-(l.Height+l.Depth)*size*1.5) > 0.01 || math.Abs(b-l.Height*size*1.5) > 0.01 {
		t.Errorf("at one and a half times the text scale the view is %v on a baseline of %.2f, the formula %.2f by %.2f on %.2f",
			got, b, l.Width*size*1.5, (l.Height+l.Depth)*size*1.5, l.Height*size*1.5)
	}
	if a := big.ascents[0]; math.Abs(a-v.ascents[0]*1.5) > 0.5 {
		t.Errorf("its first glyph is drawn %.2f under its line's top, %.2f unscaled", a, v.ascents[0])
	}
}
