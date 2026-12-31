package gui

import (
	"container/list"
	"context"
	"image"
	"math"
	"slices"
	"strings"
	"time"
	"weak"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	xdraw "golang.org/x/image/draw"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Images in Chat: those a message holds, which its agent's log held inline
// and its node keeps as files, and those a message or a draft names by
// their paths, as a pasted or dropped image is handed to an agent. Each
// shows as a thumbnail, read from the session's node, that opens the image
// in a zoomable dialog.

// imageRefs are the paths of the images text names, as words of their
// own, each once, those relative to project resolved against it.
func imageRefs(text, project string) []string {
	var out []string
	for word := range strings.FieldsSeq(text) {
		bare := strings.Trim(word, "\"'`()[]<>,;")
		if !isImage(bare) && !isSVG(bare) {
			continue
		}
		path := bare
		if project != "" {
			path = resolvePath(project, bare)
		}
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}

// thumbW and thumbH are the box a message's thumbnail fits in.
const (
	thumbW = 240
	thumbH = 180
)

// A draft's thumbnails are smaller, for the row of them to leave the
// conversation its room. Each keeps a cell of draftThumbMin at least, as a
// very wide or tall image is too thin to hold the button that takes it off.
const (
	draftThumbW   = 160
	draftThumbH   = 72
	draftThumbMin = 44
)

// thumbBox is the box a thumbnail is read for: a screen of twice the pixels.
var thumbBox = ggui.Sz(2*thumbW, 2*thumbH)

// chatImageKey is what the thumbnail of the image at path on node is kept
// under; an SVG's says its colours too.
func chatImageKey(node, path string) string { return node + "\x00" + path }

// chatImage reads the image at path on node, once for the window, and
// shows it as a thumbnail. One that cannot be read shows its name, or
// nothing when it is named only: text may name a file that is not there.
func chatImage(m *model, node, path string, named bool) ggui.Widget {
	return chatThumb(m, node, path, thumbLook{
		named: named,
		show:  func(v mdview.Image) { m.showChatImage(node, path, v) },
		box:   ggui.Sz(thumbW, thumbH),
	})
}

// thumbLook is how chatThumb shows an image, and what a click on it does.
type thumbLook struct {
	named bool // shows nothing when it cannot be read
	show  func(mdview.Image)
	// over, when not nil, puts something on the picture itself.
	over func(mdview.Image, ggui.Widget) ggui.Widget
	// tag, when not nil, sits in the bottom-left corner of the padded cell.
	tag func(mdview.Image) ggui.Widget
	// wrap, when not nil, wraps the interactive thumbnail (e.g. for a tooltip).
	wrap func(mdview.Image, ggui.Widget) ggui.Widget
	// marked, when not nil, is what is drawn on the image, which a copy of
	// it has too.
	marked *markedImage
	// size is the image's where it is known before the image is read, which
	// holds its place until then.
	size ggui.Size
	box  ggui.Size // what the picture fits in
	min  float64   // the least width and height it takes, centered in them
}

// cell is w, a picture shown at size, in the room it takes.
func (l thumbLook) cell(w ggui.Widget, size ggui.Size) ggui.Widget {
	if size.W >= l.min && size.H >= l.min {
		return w
	}
	return widget.Box(widget.Center(w)).Size(max(size.W, l.min), max(size.H, l.min))
}

// chatThumb is chatImage as look says.
func chatThumb(m *model, node, path string, look thumbLook) ggui.Widget {
	key := chatImageKey(node, path)
	if isSVG(path) {
		key += "\x00" + svgThemeKey(m.svgDrawOptions())
	}
	img := m.cachedImage(key, func(done func(decodedImage, error)) {
		fetchImage(m, node, path, thumbBox, done)
	})
	name := baseName(path)
	open := func() { look.show(signal.Peek(img)) }
	return ggui.View(img, func(v mdview.Image) ggui.Widget {
		var w ggui.Widget
		switch {
		case v.Loading && look.size.W > 0 && look.size.H > 0:
			held := thumbSize(look.size, look.box)
			w = widget.Box(widget.Center(ui.Spinner())).Size(max(held.W, look.min), max(held.H, look.min))
		case v.Loading:
			w = widget.Box(ui.Spinner()).Size(64, 64)
		case !v.Ready() && look.named:
			return widget.EmptyBox()
		case !v.Ready():
			w = widget.Box(widget.Row(icon("file-image").Size(14).Color(skin.Muted), muted(widget.Text(name).Size(12).NoWrap().Ellipsis())).Gap(6)).Pad(8, 10).MaxWidth(look.box.W)
		default:
			// Size, not the pixels: an SVG's are drawn at twice it.
			shown := thumbSize(v.Size, look.box)
			w = mdview.RenderMedia(v, name, shown.W, shown.H)
			if look.over != nil {
				w = look.over(v, w)
			}
			w = look.cell(w, shown)
			if look.tag != nil {
				if tag := look.tag(v); tag != nil {
					w = surface.Widget(&taggedCell{child: w, tag: tag})
				}
			}
		}
		var thumb ggui.Widget = widget.Tap(widget.Box(w).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(2), signal.Action(open)).Cursor(ggui.CursorShapePointer)
		if m != nil && path != "" {
			thumb = ui.ContextMenuFunc(thumb, func() []ui.MenuEntry {
				return m.imageMenu(node, path, open, look.marked)
			})
		}
		if look.wrap != nil {
			thumb = look.wrap(v, thumb)
		}
		return thumb
	})
}

// thumbSize is how large the thumbnail of an image of size shows in box.
func thumbSize(size, box ggui.Size) ggui.Size {
	scale := min(1, box.W/max(size.W, 1), box.H/max(size.H, 1))
	return ggui.Sz(size.W*scale, size.H*scale)
}

// thumbSizesWait is how long the window waits for the sizes of the images
// attached: far longer than a disk takes for them, and too short to be felt
// where the disk is slow, as for a file that is still in the cloud.
var thumbSizesWait = 20 * time.Millisecond

// probeLocalImageSize reads local image dimensions; overridable in tests.
var probeLocalImageSize = localImageSize

// thumbSizeProbe deduplicates and remembers a local header probe while its
// image is still loading, so slow or failed paths neither stall the UI again
// nor discard sizes already known for sibling attachments.
type thumbSizeProbe struct {
	done chan struct{}
	size ggui.Size
	ok   bool
}

// thumbSizes are the sizes of the images at paths on node that are yet to
// be read, for the draft to make room for all of them once: the chat over it
// would move again as each came. Those of another node, or not known in
// time, are left out.
func (m *model) thumbSizes(node string, paths []string) map[string]ggui.Size {
	if !m.onThisMachine(node) {
		return nil
	}
	c := m.sessions.chatImages
	if c.sizeProbes == nil {
		c.sizeProbes = map[string]*thumbSizeProbe{}
	}
	type probeResult struct {
		path  string
		probe *thumbSizeProbe
	}
	var sizes map[string]ggui.Size
	var started []probeResult
	seen := map[string]bool{}
	for _, p := range paths {
		if !isImage(p) || seen[p] {
			continue
		}
		seen[p] = true
		key := chatImageKey(node, p)
		if img, ok := c.peek(key); ok {
			v := signal.Peek(img)
			if v.Ready() || !v.Loading {
				continue
			}
		}
		if pr, ok := c.sizeProbes[key]; ok {
			select {
			case <-pr.done:
				if pr.ok {
					if sizes == nil {
						sizes = map[string]ggui.Size{}
					}
					sizes[p] = pr.size
				}
			default:
				// Already probing in the background: do not spawn a duplicate
				// goroutine or block the UI for another wait window.
			}
			continue
		}
		if len(c.sizeProbes) >= imageCacheCount {
			for k, old := range c.sizeProbes {
				select {
				case <-old.done:
					delete(c.sizeProbes, k)
				default:
				}
			}
		}
		pr := &thumbSizeProbe{done: make(chan struct{})}
		c.sizeProbes[key] = pr
		started = append(started, probeResult{path: p, probe: pr})
	}
	if len(started) == 0 {
		return sizes
	}
	ready := make(chan probeResult, len(started))
	probeFn := probeLocalImageSize
	for _, item := range started {
		go func(it probeResult) {
			if sz, err := probeFn(it.path); err == nil && sz.W > 0 && sz.H > 0 {
				it.probe.size, it.probe.ok = sz, true
			}
			close(it.probe.done)
			ready <- it
		}(item)
	}
	timer := time.NewTimer(thumbSizesWait)
	defer timer.Stop()
	for remaining := len(started); remaining > 0; remaining-- {
		select {
		case it := <-ready:
			if it.probe.ok {
				if sizes == nil {
					sizes = map[string]ggui.Size{}
				}
				sizes[it.path] = it.probe.size
			}
		case <-timer.C:
			return sizes
		}
	}
	return sizes
}

// chatImages shows the images at paths on node, wrapped in rows: those
// held, then those named.
func chatImages(m *model, node string, held, named []string) ggui.Widget {
	var thumbs []ggui.Widget
	for _, p := range held {
		thumbs = append(thumbs, chatImage(m, node, p, false))
	}
	for _, p := range named {
		if !slices.Contains(held, p) {
			thumbs = append(thumbs, chatImage(m, node, p, true))
		}
	}
	return widget.Wrap(thumbs...).Gap(6).RunGap(6)
}

// attachmentStrip shows the files a draft goes with, over its text: an
// image as its thumbnail, with what is drawn on it, which opens it to be
// drawn on; another file as its name; each with a button that takes it off.
// They are one row however many they are, which scrolls sideways past the
// width there is, and to the files just attached.
func attachmentStrip(m *model, a attachments) ggui.Widget {
	ctrl := &widget.ScrollController{}
	shown := signal.Peek(a.paths)
	return skin.Scroll(ggui.View(a.paths, func(paths []string) ggui.Widget {
		if n := len(paths); n > 0 && !slices.Contains(shown, paths[n-1]) {
			ctrl.JumpTo(math.Inf(1)) // the end, once the row is laid out
		}
		shown = paths
		if len(paths) == 0 {
			return widget.EmptyBox()
		}
		node := signal.Untrack(a.node)
		sizes := signal.Untrack(func() map[string]ggui.Size { return m.thumbSizes(node, paths) })
		items := make([]ggui.Widget, len(paths))
		for i, p := range paths {
			remove := ui.ButtonWith(icon("x").Size(11).Color(skin.Muted), func(ggui.UI) { a.detach(m, p) }).
				Ghost().Pad(2).Radius(4).Name(Tf("Remove %s", baseName(p)))
			var item ggui.Widget
			if isImage(p) || isSVG(p) {
				img := a.marks.of(p)
				item = chatThumb(m, node, p, thumbLook{
					show: func(v mdview.Image) { a.annotate(m, node, p, v) },
					over: func(v mdview.Image, w ggui.Widget) ggui.Widget {
						if !v.Ready() || !canAnnotate(p, v) {
							return w
						}
						return surface.Widget(&markedThumb{child: w, image: img})
					},
					tag: func(v mdview.Image) ggui.Widget {
						if !v.Ready() || !canAnnotate(p, v) {
							return nil
						}
						return markTag(img)
					},
					wrap: func(v mdview.Image, w ggui.Widget) ggui.Widget {
						if !v.Ready() || !canAnnotate(p, v) {
							return w
						}
						return ui.TooltipText(w, func() string { return markSummary(signal.Peek(img.history)) }).Key(chatImageKey(node, p))
					},
					marked: img,
					size:   sizes[p],
					box:    ggui.Sz(draftThumbW, draftThumbH),
					min:    draftThumbMin,
				})
			} else {
				item = widget.Box(widget.Row(
					fileTypeIcon(baseName(p), false, false).Size(14),
					widget.Text(baseName(p)).Size(12).NoWrap().Ellipsis(),
					widget.EmptyBox().Width(14), // under the corner's button
				).Gap(6).Align(widget.AlignCenter)).Fill(skin.Surface2).Border(1, skin.Border).Radius(8).Pad(7, 8).MaxWidth(thumbW)
			}
			items[i] = surface.Widget(&cornered{child: item, corner: widget.Box(remove).Fill(skin.Surface1).Radius(5)})
		}
		// Leave room around the row for the focus ring and the scrollbar lane below.
		return widget.Box(widget.Row(items...).Gap(6).Align(widget.AlignCenter)).Pad(3, 3, 10, 3)
	})).Controller(ctrl).Horizontal().FadeEdges(12).FollowEnd()
}

// cornered is its child, as large as the child is, with corner over its
// top-right corner, inside it.
type cornered struct {
	child, corner ggui.Widget
	cornerSize    ggui.Size
}

func (c *cornered) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	size := ggui.MeasureWidget(c.child, cs.Loosen(), env)
	c.cornerSize = ggui.MeasureWidget(c.corner, ggui.Loose(size), env)
	return size
}

func (c *cornered) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(c.child, r)
	if r.Size.W < c.cornerSize.W || r.Size.H < c.cornerSize.H {
		return // a thumbnail too small to hold it, as one not there
	}
	dst.Paint(c.corner, ggui.Rct(ggui.Pt(r.Origin.X+r.Size.W-c.cornerSize.W-2, r.Origin.Y+2), c.cornerSize))
}

