package mdview

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/texmath"
)

// mathHost lays formulas out at once.
type mathHost struct{ Base }

func (mathHost) Math(src string, display bool) *ggui.StateValue[Formula] {
	l, err := texmath.Layout(src, display)
	if err != nil {
		return ggui.State(Formula{Err: err.Error()})
	}
	return ggui.State(Formula{List: l})
}

// A page's formulas are laid out by its host and drawn, each read out as
// its TeX; where the host typesets nothing, and where a formula is not
// TeX, the page shows what was written.
func TestFormulasAreDrawnOrShownAsWritten(t *testing.T) {
	const src = "The root $x^2$ of\n\n$$\na + b\n$$\n\nand $\\frac{a}{$ too.\n"
	if got := semantics(Base{}, src); !strings.Contains(got, "$x^2$") || !strings.Contains(got, `text "a + b"`) {
		t.Errorf("with no formulas typeset, the page does not show them as written:\n%s", got)
	}
	got := semantics(mathHost{}, src)
	if strings.Contains(got, "$x^2$") || strings.Contains(got, `text "a + b"`) {
		t.Errorf("the page shows the source of formulas it draws:\n%s", got)
	}
	if !strings.Contains(got, `image "x^2"`) || !strings.Contains(got, `image "a + b"`) {
		t.Errorf("the formulas drawn are not read out as their TeX:\n%s", got)
	}
	if !strings.Contains(got, `frac{a}{$`) {
		t.Errorf("the page does not show what is not TeX as written:\n%s", got)
	}
}

// semantics is what a page of src under h says of itself.
func semantics(h Host, src string) string {
	p := ggui.NewProbe(Column(h, src), ggui.Sz(600, 300))
	defer p.Close()
	p.Frame()
	return p.Semantics().String()
}

// asked counts the formulas a page asks its host for.
type asked struct {
	mathHost
	n *int
}

func (a asked) Math(src string, display bool) *ggui.StateValue[Formula] {
	*a.n++
	return a.mathHost.Math(src, display)
}

// A formula an agent is still writing, its closing fence yet to come, is
// not asked for: it shows as written, and is typeset once it is closed.
func TestFormulaStillBeingWrittenShowsAsWritten(t *testing.T) {
	for _, c := range []struct {
		src    string
		closed bool
	}{
		{"$$\na + b", false},
		{"$$\na + b\n$$", true},
		{"\\[\na + b", false},
		{"\\[\na + b\n\\]", true},
		{"```math\na + b", false},
		{"```math\na + b\n```", true},
		{"~~~math\na + b\n~~~", true},
		{"> ```math\n> a + b", false},
		{"> ```math\n> a + b\n> ```", true},
		{"- item\n\n  ```math\n  a + b\n  ```", true},
	} {
		n := 0
		got := semantics(asked{n: &n}, "Then\n\n"+c.src)
		if drawn := strings.Contains(got, `image "a + b"`); drawn != c.closed || (n > 0) != c.closed {
			t.Errorf("%q: asked for %d formulas and drawn %v, closed %v:\n%s", c.src, n, drawn, c.closed, got)
		}
		if !c.closed && !strings.Contains(got, `text "a + b"`) {
			t.Errorf("%q does not show as written:\n%s", c.src, got)
		}
	}
}
