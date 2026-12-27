package imganim

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"math"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/kolesa-team/go-webp/v2/encoder"
	"github.com/kolesa-team/go-webp/v2/webp"
)

func putLE24(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
}

func appendRIFFChunk(dst *bytes.Buffer, fourCC string, payload []byte) {
	dst.WriteString(fourCC)
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(payload)))
	dst.Write(sz[:])
	dst.Write(payload)
	if len(payload)&1 == 1 {
		dst.WriteByte(0)
	}
}

// extractWebPImageChunks strips the RIFF/WEBP (and optional VP8X) wrapper from
// a go-webp/v2 encoded still WebP, returning the raw [ALPH] + VP8/VP8L chunks.
func extractWebPImageChunks(t *testing.T, encoded []byte) []byte {
	t.Helper()
	if len(encoded) < 12 || string(encoded[0:4]) != "RIFF" || string(encoded[8:12]) != "WEBP" {
		t.Fatalf("not a valid still webp")
	}
	var out bytes.Buffer
	pos := 12
	for pos+8 <= len(encoded) {
		tag := string(encoded[pos : pos+4])
		sz := int(binary.LittleEndian.Uint32(encoded[pos+4 : pos+8]))
		end := pos + 8 + sz
		padded := pos + 8 + ((sz + 1) &^ 1)
		if end > len(encoded) {
			break
		}
		if tag == "ALPH" || tag == "VP8 " || tag == "VP8L" {
			appendRIFFChunk(&out, tag, encoded[pos+8:end])
		}
		pos = padded
	}
	return out.Bytes()
}

type testAnimWebPFrame struct {
	img       image.Image
	x, y      int
	durMs     int
	noBlend   bool
	disposeBg bool
	lossless  bool
	unknownIn bool // inject unknown sub-chunk before image data inside ANMF
}

