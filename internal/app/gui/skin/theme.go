// Package skin is how the window looks: its palettes, the theme tokens
// widgets are coloured with, and the colours a theme of the user's sets.
package skin

import (
	"image/color"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
)

// Palette is one of Paseo's colour schemes: surfaces stepping up from the
// workspace, the sidebar a shade apart, and an ANSI palette for terminals.
type Palette struct {
	Name                           string
	Dark                           bool
	Surface0, Surface1, Surface2   color.RGBA // workspace; hovered rows; selected rows, inputs, popovers
	Surface3                       color.RGBA // scrollbar thumbs, strong separators
	Sidebar                        color.RGBA
	SidebarHover, SidebarSelected  color.RGBA
	Fg, Muted, ExtraMuted          color.RGBA
	Border, BorderAccent           color.RGBA
	Accent, AccentBright           color.RGBA
	Highlight                      color.RGBA // the item under the pointer in a menu or list, over a popover
	Primary, PrimaryFg             color.RGBA
	Destructive, Ring              color.RGBA
	DotRunning, DotExited, DotDown color.RGBA
	DotWaiting, DotDone            color.RGBA // an agent asking the user; one that finished unseen
	Selection                      color.RGBA // selected terminal text
	DiffAdded, DiffRemoved         color.RGBA // changed lines' counts and boxes
	DiffModified                   color.RGBA
	DiffAddedBg, DiffRemovedBg     color.RGBA // added and removed lines' tint
	ANSI                           [16]uint32
}

var Dark = Palette{
	Name: "dark", Dark: true,
	Surface0: Hex(0x181B1A), Surface1: Hex(0x1E2120), Surface2: Hex(0x272A29), Surface3: Hex(0x434645),
	Sidebar: Hex(0x141716), SidebarHover: Hex(0x1E2120), SidebarSelected: Hex(0x272A29),
	Fg: Hex(0xFAFAFA), Muted: Hex(0xA1A5A4), ExtraMuted: Hex(0x717574),
	Border: Hex(0x252B2A), BorderAccent: Hex(0x2F3534),
	Accent: Hex(0x20744A), AccentBright: Hex(0x7CCBA0), Highlight: Hex(0x383C3B),
	Primary: Hex(0xFAFAFA), PrimaryFg: Hex(0x181B1A),
	Destructive: Hex(0xC64F43), Ring: Hex(0xD4D4D8),
	DotRunning: Hex(0x35C264), DotExited: Hex(0x717574), DotDown: Hex(0xF7796D),
	DotWaiting: Hex(0xE2B04A), DotDone: Hex(0x6A9DE0),
	Selection: Hex(0x3A5A48),
	DiffAdded: Hex(0x6CC08A), DiffRemoved: Hex(0xE57E7E), DiffModified: Hex(0xE2C06A),
	DiffAddedBg: Hex(0x1D3326), DiffRemovedBg: Hex(0x3A2224),
	ANSI: [16]uint32{
		0x141716, 0xE07070, 0x5DBA80, 0xD4A44A, 0x6A9DE0, 0xB07AD0, 0x4AABB8, 0xD4D4D8,
		0x434645, 0xE89090, 0x7ECF9A, 0xE0BE6E, 0x8AB4E8, 0xC49AE0, 0x6EC2CC, 0xF0F0F2,
	},
}

