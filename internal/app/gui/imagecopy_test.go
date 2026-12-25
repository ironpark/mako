package gui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// probeClipboard is what p copies to, which the system's never is.
func probeClipboard(t *testing.T, p *ggui.Probe) *platform.MemoryClipboard {
	t.Helper()
	var clip *platform.MemoryClipboard
	p.OnFrame(func() { clip, _ = ggui.CurrentClipboard().(*platform.MemoryClipboard) })
	p.Frame()
	if clip == nil {
		t.Fatal("the probe has no clipboard of its own")
	}
	return clip
}

func copiedImage(t *testing.T, p *ggui.Probe, clip *platform.MemoryClipboard) image.Image {
	t.Helper()
	probeUntil(t, p, "an image on the clipboard", func() bool { _, ok := clip.ReadImage(); return ok })
	data, _ := clip.ReadImage()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// An image in the chat is copied whole, not as its thumbnail: from its menu,
// and with the shortcut once it is open.
func TestCopyingAnImageInChat(t *testing.T) {
	m, _, _ := linkedTestModel(t)
	m.toaster = newToaster()
	path := markable(t, "shot.png", 1000, 800)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(chatImages(m, "", []string{path}, nil), imageViewer(m), m.toaster.Widget())
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.SetReducedMotion(true)
	m.post = p.Post
	clip := probeClipboard(t, p)
	var at ggui.Point
	probeUntil(t, p, "the thumbnail", func() bool {
		pic, ok := p.Semantics().Find(ggui.RoleImage, "shot.png")
		at = pic.Rect.Center()
		return ok
	})

	p.ClickButton(at, ggui.MouseButtonRight)
	p.Frame()
	p.Tap(T("Copy image"))
	if b := copiedImage(t, p, clip).Bounds(); b.Dx() != 1000 || b.Dy() != 800 {
		t.Fatalf("the menu copied %v", b)
	}
	p.Frame()

	clip.Write("before")
	p.Click(at)
	probeUntil(t, p, "the image to open", func() bool { return signal.Peek(m.files.Viewer) != nil })
	p.Frame()
	p.Key("cmd+c")
	if b := copiedImage(t, p, clip).Bounds(); b.Dx() != 1000 || b.Dy() != 800 {
		t.Fatalf("the shortcut copied %v", b)
	}
	noted := func() bool { _, ok := p.Semantics().Find(ggui.RoleStatus, T("Image copied")); return ok }
	probeUntil(t, p, "the note of the copy", noted)
	p.Advance(2 * copiedNoteDuration)
	p.Settle(time.Second)
	if noted() {
		t.Fatal("the note of the copy stayed")
	}
}

// A copy has the marks drawn on the image, and while a comment is typed the
// shortcut is the text's.
func TestCopyingAMarkedImage(t *testing.T) {
	e, _ := attachedEditor(t)
	e.m.renderMarks = dotMarks
	clip := probeClipboard(t, e.p)
	e.click(400, 300)
	clip.Write("before")
	e.p.Key("cmd+c")
	e.p.Frame()
	if _, ok := clip.ReadImage(); ok {
		t.Fatal("copied the image while typing on it")
	}
	e.comment("here")
	e.want("a comment", annotate.Comment)
	e.p.Key("cmd+c")
	img := copiedImage(t, e.p, clip)
	if got := color.RGBAModel.Convert(img.At(400, 300)); got != (color.RGBA{0xFF, 0, 0, 0xFF}) {
		t.Fatalf("the mark is %v in the copy", got)
	}
	if got := color.RGBAModel.Convert(img.At(10, 10)); got != (color.RGBA{0x99, 0x99, 0x99, 0xFF}) {
		t.Fatalf("the image is %v in the copy", got)
	}
}

// An SVG is copied as the picture it draws with its text, and an
// image with no file as it shows.
func TestCopyingAnImageDrawn(t *testing.T) {
	m, _, _ := linkedTestModel(t)
	path := filepath.Join(t.TempDir(), "a.svg")
	if err := os.WriteFile(path, []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 60"><rect width="100" height="60" fill="#fff"/><text x="10" y="40">M</text></svg>`), 0o600); err != nil {
		t.Fatal(err)
	}
	var drawn mdview.Image
	m.mediaPixels = func(media mdview.Image) image.Image {
		drawn = media
		return image.NewRGBA(media.Img.Bounds())
	}
	var next func()
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 200))
	defer p.Close()
	m.post = p.Post
	clip := probeClipboard(t, p)
	p.OnFrame(func() {
		if do := next; do != nil {
			next = nil
			do()
		}
	})
	next = func() { m.copyImageFile("", path, nil) }
	p.Frame()
	if b := copiedImage(t, p, clip).Bounds(); b.Dx() != 100*svgdraw.Scale || b.Dy() != 60*svgdraw.Scale {
		t.Fatalf("copied %v", b)
	}
	if len(drawn.Labels) != 1 || drawn.SVG != nil {
		t.Fatalf("copied %+v", drawn)
	}
	clip.Write("before")
	next = func() { m.copyMedia(mdview.ImageOf(image.NewRGBA(image.Rect(0, 0, 7, 5)), nil)) }
	p.Frame()
	if b := copiedImage(t, p, clip).Bounds(); b.Dx() != 7 || b.Dy() != 5 {
		t.Fatalf("copied %v", b)
	}
}

// A picture an agent's reply shows has the menu too, one from the web with
// its link.
func TestAPictureInAReplyHasAMenu(t *testing.T) {
	m, _, _ := linkedTestModel(t)
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(100, 100))
	defer p.Close()
	var file, web, none int
	p.OnFrame(func() {
		h := pageHost{m: m, chat: true, doc: docInfo{Path: "/tmp/README.md"}}
		still := mdview.ImageOf(image.NewRGBA(image.Rect(0, 0, 4, 4)), nil)
		file = len(h.ImageMenu("/tmp/a.png", "a", still))
		web = len(h.ImageMenu("https://example.com/a.png", "a", still))
		none = len(h.ImageMenu("https://example.com/a.png", "a", mdview.Image{}))
	})
	p.Frame()
	if file < 3 || web != 5 || none != 4 {
		t.Fatalf("menus of %d, %d and %d entries", file, web, none)
	}
}