func buildTestAnimatedWebP(t *testing.T, w, h, loopCount int, frames []testAnimWebPFrame, withExtraChunks bool) []byte {
	t.Helper()
	var body bytes.Buffer
	body.WriteString("WEBP")

	// VP8X: flags = animation (0x02) | alpha (0x10)
	var vp8x [10]byte
	vp8x[0] = 0x02 | 0x10
	putLE24(vp8x[4:7], uint32(w-1))
	putLE24(vp8x[7:10], uint32(h-1))
	appendRIFFChunk(&body, "VP8X", vp8x[:])

	if withExtraChunks {
		appendRIFFChunk(&body, "ICCP", []byte{1, 2, 3})
	}

	// ANIM: bg color + loopCount
	var anim [6]byte
	binary.LittleEndian.PutUint16(anim[4:6], uint16(loopCount))
	appendRIFFChunk(&body, "ANIM", anim[:])

	for _, f := range frames {
		var encBuf bytes.Buffer
		var opts *encoder.Options
		var err error
		if f.lossless {
			opts, err = encoder.NewLosslessEncoderOptions(encoder.PresetDefault, 4)
		} else {
			opts, err = encoder.NewLossyEncoderOptions(encoder.PresetDefault, 90)
		}
		if err != nil {
			t.Fatalf("encoder options: %v", err)
		}
		if err := webp.Encode(&encBuf, f.img, opts); err != nil {
			t.Fatalf("webp.Encode: %v", err)
		}
		subChunks := extractWebPImageChunks(t, encBuf.Bytes())

		var anmf bytes.Buffer
		var hdr [16]byte
		putLE24(hdr[0:3], uint32(f.x/2))
		putLE24(hdr[3:6], uint32(f.y/2))
		b := f.img.Bounds()
		putLE24(hdr[6:9], uint32(b.Dx()-1))
		putLE24(hdr[9:12], uint32(b.Dy()-1))
		putLE24(hdr[12:15], uint32(f.durMs))
		var flags byte
		if f.noBlend {
			flags |= 0x02
		}
		if f.disposeBg {
			flags |= 0x01
		}
		hdr[15] = flags
		anmf.Write(hdr[:])
		if f.unknownIn {
			appendRIFFChunk(&anmf, "JUNK", []byte{9, 8, 7})
		}
		anmf.Write(subChunks)
		appendRIFFChunk(&body, "ANMF", anmf.Bytes())
	}

	if withExtraChunks {
		appendRIFFChunk(&body, "EXIF", []byte("meta"))
	}

	var out bytes.Buffer
	out.WriteString("RIFF")
	var total [4]byte
	binary.LittleEndian.PutUint32(total[:], uint32(body.Len()))
	out.Write(total[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func solidNRGBA(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func TestAnimatedWebPDecodeAndCompositing(t *testing.T) {
	// Frame 0: 16x16 opaque red (lossless), keep canvas (disposeBg=false)
	// Frame 1: 8x8 at (4,4) 50% green blended (noBlend=false), disposeBg=true
	// Frame 2: 8x8 at (4,4) transparent blue with noBlend=true (lossless), unknown subchunk inside ANMF
	// Frame 3: 16x16 lossy blue, delay <= 10ms normalized to 100ms
	f0 := solidNRGBA(16, 16, color.NRGBA{R: 200, G: 0, B: 0, A: 255})
	f1 := solidNRGBA(8, 8, color.NRGBA{R: 0, G: 200, B: 0, A: 128})
	f2 := solidNRGBA(8, 8, color.NRGBA{R: 0, G: 0, B: 200, A: 128})
	f3 := solidNRGBA(16, 16, color.NRGBA{R: 0, G: 0, B: 240, A: 255})

	raw := buildTestAnimatedWebP(t, 16, 16, 3, []testAnimWebPFrame{
		{img: f0, x: 0, y: 0, durMs: 80, noBlend: true, disposeBg: false, lossless: true},
		{img: f1, x: 4, y: 4, durMs: 120, noBlend: false, disposeBg: true, lossless: true},
		{img: f2, x: 4, y: 4, durMs: 50, noBlend: true, disposeBg: false, lossless: true, unknownIn: true},
		{img: f3, x: 0, y: 0, durMs: 5, noBlend: true, disposeBg: false, lossless: false},
	}, true)

	still, anim, err := Decode(raw, MaxFramePixels, 0, 0)
	if err != nil {
		t.Fatalf("Decode animated webp: %v", err)
	}
	if still != nil || anim == nil {
		t.Fatalf("expected anim, got still=%v anim=%v", still, anim)
	}
	if len(anim.Frames) != 4 {
		t.Fatalf("frames=%d want 4", len(anim.Frames))
	}
	if anim.Passes != 3 {
		t.Fatalf("Passes=%d want 3", anim.Passes)
	}
	if anim.Natural != image.Pt(16, 16) {
		t.Fatalf("Natural=%v want (16,16)", anim.Natural)
	}
	if anim.Delays[0] != 80*time.Millisecond || anim.Delays[1] != 120*time.Millisecond ||
		anim.Delays[2] != 50*time.Millisecond || anim.Delays[3] != 100*time.Millisecond {
		t.Fatalf("Delays=%v unexpected", anim.Delays)
	}

	// Frame 0: red everywhere.
	p0 := anim.Frames[0].RGBAAt(6, 6)
	if p0 != (color.RGBA{R: 200, G: 0, B: 0, A: 255}) {
		t.Fatalf("frame0(6,6)=%v want red", p0)
	}
	// Frame 1: (6,6) blended 50% green over red -> both R and G > 80, A == 255; (0,0) stays red.
	p1c := anim.Frames[1].RGBAAt(6, 6)
	p1o := anim.Frames[1].RGBAAt(0, 0)
	if p1c.R < 80 || p1c.G < 80 || p1c.A != 255 {
		t.Fatalf("frame1(6,6)=%v expected blended red+green", p1c)
	}
	if p1o != (color.RGBA{R: 200, G: 0, B: 0, A: 255}) {
		t.Fatalf("frame1(0,0)=%v expected untouched red", p1o)
	}
	// Frame 2: after frame 1 disposed (4,4)-(12,12) to transparent and frame 2 drew noBlend 50% blue:
	// premultiplied RGBA at (6,6) has R==0, G==0, B~100, A==128; (0,0) stays red.
	p2c := anim.Frames[2].RGBAAt(6, 6)
	if p2c.R != 0 || p2c.G != 0 || p2c.A != 128 || p2c.B < 95 || p2c.B > 105 {
		t.Fatalf("frame2(6,6)=%v expected premultiplied 50%% blue", p2c)
	}
	if anim.Frames[2].RGBAAt(0, 0) != (color.RGBA{R: 200, G: 0, B: 0, A: 255}) {
		t.Fatalf("frame2(0,0)=%v expected red", anim.Frames[2].RGBAAt(0, 0))
	}
	// Frame 3: lossy blue.
	p3 := anim.Frames[3].RGBAAt(8, 8)
	if p3.B < 200 || p3.R > 30 || p3.A != 255 {
		t.Fatalf("frame3(8,8)=%v expected blue", p3)
	}

	// Box scaling preserves Natural while shrinking frame pixels.
	_, scaled, err := Decode(raw, MaxFramePixels, 8, 8)
	if err != nil {
		t.Fatalf("Decode scaled: %v", err)
	}
	if scaled.Natural != image.Pt(16, 16) || scaled.Frames[0].Bounds().Size() != image.Pt(8, 8) {
		t.Fatalf("scaled Natural=%v bounds=%v", scaled.Natural, scaled.Frames[0].Bounds())
	}

	// DecodeFirstFrame returns first frame only without decoding full animation.
	first, err := DecodeFirstFrame(raw, MaxFramePixels)
	if err != nil {
		t.Fatalf("DecodeFirstFrame: %v", err)
	}
	if first.Bounds().Size() != image.Pt(16, 16) {
		t.Fatalf("first bounds=%v want 16x16", first.Bounds())
	}

	// Single-frame animated WebP degrades to still image.
	one := buildTestAnimatedWebP(t, 8, 8, 0, []testAnimWebPFrame{
		{img: solidNRGBA(8, 8, color.NRGBA{R: 10, G: 20, B: 30, A: 255}), durMs: 100, noBlend: true, lossless: true},
	}, false)
	st1, an1, err := Decode(one, MaxFramePixels, 0, 0)
	if err != nil || st1 == nil || an1 != nil {
		t.Fatalf("single-frame animated webp: still=%v anim=%v err=%v", st1, an1, err)
	}
}

// An animated WebP whose frames together are too large to decode shows its
// first frame, as a GIF does: a frame of one color takes a few bytes.
func TestAWebPOfTooManyPixelsShowsItsFirstFrame(t *testing.T) {
	frame := testAnimWebPFrame{img: solidNRGBA(4096, 4096, color.NRGBA{R: 200, A: 255}), durMs: 50, lossless: true}
	one := buildTestAnimatedWebP(t, 4096, 4096, 0, []testAnimWebPFrame{frame}, false)
	i := bytes.Index(one, []byte("ANMF"))
	data := append(one[:i:i], bytes.Repeat(one[i:], 100)...)
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	img, anim, err := Decode(data, MaxFramePixels, 1600, 1600)
	if err != nil {
		t.Fatal(err)
	}
	if anim != nil || img == nil || img.Bounds().Dx() != 4096 {
		t.Fatalf("a WebP of %d KB was decoded to an animation", len(data)>>10)
	}
	if got := color.NRGBAModel.Convert(img.At(9, 9)); got != (color.NRGBA{R: 200, A: 255}) {
		t.Errorf("it shows %v", got)
	}
}

func TestAnimatedGIFDisposalAndLoopCount(t *testing.T) {
	pal := color.Palette{
		color.RGBA{0, 0, 0, 0},     // 0: transparent
		color.RGBA{255, 0, 0, 255}, // 1: red
		color.RGBA{0, 255, 0, 255}, // 2: green
		color.RGBA{0, 0, 255, 255}, // 3: blue
	}
	makePal := func(r image.Rectangle, idx uint8) *image.Paletted {
		p := image.NewPaletted(r, pal)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				p.SetColorIndex(x, y, idx)
			}
		}
		return p
	}
	g := &gif.GIF{
		Config:    image.Config{Width: 8, Height: 8, ColorModel: pal},
		LoopCount: 2, // GIF LoopCount=2 -> 3 total passes
		Image: []*image.Paletted{
			makePal(image.Rect(0, 0, 8, 8), 1), // frame 0: red, keep
			makePal(image.Rect(2, 2, 6, 6), 2), // frame 1: green, DisposalPrevious
			makePal(image.Rect(4, 4, 8, 8), 3), // frame 2: blue, DisposalBackground
			makePal(image.Rect(0, 0, 2, 2), 2), // frame 3: green corner; (5,5) should be transparent after frame 2 disposal
		},
		Delay:    []int{0, 1, 5, 10}, // 0 and 1 -> 100ms; 5 -> 50ms; 10 -> 100ms
		Disposal: []byte{gif.DisposalNone, gif.DisposalPrevious, gif.DisposalBackground, gif.DisposalNone},
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	still, anim, err := Decode(buf.Bytes(), MaxFramePixels, 0, 0)
	if err != nil || still != nil || anim == nil {
		t.Fatalf("Decode GIF: still=%v anim=%v err=%v", still, anim, err)
	}
	if anim.Passes != 3 {
		t.Fatalf("GIF Passes=%d want 3", anim.Passes)
	}
	if anim.Delays[0] != 100*time.Millisecond || anim.Delays[1] != 100*time.Millisecond ||
		anim.Delays[2] != 50*time.Millisecond || anim.Delays[3] != 100*time.Millisecond {
		t.Fatalf("GIF Delays=%v", anim.Delays)
	}
	// Frame 2: DisposalPrevious restored red at (3,3) before drawing blue at (4,4)-(8,8).
	if got := anim.Frames[2].RGBAAt(3, 3); got != (color.RGBA{255, 0, 0, 255}) {
		t.Fatalf("frame2(3,3)=%v want restored red", got)
	}
	// Frame 3: DisposalBackground cleared (4,4)-(8,8) to transparent.
	if got := anim.Frames[3].RGBAAt(5, 5); got != (color.RGBA{0, 0, 0, 0}) {
		t.Fatalf("frame3(5,5)=%v want transparent", got)
	}
}

func TestFrameAtPropertiesHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		n := t.Draw("n", gen.IntRange(1, 32))
		frames := make([]*image.RGBA, n)
		delays := make([]time.Duration, n)
		base := image.NewRGBA(image.Rect(0, 0, 1, 1))
		for i := range n {
			frames[i] = base
			delays[i] = time.Duration(t.Draw("d", gen.IntRange(0, 250))) * time.Millisecond
		}
		passes := t.Draw("passes", gen.IntRange(0, 5))
		anim := NewAnimation(frames, delays, passes, image.Pt(1, 1))

		t.Cover("infinite", 15, passes == 0 && n > 1)
		t.Cover("finite", 25, passes > 0 && n > 1)

		// Verify elapsed=0..Total*6 and extreme overflow values.
		el1 := time.Duration(t.Draw("el1", gen.IntRange[int64](-10, 5000))) * time.Millisecond
		el2 := el1 + time.Duration(t.Draw("dt", gen.IntRange[int64](0, 5000)))*time.Millisecond
		idx1, rem1, fin1 := anim.FrameAt(el1)
		idx2, rem2, fin2 := anim.FrameAt(el2)

		if idx1 < 0 || idx1 >= n || idx2 < 0 || idx2 >= n {
			t.Fatalf("index out of bounds: %d, %d (n=%d)", idx1, idx2, n)
		}
		if fin1 {
			if rem1 != 0 || idx1 != n-1 {
				t.Fatalf("finished frame must return last idx and rem=0, got idx=%d rem=%v", idx1, rem1)
			}
			if !fin2 {
				t.Fatalf("finished animation became unfinished at larger elapsed (%v -> %v)", el1, el2)
			}
		} else {
			if rem1 <= 0 || rem1 > anim.Delays[idx1] {
				t.Fatalf("invalid remaining=%v for delay=%v", rem1, anim.Delays[idx1])
			}
			// Stepping by rem1 from max(0, el1) must advance frame or finish!
			start := max(time.Duration(0), el1)
			nextIdx, _, nextFin := anim.FrameAt(start + rem1)
			if !nextFin && nextIdx != (idx1+1)%n {
				t.Fatalf("stepping by rem=%v from %v landed on idx=%d want %d", rem1, start, nextIdx, (idx1+1)%n)
			}
			if rem1 > time.Millisecond {
				sameIdx, _, sameFin := anim.FrameAt(start + rem1 - time.Nanosecond)
				if sameFin || sameIdx != idx1 {
					t.Fatalf("before rem boundary frame changed early: %d -> %d (fin=%v)", idx1, sameIdx, sameFin)
				}
			}
		}
		// Never overflow on MaxInt64 elapsed.
		maxIdx, _, maxFin := anim.FrameAt(time.Duration(math.MaxInt64))
		if maxIdx < 0 || maxIdx >= n {
			t.Fatalf("MaxInt64 idx=%d out of range", maxIdx)
		}
		if passes > 0 && !maxFin {
			t.Fatalf("finite animation not finished at MaxInt64")
		}
		_ = rem2
	}, homun.WithChecks(300))
}

func TestDecodeUntrustedContainerHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		var data []byte
		switch t.Draw("kind", gen.IntRange(0, 3)) {
		case 0:
			// Synthetic RIFF/WEBP VP8X bomb / malformed chunks.
			var b bytes.Buffer
			b.WriteString("RIFF")
			var sz [4]byte
			binary.LittleEndian.PutUint32(sz[:], t.Draw("riff_sz", gen.UintRange[uint32](0, 1<<20)))
			b.Write(sz[:])
			b.WriteString("WEBP")
			if t.Draw("has_vp8x", gen.Bool()) {
				var vp8x [10]byte
				vp8x[0] = t.Draw("vp8x_flags", gen.Byte())
				putLE24(vp8x[4:7], t.Draw("w", gen.UintRange[uint32](0, 1<<20)))
				putLE24(vp8x[7:10], t.Draw("h", gen.UintRange[uint32](0, 1<<20)))
				appendRIFFChunk(&b, "VP8X", vp8x[:])
			}
			tail := t.Draw("tail", gen.Bytes(0, 128))
			b.Write(tail)
			data = b.Bytes()
		case 1:
			// Synthetic GIF header + random payload.
			prefix := []byte("GIF89a")
			data = append(prefix, t.Draw("gif_body", gen.Bytes(0, 128))...)
		case 2:
			// Completely arbitrary bytes.
			data = t.Draw("raw", gen.Bytes(0, 256))
		default:
			// Truncated valid animated WebP or GIF.
			var buf bytes.Buffer
			buf.WriteString("GIF89a")
			buf.Write([]byte{0xFF, 0x7F, 0xFF, 0x7F, 0x00, 0x00, 0x00}) // 32767x32767 bomb header
			data = buf.Bytes()
		}

		// Must never panic and must obey pixel budget if decode succeeds.
		still, anim, err := Decode(data, 1024*1024, 256, 256)
		if err == nil {
			if still != nil {
				b := still.Bounds()
				if b.Dx()*b.Dy() > 1024*1024 {
					t.Fatalf("still image exceeded pixel budget: %v", b)
				}
			}
			if anim != nil {
				if len(anim.Frames) == 0 || len(anim.Frames) > MaxAnimFrames {
					t.Fatalf("anim frame count out of bounds: %d", len(anim.Frames))
				}
				if anim.ByteSize() > MaxAnimTotalPixels*4+4096 {
					t.Fatalf("anim ByteSize exceeded budget: %d", anim.ByteSize())
				}
			}
		}
		_, _ = DecodeFirstFrame(data, 1024*1024)
	}, homun.WithChecks(250))
}

func FuzzDecodeWebPAndGIFHomun(f *testing.F) {
	f.Add([]byte("RIFF\x18\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00\x0f\x00\x00\x0f\x00\x00"))
	f.Add([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x00\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = Decode(data, 1<<20, 128, 128)
		_, _ = DecodeFirstFrame(data, 1<<20)
	})
}
