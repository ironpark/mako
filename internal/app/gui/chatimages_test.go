package gui

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
	"github.com/ironpark/mako/internal/wire/config"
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

// An image that could not be read is read again when it is asked for later,
// into the picture that shows; one that never can be is so ever more rarely.
func TestAnImageNotReadIsReadAgain(t *testing.T) {
	m := newModel(config.Default(), "")
	now := time.Unix(1000, 0)
	m.sessions.chatImages.now = func() time.Time { return now }
	reads, broken := 0, true
	ask := func() *ggui.StateValue[mdview.Image] {
		return m.cachedImage("web", func(done func(decodedImage, error)) {
			reads++
			if broken {
				done(decodedImage{}, errors.New("no network"))
				return
			}
			done(decodedImage{Img: image.NewRGBA(image.Rect(0, 0, 4, 4))}, nil)
		})
	}
	img := ask()
	for range 100 { // a page built again and again, as while it streams
		ask()
	}
	if reads != 1 {
		t.Fatalf("read %d times at once", reads)
	}
	for range 24 * 60 * 6 { // asked for every ten seconds of a day
		now = now.Add(imageRetryMin)
		ask()
	}
	if most := int(24*time.Hour/imageRetryMax) + 8; reads < 3 || reads > most {
		t.Fatalf("read %d times in a day, want at most %d", reads, most)
	}
	broken = false
	now = now.Add(imageRetryMax)
	if ask() != img || !signal.Peek(img).Ready() {
		t.Fatal("the image does not show once it can be read")
	}
	reads = 0
	now = now.Add(imageRetryMax)
	if ask(); reads != 0 {
		t.Fatal("an image that shows was read again")
	}
}

// While an image is read, asking for it does not start another read.
func TestAnImageIsReadOnceAtATime(t *testing.T) {
	m := newModel(config.Default(), "")
	now := time.Unix(1000, 0)
	m.sessions.chatImages.now = func() time.Time { return now }
	var reads []func(decodedImage, error)
	ask := func() {
		m.cachedImage("web", func(done func(decodedImage, error)) { reads = append(reads, done) })
	}
	ask()
	reads[0](decodedImage{}, errors.New("no network"))
	now = now.Add(imageRetryMax)
	ask()
	now = now.Add(imageRetryMax)
	if ask(); len(reads) != 2 {
		t.Fatalf("%d reads, want the first and one more", len(reads))
	}
}

// A document's image that changed on disk is read again, and stays as it was
// while its file holds no image; a chat's stays as it was.
func TestADocumentsImageFollowsItsFile(t *testing.T) {
	m, _, posted := linkedTestModel(t)
	now := time.Now()
	m.sessions.chatImages.now = func() time.Time { return now }
	dir := t.TempDir()
	file := filepath.Join(dir, "shot.png")
	mod := time.Unix(1_700_000_000, 0)
	write := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		mod = mod.Add(time.Minute)
		if err := os.Chtimes(file, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	picture := func(w int) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, 10))); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	page := pageHost{m: m, doc: docInfo{Path: filepath.Join(dir, "README.md")}}
	// look asks for the image after a while, waiting for the replies it takes.
	look := func(replies int) float64 {
		t.Helper()
		now = now.Add(docCheckEvery)
		img := page.Image("shot.png")
		for range replies {
			page.Image("shot.png") // does not ask twice
			runPosted(t, posted)
		}
		if len(posted) != 0 {
			t.Fatal("more was asked of the node")
		}
		return signal.Peek(img).Size.W
	}
	write(picture(20))
	if w := look(1); w != 20 {
		t.Fatalf("read %v wide", w)
	}
	if w := look(1); w != 20 {
		t.Fatalf("not changed, shows %v wide", w)
	}
	write(picture(30)[:40])
	if w := look(2); w != 20 {
		t.Fatalf("half written, shows %v wide", w)
	}
	write(picture(30))
	if w := look(2); w != 30 {
		t.Fatalf("changed, shows %v wide", w)
	}
	page.chat = true
	write(picture(40))
	if w := look(0); w != 30 {
		t.Fatalf("a chat's shows %v wide", w)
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
