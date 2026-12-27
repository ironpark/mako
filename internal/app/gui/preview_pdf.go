package gui

import (
	"path/filepath"

	"github.com/ironpark/ggui"
)

// pdfPreviewSteps renders the tab of the PDF at path, as opened, zoomed in
// and then at a later page.
func pdfPreviewSteps(m *model, path string, theme func(), do func(func()) previewStep, until func(string, func() bool) previewStep,
	frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	var id string
	shown := func() bool {
		doc := m.layout.docModel(id)
		return doc != nil && doc.pdf != nil
	}
	return []previewStep{
		do(theme),
		until("the daemon", func() bool { return m.sessions.peekConn().OK }),
		do(func() {
			node := m.sessions.peekConn().Self.GetId()
			path, _ = filepath.Abs(path)
			m.openFile(fileItem{Key: dirKey(node, path), Node: node, Path: path, Name: baseName(path)})
			id = docTabID(node, path)
		}),
		until("the pages", shown), frames(100), shot("52-pdf"),
		do(func() {
			view := m.layout.docModel(id).pdf.view("")
			ggui.RunAction(func(u ggui.UI) { view.ZoomBy(u, pdfZoomStep*pdfZoomStep) })
		}),
		frames(100), shot("53-pdf-zoomed"),
		do(func() {
			view := m.layout.docModel(id).pdf.view("")
			ggui.RunAction(func(u ggui.UI) {
				view.ZoomToWidth(u)
				view.GoToPage(u, min(19, view.NumPages()-1))
			})
		}),
		frames(100), shot("54-pdf-page"),
	}
}