// Images read for Chat and for pages are kept for the window, the latest
// used of them, up to imageCacheBytes of pixels and imageCacheCount
// images: a session's images, or a page's from the web, would otherwise
// stay for as long as it runs. One let go of while it shows is still
// found while it does, not read again, and goes once nothing shows it.
// Each is kept no larger than it shows (shrinkImage).
const (
	imageCacheBytes = 32 << 20
	imageCacheCount = 96
)

// imageCache is the images read for Chat and pages, by node and path or by
// address. UI goroutine only.
type imageCache struct {
	kept       *list.List // of the *cachedImage kept, used latest first
	keys       map[string]*cachedImage
	sizeProbes map[string]*thumbSizeProbe
	bytes      int // of the images kept
	max        int
	now        func() time.Time
}

type cachedImage struct {
	key string
	// img is held while the image is kept; shown, it is found through
	// weak while anything shows it.
	img   *ggui.StateValue[mdview.Image]
	weak  weak.Pointer[ggui.StateValue[mdview.Image]]
	bytes int
	el    *list.Element // in kept; nil once let go of

	reading  bool
	failures int       // reads in a row that gave no image
	readAt   time.Time // when it was last read, or its file looked at
	mod      time.Time // its file's ModTime as read; zero for none known
}

// An image that could not be read is read again as it is asked for, once
// imageRetryMin has passed, and twice as long after each failure more, up to
// imageRetryMax: a network that failed comes back, while an image that is
// not there costs little.
const (
	imageRetryMin = 10 * time.Second
	imageRetryMax = 10 * time.Minute
)

