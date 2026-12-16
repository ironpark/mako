package gui

import (
	"image"
	"image/color"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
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
		want, got := placed(sharp(), b), placed(backdropTexture(path, true, b.Fit == "repeat", ggui.Const(backdropOverlay{Enabled: true, Mode: "screen", Color: "#aa2266", Strength: 0.5})), b)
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

func TestBackdropOverlayBlendsStraightChannels(t *testing.T) {
	// The same blue tint over an opaque and a half-transparent pixel.
	for _, tc := range []struct {
		mode string
		want color.RGBA
	}{
		{"normal", color.RGBA{0, 0, 255, 255}},
		{"multiply", color.RGBA{0, 0, 32, 255}},
		{"screen", color.RGBA{128, 64, 255, 255}},
		{"overlay", color.RGBA{1, 0, 64, 255}},
		{"soft-light", color.RGBA{64, 16, 88, 255}},
		{"darken", color.RGBA{0, 0, 32, 255}},
		{"lighten", color.RGBA{128, 64, 255, 255}},
		{"difference", color.RGBA{128, 64, 223, 255}},
	} {
		px := image.NewRGBA(image.Rect(0, 0, 3, 1))
		px.SetRGBA(0, 0, color.RGBA{128, 64, 32, 255})
		px.SetRGBA(1, 0, color.RGBA{64, 32, 16, 128})
		o := backdropOverlay{Enabled: true, Color: "#0000ff", Mode: tc.mode, Strength: 1}
		o.apply(px)
		if got := px.RGBAAt(0, 0); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.mode, got, tc.want)
		}
		if got := px.RGBAAt(1, 0); got.A != 128 || got.R > 128 || got.G > 128 || got.B > 128 {
			t.Errorf("%s invalid premultiplied colour %v", tc.mode, got)
		}
		if got := px.RGBAAt(2, 0); got != (color.RGBA{}) {
			t.Errorf("%s made transparent pixels visible", tc.mode)
		}
	}
}

func TestBackdropOverlayStrength(t *testing.T) {
	px := image.NewRGBA(image.Rect(0, 0, 1, 1))
	original := color.RGBA{128, 0, 0, 128}
	px.SetRGBA(0, 0, original)
	o := backdropOverlay{Mode: "normal", Color: "#0000ff", Strength: 0.5}
	o.apply(px)
	if px.RGBAAt(0, 0) != original {
		t.Fatal("disabled overlay changed the image")
	}
	o.Enabled = true
	o.apply(px)
	if got := px.RGBAAt(0, 0); got != (color.RGBA{64, 0, 64, 128}) {
		t.Fatalf("half strength on translucent red: %v", got)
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
	click(T("Colour overlay"))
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
