package gui

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What is drawn on the images attached to a draft (annotator.go) goes with
// its message: as it is sent, a copy of each is made with the marks painted
// in, and goes in the place of the image itself, which is left as it was.
// The message ends with what the copy is of and where each comment points,
// in the image's pixels, for the agent to find the spot by.

// markedImage is what is drawn on one image attached to a draft, for as
// long as it is attached.
type markedImage struct {
	history *ggui.StateValue[*annotate.History]
	// size, in pixels, and sum are the image's as it was drawn on: what is
	// at its path is only sent with the marks while it is that image.
	size ggui.Size
	sum  [sha256.Size]byte
}

func (img *markedImage) items() []annotate.Item { return signal.Peek(img.history).Items() }

// drawnOn makes o what the marks are on: the image as it is now, which may
// have been saved again since they were made.
func (img *markedImage) drawnOn(o originalImage) {
	if h := signal.Peek(img.history); img.size != o.size() {
		signal.Set(img.history, h.Stretched(img.size, o.size()))
	}
	img.size, img.sum = o.size(), o.sum
}

// imageMarks are the marks on the images attached to one draft, by the
// images' paths. The zero value has none. UI goroutine only.
type imageMarks struct{ images map[string]*markedImage }

// of is what is drawn on the image at path.
func (k *imageMarks) of(path string) *markedImage {
	img := k.images[path]
	if img == nil {
		img = &markedImage{history: ggui.State[*annotate.History](nil)}
		k.put(path, img)
	}
	return img
}

func (k *imageMarks) put(path string, img *markedImage) {
	if k.images == nil {
		k.images = map[string]*markedImage{}
	}
	k.images[path] = img
}

// take takes away and returns what is drawn on the image at path, nil for
// nothing.
func (k *imageMarks) take(path string) *markedImage {
	img := k.images[path]
	delete(k.images, path)
	if img == nil || len(img.items()) == 0 {
		return nil
	}
	return img
}

// putBack gives the image at path back what was drawn on it, unless it has
// been drawn on afresh. An image that shows already is told of it.
func (k *imageMarks) putBack(path string, img *markedImage) {
	now := k.of(path)
	if len(now.items()) > 0 {
		return
	}
	now.size, now.sum = img.size, img.sum
	signal.Set(now.history, signal.Peek(img.history))
}

// has reports whether anything is drawn on an image of paths.
func (k *imageMarks) has(paths ...string) bool {
	return slices.ContainsFunc(paths, func(p string) bool {
		img := k.images[p]
		return img != nil && len(img.items()) > 0
	})
}

// takenFiles are what a draft went with, taken off it as its message is
// sent: what is attached and drawn from then on is the next one's. They are
// put back if the message is not sent after all.
type takenFiles struct {
	paths []string
	marks imageMarks
}

// takeFiles takes what the draft goes with off it.
func (s *chatState) takeFiles() takenFiles {
	t := takenFiles{paths: signal.Peek(s.attached)}
	for _, p := range t.paths {
		if img := s.marks.take(p); img != nil {
			t.marks.put(p, img)
		}
	}
	signal.Set(s.attached, nil)
	return t
}

// putBack attaches t again, before what was attached since.
func (s *chatState) putBack(t takenFiles) {
	for p, img := range t.marks.images {
		s.marks.putBack(p, img)
	}
	signal.Update(s.attached, func(v []string) []string { return withFiles(t.paths, v) })
}

// attachments are the files a draft goes with, as its box shows them and
// lets them be drawn on and taken off.
type attachments struct {
	paths  ggui.Readable[[]string]
	node   func() string // where the paths are
	marks  *imageMarks
	update func(func([]string) []string)
	locked func() bool // whether they are being sent, and stay as they are
}

// canAnnotate reports whether the image at path, showing as media, can be
// drawn on: a picture that holds still, in pixels. One not read yet may.
func canAnnotate(path string, media mdview.Image) bool {
	return media.Anim == nil && media.SVG == nil && !isSVG(path)
}

