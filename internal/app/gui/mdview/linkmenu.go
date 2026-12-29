package mdview

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

// WithLinkMenu wraps a RichTextWidget with a context menu that opens only when
// the user right-clicks a link span inside rt, querying host.LinkMenu(dest)
// with the link span's destination URL/path. Returns rt unchanged when host is
// nil.
func WithLinkMenu(rt *widget.RichTextWidget, host LinkMenuHost) ggui.Widget {
	if host == nil || rt == nil {
		return rt
	}
	return ui.WithLinkMenu(rt, host.LinkMenu)
}
