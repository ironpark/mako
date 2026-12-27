package gui

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/abiriadev/ggpdf/pdfview"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

// testPDF is a PDF of n empty Letter pages.
func testPDF(n int) []byte {
	var b bytes.Buffer
	var offsets []int
	obj := func(body string) {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	b.WriteString("%PDF-1.4\n")
	kids := make([]string, n)
	for i := range kids {
		kids[i] = fmt.Sprintf("%d 0 R", 3+i)
	}
	obj("<</Type/Catalog/Pages 2 0 R>>")
	obj(fmt.Sprintf("<</Type/Pages/Count %d/Kids[%s]>>", n, strings.Join(kids, " ")))
	for range n {
		obj("<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]>>")
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, at := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", at)
	}
	fmt.Fprintf(&b, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return b.Bytes()
}

// writeLater writes a file as something else would, at a time after any it
// had, as file systems count.
func writeLater(t *testing.T, path string, data []byte, after time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(after)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// pages is how many pages a PDF's tab shows, 0 for none.
func pages(m *model, id string) int {
	if doc := m.layout.docModel(id); doc != nil && doc.pdf != nil {
		return doc.pdf.doc.NumPages()
	}
	return 0
}

// A PDF shows its pages, is read again as it changes on disk, keeping its
// zoom, and keeps what it showed while the file is half written.
func TestPDFTab(t *testing.T) {
	m, p, id, path := docAppNamed(t, "paper.pdf", string(testPDF(3)))
	probeUntil(t, p, "the pages", func() bool { return pages(m, id) == 3 })
	if d, _ := m.doc(id); d.Err != "" || !d.ReadOnly() || d.Dirty {
		t.Fatalf("opened: %+v", d)
	}
	probeUntil(t, p, "the page number", func() bool { _, ok := p.FindText("Page 1 of 3"); return ok })

	view := func() *pdfview.View { return m.layout.docModel(id).pdf.view("") }
	p.Do(func(u ggui.UI) { view().SetZoom(u, 2) })

	half := testPDF(5)
	writeLater(t, path, half[:20], 2*time.Second)
	probeUntil(t, p, "the half written file told of", func() bool { d, _ := m.doc(id); return d.Stale })
	if n := pages(m, id); n != 3 {
		t.Fatalf("shows %d pages over a half written file, want the 3 it had", n)
	}

	writeLater(t, path, half, 4*time.Second)
	probeUntil(t, p, "the new pages", func() bool { return pages(m, id) == 5 })
	if d, _ := m.doc(id); d.Stale {
		t.Fatal("still told of a file since read")
	}
	if zoom := signal.Peek(view().Zoom()); zoom != 2 {
		t.Fatalf("zoom = %v after reading again, want 2", zoom)
	}

	old := m.layout.docModel(id).pdf.doc
	m.closeDoc(id)
	if _, err := old.Render(t.Context(), 0, 1); err == nil {
		t.Fatal("closing the tab left its document open")
	}
}

// A file that is no PDF says so, and shows once it is one.
func TestPDFDamaged(t *testing.T) {
	m, p, id, path := docAppNamed(t, "broken.pdf", "not a pdf\n")
	if d, _ := m.doc(id); d.Err == "" || pages(m, id) != 0 {
		t.Fatalf("a damaged file: %+v", d)
	}
	writeLater(t, path, testPDF(1), 2*time.Second)
	p.Frame()
	p.Tap("Retry")
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
}

// A PDF tab that does not show is not read.
func TestPDFReadWhenShown(t *testing.T) {
	m, p, _, path := docApp(t, "text\n")
	other := path + ".pdf"
	writeLater(t, other, testPDF(1), 0)
	node := signal.Peek(m.sessions.Conn).Self.GetId()
	id := m.ensureDoc(fileItem{Node: node, Path: other, Name: baseName(other)}, fileRoot{})
	p.Frame()
	if doc := m.layout.docModel(id); doc.reads != 0 {
		t.Fatal("read before it showed")
	}
	m.showTab(id)
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
}

// A PDF past the limit is refused by its size.
func TestPDFTooLarge(t *testing.T) {
	m, _, id, _ := docAppNamed(t, "huge.pdf", string(testPDF(1))+strings.Repeat(" ", maxPDF))
	if d, _ := m.doc(id); d.Err != pdfError(errPDFTooLarge) || pages(m, id) != 0 {
		t.Fatalf("a huge file: %+v", d)
	}
}

// A change looked for while a PDF is being read waits for that reading
// rather than starting over, which a slow one would never finish, and is
// looked for again after it.
func TestPDFCheckWaitsForRead(t *testing.T) {
	m, p, id, path := docAppNamed(t, "slow.pdf", string(testPDF(1)))
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
	doc := m.layout.docModel(id)
	p.Do(func(ggui.UI) {
		m.rereadDoc(id)
		m.checkDoc(id)
		if doc.checking {
			t.Error("looked for a change while reading")
		}
	})
	writeLater(t, path, testPDF(2), 2*time.Second)
	probeUntil(t, p, "the new pages", func() bool { return pages(m, id) == 2 })
}

// A file caught truncated to nothing is read again once it is written.
func TestPDFTruncatedToNothing(t *testing.T) {
	m, p, id, path := docAppNamed(t, "empty.pdf", string(testPDF(2)))
	probeUntil(t, p, "the pages", func() bool { return pages(m, id) == 2 })
	writeLater(t, path, nil, 2*time.Second)
	probeUntil(t, p, "the empty file told of", func() bool { d, _ := m.doc(id); return d.Stale })
	writeLater(t, path, testPDF(3), 4*time.Second)
	probeUntil(t, p, "the new pages", func() bool { return pages(m, id) == 3 })
}

// Pages that show stay over a file the engine can open but that is part
// written, or has no page.
func TestPDFKeepsPagesOverPartOfAFile(t *testing.T) {
	whole := testPDF(9)
	for name, data := range map[string][]byte{
		"truncated": whole[:bytes.Index(whole, []byte("xref"))],
		"no pages":  testPDF(0),
	} {
		t.Run(name, func(t *testing.T) {
			m, p, id, path := docAppNamed(t, "part.pdf", string(testPDF(2)))
			probeUntil(t, p, "the pages", func() bool { return pages(m, id) == 2 })
			writeLater(t, path, data, 2*time.Second)
			probeUntil(t, p, "the file told of", func() bool { d, _ := m.doc(id); return d.Stale })
			if n := pages(m, id); n != 2 {
				t.Fatalf("shows %d pages, want the 2 it had", n)
			}
		})
	}
}

// A PDF claiming more pages than are previewed is refused.
func TestPDFTooManyPages(t *testing.T) {
	m, _, id, _ := docAppNamed(t, "long.pdf", string(testPDF(maxPDFPages+1)))
	if d, _ := m.doc(id); d.Err != pdfError(errPDFPages) || pages(m, id) != 0 {
		t.Fatalf("a long file: %+v", d)
	}
}

// Closing a tab keeps the file for a layout that still has it.
func TestPDFCloseKeepsFileOfAnotherLayout(t *testing.T) {
	m, p, id, _ := docAppNamed(t, "both.pdf", string(testPDF(1)))
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
	other := newLayout()
	other.groups()[0].Tabs = []string{id}
	m.ws.layouts["other"] = other
	m.closeDoc(id)
	if pages(m, id) != 1 {
		t.Fatal("forgot a file another layout shows")
	}
	p.Frame()
}

// Each window has its own view of a PDF, so that two of different widths do
// not take turns fitting it.
func TestPDFViewPerWindow(t *testing.T) {
	m, p, id, path := docAppNamed(t, "two.pdf", string(testPDF(1)))
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
	other := ggui.ProbeBuilder(func() ggui.Widget { return docViewIn(m, "other", id, takesKeys) }, ggui.Sz(400, 400))
	defer other.Close()
	zooms := func() (float64, float64) {
		pdf := m.layout.docModel(id).pdf
		return signal.Peek(pdf.view("").Zoom()), signal.Peek(pdf.view("other").Zoom())
	}
	probeUntil(t, other, "both fitted", func() bool {
		p.Frame()
		a, b := zooms()
		return a > b && b != pdfview.ActualSize
	})
	a, b := zooms()
	for range 5 {
		p.Frame()
		other.Frame()
		if x, y := zooms(); x != a || y != b {
			t.Fatalf("zooms went from %v, %v to %v, %v", a, b, x, y)
		}
	}
	writeLater(t, path, testPDF(2), 2*time.Second)
	probeUntil(t, p, "the new pages", func() bool { return pages(m, id) == 2 })
	other.Frame()
	if _, y := zooms(); y != b {
		t.Fatalf("the other window's zoom = %v after reading again, want %v", y, b)
	}
}

// Closing a PDF and opening it again before a frame reads it again.
func TestPDFReopenedAtOnce(t *testing.T) {
	m, p, id, path := docAppNamed(t, "again.pdf", string(testPDF(1)))
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
	node := signal.Peek(m.sessions.Conn).Self.GetId()
	p.Do(func(ggui.UI) {
		m.closeDoc(id)
		m.openFile(fileItem{Node: node, Path: path, Name: baseName(path)})
	})
	probeUntil(t, p, "the page again", func() bool { return pages(m, id) == 1 })
}

// ⌘ and the wheel over a PDF zoom it rather than move between spaces.
func TestPDFKeepsZoomWheel(t *testing.T) {
	withSpaceWheel(t, true)
	var z blockview.WheelZoom
	m, host, id, _ := docAppNamed(t, "wheel.pdf", string(testPDF(1)))
	probeUntil(t, host, "the page", func() bool { return pages(m, id) == 1 })
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(blockview.WheelZoomKey, &z, docViewIn(m, "wheel", id, takesKeys))
	}, ggui.Sz(400, 400))
	defer p.Close()
	p.Frame()
	p.Frame()
	p.Move(ggui.Pt(200, 200))
	p.Frame()
	if !z.Zooms() {
		t.Fatal("the wheel over the pages is left to the window")
	}
	p.Move(ggui.Pt(200, 5))
	p.Frame()
	if z.Zooms() {
		t.Fatal("the wheel off the pages is kept")
	}
}

// Replacing a preview tab keeps the file for another layout that still has it.
func TestPDFPreviewReplaceKeepsFileOfAnotherLayout(t *testing.T) {
	m, p, id, path := docAppNamed(t, "prevA.pdf", string(testPDF(1)))
	probeUntil(t, p, "the page", func() bool { return pages(m, id) == 1 })
	m.updateDoc(id, func(d *docInfo) { d.Preview = true })
	other := newLayout()
	other.groups()[0].Tabs = []string{id}
	m.ws.layouts["other"] = other

	otherPath := strings.TrimSuffix(path, "prevA.pdf") + "prevB.pdf"
	if err := os.WriteFile(otherPath, testPDF(2), 0o644); err != nil {
		t.Fatal(err)
	}
	node := signal.Peek(m.sessions.Conn).Self.GetId()
	m.previewFile(fileItem{Node: node, Path: otherPath, Name: "prevB.pdf"})
	if pages(m, id) != 1 {
		t.Fatal("preview replacement forgot a file another layout shows")
	}
	p.Frame()
}

// ZoomsOnWheel keeps tracking the PDF across auto-reloads so leaving clears it.
func TestPDFZoomWheelSurvivesReload(t *testing.T) {
	withSpaceWheel(t, true)
	var z blockview.WheelZoom
	m, host, id, path := docAppNamed(t, "reloadwheel.pdf", string(testPDF(1)))
	probeUntil(t, host, "the page", func() bool { return pages(m, id) == 1 })
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(blockview.WheelZoomKey, &z, docViewIn(m, "reloadwheel", id, takesKeys))
	}, ggui.Sz(400, 400))
	defer p.Close()
	p.Frame()
	p.Frame()
	p.Move(ggui.Pt(200, 200))
	p.Frame()
	if !z.Zooms() {
		t.Fatal("expected WheelZoom active over PDF pages")
	}
	writeLater(t, path, testPDF(2), 2*time.Second)
	probeUntil(t, host, "the reloaded pages", func() bool { return pages(m, id) == 2 })
	p.Frame()
	p.Move(ggui.Pt(200, 5))
	p.Frame()
	if z.Zooms() {
		t.Fatal("WheelZoom stayed stuck after auto-reload and pointer exit")
	}
}

// A PDF whose MediaBox overflows to non-finite dimensions is refused rather
// than blanking the view with NaN zoom.
func TestPDFRejectsNaNMediaBox(t *testing.T) {
	huge := strings.Repeat("9", 60) + ".0"
	bad := bytes.Replace(testPDF(1), []byte("612 792"), []byte(huge+" "+huge), 1)
	if _, err := openPDF(bad); err == nil {
		t.Fatal("expected non-finite MediaBox PDF to fail openPDF")
	}
}
