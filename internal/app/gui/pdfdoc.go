package gui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/abiriadev/ggpdf"
	"github.com/abiriadev/ggpdf/folio"
	"github.com/abiriadev/ggpdf/pdfview"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A PDF's file tab shows its pages rather than its bytes. The file is read
// whole into memory, so that a program writing it again, as LaTeX does,
// changes nothing under the pages shown, and it is read only once the tab
// shows.

// maxPDF is the largest PDF previewed.
const maxPDF = 64 << 20

// maxPDFPages is the most pages a PDF previewed has: a file of a few bytes
// can claim any number.
const maxPDFPages = 20_000

// pdfTail is how far from its end a whole PDF has its end marker.
const pdfTail = 1024

// pdfZoomStep is how far a tap of a zoom button zooms.
const pdfZoomStep = 1.25

var (
	errPDFTooLarge = errors.New("PDF too large to preview")
	errPDFChanged  = errors.New("file changed while it was read")
	errPDFPages    = errors.New("PDF has too many pages to preview")
	errPDFOpen     = errors.New("cannot open PDF")
)

// isPDF reports whether a file's name says it is a PDF.
func isPDF(name string) bool { return strings.EqualFold(filepath.Ext(name), ".pdf") }

// PDF reports whether the file is shown as the pages of a PDF.
func (d docInfo) PDF() bool { return isPDF(d.Path) }

// pdfFile is a PDF as read: its document, and the view of it in each window
// showing it, by the window's owner, for each has its own width, zoom and
// place.
type pdfFile struct {
	doc   ggpdf.Document
	views map[string]*pdfview.View
}

// view is the view of the window owner, made the first time it shows.
func (f *pdfFile) view(owner string) *pdfview.View {
	v := f.views[owner]
	if v == nil {
		v = pdfview.New(f.doc)
		v.FollowWidth()
		f.views[owner] = v
	}
	return v
}

// reread is the file read again as doc, each window keeping its place.
func (f *pdfFile) reread(doc ggpdf.Document) *pdfFile {
	next := &pdfFile{doc: doc, views: make(map[string]*pdfview.View, len(f.views))}
	for owner, old := range f.views {
		v := pdfview.New(doc)
		v.Resume(old)
		next.views[owner] = v
	}
	f.doc.Close()
	return next
}

// pdfRead is what reading a PDF from its node gives. A file that does not
// open has its error here, beside when it was changed.
type pdfRead struct {
	doc     ggpdf.Document
	openErr error
	whole   bool // it ends as a PDF does; the engine opens half of one too
	size    int64
	mod     time.Time
}

// openPDF opens data, with the size of every page read so that showing them
// reads nothing.
func openPDF(data []byte) (ggpdf.Document, error) {
	doc, err := folio.OpenReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errPDFOpen
	}
	switch n := doc.NumPages(); {
	case n == 0:
		err = errPDFOpen
	case n > maxPDFPages:
		err = errPDFPages
	default:
		sized := ggpdf.Sized(doc)
		for i := range n {
			sz, serr := sized.PageSize(i)
			if serr != nil || math.IsNaN(sz.W) || math.IsInf(sz.W, 0) || math.IsNaN(sz.H) || math.IsInf(sz.H, 0) || sz.W <= 0 || sz.H <= 0 {
				sized.Close()
				return nil, errPDFOpen
			}
		}
		return sized, nil
	}
	doc.Close()
	return nil, err
}

// readPDF reads the PDF at path on node whole and opens it.
func readPDF(ctx context.Context, c *client.Client, node, path string) (pdfRead, error) {
	var data []byte
	var r pdfRead
	first := true
	err := readPieces(ctx, c, node, path, func(off int64, piece *protocol.File) error {
		mod := protocol.TimeOf(piece.GetModTime())
		if first {
			first, r.size, r.mod = false, piece.GetSize(), mod
			if r.size > maxPDF {
				return errPDFTooLarge
			}
			data = make([]byte, 0, r.size)
		}
		if piece.GetSize() != r.size || !mod.Equal(r.mod) || off+int64(len(piece.GetData())) > r.size {
			return errPDFChanged
		}
		data = append(data, piece.GetData()...)
		return nil
	})
	if err != nil {
		return r, err
	}
	if int64(len(data)) != r.size {
		return r, errPDFChanged
	}
	r.whole = bytes.Contains(data[max(0, len(data)-pdfTail):], []byte("%%EOF"))
	r.doc, r.openErr = openPDF(data)
	return r, nil
}

// pdfError says why a PDF does not show.
func pdfError(err error) string {
	switch {
	case errors.Is(err, errPDFTooLarge):
		return Tf("PDF preview supports files up to %s.", byteSize(maxPDF))
	case errors.Is(err, errPDFPages):
		return Tf("PDF preview supports files of up to %d pages.", maxPDFPages)
	case errors.Is(err, errPDFOpen):
		return T("Cannot open this PDF. It may be damaged or password protected.")
	case errors.Is(err, errPDFChanged):
		return T("The file changed while it was being read.")
	}
	return err.Error()
}

