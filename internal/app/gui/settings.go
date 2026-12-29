package gui

import (
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// The settings are a dialog over the window: a sidebar searches them and
// lists the pages (settingsnav.go), and each page is columns of titled cards
// whose rows put a title and a hint on the left and the control on the right.
//
// App settings (gui.json) apply as they change. This node's settings are the
// daemon's config.json, edited as a draft and saved together, since the
// daemon reads them only when it starts: while the draft holds anything to
// save, a bar to save it stays under every page.

// The choices of the settings' toggles, by value, in English for T.
var (
	themeLabels        = map[string]string{"system": "System", "light": "Light", "dark": "Dark"}
	cursorLabels       = map[string]string{"block": "Block", "bar": "Bar", "underline": "Underline"}
	daemonModeLabels   = map[string]string{"auto": "Auto", "external": "External"}
	daemonOnQuitLabels = map[string]string{
		daemonOnQuitKeep:    "Keep running",
		daemonOnQuitAsk:     "Ask when quitting",
		daemonOnQuitStop:    "Stop daemon (keep sessions)",
		daemonOnQuitStopAll: "Stop daemon and sessions",
	}
	updateChannelLabels = map[string]string{
		updateChannelStable: "Stable",
		updateChannelBeta:   "Beta",
	}
	openViewLabels  = map[string]string{openTerminal: "Terminal", openChat: "Chat"}
	openLinksLabels = map[string]string{
		openLinksLoopbackOnly: "Dev servers",
		openLinksInApp:        "In-app",
		openLinksExternal:     "External",
	}
)

// The settings dialog's size, short of a window smaller than it.
const (
	// Wide enough that a page's sections stand in two columns.
	settingsDialogWidth  = 1320
	settingsDialogHeight = 860
	settingsNavWidth     = 232
)

// settingsDialog is the settings, over the window: their sections beside
// the one shown, or what a search of them found.
func settingsDialog(m *model) ggui.Widget {
	open := ggui.Bind(
		func(read ggui.Read) bool { return read.Get(m.settings.Page) == "settings" },
		func(turn ggui.UI, v bool) {
			if !v {
				m.settings.leaveSettings()
			}
		},
	)
	body := ggui.If(open, func() ggui.Widget { return settingsBody(m) })
	return surface.Present(open, ui.Dialog("", body).Compact().Width(settingsDialogWidth).Name(T("Settings")))
}

// settingsBody is the dialog's inside, rounded as the dialog is so that
// its two sides' fills keep to its corners.
func settingsBody(m *model) ggui.Widget {
	target := ggui.Derived(func(read ggui.Read) settingsView {
		v := settingsView{Section: canonicalSettingsSection(read.Get(m.settings.Section))}
		if t := read.Get(m.settings.Target); t.Section == v.Section {
			v.Target = t
		}
		return v
	})
	searching := ggui.Map(m.settings.Query, func(q string) bool { return strings.TrimSpace(q) != "" })
	page := ggui.Remount(target, func(_ ggui.Build, v settingsView) ggui.Widget {
		content := settingsContent(m, v.Section)
		if v.Target.Title != "" {
			content = ggui.Provide(settingsTargetKey, T(v.Target.Title), content)
		}
		content = widget.Column(settingsHead(m, v.Section), content).Gap(pageGap).Stretch()
		return skin.Scroll(widget.Padding(content, 32, 40))
	})
	content := ggui.View(searching, func(on bool) ggui.Widget {
		if on {
			return settingsResults(m)
		}
		return page
	})
	return ggui.Reactive(func() ggui.Widget {
		radius := signal.Get(m.appearance).theme.RadiusLg
		// Round each side's outer corners directly instead of Clip() on the
		// full 1320x860 dialog box: ClipRoundedInset would allocate an ~18 MB
		// offscreen layer and block TextInput caret offload for Search and all
		// settings fields.
		body := widget.Box(widget.Row(
			settingsSidebar(m, radius),
			vline(),
			widget.Expanded(widget.Box(widget.Column(widget.Expanded(content), saveBarRounded(m, radius)).Stretch()).
				Fill(skin.Surface0).Corners(ggui.Corners{TopRight: radius, BottomRight: radius})),
		).Stretch()).Height(settingsDialogHeight)
		return ggui.FromFuncs(body.Layout, func(dst *ggui.Canvas, r ggui.Rect) {
			dst.OnEscape(m.settingsEscape)
			dst.Paint(body, r)
		})
	})
}

// settingsEscape is Escape in the settings, which a popup over them takes
// first: in the search, it clears what is typed; in another field, it is
// the field's, which keeps what is typed in it; else it closes them.
func (m *model) settingsEscape() {
	if host := ggui.CurrentHost(); host != nil {
		if sem := host.Semantics(); sem != nil {
			if f, ok := sem.Focused(); ok {
				switch f.Role {
				case ggui.RoleTextField, ggui.RoleSpinButton, ggui.RoleCombobox:
					if f.Name != T("Search settings") {
						return
					}
					if signal.Peek(m.settings.Query) != "" {
						signal.Set(m.settings.Query, "")
						return
					}
				}
			}
		}
	}
	m.settings.leaveSettings()
}

// settingsView is the settings page shown: its section, and the setting a
// search led to on it.
type settingsView struct {
	Section string
	Target  settingsMark
}

// settingsMark is a setting a search led to: its section and its title,
// in English. Seq tells a second visit to the same one from the first.
type settingsMark struct {
	Section, Title string
	Seq            int
}

// settingsContent is section id's settings, under its page's head.
func settingsContent(m *model, id string) ggui.Widget {
	switch id {
	case "appearance":
		return themeSettings(m)
	case "text":
		return textSettings(m)
	case "chat":
		return chatSettings(m)
	case "terminal":
		return terminalSettings(m)
	case "avatars":
		return botAvatarSettings(m)
	case "browser":
		return browserSettings(m)
	case "shortcuts":
		return shortcutsSettings(m)
	case "terminalkeys":
		return terminalKeysSettings()
	case "sequences":
		return keySequencesSettings(m)
	case "spaces":
		return spacesSettings(m)
	case "agents":
		return agentSettings(m)
	case "instructions":
		return instructionSettings(m)
	case "teams":
		return teamSettings(m)
	case "usage":
		return usageSettings(m)
	case "models":
		return providerSettings(m)
	case "permissions":
		return permissionSettings(m)
	case "metaprompts":
		return metaPromptSettings(m)
	case "skills":
		return skillSettings(m)
	case "routines":
		return routineSettings(m)
	case pluginsSection:
		return installedAddons(m)
	case addonStoresSection:
		return browseAddons(m)
	case addonSourcesSection:
		return addonSources(m)
	case "devices":
		return deviceSettings(m)
	case "computer":
		return computerSettings(m)
	case "sync":
		return syncSettings(m)
	case "network":
		return networkSettings(m)
	case "diagnostics":
		return diagnosticsSettings(m)
	case "developer":
		return developerSettings(m)
	case "about":
		return aboutSettings(m)
	}
	return generalSettings(m)
}

// Building blocks -------------------------------------------------------------

// card groups rows on a raised surface, a hairline between each.
func card(rows ...ggui.Widget) ggui.Widget {
	return widget.Box(ruled(rows...)).Fill(skin.Surface1).Border(1, skin.Border).Radius(10)
}

// ruled is rows one under another, a hairline between those that show.
func ruled(rows ...ggui.Widget) ggui.Widget {
	return surface.Widget(&settingsColumn{items: rows, ruled: true})
}

// row is one setting: what it is on the left, its control on the right.
func row(title, hint string, control ggui.Widget) ggui.Widget {
	text := []ggui.Widget{widget.Text(title).Size(13.5)}
	if hint != "" {
		text = append(text, muted(widget.Text(hint).Size(12)))
	}
	return surface.Widget(&settingsRow{title: title, child: widget.Box(surface.Widget(&settingPair{
		label: widget.Column(text...).Gap(3).Stretch(), control: control,
	})).Pad(12, 16)})
}

// stackedRow puts a wide control under its title, for text areas.
func stackedRow(title, hint string, control ggui.Widget) ggui.Widget {
	text := []ggui.Widget{widget.Text(title).Size(13.5)}
	if hint != "" {
		text = append(text, muted(widget.Text(hint).Size(12)))
	}
	return surface.Widget(&settingsRow{title: title, child: widget.Box(widget.Column(append(text, widget.EmptyBox().Height(4), control)...).Gap(3).Stretch()).Pad(12, 16)})
}

// browseButton is a Browse… button that sets b to what pick chooses in the
// platform's dialog, unless the dialog is cancelled.
func browseButton(b ggui.Binding[string], pick func(platform.Dialogs) (string, error)) *ui.ButtonWidget {
	return ui.Button(T("Browse…"), func(ggui.UI) { browseInto(signal.Setter(b), pick) }).Outline()
}

// browseInto gives set what pick chooses in the host's dialogs, unless it
// is nothing.
func browseInto(set func(string), pick func(platform.Dialogs) (string, error)) {
	dialogs := ggui.CurrentHost().Dialogs()
	signal.Async(func() (string, error) { return pick(dialogs) }, func(v string, err error) {
		if err == nil && v != "" {
			set(v)
		}
	})
}

func prefField[T any](m *model, f func(*prefs) *T) ggui.Binding[T] {
	return m.Prefs.Field(f)
}