var Light = Palette{
	Name:     "light",
	Surface0: Hex(0xFFFFFF), Surface1: Hex(0xFAFAFA), Surface2: Hex(0xF4F4F5), Surface3: Hex(0xE4E4E7),
	Sidebar: Hex(0xF4F4F5), SidebarHover: Hex(0xE4E4E7), SidebarSelected: Hex(0xD4D4D8),
	Fg: Hex(0x1A1A1E), Muted: Hex(0x71717A), ExtraMuted: Hex(0xA1A1AA),
	Border: Hex(0xE4E4E7), BorderAccent: Hex(0xD4D4D8),
	Accent: Hex(0x20744A), AccentBright: Hex(0x239956), Highlight: Hex(0xE4E4E7),
	Primary: Hex(0x18181B), PrimaryFg: Hex(0xFAFAFA),
	Destructive: Hex(0xB04138), Ring: Hex(0x18181B),
	DotRunning: Hex(0x299F51), DotExited: Hex(0xA1A1AA), DotDown: Hex(0xF12E2F),
	DotWaiting: Hex(0xD97706), DotDone: Hex(0x2563EB),
	Selection: Hex(0xC8E6D2),
	DiffAdded: Hex(0x16A34A), DiffRemoved: Hex(0xDC2626), DiffModified: Hex(0xCA8A04),
	DiffAddedBg: Hex(0xE6F4EA), DiffRemovedBg: Hex(0xFBE9E9),
	ANSI: [16]uint32{
		0x1A1A1E, 0xDC2626, 0x16A34A, 0xCA8A04, 0x2563EB, 0x9333EA, 0x0891B2, 0xD4D4D8,
		0x3F3F46, 0xEF4444, 0x22C55E, 0xF59E0B, 0x3B82F6, 0xA855F7, 0x06B6D4, 0xFAFAFA,
	},
}

func Hex(v uint32) color.RGBA {
	return color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}
}

// Colours are given to widgets as theme tokens, which resolve when the
// widget is laid out, so switching the theme recolours the window without
// rebuilding it. Paseo's extra steps ride on the theme as variables.
//
// The workspace's and the sidebar's fills are variables of their own, which
// a background image clears (gui's backdrop.go); SolidBg is the workspace's
// colour that stays, for what must cover what is under it.
//
// Under a theme not made of a palette, as the default one a probe lays a
// tree out under, the variables are the light palette's.
var (
	Surface0     = variable("surface-0", Light.Surface0)
	Surface1     = uitheme.Card
	Surface2     = uitheme.Muted
	Surface3     = variable("surface-3", Light.Surface3)
	Sidebar      = variable("sidebar-fill", Light.Sidebar)
	SolidBg      = uitheme.Bg
	SidebarSel   = variable("sidebar-selected", Light.SidebarSelected)
	Fg           = uitheme.Fg
	Muted        = uitheme.MutedFg
	ExtraMuted   = variable("extra-muted", Light.ExtraMuted)
	SegmentTrack = variable("segment-track", Light.segmentTrack())
	SegmentThumb = variable("segment-thumb", Light.segmentThumb())
	Border       = uitheme.Border
	BorderAccent = uitheme.InputBorder
	AccentBright = variable("accent-bright", Light.AccentBright)
	DotRunning   = variable("dot-running", Light.DotRunning)
	DotExited    = variable("dot-exited", Light.DotExited)
	DotDown      = variable("dot-down", Light.DotDown)
	DotWaiting   = variable("dot-waiting", Light.DotWaiting)
	DotDone      = variable("dot-done", Light.DotDone)

	DiffAdded     = variable("diff-added", Light.DiffAdded)
	DiffRemoved   = variable("diff-removed", Light.DiffRemoved)
	DiffModified  = variable("diff-modified", Light.DiffModified)
	DiffAddedBg   = variable("diff-added-bg", Light.DiffAddedBg)
	DiffRemovedBg = variable("diff-removed-bg", Light.DiffRemovedBg)

	// Hues tell sorts of thing apart, as a tool call's tile: the
	// terminal's colours, its bright ones in a dark theme, which stand
	// off a dark ground as the plain ones stand off a light one.
	HueGreen   = variable("hue-green", Hex(Light.ANSI[2]))
	HueYellow  = variable("hue-yellow", Hex(Light.ANSI[3]))
	HueBlue    = variable("hue-blue", Hex(Light.ANSI[4]))
	HueMagenta = variable("hue-magenta", Hex(Light.ANSI[5]))
	HueCyan    = variable("hue-cyan", Hex(Light.ANSI[6]))
)

