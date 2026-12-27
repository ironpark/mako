package gui

import (
	"bytes"
	"fmt"
	"image/color"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
	"github.com/ironpark/mako/internal/wire/config"
)

// A mermaid block is drawn, its text set over it; one that is not mermaid
// is not.
func TestAMermaidBlockIsDrawn(t *testing.T) {
	d, err := drawDiagram(renderMermaid, "flowchart LR\n  A[Start] --> B[End]", true)
	if err != nil || d.Drawn == nil {
		t.Fatalf("drawn %v, %v", d.Drawn, err)
	}
	if len(d.Drawn.Labels) != 2 {
		t.Fatalf("labels %d, want 2", len(d.Drawn.Labels))
	}
	if _, err := drawDiagram(renderMermaid, "not a diagram", false); err == nil {
		t.Fatal("nonsense was drawn")
	}
}

func TestMermaidPageThemes(t *testing.T) {
	const src = "flowchart LR\n A[시작] --> B[완료]"
	for dark, foreground := range map[bool]string{false: "#1c2024", true: "#edeef0"} {
		svg, err := renderMermaid(src, dark)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(svg, []byte("font-weight:600;fill:"+foreground)) || !bytes.Contains(svg, []byte("시작")) {
			t.Fatalf("missing themed label in %s", svg)
		}
		d := drawnSVG(nil, svg, svgdraw.Options{Dark: dark})
		if d.Drawn == nil || len(d.Drawn.Labels) != 2 {
			t.Fatal("expected two labels on the flowchart")
		}
		pixels := d.Drawn.Pixels
		if pixels.RGBAAt(0, 0).A != 0 {
			t.Fatal("opaque diagram background")
		}
		// The first node sits a quarter of the way across this two-node graph.
		theme := mermaidLight
		if dark {
			theme = mermaidDark
		}
		checkColor := func(c color.RGBA, want string) {
			t.Helper()
			if got := fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B); got != want || c.A != 255 {
				t.Fatalf("dark=%v: got %v, want opaque %s", dark, c, want)
			}
		}
		w, y := pixels.Bounds().Dx(), pixels.Bounds().Dy()/2
		checkColor(pixels.RGBAAt(w/4, y), theme.node)
		checkColor(pixels.RGBAAt(w/2, y), theme.edge)
	}
}

// A Graphviz block is drawn as its graph.
func TestADotBlockIsDrawn(t *testing.T) {
	d, err := drawDiagram(diagramLangs["dot"], "digraph { a -> b; b -> c }", false)
	if err != nil || d.Drawn == nil || len(d.Drawn.Labels) != 3 {
		t.Fatalf("drawn %v, %v", d.Drawn, err)
	}
}

// An <svg> written in an answer is drawn off the window's goroutine, once
// for each theme, however often the answer is built again as it streams.
func TestAnInlineSVGIsDrawnOnceOffTheWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	posted := make(chan func(), 8)
	m.post = func(fn func()) { posted <- fn }
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 60 30">
<rect width="60" height="30"/>
</svg>`
	host := pageHost{m: m}
	seen := map[*ggui.StateValue[mdview.Image]]bool{}
	for _, theme := range []string{"dark", "light"} {
		signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = theme; return p })
		img := host.SVG(svg)
		if seen[img] {
			t.Fatal("one picture for both themes")
		}
		seen[img] = true
		for i := range 5 {
			mdview.Column(host, svg+"\n\nIt goes on"+strings.Repeat(" and on", i))
		}
		if !signal.Peek(img).Loading {
			t.Fatal("the SVG was drawn on the window's goroutine")
		}
		(<-posted)()
		if v := signal.Peek(img); !v.Ready() || v.Size != ggui.Sz(60, 30) {
			t.Fatalf("drawn %+v", v)
		}
		mdview.Column(host, svg+"\n\nDone.")
		if n := len(m.sessions.chatImages.keys); n != len(seen) {
			t.Fatalf("%d pictures kept, want %d", n, len(seen))
		}
	}
}
