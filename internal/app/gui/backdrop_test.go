package gui

import (
	"image"
	"image/color"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestBackdropPlacesAsACSSBackgroundDoes(t *testing.T) {
	window := ggui.Rct(ggui.Pt(0, 0), ggui.Sz(400, 200))
	image := ggui.Sz(100, 100)
	at := func(x, y, w, h float64) ggui.Rect { return ggui.Rct(ggui.Pt(x, y), ggui.Sz(w, h)) }
	for _, tc := range []struct {
		name string
		b    backdrop
		want ggui.Rect
	}{
		{"cover fills the room, centred", backdrop{}, at(0, -100, 400, 400)},
		{"cover from the top", backdrop{Position: "top"}, at(0, 0, 400, 400)},
		{"contain fits inside, to the right", backdrop{Fit: "contain", Position: "right"}, at(200, 0, 200, 200)},
		{"fill stretches", backdrop{Fit: "fill"}, window},
		{"repeat starts at the natural size", backdrop{Fit: "repeat", Position: "top-left"}, at(0, 0, 100, 100)},
		{"a width alone keeps the shape", backdrop{Width: 50, Position: "bottom-right"}, at(350, 150, 50, 50)},
		{"margins shrink the room", backdrop{Fit: "fill", MarginX: 10, MarginY: 20}, at(10, 20, 380, 160)},
		{"margins move a corner image in", backdrop{Width: 40, Height: 20, Position: "bottom-left", MarginX: 16, MarginY: 8}, at(16, 172, 40, 20)},
	} {
		b := tc.b.normalized()
		if got := b.place(image, b.room(window)); got != tc.want {
			t.Errorf("%s: placed at %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBackdropTilesCoverTheRoomFromTheirPosition(t *testing.T) {
	room := ggui.Rct(ggui.Pt(0, 0), ggui.Sz(250, 100))
	// The tile in the centre: the grid runs out from it both ways.
	got := slices.Collect(tiles(ggui.Rct(ggui.Pt(75, 0), ggui.Sz(100, 100)), room))
	if len(got) != 3 || got[0].Origin.X != -25 || got[2].Origin.X != 175 {
		t.Fatalf("tiles = %v, want three from x=-25", got)
	}
	// A tiny tile over a large room is drawn larger rather than thousands of times.
	if n := len(slices.Collect(tiles(ggui.Rct(ggui.Pt(0, 0), ggui.Sz(1, 1)), ggui.Rct(ggui.Pt(0, 0), ggui.Sz(3000, 2000))))); n > maxTiles*2 {
		t.Fatalf("%d tiles, want about %d at most", n, maxTiles)
	}
}

func TestBackdropSettingsDefaultAndBound(t *testing.T) {
	b := backdrop{Fit: "zoom", Position: "middle", Width: -5, MarginX: 1e9}.normalized()
	if b.Fit != "cover" || b.Position != "center" || b.Width != 0 || b.MarginX != maxBackdropLength {
		t.Fatalf("normalized = %+v", b)
	}
	for _, p := range backdropPositions {
		if backdropPositionLabels[p] == "" {
			t.Errorf("position %q has no label", p)
		}
	}
	for _, f := range backdropFits {
		if backdropFitLabels[f] == "" {
			t.Errorf("fit %q has no label", f)
		}
	}
}

// The softened copy of an image comes through the image cache as the
// image does, and lands where the image would: a picture in its shape,
// however small the copy, and a tile at the image's own size.
func TestASoftenedBackdropIsPlacedAsTheImageIs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "background.png")
	if err := writeGradient(path, color.RGBA{R: 0xff, A: 0xff}, color.RGBA{B: 0xff, A: 0xff}); err != nil {
		t.Fatal(err)
	}
	room := ggui.Rct(ggui.Pt(0, 0), ggui.Sz(400, 300))
	placed := func(img *widget.AsyncImageWidget, b backdrop) ggui.Rect {
		t.Helper()
		layer := &backdropImage{img: img.Fit(ggui.FitFill), b: b.normalized(), scale: 1}
		p := ggui.NewProbe(surface.Widget(layer), room.Size)
		defer p.Close()
		if !p.WaitFor(func() bool { p.Frame(); return img.Status() == ggui.Ready }, 5*time.Second) {
			t.Fatalf("the image did not load: %v", img.Err())
		}
		p.Frame()
		return layer.b.place(layer.natural, layer.b.room(room))
	}
	sharp := func() *widget.AsyncImageWidget { return widget.AsyncImage(path).MaxSize(backdropMaxSize) }
	for _, b := range []backdrop{{}, {Fit: "contain", Position: "left"}, {Width: 90, Position: "bottom-right"}, {Fit: "repeat", Position: "top-left"}} {
		want, got := placed(sharp(), b), placed(softImage(path, b.Fit == "repeat"), b)
		if got != want {
			t.Errorf("%+v: softened it is placed at %v, the image at %v", b, got, want)
		}
	}
}

// Transparent image pixels and margins expose the window's own clear color.
func TestWindowBackdropSurfaceFollowsTheme(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	path := filepath.Join(t.TempDir(), "transparent.png")
	if err := writePNG(path, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.WindowBackdrop = backdrop{Image: path, Opacity: 0.55, MarginX: 100}.normalized()
		return p
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(800, 600))
	defer p.Close()
	for _, pal := range []skin.Palette{skin.Dark, skin.Light} {
		signal.Set(m.appearance, windowAppearance{theme: skin.Theme(pal), scale: 1})
		p.Frame()
		if got := color.RGBAModel.Convert(p.SurfaceEnv().Background()); got != pal.Surface0 {
			t.Errorf("%s window background = %v, want %v", pal.Name, got, pal.Surface0)
		}
	}
}

func TestBackdropOverlayControls(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	path := filepath.Join(t.TempDir(), "image.png")
	if err := writeGradient(path, color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}); err != nil {
		t.Fatal(err)
	}
	signal.Update(m.Prefs, func(p prefs) prefs { p.SessionBackdrop.Image = path; return p })
	p := ggui.ProbeBuilder(func() ggui.Widget { return backdropPlacement(m, sessionBackdrop) }, ggui.Sz(550, 420))
	defer p.Close()
	p.Frame()
	click := func(label string) {
		t.Helper()
		n, ok := p.Find(label)
		if !ok {
			t.Fatalf("missing %s in %s", label, p.Semantics().String())
		}
		p.Click(n.Center())
		p.Settle(time.Second)
	}
	click(T("Image overlay"))
	p.Resize(ggui.Sz(390, 580))
	p.Frame()
	click(T("Blend mode"))
	click(T("Multiply"))
	got := signal.Peek(m.Prefs)
	if !got.SessionBackdrop.Overlay.Enabled || got.SessionBackdrop.Overlay.Mode != "multiply" || got.WindowBackdrop.Overlay.Enabled {
		t.Fatalf("wrong overlay %+v", got.SessionBackdrop)
	}
	if err := savePrefs(got); err != nil {
		t.Fatal(err)
	}
	if restored := loadPrefs(); restored.SessionBackdrop != got.SessionBackdrop {
		t.Fatalf("reload got %+v", restored.SessionBackdrop)
	}
	click(T("Reset"))
	want := defaultBackdrop()
	want.Image = path
	if b := signal.Peek(m.Prefs).SessionBackdrop; b != want {
		t.Fatalf("reset got %+v", b)
	}
}

func TestBackdropOverlayKeepsInput(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	path := filepath.Join(t.TempDir(), "overlay.png")
	if err := writeGradient(path, color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}); err != nil {
		t.Fatal(err)
	}
	var clicks int
	p := ggui.ProbeBuilder(func() ggui.Widget {
		button := ui.Button("Behind image", func(ggui.UI) { clicks++ })
		return backdropped(m, windowBackdrop, widget.Center(button), ggui.Const(false))
	}, ggui.Sz(320, 200))
	defer p.Close()
	p.Frame()
	for i, mode := range backdropModes {
		signal.Update(m.Prefs, func(p prefs) prefs {
			p.WindowBackdrop = backdrop{Image: path, Opacity: 1, Overlay: backdropOverlay{Enabled: true, Mode: mode}}.normalized()
			return p
		})
		p.Frame()
		btn, ok := p.Find("Behind image")
		if !ok {
			t.Fatalf("%s obscured button semantics", mode)
		}
		p.Click(btn.Center())
		p.Settle(time.Second)
		if clicks != i+1 {
			t.Fatalf("%s intercepted the click", mode)
		}
	}
}

