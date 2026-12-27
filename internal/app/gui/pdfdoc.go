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

// pdfZoomStep is how far a tap of a zoom button zooms.
const pdfZoomStep = 1.25

var (
	errPDFTooLarge = errors.New("PDF too large to preview")
	errPDFChanged  = errors.New("file changed while it was read")
)

// isPDF reports whether a file's name says it is a PDF.
func isPDF(name string) bool { return strings.EqualFold(filepath.Ext(name), ".pdf") }

// PDF reports whether the file is shown as the pages of a PDF.
func (d docInfo) PDF() bool { return isPDF(d.Path) }

// pdfFile is a PDF as read: its document and the view showing it.
type pdfFile struct {
	doc  ggpdf.Document
	view *pdfview.View
}

// pdfRead is what reading a PDF from its node gives. A file that is no PDF
// the engine can open has its error here, beside when it was changed.
type pdfRead struct {
	doc     ggpdf.Document
	openErr error
	size    int64
	mod     time.Time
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
	r.doc, r.openErr = folio.OpenReader(bytes.NewReader(data), r.size)
	return r, nil
}

// pdfError says why a PDF does not show.
func pdfError(err error) string {
	switch {
	case errors.Is(err, errPDFTooLarge):
		return Tf("PDF preview supports files up to %s.", byteSize(maxPDF))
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
		if err == nil && r.openErr != nil {
			err = errors.New(T("Cannot open this PDF. It may be damaged or password protected."))
			// The same file would fail again: wait for another change.
			doc.mod = r.mod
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
		view := pdfview.New(r.doc)
		if old := doc.pdf; old != nil {
			view.Resume(old.view)
			old.doc.Close()
		} else {
			view.FollowWidth()
		}
		doc.pdf, doc.mod = &pdfFile{doc: r.doc, view: view}, r.mod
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

// pdfPane is a PDF's tab: the line with its size, page and zoom, and its
// pages.
func pdfPane(m *model, id string, info ggui.Readable[docInfo], body ggui.Widget) ggui.Widget {
	doc := m.layout.docModel(id)
	label := func(s string) ggui.Widget { return muted(widget.Text(s).Size(12).NoWrap()) }
	status := ggui.Reactive(func() ggui.Widget {
		d := signal.Get(info)
		if d.Loading || d.Err != "" || doc.pdf == nil {
			return widget.EmptyBox()
		}
		view := doc.pdf.view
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
