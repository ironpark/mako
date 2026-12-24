package gui

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
)

// The settings' pages on the app itself: General, Browser and About.
// Appearance is in appearance.go.

// prefSwitch is a row that turns a setting of the app's on and off.
func prefSwitch(m *model, title, hint string, f func(*prefs) *bool) ggui.Widget {
	return row(title, hint, ui.Switch(prefField(m, f), "").Name(title))
}

func generalSettings(m *model) ggui.Widget {
	return page(
		twoColumns(
			[]ggui.Widget{sessionDefaultsSection(m), projectDirsSection(m), thisWindowSection(m), shellSection(m), closingSection(m)},
			[]int{0, 1},
			[]int{2, 3, 4},
		),
	)
}

// sessionDefaultsSection is how a session starts, takes a message and stops.
func sessionDefaultsSection(m *model) ggui.Widget {
	agent := prefField(m, func(p *prefs) *string { return &p.DefaultAgent })
	agents := ggui.Map(m.sessions.Agents, sessionAgentTargets).WithEqual(slices.Equal)
	project := prefField(m, func(p *prefs) *string { return &p.DefaultProject })
	browse := browseButton(project, func(d platform.Dialogs) (string, error) {
		return d.PickFolder(platform.FileDialog{Title: T("Default working directory"), Directory: signal.Peek(project)})
	})
	return section(T("Sessions"), card(
		row(T("Default agent"), T("Chosen first in the new-session dialog."),
			widget.Box(ui.Select(agent).BindOptions(agents).Format(targetLabel).Name(T("Default agent"))).Width(200)),
		row(T("Open agents in"), T("What a session's tab shows until you switch it. Chat is for agents whose conversation mako reads; the others open in their terminals."),
			ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.OpenView })).Options([]string{openTerminal, openChat}).
				Format(func(s string) string { return T(openViewLabels[s]) }).Name(T("Open agents in"))),
		stackedRow(T("Default working directory"), T("Where a new session starts unless you pick another."),
			widget.Row(widget.Expanded(ui.TextField(project).Name(T("Default working directory"))), browse).Gap(8)),
		row(T("Messages to working agents"), T("Steer gives your message to the turn under way; Queue keeps it for the next one. ⌘Enter, or Ctrl+Enter on Windows and Linux, does the other for one message. Codex, OpenCode and Antigravity take a change when they next start."),
			ui.ToggleGroup(signal.Bind(signal.Getter(m.settings.FollowUp), m.setFollowUp)).Options([]string{config.FollowUpSteer, config.FollowUpQueue}).
				Format(func(s string) string { return T(followUpLabels[s]) }).Name(T("Messages to working agents"))),
		prefSwitch(m, T("Confirm before stopping a session"), T("Ask before a session is stopped from the window."),
			func(p *prefs) *bool { return &p.ConfirmKill }),
	))
}

// shellSection is how this computer starts its shell, in config.json. The
// shell is not an agent: a session of it is a terminal of the user's own.
func shellSection(m *model) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	return section(T("Shell"), card(
		stackedRow(T("Program"), Tf("The shell and any arguments it always needs; empty runs your login shell, %s.", agentspec.DefaultShell()),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellCommand })).
				Style(mono).Placeholder(agentspec.DefaultShell()).Name(T("Shell program"))),
		stackedRow(T("Flags"), T("Added to every shell started, such as -l for a login shell. Quote as in a shell."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellArgs })).
				Style(mono).Placeholder("-l").Name(T("Shell flags"))),
		stackedRow(T("Environment"), T("One per line as NAME=value, added to the daemon's. $NAME, ${NAME} and a leading ~ expand when a shell starts; $$ is a $."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellEnv })).
				Multiline().Lines(4).Style(mono).Name(T("Shell environment"))),
	))
}

// thisWindowSection is the window's language and what it tells the desktop.
func thisWindowSection(m *model) ggui.Widget {
	codes := make([]string, 0, len(i18n.Languages)+1)
	codes = append(codes, "system")
	names := map[string]string{"system": T("System")}
	for _, l := range i18n.Languages {
		codes = append(codes, l.Code)
		names[l.Code] = l.Name
	}
	language := ui.Select(prefField(m, func(p *prefs) *string { return &p.Language })).
		Options(codes).Format(func(code string) string { return names[code] }).Name(T("Language"))
	return section(T("This window"), card(
		row(T("Language"), T("The language the window is written in. System follows the desktop's."),
			widget.Box(language).Width(200)),
		prefSwitch(m, T("Notifications"), T("Tell the desktop when an agent you are not looking at finishes or asks for you."),
			func(p *prefs) *bool { return &p.Notify }),
	))
}

