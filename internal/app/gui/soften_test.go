package gui

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

// picture is a w×h image of premultiplied pixels read from data, as far as
// it goes, opaque when asked.
func picture(w, h int, data []byte, opaque bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		px := img.Pix[i : i+4]
		a := uint8(0xff)
		if n := len(data); n > 0 {
			copy(px, data[i%n:])
			a = max(px[0], px[1], px[2], data[(i+3)%n])
		}
		if opaque {
			a = 0xff
		}
		px[3] = a
	}
	return img
}

// turned is img with every pixel moved dx right and dy down, round its
// edges.
func turned(img *image.RGBA, dx, dy int) *image.RGBA {
	b := img.Bounds()
	out := image.NewRGBA(b)
	for y := range b.Dy() {
		for x := range b.Dx() {
			out.SetRGBA((x+dx)%b.Dx(), (y+dy)%b.Dy(), img.RGBAAt(x, y))
		}
	}
	return out
}

func clone(img *image.RGBA) *image.RGBA {
	out := *img
	out.Pix = bytes.Clone(img.Pix)
	return &out
}

// A picture softened under a terminal reaches the edge of its pane: one
// with no transparency must have none there, where a blur that reads
// nothing past the edge fades it into a border.
func TestSofteningHoldsAnOpaquePictureToItsEdge(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 1280, 800))
	for y := range 800 {
		for x := range 1280 {
			src.SetRGBA(x, y, color.RGBA{uint8(x), uint8(y), uint8(x ^ y), 0xff})
		}
	}
	got := soften(src, false)
	if b := got.Bounds(); b.Dx() != softSide || b.Dy() != softSide*800/1280 {
		t.Fatalf("softened to %v, want %d wide in the picture's shape", b, softSide)
	}
	for i := 3; i < len(got.Pix); i += 4 {
		if got.Pix[i] != 0xff {
			t.Fatalf("pixel %d of an opaque picture has alpha %d", i/4, got.Pix[i])
		}
	}
	// The corner is still the corner's colour, not what lies across the
	// picture from it.
	if c := got.RGBAAt(0, 0); c.R > 0x30 || c.G > 0x30 {
		t.Errorf("the top-left corner is %v, want it dark as the picture is there", c)
	}
}

// A softened picture has lost its detail: a checkerboard is one grey.
func TestSofteningTakesTheDetailOut(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 640, 640))
	for y := range 640 {
		for x := range 640 {
			v := uint8(0xff * ((x/8 + y/8) % 2))
			src.SetRGBA(x, y, color.RGBA{v, v, v, 0xff})
		}
	}
	got := soften(src, false)
	for y := range got.Bounds().Dy() {
		for x := range got.Bounds().Dx() {
			// At an edge the squares along it count for more.
			if c := got.RGBAAt(x, y); c.R < 0x50 || c.R > 0xb0 {
				t.Fatalf("pixel %d,%d is %v, want a grey of the squares around it", x, y, c)
			}
		}
	}
}

// A tile is drawn at its own size beside copies of itself, so softening
// keeps the size and blurs round its edges: the copies meet as they did.
func TestSofteningATileKeepsItsSizeAndItsSeam(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 48, 32))
	for x := range 4 { // a mark on the left edge, which shows on the right once blurred
		for y := range 32 {
			src.SetRGBA(x, y, color.RGBA{0xff, 0xff, 0xff, 0xff})
		}
	}
	got := soften(src, true)
	if got.Bounds() != src.Bounds() {
		t.Fatalf("a tile softened to %v, want its own %v", got.Bounds(), src.Bounds())
	}
	if l, r := got.RGBAAt(0, 16), got.RGBAAt(47, 16); l.A == 0 || r.A == 0 || int(l.A)-int(r.A) > 0x30 {
		t.Fatalf("across the seam the tile goes from %v to %v, want the mark blurred over it", r, l)
	}
}

func TestSoftenedSizesAreTheImageCachesOwn(t *testing.T) {
	for _, tc := range []struct{ w, h, side, wantW, wantH int }{
		{640, 400, 320, 320, 200},
		{400, 640, 320, 200, 320},
		{100, 50, 320, 100, 50}, // never enlarged
		{6000, 4000, backdropMaxSize, 3840, 2560},
		{5000, 1, 320, 320, 1}, // a side never goes to nothing
		{320, 320, 320, 320, 320},
	} {
		if w, h := within(tc.w, tc.h, tc.side); w != tc.wantW || h != tc.wantH {
			t.Errorf("%dx%d within %d = %dx%d, want %dx%d", tc.w, tc.h, tc.side, w, h, tc.wantW, tc.wantH)
		}
	}
}

// FuzzBlur holds a blur of any radius, over an image of any shape, to
// what the background relies on: it stays within the image and leaves
// pixels that are still premultiplied; a flat image stays as it was; an
// opaque one stays opaque; and one that wraps is the same blur wherever
// the tile's edge falls.
func FuzzBlur(f *testing.F) {
	f.Add([]byte{0, 0x40, 0x80, 0xff, 0x10}, uint8(7), uint8(5), uint8(3), uint8(2), uint8(1))
	f.Add([]byte{0xff}, uint8(1), uint8(1), uint8(40), uint8(0), uint8(0))
	f.Add([]byte{1, 2, 3}, uint8(3), uint8(64), uint8(200), uint8(1), uint8(63))
	f.Fuzz(func(t *testing.T, data []byte, w, h, radius, dx, dy uint8) {
		if w == 0 || h == 0 {
			return
		}
		width, height := int(w), int(h)
		for _, wrap := range []bool{false, true} {
			src := picture(width, height, data, false)
			got := clone(src)
			blur(got, int(radius), wrap)
			for i := 0; i < len(got.Pix); i += 4 {
				if px := got.Pix[i : i+4]; max(px[0], px[1], px[2]) > px[3] {
					t.Fatalf("wrap=%v: pixel %d is %v, more colour than alpha", wrap, i/4, px)
				}
			}

			flat := image.NewRGBA(image.Rect(0, 0, width, height))
			for i := 0; i < len(flat.Pix); i += 4 {
				copy(flat.Pix[i:i+4], src.Pix[:4])
			}
			same := clone(flat)
			blur(same, int(radius), wrap)
			if !bytes.Equal(same.Pix, flat.Pix) {
				t.Fatalf("wrap=%v: a flat image changed under a blur of %d", wrap, radius)
			}

			solid := picture(width, height, data, true)
			blur(solid, int(radius), wrap)
			for i := 3; i < len(solid.Pix); i += 4 {
				if solid.Pix[i] != 0xff {
					t.Fatalf("wrap=%v: pixel %d of an opaque image has alpha %d", wrap, i/4, solid.Pix[i])
				}
			}
		}
		src := picture(width, height, data, false)
		moved := turned(src, int(dx), int(dy))
		blur(src, int(radius), true)
		blur(moved, int(radius), true)
		if !bytes.Equal(moved.Pix, turned(src, int(dx), int(dy)).Pix) {
			t.Fatalf("a %dx%d tile moved %d,%d round its edges blurs otherwise than where it was", width, height, dx, dy)
		}
	})
}
