package gui

import (
	"image/color"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
)

// Settings ▸ Appearance: the theme, the user's own themes and their
// colours, terminal typography and cursor, panes, and background images.

// setAdaptiveTitles saves whether this node's daemon keeps automatic thread
// titles on the current topic.
func (m *model) setAdaptiveTitles(on bool) {
	base := m.cfg.AdaptiveTitles
	signal.Set(m.settings.AdaptiveTitles, on)
	m.editConfig("adaptive_titles", func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		doc.Config.AdaptiveTitles = config.MergeAdaptiveTitles(base, on, doc.Config.AdaptiveTitles, &rep)
		doc.MarkSection("adaptive_titles")
		return rep, nil
	}, func(dst, saved *config.Config) { dst.AdaptiveTitles = saved.AdaptiveTitles }, nil)
}

func appearanceSettings(m *model) ggui.Widget {
	theme := ui.Select(prefField(m, func(p *prefs) *string { return &p.Theme })).
		BindOptions(ggui.Map(m.Themes, skin.Names)).Format(themeLabel).Name(T("Theme"))
	corner := ui.Select(prefField(m, func(p *prefs) *string { return &p.UsageCorner })).
		Options(usageCorners).Format(func(s string) string { return T(usageCornerLabels[s]) }).Name(T("Overlay position")).
		BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return !p.UsageOverlay }))
	usageMode := ui.Select(prefField(m, func(p *prefs) *string { return &p.UsageDisplay })).
		Options(usageDisplays).Format(func(s string) string { return T(usageDisplayLabels[s]) }).Name(T("Limit display")).
		BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return !p.UsageOverlay }))
	adaptiveTitles := ggui.Bind(
		func(read ggui.Read) bool { return read.Get(m.settings.AdaptiveTitles) },
		func(_ ggui.UI, v bool) { m.setAdaptiveTitles(v) },
	)
	size := prefField(m, func(p *prefs) *float64 { return &p.FontSize })
	lineHeight := prefField(m, func(p *prefs) *float64 { return &p.LineHeight })
	scrollback := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.Prefs).Scrollback) },
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs { p.Scrollback = int(v); return p.normalized() })
		},
	)
	chatSize := prefField(m, func(p *prefs) *float64 { return &p.ChatFontSize })
	chatWidth := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.Prefs).ChatMaxWidth) },
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs { p.ChatMaxWidth = int(math.Round(v)); return p.normalized() })
		},
	)
	uiScale := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.Prefs).UIScale) },
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs { p.UIScale = int(math.Round(v)); return p.normalized() })
		},
	)
	isDefaultScale := ggui.Map(m.Prefs, func(p prefs) bool { return p.UIScale == defaultUIScale })
	uiFontOpts := ggui.Derived(func(read ggui.Read) []string {
		var cat fontCatalog
		if m.Fonts != nil {
			cat = read.Get(m.Fonts)
		}
		return uiFontOptions(cat, read.Get(m.Prefs).UIFont)
	}).WithEqual(slices.Equal)
	monoOpts := func(current func(prefs) string) ggui.Readable[[]string] {
		return ggui.Derived(func(read ggui.Read) []string {
			var cat fontCatalog
			if m.Fonts != nil {
				cat = read.Get(m.Fonts)
			}
			return monoFontOptions(cat, current(read.Get(m.Prefs)))
		}).WithEqual(slices.Equal)
	}
	uiFont := ui.Combobox(prefField(m, func(p *prefs) *string { return &p.UIFont })).
		BindOptions(uiFontOpts).Format(fontOptionLabel).Placeholder(T("System default")).Name(T("UI font"))
	codeFont := ui.Combobox(prefField(m, func(p *prefs) *string { return &p.CodeFont })).
		BindOptions(monoOpts(func(p prefs) string { return p.CodeFont })).Format(fontOptionLabel).Placeholder(T("System default")).Name(T("Code font"))
	sameAsCode := func(name string) string {
		if strings.TrimSpace(name) == "" {
			return T("Same as code font")
		}
		return name
	}
	termFont := ui.Combobox(prefField(m, func(p *prefs) *string { return &p.TerminalFont })).
		BindOptions(monoOpts(func(p prefs) string { return p.TerminalFont })).Format(sameAsCode).Placeholder(T("Same as code font")).Name(T("Terminal font"))
	cursor := ui.Select(prefField(m, func(p *prefs) *string { return &p.CursorStyle })).
		Options([]string{"block", "bar", "underline"}).
		Format(func(s string) string { return T(cursorLabels[s]) }).Name(T("Cursor style"))
	actions := widget.Row(
		ui.Button(T("Duplicate"), signal.Action(m.duplicateTheme)).Outline(),
		ui.Button(T("Delete"), signal.Action(m.deleteTheme)).Outline().BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return skin.IsBuiltin(p.Theme) })),
		ui.Button(T("Open folder"), signal.Action(openFolder(themesDir))).Ghost(),
		ui.Button(T("Reload"), signal.Action(m.reloadThemes)).Ghost(),
	).Gap(6)
	return widePage(T("Appearance"), T("The window's theme, terminal, panes and background images."),
		section(T("Theme"),
			card(
				row(T("Theme"), T("System follows the desktop's light or dark appearance."), widget.Box(theme).Width(200)),
				stackedRow(T("Your themes"), T("A theme of your own starts as a copy of another and keeps its colours in the themes folder, as JSON you can edit or share."), actions),
			),
			themeEditor(m),
		),
		section(T("Interface"),
			card(
				row(T("UI scale"), Tf("Scale the entire interface from %d%% to %d%%, or use the zoom shortcuts.", minUIScale, maxUIScale),
					widget.Row(
						widget.Box(ui.Slider(uiScale, minUIScale, maxUIScale).Step(5).Name(T("UI scale"))).Width(160),
						widget.Box(ggui.View(uiScale, func(v float64) ggui.Widget {
							return muted(widget.Text(Tf("%d%%", int(math.Round(v)))).Size(12.5))
						})).Width(44),
						ui.Button(T("Reset"), signal.Action(m.zoomReset)).Ghost().BindDisabled(isDefaultScale),
					).Gap(8).Align(widget.AlignCenter)),
				row(T("Compact chat"), T("Start with a single-line message box and show model controls below it."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.CompactChat }), "").Name(T("Compact chat"))),
				row(T("Auto-refresh session titles"), T("Rename sessions as their topic changes, in every space. Names you choose yourself are kept."),
					ui.Switch(adaptiveTitles, "").Name(T("Auto-refresh session titles"))),
				row(T("Tool activity"), T("Choose how much tool activity appears in chat. Change it temporarily from the chat menu."),
					widget.Box(ui.Select(prefField(m, func(p *prefs) *string { return &p.ToolActivity })).Options(activityLevels).Format(activityLabel).Name(T("Tool activity"))).Width(200)),
				row(T("Tool images"), T("Show the images tools give back, such as screenshots, in chat. When off, open a call to see its images."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.ToolImages }), "").Name(T("Tool images"))),
				row(T("Chat font size"), T("Base text size for conversations and the message box, before UI scaling."),
					widget.Row(
						widget.Box(ui.NumberInput(chatSize).Range(minFontSize, maxFontSize).Step(1).Name(T("Chat font size"))).Width(140),
						ui.Button(T("Reset"), func(turn ggui.UI) { turn.Set(chatSize, defaultChatFontSize) }).Ghost().
							BindDisabled(ggui.Map(chatSize, func(v float64) bool { return v == defaultChatFontSize })),
					).Gap(8).Align(widget.AlignCenter)),
				row(T("Maximum chat width"), T("Limit the width of the conversation and message box in pixels, including side margins."),
					widget.Row(
						widget.Box(ui.NumberInput(chatWidth).Range(minChatMaxWidth, maxChatMaxWidth).Step(50).Name(T("Maximum chat width"))).Width(140),
						ui.Button(T("Reset"), func(turn ggui.UI) { turn.Set(chatWidth, defaultChatMaxWidth) }).Ghost().
							BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return p.ChatMaxWidth == defaultChatMaxWidth })),
					).Gap(8).Align(widget.AlignCenter)),
				row(T("Always show scrollbars"), T("Keep scrollbars visible after scrolling stops."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.AlwaysShowScrollbars }), "").Name(T("Always show scrollbars"))),
				row(T("UI font"), T("Font family for the interface. System default uses the platform's interface font."),
					widget.Row(
						widget.Box(uiFont).Width(220),
						ui.Button(T("Reload"), signal.Action(m.reloadFonts)).Ghost(),
					).Gap(6).Align(widget.AlignCenter)),
				row(T("Code font"), T("Monospaced font for code editors, diffs, code blocks and what tools print. System default uses the platform's monospaced font."),
					widget.Box(codeFont).Width(220)),
			),
		),
		responsiveGrid(settingsTwoCol, 2, settingsColumnGap, pageGap,
			section(T("Panes"),
				card(
					row(T("Glow round the current pane"), T("A faint glow of the accent round the edge of the pane you are in, under its tabs, to tell it at a glance among split panes."),
						ui.Switch(prefField(m, func(p *prefs) *bool { return &p.PaneGlow }), "").Name(T("Glow round the current pane"))),
					row(T("Swap sidebars"), T("Move the sessions sidebar to the right and the panel with Files, Agents, and Source Control to the left in the standard workspace layout."),
						ui.Switch(prefField(m, func(p *prefs) *bool { return &p.SwapSidebars }), "").Name(T("Swap sidebars"))),
				),
			),
			section(T("Agent usage"),
				card(
					row(T("Show usage overlay"), T("Float an agent session's context and its account's 5-hour and weekly limits over its terminal and chat, for agents that report them."),
						ui.Switch(prefField(m, func(p *prefs) *bool { return &p.UsageOverlay }), "").Name(T("Show usage overlay"))),
					row(T("Overlay position"), T("The corner of the session the overlay sits in."), widget.Box(corner).Width(160)),
					row(T("Limit display"), T("Show account limits as percentage used or remaining."), widget.Box(usageMode).Width(160)),
					row(T("Auto-refresh account quotas"), T("Fetch account quotas automatically when connected and every 3 minutes while Account usage & quotas is open."),
						ui.Switch(prefField(m, func(p *prefs) *bool { return &p.AccountUsageAutoRefresh }), "").Name(T("Auto-refresh account quotas"))),
				),
			),
		),
		section(T("Terminal"),
			responsiveGrid(settingsTwoCol, 2, settingsColumnGap, sectionGap,
				card(
					row(T("Terminal font"), T("Monospaced font for terminals. Same as code font follows the code font."),
						widget.Box(termFont).Width(220)),
					row(T("Font size"), T("In points, for every terminal."),
						widget.Box(ui.NumberInput(size).Range(minFontSize, maxFontSize).Step(1).Name(T("Font size"))).Width(120)),
					row(T("Line height"), T("Space between rows, as a multiple of the font size."),
						widget.Row(
							widget.Box(ui.Slider(lineHeight, minLineHeight, maxLineHeight).Step(0.05).Name(T("Line height"))).Width(160),
							widget.Box(widget.Textf("%.2f×", lineHeight).Size(12.5).Color(skin.Muted)).Width(44),
						).Gap(10)),
					row(T("Scrollback"), T("Lines each terminal keeps above the screen."),
						widget.Box(ui.NumberInput(scrollback).Range(minScrollback, maxScrollback).Step(1000).Name(T("Scrollback"))).Width(140)),
				),
				card(
					row(T("Cursor style"), T("The shape shown until a program asks for its own."), widget.Box(cursor).Width(160)),
					row(T("Cursor blink"), "", ui.Switch(prefField(m, func(p *prefs) *bool { return &p.CursorBlink }), "").Name(T("Cursor blink"))),
					row(T("Copy on select"), T("Put selected text on the clipboard as soon as the drag ends."),
						ui.Switch(prefField(m, func(p *prefs) *bool { return &p.CopyOnSelect }), "").Name(T("Copy on select"))),
					row(T("Terminal background blur"), T("Softens the session background image behind the terminal. Terminal text and chat stay sharp."),
						ui.Switch(prefField(m, func(p *prefs) *bool { return &p.TerminalBackgroundBlur }), "").Name(T("Terminal background blur"))),
				),
			),
		),
		section(T("Background"),
			responsiveGrid(1140, 2, settingsColumnGap, sectionGap,
				card(backdropRows(m, T("Window"), T("Apply an image to the sidebar and workspace. Enable Overlay to draw it over the interface."), windowBackdrop)...),
				card(backdropRows(m, T("Sessions"), T("Apply an image to each terminal and chat. Enable Overlay to draw it over the text."), sessionBackdrop)...),
			),
		),
		shadersSettings(m),
		botAvatarSettings(m),
	)
}

