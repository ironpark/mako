package gui

import (
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

func TestChatImageDialogZoom(t *testing.T) {
	m, _, posted := linkedTestModel(t)
	path := filepath.Join(t.TempDir(), "shot.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, image.NewRGBA(image.Rect(0, 0, 1000, 800))); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	signal.Set(m.files.Preview, filePreview{fileItem: fileItem{Key: "other"}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Column(chatImage(m, "", path, false), imageViewer(m)) }, ggui.Sz(720, 560))
	defer p.Close()
	p.SetReducedMotion(true)
	p.Frame()
	runPosted(t, posted)
	p.Frame()
	pic, ok := p.Semantics().Find(ggui.RoleImage, "shot.png")
	if !ok {
		t.Fatal("missing thumbnail")
	}
	p.Click(pic.Rect.Center())
	p.Frame()
	v := signal.Peek(m.files.Viewer)
	if v == nil || signal.Peek(m.files.Preview).Key != "other" {
		t.Fatal("thumbnail did not open independently of Files")
	}
	if thumb := signal.Peek(v.image); thumb == nil || thumb.Bounds().Dx() >= 1000 {
		t.Fatal("expected immediate thumbnail")
	}
	runPosted(t, posted)
	p.Frame()
	if full := signal.Peek(v.image); full == nil || full.Bounds().Dx() != 1000 {
		t.Fatal("expected full resolution")
	}
	if v.rect.Size.W < 400 || v.rect.Size.H < 300 {
		t.Fatalf("bad viewport: %v", v.rect)
	}
	p.Tap(T("Zoom in"))
	p.Frame()
	if signal.Peek(v.zoom) != 1.25 {
		t.Fatal("zoom button")
	}
	center := v.rect.Center()
	p.Scroll(center.Add(ggui.Pt(30, 20)), ggui.Pt(0, 2))
	p.Frame()
	if signal.Peek(v.zoom) <= 1.25 || v.pan.X >= 0 {
		t.Fatalf("wheel zoom: %v %v", signal.Peek(v.zoom), v.pan)
	}
	p.Press(center)
	p.Move(center.Add(ggui.Pt(120, 80)))
	p.Release(center.Add(ggui.Pt(120, 80)))
	p.Frame()
	if v.pan.X <= 0 {
		t.Fatalf("drag: %v", v.pan)
	}
	before := v.pan
	p.ScrollPixels(center, ggui.Pt(-20, -15), ggui.Mods{})
	p.Frame()
	if v.pan == before {
		t.Fatal("trackpad scroll did not move the zoomed image")
	}
	p.Press(center)
	p.Move(center.Add(ggui.Pt(60, 20)))
	p.Release(center)
	p.Click(center)
	p.Frame()
	if signal.Peek(v.zoom) == 1 {
		t.Fatal("drag followed by a single click reset zoom")
	}
	p.Click(center)
	p.Frame()
	if signal.Peek(v.zoom) != 1 || v.pan != (ggui.Point{}) {
		t.Fatal("double click should reset zoom and pan")
	}
	p.Tap(T("Zoom out"))
	tap := func() { p.TouchDown(center); p.TouchUp(center); p.Frame() }
	tap()
	p.Advance(doubleTap + 1)
	tap()
	if signal.Peek(v.zoom) == 1 {
		t.Fatal("two slow taps reset zoom")
	}
	tap()
	if signal.Peek(v.zoom) != 1 {
		t.Fatal("double tap did not reset zoom")
	}
	p.Tap(T("Zoom in"))
	p.Tap(T("Reset zoom"))
	p.Frame()
	if signal.Peek(v.zoom) != 1 || v.pan != (ggui.Point{}) {
		t.Fatal("reset")
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	p.Frame()
	if signal.Peek(m.files.Viewer) != nil {
		t.Fatal("Escape did not close viewer")
	}
}
