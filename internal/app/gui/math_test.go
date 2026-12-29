package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

// A page's formulas are laid out off the window's goroutine and come back
// to it: the page then shows them drawn, read out as their TeX. What is not TeX stays as written. A formula asked for
// again is the one kept.
func TestPageFormulasComeBackLaidOut(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "local"}, "")
	const src = "The area $\\pi r^2$ of it, not $\\frac{a}{$.\n\n$$\ne^{i\\pi} + 1 = 0\n$$\n"
	// The page asks for its formulas as it is built, of a window that
	// already takes them back: it is built once the window does.
	shown := ggui.State(false)
	p := ggui.NewProbe(ggui.View(shown, func(shown bool) ggui.Widget {
		if !shown {
			return ggui.Empty()
		}
		return markdownText(m, src)
	}), ggui.Sz(600, 300))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	signal.Set(shown, true)
	p.Frame()
	// What a page says of itself is quoted, a backslash doubled.
	drawn := func() bool {
		got := p.Semantics().String()
		return strings.Contains(got, `image "\\pi r^2"`) && strings.Contains(got, `image "e^{i\\pi} + 1 = 0"`)
	}
	if !p.WaitFor(drawn, 30*time.Second) {
		t.Fatalf("the formulas were not drawn:\n%s", p.Semantics().String())
	}
	if got := p.Semantics().String(); !strings.Contains(got, `frac{a}{$`) || strings.Contains(got, `$\\pi r^2$`) {
		t.Errorf("the page shows the source of a formula drawn, or not that of what is no TeX:\n%s", got)
	}
	host := pageHost{m: m}
	if a, b := host.Math(`\pi r^2`, false), host.Math(`\pi r^2`, false); a != b {
		t.Errorf("a formula asked for again is laid out again")
	}
}

// A host of no window, or of one that takes nothing back, typesets
// nothing: its page shows formulas as written.
func TestPageWithoutAWindowShowsFormulasAsWritten(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	unposted := newModel(&config.Config{NodeID: "local"}, "")
	for name, host := range map[string]pageHost{"no window": {}, "a window that takes nothing back": {m: unposted}} {
		if f := host.Math(`x^2`, false); f != nil {
			t.Errorf("a host of %s lays a formula out", name)
		}
	}
	p := ggui.NewProbe(markdownText(unposted, "So $x^2$ it is."), ggui.Sz(600, 300))
	defer p.Close()
	p.Frame()
	if got := p.Semantics().String(); !strings.Contains(got, `$x^2$`) {
		t.Errorf("the page does not show the formula as written:\n%s", got)
	}
}