// themeLabel names a theme: the app's own in the window's language, the
// user's by their names.
func themeLabel(name string) string {
	if skin.IsBuiltin(name) {
		return T(themeLabels[name])
	}
	return name
}

// themeEditor is the colours of the theme in use: fields to change them
// for a theme of the user's, a swatch of them for one of the app's. It
// starts again when another theme is chosen or the themes are read again,
// not as a colour changes, so the field being typed in keeps its place.
func themeEditor(m *model) ggui.Widget {
	name := ggui.Map(m.Prefs, func(p prefs) string { return p.Theme })
	return ggui.Reactive(func() ggui.Widget {
		theme := signal.Get(name)
		signal.Get(m.ThemesRead)
		p, ok := signal.Peek(m.Themes)[theme]
		if !ok {
			return themeSwatch(m.themePalette())
		}
		var groups, rows []ggui.Widget
		for i, c := range skin.Colors {
			rows = append(rows, colorRow(m, theme, c, p))
			if i == len(skin.Colors)-1 || skin.Colors[i+1].Group != c.Group {
				groups = append(groups, section(T(c.Group), colorCard(rows...)))
				rows = nil
			}
		}
		return ggui.Provide(settingsGutterKey, float64(0), widget.Column(groups...).Gap(20).Stretch())
	})
}

