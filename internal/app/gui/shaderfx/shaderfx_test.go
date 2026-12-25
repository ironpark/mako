package shaderfx

import (
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

func TestBuiltinPresetsAndSampleCompile(t *testing.T) {
	presets := BuiltinPresets()
	if len(presets) < 45 {
		t.Fatalf("expected >= 45 presets (including 44 tron-terminal ports), got %d", len(presets))
	}
	for _, p := range presets {
		t.Run(p.ID, func(t *testing.T) {
			s, meta, err := CompileWGSL(p.Source)
			if err != nil {
				t.Fatalf("preset %q failed to compile: %v", p.ID, err)
			}
			defer s.Dispose()
			if p.Name == "" || p.Category == "" {
				t.Errorf("preset %q missing Name or Category", p.ID)
			}
			if p.ID == "cursor_glow" || p.ID == "cursor_trail" || p.ID == "cursor_sweep" || p.ID == "ripple_cursor" {
				if !meta.UsesCursor {
					t.Errorf("preset %q should report UsesCursor=true", p.ID)
				}
			}
			if p.ID == "afterglow" && !meta.UsesPrevious {
				t.Errorf("preset %q should report UsesPrevious=true", p.ID)
			}
		})
	}
	t.Run("sample_custom", func(t *testing.T) {
		s, meta, err := CompileWGSL(SampleCustomShader)
		if err != nil {
			t.Fatalf("SampleCustomShader failed to compile: %v", err)
		}
		defer s.Dispose()
		if !meta.Animated || !meta.Spatial {
			t.Errorf("SampleCustomShader meta = %+v, want Animated=true Spatial=true", meta)
		}
	})
}

func TestCatalogReloadCustomAndErrorReporting(t *testing.T) {
	dir := t.TempDir()
	cat := NewCatalog(func() (string, error) { return dir, nil })

	// 1. Save valid custom shader with Mako prelude.
	id, path, err := cat.SaveCustom("neon glow", SampleCustomShader)
	if err != nil {
		t.Fatalf("SaveCustom: %v", err)
	}
	if id != CustomPrefix+"neon-glow.wgsl" {
		t.Fatalf("id = %q, want %q", id, CustomPrefix+"neon-glow.wgsl")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("saved file missing: %v", err)
	}
	e, ok := cat.EntryByID(id)
	if !ok || e.CompileErr != "" {
		t.Fatalf("custom entry = %+v (ok=%v), want clean compile", e, ok)
	}

	// 2. Save a raw ggfx shader that defines its own @group(1) uniform block.
	rawSrc := `
struct Uniforms { strength: f32, }
@group(1) @binding(0) var<uniform> u: Uniforms;
fn fragment(v: Vertex) -> vec4f {
	return src0_at(v.src_pos);
}
`
	rawID, _, err := cat.SaveCustom("raw_pass", rawSrc)
	if err != nil {
		t.Fatalf("SaveCustom raw: %v", err)
	}
	rawEntry, ok := cat.EntryByID(rawID)
	if !ok || rawEntry.CompileErr != "" || !rawEntry.Meta.RawUniforms {
		t.Fatalf("raw entry = %+v (ok=%v), want RawUniforms=true and clean compile", rawEntry, ok)
	}

	// 3. Write a broken WGSL file and reload: error must be captured without panicking.
	badPath := filepath.Join(dir, "broken.wgsl")
	if err := os.WriteFile(badPath, []byte(`fn fragment(v: Vertex) -> vec4f { return broken_ident; }`), 0o600); err != nil {
		t.Fatal(err)
	}
	cat.Reload()
	badEntry, ok := cat.EntryByID(CustomPrefix + "broken.wgsl")
	if !ok || badEntry.CompileErr == "" {
		t.Fatalf("broken entry = %+v (ok=%v), want non-empty CompileErr", badEntry, ok)
	}
}

func TestCursorTrackerMotionWindow(t *testing.T) {
	tr := NewCursorTracker()
	t0 := time.Unix(100, 0)
	tr.Update(CursorInfo{Visible: true, Rect: ggui.Rct(ggui.Pt(10, 20), ggui.Sz(8, 16)), Color: color.RGBA{R: 255, G: 255, B: 255, A: 255}}, t0)
	if snap := tr.Snapshot(); snap.Animating(t0) {
		t.Fatalf("initial cursor placement should not start trail animation: %+v", snap)
	}

	t1 := t0.Add(time.Second)
	tr.Update(CursorInfo{Visible: true, Rect: ggui.Rct(ggui.Pt(90, 20), ggui.Sz(8, 16)), Color: color.RGBA{R: 0, G: 255, B: 128, A: 255}}, t1)
	snap := tr.Snapshot()
	if !snap.Animating(t1.Add(50 * time.Millisecond)) {
		t.Fatalf("expected Animating=true right after cursor move: %+v", snap)
	}
	if snap.Animating(t1.Add(CursorTrailWindow + time.Millisecond)) {
		t.Fatalf("expected Animating=false after CursorTrailWindow: %+v", snap)
	}
	if snap.Previous.Origin.X != 10 || snap.Current.Origin.X != 90 {
		t.Fatalf("unexpected previous/current cursor rects: prev=%+v cur=%+v", snap.Previous, snap.Current)
	}
}

func TestApplyChainedShadersPreservesInputAndRenders(t *testing.T) {
	cat := NewCatalog(nil)
	cfg := ggui.State(guiprefs.SurfaceShaders{
		Enabled: true,
		Passes: []guiprefs.ShaderPass{
			{Shader: "crt", Enabled: true, Intensity: 0.7, Animate: true},
			{Shader: "bloom", Enabled: true, Intensity: 0.5, Animate: false},
			{Shader: "cursor_trail", Enabled: true, Intensity: 0.8, Animate: true},
		},
	})
	ver := ggui.State(0)
	tracker := NewCursorTracker()
	tracker.Update(CursorInfo{Visible: true, Rect: ggui.Rct(ggui.Pt(20, 20), ggui.Sz(8, 16)), Color: color.RGBA{R: 255, G: 255, B: 255, A: 255}}, time.Now())
	tracker.Update(CursorInfo{Visible: true, Rect: ggui.Rct(ggui.Pt(120, 20), ggui.Sz(8, 16)), Color: color.RGBA{R: 255, G: 255, B: 255, A: 255}}, time.Now())

	tapped := false
	child := widget.Tap(widget.Box(widget.Text("hello shader")).Fill(color.RGBA{R: 30, G: 30, B: 40, A: 255}), func(ggui.UI) {
		tapped = true
	})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return Apply(cat, cfg, ver, tracker, child)
	}, ggui.Sz(320, 200))
	defer p.Close()

	p.Draw(ggfx.NewImage(320, 200))
	p.Click(ggui.Pt(40, 20))
	if !tapped {
		t.Fatal("pointer click did not reach child through chained shader layers")
	}
}

