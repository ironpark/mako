package mdview

import (
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/texmath"
)

// Widget builds a ggui/ui.MarkdownWidget configured with Mako's opt-in
// Markdown extensions (details folds, footnotes, drawn rules, double-tilde
// strikethrough, theme-aware images, link menus, code/diagram/math/SVG hooks)
// wired to h.
func Widget(h Host, src string) *ui.MarkdownWidget {
	if h == nil {
		h = Base{}
	}
	md := ui.Markdown(src).
		Size(mdBodySize).
		Gap(columnGap).
		OwnSelectionArea(false).
		Details(true).
		OnFold(h.Fold).
		Footnotes(true).
		DrawnRules(true).
		DoubleTildeStrike(true).
		ThemeImages(true).
		OnLinkOpen(func(dest string, external bool) {
			if external {
				if ext, ok := h.(ExternalOpener); ok {
					ext.OpenExternal(dest)
					return
				}
			}
			h.Open(dest)
		}).
		OnCode(func(n int, code, lang string) ggui.Widget {
			trimmed := strings.TrimSuffix(code, "\n")
			buildBlock := func(withCopy bool) ggui.Widget {
				text := h.Code(n, code, lang)
				padRight := 14.0
				if withCopy {
					padRight = 40
				}
				var w ggui.Widget = widget.Box(skin.Scroll(widget.Padding(text, 12, padRight, 2, 14)).Horizontal().Gutter()).
					Fill(skin.Surface1).Border(1, skin.Border).Radius(8)
				if withCopy {
					w = surface.Widget(&codeOverlay{child: w, corner: copyCodeOverlay(trimmed), inset: 6})
				}
				return w
			}
			if lang != "" {
				if img := h.Diagram(code, lang); img != nil {
					r := &mdRenderer{host: h}
					return r.diagram(n, img, buildBlock, trimmed, false, lang)
				}
			}
			return buildBlock(true)
		}).
		OnImage(func(dest, alt string) ggui.Widget {
			if h.Image(dest) == nil {
				return nil
			}
			r := &mdRenderer{host: h}
			return r.image(mdPicture{dest: dest, alt: alt})
		}).
		OnSVG(func(raw string) ggui.Widget {
			if h.SVG(raw) == nil {
				return nil
			}
			r := &mdRenderer{host: h}
			return r.image(mdPicture{svg: raw})
		})

	if lm, ok := h.(LinkMenuHost); ok {
		md.OnLinkMenu(lm.LinkMenu)
	}
	if mh, ok := h.(MathHost); ok {
		md.OnMath(func(tex string, display bool) ggui.Widget {
			f := mh.Math(tex, display)
			if f == nil {
				return nil
			}
			r := &mdRenderer{host: h}
			if display {
				return r.math(tex, true, func() ggui.Widget {
					return widget.RichText(widget.Span("$$" + tex + "$$")).Size(mdBodySize).Selectable()
				})
			}
			return ggui.View(f, func(v Formula) ggui.Widget {
				if v.List != nil {
					return surface.Widget(texmath.View(v.List, mdBodySize*mathScale, skin.Fg).Named(tex))
				}
				src := widget.RichText(widget.Span("$" + tex + "$")).Size(mdBodySize)
				if v.Err != "" {
					return ui.Tooltip(src, v.Err)
				}
				return src
			})
		})
	}
	return md
}