// colorCard lays out a theme group's colour rows in one column when narrow,
// two columns on medium widths, and three columns on wide screens.
func colorCard(rows ...ggui.Widget) ggui.Widget {
	grid := responsiveColumns(func(w float64) int {
		switch {
		case w >= 1120:
			return 3
		case w >= 680:
			return 2
		default:
			return 1
		}
	}, 12, 2, rows...)
	return widget.Box(grid).Pad(6, 4).Fill(skin.Surface1).Border(1, skin.Border).Radius(10)
}

// colorRow is one colour of a theme: its swatch and its hex, saved to the
// theme as soon as the hex is whole.
func colorRow(m *model, theme string, c skin.Color, p skin.Palette) ggui.Widget {
	value := ggui.State(skin.HexString(c.Get(p)))
	signal.Watch(value, func(s string) {
		if v, ok := skin.ParseHex(s); ok {
			m.setThemeColor(theme, c, v)
		}
	})
	swatch := ggui.View(value, func(s string) ggui.Widget {
		box := widget.EmptyBox().Size(22, 22).Radius(5).Border(1, skin.Border)
		if v, ok := skin.ParseHex(s); ok {
			box = box.Fill(v)
		}
		return box
	})
	label := colorLabel(c)
	// Tighter than a setting's row: a theme has some fifty colours.
	return widget.Box(widget.Row(
		widget.Expanded(widget.Text(label).Size(13)),
		swatch,
		widget.Box(ui.TextField(value).Name(label)).Width(96),
	).Gap(8).Align(widget.AlignCenter)).Pad(5, 12, 5, 16)
}