func TestAfterglowPreviousFrameAndTronBlurShadersRender(t *testing.T) {
	cat := NewCatalog(nil)
	cfg := ggui.State(guiprefs.SurfaceShaders{
		Enabled: true,
		Passes: []guiprefs.ShaderPass{
			{Shader: "afterglow", Enabled: true, Intensity: 0.9, Animate: true},
			{Shader: "bloom", Enabled: true, Intensity: 0.7, Animate: false},
			{Shader: "in_game_crt", Enabled: true, Intensity: 0.6, Animate: true},
			{Shader: "cursor_sweep", Enabled: true, Intensity: 0.8, Animate: true},
		},
	})
	tracker := NewCursorTracker()
	now := time.Now()
	tracker.Update(CursorInfo{
		Visible: true, Focused: true,
		Rect: ggui.Rct(ggui.Pt(10, 20), ggui.Sz(8, 16)), CellSize: ggui.Sz(8, 16),
		Color: color.RGBA{R: 255, G: 255, B: 255, A: 255},
	}, now)
	tracker.Update(CursorInfo{
		Visible: true, Focused: true,
		Rect: ggui.Rct(ggui.Pt(90, 20), ggui.Sz(8, 16)), CellSize: ggui.Sz(8, 16),
		Color: color.RGBA{R: 255, G: 255, B: 255, A: 255},
	}, now.Add(16*time.Millisecond))

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return Apply(cat, cfg, ggui.State(0), tracker,
			widget.Box(widget.Text("tron compat")).Fill(color.RGBA{R: 20, G: 22, B: 28, A: 255}))
	}, ggui.Sz(320, 200))
	defer p.Close()

	// Draw two frames so previous(uv) exercises both frame 1 (no previous) and frame 2 (with previous).
	p.Draw(ggfx.NewImage(320, 200))
	p.Draw(ggfx.NewImage(320, 200))
}

