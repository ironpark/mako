package gui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	mermaid "github.com/gosuda/elegant-mermaid"
	"github.com/ironpark/ggui"
	"github.com/zkrebbekx/dot2svg"
	dotstyle "github.com/zkrebbekx/go-mermaid"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// Diagrams a page's code blocks draw: a mermaid block, or a Graphviz one
// (dot, graphviz), is drawn as the diagram it describes, in the theme's
// light or dark, on the page's own ground. Each is drawn once for the
// window and kept with its images.

// renderDiagram makes a diagram's source SVG, in a theme, on no ground of
// its own.
type renderDiagram func(src string, dark bool) ([]byte, error)

func renderMermaid(src string, dark bool) ([]byte, error) {
	theme := mermaidLight
	if dark {
		theme = mermaidDark
	}
	svg, err := mermaid.RenderSVGSource(context.Background(), []byte(src), mermaid.SVGOptions{
		LayoutOptions: mermaid.LayoutOptions{Theme: theme.base},
		Text:          mermaid.TextFont,
	})
	if err != nil {
		return nil, err
	}
	return theme.pageSVG(svg), nil
}

func renderDot(src string, dark bool) ([]byte, error) {
	theme := dotstyle.Default
	if dark {
		theme = dotstyle.Dark
	}
	return dot2svg.Render([]byte(src), dotstyle.WithTheme(theme), dotstyle.WithTransparentBackground())
}

// diagramLangs are the languages drawn, by a code block's info string, to
// how each is made SVG.
var diagramLangs = map[string]renderDiagram{"mermaid": renderMermaid, "dot": renderDot, "graphviz": renderDot}

// Diagram is the picture a code block in a diagram's language draws.
func (h pageHost) Diagram(src, lang string) *ggui.StateValue[mdview.Image] {
	render := diagramLangs[strings.ToLower(lang)]
	if render == nil {
		return nil
	}
	return h.drawn(lang, render, src)
}

// SVG is the picture an <svg> written in the page draws.
func (h pageHost) SVG(src string) *ggui.StateValue[mdview.Image] {
	return h.drawn("svg", func(src string, _ bool) ([]byte, error) { return []byte(src), nil }, src)
}

// drawn is the picture render makes of src, a source of the given kind, in
// the window's theme.
func (h pageHost) drawn(kind string, render renderDiagram, src string) *ggui.StateValue[mdview.Image] {
	dark := signal.Get(h.m.dark)
	m := h.m
	// Kept by a hash of its source, not the source: a page rebuilt builds
	// the key again for each of its diagrams.
	sum := sha256.Sum256([]byte(src))
	key := "diagram\x00" + kind + "\x00" + strconv.FormatBool(dark) + "\x00" + hex.EncodeToString(sum[:16])
	return m.cachedImage(key, func(done func(decodedImage, error)) {
		go func() {
			d, err := drawDiagram(render, src, dark)
			m.post(func() { done(d, err) })
		}()
	})
}

// drawDiagram is the diagram src describes, made SVG by render and drawn
// as an SVG is, off the window's goroutine.
func drawDiagram(render renderDiagram, src string, dark bool) (d decodedImage, err error) {
	// Off the window's goroutine, a panic on a diagram it cannot read
	// would take the window down with it.
	defer func() {
		if p := recover(); p != nil {
			d, err = decodedImage{}, fmt.Errorf("the diagram could not be read: %v", p)
		}
	}()
	svg, err := render(src, dark)
	if err != nil {
		return decodedImage{}, err
	}
	fg := skin.Light.Fg
	if dark {
		fg = skin.Dark.Fg
	}
	d = drawnSVG(nil, svg, svgdraw.Options{Dark: dark, CurrentColor: fg})
	if d.Drawn == nil {
		return d, errors.New("the diagram could not be drawn")
	}
	return shrinkImage(d, ggui.Sz(pageImageMax, pageImageMax)), nil
}

// DiagramView preserves pan and zoom across rebuilds of a document preview.
func (h pageHost) DiagramView(n int) *ggui.StateValue[mdview.DiagramView] {
	doc := h.m.layout.docModel(h.id)
	if doc == nil {
		return ggui.State(mdview.DiagramView{})
	}
	if doc.diagrams == nil {
		doc.diagrams = make(map[int]*ggui.StateValue[mdview.DiagramView])
	}
	if doc.diagrams[n] == nil {
		doc.diagrams[n] = ggui.State(mdview.DiagramView{})
	}
	return doc.diagrams[n]
}
