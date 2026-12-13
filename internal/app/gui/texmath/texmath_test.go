package texmath

import (
	"errors"
	"image/color"
	"strings"
	"testing"
)

func laidOut(t *testing.T, src string, display bool) *List {
	t.Helper()
	l, err := Layout(src, display)
	if err != nil {
		t.Fatalf("%q: %v", src, err)
	}
	return l
}

// A formula is laid out in ems about its baseline: one on lines of its own
// stands taller than the same in a line of text.
func TestFormulaIsLaidOutAboutItsBaseline(t *testing.T) {
	const src = `\sum_{k=1}^{n} \frac{1}{k}`
	inline, display := laidOut(t, src, false), laidOut(t, src, true)
	for _, l := range []*List{inline, display} {
		if !(l.Width > 1 && l.Height > 0.5 && l.Depth > 0.2 && len(l.Items) >= 6) {
			t.Errorf("laid out %.2f wide, %.2f above and %.2f below in %d items", l.Width, l.Height, l.Depth, len(l.Items))
		}
	}
	if h, H := inline.Height+inline.Depth, display.Height+display.Depth; H < h*1.5 {
		t.Errorf("a formula in a line is %.2f ems tall and one displayed %.2f", h, H)
	}
}

// What the TeX gives no colour is the ink's, to be drawn as the text
// around the formula is; what it colours is its own.
func TestOnlyWhatTheTeXColoursHasAColour(t *testing.T) {
	var red, inked int
	for _, it := range laidOut(t, `\textcolor{red}{x} + \frac{a}{b} + \sqrt{y}`, true).Items {
		switch {
		case it.Color.Ink:
			inked++
		case it.Color.NRGBA == color.NRGBA{0xff, 0, 0, 0xff}:
			red++
		default:
			t.Errorf("an item is %v, neither the ink nor red", it.Color)
		}
	}
	if red != 1 || inked < 6 {
		t.Errorf("%d items are red and %d the ink's, want one and the rest", red, inked)
	}
}

// What is not TeX is refused with what is wrong with it, and what would
// never end is stopped; the next formula is laid out all the same.
func TestBadFormulasAreRefused(t *testing.T) {
	for _, src := range []string{
		`\frac{a}{`,
		`\notacommand{x}`,
		`\begin{matrix} a`,
		`\def\a{\a\a}\a`,
		`\left(`,
		`a^b^c`,
		strings.Repeat("x", maxSource+1),
	} {
		_, err := Layout(src, true)
		if se, ok := errors.AsType[*SyntaxError](err); !ok || se.Message == "" {
			t.Errorf("%.20q: %v, want a syntax error", src, err)
		}
	}
	laidOut(t, `x`, false)
}

// Whatever is written, RaTeX answers: a formula, or what is wrong with it.
func FuzzLayout(f *testing.F) {
	for _, s := range []string{`x`, `\frac{a}{b}`, `\begin{aligned}a&=b\\c&=d\end{aligned}`, `\left(\frac12\right)`, `\sqrt[3]{x}`, `\text{가} \ce{H2O}`, `{`, `\\`, `^`, `\def\a{\a}\a`} {
		f.Add(s, true)
	}
	f.Fuzz(func(t *testing.T, src string, display bool) {
		if _, err := Layout(src, display); err != nil {
			if _, ok := errors.AsType[*SyntaxError](err); !ok {
				t.Fatalf("%q: %v", src, err)
			}
		}
	})
}