// hue is the palette's terminal colour i (1 red … 6 cyan) as Hues take it.
func (p Palette) hue(i int) color.RGBA {
	if p.Dark {
		return Hex(p.ANSI[8+i])
	}
	return Hex(p.ANSI[i])
}

// segmentTrack and segmentThumb are the ground of a segmented control and of
// the choice made in it: a groove with the choice raised off it, which a dark
// theme does with light and a light one with white.
func (p Palette) segmentTrack() color.RGBA { return pick(p.Dark, p.Surface0, p.SidebarHover) }
func (p Palette) segmentThumb() color.RGBA { return pick(p.Dark, p.Highlight, p.Surface0) }

func pick(when bool, yes, no color.RGBA) color.RGBA {
	if when {
		return yes
	}
	return no
}

// variable is a colour of the palette's the theme carries by name, or
// fallback under one that carries none.
func variable(name string, fallback color.RGBA) uitheme.Color {
	return uitheme.Var(name).Or(fallback)
}

// Key carries the palette on the theme, for the terminal, which
// paints with concrete colours.
var Key = ggui.NewEnvKey[Palette]("mako palette")

// Theme maps a palette onto ggui's semantic tokens, so the stock
// controls (buttons, selects, dialogs, fields) match the custom chrome.
func Theme(p Palette) *uitheme.Theme {
	return ThemeScaled(p, 1)
}

// ThemeScaled maps a palette onto ggui's semantic tokens and scales control
// geometry (padding, gaps, radii, control and icon sizes) by scale. Text sizes
// remain unscaled here because ggui.TextScaleKey multiplies every resolved
// TextStyle.Size in Env.ResolveText.
func ThemeScaled(p Palette, scale float64) *uitheme.Theme {
	if !(scale > 0) {
		scale = 1
	}
	t := uitheme.Default()
	if p.Dark {
		t = uitheme.Dark()
	}
	t.Bg, t.Fg = p.Surface0, p.Fg
	t.Card, t.CardFg = p.Surface1, p.Fg
	t.Popover, t.PopoverFg = p.Surface0, p.Fg
	if p.Dark {
		t.Popover = p.Surface2
	}
	t.Primary, t.PrimaryFg = p.Primary, p.PrimaryFg
	t.Secondary, t.SecondaryFg = p.Surface2, p.Fg
	t.Muted, t.MutedFg = p.Surface2, p.Muted
	// Accent is what ggui lights the item under the pointer with, in menus,
	// selects and lists; it must stand off the popover they open on.
	t.Accent, t.AccentFg = p.Highlight, p.Fg
	t.Destructive, t.DestructiveFg = p.Destructive, Hex(0xFFFFFF)
	t.Border = p.Border
	t.InputBorder = p.BorderAccent
	// A field is a well in the card or popover it is on, told by its line as
	// much as by its ground.
	t.Input = p.Surface0
	t.Ring = p.Ring
	t.Selection = p.Selection
	t.Sidebar, t.SidebarFg = p.Sidebar, p.Fg
	t.SidebarAccent, t.SidebarAccentFg = p.SidebarHover, p.Fg
	t.SidebarBorder = p.Border
	t.Radius = 8 * scale
	if scale != 1 {
		t.Space *= scale
		t.ControlSize *= scale
		t.ControlGap *= scale
		t.IconSize *= scale
		t.MenuWidth *= scale
		t.ButtonPad = scaleInsets(t.ButtonPad, scale)
		t.FieldPad = scaleInsets(t.FieldPad, scale)
		t.ItemPad = scaleInsets(t.ItemPad, scale)
		t.CardPad = scaleInsets(t.CardPad, scale)
		t.PanelPad = scaleInsets(t.PanelPad, scale)
		t.TabPad = scaleInsets(t.TabPad, scale)
		t.Chat.BubblePadding = scaleInsets(t.Chat.BubblePadding, scale)
		t.Chat.QuestionChoicePadding = scaleInsets(t.Chat.QuestionChoicePadding, scale)
		t.Chat.QuestionGap *= scale
		t.Chat.QuestionChoiceGap *= scale
		t.Chat.QuestionTextGap *= scale
	}
	// A tip waits for the cursor to rest, as macOS's do, rather than
	// opening under every pass over the chrome.
	t.TooltipDelay = 700 * time.Millisecond
	t.Text.Size = 13
	t.Caption.Size = 12
	t = t.SetColor(Surface0, p.Surface0).
		SetColor(Sidebar, p.Sidebar).
		SetColor(Surface3, p.Surface3).
		SetColor(SidebarSel, p.SidebarSelected).
		SetColor(ExtraMuted, p.ExtraMuted).
		SetColor(SegmentTrack, p.segmentTrack()).
		SetColor(SegmentThumb, p.segmentThumb()).
		SetColor(AccentBright, p.AccentBright).
		SetColor(DotRunning, p.DotRunning).
		SetColor(DotExited, p.DotExited).
		SetColor(DotDown, p.DotDown).
		SetColor(DotWaiting, p.DotWaiting).
		SetColor(DotDone, p.DotDone).
		SetColor(DiffAdded, p.DiffAdded).
		SetColor(DiffRemoved, p.DiffRemoved).
		SetColor(DiffModified, p.DiffModified).
		SetColor(DiffAddedBg, p.DiffAddedBg).
		SetColor(DiffRemovedBg, p.DiffRemovedBg).
		SetColor(HueGreen, p.hue(2)).
		SetColor(HueYellow, p.hue(3)).
		SetColor(HueBlue, p.hue(4)).
		SetColor(HueMagenta, p.hue(5)).
		SetColor(HueCyan, p.hue(6))
	if !p.Dark {
		// A row lit by the pointer lets the fill it has while selected show
		// through, as in a dark theme: ggui's light one is opaque, and hides
		// the selection of a row just clicked until the pointer leaves it.
		t = ui.ButtonGhost.Patch(t, func(_ *uitheme.Theme, s *ui.ButtonStyle) {
			s.Hover = uitheme.Fade(p.SidebarSelected, .5)
		})
	}
	return t.Set(Key, p)
}

