package imganim

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"io"
	"slices"
	"testing"
	"time"
)

var testPalette = color.Palette{color.Transparent, color.White, color.Black, color.RGBA{R: 200, A: 255}}

// encodeGIF is a GIF on a w x h canvas of frames at bounds, each of its own
// color, disposed of in every way by turns.
func encodeGIF(tb testing.TB, w, h, loopCount int, bounds ...image.Rectangle) []byte {
	tb.Helper()
	g := &gif.GIF{LoopCount: loopCount, Config: image.Config{Width: w, Height: h, ColorModel: testPalette}}
	for i, b := range bounds {
		img := image.NewPaletted(b, testPalette)
		for j := range img.Pix {
			img.Pix[j] = byte((i + j/3) % len(testPalette))
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 3*i)
		g.Disposal = append(g.Disposal, byte(i%4))
	}
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, g); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

// repeatGIF is data, a GIF of one frame, with that frame n times.
func repeatGIF(tb testing.TB, data []byte, n int) []byte {
	tb.Helper()
	r, err := newGIFReader(data)
	if err != nil {
		tb.Fatal(err)
	}
	f, err := r.next()
	if err != nil {
		tb.Fatal(err)
	}
	return append(append(bytes.Clone(r.head), bytes.Repeat(f.blocks, n)...), 0x3B)
}

// A small GIF whose frames say they are large shows its first frame, as
// decoding them all would take minutes and gigabytes.
func TestAGIFOfTooManyPixelsShowsItsFirstFrame(t *testing.T) {
	canvas := image.Rect(0, 0, 4096, 4096)
	still := encodeGIF(t, 4096, 4096, 0, canvas)
	data := repeatGIF(t, still, 100)
	img, anim, err := Decode(data, MaxFramePixels, 1600, 1600)
	if err != nil {
		t.Fatal(err)
	}
	if anim != nil || img == nil || img.Bounds() != canvas {
		t.Fatalf("a GIF of %d KB was decoded to an animation", len(data)>>10)
	}
	want, _, err := Decode(still, MaxFramePixels, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(img.(*image.RGBA).Pix, want.(*image.RGBA).Pix) {
		t.Error("it does not show its first frame")
	}
}

// Many tiny frames on a large canvas cost the canvas for each one kept.
func TestAGIFOfTinyFramesOnALargeCanvasShowsItsFirstFrame(t *testing.T) {
	data := repeatGIF(t, encodeGIF(t, 8192, 4096, 0, image.Rect(0, 0, 1, 1)), 512)
	if img, anim, err := Decode(data, MaxFramePixels, 100, 100); err != nil || anim != nil || img == nil {
		t.Fatalf("image %v, animation %v, %v", img != nil, anim != nil, err)
	}
}

// A long GIF of a size people do share still plays, in all its frames.
func TestALongGIFPlays(t *testing.T) {
	const n = 400
	data := repeatGIF(t, encodeGIF(t, 320, 200, 0, image.Rect(0, 0, 320, 200)), n)
	_, anim, err := Decode(data, MaxFramePixels, 1600, 1600)
	if err != nil || anim == nil || len(anim.Frames) != n || anim.Total != n*defaultFrameDelay {
		t.Fatalf("not played: %v", err)
	}
	// And one of 1080p, of ten seconds at 30 frames a second, is let through.
	if newAnimBuilder(1920, 1080, 300, 300*1920*1080, 2048, 2048) == nil {
		t.Error("a GIF of 1080p for ten seconds is not played")
	}
}

// Walked a frame at a time, a GIF is read as image/gif reads all of it:
// it takes and refuses the same data, and gives the same frames.
func FuzzGIFReaderMatchesDecodeAll(f *testing.F) {
	full := image.Rect(0, 0, 9, 7)
	f.Add(encodeGIF(f, 9, 7, 0, full))
	f.Add(encodeGIF(f, 9, 7, 3, full, image.Rect(1, 2, 5, 6), image.Rect(8, 6, 9, 7), full, full))
	f.Add(encodeGIF(f, 9, 7, -1, full, image.Rect(2, 2, 4, 4)))
	withText := encodeGIF(f, 9, 7, 0, full)
	f.Add(append(withText[:len(withText)-1:len(withText)-1], "!\xfe\x03abc\x00!\x01\x0c123456789012\x02hi\x00;"...))
	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := gif.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width*cfg.Height > 1<<16 || len(data) > 1<<14 {
			return
		}
		want, wantErr := gif.DecodeAll(bytes.NewReader(data))
		got, loopCount, gotErr := readAllFrames(data)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("read with error %v, image/gif %v", gotErr, wantErr)
		}
		if wantErr != nil {
			return
		}
		if len(got) != len(want.Image) || loopCount != want.LoopCount {
			t.Fatalf("%d frames looped %d, want %d looped %d", len(got), loopCount, len(want.Image), want.LoopCount)
		}
		for i, f := range got {
			img, err := f.decode()
			if err != nil {
				t.Fatal(err)
			}
			p, w := img.(*image.Paletted), want.Image[i]
			if p.Rect != w.Rect || f.bounds != w.Rect || !bytes.Equal(p.Pix, w.Pix) || !equalPalettes(p.Palette, w.Palette) {
				t.Fatalf("frame %d differs", i)
			}
			delay := time.Duration(want.Delay[i]) * 10 * time.Millisecond
			if want.Delay[i] <= 1 {
				delay = defaultFrameDelay
			}
			if f.delay != delay || f.disposal != want.Disposal[i] {
				t.Fatalf("frame %d: delay %v, disposal %d; want %v, %d", i, f.delay, f.disposal, delay, want.Disposal[i])
			}
		}
	})
}

// readAllFrames walks data's frames, which all decode when err is nil.
func readAllFrames(data []byte) (frames []gifFrame, loopCount int, err error) {
	r, err := newGIFReader(data)
	if err != nil {
		return nil, 0, err
	}
	for {
		f, err := r.next()
		if err == io.EOF && len(frames) > 0 {
			return frames, r.loopCount, nil
		}
		if err == nil {
			_, err = f.decode()
		}
		if err != nil {
			return nil, 0, err
		}
		frames = append(frames, f)
	}
}

func equalPalettes(a, b color.Palette) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// BenchmarkDecodeGIF decodes an ordinary animated GIF.
func BenchmarkDecodeGIF(b *testing.B) {
	data := encodeGIF(b, 800, 600, 0, slices.Repeat([]image.Rectangle{image.Rect(0, 0, 800, 600)}, 30)...)
	b.ReportAllocs()
	for b.Loop() {
		if _, anim, err := Decode(data, MaxFramePixels, 480, 360); err != nil || anim == nil {
			b.Fatal(err)
		}
	}
}
