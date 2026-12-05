package gui

import (
	"context"
	"image"

	"github.com/ironpark/ggui/widget"
	xdraw "golang.org/x/image/draw"
)

// A softened background image is a copy of it blurred where it is decoded,
// off the UI thread, and kept by the image cache as any image is: one
// texture however many sessions show it, at any size of theirs, let go
// with the last of them. Nothing is blurred as the window paints.
//
// The copy is small, softSide on its larger side, since a blur leaves
// nothing a larger one would show, and softRadius is in its pixels: the
// blur is a part of the picture, about what sixteen logical pixels are of
// one a thousand wide, so a session shows the same picture at any size. A
// tile keeps its own size, which it is drawn at, so softTileRadius is in
// the logical pixels it is shown in.
const (
	softSide       = 320
	softRadius     = 4
	softTileRadius = 15
)

// softImage is the softened copy of the image at path: the tile of it, to
// be repeated, or the whole picture. The cache keys an image by its source
// alone, so the copies have sources of their own, which no path is.
func softImage(path string, tile bool) *widget.AsyncImageWidget {
	src, side := "soft\x00"+path, softSide
	if tile {
		src, side = "soft tile\x00"+path, backdropMaxSize
	}
	return widget.AsyncImage(src).MaxSize(side).Loader(func(ctx context.Context, _ string) (image.Image, error) {
		img, err := widget.LoadImage(ctx, path)
		if err != nil {
			return nil, err
		}
		return soften(img, tile), nil
	})
}

// soften returns img blurred. A tile is no larger than a background is
// drawn from and blurred round its edges, so that its copies still meet
// without a seam; a picture is made small and holds its edge, so that one
// with no transparency has none at its rim.
func soften(img image.Image, tile bool) *image.RGBA {
	side, radius := softSide, softRadius
	if tile {
		side, radius = backdropMaxSize, softTileRadius
	}
	px := fitted(img, side)
	blur(px, radius, tile)
	return px
}

// within is a w×h image's size made to fit a square of side, keeping its
// shape, as the image cache's MaxSize makes it: never larger than it is.
func within(w, h, side int) (int, int) {
	switch {
	case w <= side && h <= side:
		return w, h
	case w >= h:
		return side, max(h*side/w, 1)
	}
	return max(w*side/h, 1), side
}

// fitted is a copy of img no larger than side on its larger side, as
// premultiplied pixels from the origin.
func fitted(img image.Image, side int) *image.RGBA {
	b := img.Bounds()
	w, h := within(b.Dx(), b.Dy(), side)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if w == b.Dx() && h == b.Dy() {
		xdraw.Draw(dst, dst.Bounds(), img, b.Min, xdraw.Src)
		return dst
	}
	// The smooth scaler reads every pixel of its source, so a far larger
	// one is brought near first by the one that reads only what it writes.
	if b.Dx() > 4*w && b.Dy() > 4*h {
		mid := image.NewRGBA(image.Rect(0, 0, 2*w, 2*h))
		xdraw.ApproxBiLinear.Scale(mid, mid.Bounds(), img, b, xdraw.Src, nil)
		img, b = mid, mid.Bounds()
	}
	xdraw.BiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
	return dst
}

// blur blurs px in place by three box blurs of radius pixels along each
// axis, which together come close to a Gaussian of about 1.1 times radius
// at a cost that does not grow with it. Past an edge the image wraps round
// to its other side, or repeats the pixel at the edge. The pixels are
// premultiplied, so a transparent one lends no colour.
func blur(px *image.RGBA, radius int, wrap bool) {
	w, h := px.Rect.Dx(), px.Rect.Dy()
	if w == 0 || h == 0 || radius <= 0 {
		return
	}
	line := make([]uint8, 4*max(w, h))
	for range 3 {
		for y := range h {
			boxLine(px.Pix[y*px.Stride:], 4, w, radius, wrap, line)
		}
		for x := range w {
			boxLine(px.Pix[4*x:], px.Stride, h, radius, wrap, line)
		}
	}
}

// boxLine replaces each of the n pixels of p, stride bytes apart, with the
// mean of those within radius of it along the line, through tmp.
func boxLine(p []uint8, stride, n, radius int, wrap bool, tmp []uint8) {
	at := func(i int) int { // where pixel i is, for one past either end
		if !wrap {
			return min(max(i, 0), n-1) * stride
		}
		if i %= n; i < 0 {
			i += n
		}
		return i * stride
	}
	var sum [4]int
	for i := -radius; i <= radius; i++ {
		for c, v := range p[at(i):][:4] {
			sum[c] += int(v)
		}
	}
	size := 2*radius + 1
	for i := range n {
		in, out := p[at(i+radius+1):][:4], p[at(i-radius):][:4]
		for c := range sum {
			tmp[4*i+c] = uint8((sum[c] + size/2) / size)
			sum[c] += int(in[c]) - int(out[c])
		}
	}
	for i := range n {
		copy(p[i*stride:][:4], tmp[4*i:])
	}
}
