package gui

import (
	"image"
	"image/color"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
