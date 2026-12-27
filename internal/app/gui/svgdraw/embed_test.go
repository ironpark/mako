package svgdraw

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"testing"

	xdraw "golang.org/x/image/draw"
)

// gradient is an image no two parts of which look the same.
func gradient(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 255 / w), G: uint8(y * 255 / h), B: uint8((x ^ y) * 16), A: uint8(255 - x*100/w)})
		}
	}
	return img
}

// An image is drawn as a Kernel's Scale draws all of it, whichever part of
// it shows and whichever way each side of it is scaled.
func TestAnEmbedIsDrawnAsScaledWhole(t *testing.T) {
	src := gradient(40, 30)
	sub := src.SubImage(image.Rect(7, 5, 33, 28)) // whose corner is not 0, 0
	for _, r := range []image.Rectangle{
		image.Rect(0, 0, 40, 30),          // as it is
		image.Rect(10, 10, 74, 58),        // enlarged
		image.Rect(10, 10, 25, 21),        // shrunk
		image.Rect(10, 10, 80, 20),        // enlarged across, shrunk down
		image.Rect(-20, 10, 130, 20),      // the same, off both ends
		image.Rect(30, -50, 40, 170),      // and the other way
		image.Rect(-1500, -700, 1000, 90), // most of it off the corner
		image.Rect(90, 90, 108, 105),      // shrunk, partly off
		image.Rect(-60, 20, 0, 40),        // beside it
		image.Rect(20, 20, 20, 40),        // of no width
	} {
		for _, src := range []image.Image{src, sub} {
			got := image.NewRGBA(image.Rect(0, 0, 100, 100))
			xdraw.Draw(got, got.Rect, image.NewUniform(color.RGBA{B: 90, A: 255}), image.Point{}, xdraw.Src)
			want := image.NewRGBA(got.Rect)
			copy(want.Pix, got.Pix)
			drawScaled(got, r, src)
			xdraw.CatmullRom.Scale(want, r, src, src.Bounds(), xdraw.Over, nil)
			for i := range got.Pix {
				if d := int(got.Pix[i]) - int(want.Pix[i]); d < -3 || d > 3 {
					t.Errorf("%v of %v: at %d, %d drawn %v, want %v", src.Bounds(), r, i/4%100, i/400, got.Pix[i&^3:i&^3+4], want.Pix[i&^3:i&^3+4])
					break
				}
			}
		}
	}
}

// An embed lands where its SVG says, at the scale the SVG is drawn at: Scale,
// or less for one too large for that.
func TestAnEmbedLandsWhereItsSVGSays(t *testing.T) {
	var b bytes.Buffer
	red := image.NewRGBA(image.Rect(0, 0, 8, 8))
	xdraw.Draw(red, red.Rect, image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, xdraw.Src)
	if err := png.Encode(&b, red); err != nil {
		t.Fatal(err)
	}
	inner := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10" fill="#f00"/></svg>`
	for _, href := range []string{
		"image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes()),
		"image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(inner)),
	} {
		for _, c := range []struct{ box, pixels, slack int }{
			{100, 100 * Scale, 0},
			{4000, 4096, 1}, // where its edges fall within a pixel
		} {
			// From its corner at 1/2, 1/4 of the box, a fifth of it wide and
			// high, the view box starting at -box, box.
			n := c.box
			p, ok := Draw(fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="%d %d %d %d"><image x="%d" y="%d" width="%d" height="%d" href="data:%s"/></svg>`,
				-n, n, n, n, -n+n/2, n+n/4, n/5, n/5, href))
			if !ok || p.Pixels.Rect != image.Rect(0, 0, c.pixels, c.pixels) {
				t.Fatalf("box %d: drawn %v, %v", n, ok, p.Pixels.Rect)
			}
			got := image.Rectangle{}
			for y := range c.pixels {
				for x := range c.pixels {
					if p.Pixels.RGBAAt(x, y).A > 127 {
						got = got.Union(image.Rect(x, y, x+1, y+1))
					}
				}
			}
			px := func(percent int) int { return (c.pixels*percent + 50) / 100 }
			if want := image.Rect(px(50), px(25), px(70), px(45)); !got.In(want.Inset(-c.slack)) || !want.Inset(c.slack).In(got) {
				t.Errorf("box %d, %.13s: drawn at %v, want %v", n, href, got, want)
			}
		}
	}
}

// An embed made far larger than the SVG shows takes memory for what shows.
func TestAnEmbedTakesMemoryForWhatShows(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, gradient(8, 16)); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(b.Bytes())
	for _, size := range []string{`width="1000000" height="10"`, `width="10" height="1000000"`, `width="8000000" height="8000000"`} {
		svg := fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><image preserveAspectRatio="none" %s href="data:image/png;base64,%s"/></svg>`, size, data)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		p, ok := Draw(svg)
		runtime.ReadMemStats(&after)
		if !ok || p.Pixels.RGBAAt(5, 5).A == 0 {
			t.Errorf("%s: not drawn", size)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 8<<20 {
			t.Errorf("%s: %d MB allocated for 20 by 20 pixels", size, n>>20)
		}
	}
}

// A view box thinner than a pixel is drawn within the budget too, though its
// area says it is small.
func TestAThinSVGIsDrawnWithinTheBudget(t *testing.T) {
	for _, box := range []string{"100000000 0.000001", "0.000001 100000000"} {
		p, ok := Draw(fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %s"><rect width="1" height="1"/></svg>`, box))
		if !ok {
			t.Errorf("%s: not drawn", box)
			continue
		}
		if b := p.Pixels.Bounds(); b.Dx()*b.Dy() > maxPixels {
			t.Errorf("%s: drawn with %v", box, b)
		}
	}
}

// BenchmarkEmbed draws a picture at twice its size, as a dense screen does,
// all of it showing and a quarter of it.
func BenchmarkEmbed(b *testing.B) {
	src := image.NewRGBA(image.Rect(0, 0, 400, 300))
	xdraw.Draw(src, src.Rect, gradient(400, 300), image.Point{}, xdraw.Src)
	for name, px := range map[string]*image.RGBA{
		"whole":   image.NewRGBA(image.Rect(0, 0, 800, 600)),
		"quarter": image.NewRGBA(image.Rect(0, 0, 400, 300)),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				drawScaled(px, image.Rect(0, 0, 800, 600), src)
			}
		})
	}
}
