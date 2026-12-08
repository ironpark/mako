package mdview

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// A diagram block shows as the picture the host draws of it, fitted to the
// page; a tap shows it at twice that, scrolling, and a button above it
// turns it back into its code and again. One that cannot be drawn shows as
// its code, with why under it. What the reader turned is kept with the
// page, as a details' fold is.

// diagramZoom is how much larger a diagram shows tapped: as many pixels as
// it was drawn with.
const diagramZoom = 2

// diagramCodeVisible reports whether a diagram with image state v and code
// toggle showCode currently renders its source code block instead of a spinner
// or rendered diagram image.
func diagramCodeVisible(v Image, showCode bool) bool {
	if v.Loading {
		return false
	}
	return v.Img == nil || showCode
}

// diagram is a diagram block: img, as the host draws it, or block, its
// code.
func (r *mdRenderer) diagram(img *ggui.StateValue[Image], block func() ggui.Widget, src string, selectable bool, lang string) ggui.Widget {
	code, zoom := r.fold(false), r.fold(false)
	r.noteVisDep(func() bool {
		return diagramCodeVisible(img.Get(), code.Get())
	})
	r.withVisible(func() bool {
		return diagramCodeVisible(ggui.Peek(img), ggui.Peek(code))
	}, func() {
		r.noteText(src, selectable)
	})
	return ggui.View(img, func(v Image) ggui.Widget {
		switch {
		case v.Loading:
			return widget.Box(ui.Spinner()).Pad(8)
		case v.Img == nil:
			if v.Err == "" {
				return block()
			}
			why := widget.Text(v.Err).Size(12).Color(skin.DiffRemoved).Selectable()
			return widget.Column(block(), why).Gap(6).Stretch()
		}
		return ggui.View(code, func(showCode bool) ggui.Widget {
			label := i18n.T("Code")
			if showCode {
				label = i18n.T("Diagram")
			}
			bar := widget.Row(widget.Expanded(widget.Box()),
				ui.Button(label, func() { code.Set(!showCode) }).Ghost()).Align(widget.AlignCenter)
			if showCode {
				return widget.Column(bar, block()).Gap(4).Stretch()
			}
			pic := ggui.View(zoom, func(big bool) ggui.Widget {
				var pic ggui.Widget = fit(v, ggui.Size{}, lang)
				if big {
					// A sideways scroll lays it out unbounded, at the size asked.
					pic = widget.Scroll(fit(v, ggui.Sz(v.Size.W*diagramZoom, v.Size.H*diagramZoom), lang)).Horizontal().Bar(skin.Surface3)
				}
				return widget.Tap(pic, func() { zoom.Set(!big) })
			})
			return widget.Column(bar, pic).Gap(4).Stretch()
		})
	})
}
