package gui

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/kolesa-team/go-webp/v2/encoder"
	"github.com/kolesa-team/go-webp/v2/webp"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

func testAnimatedGIFBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{255, 0, 0, 255},
		color.RGBA{0, 0, 255, 255},
	}
	makeFrame := func(idx uint8) *image.Paletted {
		f := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for i := range f.Pix {
			f.Pix[i] = idx
		}
		return f
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{
		Config:    image.Config{Width: w, Height: h, ColorModel: pal},
		Image:     []*image.Paletted{makeFrame(0), makeFrame(1)},
		Delay:     []int{5, 5},
		LoopCount: 0,
	}); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func testAnimatedWebPBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	putLE24 := func(b []byte, v uint32) {
		b[0], b[1], b[2] = byte(v), byte(v>>8), byte(v>>16)
	}
	appendChunk := func(dst *bytes.Buffer, tag string, payload []byte) {
		dst.WriteString(tag)
		var sz [4]byte
		binary.LittleEndian.PutUint32(sz[:], uint32(len(payload)))
		dst.Write(sz[:])
		dst.Write(payload)
		if len(payload)&1 == 1 {
			dst.WriteByte(0)
		}
	}
	encodeFrame := func(c color.NRGBA) []byte {
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				img.SetNRGBA(x, y, c)
			}
		}
		opts, err := encoder.NewLosslessEncoderOptions(encoder.PresetDefault, 4)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := webp.Encode(&b, img, opts); err != nil {
			t.Fatal(err)
		}
		raw := b.Bytes()
		var out bytes.Buffer
		pos := 12
		for pos+8 <= len(raw) {
			tag := string(raw[pos : pos+4])
			sz := int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
			end := pos + 8 + sz
			padded := pos + 8 + ((sz + 1) &^ 1)
			if end > len(raw) {
				break
			}
			if tag == "ALPH" || tag == "VP8 " || tag == "VP8L" {
				appendChunk(&out, tag, raw[pos+8:end])
			}
			pos = padded
		}
		return out.Bytes()
	}

	var body bytes.Buffer
	body.WriteString("WEBP")
	var vp8x [10]byte
	vp8x[0] = 0x02 | 0x10
	putLE24(vp8x[4:7], uint32(w-1))
	putLE24(vp8x[7:10], uint32(h-1))
	appendChunk(&body, "VP8X", vp8x[:])
	var anim [6]byte
	appendChunk(&body, "ANIM", anim[:])

	colors := []color.NRGBA{
		{R: 220, G: 40, B: 40, A: 255},
		{R: 40, G: 220, B: 40, A: 255},
	}
	for _, c := range colors {
		var anmf bytes.Buffer
		var hdr [16]byte
		putLE24(hdr[6:9], uint32(w-1))
		putLE24(hdr[9:12], uint32(h-1))
		putLE24(hdr[12:15], 60)
		hdr[15] = 0x02
		anmf.Write(hdr[:])
		anmf.Write(encodeFrame(c))
		appendChunk(&body, "ANMF", anmf.Bytes())
	}

	var out bytes.Buffer
	out.WriteString("RIFF")
	var total [4]byte
	binary.LittleEndian.PutUint32(total[:], uint32(body.Len()))
	out.Write(total[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func testAnimatedSVGBytes() []byte {
	return []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 60">
		<circle cx="20" cy="30" r="12" fill="#ff5500">
			<animate attributeName="cx" values="20;100;20" dur="1s" repeatCount="indefinite"/>
		</circle>
	</svg>`)
}

func TestAnimatedMediaInChatAndImageViewer(t *testing.T) {
	m, _, posted := linkedTestModel(t)
	dir := t.TempDir()
	gifPath := filepath.Join(dir, "clip.gif")
	webpPath := filepath.Join(dir, "clip.webp")
	svgPath := filepath.Join(dir, "clip.svg")
	if err := os.WriteFile(gifPath, testAnimatedGIFBytes(t, 64, 48), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(webpPath, testAnimatedWebPBytes(t, 64, 48), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svgPath, testAnimatedSVGBytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// imageRefs recognizes GIF, WebP, and SVG paths in chat messages.
	refs := imageRefs("check clip.gif clip.webp clip.svg", dir)
	if len(refs) != 3 {
		t.Fatalf("imageRefs=%v want 3 paths", refs)
	}

	cases := []struct {
		name  string
		path  string
		isSVG bool
	}{
		{"clip.gif", gifPath, false},
		{"clip.webp", webpPath, false},
		{"clip.svg", svgPath, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := ggui.ProbeBuilder(func() ggui.Widget {
				return widget.Column(chatImage(m, "", tc.path, false), imageViewer(m))
			}, ggui.Sz(720, 560))
			defer p.Close()
			p.Frame()
			runPosted(t, posted)
			p.Frame()

			pic, ok := p.Semantics().Find(ggui.RoleImage, tc.name)
			if !ok {
				t.Fatalf("missing thumbnail semantics for %s", tc.name)
			}
			p.Click(pic.Rect.Center())
			p.Frame()

			v := signal.Peek(m.files.Viewer)
			if v == nil {
				t.Fatalf("viewer did not open for %s", tc.name)
			}
			media := signal.Peek(v.media)
			if tc.isSVG {
				if media.SVG == nil {
					t.Fatalf("expected live SVG in viewer for %s", tc.name)
				}
			} else {
				if media.Anim == nil || len(media.Anim.Frames) != 2 {
					t.Fatalf("expected 2-frame Anim in viewer for %s, got %+v", tc.name, media)
				}
			}

			p.Advance(80 * time.Millisecond)
			p.Frame()
			p.Tap(T("Zoom in"))
			p.Frame()
			if signal.Peek(v.zoom) != 1.25 {
				t.Fatalf("zoom=%v want 1.25", signal.Peek(v.zoom))
			}
			p.Tap(T("Reset zoom"))
			p.Frame()
			if signal.Peek(v.zoom) != 1 {
				t.Fatalf("reset zoom=%v want 1", signal.Peek(v.zoom))
			}
			p.Type(ggui.Mods{}, ggui.KeyEscape)
			p.Frame()
			if signal.Peek(m.files.Viewer) != nil {
				t.Fatalf("Escape did not close viewer for %s", tc.name)
			}
		})
	}
}

func TestAnimatedFilesPreviewAndMarkdown(t *testing.T) {
	m, _, posted := linkedTestModel(t)
	dir := t.TempDir()
	webpPath := filepath.Join(dir, "loop.webp")
	svgPath := filepath.Join(dir, "pulse.svg")
	if err := os.WriteFile(webpPath, testAnimatedWebPBytes(t, 48, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svgPath, testAnimatedSVGBytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Files preview pane loads animated WebP and opens animated imageViewer on tap.
	m.openPreview(fileItem{Key: dirKey("", webpPath), Node: "", Path: webpPath, Name: "loop.webp"})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(widget.Expanded(previewPane(m)), imageViewer(m))
	}, ggui.Sz(640, 480))
	defer p.Close()
	p.Frame()
	runPosted(t, posted)
	p.Frame()

	pv := signal.Peek(m.files.Preview)
	if pv.Anim == nil || pv.Anim.Natural != image.Pt(48, 32) {
		t.Fatalf("preview did not load animated webp: %+v", pv)
	}
	p.Advance(70 * time.Millisecond)
	p.Frame()

	// 1b. Files preview pane also loads animated SVG and renders live SVG media.
	m.openPreview(fileItem{Key: dirKey("", svgPath), Node: "", Path: svgPath, Name: "pulse.svg"})
	p.Frame()
	runPosted(t, posted)
	p.Frame()
	if spv := signal.Peek(m.files.Preview); spv.Media.SVG == nil || !spv.Media.Ready() {
		t.Fatalf("preview did not load animated svg: %+v", spv)
	}
	p.Advance(70 * time.Millisecond)
	p.Frame()

	// 2. Markdown inline rendering of animated WebP + animated SMIL SVG.
	host := pageHost{m: m, doc: docInfo{Path: filepath.Join(dir, "README.md")}}
	wState := host.Image("loop.webp")
	sState := host.Image("pulse.svg")
	if wState == nil || sState == nil {
		t.Fatalf("host.Image returned nil: webp=%v svg=%v", wState, sState)
	}
	pm := ggui.ProbeBuilder(func() ggui.Widget {
		return mdview.Column(host, "![w](loop.webp)\n\n![s](pulse.svg)")
	}, ggui.Sz(600, 400))
	defer pm.Close()
	pm.Frame()
	runPosted(t, posted)
	runPosted(t, posted)
	pm.Frame()
	if got := signal.Peek(wState); got.Anim == nil || !got.Ready() {
		t.Fatalf("markdown webp did not load as Anim: %+v", got)
	}
	if got := signal.Peek(sState); got.SVG == nil || !got.Ready() {
		t.Fatalf("markdown svg did not load as animated SVG: %+v", got)
	}
	pm.Advance(100 * time.Millisecond)
	pm.Frame()
}