// retryDue reports whether e could not be read, and may be again by now.
func (e *cachedImage) retryDue(now time.Time) bool {
	if e.reading || e.failures == 0 {
		return false
	}
	wait := imageRetryMax
	if n := e.failures - 1; n < 6 { // beyond which it is imageRetryMax
		wait = imageRetryMin << n
	}
	return now.Sub(e.readAt) >= wait
}

func newImageCache() *imageCache {
	return &imageCache{
		kept:       list.New(),
		keys:       map[string]*cachedImage{},
		sizeProbes: map[string]*thumbSizeProbe{},
		max:        imageCacheBytes,
		now:        time.Now,
	}
}

// cachedImage is the image kept under key, or one read through read,
// which hands done the image back on the window's goroutine.
func (m *model) cachedImage(key string, read func(done func(decodedImage, error))) *ggui.StateValue[mdview.Image] {
	return m.sessions.cachedImage(key, read)
}

// followedImage is cachedImage for the file at path on node, which is read
// again once it changed: as it is asked for, its node is asked for its
// ModTime, at most every docCheckEvery.
func (m *model) followedImage(key, node, path string, read func(done func(decodedImage, error))) *ggui.StateValue[mdview.Image] {
	img := m.cachedImage(key, read)
	c := m.sessions.chatImages
	e := c.keys[key]
	if e.reading || e.mod.IsZero() || c.now().Sub(e.readAt) < docCheckEvery {
		return img
	}
	e.reading = true
	req := &protocol.ReadFile{NodeId: m.remoteID(node), Path: path, Max: 1}
	fetch(m, 10*time.Second, func(ctx context.Context, cl *client.Client) (*protocol.File, error) {
		return cl.ReadFile(ctx, req)
	}, func(f *protocol.File, err error) {
		mod := protocol.TimeOf(f.GetModTime())
		if err != nil || mod.IsZero() || mod.Equal(e.mod) {
			e.reading, e.readAt = false, c.now()
			return
		}
		read(func(d decodedImage, err error) { c.done(key, img, d, err) })
	})
	return img
}