// colorLabel is a colour's name in the window's language.
func colorLabel(c skin.Color) string {
	if strings.HasPrefix(c.Key, "ansi-bright-") {
		return Tf("Bright %s", T(c.Label))
	}
	return T(c.Label)
}

// themeSwatch shows a palette's colours, for a theme that cannot be
// changed: the surfaces in order, then the terminal's sixteen.
func themeSwatch(p skin.Palette) ggui.Widget {
	var surfaces []ggui.Widget
	for _, c := range []color.RGBA{p.Sidebar, p.Surface0, p.Surface1, p.Surface2, p.Surface3} {
		surfaces = append(surfaces, widget.EmptyBox().Size(40, 26).Radius(6).Fill(c).Border(1, skin.Border))
	}
	var ansi []ggui.Widget
	for _, c := range p.ANSI {
		ansi = append(ansi, widget.EmptyBox().Size(20, 20).Radius(4).Fill(skin.Hex(c)))
	}
	return card(
		row(T("Surfaces"), T("Duplicate the theme to change its colours."), widget.Row(surfaces...).Gap(6)),
		row(T("Terminal colours"), "", widget.Wrap(
			widget.Row(ansi[:8]...).Gap(4),
			widget.Row(ansi[8:]...).Gap(4),
		).Gap(4).RunGap(4)),
	)
}

