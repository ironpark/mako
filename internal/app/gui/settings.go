package gui

import (
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The settings are a dialog over the window: a sidebar searches them and
// lists the sections, and each section is a column of titled cards whose rows put
// a title and a hint on the left and the control on the right.
//
// App settings (gui.json) apply as they change. This node's settings are the
// daemon's config.json, edited as a draft and saved together, since the
// daemon reads them only when it starts.

type settingsSection struct {
	id, label, icon string
}

type settingsGroup struct {
	title    string
	sections []settingsSection
	bottom   bool // pinned at the bottom of the sidebar
}

var settingsNav = []settingsGroup{
	{title: "App", sections: []settingsSection{
		{"general", "General", "settings"},
		{"appearance", "Appearance", "palette"},
		{"spaces", "Spaces", "layout-grid"},
		{"shortcuts", "Shortcuts", "keyboard"},
	}},
	{title: "Agents & extensions", sections: []settingsSection{
		{"agents", "Agents", "bot"},
		{"apikeys", "API keys", "key-round"},
		{"teams", "Teams", "users"},
		{"metaprompts", "Meta Prompts", "file-text"},
		{"skills", "Skills", "sparkles"},
		{"extensions", "Extensions", "layers"},
		{"routines", "Routines", "clock"},
		{"policies", "Policies", "shield"},
	}},
	{title: "Node & mesh", sections: []settingsSection{
		{"daemon", "Daemon", "server"},
		{"shell", "Shell", "square-terminal"},
		{"nodes", "Nodes", "network"},
		{"access", "Access", "lock"},
		{"diagnostics", "Diagnostics", "server-cog"},
	}},
	{title: "Developer", bottom: true, sections: []settingsSection{
		{"about", "About", "info"},
		{"developer", "Developer", "code-xml"},
	}},
}

// canonicalSettingsSection maps legacy section IDs that were merged into
// another section onto their current destination.
func canonicalSettingsSection(id string) string {
	switch id {
	case "terminal":
		return "appearance"
	case "host", "discovery":
		return "daemon"
	case "templates":
		return "metaprompts"
	default:
		return id
	}
}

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
		return skin.Scroll(widget.Align(widget.Box(widget.Padding(content, 32, 40)).MaxWidth(settingsMaxWidth)).Top())
	})
	content := ggui.View(searching, func(on bool) ggui.Widget {
		if on {
			return settingsResults(m)
		}
		return page
	})
	return ggui.Reactive(func() ggui.Widget {
		radius := signal.Get(m.appearance).theme.RadiusLg
		body := widget.Box(widget.Row(
			settingsSidebar(m),
			vline(),
			widget.Expanded(widget.Box(content).Fill(skin.Surface0)),
		).Stretch()).Height(settingsDialogHeight).Radius(radius).Clip()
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

// settingsSidebar is the search over the settings' sections.
func settingsSidebar(m *model) ggui.Widget {
	search := widget.Box(widget.Row(
		icon("search").Size(14).Color(skin.Muted),
		widget.Expanded(widget.AutoFocus(widget.TextInput(m.settings.Query).Placeholder(T("Search settings")).Name(T("Search settings")).
			OnSubmit(func(q string) {
				if hits := searchSettings(q, settingsShown(m), pluginEntries(m)...); len(hits) > 0 {
					m.settings.show(hits[0].Section, hits[0].Title)
				}
			}))),
	).Gap(8).Align(widget.AlignCenter)).Pad(7, 10).Fill(skin.Surface1).Border(1, skin.Border).Radius(7)

	nav := ggui.View(ggui.Derived(func(read ggui.Read) bool { return settingsHasPlugins(m) }), func(plugins bool) ggui.Widget {
		var main []settingsGroup
		for _, g := range settingsGroups(plugins) {
			if !g.bottom {
				main = append(main, g)
			}
		}
		return settingsNavList(m, main)
	})
	var bottom []settingsSection
	for _, g := range settingsNav {
		if g.bottom {
			bottom = append(bottom, g.sections...)
		}
	}
	cols := []ggui.Widget{
		widget.Padding(search, 14, 12, 8, 12),
		widget.Expanded(skin.Scroll(widget.Padding(nav, 0, 0, 4, 8)).Gutter()),
	}
	if len(bottom) > 0 {
		cols = append(cols, hline(), widget.Padding(settingsNavFooter(m, bottom), 8, 8))
	}
	return widget.Box(widget.Column(cols...).Stretch()).Width(settingsNavWidth).Fill(skin.Sidebar)
}

// settingsHasPlugins is whether Plugins is listed: while the daemon has
// one, or registries to install one from.
func settingsHasPlugins(m *model) bool {
	return len(signal.Get(m.plugins.List)) > 0 || m.sessions.conn().Self.GetRevision() >= protocol.RevisionPluginStore
}

// settingsShown is the sections the sidebar lists, by id.
func settingsShown(m *model) map[string]bool {
	shown := map[string]bool{}
	for _, g := range settingsGroups(signal.Untrack(func() bool { return settingsHasPlugins(m) })) {
		for _, s := range g.sections {
			shown[s.id] = true
		}
	}
	return shown
}

// settingsNavList is the settings' sections, the one shown marked.
func settingsNavList(m *model, groups []settingsGroup) ggui.Widget {
	return ggui.View(m.settings.Section, func(current string) ggui.Widget {
		current = canonicalSettingsSection(current)
		var rows []ggui.Widget
		for _, g := range groups {
			rows = append(rows, widget.Box(widget.Text(T(g.title)).Size(11.5).Color(skin.ExtraMuted)).Pad(14, 10, 4, 10))
			for _, s := range g.sections {
				rows = append(rows, settingsNavItem(m, s, current))
			}
		}
		return widget.Column(rows...).Gap(2).Stretch()
	})
}

// settingsNavFooter is the settings sections pinned at the bottom of the
// sidebar, separated from the scrollable groups above.
func settingsNavFooter(m *model, sections []settingsSection) ggui.Widget {
	return ggui.View(m.settings.Section, func(current string) ggui.Widget {
		current = canonicalSettingsSection(current)
		rows := make([]ggui.Widget, 0, len(sections))
		for _, s := range sections {
			rows = append(rows, settingsNavItem(m, s, current))
		}
		return widget.Column(rows...).Gap(2).Stretch()
	})
}

func settingsNavItem(m *model, s settingsSection, current string) ggui.Widget {
	id := s.id
	fg := skin.Muted
	if id == current {
		fg = skin.Fg
	}
	// The button aligns its label to the start, as the chosen one's does,
	// rather than centring it when stretched.
	item := ui.ButtonWith(widget.Row(
		iconColored(s.icon, fg).Size(15),
		widget.Text(T(s.label)).Size(13).Color(fg),
	).Gap(10), func(ggui.UI) { m.settings.show(id, "") }).Ghost().Start().Pad(7, 10).Radius(7).Name(T(s.label))
	if id == current {
		// The column stretches the button to the row, as the list does the
		// others: a box alone leaves it at its label's width, where a label
		// of two words wraps.
		return widget.Box(widget.Column(item).Stretch()).Fill(skin.SidebarSel).Radius(7)
	}
	return item
}

func settingsContent(m *model, id string) ggui.Widget {
	switch canonicalSettingsSection(id) {
	case "appearance":
		return appearanceSettings(m)
	case "spaces":
		return spacesSettings(m)
	case "shortcuts":
		return shortcutsSettings(m)
	case "metaprompts":
		return metaPromptSettings(m)
	case "skills":
		return skillSettings(m)
	case "teams":
		return teamSettings(m)
	case "routines":
		return routineSettings(m)
	case "policies":
		return policySettings(m)
	case "extensions":
		return extensionSettings(m)
	case "daemon":
		return daemonSettings(m)
	case "agents":
		return agentSettings(m)
	case "apikeys":
		return providerSettings(m)
	case "shell":
		return shellSettings(m)
	case "nodes":
		return nodeSettings(m)
	case "access":
		return accessSettings(m)
	case "diagnostics":
		return diagnosticsSettings(m)
	case "about":
		return aboutSettings(m)
	case "developer":
		return developerSettings(m)
	case pluginsSection.id:
		return pluginSettings(m)
	}
	return generalSettings(m)
}

// Building blocks -------------------------------------------------------------

// card groups rows on a raised surface, a hairline between each.
func card(rows ...ggui.Widget) ggui.Widget { return cardWithTail(nil, rows...) }

// cardWithTail is card with tail after the rows and no hairline of its
// own, for rows that come and go and draw their own.
func cardWithTail(tail ggui.Widget, rows ...ggui.Widget) ggui.Widget {
	children := make([]ggui.Widget, 0, 2*len(rows)+1)
	for i, r := range rows {
		if i > 0 {
			children = append(children, hline())
		}
		children = append(children, r)
	}
	if tail != nil {
		children = append(children, tail)
	}
	return widget.Box(widget.Column(children...).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(10)
}

// row is one setting: what it is on the left, its control on the right.
func row(title, hint string, control ggui.Widget) ggui.Widget {
	text := []ggui.Widget{widget.Text(title).Size(13.5)}
	if hint != "" {
		text = append(text, muted(widget.Text(hint).Size(12)))
	}
	return surface.Widget(&settingsRow{title: title, child: widget.Box(surface.Widget(&settingPair{
		label: widget.Column(text...).Gap(3).Stretch(), control: control,
	})).Pad(14, 16)})
}

// stackedRow puts a wide control under its title, for text areas.
func stackedRow(title, hint string, control ggui.Widget) ggui.Widget {
	text := []ggui.Widget{widget.Text(title).Size(13.5)}
	if hint != "" {
		text = append(text, muted(widget.Text(hint).Size(12)))
	}
	return surface.Widget(&settingsRow{title: title, child: widget.Box(widget.Column(append(text, widget.EmptyBox().Height(4), control)...).Gap(3).Stretch()).Pad(14, 16)})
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

// App sections ----------------------------------------------------------------

func generalSettings(m *model) ggui.Widget {
	agent := prefField(m, func(p *prefs) *string { return &p.DefaultAgent })
	project := prefField(m, func(p *prefs) *string { return &p.DefaultProject })
	browse := browseButton(project, func(d platform.Dialogs) (string, error) {
		return d.PickFolder(platform.FileDialog{Title: T("Default working directory"), Directory: signal.Peek(project)})
	})
	daemon := prefField(m, func(p *prefs) *string { return &p.Daemon })
	status := ggui.View(m.sessions.Conn, func(c connState) ggui.Widget {
		if !c.OK {
			msg := T("Not connected")
			if c.Err != "" {
				msg = c.Err
			}
			return widget.Row(linkDot(false), muted(widget.Text(msg).Size(12.5).NoWrap().Ellipsis())).Gap(8)
		}
		return widget.Row(linkDot(true), muted(widget.Text(Tf("Connected to %s", c.Self.GetName())).Size(12.5))).Gap(8)
	})

	codes := make([]string, 0, len(i18n.Languages)+1)
	codes = append(codes, "system")
	names := map[string]string{"system": T("System")}
	for _, l := range i18n.Languages {
		codes = append(codes, l.Code)
		names[l.Code] = l.Name
	}
	language := ui.Select(prefField(m, func(p *prefs) *string { return &p.Language })).
		Options(codes).Format(func(code string) string { return names[code] }).Name(T("Language"))

	sleepAfter := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.Prefs).SleepAfter) },
		func(turn ggui.UI, v float64) {
			turn.Update(m.Prefs, func(p prefs) prefs { p.SleepAfter = int(v); return p.normalized() })
		},
	)

	languageSection := section(T("Language"),
		card(
			row(T("Language"), T("The language the window is written in. System follows the desktop's."),
				widget.Box(language).Width(200)),
		),
	)
	projectsSection := projectDirsSection(m)
	defaultAgents := ggui.Map(m.sessions.Agents, sessionAgentTargets).WithEqual(slices.Equal)
	sessionRows := []ggui.Widget{
		row(T("Default agent"), T("Chosen first in the new-session dialog."),
			widget.Box(ui.Select(agent).BindOptions(defaultAgents).Format(targetLabel).Name(T("Default agent"))).Width(200)),
		row(T("Open agents in"), T("What a session's tab shows until you switch it. Chat is for agents whose conversation mako reads; the others open in their terminals."),
			ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.OpenView })).Options([]string{openTerminal, openChat}).
				Format(func(s string) string { return T(openViewLabels[s]) }).Name(T("Open agents in"))),
		row(T("Messages to working agents"), T("Steer gives your message to the turn under way; Queue keeps it for the next one. ⌘Enter, or Ctrl+Enter on Windows and Linux, does the other for one message. Codex, OpenCode and Antigravity take a change when they next start."),
			ui.ToggleGroup(signal.Bind(signal.Getter(m.settings.FollowUp), m.setFollowUp)).Options([]string{config.FollowUpSteer, config.FollowUpQueue}).
				Format(func(s string) string { return T(followUpLabels[s]) }).Name(T("Messages to working agents"))),
		row(T("Open links in"), T("Where http(s) links clicked in terminals and Markdown open: in Mako's browser for local/node dev servers, for all links, or always in your external browser."),
			ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.OpenLinksIn })).Options([]string{openLinksLoopbackOnly, openLinksInApp, openLinksExternal}).
				Format(func(s string) string { return T(openLinksLabels[s]) }).Name(T("Open links in"))),
		stackedRow(T("Default working directory"), T("Where a new session starts unless you pick another."),
			widget.Row(widget.Expanded(ui.TextField(project).Name(T("Default working directory"))), browse).Gap(8)),
		row(T("Follow other nodes"), T("Share the spaces, projects, pins, tabs and panes with the nodes this one trusts both ways. Off, this node keeps its own."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.WorkspaceSync), m.setWorkspaceSync), "").Name(T("Follow other nodes"))),
		row(T("Sync plugins"), T("Share plugin registries, store-installed plugins, non-secret settings and enabled states with mutually trusted nodes. Permissions and secrets stay on each node."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.PluginSync), m.setPluginSync), "").Name(T("Sync plugins")).
				BindDisabled(ggui.Not(m.settings.WorkspaceSync))),
		row(T("Sync agents"), T("Share agent profiles, MCP servers, customized skills and meta prompts with mutually trusted nodes. Environment variables stay on each node."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.AgentSync), m.setAgentSync), "").Name(T("Sync agents")).
				BindDisabled(ggui.Not(m.settings.WorkspaceSync))),
		row(T("Confirm before killing"), T("Ask before a session is stopped from the window."),
			ui.Switch(prefField(m, func(p *prefs) *bool { return &p.ConfirmKill }), "").Name(T("Confirm before killing"))),
		row(T("Approve in the window"), T("While the window is open, agents that ask through mako ask for approvals here, in Chat and over the terminal, and for the secrets they need, typed in Chat and sealed for the agent's node. Otherwise they ask in their terminals, and cannot ask for secrets."),
			ui.Switch(prefField(m, func(p *prefs) *bool { return &p.ApproveInApp }), "").Name(T("Approve in the window"))),
		row(T("Notifications"), T("Tell the desktop when an agent you are not looking at finishes or asks for you."),
			ui.Switch(prefField(m, func(p *prefs) *bool { return &p.Notify }), "").Name(T("Notifications"))),
	}
	if m.traySupportedNow() {
		if runtime.GOOS == "darwin" {
			sessionRows = append(sessionRows,
				row(T("Keep in the menu bar"), T("Closing the window hides it to an icon in the menu bar, and the sessions and the app's daemon carry on. Quit from the icon or with ⌘Q."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.Tray }), "").Name(T("Keep in the menu bar"))),
				row(T("Hide from the Dock"), T("While the window is hidden in the menu bar, the app leaves the Dock and ⌘-Tab. It comes back with the window."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.HideDock }), "").Name(T("Hide from the Dock")).
						BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return !p.Tray }))),
			)
		} else {
			sessionRows = append(sessionRows,
				row(T("Keep in the system tray"), T("Closing the window hides it to an icon in the system tray, and the sessions and the app's daemon carry on. Quit from the tray icon."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.Tray }), "").Name(T("Keep in the system tray"))),
			)
		}
	}
	sessionsSection := section(T("Sessions"), card(sessionRows...))
	idleSection := section(T("Idle agents"),
		card(
			row(T("Put idle agents to sleep"), T("Stop the program of an agent out of view once it has rested at its prompt, with no subagent, background task or session of its own at work and nothing asked of you, to free its memory. It picks its conversation up again when you open it."),
				ui.Switch(prefField(m, func(p *prefs) *bool { return &p.SleepIdle }), "").Name(T("Put idle agents to sleep"))),
			row(T("After"), T("Minutes at rest before an agent is put to sleep."),
				widget.Box(ui.NumberInput(sleepAfter).Range(minSleepAfter, maxSleepAfter).Step(1).Name(T("Minutes before sleep")).
					BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return !p.SleepIdle }))).Width(120)),
		),
	)
	connSection := section(T("Connection"),
		card(
			row(T("External daemon"), T("The socket of the makod to use when the daemon does not run in the app. Empty is this machine's; it relays to the rest of the mesh."),
				widget.Box(ui.TextField(daemon).Placeholder("daemon.sock").Name(T("External daemon"))).Width(220)),
			row(T("Allow remote control"), T("Let CLI commands, agents, and paired mesh peers trigger window actions on this window while enabled, such as focusing a session, switching spaces, or zooming a pane."),
				ui.Switch(m.remoteControl, "").Name(T("Allow remote control"))),
			widget.Box(status).Pad(12, 16),
		),
	)

	browserSection := browserProfileSection(m)
	browserExtSection := browserExtensionsSection(m)

	return widePage(T("General"), T("How new sessions start and which daemon this window talks to."),
		twoColumns(
			[]ggui.Widget{languageSection, sessionsSection, browserSection, browserExtSection, projectsSection, idleSection, connSection},
			[]int{1, 3},
			[]int{0, 2, 4, 5, 6},
		),
	)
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

	return section(T("Projects"),
		card(
			stackedRow(T("Default project locations"),
				T("Folders where projects are stored and cloned by default. You can add multiple locations; the first is used as the default."),
				widget.Column(listView, addRow).Gap(10).Stretch()),
		),
	)
}