// peek is the image under key without disturbing LRU order or evicting others.
func (c *imageCache) peek(key string) (*ggui.StateValue[mdview.Image], bool) {
	e, ok := c.keys[key]
	if !ok {
		return nil, false
	}
	if e.el != nil {
		return e.img, true
	}
	if img := e.weak.Value(); img != nil {
		return img, true
	}
	return nil, false
}

// get is the image under key, kept again if it was let go of while
// something still shows it.
func (c *imageCache) get(key string) (*ggui.StateValue[mdview.Image], bool) {
	e, ok := c.keys[key]
	if !ok {
		return nil, false
	}
	if e.el != nil {
		c.kept.MoveToFront(e.el)
		return e.img, true
	}
	if e.img = e.weak.Value(); e.img == nil {
		delete(c.keys, key)
		return nil, false
	}
	e.el = c.kept.PushFront(e)
	c.bytes += e.bytes
	c.trim(e)
	return e.img, true
}

// add keeps a new image under key, loading until set.
func (c *imageCache) add(key string) *ggui.StateValue[mdview.Image] {
	img := ggui.State(mdview.Image{Loading: true})
	e := &cachedImage{key: key, img: img, weak: weak.Make(img), reading: true}
	e.el = c.kept.PushFront(e)
	c.keys[key] = e
	c.trim(e)
	return img
}