// setThemeColor changes one colour of a theme of the user's, and saves it.
func (m *model) setThemeColor(theme string, c skin.Color, v color.RGBA) {
	themes := signal.Peek(m.Themes)
	p, ok := themes[theme]
	if !ok || c.Get(p) == v {
		return
	}
	c.Set(&p, v)
	themes = maps.Clone(themes)
	themes[theme] = p
	signal.Set(m.Themes, themes)
	m.writeTheme(theme, p)
}

// duplicateTheme makes a theme of the user's from the one in use, and
// chooses it.
func (m *model) duplicateTheme() {
	themes := signal.Peek(m.Themes)
	p := skin.Pick(signal.Peek(m.Prefs).Theme, signal.Peek(ggui.SystemDark()), themes)
	name := skin.NewName(themes)
	p.Name = name
	m.writeTheme(name, p)
	themes = maps.Clone(themes)
	themes[name] = p
	signal.Set(m.Themes, themes)
	signal.Update(m.Prefs, func(pr prefs) prefs { pr.Theme = name; return pr })
}

// deleteTheme removes the theme of the user's in use, and goes back to the
// system's.
func (m *model) deleteTheme() {
	name := signal.Peek(m.Prefs).Theme
	if skin.IsBuiltin(name) {
		return
	}
	m.deleteThemeFile(name, func() {
		signal.Update(m.Prefs, func(pr prefs) prefs { pr.Theme = "system"; return pr })
		m.reloadThemes()
	})
}

// openFolder shows the folder dir names in the desktop's file manager,
// made first when it is not there.
func openFolder(dir func() (string, error)) func() {
	return func() {
		go func() {
			if d, err := dir(); err == nil && os.MkdirAll(d, 0o700) == nil {
				_ = callOpenURL(d)
			}
		}()
	}
}

// backdropRows are a background image's settings: the file, and, once
// there is one, where it goes and how much of it shows through the theme,
// beside a preview of the window with it.
func backdropRows(m *model, title, hint string, slot backdropSlot) []ggui.Widget {
	path := prefField(m, func(p *prefs) *string { return &slot.of(p).Image })
	browse := browseButton(path, func(d platform.Dialogs) (string, error) {
		return d.OpenFile(platform.FileDialog{Title: title, Filters: []platform.FileFilter{
			{Name: T("Images"), Extensions: []string{"png", "jpg", "jpeg", "gif", "webp"}},
		}})
	})
	none := ggui.Map(path, func(s string) bool { return s == "" })
	clear := ui.Button(T("Remove"), func(turn ggui.UI) { turn.Set(path, "") }).Ghost().BindDisabled(none)
	return []ggui.Widget{
		stackedRow(title, hint, widget.Row(
			widget.Expanded(ui.TextField(path).Placeholder("~/Pictures/background.jpg").Name(title)),
			browse, clear,
		).Gap(8)),
		ggui.Reactive(func() ggui.Widget {
			if signal.Get(none) {
				return widget.EmptyBox()
			}
			return backdropPlacement(m, slot)
		}),
	}
}