// Node & mesh -----------------------------------------------------------------

func hostField(m *model, f func(*hostDraft) *string) ggui.Binding[string] {
	return m.settings.Host.Field(f)
}

// saveBar is the foot of a page that edits the daemon's configuration.
func saveBar(m *model) ggui.Widget {
	// The saved configuration is no signal; reading the note, which every
	// save and revert writes, keeps the comparison current.
	dirty := ggui.Derived(func(read ggui.Read) bool {
		_ = read.Get(m.settings.HostNote)
		_ = read.Get(m.settings.HostSaves)
		return m.settings.dirty(read.Get(m.settings.Host), read.Get(m.settings.AgentDraft))
	})
	note := ggui.View(m.settings.HostNote, func(s string) ggui.Widget {
		if s == "" {
			return muted(widget.Text(T("Saved to config.json. The daemon reads agents as they change and the rest when it starts.")).Size(12))
		}
		return widget.Text(s).Size(12).Color(skin.AccentBright)
	})
	canRestart := ggui.Derived(func(read ggui.Read) bool {
		s := read.Get(m.settings.DaemonState)
		return canControlExternal(s) && m.sessions.conn().OK
	})
	return widget.Row(
		widget.Expanded(note),
		ggui.If(canRestart, func() ggui.Widget {
			return ui.Button(T("Restart daemon"), signal.Action(m.restartLocalDaemon)).Outline()
		}),
		ui.Button(T("Revert"), signal.Action(m.revertHost)).Outline().BindDisabled(ggui.Not(dirty)),
		ui.Button(T("Save"), signal.Action(m.saveHost)).BindDisabled(ggui.Not(dirty)),
	).Gap(8)
}

