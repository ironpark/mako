package mdview

import (
	"strings"

	"github.com/ggstaxx/ggtex/texview"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

// Host is what a Markdown page needs of the window around it: where
// its links lead, where its pictures come from, how its code is shown,
// and what it keeps between drawings. Embed Base to take its defaults.
type Host interface {
	// Open follows a link the reader tapped: a web address, or a path
	// relative to the page.
	Open(dest string)
	// Image is the picture dest names, read once and kept; nil when the
	// host cannot read it, which the page shows as its link.
	Image(dest string) *ggui.StateValue[Image]
	// Code is the text of code block n, highlighted in lang ("" for none),
	// selectable and not wrapping. The page puts it in its box. n tells the
	// page's blocks apart from one drawing to the next: their order in a page
	// built whole, their place in a Stream.
	Code(n int, src, lang string) ggui.Widget
	// Diagram is the picture a code block in a diagram's language, as
	// mermaid, draws, read once and kept; nil for a language the host
	// draws nothing of, which the page shows as code. One that cannot be
	// drawn comes without an image, and shows as code too.
	Diagram(src, lang string) *ggui.StateValue[Image]
	// SVG is the picture an <svg> written in the page draws, once and kept;
	// nil when the host draws none, which the page leaves out.
	SVG(src string) *ggui.StateValue[Image]
	// Fold is whether the page's nth <details> is open, kept so it stays as
	// the reader left it; open is its first state.
	Fold(n int, open bool) *ggui.StateValue[bool]
}

// ExternalOpener is optionally implemented by a Host to open a link
// externally (for example via the OS opener) when the reader activates it
// with the platform command modifier (Cmd+click on macOS, Ctrl+click
// elsewhere).
type ExternalOpener interface {
	OpenExternal(dest string)
}

// LinkMenuHost is an optional Host capability that supplies context-menu
// entries when the user right-clicks a link (text span or linked image).
// Returning nil or an empty slice suppresses the context menu.
type LinkMenuHost interface {
	LinkMenu(dest string) []ui.MenuEntry
}

// ImageMenuHost is an optional Host capability that supplies context-menu
// entries for a picture that is not a link.
type ImageMenuHost interface {
	ImageMenu(dest, label string, img Image) []ui.MenuEntry
}

// Base is a host for a page with nowhere to go: links lead nowhere, no
// pictures are read, code is plain and folds are forgotten.
type Base struct{}

func (Base) Open(string)                          {}
func (Base) Image(string) *ggui.StateValue[Image] { return nil }
func (Base) Diagram(_, _ string) *ggui.StateValue[Image] {
	return nil
}
func (Base) SVG(string) *ggui.StateValue[Image] { return nil }
func (Base) Fold(_ int, open bool) *ggui.StateValue[bool] {
	return ggui.State(open)
}
func (Base) Code(_ int, src, _ string) ggui.Widget {
	return widget.RichText(widget.Span(strings.TrimSuffix(src, "\n"))).NoWrap().Selectable().Font(ggui.DefaultMonoFont())
}

// MathHost is an optional Host capability that typesets the mathematics a
// page writes in TeX; a page whose host has none shows it as written.
type MathHost interface {
	// Math is the formula the TeX src lays out, once and kept: display for
	// one on lines of its own. One that is not TeX comes with why; nil
	// shows the formula as written.
	Math(src string, display bool) *ggui.StateValue[texview.Result]
}

// ThemeHost is an optional Host capability reporting whether the Markdown page
// is displayed on a dark theme. When implemented, mdview uses it to select
// dark/light <picture> <source> media variants and honor #gh-dark-mode-only
// and #gh-light-mode-only image fragments.
type ThemeHost interface {
	Dark() bool
}