// Labels of the fits and positions, translated where shown.
var (
	backdropFitLabels = map[string]string{
		"cover": "Cover", "contain": "Contain", "fill": "Stretch", "repeat": "Tile",
	}
	backdropPositionLabels = map[string]string{
		"top-left": "Top left", "top": "Top", "top-right": "Top right",
		"left": "Left", "center": "Centre", "right": "Right",
		"bottom-left": "Bottom left", "bottom": "Bottom", "bottom-right": "Bottom right",
	}
)

// The preview's width, and the bounds of its height, which otherwise takes
// the shape of what the image was last under.
const (
	backdropPreviewWidth                               = 176
	backdropPreviewMinHeight, backdropPreviewMaxHeight = 88, 132
)

// backdropPlacement is where the slot's image goes: a preview of it whose
// nine zones pick its position, beside its fit, size and margins, and
// how much of it shows through the theme's colours.
func backdropPlacement(m *model, slot backdropSlot) ggui.Widget {
	length := func(f func(*backdrop) *float64, placeholder, name string) ggui.Widget {
		return lengthField(prefField(m, func(p *prefs) *float64 { return f(slot.of(p)) }), placeholder, name)
	}
	line := func(label string, controls ...ggui.Widget) ggui.Widget {
		return widget.Row(append([]ggui.Widget{widget.Box(muted(widget.Text(label).Size(12.5))).Width(52)}, controls...)...).
			Gap(6).Align(widget.AlignCenter)
	}
	opacity := prefField(m, func(p *prefs) *float64 { return &slot.of(p).Opacity })
	enabled := prefField(m, func(p *prefs) *bool { return &slot.of(p).Overlay.Enabled })
	fit := ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &slot.of(p).Fit })).
		Options(backdropFits).Format(func(s string) string { return T(backdropFitLabels[s]) }).Name(T("Fit"))
	// Reset puts all but the image back as a new one starts.
	reset := ui.Button(T("Reset"), func(turn ggui.UI) {
		turn.Update(m.Prefs, func(p prefs) prefs {
			b := slot.of(&p)
			image := b.Image
			*b = defaultBackdrop()
			b.Image = image
			return p
		})
	}).Ghost()
	controls := widget.Column(
		line(T("Fit"), fit),
		line(T("Size"),
			length(func(b *backdrop) *float64 { return &b.Width }, T("Width"), T("Width")),
			length(func(b *backdrop) *float64 { return &b.Height }, T("Height"), T("Height"))),
		line(T("Margins"),
			length(func(b *backdrop) *float64 { return &b.MarginX }, T("Horizontal"), T("Horizontal margin")),
			length(func(b *backdrop) *float64 { return &b.MarginY }, T("Vertical"), T("Vertical margin"))),
		line(T("Opacity"),
			widget.Expanded(widget.Box(ui.Slider(opacity, 0, 1).Step(0.05).Name(T("Image opacity"))).MaxWidth(200)),
			widget.Box(ggui.View(opacity, func(v float64) ggui.Widget {
				return muted(widget.Text(Tf("%d%%", int(v*100+0.5))).Size(12.5))
			})).Width(36), reset),
		line(T("Overlay"), ui.Switch(enabled, "").Name(T("Image overlay"))),
		ggui.If(enabled, func() ggui.Widget {
			mode := prefField(m, func(p *prefs) *string { return &slot.of(p).Overlay.Mode })
			return line(T("Blend"), widget.Box(ui.Select(mode).Options(backdropModes).Format(backdropModeLabel).Name(T("Blend mode"))).Width(152))
		}),
	).Gap(8).Stretch()
	preview := backdropPreview(m, slot)
	return widget.Box(widget.Responsive(510,
		widget.Row(preview, widget.Expanded(controls)).Gap(20).Align(widget.AlignCenter),
		widget.Column(widget.Center(preview), controls).Gap(14).Stretch(),
	)).Pad(12, 16)
}