func scaleInsets(in ggui.EdgeInsets, scale float64) ggui.EdgeInsets {
	return ggui.EdgeInsets{
		Top:    in.Top * scale,
		Right:  in.Right * scale,
		Bottom: in.Bottom * scale,
		Left:   in.Left * scale,
	}
}

// HighContrast returns a copy of p with stronger foreground, muted-text,
// border, and focus-ring contrast for operating system high-contrast mode.
func HighContrast(p Palette) Palette {
	if p.Dark {
		p.Fg = Hex(0xFFFFFF)
		p.Muted = Hex(0xD4D8D7)
		p.ExtraMuted = Hex(0xB0B5B4)
		p.Border = Hex(0x5A6260)
		p.BorderAccent = Hex(0x788280)
		p.Ring = Hex(0xFFFFFF)
		return p
	}
	p.Fg = Hex(0x000000)
	p.Muted = Hex(0x3F3F46)
	p.ExtraMuted = Hex(0x52525B)
	p.Border = Hex(0x71717A)
	p.BorderAccent = Hex(0x3F3F46)
	p.Ring = Hex(0x000000)
	return p
}

// Pick picks the palette a theme preference names: one of the
// user's themes, light, dark, or the one that follows the desktop's
// appearance for "system" and a theme that is gone.
func Pick(pref string, systemDark bool, custom map[string]Palette) Palette {
	switch pref {
	case "light":
		return Light
	case "dark":
		return Dark
	}
	if p, ok := custom[pref]; ok {
		return p
	}
	if systemDark {
		return Dark
	}
	return Light
}
