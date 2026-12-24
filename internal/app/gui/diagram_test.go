package gui

import (
	"bytes"
	"fmt"
	"image/color"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/svgdraw"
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
