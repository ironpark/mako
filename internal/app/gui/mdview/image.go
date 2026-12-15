package mdview

import (
	"cmp"
	"image"
	"path"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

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
	Img     *ggfx.Image // nil for one that could not be read
	Size    ggui.Size
	// Labels are an SVG's text, set over Img; Origin is its view box's
	// corner, which they are placed from.
	Labels []svgdraw.Text
	Origin ggui.Point
	// Err is why there is no Img, where the host says; a diagram shows it
	// under its code.
	Err string
}

// image shows the picture p as the host has it: a spinner while it
// comes, its link where it cannot be read.
func (r *mdRenderer) image(p mdPicture) ggui.Widget {
	label := cmp.Or(p.alt, path.Base(p.dest))
	fallback := func() ggui.Widget {
		return widget.RichText(r.linked(mdStyle{r: r}, p.dest).span("🖼 " + label)).Size(mdBodySize)
	}
	img := r.host.Image(p.dest)
	if img == nil {
		return fallback()
	}
	return ggui.View(img, func(v Image) ggui.Widget {
		switch {
		case v.Loading:
			return widget.Box(ui.Spinner()).Pad(8)
		case v.Img == nil:
			return fallback()
		}
		pic := fit(v, ggui.Sz(p.width, p.height), label)
		if opener, ok := r.host.(interface{ OpenImage(string, string, Image) }); ok && p.link == "" {
			return widget.Tap(surface.Widget(pic), func(ggui.UI) { opener.OpenImage(p.dest, label, v) }).Cursor(ggui.CursorShapePointer)
		}
		return surface.Widget(pic)
	})
}

// fit is the picture v at its own size, or want's, no wider than the page.
func fit(v Image, want ggui.Size, alt string) *fitImage {
	f := &fitImage{img: v.Img, size: v.Size, want: want, alt: alt}
	if len(v.Labels) > 0 {
		f.labels = &svgdraw.Labels{Texts: v.Labels, Origin: v.Origin}
	}
	return f
}

// ImageOf is a read file as a page's picture: img as it decoded, or else
// the SVG drawn, sized as its view box; none for neither. Drawing an SVG
// is slow, so it is done where the file is read; this, which makes a
// texture, is for the window's goroutine.
func ImageOf(img image.Image, drawn *svgdraw.Picture) Image {
	if img != nil {
		b := img.Bounds()
		return Image{Img: ggfx.NewImageFromImage(img), Size: ggui.Sz(float64(b.Dx()), float64(b.Dy()))}
	}
	if drawn == nil {
		return Image{}
	}
	return Image{Img: ggfx.NewImageFromImage(drawn.Pixels), Size: drawn.Size, Labels: drawn.Labels, Origin: drawn.Origin}
}

// fitImage draws an image at its own size, or the one asked for, the
// other side following its shape, and no wider than there is room for.
type fitImage struct {
	img        *ggfx.Image
	size, want ggui.Size
	alt        string
	child      ggui.Widget
	labels     *svgdraw.Labels // an SVG's text, set over it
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
	if c.MaxW > 0 && w > c.MaxW {
		w, h = c.MaxW, h*c.MaxW/w
	}
	f.child = widget.Image(f.img).Alt(f.alt).Size(w, h)
	if f.labels != nil {
		f.labels.Scale = w / max(f.size.W, 1)
		f.child = widget.Stack(f.child).Over(surface.Widget(f.labels))
	}
	return ggui.MeasureWidget(f.child, ggui.Loose(ggui.Sz(w, h)), env)
}

func (f *fitImage) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(f.child, r)
}
