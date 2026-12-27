package svgdraw

import (
	"bytes"
	"image"
	"image/color"
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/svgx"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/math/f64"

	"github.com/ironpark/mako/internal/app/gui/imganim"
)

// Scale is how many pixels an SVG is drawn with for each of its own, to
// stay sharp on a dense screen.
const Scale = 2

// Options configures how an SVG is adapted to the host's color scheme.
type Options struct {
	// Dark evaluates CSS @media (prefers-color-scheme: dark|light) rules
	// in dark mode when true, or light mode when false.
	Dark bool
	// CurrentColor resolves SVG currentColor references at the document root
	// (defaults to black when nil).
	CurrentColor color.Color
}

// Picture is an SVG drawn: its pixels, at Scale; the size of its view
// box, which they are Scale times of; its live svgx.Document when animated
// without raster embeds; and its text, to be set over them from the view
// box's corner, Origin.
type Picture struct {
	Pixels *image.RGBA
	Doc    *svgx.Document
	Size   ggui.Size
	Labels []Text
	Origin ggui.Point
}

// maxPixels bounds the pixels an SVG, or an image it holds, is drawn
// with: 64 MB as RGBA.
const maxPixels = 4096 * 4096

// Draw draws an SVG at Scale, sized as its view box, reporting false for
// one that cannot be drawn.
func Draw(data []byte) (pic Picture, ok bool) {
	return DrawWithOptions(data, Options{})
}

// DrawWithOptions draws an SVG at Scale with color-scheme and currentColor
// adaptation, reporting false for one that cannot be drawn.
func DrawWithOptions(data []byte, opts Options) (pic Picture, ok bool) {
	// An SVG is drawn off the window's goroutine, where a panic in a
	// parser or a rasterizer would take the window down with it.
	defer func() {
		if recover() != nil {
			pic, ok = Picture{}, false
		}
	}()
	cleaned, labels, embeds, err := cleanWithOptions(data, opts)
	if err != nil {
		return Picture{}, false
	}
	doc, px, x, y, w, h, s, ok := raster(cleaned, func(float64) float64 { return Scale }, opts)
	if !ok {
		return Picture{}, false
	}
	for _, e := range embeds {
		drawEmbed(px, e, x, y, s, opts)
	}
	var liveDoc *svgx.Document
	if doc.Animated() && len(embeds) == 0 {
		liveDoc = doc
	}
	return Picture{Pixels: px, Doc: liveDoc, Size: ggui.Sz(w, h), Labels: labels, Origin: ggui.Pt(x, y)}, true
}

// raster draws a cleaned SVG from its view box's corner at the scale k
// gives for the box's width, with the box x, y, w, h, in the SVG's own
// units; false for an SVG that does not parse, or whose box is empty or
// too large. One that would take more than maxPixels at that scale is
// drawn at a smaller one, as it is shown at its box's size either way; s is
// the scale it was drawn at.
func raster(cleaned []byte, k func(w float64) float64, opts Options) (doc *svgx.Document, px *image.RGBA, x, y, w, h, s float64, ok bool) {
	doc, err := svgx.Parse(bytes.NewReader(cleaned))
	if err != nil {
		return nil, nil, 0, 0, 0, 0, 0, false
	}
	vb := doc.ViewBox()
	x, y, w, h = vb.X, vb.Y, vb.W, vb.H
	if w <= 0 || h <= 0 || math.IsNaN(w+h) || w*h > 4096*4096 {
		return nil, nil, 0, 0, 0, 0, 0, false
	}
	s = k(w)
	if !(s > 0) || math.IsInf(s, 0) {
		return nil, nil, 0, 0, 0, 0, 0, false
	}
	if w*s*h*s > maxPixels {
		s = math.Sqrt(maxPixels / (w * h))
	}
	// A side of less than a pixel takes one, so a thin box is held by its
	// long side.
	s = min(s, maxPixels/max(w, h))
	px = image.NewRGBA(image.Rect(0, 0, int(math.Ceil(w*s)), int(math.Ceil(h*s))))
	var m svgx.Matrix
	m.Translate(-x, -y)
	m.Scale(s, s)
	_ = doc.Draw(px, m, &svgx.DrawOptions{
		Static:       !doc.Animated(),
		CurrentColor: opts.CurrentColor,
	})
	return doc, px, x, y, w, h, s, true
}