func backdropModeLabel(mode string) string {
	switch mode {
	case "multiply":
		return T("Multiply")
	case "screen":
		return T("Screen")
	case "overlay":
		return T("Overlay")
	case "soft-light":
		return T("Soft light")
	case "darken":
		return T("Darken")
	case "lighten":
		return T("Lighten")
	case "difference":
		return T("Difference")
	default:
		return T("Normal")
	}
}

// lengthField edits a length in pixels as plain digits, empty for 0, which
// shows the placeholder naming it: a size that follows the fit, or no
// margin. What is not a number is not taken.
func lengthField(b ggui.Binding[float64], placeholder, name string) ggui.Widget {
	text := ggui.Bind(
		func(read ggui.Read) string {
			if v := read.Get(b); v > 0 {
				return strconv.Itoa(int(v))
			}
			return ""
		},
		func(turn ggui.UI, s string) {
			if s = strings.TrimSpace(s); s == "" {
				turn.Set(b, 0)
			} else if v, err := strconv.Atoi(s); err == nil {
				turn.Set(b, float64(min(max(v, 0), maxBackdropLength)))
			}
		},
	)
	return widget.Box(ui.TextField(text).Placeholder(placeholder).Name(name)).Width(64)
}

// backdropPreview is the slot's image over the theme as it would be under
// the window or a session, shrunk to the preview's width; a click in one
// of its nine zones puts the image there.
func backdropPreview(m *model, slot backdropSlot) ggui.Widget {
	seen := m.chrome.backdropSeenSize(slot)
	if seen.W <= 0 || seen.H <= 0 {
		seen = ggui.Sz(1280, 800)
	}
	scale := backdropPreviewWidth / seen.W
	height := min(max(seen.H*scale, backdropPreviewMinHeight), backdropPreviewMaxHeight)
	position := prefField(m, func(p *prefs) *string { return &slot.of(p).Position })
	sample := widget.Center(widget.Text("Aa").Size(26).Color(skin.Fg))
	view := widget.Box(widget.Stack(backdropSurface(m, slot, sample, ggui.Const(false), scale, nil), positionZones(position))).Fill(skin.SolidBg)
	return widget.Box(view).Size(backdropPreviewWidth, height).Border(1, skin.Border).Radius(6)
}

// positionZones are nine buttons in thirds of their room, one a position,
// each a dot over the image, the chosen one larger and coloured.
func positionZones(value ggui.Binding[string]) ggui.Widget {
	var z thirds
	for i, pos := range backdropPositions {
		chosen := ggui.Map(value, func(s string) bool { return s == pos })
		dot := ggui.Reactive(func() ggui.Widget {
			on := signal.Get(chosen)
			d := pick(on, 9.0, 5.0)
			return widget.EmptyBox().Size(d, d).Radius(d/2).Border(1, color.RGBA{A: 0x70}).
				Fill(pick[color.Color](on, skin.AccentBright, color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xb0}))
		})
		b := ui.ButtonWith(widget.Center(dot), func(turn ggui.UI) { turn.Set(value, pos) }).Ghost().Pad(0).Radius(4).
			Name(T(backdropPositionLabels[pos]))
		z[i] = ui.Tooltip(b, T(backdropPositionLabels[pos]))
	}
	return surface.Widget(&z)
}

// thirds lays nine widgets out in a three-by-three grid filling its room.
type thirds [9]ggui.Widget

func (t *thirds) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := c.Max()
	for _, w := range t {
		ggui.MeasureWidget(w, ggui.Tight(ggui.Sz(size.W/3, size.H/3)), env)
	}
	return size
}

func (t *thirds) Paint(dst *ggui.Canvas, r ggui.Rect) {
	w, h := r.Size.W/3, r.Size.H/3
	for i, c := range t {
		dst.Paint(c, ggui.Rct(ggui.Pt(r.Origin.X+float64(i%3)*w, r.Origin.Y+float64(i/3)*h), ggui.Sz(w, h)))
	}
}