func TestBackdropBlendShaderCompiles(t *testing.T) {
	overlayShader()
	overlayTexShader()
}

func TestBackdropDirectOverlayDrawsWithSingleOrZeroLayers(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	path := filepath.Join(t.TempDir(), "overlay.png")
	if err := writeGradient(path, color.RGBA{R: 255, G: 80, B: 40, A: 255}, color.RGBA{R: 40, G: 80, B: 255, A: 255}); err != nil {
		t.Fatal(err)
	}
	for _, fit := range []string{"cover", "contain", "fill", "repeat"} {
		for _, mode := range []string{"normal", "multiply", "screen", "overlay", "soft-light", "darken", "lighten", "difference"} {
			signal.Update(m.Prefs, func(p prefs) prefs {
				p.WindowBackdrop = backdrop{
					Image:   path,
					Opacity: 0.45,
					Fit:     fit,
					MarginX: 8,
					MarginY: 6,
					Overlay: backdropOverlay{Enabled: true, Mode: mode},
				}.normalized()
				return p
			})
			p := ggui.ProbeBuilder(func() ggui.Widget {
				return backdropped(m, windowBackdrop, widget.EmptyBox().Fill(skin.Surface0), ggui.Const(false))
			}, ggui.Sz(120, 90))
			if !p.WaitFor(func() bool {
				p.Frame()
				st := loadBackdropTexture(path, false, fit == "repeat", m.post)
				return signal.Peek(st).done
			}, 5*time.Second) {
				p.Close()
				t.Fatalf("fit=%s mode=%s: backdrop texture did not load", fit, mode)
			}
			p.Frame()
			p.Close()
		}
	}
}