// done shows what a read of the image under key gave. A picture that shows
// stays when its file, read again, gives none, as one still being written.
func (c *imageCache) done(key string, img *ggui.StateValue[mdview.Image], d decodedImage, err error) {
	delete(c.sizeProbes, key)
	v := asMDImage(d, err)
	if e, ok := c.keys[key]; ok && e.weak == weak.Make(img) {
		if d.File != nil {
			e.mod = protocol.TimeOf(d.File.GetModTime())
		}
		if !v.Ready() && signal.Peek(img).Ready() {
			e.reading, e.readAt = false, c.now()
			return
		}
	}
	c.set(key, img, v)
}

// set shows v as img, the image added under key, counting its pixels.
func (c *imageCache) set(key string, img *ggui.StateValue[mdview.Image], v mdview.Image) {
	signal.Set(img, v)
	e, ok := c.keys[key]
	if !ok || e.weak != weak.Make(img) {
		return // gone, and read again, while it was read
	}
	e.reading, e.readAt = false, c.now()
	if v.Ready() {
		e.failures = 0
	} else {
		e.failures++
	}
	n := v.ByteSize()
	if e.el != nil {
		c.bytes += n - e.bytes
	}
	e.bytes = n
	c.trim(e)
}

// trim lets go of the images used longest ago, but for keep, while those
// kept are too many or hold too many pixels, and forgets those let go of
// that nothing shows any more once there are many.
func (c *imageCache) trim(keep *cachedImage) {
	for c.bytes > c.max || c.kept.Len() > imageCacheCount {
		e := c.kept.Back().Value.(*cachedImage)
		if e == keep {
			break
		}
		c.kept.Remove(e.el)
		e.el, e.img = nil, nil
		c.bytes -= e.bytes
	}
	if len(c.keys) > imageCacheCount {
		for key, e := range c.keys {
			if e.el == nil && e.weak.Value() == nil {
				delete(c.keys, key)
			}
		}
	}
}

// shrinkImage scales an image read down to fit within box, keeping its
// shape, as it is read: off the window's goroutine. A drawn SVG keeps its
// size, as its pixels are drawn into it. An empty box leaves it as read.
func shrinkImage(d decodedImage, box ggui.Size) decodedImage {
	if box.W <= 0 || box.H <= 0 {
		return d
	}
	if d.Img != nil {
		b := d.Img.Bounds()
		if small, ok := scaledToFit(d.Img, box); ok {
			d.Img, d.Shown = small, ggui.Sz(float64(b.Dx()), float64(b.Dy()))
		}
	}
	if d.Drawn != nil && d.Drawn.Doc == nil {
		if small, ok := scaledToFit(d.Drawn.Pixels, box); ok {
			drawn := *d.Drawn
			drawn.Pixels = small
			d.Drawn = &drawn
		}
	}
	return d
}

// scaledToFit is img scaled down to fit within box, keeping its shape, or
// false for one that fits already.
func scaledToFit(img image.Image, box ggui.Size) (*image.RGBA, bool) {
	b := img.Bounds()
	scale := min(box.W/max(float64(b.Dx()), 1), box.H/max(float64(b.Dy()), 1))
	if scale >= 1 {
		return nil, false
	}
	w, h := max(int(float64(b.Dx())*scale), 1), max(int(float64(b.Dy())*scale), 1)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
	return dst, true
}