// loadPDF reads an open PDF, or reads it again, keeping its place. One
// that shows already stays when the file cannot be read again, as one
// half written cannot, and the banner tells of it.
func (m *model) loadPDF(id string) {
	d, ok := m.doc(id)
	doc := m.layout.docModel(id)
	if !ok || doc == nil {
		return
	}
	doc.reads++
	doc.reading = true
	read := doc.reads
	node := m.remoteID(d.Node)
	fetch(m, 5*time.Minute, func(ctx context.Context, c *client.Client) (pdfRead, error) {
		return readPDF(ctx, c, node, d.Path)
	}, func(r pdfRead, err error) {
		if m.layout.docModel(id) != doc || doc.reads != read {
			if r.doc != nil {
				r.doc.Close() // closed or read again meanwhile
			}
			return
		}
		doc.reading = false
		if doc.recheck {
			doc.recheck = false
			defer m.checkDoc(id) // against what this reading gave
		}
		if err == nil {
			err = r.openErr
			// Pages that show are not given up for part of a file, as
			// one still being written is.
			if err == nil && doc.pdf != nil && !r.whole {
				r.doc.Close()
				err = errPDFOpen
			}
			// The same file would fail again: wait for another change.
			if err != nil {
				doc.mod = r.mod
			}
		}
		if err != nil {
			m.updateDoc(id, func(d *docInfo) {
				d.Loading = false
				if doc.pdf != nil {
					d.Stale = true
				} else {
					d.Err = pdfError(err)
				}
			})
			return
		}
		if doc.pdf != nil {
			doc.pdf = doc.pdf.reread(r.doc)
		} else {
			doc.pdf = &pdfFile{doc: r.doc, views: map[string]*pdfview.View{}}
		}
		doc.mod = r.mod
		m.updateDoc(id, func(d *docInfo) {
			*d = docInfo{Node: d.Node, Path: d.Path, Root: d.Root, Preview: d.Preview, Size: r.size, Reads: read}
		})
	})
}

// retryPDF reads a PDF again after a reading that failed.
func (m *model) retryPDF(id string) {
	m.updateDoc(id, func(d *docInfo) { d.Loading, d.Err, d.Stale = true, "", false })
	m.loadPDF(id)
}

// pdfRetry reads a PDF that did not show again.
func (m *model) pdfRetry(id string) ggui.Widget {
	return ui.Button(T("Retry"), func(ggui.UI) { m.retryPDF(id) }).Outline()
}

// pdfWheelKey identifies a PDF tab in a window for WheelZoom, surviving
// auto-reloads that replace pdfview.View.
type pdfWheelKey struct {
	doc   *document
	owner string
}

// pdfPages is the pages of a PDF in the window owner, which keep the wheel
// with ⌘ or Ctrl held to zoom by.
func pdfPages(doc *document, owner string) ggui.Widget {
	view := doc.pdf.view(owner)
	return blockview.ZoomsOnWheel(pdfWheelKey{doc: doc, owner: owner}, view.Pages())
}

// pdfPane is a PDF's tab in the window owner: the line with its size, page
// and zoom, and its pages.
func pdfPane(m *model, owner, id string, doc *document, info ggui.Readable[docInfo], body ggui.Widget) ggui.Widget {
	label := func(s string) ggui.Widget { return muted(widget.Text(s).Size(12).NoWrap()) }
	status := ggui.Reactive(func() ggui.Widget {
		d := signal.Get(info)
		if d.Loading || d.Err != "" || doc.pdf == nil {
			return widget.EmptyBox()
		}
		view := doc.pdf.view(owner)
		zoom := func(by float64) func() {
			return func() { ggui.RunAction(func(u ggui.UI) { view.ZoomBy(u, by) }) }
		}
		page := widget.TextOf(ggui.Map(view.Current(), func(p int) string {
			return Tf("Page %d of %d", p+1, view.NumPages())
		})).Size(12).NoWrap()
		percent := widget.TextOf(ggui.Map(view.Zoom(), func(z float64) string {
			return fmt.Sprintf("%.0f%%", math.Round(z/pdfview.ActualSize*100))
		})).Size(12).NoWrap()
		return widget.Row(
			label(byteSize(d.Size)),
			widget.Expanded(muted(page)),
			iconButton("zoom-out", T("Zoom out"), zoom(1/pdfZoomStep)),
			widget.Box(widget.Center(muted(percent))).Size(44, 24),
			iconButton("zoom-in", T("Zoom in"), zoom(pdfZoomStep)),
			iconButton("maximize-2", T("Fit width"), func() { ggui.RunAction(view.ZoomToWidth) }),
		).Gap(8)
	})
	banner := ggui.Reactive(func() ggui.Widget {
		if !signal.Get(info).Stale {
			return widget.EmptyBox()
		}
		return docBanner(T("The file changed on disk and could not be read again."), m.pdfRetry(id))
	})
	bar := widget.Box(surface.Widget(status)).Pad(0, 8, 0, 14).Height(statusHeight).Fill(skin.Surface0)
	return widget.Column(bar, hline(), banner, widget.Expanded(body)).Stretch()
}
