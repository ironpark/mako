package gui

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/imganim"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// Copying an image puts the picture itself on the clipboard, as PNG, to be
// pasted into another app. ggui's clipboard only reads one.

// imageWriter is a clipboard that takes an image itself, as a test's does.
type imageWriter interface{ WriteImage(png []byte) }

// canCopyImages reports whether clip, or this system's, takes an image.
func canCopyImages(clip platform.Clipboard) bool {
	_, ok := clip.(imageWriter)
	return ok || nativeImageCopy
}

// putImage puts data, a PNG, on clip. UI goroutine only, as ggui's own use
// of the system's clipboard is: two at once crash on macOS.
func putImage(clip platform.Clipboard, data []byte) error {
	if w, ok := clip.(imageWriter); ok {
		w.WriteImage(data)
		return nil
	}
	return writeNativeImage(data)
}

// canCopyMedia reports whether media has pixels to copy.
func canCopyMedia(media mdview.Image) bool { return media.Img != nil || media.Anim != nil }

// copyImageFile copies the image at path on node as its file has it, not as
// large as it shows, with what is drawn on it when marked is not nil. Of an
// animation it is the first frame.
func (m *model) copyImageFile(node, path string, marked *markedImage) {
	clip := ggui.CurrentClipboard()
	var layers []annotate.Layer
	if marked != nil && len(marked.items()) > 0 {
		layers = m.renderMarks(marked.items(), marked.size)
	}
	read, svgOpts := m.imageReader(node), m.svgDrawOptions()
	type result struct {
		png   []byte
		drawn *svgdraw.Picture
	}
	offUI(m, stageTimeout, func(ctx context.Context) (r result, err error) {
		data, err := read(ctx, path)
		if err != nil {
			return r, err
		}
		if isSVG(path) {
			if r.drawn = drawnSVG(nil, data, svgOpts).Drawn; r.drawn == nil {
				err = errNotAnImage()
			}
			return r, err
		}
		if len(layers) == 0 && bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
			r.png = data
			return r, nil
		}
		img, err := imganim.DecodeFirstFrame(data, svgdraw.ImagePixels)
		if err != nil {
			return r, err
		}
		if len(layers) > 0 {
			img = annotate.Flatten(img, layers)
		}
		r.png, err = encodePNG(img)
		return r, err
	}, func(r result, err error) {
		if err == nil && r.drawn != nil {
			still := *r.drawn
			still.Doc = nil // its pixels, not the moving document
			m.copyMediaTo(clip, mdview.ImageOf(nil, &still))
			return
		}
		m.putCopied(clip, r.png, err)
	})
}

// copyMedia copies an image that has no file to read, as it was read.
func (m *model) copyMedia(media mdview.Image) { m.copyMediaTo(ggui.CurrentClipboard(), media) }

func (m *model) copyMediaTo(clip platform.Clipboard, media mdview.Image) {
	img := m.mediaPixels(media)
	if img == nil {
		return
	}
	offUI(m, stageTimeout, func(context.Context) ([]byte, error) { return encodePNG(img) },
		func(data []byte, err error) { m.putCopied(clip, data, err) })
}

// copiedNoteDuration is how long the note of a copied image stays.
const copiedNoteDuration = 1500 * time.Millisecond

func (m *model) putCopied(clip platform.Clipboard, data []byte, err error) {
	if err == nil {
		err = putImage(clip, data)
	}
	if m.toaster == nil {
		return
	}
	if err != nil {
		m.toast(ui.Toast(T("Could not copy the image"), nodeErr(err)).Destructive())
		return
	}
	m.toast(ui.Toast(T("Image copied"), "").Duration(copiedNoteDuration))
}

// mediaPixels are media's pixels, an SVG's text painted in, or nil for
// media with none. It reads them off the GPU and so runs on the UI goroutine.
func mediaPixels(media mdview.Image) image.Image {
	if media.Anim != nil && len(media.Anim.Frames) > 0 {
		return media.Anim.Frames[0]
	}
	if media.Img == nil {
		return nil
	}
	b := media.Img.Bounds()
	src := media.Img
	if len(media.Labels) > 0 {
		size := ggui.Sz(float64(b.Dx()), float64(b.Dy()))
		src = ggfx.NewImage(b.Dx(), b.Dy())
		defer src.Deallocate()
		dst := &ggui.Canvas{Image: src}
		dst.DrawImage(media.Img, ggui.Rct(ggui.Point{}, size), ggui.ImageOptions{Fit: ggui.FitFill})
		labels := &svgdraw.Labels{Texts: media.Labels, Origin: media.Origin, Scale: size.W / max(media.Size.W, 1)}
		labels.Layout(ggui.Tight(size), ggui.Env{})
		labels.Paint(dst, ggui.Rct(ggui.Point{}, size))
	}
	px := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	src.ReadPixels(px.Pix)
	return px
}

func encodePNG(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	err := enc.Encode(&b, img)
	return b.Bytes(), err
}

func errNotAnImage() error { return errors.New(T("Not an image this can show.")) }

// imageMenu is the context menu of the image at path on node: opened by
// open, and copied with what marked has on it.
func (m *model) imageMenu(node, path string, open func(), marked *markedImage) []ui.MenuEntry {
	items := []ui.MenuEntry{ui.MenuItem(T("Open"), signal.Action(open))}
	if canCopyImages(ggui.CurrentClipboard()) {
		items = append(items, ui.MenuItem(T("Copy image"), func(ggui.UI) { m.copyImageFile(node, path, marked) }))
	}
	if ext := m.pathExternalMenuItems(node, path, false, "", nil, m.toastEditorErr); len(ext) > 0 {
		items = append(items, ui.MenuSeparator())
		items = append(items, ext...)
	}
	if cp := m.pathCopyMenuItems(node, path, ""); len(cp) > 0 {
		items = append(items, ui.MenuSeparator())
		items = append(items, cp...)
	}
	return items
}

// ImageMenu implements mdview.ImageMenuHost.
func (h pageHost) ImageMenu(dest, label string, img mdview.Image) []ui.MenuEntry {
	if h.m == nil {
		return nil
	}
	open := func() { h.OpenImage(dest, label, img) }
	if path, _, ok := h.resolveFileLink(dest); ok {
		return h.m.imageMenu(h.doc.Node, path, open, nil)
	}
	items := []ui.MenuEntry{ui.MenuItem(T("Open"), signal.Action(open))}
	if canCopyMedia(img) && canCopyImages(ggui.CurrentClipboard()) {
		items = append(items, ui.MenuItem(T("Copy image"), func(ggui.UI) { h.m.copyMedia(img) }))
	}
	if isHTTPURL(dest) {
		items = append(items, ui.MenuSeparator())
		items = append(items, h.LinkMenu(dest)...)
	}
	return items
}
