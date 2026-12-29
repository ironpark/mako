package gui

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

func watchLookUps(m *model) func() {
	m.lookUps.SetPost(func(fn func()) {
		if m.post != nil {
			m.post(fn)
			return
		}
		fn()
	})
	return m.lookUps.Watch()
}

// lookUpWords lets the words in area be looked up with a force click on macOS.
func lookUpWords(m *model, area *widget.SelectionAreaWidget) ggui.Widget {
	return m.lookUps.Area(area)
}

// lookUpDraft lets the words typed in input, which child shows, be looked up
// with a force click on macOS.
func lookUpDraft(m *model, input *widget.TextInputWidget, child ggui.Widget) ggui.Widget {
	return m.lookUps.Field(input, child)
}