// daemonSettings brings together how this node's daemon runs, how it presents
// itself on the mesh (identity, listen address, IVNP), and how it discovers
// peers, plus the local daemon log.
func daemonSettings(m *model) ggui.Widget {
	mode := ui.ToggleGroup(signal.Bind(
		func() string { return signal.Get(m.Prefs).DaemonMode },
		m.setDaemonMode,
	)).Options([]string{"auto", "external"}).
		Format(func(s string) string { return T(daemonModeLabels[s]) }).Name(T("Daemon mode"))

	daemonOnQuit := ui.Select(prefField(m, func(p *prefs) *string { return &p.DaemonOnQuit })).
		Options([]string{daemonOnQuitKeep, daemonOnQuitAsk, daemonOnQuitStop, daemonOnQuitStopAll}).
		Format(func(s string) string { return T(daemonOnQuitLabels[s]) }).
		Name(T("When quitting the app"))

	status := ggui.Reactive(func() ggui.Widget {
		s := signal.Get(m.settings.DaemonState)
		conn := m.sessions.conn()
		localExt := canControlExternal(s)
		var title, hint string
		ok := true
		switch {
		case s.Starting:
			title, hint = T("Starting…"), ""
		case s.Mode == "external" && (s.Stopped || (localExt && !conn.OK)):
			title, ok = T("Stopped"), false
			hint = s.Addr
		case s.Mode == "external":
			title = T("Using an external daemon")
			hint = Tf("%s. Sessions keep running after the app quits.", s.Addr)
		default:
			title, hint = T("Looking for a daemon…"), ""
		}
		if s.Err != "" {
			ok = false
			hint = s.Err
		}
		text := []ggui.Widget{widget.Row(linkDot(ok), widget.Text(title).Size(13.5)).Gap(8)}
		if hint != "" {
			text = append(text, widget.Box(muted(widget.Text(hint).Size(12))).Pad(0, 0, 0, 15))
		}
		var actions ggui.Widget = widget.EmptyBox()
		if localExt && !s.Starting {
			if conn.OK && !s.Stopped {
				actions = widget.Row(
					ui.Button(T("Restart"), signal.Action(m.restartExternal)).Outline(),
					ui.Button(T("Stop"), signal.Action(m.guardStop)).Outline(),
				).Gap(8)
			} else {
				actions = ui.Button(T("Start"), signal.Action(m.startExternal))
			}
		}
		return widget.Box(widget.Row(widget.Expanded(widget.Column(text...).Gap(4).Stretch()), actions).Gap(16)).Pad(14, 16)
	})

	identity := section(T("Identity"),
		card(
			row(T("Node name"), T("How this machine appears to the others."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Name })).Name(T("Node name"))).Width(240)),
			row(T("Node ID"), T("Generated once; the mesh tells nodes apart by it."),
				widget.Text(m.cfg.NodeID).Size(12).Color(skin.Muted).Selectable()),
		),
	)
	network := section(T("Network"),
		card(
			row(T("Listen address"), T("Where other daemons reach this one over IVNP, as host:port. Empty binds LAN on port 4243 and uses a random overlay port."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Listen })).Placeholder(":4243").Name(T("Listen address"))).Width(240)),
		),
	)
	participationBinding := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.settings.Host).Participation) },
		func(turn ggui.UI, v float64) {
			idx := int(math.Round(v))
			idx = max(0, min(len(participationLevels)-1, idx))
			d := turn.Peek(m.settings.Host)
			d.Participation = idx
			turn.Set(m.settings.Host, d)
		},
	)
	participationLabel := func(idx int) string {
		switch idx {
		case 0:
			return T("Off")
		case 2:
			return T("Warm")
		case 3:
			return T("Contributor")
		default:
			return T("Light")
		}
	}
	ivnpSection := section(T("P2P Network (IVNP)"),
		card(
			row(T("Link over IVNP"), T("Daemons link to each other over IVNP (LAN direct, IVNP overlay, optional I2P fallback, and an optional dedicated mesh) and let in those whose keys they have (Settings ▸ Access). Off, this node has no peers."),
				ui.Switch(m.settings.Host.Field(func(d *hostDraft) *bool { return &d.P2P }), "").Name(T("Link over IVNP"))),
			row(T("Network participation"), T("How much this node contributes to the IVNP overlay: Off (no transit), Light (bounded transit), Warm (transit), or Contributor (transit and floodfill)."),
				widget.Row(
					widget.Box(ui.Slider(participationBinding, 0, 3).Step(1).Name(T("Network participation"))).Width(150),
					widget.Box(ggui.View(m.settings.Host, func(d hostDraft) ggui.Widget {
						return muted(widget.Text(participationLabel(d.Participation)).Size(12.5))
					})).Width(84),
				).Gap(10)),
			row(T("Local LAN direct mode"), T("Connect directly to peers on the same local network or Tailscale without leaving the LAN."),
				ui.Switch(m.settings.Host.Field(func(d *hostDraft) *bool { return &d.LAN }), "").Name(T("Local LAN direct mode"))),
			row(T("Public I2P fallback"), T("Use the public I2P network as an automatic fallback when LAN and IVNP overlay paths are unavailable."),
				ui.Switch(m.settings.Host.Field(func(d *hostDraft) *bool { return &d.I2PFallback }), "").Name(T("Public I2P fallback"))),
			row(T("Relayed-only mode"), T("Always route overlay traffic through 1-hop IVNP tunnels and disable direct 0-hop paths and LAN roaming."),
				ui.Switch(m.settings.Host.Field(func(d *hostDraft) *bool { return &d.RelayedOnly }), "").Name(T("Relayed-only mode"))),
			stackedRow(T("This node's addresses"), T("Share the .b32.i2p address or local host:port to add this node as a peer."),
				ggui.View(m.sessions.Conn, func(c connState) ggui.Widget {
					if addrs := c.Self.DialAddrs(); len(addrs) > 0 {
						return widget.Text(strings.Join(addrs, "\n")).Size(12).Color(skin.Muted).Selectable()
					}
					if p2pErr := strings.TrimSpace(c.Self.GetP2PError()); p2pErr != "" {
						return widget.Column(
							widget.Text(T("IVNP failed to start")).Size(12).Color(uitheme.Destructive),
							widget.Text(p2pErr).Size(11.5).Color(skin.Muted).Selectable(),
						).Gap(4)
					}
					return widget.Text(T("Not on IVNP")).Size(12).Color(skin.Muted).Selectable()
				})),
		),
	)

	mdns := m.settings.Host.Field(func(d *hostDraft) *bool { return &d.MDNS })
	tailscale := m.settings.Host.Field(func(d *hostDraft) *bool { return &d.Tailscale })
	discovery := section(T("Discovery"),
		responsiveGrid(settingsTwoCol, 2, settingsColumnGap, sectionGap,
			card(
				row(T("Bonjour (mDNS)"), T("Find daemons on the same local network."), ui.Switch(mdns, "").Name(T("Bonjour"))),
				row(T("Tailscale"), T("Probe the machines on your tailnet by their MagicDNS names."), ui.Switch(tailscale, "").Name(T("Tailscale"))),
				stackedRow(T("Tailnet hosts"), T("MagicDNS names to probe, one per line. Empty asks the tailscale CLI."),
					ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.TailnetHosts })).Multiline().Lines(3).Name(T("Tailnet hosts"))),
			),
			card(
				stackedRow(T("Peers"), T("Addresses always dialed, one per line: an IVNP .b32.i2p address, host, or host:port."),
					ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Peers })).Multiline().Lines(5).Name(T("Peers"))),
			),
		),
	)

	showLog := ggui.Map(m.settings.DaemonState, func(s daemonState) bool { return canControlExternal(s) })
	logPath, _ := daemonctl.LogPath("")

	return widePage(T("Daemon"), T("Where this node's daemon runs, how it is identified on the mesh, and how it finds other nodes."),
		responsiveGrid(settingsTwoCol, 2, settingsColumnGap, pageGap,
			section(T("Mode"),
				card(
					row(T("Run the daemon"), T("Auto uses a daemon that is already running and otherwise starts one in the background, which keeps its sessions running after the app quits."), mode),
					row(T("When quitting the app"), T("What to do with the local background daemon when mako quits. Hiding the window to the menu bar keeps the daemon running."),
						widget.Box(daemonOnQuit).Width(220)),
				),
			),
			section(T("Status"), card(status)),
		),
		twoColumns(
			[]ggui.Widget{identity, network, ivnpSection, meshSection(m)},
			[]int{0, 1},
			[]int{2, 3},
		),
		discovery,
		saveBar(m),
		ggui.If(showLog, func() ggui.Widget {
			signal.Effect(func(read ggui.Read) ggui.Cleanup {
				if m.daemonLog.watch() {
					m.tailDaemonLogAsync()
				}
				return m.daemonLog.unwatch
			})
			hasLogs := ggui.Map(m.settings.DaemonLog, func(lines []string) bool { return len(lines) > 0 })
			logLines := keyedDaemonLog(m.settings.DaemonLog)
			mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5, Color: skin.Muted}
			logs := ggui.If(hasLogs, func() ggui.Widget {
				return widget.LinesKeyed(logLines, func(l daemonLogLine) int { return l.seq }, func(l daemonLogLine) []widget.TextSpan {
					return []widget.TextSpan{widget.Span(l.text)}
				}).Style(mono).Wrap(true)
			}).Else(func() ggui.Widget {
				return muted(widget.Text(T("Nothing logged yet.")).Size(12))
			})
			rows := []ggui.Widget{
				widget.Box(skin.Scroll(widget.Padding(logs, 12, 4, 12, 14)).FollowEnd().Gutter()).
					Height(320).Fill(skin.Surface1).Border(1, skin.Border).Radius(10),
			}
			if logPath != "" {
				rows = append(rows, widget.Text(logPath).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted).Selectable())
			}
			return section(T("Log"), rows...)
		}),
	)
}

