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
		sessionDefaultsSection(m),
		projectDirsSection(m),
		shellSection(m),
		thisWindowSection(m),
		closingSection(m),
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
		row(T("Default agent"), T("Or one of its profiles."),
			widget.Box(ui.Select(agent).BindOptions(agents).Format(targetLabel).Name(T("Default agent"))).Width(fieldWidth)),
		row(T("Open agents in"), T("Agents without a readable conversation always open in the terminal."),
			segmented(ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.OpenView })).Options([]string{openTerminal, openChat}).
				Format(func(s string) string { return T(openViewLabels[s]) }).Name(T("Open agents in")))),
		stackedRow(T("Default working directory"), T("Where a new session starts unless you pick another."),
			widget.Row(widget.Expanded(ui.TextField(project).Name(T("Default working directory"))), browse).Gap(8)),
		row(T("Messages to working agents"), Tf("Steer reaches the turn under way, Queue waits for the next. %s does the other for one message.", pick(runtime.GOOS == "darwin", "⌘Enter", "Ctrl+Enter")),
			segmented(ui.ToggleGroup(signal.Bind(signal.Getter(m.settings.FollowUp), m.setFollowUp)).Options([]string{config.FollowUpSteer, config.FollowUpQueue}).
				Format(func(s string) string { return T(followUpLabels[s]) }).Name(T("Messages to working agents")))),
		prefSwitch(m, T("Confirm before stopping a session"), "",
			func(p *prefs) *bool { return &p.ConfirmKill }),
	))
}

// shellSection is how this computer starts its shell, in config.json. The
// shell is not an agent: a session of it is a terminal of the user's own.
func shellSection(m *model) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	return section(T("Shell"), card(
		stackedRow(T("Program"), T("Empty runs your login shell."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellCommand })).
				Style(mono).Placeholder(agentspec.DefaultShell()).Name(T("Shell program"))),
		stackedRow(T("Flags"), "",
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellArgs })).
				Style(mono).Placeholder("-l").Name(T("Shell flags"))),
		stackedRow(T("Environment"), T("One NAME=value per line. $NAME and ~ expand; $$ is a $."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellEnv })).
				Multiline().Lines(3).Style(mono).Name(T("Shell environment"))),
	), footnote(T("Applies to the next shell you open.")))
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
		row(T("Language"), "",
			widget.Box(language).Width(fieldWidth)),
		prefSwitch(m, T("Notifications"), T("When an agent you are not looking at finishes or needs you."),
			func(p *prefs) *bool { return &p.Notify }),
	))
}

// closingSection is what closing the window and quitting leave running.
func closingSection(m *model) ggui.Widget {
	var rows []ggui.Widget
	tray := ggui.Map(m.Prefs, func(p prefs) bool { return p.Tray })
	if m.traySupportedNow() {
		if runtime.GOOS == "darwin" {
			rows = append(rows,
				prefSwitch(m, T("Keep in the menu bar"), T("Closing the window leaves an icon there. Quit from it or with ⌘Q."),
					func(p *prefs) *bool { return &p.Tray }),
				rowsUnder(tray, row(T("Hide from the Dock"), T("And from ⌘-Tab, while the window is closed."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.HideDock }), "").Name(T("Hide from the Dock")).
						BindDisabled(ggui.Not(tray)))),
			)
		} else {
			rows = append(rows, prefSwitch(m, T("Keep in the system tray"), T("Closing the window leaves an icon there. Quit from it."),
				func(p *prefs) *bool { return &p.Tray }))
		}
	}
	onQuit := ui.Select(prefField(m, func(p *prefs) *string { return &p.DaemonOnQuit })).
		Options([]string{daemonOnQuitKeep, daemonOnQuitAsk, daemonOnQuitStop, daemonOnQuitStopAll}).
		Format(func(s string) string { return T(daemonOnQuitLabels[s]) }).
		Name(T("When you quit Mako"))
	rows = append(rows, row(T("When you quit Mako"), T("Sessions live in the background daemon, so they can outlast the window."),
		widget.Box(onQuit).Width(fieldWidth)))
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
				T("Where projects are cloned. The first is the default."),
				widget.Column(listView, addRow).Gap(10).Stretch()),
		),
	)
}

// browserSettings is the browser in the window: which links it opens, whose
// sign-ins and extensions it has, and which of those agents' tabs get.
func browserSettings(m *model) ggui.Widget {
	return page(
		section(T("Links"), card(
			row(T("Open links in"), T("Links clicked in terminals and Markdown."),
				segmented(ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.OpenLinksIn })).Options([]string{openLinksLoopbackOnly, openLinksInApp, openLinksExternal}).
					Format(func(s string) string { return T(openLinksLabels[s]) }).Name(T("Open links in")))),
		)),
		browserProfileSection(m),
		browserExtensionsSection(m),
		agentBrowserSection(m),
	)
}

func aboutSettings(m *model) ggui.Widget {
	dir, _ := config.Dir()
	file := func(name, title, hint string) ggui.Widget {
		path := filepath.Join(dir, name)
		return row(title, hint, widget.Row(
			widget.Text(prettyPath(path)).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.Muted).Selectable(),
			ui.Button(T("Open"), func(ggui.UI) { go func() { _ = callOpenURL(path) }() }).Outline().Name(Tf("Open %s", name)),
		).Gap(12).Align(widget.AlignCenter))
	}
	return page(
		updatesSection(m),
		section(T("Settings files"), card(
			file("gui.json", T("App settings"), T("This window: its looks, its keys and how it behaves.")),
			file("config.json", T("Daemon config"), T("This computer: its agents, shell and network.")),
		)),
	)
}