// drawEmbed draws an image an SVG holds into px, the SVG drawn from its
// view box's corner x, y at the scale s. An SVG it holds is drawn as an SVG
// is, but without images of its own.
func drawEmbed(px *image.RGBA, e svgEmbed, x, y, s float64, opts Options) {
	var src image.Image
	if e.svg {
		cleaned, _, _, err := cleanWithOptions(e.data, opts)
		if err != nil {
			return
		}
		// Drawn at the size it takes on the page, so it is not scaled twice.
		_, img, _, _, _, _, _, ok := raster(cleaned, func(w float64) float64 { return e.w * e.m.scale() * s / w }, opts)
		if !ok {
			return
		}
		src = img
	} else {
		img, err := DecodeImage(e.data, maxPixels)
		if err != nil {
			return
		}
		src = img
	}
	x0, y0 := e.m.apply(e.x, e.y)
	x1, y1 := e.m.apply(e.x+e.w, e.y+e.h)
	// Placed where its corners land in px, which a transform can throw
	// beyond what a pixel coordinate holds.
	for _, v := range [...]float64{(x0 - x) * s, (y0 - y) * s, (x1 - x) * s, (y1 - y) * s} {
		if math.IsNaN(v) || math.Abs(v) > 1<<24 {
			return
		}
	}
	r := image.Rect(int(math.Round((min(x0, x1)-x)*s)), int(math.Round((min(y0, y1)-y)*s)),
		int(math.Round((max(x0, x1)-x)*s)), int(math.Round((max(y0, y1)-y)*s)))
	drawScaled(px, r, src)
}

// drawScaled draws src over r of px, at a cost of the pixels src has and px
// shows, however far r reaches outside px. A Kernel's Scale takes memory for
// r's width by the image's height, so it shrinks an image first, on the axes
// r is smaller on, and enlarges it only when all of r shows; Transform,
// slower for each pixel, draws only those that show.
func drawScaled(px *image.RGBA, r image.Rectangle, src image.Image) {
	if !r.Overlaps(px.Rect) {
		return
	}
	b := src.Bounds()
	if small := image.Rect(0, 0, min(b.Dx(), r.Dx()), min(b.Dy(), r.Dy())); small.Size() != b.Size() {
		shrunk := image.NewRGBA(small)
		xdraw.CatmullRom.Scale(shrunk, small, src, b, xdraw.Src, nil)
		src, b = shrunk, small
	}
	switch {
	case b.Size() == r.Size():
		xdraw.Draw(px, r, src, b.Min, xdraw.Over)
	case r.In(px.Rect):
		xdraw.CatmullRom.Scale(px, r, src, b, xdraw.Over, nil)
	default:
		kx, ky := float64(r.Dx())/float64(b.Dx()), float64(r.Dy())/float64(b.Dy())
		xdraw.CatmullRom.Transform(px, f64.Aff3{
			kx, 0, float64(r.Min.X) - kx*float64(b.Min.X),
			0, ky, float64(r.Min.Y) - ky*float64(b.Min.Y),
		}, src, b, xdraw.Over, nil)
	}
}

// ImagePixels bounds the pixels of a picture read to be shown: an 8K
// screen's, 128 MB as RGBA.
const ImagePixels = 1 << 25

// DecodeImage decodes the first frame of a picture, refusing one whose header
// says it is larger than max pixels before its pixels are allocated.
func DecodeImage(data []byte, max int) (image.Image, error) {
	return imganim.DecodeFirstFrame(data, max)
}