// annotate opens the image at path, one of those attached, to be drawn on.
// It shows as its thumbnail does, and takes marks once it is read whole: a
// thumbnail may be of what was at the path before, or not there at all.
func (a attachments) annotate(m *model, node, path string, thumb mdview.Image) {
	if a.locked() || !canAnnotate(path, thumb) {
		m.showChatImage(node, path, thumb)
		return
	}
	v, img := m.showMedia(baseName(path), thumb), a.marks.of(path)
	v.original = thumb.Size
	v.annotator = newAnnotator(m, v, img)
	v.copy = func() { m.copyImageFile(node, path, img) }
	ggui.RequestFocus(v) // for its keys
	read := m.originalReader(node)
	offUI(m, stageTimeout, func(ctx context.Context) (originalImage, error) { return read(ctx, path) }, func(o originalImage, err error) {
		if signal.Peek(m.files.Viewer) != v {
			return // closed meanwhile
		}
		if err != nil {
			m.showChatImage(node, path, thumb) // to be looked at, if it can be
			return
		}
		img.drawnOn(o)
		v.original = img.size
		v.setMedia(mdview.ImageOf(o.pixels, nil))
		v.annotator.ready = true
		m.sessions.showThumb(node, path, o.thumb)
	})
}

// originalImage is an image as its file has it now.
type originalImage struct {
	pixels image.Image
	thumb  decodedImage // for where it shows small
	sum    [sha256.Size]byte
}

func (o originalImage) size() ggui.Size {
	b := o.pixels.Bounds()
	return ggui.Sz(float64(b.Dx()), float64(b.Dy()))
}

// originalReader is what reads an image on node whole, off the UI
// goroutine: from the disk on this machine, and from another in pieces, as
// it may be larger than one reply holds.
func (m *model) originalReader(node string) func(ctx context.Context, path string) (originalImage, error) {
	read := m.imageReader(node)
	return func(ctx context.Context, path string) (o originalImage, err error) {
		data, err := read(ctx, path)
		if err != nil {
			return o, err
		}
		return decodeOriginal(data)
	}
}

// imageReader is originalReader for the file's bytes.
func (m *model) imageReader(node string) func(ctx context.Context, path string) ([]byte, error) {
	here, remote := m.onThisMachine(node), m.remoteID(node)
	return func(ctx context.Context, path string) ([]byte, error) {
		if !here {
			return readRemoteImage(ctx, m.link, remote, path)
		}
		data, err := readLocalImage(path)
		if err == nil && data == nil {
			err = errImageTooLarge()
		}
		return data, err
	}
}

func readRemoteImage(ctx context.Context, link *daemonLink, node, path string) (data []byte, err error) {
	c, err := link.client(ctx)
	if err != nil {
		return nil, err
	}
	err = readPieces(ctx, c, node, path, func(_ int64, piece *protocol.File) error {
		p := piece.GetData()
		if len(data)+len(p) > maxLocalImage {
			return errImageTooLarge()
		}
		data = append(data, p...)
		return nil
	})
	return data, err
}

func decodeOriginal(data []byte) (o originalImage, err error) {
	d, err := decodeImage(data, ggui.Size{}, false, svgdraw.Options{})
	if err != nil {
		return o, err
	}
	if d.Img == nil || d.Anim != nil {
		return o, errNotAnImage()
	}
	return originalImage{pixels: d.Img, thumb: shrinkImage(d, thumbBox), sum: sha256.Sum256(data)}, nil
}

func errImageTooLarge() error { return errors.New(T("The image is too large to read.")) }

// detach takes the file at path off the draft. What was drawn on it goes
// too, so that is offered back.
func (a attachments) detach(m *model, path string) {
	if a.locked() {
		return
	}
	at := slices.Index(signal.Peek(a.paths), path)
	a.update(func(v []string) []string {
		return slices.DeleteFunc(slices.Clone(v), func(p string) bool { return p == path })
	})
	img := a.marks.take(path)
	if at < 0 || img == nil {
		return
	}
	m.toaster.Push(ui.Toast(Tf("Removed %s", baseName(path)), "").Action(T("Undo"), func(ggui.UI) {
		if a.locked() || slices.Contains(signal.Peek(a.paths), path) {
			return // attached again since, without them
		}
		a.marks.putBack(path, img)
		a.update(func(v []string) []string { return slices.Insert(slices.Clone(v), min(at, len(v)), path) })
	}))
}

