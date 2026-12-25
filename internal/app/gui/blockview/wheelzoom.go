package blockview

import "github.com/ironpark/ggui"

// wheelZoom is the state of the block under the pointer that zooms on the
// wheel with ⌘ held, nil for none. A block's state outlives its widget, which
// may be made again while the pointer is over it.
var wheelZoom any

// WheelZooms reports whether the pointer is over a block that zooms on the
// wheel with ⌘ held, which is then no shortcut of the window's.
func WheelZooms() bool { return wheelZoom != nil }

// noteWheelZoom follows the pointer onto and off the block of state.
func noteWheelZoom(ev ggui.PointerEvent, state any) {
	switch {
	case ev.Kind == ggui.PointerEnter:
		wheelZoom = state
	case ev.Kind == ggui.PointerExit && wheelZoom == state:
		wheelZoom = nil
	}
}
