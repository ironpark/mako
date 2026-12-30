package blockview

import (
	"fmt"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// WindowHost provides window identity, plugin provenance, and event dispatch
// for a rendered UI block.
type WindowHost interface {
	// WindowKey identifies the window hosting this block: nil for the main
	// window, or an opaque comparable key for a detached Space window.
	WindowKey() any
	// IsBundledPlugin reports whether pluginID is a bundled Mako plugin.
	IsBundledPlugin(pluginID string) bool
	// BlockEvent dispatches a user action on nodeID back to the block source.
	BlockEvent(block, scope, instance, nodeID, kind, value string, values map[string]string)
}

// WidgetHost builds rich native widgets (Markdown, syntax-highlighted code,
// diffs, modal dialogs, embedded browsers) embedded inside a UI block tree.
type WidgetHost interface {
	// MarkdownHost returns the mdview.Host used to render a markdown UiNode.
	// When onLink is non-nil, non-HTTP(S) links are forwarded to it.
	MarkdownHost(block string, onLink func(dest string)) mdview.Host
	// CodeWidget builds a syntax-highlighted code widget for src in lang.
	CodeWidget(src, lang string) ggui.Widget
	// DiffRows renders diff lines with split/wrap mode, selected line index
	// (-1 for none), and line selection callback.
	DiffRows(diff *protocol.Diff, split, wrap bool, selIdx int, onPick func(i int, shift bool)) ggui.Widget
	// Dialog constructs a modal dialog widget (wrapping keyboard navigation
	// when provided by the host).
	Dialog(title string, content ggui.Widget) ui.DialogOverlay
	// BrowserWidget renders an embedded browser node inside a plugin or agent
	// UI block. rawURL is an optional http(s) URL, tabID is an optional
	// session-owned browser tab ID, variant is "" or "minimal", and height is
	// the requested viewport height in logical pixels.
	BrowserWidget(block, nodeID, rawURL, tabID, variant string, height float64) ggui.Widget
}

// SessionHost exposes live session navigation and management actions triggered
// by session graph nodes inside a UI block.
type SessionHost interface {
	// HasSession reports whether sessionID is a known live session.
	HasSession(sessionID string) bool
	// OpenSession switches focus to sessionID.
	OpenSession(sessionID string)
	// SendSessionMessage opens the ask/message flow for sessionID.
	SendSessionMessage(sessionID string)
	// RunSubagent opens the subagent launch flow for sessionID.
	RunSubagent(sessionID string)
	// KillSession opens the kill confirmation for sessionID.
	KillSession(sessionID string)
}

// KeyHost mediates keyboard shortcuts between text inputs inside a UI block
// and the hosting window's keymap.
type KeyHost interface {
	// YieldKey reports whether a block text input should yield ev (such as a
	// bound Tab chord) to the hosting window's keymap.
	YieldKey(ev ggui.KeyEvent) bool
	// InterceptKey offers a key press inside a block text input to the hosting
	// window's keymap ahead of the input's own editing chords.
	InterceptKey(ev ggui.KeyEvent) bool
}

// Host is what a plugin or agent UI block needs of the window around it,
// composed from WindowHost, WidgetHost, SessionHost, and KeyHost.
// Embed Base to take its standalone defaults.
type Host interface {
	WindowHost
	WidgetHost
	SessionHost
	KeyHost
}

var _ Host = Base{}

// Base is a standalone Host with safe no-op and plain-widget defaults,
// suitable for isolated unit tests and headless rendering.
type Base struct{}

func (Base) WindowKey() any                       { return nil }
func (Base) IsBundledPlugin(pluginID string) bool { return strings.HasPrefix(pluginID, "mako-") }
func (Base) BlockEvent(_, _, _, _, _, _ string, _ map[string]string) {
}

func (Base) MarkdownHost(block string, onLink func(dest string)) mdview.Host {
	return plainMarkdownHost{onLink: onLink}
}

func (Base) CodeWidget(src, _ string) ggui.Widget {
	return widget.Text(src).Font(ggui.DefaultMonoFont()).Size(12)
}

func (Base) DiffRows(diff *protocol.Diff, _, _ bool, _ int, onPick func(i int, shift bool)) ggui.Widget {
	if diff == nil || len(diff.GetLines()) == 0 {
		return widget.EmptyBox()
	}
	rows := make([]ggui.Widget, 0, len(diff.GetLines()))
	for i, l := range diff.GetLines() {
		idx := i
		prefix := " "
		col := skin.Fg
		switch l.GetOp() {
		case "+":
			prefix = "+"
			col = skin.DiffAdded
		case "-":
			prefix = "-"
			col = skin.DiffRemoved
		}
		text := fmt.Sprintf("%s%s", prefix, l.GetText())
		line := widget.Text(text).Font(ggui.DefaultMonoFont()).Size(12).Color(col).NoWrap()
		if onPick != nil {
			rows = append(rows, ui.ButtonWith(line, func(ggui.UI) { onPick(idx, false) }).Ghost().Pad(1, 6).Radius(3).Name(text))
		} else {
			rows = append(rows, widget.Box(line).Pad(1, 6))
		}
	}
	return skin.Scroll(widget.Column(rows...).Stretch())
}

func (Base) Dialog(title string, content ggui.Widget) ui.DialogOverlay {
	return ui.Dialog(title, content)
}

func (Base) HasSession(string) bool          { return false }
func (Base) OpenSession(string)              {}
func (Base) SendSessionMessage(string)       {}
func (Base) RunSubagent(string)              {}
func (Base) KillSession(string)              {}
func (Base) YieldKey(ggui.KeyEvent) bool     { return false }
func (Base) InterceptKey(ggui.KeyEvent) bool { return false }

func (Base) BrowserWidget(_, _, rawURL, tabID, _ string, height float64) ggui.Widget {
	label := rawURL
	if label == "" {
		label = tabID
	}
	if label == "" {
		label = "Browser"
	}
	if height <= 0 {
		height = 360
	}
	return widget.Box(widget.Center(widget.Column(
		pluginIcon("globe").Size(24).Color(skin.ExtraMuted),
		widget.Text(label).Size(12.5).Color(skin.Muted),
	).Gap(6).Align(widget.AlignCenter))).Height(height).Radius(8).Fill(skin.Surface1).Border(1, skin.Border)
}

type plainMarkdownHost struct {
	mdview.Base
	onLink func(dest string)
}

func (p plainMarkdownHost) Open(dest string) {
	if p.onLink != nil && !strings.HasPrefix(dest, "https://") && !strings.HasPrefix(dest, "http://") {
		p.onLink(dest)
	}
}

func hostOrBase(h Host) Host {
	if h != nil {
		return h
	}
	return Base{}
}