// outgoing is what a draft's attachments are sent as.
type outgoing struct {
	files []string // in the order attached, a marked image's copy in its place
	notes string   // what the copies are of and what their comments say
	// prompt is what a new session starts with in place of its form's Prompt,
	// which keeps the meta prompt call that made it; "" for Prompt itself.
	prompt string
}

// message is text with files, those of o that go by their paths, and o's
// notes after it.
func (o outgoing) message(text string, files []string, project string) string {
	text = composed(text, files, project)
	if o.notes == "" {
		return text
	}
	return strings.TrimLeft(strings.TrimRight(text, " \t\n")+"\n\n"+o.notes, "\n")
}

// markedCopy is a copy made of an image with its marks painted in.
type markedCopy struct {
	at    int    // the image's place among those attached
	path  string // the copy's, on this machine
	size  ggui.Size
	items []annotate.Item
}

// outgoingOf is attached as it is sent, with copies, at the paths copied, in
// the place of their images: all as the agent has them.
func outgoingOf(attached []string, copies []markedCopy, copied []string) outgoing {
	out := outgoing{files: slices.Clone(attached)}
	notes := make([]string, len(copies))
	for i, c := range copies {
		out.files[c.at] = copied[i]
		notes[i] = markNotes(copied[i], attached[c.at], c.size, c.items)
	}
	out.notes = strings.Join(notes, "\n\n")
	return out
}

func copyPaths(copies []markedCopy) []string {
	paths := make([]string, len(copies))
	for i, c := range copies {
		paths[i] = c.path
	}
	return paths
}

// copyMarked makes a copy, on this machine, of each image attached on node
// that marks has something drawn on, and hands them to done on the UI
// goroutine. The marks are painted now, as they are; the rest is done off
// the UI goroutine.
func (m *model) copyMarked(node string, attached []string, marks *imageMarks, done func([]markedCopy, error)) {
	var copies []markedCopy
	var layers [][]annotate.Layer
	var sums [][sha256.Size]byte
	for i, path := range attached {
		if !marks.has(path) {
			continue
		}
		img := marks.images[path]
		items := img.items()
		copies = append(copies, markedCopy{at: i, size: img.size, items: items})
		sums = append(sums, img.sum)
		layers = append(layers, m.renderMarks(items, img.size))
	}
	read := m.originalReader(node)
	keep := append(m.sessions.attachedFiles(), attached...)
	offUI(m, stageTimeout, func(ctx context.Context) ([]markedCopy, error) {
		if err := clearClipboard(keep); err != nil {
			return nil, err
		}
		for i := range copies {
			path := attached[copies[i].at]
			o, err := read(ctx, path)
			if err == nil && o.sum != sums[i] {
				err = errors.New(T("The image has changed since it was marked. Open it to check the marks."))
			}
			if err == nil {
				copies[i].path, err = saveMarked(path, annotate.Flatten(o.pixels, layers[i]))
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", baseName(path), err)
			}
		}
		return copies, nil
	}, done)
}

// withMarks hands send what t, taken off session id's draft, is sent as.
// With nothing drawn that is the files, at once; else the copies are made
// and sent to the session's node first, and until they are no other message
// goes before this one. When one cannot be, t is put back.
func (m *model) withMarks(id string, state *chatState, t takenFiles, send func(outgoing)) {
	if !t.marks.has(t.paths...) {
		send(outgoing{files: t.paths})
		return
	}
	s, _ := m.session(id)
	node := s.GetNodeId()
	state.sendingMarks = true
	state.host.setSendNote(T("Preparing the images…"))
	finish := func(copies []markedCopy, paths []string, err error) {
		state.sendingMarks = false
		if !m.sessions.isCurrentChat(id, state) {
			return
		}
		if err != nil {
			state.putBack(t)
			state.host.setSendNote(Tf("Could not send the images: %s", nodeErr(err)))
			return
		}
		state.host.setSendNote("")
		send(outgoingOf(t.paths, copies, paths))
	}
	m.copyMarked(node, t.paths, &t.marks, func(copies []markedCopy, err error) {
		if err != nil || m.onThisMachine(node) {
			finish(copies, copyPaths(copies), err)
			return
		}
		m.sendFiles(node, copyPaths(copies), func(sent []string, err error) { finish(copies, sent, err) })
	})
}

