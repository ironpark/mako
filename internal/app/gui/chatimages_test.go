package gui

import (
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An image larger than it shows is kept with fewer pixels, at the size it
// had as read; a smaller one is kept as it came.
func TestAnImageIsKeptNoLargerThanItShows(t *testing.T) {
	box := ggui.Sz(480, 360)
	s := shrinkImage(decodedImage{Img: image.NewRGBA(image.Rect(0, 0, 4000, 1000))}, box)
	if b := s.Img.Bounds(); b.Dx() != 480 || b.Dy() != 120 || s.Shown != ggui.Sz(4000, 1000) {
		t.Fatalf("shrunk to %v, size %v", b, s.Shown)
	}
	if v := asMDImage(s, nil); v.Size != ggui.Sz(4000, 1000) {
		t.Fatalf("shown as %v", v.Size)
	}
	small := image.NewRGBA(image.Rect(0, 0, 30, 20))
	if s := shrinkImage(decodedImage{Img: small}, box); s.Img != image.Image(small) || s.Shown != (ggui.Size{}) {
		t.Fatal("a small image was scaled")
	}
	drawn := &svgdraw.Picture{Pixels: image.NewRGBA(image.Rect(0, 0, 2000, 2000)), Size: ggui.Sz(1000, 1000)}
	s = shrinkImage(decodedImage{Drawn: drawn}, box)
	if b := s.Drawn.Pixels.Bounds(); b.Dx() != 360 || s.Drawn.Size != drawn.Size || drawn.Pixels.Bounds().Dx() != 2000 {
		t.Fatalf("drawn shrunk to %v, size %v", b, s.Drawn.Size)
	}
}

// The images kept hold no more pixels than the cache's bound: those used
// longest ago go first, though one still shown is found again.
func TestTheImagesKeptAreBounded(t *testing.T) {
	c := newImageCache()
	c.max = 3 * 100 * 100 * 4
	load := func(key string) *ggui.StateValue[mdview.Image] {
		img := c.add(key)
		c.set(key, img, mdview.Image{Img: ggfx.NewImage(100, 100), Size: ggui.Sz(100, 100)})
		return img
	}
	load("a")
	load("b")
	shown := load("c")
	c.get("a")
	load("d") // lets go of b
	load("e") // and of c, which is still shown
	runtime.GC()
	if _, ok := c.get("b"); ok {
		t.Fatal("the image used longest ago, shown nowhere, was kept")
	}
	if img, ok := c.get("c"); !ok || img != shown {
		t.Fatal("an image still shown was read again")
	}
	runtime.KeepAlive(shown)
	if c.bytes > c.max || c.kept.Len() != 3 {
		t.Fatalf("%d bytes in %d kept", c.bytes, c.kept.Len())
	}
}

func TestChatEmbedsMarkdownImagesFromSessionNode(t *testing.T) {
	m, _, posted := linkedTestModel(t)
	project := t.TempDir()
	file := filepath.Join(project, "preview image.png")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 640, 240))); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Id: "chat", Project: project}
	host := sessionPageHostFor(m, info.Id, info, "conversation.md")
	absolute := filepath.ToSlash(file)
	msg := &protocol.ChatMessage{Role: "assistant", Text: "### Preview\n\n![Preview](<" + absolute + ">)\n"}
	p := ggui.NewProbe(chatTurn(m, info.Id, info, msg, nil, mdview.Column(host, msg.Text)), ggui.Sz(900, 500))
	defer p.Close()
	p.Frame()
	img := host.Image("preview%20image.png")
	if img == nil || img != host.Image(testFileURL(file)) {
		t.Fatal("relative path and file URL did not resolve to the same session image")
	}
	runPosted(t, posted)
	p.Frame()
	embedded, ok := p.Semantics().Find(ggui.RoleImage, "Preview")
	if !ok {
		t.Fatalf("missing embedded image: %s (%s)", p.Semantics(), signal.Peek(img).Err)
	}
	if v := signal.Peek(img); v.Img == nil || v.Img.Bounds().Dx() != 640 {
		t.Fatal("expected full image resolution")
	}
	p.Click(embedded.Rect.Center())
	p.Frame()
	if v := signal.Peek(m.files.Viewer); v == nil || signal.Peek(v.image) != signal.Peek(img).Img || signal.Peek(m.files.Preview).Key != "" {
		t.Fatal("clicking an embedded image should open the dialog and leave Files alone")
	}
	if (pageHost{m: m}).Image(absolute) != nil {
		t.Fatal("context-free Markdown loaded a local file")
	}
	other := sessionPageHostFor(m, "other", &protocol.SessionInfo{NodeId: "another", Project: project}, "conversation.md")
	if other.Image("preview%20image.png") == img {
		t.Fatal("image shared across nodes")
	}
	runPosted(t, posted)
}
