package mdview

import (
	"cmp"
	"image"
	"math"
	"path"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/svgx"

	"github.com/ironpark/mako/internal/app/gui/imganim"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// Images in Markdown come from the host, which reads them; an SVG, as a
// logo often is, is drawn from its paths, its text set over it. Each is
// drawn at its own size, or the one its tag asks for, and no wider than
// the page.

// Image is an image a Markdown file shows, as read: Size is how large
// it is drawn at its own size, which an SVG's pixels are twice of.
type Image struct {
	Loading bool
	Img     *ggfx.Image        // static raster or static SVG pixels; nil when SVG/Anim is used or unreadable
	SVG     *svgx.Document     // live animated SVG document (SMIL / CSS @keyframes)
	Anim    *imganim.Animation // decoded animated GIF / WebP frames
	Size    ggui.Size
	// Labels are an SVG's text, set over Img/SVG; Origin is its view box's
	// corner, which they are placed from.
	Labels []svgdraw.Text
	Origin ggui.Point
	// Err is why there is no media, where the host says; a diagram shows it
	// under its code.
	Err string
}

// Ready reports whether v holds any displayable media (static image, animated
// SVG, or animated GIF/WebP).
func (v Image) Ready() bool {
	return v.Img != nil || v.SVG != nil || v.Anim != nil
}

// ByteSize returns the approximate memory footprint of v for cache accounting.
func (v Image) ByteSize() int {
	switch {
	case v.Anim != nil:
		return v.Anim.ByteSize()
	case v.Img != nil:
		b := v.Img.Bounds()
		return b.Dx() * b.Dy() * 4
	case v.SVG != nil:
		return 64 << 10
	default:
		return 0
	}
}

// image shows the picture p as the host has it: a spinner while it
// comes, its link where it cannot be read. An <svg> written in the page has
// no link, and shows as nothing.
func (r *mdRenderer) image(p mdPicture) ggui.Widget {
	label := cmp.Or(p.alt, path.Base(p.dest))
	fallback := func() ggui.Widget {
		if p.svg != "" {
			return widget.EmptyBox()
		}
		return widget.RichText(r.linked(mdStyle{r: r}, p.dest).span("🖼 " + label)).Size(mdBodySize)
	}
	var img *ggui.StateValue[Image]
	if p.svg != "" {
		img = r.host.SVG(p.svg)
	} else {
		img = r.host.Image(p.dest)
	}
	if img == nil {
		return fallback()
	}
	return ggui.View(img, func(v Image) ggui.Widget {
		switch {
		case v.Loading:
			return widget.Box(ui.Spinner()).Pad(8)
		case !v.Ready():
			return fallback()
		}
		pic := fit(v, ggui.Sz(p.width, p.height), label)
		if opener, ok := r.host.(interface{ OpenImage(string, string, Image) }); ok && p.link == "" {
			return r.withImageMenu(widget.Tap(surface.Widget(pic), func(ggui.UI) { opener.OpenImage(p.dest, label, v) }).Cursor(ggui.CursorShapePointer), p.dest, label, v)
		}
		return surface.Widget(pic)
	})
}

// withImageMenu gives w, the picture v, the context menu its host has for it.
func (r *mdRenderer) withImageMenu(w ggui.Widget, dest, label string, v Image) ggui.Widget {
	host, ok := r.host.(ImageMenuHost)
	if !ok {
		return w
	}
	return ui.ContextMenuFunc(w, func() []ui.MenuEntry { return host.ImageMenu(dest, label, v) }).Name(label)
}

// fit is the picture v at its own size, or want's, no wider than the page.
func fit(v Image, want ggui.Size, alt string) *fitImage {
	return &fitImage{media: v, size: v.Size, want: want, alt: alt}
}

// ImageOfAnim wraps a decoded GIF/WebP Animation as a page/chat Image.
func ImageOfAnim(anim *imganim.Animation) Image {
	if anim == nil || len(anim.Frames) == 0 {
		return Image{}
	}
	return Image{
		Anim: anim,
		Size: ggui.Sz(float64(anim.Natural.X), float64(anim.Natural.Y)),
	}
}

// largeImageTexture is the side past which an image gets its own unmanaged GPU
// texture rather than being packed into ggfx's shared managed atlas (matching
// termview.largeTexture), preventing large chat/doc pictures from pinning
// 4096x4096 atlas pages.
const largeImageTexture = 512

func newTextureFromImage(img image.Image) *ggfx.Image {
	if b := img.Bounds(); b.Dx() > largeImageTexture || b.Dy() > largeImageTexture {
		return ggfx.NewImageFromImageWithOptions(img, &ggfx.NewImageFromImageOptions{Unmanaged: true})
	}
	return ggfx.NewImageFromImage(img)
}

// ImageOf is a read file as a page's picture: img as it decoded, or else
// the SVG drawn, sized as its view box; none for neither. Drawing an SVG
// is slow, so it is done where the file is read; this, which makes a
// texture, is for the window's goroutine.
func ImageOf(img image.Image, drawn *svgdraw.Picture) Image {
	if img != nil {
		b := img.Bounds()
		return Image{Img: newTextureFromImage(img), Size: ggui.Sz(float64(b.Dx()), float64(b.Dy()))}
	}
	if drawn == nil {
		return Image{}
	}
	if drawn.Doc != nil {
		return Image{SVG: drawn.Doc, Size: drawn.Size, Labels: drawn.Labels, Origin: drawn.Origin}
	}
	return Image{Img: newTextureFromImage(drawn.Pixels), Size: drawn.Size, Labels: drawn.Labels, Origin: drawn.Origin}
}

// RenderMedia renders v (static image, animated SVG, or animated GIF/WebP) at
// explicit dimensions w x h with any extracted SVG labels overlaid.
func RenderMedia(v Image, alt string, w, h float64) ggui.Widget {
	return RenderMediaKeyed(v, alt, w, h, nil)
}

// RenderMediaKeyed is RenderMedia with an optional slot key so retained
// animation state follows the widget across repaints and pan/zoom transforms.
func RenderMediaKeyed(v Image, alt string, w, h float64, key any) ggui.Widget {
	var base ggui.Widget
	switch {
	case v.Anim != nil:
		aw := AnimatedImage(v.Anim).Alt(alt).Size(w, h)
		if key != nil {
			aw = aw.Key(key)
		}
		base = aw.Widget()
	case v.SVG != nil:
		sw := widget.SVG(v.SVG).Alt(alt).Size(w, h).Key(cmp.Or[any](key, v.SVG))
		base = sw
	case v.Img != nil:
		base = widget.Image(v.Img).Alt(alt).Size(w, h)
	default:
		return widget.EmptyBox()
	}
	if len(v.Labels) > 0 {
		labels := &svgdraw.Labels{
			Texts:  v.Labels,
			Origin: v.Origin,
			Scale:  w / max(v.Size.W, 1),
		}
		return widget.Stack(base).Over(surface.Widget(labels))
	}
	return base
}

// FitMedia renders v at its natural size, scaling down proportionally to fit
// the available layout constraints while preserving aspect ratio.
func FitMedia(v Image, alt string) ggui.Widget {
	return surface.Widget(&fitImage{media: v, size: v.Size, alt: alt})
}

// fitImage draws an image at its own size, or the one asked for, the
// other side following its shape, and no wider than there is room for.
type fitImage struct {
	media      Image
	size, want ggui.Size
	alt        string
	child      ggui.Widget
}

func (f *fitImage) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w, h := f.size.W, f.size.H
	switch {
	case f.want.W > 0 && f.want.H > 0:
		w, h = f.want.W, f.want.H
	case f.want.W > 0:
		w, h = f.want.W, h*f.want.W/max(w, 1)
	case f.want.H > 0:
		w, h = w*f.want.H/max(h, 1), f.want.H
	}
	if c.MaxW > 0 && !math.IsInf(c.MaxW, 1) && w > c.MaxW {
		w, h = c.MaxW, h*c.MaxW/w
	}
	if c.MaxH > 0 && !math.IsInf(c.MaxH, 1) && h > c.MaxH {
		w, h = w*c.MaxH/h, c.MaxH
	}
	f.child = RenderMedia(f.media, f.alt, w, h)
	return ggui.MeasureWidget(f.child, ggui.Loose(ggui.Sz(w, h)), env)
}

func (f *fitImage) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(f.child, r)
}