// saveMarked writes img, the copy of the image at path with its marks, in a
// folder of its own: named after it, and a JPEG as it is, as a photo is
// many times as large as a PNG.
func saveMarked(path string, img image.Image) (string, error) {
	dir, err := os.MkdirTemp(clipboardDir(), markedPrefix+"*")
	if err != nil {
		return "", err
	}
	name, ext := baseName(path), ".png"
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		ext = ".jpg"
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	for len(stem) > maxStem {
		_, last := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-last]
	}
	f, err := os.Create(filepath.Join(dir, stem+".annotated"+ext))
	if err != nil {
		return "", err
	}
	if ext == ".jpg" {
		err = jpeg.Encode(f, img, &jpeg.Options{Quality: 92})
	} else {
		err = png.Encode(f, img)
	}
	return f.Name(), cmp.Or(err, f.Close())
}

// maxStem is the most bytes of an image's name its copy's keeps: file
// systems take names of 255.
const maxStem = 200

// markNotes says what the copy at path is of, and what its comments say.
// The files are in curly quotes, which a path of any letters shows the ends
// of in, and which keep Chat from showing an image named here once more
// (imageRefs).
func markNotes(path, original string, size ggui.Size, items []annotate.Item) string {
	var b strings.Builder
	b.WriteString(Tf("“%s” is “%s” with my marks on it (%.0f×%.0f px, positions from the top left).", baseName(path), original, size.W, size.H))
	for i, it := range annotate.Comments(items) {
		fmt.Fprintf(&b, "\n[%d] %s: %s", i+1, placeOf(it, size), strings.Join(strings.Fields(it.Text), " "))
	}
	return b.String()
}

// placeOf is where on an image of size a comment points: a pixel, or an
// area's top left and size.
func placeOf(it annotate.Item, size ggui.Size) string {
	if it.Region() {
		b := it.Box(size)
		return Tf("area (%.0f, %.0f) %.0f×%.0f", b.Origin.X, b.Origin.Y, b.Size.W, b.Size.H)
	}
	// The far edges are of the last pixels, not of ones past them.
	p := it.Points[0]
	return fmt.Sprintf("(%.0f, %.0f)", min(p.X, size.W-1), min(p.Y, size.H-1))
}

// markSummary says what is drawn on an image, or that it can be drawn on.
func markSummary(h *annotate.History) string {
	comments := len(annotate.Comments(h.Items()))
	drawn := len(h.Items()) - comments
	var said []string
	if comments > 0 {
		said = append(said, Tf("Comments %d", comments))
	}
	if drawn > 0 {
		said = append(said, Tf("Marks %d", drawn))
	}
	return cmp.Or(strings.Join(said, " · "), T("Mark up"))
}

// markTag shows over a thumbnail that its image can be drawn on, and how
// much is; markSummary says it in words.
func markTag(img *markedImage) ggui.Widget {
	return ggui.View(img.history, func(h *annotate.History) ggui.Widget {
		items := h.Items()
		glyph := pick(len(annotate.Comments(items)) > 0, "message-square", "pencil")
		row := []ggui.Widget{icon(glyph).Size(11).Color(color.White)}
		if len(items) > 0 {
			row = append(row, widget.Text(strconv.Itoa(len(items))).Size(11).Color(color.White).NoWrap())
		}
		return widget.Box(widget.Row(row...).Gap(3).Align(widget.AlignCenter)).Fill(color.NRGBA{0x14, 0x17, 0x16, 0xE0}).Radius(5).Pad(2, 4)
	})
}
