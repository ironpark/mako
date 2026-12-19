package blockview

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

// T is s in the window's language; see package i18n.
func T(s string) string { return i18n.T(s) }

// Tf is fmt.Sprintf with the format translated.
func Tf(format string, args ...any) string { return i18n.Tf(format, args...) }

func icon(name string) *icons.Widget { return iconset.Icon(name) }

func muted(t *widget.TextWidget) *widget.TextWidget { return t.Color(skin.Muted) }

func hline() ggui.Widget { return ui.Divider() }

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