type daemonLogLine struct {
	seq  int
	text string
}

// keyedDaemonLog assigns monotonic sequence IDs to the sliding tail of daemon
// log lines so widget.LinesKeyed keeps selections pinned to the same log lines
// as older lines roll off the front, and safely distinguishes duplicate lines.
func keyedDaemonLog(src ggui.Readable[[]string]) ggui.Readable[[]daemonLogLine] {
	var prev []daemonLogLine
	nextSeq := 0
	return ggui.Derived(func(read ggui.Read) []daemonLogLine {
		lines := read.Get(src)
		if len(lines) == 0 {
			prev = nil
			return nil
		}
		if len(prev) > 0 {
			for drop := max(0, len(prev)-len(lines)); drop < len(prev); drop++ {
				n := len(prev) - drop
				match := true
				for i := range n {
					if prev[drop+i].text != lines[i] {
						match = false
						break
					}
				}
				if match {
					out := make([]daemonLogLine, len(lines))
					copy(out, prev[drop:])
					for i := n; i < len(lines); i++ {
						out[i] = daemonLogLine{seq: nextSeq, text: lines[i]}
						nextSeq++
					}
					prev = out
					return out
				}
			}
		}
		out := make([]daemonLogLine, len(lines))
		for i, text := range lines {
			out[i] = daemonLogLine{seq: nextSeq, text: text}
			nextSeq++
		}
		prev = out
		return out
	})
}

