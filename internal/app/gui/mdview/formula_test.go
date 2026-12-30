package mdview

import (
	"context"
	"strings"
	"testing"

	"github.com/ggstaxx/ggtex/ratex"
	"github.com/ggstaxx/ggtex/texview"
	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

// mathHost lays formulas out at once.
type mathHost struct{ Base }

func (mathHost) Math(src string, display bool) *ggui.StateValue[texview.Result] {
	f, err := typesetter.Typeset(context.Background(), src, display)
	return ggui.State(texview.Result{Formula: f, Err: err})
}

var typesetter = ratex.New(ratex.Options{})

// placed records where it is painted.
type placed struct {
	size ggui.Size
	at   *ggui.Rect
}

func (p placed) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size { return c.Constrain(p.size) }
func (p placed) Paint(_ *ggui.Canvas, r ggui.Rect)               { *p.at = r }

// A formula on lines of its own stands in the middle of the page, and one
// wider than the page starts at the page's edge, no wider than it: the
// rest of it scrolls.
func TestDisplayedFormulaIsCentredOrScrolls(t *testing.T) {
	var at ggui.Rect
	c := &centred{child: surface.Widget(placed{ggui.Sz(100, 30), &at})}
	p := ggui.NewProbe(widget.Column(surface.Widget(c)).Stretch(), ggui.Sz(400, 200))
	defer p.Close()
	p.Draw(ggfx.NewImage(400, 200))
	if at.Origin.X != 150 || at.Size.W != 100 {
		t.Errorf("a formula 100 wide is at %v of a page 400 wide", at)
	}
	p.Resize(ggui.Sz(60, 200))
	p.Draw(ggfx.NewImage(60, 200))
	if c.shown != c.scroll || c.x != 0 || c.size.W > 60 {
		t.Errorf("a formula 100 wide takes %v from %v of a page 60 wide, scrolling: %v", c.size, c.x, c.shown == c.scroll)
	}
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

func (a asked) Math(src string, display bool) *ggui.StateValue[texview.Result] {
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

// A formula is selected, copied and found as it was written: a page's
// find comes to one in a line and to one on lines of its own, and what is
// copied of a page has its formulas' TeX.
func TestFormulasAreFoundAndCopiedAsWritten(t *testing.T) {
	const src = "The area $\\pi r^2$ of it.\n\n$$\na + b\n$$\n\nAnd the rest.\n"
	f := &Finder{}
	p := ggui.NewProbe(PageWithFind(mathHost{}, src, f), ggui.Sz(700, 500))
	defer p.Close()
	p.Frame()
	for _, c := range []struct {
		needle, want string
	}{
		{`\pi`, `$\pi r^2$`},
		{`a $\pi`, `a $\pi r^2$`},
		{"a + b", "$$a + b$$"},
		{"rest", "rest"},
	} {
		if at, count := f.Query(c.needle); at != 1 || count != 1 {
			t.Fatalf("Query(%q) = (%d, %d), want the one match", c.needle, at, count)
		}
		for range 4 {
			p.Frame()
		}
		if got := f.area.SelectedText(); got != c.want {
			t.Errorf("Query(%q) selected %q, want %q", c.needle, got, c.want)
		}
	}
}