// closingSection is what closing the window and quitting leave running.
func closingSection(m *model) ggui.Widget {
	var rows []ggui.Widget
	if m.traySupportedNow() {
		if runtime.GOOS == "darwin" {
			rows = append(rows,
				prefSwitch(m, T("Keep in the menu bar"), T("Closing the window hides it to an icon in the menu bar, and the sessions and the app's daemon carry on. Quit from the icon or with ⌘Q."),
					func(p *prefs) *bool { return &p.Tray }),
				row(T("Hide from the Dock"), T("While the window is hidden in the menu bar, the app leaves the Dock and ⌘-Tab. It comes back with the window."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.HideDock }), "").Name(T("Hide from the Dock")).
						BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return !p.Tray }))),
			)
		} else {
			rows = append(rows, prefSwitch(m, T("Keep in the system tray"), T("Closing the window hides it to an icon in the system tray, and the sessions and the app's daemon carry on. Quit from the tray icon."),
				func(p *prefs) *bool { return &p.Tray }))
		}
	}
	onQuit := ui.Select(prefField(m, func(p *prefs) *string { return &p.DaemonOnQuit })).
		Options([]string{daemonOnQuitKeep, daemonOnQuitAsk, daemonOnQuitStop, daemonOnQuitStopAll}).
		Format(func(s string) string { return T(daemonOnQuitLabels[s]) }).
		Name(T("When you quit Mako"))
	rows = append(rows, row(T("When you quit Mako"), T("What becomes of the daemon, which runs your sessions in the background. Hiding the window keeps it running."),
		widget.Box(onQuit).Width(220)))
	return section(T("Closing and quitting"), card(rows...))
}

// projectDirsSection lets the user configure one or more default project
// storage locations used when cloning Git URLs, importing repositories, or
// adding projects via CLI.
func projectDirsSection(m *model) ggui.Widget {
	draft := ggui.State("")
	addPath := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if m.addProjectDir(p) {
			signal.Set(draft, "")
		}
	}
	browseAdd := ui.Button(T("Browse…"), func(turn ggui.UI) {
		start := ""
		if cur := turn.Peek(m.settings.ProjectDirs); len(cur) > 0 {
			start = cur[0]
		}
		browseInto(addPath, func(d platform.Dialogs) (string, error) {
			return d.PickFolder(platform.FileDialog{Title: T("Default project locations"), Directory: start})
		})
	}).Outline()

	listView := ggui.View(m.settings.ProjectDirs, func(dirs []string) ggui.Widget {
		if len(dirs) == 0 {
			return muted(widget.Text(T("No default project locations configured yet.")).Size(12))
		}
		rows := make([]ggui.Widget, 0, len(dirs))
		for i, dir := range dirs {
			idx, d := i, dir
			cells := []ggui.Widget{
				icon("folder").Size(14).Color(skin.Muted),
				widget.Expanded(widget.Text(prettyPath(d)).Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()),
			}
			if idx == 0 {
				cells = append(cells, widget.Box(widget.Text(T("Default")).Size(10.5).Color(skin.AccentBright).NoWrap()).
					Pad(1, 6).Border(1, skin.BorderAccent).Radius(4))
			} else {
				cells = append(cells, ui.Button(T("Set default"), func(ggui.UI) {
					m.setDefaultProjectDir(d)
				}).Ghost().Pad(2, 6).Radius(5))
			}
			cells = append(cells, iconButton("x", Tf("Remove %s", prettyPath(d)), func() {
				m.removeProjectDir(d)
			}))
			rows = append(rows, widget.Box(widget.Row(cells...).Gap(8).Align(widget.AlignCenter)).
				Pad(6, 10).Radius(7).Fill(skin.Surface2))
		}
		return widget.Column(rows...).Gap(6).Stretch()
	})

	addRow := widget.Row(
		widget.Expanded(ui.TextField(draft).Placeholder("~/Projects").Name(T("Add project location")).
			OnSubmit(func(v string) { addPath(v) })),
		ui.Button(T("Add"), func(turn ggui.UI) { addPath(turn.Peek(draft)) }).Outline().
			BindDisabled(ggui.Map(draft, func(s string) bool { return strings.TrimSpace(s) == "" })),
		browseAdd,
	).Gap(8).Align(widget.AlignCenter)

	return section(T("Project folders"),
		card(
			stackedRow(T("Default project locations"),
				T("Folders where projects are stored and cloned by default. You can add multiple locations; the first is used as the default."),
				widget.Column(listView, addRow).Gap(10).Stretch()),
		),
	)
}

// browserSettings is the browser in the window: which links it opens, whose
// sign-ins and extensions it has, and which of those agents' tabs get.
func browserSettings(m *model) ggui.Widget {
	return page(
		section(T("Links"), card(
			row(T("Open links in"), T("Where http(s) links clicked in terminals and Markdown open: in Mako's browser for local/node dev servers, for all links, or always in your external browser."),
				ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.OpenLinksIn })).Options([]string{openLinksLoopbackOnly, openLinksInApp, openLinksExternal}).
					Format(func(s string) string { return T(openLinksLabels[s]) }).Name(T("Open links in"))),
		)),
		twoColumns(
			[]ggui.Widget{browserProfileSection(m), browserExtensionsSection(m), agentBrowserSection(m)},
			[]int{0},
			[]int{1, 2},
		),
	)
}

func aboutSettings(m *model) ggui.Widget {
	dir, _ := config.Dir()
	file := func(name string) ggui.Widget {
		return widget.Text(prettyPath(filepath.Join(dir, name))).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.Muted).Selectable()
	}
	return page(
		section(T("Version"), card(
			row(T("Version"), T("Mako runs terminal agents on any of your computers and drives them from one place."),
				widget.Text(config.Version).Size(13).Color(skin.Muted).Selectable()),
		)),
		updatesSection(m),
		section(T("Settings files"), card(
			row(T("App settings"), T("This window's: what it looks like and how it behaves. Read again as it changes."), file("gui.json")),
			row(T("Daemon config"), T("This computer's: its agents, shell and network."), file("config.json")),
		)),
	)
}