// Mesh ------------------------------------------------------------------------

func nodeSettings(m *model) ggui.Widget {
	nodes := ggui.View(m.sessions.Nodes, func(nodes []*protocol.Node) ggui.Widget {
		mesh := make([]*protocol.Node, 0, len(nodes))
		for _, n := range nodes {
			if n.GetSource() != "ssh" {
				mesh = append(mesh, n)
			}
		}
		return nodeList(m, mesh)
	})
	return page(T("Nodes"), T("Remote SSH hosts and mesh daemons this machine can drive."),
		sshHostsSection(m),
		section(T("Mesh"), nodes),
	)
}

func aboutSettings(m *model) ggui.Widget {
	dir, _ := config.Dir()
	return page(T("About"), "mako runs terminal agents on any of your computers and drives them from one place.",
		section(T("Build"),
			card(
				row(T("Version"), "", widget.Text(config.Version).Size(13).Color(skin.Muted).Selectable()),
				row(T("Daemon config"), "", widget.Text(filepath.Join(dir, "config.json")).Size(12).Color(skin.Muted).Selectable()),
				row(T("App settings"), "", widget.Text(filepath.Join(dir, "gui.json")).Size(12).Color(skin.Muted).Selectable()),
			),
		),
		updatesSection(m),
	)
}