func FuzzParseMetadata(f *testing.F) {
	f.Add(SampleCustomShader)
	f.Add(`// @name Test
// @animated false
// @spatial true
fn fragment(v: Vertex) -> vec4f { return src0_at(v.src_pos); }`)
	f.Add(`@group(1) @binding(0) var<uniform> u: vec4f;`)
	f.Add(``)
	f.Fuzz(func(t *testing.T, src string) {
		md := ParseMetadata(src)
		wrapped := WrapSource(src)
		if md.RawUniforms && wrapped != src {
			t.Fatalf("RawUniforms=true must not wrap source")
		}
		if !md.RawUniforms && md.TronCompat && !strings.Contains(wrapped, "struct TronUniforms") {
			t.Fatalf("expected TronUniforms prelude in wrapped tron shader")
		}
		if !md.RawUniforms && !md.TronCompat && !strings.Contains(wrapped, "struct MakoUniforms") {
			t.Fatalf("expected MakoUniforms prelude in wrapped source")
		}
	})
}

// A frame painted in part, whose damage lies away from the shaded surface,
// leaves ggui's Layer without an offscreen image: the chain must not then
// run a pass that reads and writes the same image (a ggfx panic).
func TestApplyPartialPaintAwayFromSurface(t *testing.T) {
	cat := NewCatalog(nil)
	cfg := ggui.State(guiprefs.SurfaceShaders{
		Enabled: true,
		Passes: []guiprefs.ShaderPass{
			{Shader: "bloom", Enabled: true, Intensity: 0.5},
			{Shader: "vignette", Enabled: true, Intensity: 0.5},
		},
	})
	shaded := Apply(cat, cfg, ggui.State(0), nil,
		widget.Box(widget.Text("shaded")).Fill(color.RGBA{R: 30, G: 30, B: 40, A: 255}))

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Padding(shaded, 300, 0, 0, 0)
	}, ggui.Sz(320, 400))
	defer p.Close()

	win := ggfx.NewImage(320, 400)
	p.Draw(win)
	// Only the top corner, far beyond damage reach of the shaded box.
	p.Draw(win.SubImage(image.Rect(0, 0, 74, 73)).(*ggfx.Image))
}

// A pass covers the whole image it draws into, so that image must be the
// surface alone: ggui's Layer reaches past it, and what a pass drew there
// showed over the widgets around, as a terminal's stars over its tabs.
func TestApplyKeepsToItsSurface(t *testing.T) {
	cfg := ggui.State(guiprefs.SurfaceShaders{
		Enabled: true,
		Passes:  []guiprefs.ShaderPass{{Shader: "starfield_dark", Enabled: true, Intensity: 1}},
	})
	var drawn image.Rectangle
	child := surface.Widget(&paintSpy{paint: func(c *ggui.Canvas) { drawn = c.Image.Bounds() }})
	shaded := Apply(NewCatalog(nil), cfg, ggui.State(0), nil, child)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Padding(shaded, 100, 60, 80, 70)
	}, ggui.Sz(320, 400))
	defer p.Close()

	p.Draw(ggfx.NewImage(320, 400))
	if want := image.Rect(70, 100, 260, 320); drawn != want {
		t.Fatalf("the passes draw over %v, want the surface alone, %v", drawn, want)
	}
}

// paintSpy fills the place it is given and tells of each paint.
type paintSpy struct{ paint func(c *ggui.Canvas) }

func (s *paintSpy) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size { return c.Max() }
func (s *paintSpy) Paint(c *ggui.Canvas, _ ggui.Rect)               { s.paint(c) }
