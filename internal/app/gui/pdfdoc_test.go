package gui

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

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
		return doc.pdf.view.NumPages()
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

	view := func() *pdfFile { return m.layout.docModel(id).pdf }
	p.Do(func(u ggui.UI) { view().view.SetZoom(u, 2) })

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
	if zoom := signal.Peek(view().view.Zoom()); zoom != 2 {
		t.Fatalf("zoom = %v after reading again, want 2", zoom)
	}

	old := view().doc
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
