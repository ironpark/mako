package skin

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

// AlwaysShowScrollbars forwards to ggui/widget.AlwaysShowScrollbars.
var AlwaysShowScrollbars = widget.AlwaysShowScrollbars

// Scroll wraps child in a ggui ScrollWidget with Mako's auto-hiding Surface3
// scrollbar.
func Scroll(child ggui.Widget) *widget.ScrollWidget {
	return widget.Scroll(child).Bar(Surface3).AutoHide()
}

// ScrollControls supplies the same auto-hide scrollbar policy to controls whose
// scrolling is internal to ggui, such as multiline inputs and popup lists.
func ScrollControls(child ggui.Widget) ggui.Widget {
	return widget.AutoHideScrollControls(child)
}