func TestBackdropHardwareBlendZeroLayersAndPixelParity(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	path := filepath.Join(t.TempDir(), "overlay.png")
	if err := writeGradient(path, color.RGBA{R: 220, G: 90, B: 40, A: 200}, color.RGBA{R: 30, G: 110, B: 230, A: 255}); err != nil {
		t.Fatal(err)
	}

	// Verify normal, multiply, and screen allocate 0 offscreen layers, while
	// shader-only blend modes (e.g. overlay, difference) use 1 clipped layer.
	img := ggfx.NewImage(120, 90)
	defer img.Deallocate()
	for _, fit := range []string{"cover", "contain", "fill", "repeat"} {
		for _, tc := range []struct {
			mode       string
			wantLayers int
		}{
			{"normal", 0},
			{"multiply", 0},
			{"screen", 0},
			{"overlay", 1},
			{"difference", 1},
		} {
			signal.Update(m.Prefs, func(p prefs) prefs {
				p.WindowBackdrop = backdrop{
					Image:   path,
					Opacity: 0.6,
					Fit:     fit,
					MarginX: 8,
					MarginY: 6,
					Overlay: backdropOverlay{Enabled: true, Mode: tc.mode},
				}.normalized()
				return p
			})
			p := ggui.ProbeBuilder(func() ggui.Widget {
				return backdropped(m, windowBackdrop, widget.EmptyBox().Fill(skin.Surface0), ggui.Const(false))
			}, ggui.Sz(120, 90))
			if !p.WaitFor(func() bool {
				p.Frame()
				st := loadBackdropTexture(path, false, fit == "repeat", m.post)
				return signal.Peek(st).done
			}, 5*time.Second) {
				p.Close()
				t.Fatalf("fit=%s mode=%s: backdrop texture did not load", fit, tc.mode)
			}
			p.Draw(img)
			if got := p.Layers(); got != tc.wantLayers {
				p.Close()
				t.Fatalf("fit=%s mode=%s: used %d offscreen layers, want %d", fit, tc.mode, got, tc.wantLayers)
			}
			p.Close()
		}
	}

	// Verify algebraic equivalence of the fixed-function hardware blend equations
	// (backdropBlendMultiply, backdropBlendScreen) against overlayTexSource +
	// Layer(Fade: 1-opacity) across opaque/semi-transparent inputs and opacities.
	evalFactor := func(f ggfx.BlendFactor, src, dst [4]float64, ch int) float64 {
		switch f {
		case ggfx.BlendFactorZero:
			return 0
		case ggfx.BlendFactorOne:
			return 1
		case ggfx.BlendFactorSourceColor:
			return src[ch]
		case ggfx.BlendFactorOneMinusSourceColor:
			return 1 - src[ch]
		case ggfx.BlendFactorSourceAlpha:
			return src[3]
		case ggfx.BlendFactorOneMinusSourceAlpha:
			return 1 - src[3]
		case ggfx.BlendFactorDestinationColor:
			return dst[ch]
		case ggfx.BlendFactorOneMinusDestinationColor:
			return 1 - dst[ch]
		default:
			t.Fatalf("unexpected blend factor %v", f)
			return 0
		}
	}
	evalHW := func(b ggfx.Blend, src, dst [4]float64) [4]float64 {
		var out [4]float64
		for ch := range 3 {
			out[ch] = evalFactor(b.BlendFactorSourceRGB, src, dst, ch)*src[ch] +
				evalFactor(b.BlendFactorDestinationRGB, src, dst, ch)*dst[ch]
		}
		out[3] = evalFactor(b.BlendFactorSourceAlpha, src, dst, 3)*src[3] +
			evalFactor(b.BlendFactorDestinationAlpha, src, dst, 3)*dst[3]
		return out
	}
	evalShader := func(mode int, src, dst [4]float64, opacity float64) [4]float64 {
		// Mirror overlayTexSource + Layer(Fade: 1-opacity) source-over.
		var r [4]float64
		if src[3] == 0 || dst[3] == 0 {
			r = src
		} else {
			for ch := range 3 {
				bv, sv := dst[ch]/dst[3], src[ch]/src[3]
				var bl float64
				if mode == 1 {
					bl = bv * sv
				} else {
					bl = bv + sv - bv*sv
				}
				r[ch] = ((1-dst[3])*sv + dst[3]*bl) * src[3]
			}
			r[3] = src[3]
		}
		for ch := range 4 {
			r[ch] *= opacity
		}
		var out [4]float64
		for ch := range 4 {
			out[ch] = r[ch] + (1-r[3])*dst[ch]
		}
		return out
	}

	for _, modeIdx := range []int{1, 2} {
		blend, ok := overlayHardwareBlend(modeIdx)
		if !ok {
			t.Fatalf("mode %d expected hardware blend", modeIdx)
		}
		baseAlphas := []float64{1.0}
		if modeIdx == 2 { // screen is exact even over semi-transparent/clear destinations
			baseAlphas = []float64{0.0, 0.35, 1.0}
		}
		for _, ba := range baseAlphas {
			dst := [4]float64{0.28 * ba, 0.53 * ba, 0.77 * ba, ba}
			for _, sa := range []float64{0.0, 0.4, 1.0} {
				src := [4]float64{0.86 * sa, 0.35 * sa, 0.16 * sa, sa}
				for _, opacity := range []float64{0.0, 0.25, 0.6, 1.0} {
					scaledSrc := [4]float64{src[0] * opacity, src[1] * opacity, src[2] * opacity, src[3] * opacity}
					got := evalHW(blend, scaledSrc, dst)
					want := evalShader(modeIdx, src, dst, opacity)
					for ch := range 4 {
						if diff := got[ch] - want[ch]; diff > 1e-12 || diff < -1e-12 {
							t.Fatalf("mode=%s ba=%v sa=%v op=%v ch=%d: hw=%.6f want=%.6f",
								backdropModes[modeIdx], ba, sa, opacity, ch, got[ch], want[ch])
						}
					}
				}
			}
		}
	}
}
