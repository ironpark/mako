package gui

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The window follows Paseo's desktop layout: a sidebar of projects and their
// sessions, a workspace of tabs over the selected session, whose Chat view
// carries the composer, and a panel on the right of the project's files and
// the session's details.
const (
	sidebarWidth = 272 // the sidebar's in the default layout, until dragged, and the settings page's
	detailsWidth = 320 // the right panel's in the default layout, until dragged
	headerHeight = 38
	tabBarHeight = 38

	minSidebarWidth, maxSidebarWidth = 200, 520
	minDetailsWidth, maxDetailsWidth = 260, 900
	// panelEdgeWidth is a side panel's draggable edge.
	panelEdgeWidth = 4
)

// build draws the window in the language the settings choose, again from
// the top when it changes, so every label is drawn in the new one.
func build(m *model) ggui.Widget {
	lang := ggui.Map(m.Prefs, func(p prefs) string { return i18n.Resolve(p.Language) })
	return m.themed(ggui.Remount(lang, func(_ ggui.Build, code string) ggui.Widget {
		i18n.Set(code)
		return window(m)
	}))
}

func window(m *model) ggui.Widget {
	// The selected project's forge is followed whatever the document
	// places: the Git tab shows its branch too.
	watchForge(m)
	m.followRename()
	// The side panels slide open and closed beside the workspace, as the
	// window's layout document places them (winview.go).
	main := newSpaceWheelArea(m, windowView(m))
	return trackWindowKeyFocus(m, "", widget.Stack(
		m.withWindowShaders(backdropped(m, windowBackdrop, main, ggui.Const(false))),
		// Outside the document, so that no layout hides it.
		diffSearchOverlay(m),
		layoutBar(m),
		pluginAskBar(m),
		pluginAgentBar(m),
		crashRecoveryBar(m),
		keyCaptureOverlay(m),
		// Under the dialogs settings open, a folder's picker say.
		settingsDialog(m),
		folderPickerDialog(m),
		renameDialog(m),
		teamPicker(m, ""),
		switchAgentDialog(m),
		promoteWorktreeDialog(m),
		goalDialog(m),
		projectDialogs(m),
		fileDialogs(m),
		sshHostDialog(m),
		tunnelDialog(m),
		portalDialog(m),
		// Below the confirmation, which picking a race's winner or installing
		// an update with unsaved files asks in.
		raceDialog(m),
		updaterDialog(m),
		confirmDialog(m),
		rewindDialog(m),
		branchDialog(m),
		repoTrustDialog(m),
		homeMigrateDialog(m),
		accountUsageDialog(m),
		imageViewer(m),
		shellDialog(m),
		searchDialog(m),
		paletteDialog(m),
		m.toaster.Widget(),
		quickOpenDialog(m),
	).Expand())
}

// muted is secondary text.
func muted(t *widget.TextWidget) *widget.TextWidget { return t.Color(skin.Muted) }

func hline() ggui.Widget { return ui.Divider() }
func vline() ggui.Widget { return ui.Divider().Vertical() }

// iconButton is a borderless square button around an icon, with a tooltip.
func iconButton(name, label string, onTap func()) ggui.Widget {
	return ui.Tooltip(ui.ButtonWith(icon(name), signal.Action(onTap)).Ghost().Pad(6).Radius(6).Name(label), label)
}

// hiddenFilesToggle shows or hides the files whose names start with a dot,
// in every list of files: a button of a dot and a star, in the accent
// while they are shown, quiet while they are hidden.
func hiddenFilesToggle(m *model) ggui.Widget {
	return ggui.View(ggui.Map(m.Prefs, func(p prefs) bool { return p.ShowHidden }), func(shown bool) ggui.Widget {
		label := pick(shown, T("Hide hidden files"), T("Show hidden files"))
		glyph := widget.Text(".*").Font(ggui.DefaultMonoFont()).Size(13).Weight(ggui.WeightSemibold).
			Color(pick[color.Color](shown, skin.AccentBright, skin.ExtraMuted)).NoWrap()
		button := ui.ButtonWith(widget.Box(widget.Center(glyph)).Size(16, 16), signal.Action(m.toggleHidden)).Ghost().Pad(6).Radius(6).Name(label)
		return ui.Tooltip(button, label)
	})
}

// statusLabel names what a session's agent is doing, as its hooks said.
func statusLabel(s *protocol.SessionInfo) string {
	switch {
	case s.GetAuthError() != nil:
		return T("Authentication required")
	case s.GetApproval() != nil:
		return Tf("Waiting for approval: %s", s.GetApproval().GetTool())
	case s.GetStatus() == protocol.AgentError:
		return T("Command failed")
	case s.GetStatus() == protocol.AgentWorking:
		return T("Working")
	case s.GetStatus() == protocol.AgentCompacting:
		return T("Compacting conversation…")
	case s.GetStatus() == protocol.AgentWaiting:
		return T("Waiting for you")
	case s.GetStatus() == protocol.AgentDone:
		return T("Finished its turn")
	}
	return T("At its prompt")
}

// stateLabel names a session's state as the window shows it.
func stateLabel(st protocol.SessionState) string {
	switch st {
	case protocol.StateStopped:
		return T("saved")
	case protocol.StateStarting:
		return T("starting")
	case protocol.StateRunning:
		return T("running")
	case protocol.StateExited:
		return T("exited")
	}
	return string(st)
}

// linkDot is the daemon link's status: green when reachable, red when not.
func linkDot(ok bool) ggui.Widget {
	if ok {
		return dot(skin.DotRunning)
	}
	return dot(skin.DotDown)
}

// dot is a status dot in c, a circle 7 across.
func dot(c color.Color) ggui.Widget { return sizedDot(7, c) }

// underTitlebar places a leading panel below a titlebar-tall strip and
// divider line while the macOS traffic lights occupy the window's top-left
// corner.
func underTitlebar(m *model, child ggui.Widget) ggui.Widget {
	if !titlebarHidden {
		return child
	}
	return underTitlebarRoom(m, m.titlebarRoom(), child)
}

func underTitlebarRoom(m *model, room ggui.Readable[float64], child ggui.Widget) ggui.Widget {
	bar := ggui.View(room, func(r float64) ggui.Widget {
		if r <= 0 {
			return widget.EmptyBox()
		}
		return widget.Column(
			titlebar(m, widget.EmptyBox().BindHeight(m.headerHeightVal()).Fill(skin.Surface0)),
			hline(),
		).Stretch()
	})
	return widget.Column(bar, widget.Expanded(child)).Stretch()
}

// Sidebar --------------------------------------------------------------------

// The sidebar: the space's projects over its agents, a divider between
// them to drag; see sidebartree.go and sidebaragents.go.
func sidebar(m *model) ggui.Widget {
	return ggui.Component(func(ggui.Build) ggui.Widget { return sidebarIn(m, spaceTint(m)) })
}

// sidebarIn is the sidebar washed in tint, the colour of its space, from
// the top of its header down.
func sidebarIn(m *model, tint ggui.Readable[color.NRGBA]) ggui.Widget {
	// The traffic lights take the start of the header, where the window
	// has no title bar of its own and the sidebar sits on its left edge.
	titleRoom := m.titlebarRoom()
	room := ggui.Derived(func(read ggui.Read) float64 {
		if leadingNode(read.Get(m.layout.ShownDoc)) != layoutdoc.SidebarNode {
			return 0
		}
		return read.Get(titleRoom)
	})
	header := titlebar(m, widget.Box(widget.Row(
		titlebarGap(room, 10),
		widget.Expanded(widget.HugY(widget.Align(spaceSwitcher(m)).Left())),
		waitingPill(m),
		addProjectMenu(m),
	).Gap(6).Align(widget.AlignCenter)).Pad(0, 8, 0, 0).BindHeight(m.headerHeightVal()))

	st := newSidebarState(m)
	// Two fingers across anywhere on it move the sidebar to the space
	// beside.
	swipe := newSpaceSwipe(m)
	// body is the space by from the one shown: 0 that one, and -1 and 1
	// those beside, there only while a swipe moves the sidebar. Each is
	// made for a space, so its scrolls are that space's.
	agentsAt := new(ggui.Rect)
	body := func(by int) ggui.Widget {
		space := ggui.Derived(func(read ggui.Read) int {
			p := m.spaces()
			if i := p.Space + by; p.hasSpace(i) && (by == 0 || read.Get(swipe.moving)) {
				return i
			}
			return -1
		})
		return ggui.Remount(space, func(_ ggui.Build, i int) ggui.Widget {
			if i < 0 {
				return widget.EmptyBox()
			}
			agents := agentsPanel(m, st, i)
			if by == 0 {
				agents = notedRect(agents, agentsAt)
			}
			return surface.Widget(&sidebarBody{top: projectsPanel(m, st, i), grip: sidebarGrip(m), bottom: agents, split: m.chrome.SidebarSplit})
		})
	}
	defaultBody := widget.Stack(
		swipe.slide(body(-1), body(0), body(1)),
		widget.Padding(widget.Align(spaceDots(m)).Bottom(), 0, 0, spaceDotsFoot, 0),
	).Expand()
	// Two fingers down over the pages pull the search of the chats out
	// from above them.
	menuAt := new(ggui.Rect)
	// Two fingers up over the agents pull the archive up over the foot.
	pages := newArchivePull(m.chatArchive, widget.Column(
		notedRect(sidebarPluginMenu(m, m.chrome.SidebarPage), menuAt),
		// The spaces' dots stay put over the foot of the agents as a
		// swipe moves the sidebar under them.
		widget.Expanded(defaultBody),
	).Stretch(), agentsAt, func() *widget.ScrollController { return m.chrome.agentScrolls[signal.Untrack(m.spaces).Space] })
	column := widget.Column(
		widget.Expanded(newSearchPull(m.chatSearch, widget.Column(header, hline()).Stretch(), pages, menuAt,
			func() *widget.ScrollController { return m.chrome.menuScroll })),
		hline(),
		sidebarFooter(m),
	).Stretch()
	washed := washedSidebar(ggui.View(tint, func(c color.NRGBA) ggui.Widget {
		return widget.EmptyBox().Fill(skin.Sidebar).Gradient(spaceWash(c))
	}), column)
	// The menus' faces sit on the sidebar's fill, not the page's.
	return uitheme.Override(func(t *uitheme.Tokens) { t.Bg = t.Sidebar }, swipe.area(washed))
}

// washedSidebar lays column over wash, which is made again as the space's
// colour eases. The column is not in it: put in a new parent, what it had
// laid out anew, as the pages dragged taller, painted as first laid out.
func washedSidebar(wash, column ggui.Widget) ggui.Widget {
	return widget.Stack(column).Expand().Under(wash)
}

// The sidebar's projects are sidebarSplit tall until the divider under
// them is dragged, within these bounds; a window too short for that and
// minSidebarAgents of agents under them takes the room from the projects.
const (
	sidebarSplit                     = 300
	minSidebarSplit, maxSidebarSplit = 80, 900
	minSidebarAgents                 = 180
)

// sidebarBody lays the sidebar's projects over the divider and its agents:
// the projects as tall as the divider was dragged, as far as that leaves
// the agents minSidebarAgents, the agents the rest. Each is drawn within
// its own room, so a short window cuts them rather than letting one run
// over the other, or over the foot of the sidebar.
type sidebarBody struct {
	top, grip, bottom ggui.Widget
	split             ggui.Readable[float64]

	topH, gripH, bottomH float64
}

func (b *sidebarBody) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w, h := c.MaxW, c.MaxH
	b.gripH = ggui.MeasureWidget(b.grip, ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}, env).H
	b.topH = max(min(signal.Get(b.split), h-b.gripH-minSidebarAgents), 0)
	b.bottomH = max(h-b.topH-b.gripH, 0)
	ggui.MeasureWidget(b.top, ggui.Tight(ggui.Sz(w, b.topH)), env)
	ggui.MeasureWidget(b.bottom, ggui.Tight(ggui.Sz(w, b.bottomH)), env)
	return c.Constrain(ggui.Sz(w, h))
}

func (b *sidebarBody) Paint(dst *ggui.Canvas, r ggui.Rect) {
	x, y, w := r.Origin.X, r.Origin.Y, r.Size.W
	top := ggui.Rct(ggui.Pt(x, y), ggui.Sz(w, b.topH))
	grip := ggui.Rct(ggui.Pt(x, y+b.topH), ggui.Sz(w, b.gripH))
	bottom := ggui.Rct(ggui.Pt(x, y+b.topH+b.gripH), ggui.Sz(w, b.bottomH))
	dst.Clip(top).Paint(b.top, top)
	dst.Paint(b.grip, grip)
	dst.Clip(bottom).Paint(b.bottom, bottom)
}

// sidebarGrip is the divider between the sidebar's projects and its
// agents, which drags to give either more room.
func sidebarGrip(m *model) ggui.Widget {
	return heightGrip(signal.Getter(m.chrome.SidebarSplit), func(h float64) {
		signal.Set(m.chrome.SidebarSplit, min(max(h, minSidebarSplit), maxSidebarSplit))
	}, func() {
		h := signal.Peek(m.chrome.SidebarSplit)
		signal.Update(m.Prefs, func(p prefs) prefs { p.SidebarSplit = h; return p })
	})
}

// heightGrip is a divider that drags to set the height of what is over it,
// height when the drag starts; done, if any, follows the drag. Its handle
// shows under the pointer.
func heightGrip(height func() float64, set func(float64), done func()) ggui.Widget {
	hover := ggui.State(false)
	handle := ggui.View(hover, func(h bool) ggui.Widget {
		c := pick[color.Color](h, skin.Surface3, color.Transparent)
		return widget.Box(widget.Center(widget.EmptyBox().Size(32, 3).Radius(1.5).Fill(c))).Height(8)
	})
	var from, start float64
	return widget.Pointer(widget.Column(hline(), handle).Stretch()).Cursor(ggui.CursorShapeNSResize).OnHover(signal.Setter(hover)).
		OnDown(func(ev ggui.PointerEvent) { from, start = ev.Pos.Y, height() }).
		OnDrag(func(ev ggui.PointerEvent) { set(start + ev.Pos.Y - from) }).
		OnUp(func(ggui.PointerEvent) {
			if done != nil {
				done()
			}
		})
}

// addProjectFolder opens the Add folder dialog to keep a folder on this
// machine or a remote/SSH node in the sidebar.
func (m *model) addProjectFolder() {
	m.addProjectFolderIn("")
}

func (m *model) addProjectFolderIn(spaceID string) {
	m.openAddProjectFolder(spaceID)
}

// selectProjectScope selects k in the window responsible for targetSpaceID:
// the main window when targetSpaceID is empty or matches its active space, or
// the detached Space window when targetSpaceID is open in one.
func (m *model) selectProjectScope(targetSpaceID string, k scopeKey) {
	if targetSpaceID == "" {
		m.setScope(k)
		return
	}
	if sw := m.layout.spaceWindow(targetSpaceID); sw != nil {
		m.spaceWindowSetScope(sw, k)
		return
	}
	set := m.spacesNow()
	if set.spaceID(set.Space) == targetSpaceID {
		m.setScope(k)
	}
}

// keepProjectFolder keeps dir on node in the sidebar as a project of its own
// (unless a project holds it already), assigns it a random look, places it into
// targetSpaceID (or the current space when empty), and selects its scope. If it
// was archived it is no longer, but the chats in it are.
func (m *model) keepProjectFolder(node, dir, targetSpaceID string) {
	if dir == "" {
		return
	}
	if m.onThisMachine(node) && isHome(dir) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir = filepath.Clean(home) // one canonical entry however home was spelled
		}
	}
	r := keptProject{Node: node, Path: dir, Added: true}
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Projects = slices.Clone(p.Projects)
		if i := slices.IndexFunc(p.Projects, func(o keptProject) bool { return o.fileRoot == r.fileRoot }); i >= 0 {
			p.Projects[i].Added = true
		} else {
			p.Projects = append(p.Projects, r)
		}
		return p
	})
	defs := m.projectsNow()
	if pl := placeKept(defs, r); pl.At >= 0 {
		p := defs[pl.At]
		m.setArchived(false, nil, []scopeKey{{Section: p.ID}, {Section: p.ID, Root: rootKey(p.Roots[pl.Root])}})
		m.selectProjectScope(targetSpaceID, scopeKey{Section: p.ID})
		return
	}
	key := sectionKey(defs, implicitKey(node, dir, ""))
	m.setArchived(false, nil, []scopeKey{{Section: key}})
	if _, ok := signal.Peek(m.Spaces).Looks[key]; !ok {
		m.setLook(key, randomLook())
	}
	// Added in a space, it goes in that one, unless it was moved before.
	set := m.spacesNow()
	targetIdx := set.Space
	if targetSpaceID != "" {
		if idx, _, ok := spaceIndexInSet(set, targetSpaceID); ok {
			targetIdx = idx
		}
	}
	if sp, ok := set.spaceOf(targetIdx); ok {
		if _, why := set.placeOf(key, nil); why != byProject {
			m.moveToSpace(sp.ID, key)
		}
	}
	m.selectProjectScope(targetSpaceID, scopeKey{Section: key})
}

func sidebarFooter(m *model) ggui.Widget {
	host := ggui.Reactive(func() ggui.Widget {
		c, d := m.sessions.conn(), signal.Get(m.settings.DaemonState)
		name := c.Self.GetName()
		switch {
		case d.Starting:
			name = T("Starting daemon…")
		case !c.OK:
			name = T("Daemon unreachable")
		}
		mark := icon(osIcon(c.Self.GetOs())).Size(13)
		parts := []ggui.Widget{
			linkDot(c.OK),
			mark,
			widget.Shrinkable(ui.OverflowTooltip(muted(widget.Text(name).Size(13).NoWrap().Ellipsis()))),
		}
		// The window's own daemon always says its revision: one that
		// says none is from before daemons did.
		if c.OK && c.Self.GetRevision() < protocol.Revision {
			// A daemon from an older build leaves agents' state and
			// approvals out; say so rather than show them blank.
			warn := ui.Tooltip(icon("info").Size(14).Color(skin.DotWaiting),
				T("This daemon is from an older mako. Restart it with this build to see agents' state and approve in the window."))
			parts = append(parts, warn)
		}
		return widget.Row(parts...).Gap(8)
	})
	return widget.Box(widget.Row(
		widget.Expanded(host),
		devicesMenu(m),
		tunnelsMenu(m),
		raceFooterButton(m),
		accountUsageButton(m),
		iconButton("settings", T("Settings"), func() { m.openSettings("") }),
	).Gap(4)).Pad(8, 10, 8, 16).BindHeight(m.footerHeightVal())
}

// Workspace ------------------------------------------------------------------

func workspaceHeader(m *model) ggui.Widget {
	title := ggui.Reactive(func() ggui.Widget {
		if pg, ok := activeSidebarPageDef(m, m.chrome.SidebarPage); ok {
			return pluginMainPageHeaderBar(m, pg, m.clearSidebarPage)
		}
		sel := m.layout.activeTab()
		switch tabKindOf(sel) {
		case tabKindDoc:
			return docHeader(m, sel, signal.Get(m.layout.Docs)[sel])
		case tabKindDiff:
			return diffHeaderBar(m, sel, signal.Get(m.layout.Diffs)[sel])
		case tabKindPlugin:
			return pluginTabHeaderBar(m, sel, signal.Get(m.layout.PluginTabs)[sel])
		case tabKindWeb:
			return webTabHeaderBar(m, sel, signal.Get(m.layout.WebTabs)[sel])
		}
		s, ok := sessionIn(m.sessions.list(), sel)
		if !ok {
			return widget.Text("mako").Size(14).Weight(ggui.WeightMedium)
		}
		id := s.GetId()
		row := []ggui.Widget{
			sessionLiveTile(m, id),
			widget.Shrinkable(sessionHeading(m, s, sessionTitle(s, m.sessions.titles()[id]))),
			widget.Spacer(),
			teamAsks(m, id),
			widget.Shrinkable(sessionBranch(s)),
			workTreeChanges(m, s),
		}
		if chip := worktreeSetupChip(s); chip != nil {
			row = append(row, chip)
		}
		if tasks := tasksMenu(m, s); tasks != nil {
			row = append(row, tasks)
		}
		var menuEntries []ui.MenuEntry
		if s.GetState() == protocol.StateExited && nodeSupportsRevision(m.sessions.conn(), m.sessions.nodes(), s.GetNodeId(), protocol.RevisionResumeSession) {
			resuming := m.sessions.isResuming(id)
			menuEntries = append(menuEntries, ui.MenuItem(resumeActionLabel(s, resuming), func(ggui.UI) { m.resumeSession(id) }).Disabled(resuming))
		}
		menuEntries = append(menuEntries,
			ui.MenuItem(T("Rename…"), func(ggui.UI) { m.askRename(id) }).Shortcut(chordLabel(shortcutHint(signal.Get(m.Prefs), signal.Get(m.customActions.List), "rename_session"))),
		)
		if ok, _ := m.canSwitchAgent(id); ok {
			menuEntries = append(menuEntries, ui.MenuItem(T("Switch agent…"), func(ggui.UI) { m.askSwitchAgent(id, "") }))
		}
		if ok, _ := m.canPromoteToWorktree(id); ok {
			menuEntries = append(menuEntries, ui.MenuItem(T("Move to worktree…"), func(ggui.UI) { m.askPromoteWorktree(id) }))
		}
		menuEntries = append(menuEntries,
			ui.MenuItem(T("Detach tab"), func(ggui.UI) { m.closeTab(id) }),
			ui.MenuItem(T("Show details"), signal.Action(m.chrome.showDetails)),
			ui.MenuSeparator(),
			m.deleteItem(m.focusedWindow, id),
		)
		return widget.Row(append(row,
			iconMenu(ui.MenuWith(icon("ellipsis"), menuEntries...).Name(T("Session actions")), 6))...,
		).Gap(10)
	})
	// With no open panel ahead of the workspace, the header runs from the
	// window's left edge and leaves the traffic lights their room.
	swapped := ggui.Map(m.layout.ShownDoc, sidebarsSwapped)
	titleRoom := m.titlebarRoom()
	room := ggui.Derived(func(read ggui.Read) float64 {
		if m.leadingPanelOpen(read.Get(m.layout.ShownDoc)) {
			return 0
		}
		return read.Get(titleRoom)
	})
	toggle := func(right bool) ggui.Widget {
		glyph := pick(right, "panel-right", "panel-left")
		return ggui.View(swapped, func(s bool) ggui.Widget {
			if right != s {
				return iconButton(glyph, T("Toggle details"), func() { m.chrome.toggleDetails() })
			}
			return iconButton(glyph, T("Toggle sidebar"), func() { m.chrome.toggleSidebar() })
		})
	}
	return titlebar(m, widget.Box(widget.Row(
		titlebarGap(room, 2),
		toggle(false),
		widget.Expanded(title),
		keymapStatusBadge(m),
		toggle(true),
	).Gap(8)).Pad(0, 10, 0, 0).BindHeight(m.headerHeightVal()))
}

// whereCrumb is where a session runs, short: its node on a chip, and the
// last two folders of its path, the whole in a tooltip.
func whereCrumb(host, path string) ggui.Widget {
	short := path
	if parts := strings.Split(path, "/"); len(parts) > 3 {
		short = "…/" + strings.Join(parts[len(parts)-2:], "/")
	}
	chip := widget.Box(muted(widget.Text(strings.TrimSuffix(host, ".local")).Size(11.5).NoWrap())).
		Pad(2, 7).Radius(5).Fill(skin.Surface2)
	return ui.Tooltip(widget.Row(chip, widget.Shrinkable(muted(widget.Text(short).Size(13).NoWrap().Ellipsis()))).Gap(6).Align(widget.AlignCenter),
		fmt.Sprintf("%s:%s", host, path))
}

func sessionIn(sessions []*protocol.SessionInfo, id string) (*protocol.SessionInfo, bool) {
	for _, s := range sessions {
		if s.GetId() == id {
			return s, true
		}
	}
	return &protocol.SessionInfo{}, false
}

// editSession changes the listed session id through edit, on a copy: the
// listing held is shared, and must not change under it.
func (m *model) editSession(id string, edit func(*protocol.SessionInfo)) {
	m.sessions.editSession(id, edit)
}

// tab is one of a pane's tabs: the session's program and its title, in
// a rounded box, raised as the one the pane shows and ringed in tint, its
// project's colour, in the current pane.
//
// kids are the agents it spawned, shown in it, marked after its glyph.
func tab(m *model, s *protocol.SessionInfo, selected, focused bool, title string, kids []*protocol.SessionInfo) ggui.Widget {
	id := s.GetId()
	label := sessionTitle(s, title)
	fg := pick[color.Color](selected, skin.Fg, skin.Muted)
	dot := m.dotFor(id)
	var glyph ggui.Widget = agentGlyph(s.GetAgent(), fg).Size(14)
	if len(kids) > 0 {
		glyph = widget.Row(glyph, familyMarks(m, kids)).Gap(6).Align(widget.AlignCenter)
	}
	// The dot has room only while it shows, at work, waiting or done.
	t := ui.EditorTab(label, func() { m.selectSession(id) }).
		Status(surface.Widget(&activityDot{state: dot, quiet: true})).StatusWhile(func() bool { return dot() != dotRest }).
		Icon(glyph).
		MaxLabelWidth(168).Selected(selected).Current(focused).
		OnClose(func() { m.closeTabButton(id) }).CloseName(Tf("Close %s", label))
	return sessionMenu(m, t, id, label, true)
}

// underlined draws a 2px line along the bottom of its child, as wide as the
// child: the active tab's marker.
type underlined struct {
	child    ggui.Widget
	color    color.Color
	resolved color.Color // color under the theme the widget was laid out in
}

func (u *underlined) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	u.resolved = ggui.ResolveColor(u.color, env)
	return ggui.MeasureWidget(u.child, c, env)
}

func (u *underlined) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(u.child, r)
	dst.FillRect(ggui.Rect{Origin: ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-2), Size: ggui.Sz(r.Size.W, 2)}, u.resolved)
}

// borderless drops the outline a stock control draws, for the icon
// triggers in the header.
// iconMenu is a menu whose button is an icon alone, padded by pad as the
// icon buttons beside it are, and drawn as they are, without a border. A
// menu's button is otherwise padded as one with a label.
func iconMenu(menu *ui.MenuWidget, pad float64) ggui.Widget {
	menu.Trigger().Ghost().Pad(pad)
	return menu
}

func borderless(w ggui.Widget) ggui.Widget {
	return uitheme.Override(func(t *uitheme.Tokens) {
		t.Border = color.Transparent
		t.InputBorder = color.Transparent
		t.CardShadow = ggui.ShadowStyle{}
	}, w)
}

// pane identifies what the main area shows.
type pane struct {
	ID    string
	Ready bool
}

func emptyState(m *model) ggui.Widget {
	return widget.Center(widget.Column(
		icon("square-terminal").Size(36).Color(skin.ExtraMuted),
		widget.Text(T("No session open")).Size(16).Weight(ggui.WeightMedium),
		muted(widget.Text(T("Pick a session in the sidebar, or start an agent on any node in the mesh.")).Size(13)),
		widget.EmptyBox().Height(4),
		ui.Button(T("New session"), func(ggui.UI) { m.openNew("", "") }),
	).Gap(10).Align(widget.AlignCenter))
}

// composer is the Chat lens's message box: it types a line into that
// session's live terminal followed by Enter. Terminal mode has no composer;
// the terminal itself takes the keys, as ovis does.
func composer(m *model, id string, state *chatState) ggui.Widget {
	// In the transcript's lane, as wide as its text.
	return surface.Widget(&lane{child: widget.Box(composerBody(m, id, state, false, false)).Pad(10, 0, 14, 0)})
}

// composerBody is the composer itself, with the panels over it; docked,
// its box is drawn for the dock it sits in.
func composerBody(m *model, id string, state *chatState, docked, compact bool) ggui.Widget {
	refs := &state.menu.files.refs
	disabled := ggui.Map(m.sessions.Attached, func(attached []string) bool { return !slices.Contains(attached, id) })
	// An image pasted goes with the message, as files attached do: shown
	// over its text, and sent by its path after it.
	insert := m.attacher(id)
	// Enter sends at once; Shift+Enter breaks the line, and the box grows
	// with the lines to a few before it scrolls. ↑ and ↓ over an empty box
	// bring back what was sent. A draft that begins with a slash lists the
	// agent's commands over the box, whose keys come first.
	defaultPlaceholder := T("Message the agent. Enter sends, Shift+Enter adds a line")
	lines := 2
	if compact {
		defaultPlaceholder, lines = T("Reply"), 1
	}
	var field *ui.TextFieldWidget
	draft := refs.binding(state.draft, func() int { return field.Input().EditingState().Caret })
	field = m.bindKeymapTextField(
		ui.TextField(draft).Lines(lines).
			Placeholder(defaultPlaceholder).
			Name(T("Message")).
			BindDisabled(disabled).
			OnPasteImage(func(png []byte) bool { m.pasteImage(id, png, insert); return true }),
		// Tab completes a command, meta prompt, or ghost text suggestion rather
		// than moving focus on (unless bound by the window keymap); Escape
		// cancels a running meta prompt.
		func(ev ggui.KeyEvent) bool {
			if ev.Key == ggui.KeyEscape && plainKey(ev) && state.metaPrompts != nil && signal.Peek(state.metaPrompts.running) {
				return true
			}
			return m.menuClaims(id, state, ev) || m.ghostClaims(id, state, field.Input(), ev)
		},
		func(ev ggui.KeyEvent) bool {
			plain := !ev.Mods.Shift && !ev.Mods.Alt && !ev.Mods.Ctrl && !ev.Mods.Meta
			if ev.Key == ggui.KeyEscape && plain && state.metaPrompts.cancel() {
				return true
			}
			if refs.deleteAt(field.Input(), ev) || m.menuKey(id, state, ev) {
				return true
			}
			if m.ghostKey(id, state, field.Input(), ev) {
				return true
			}
			switch {
			case (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter) && !ev.Mods.Shift && !ev.Mods.Alt:
				if ev.Mods.Ctrl || ev.Mods.Meta {
					if s, ok := m.session(id); ok && protocol.AtWork(s.GetStatus()) {
						if m.ompRPCControls(id) {
							if state.sendablePeek() {
								m.steerOMPQueue(id, state)
							}
							return true
						}
						if m.canQueueSteerPeek(id) {
							if state.sendablePeek() {
								m.sendComposerWithMode(id, m.followUpMode(true))
							}
							return true
						}
					}
				}
				m.sendComposerWithMode(id, m.followUpMode(false))
				return true
			case ev.Key == ggui.KeyEscape && plain:
				return m.handleSideQuestionEscape(id)
			case ev.Key == ggui.KeyArrowUp && plain:
				return m.recallComposer(id, -1)
			case ev.Key == ggui.KeyArrowDown && plain:
				return m.recallComposer(id, 1)
			}
			return false
		},
	)
	editor := chatText(m, ghostComposerField(m, id, state, field, defaultPlaceholder))
	editor = m.mentionEditor(id, state, field.Input(), editor)
	bar := composerBar(m, id, state, field.Input(), disabled, compact)
	rows := []ggui.Widget{
		hostPresence(state),
		m.ompMediaComposerStatus(id),
		attachmentStrip(m, m.attachments(id, state)),
	}
	gap := 6.0
	if compact {
		gap = 0
		// Multiline fields reserve eight theme spaces. Keep that minimum
		// below one line so the row centers the text at its natural height.
		editor = uitheme.Override(func(t *uitheme.Tokens) {
			t.Space = ggui.Px(2)
			t.FieldPad.Left = 2
		}, editor)
		// The buttons stay at the bottom as the text grows, and level with a
		// single line of it, which the empty box keeps as high as they are.
		attach := widget.Box(widget.HugX(widget.Center(bar.attach))).Height(roundButtonSize)
		text := widget.Row(widget.Box(widget.EmptyBox()).Height(roundButtonSize), widget.Expanded(editor)).Align(widget.AlignCenter)
		rows = append(rows, widget.Row(attach, widget.Expanded(text), bar.actions).Gap(6).Align(widget.AlignEnd))
	} else {
		rows = append(rows, editor, widget.Row(widget.Expanded(bar.controls), bar.actions).Gap(6).Align(widget.AlignCenter))
	}
	content := widget.Column(rows...).Gap(gap).Stretch()
	var box ggui.Widget
	switch {
	case compact:
		box = widget.Box(content).Fill(skin.Surface2).Border(1, skin.Border).Radius(10).Pad(6, 8)
	case docked:
		box = widget.Box(content).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(dockInner).Pad(10, 10, 8, 14)
	default:
		box = widget.Box(content).Fill(skin.Surface1).Border(1, skin.Border).Radius(composerRadius).Pad(12, 12, 8, 12)
	}
	if compact {
		sonar := ggui.If(ggui.Derived(func(read ggui.Read) bool { return len(teamOf(m.sessions.list(), id)) == 0 }), func() ggui.Widget {
			return sonarButton(m, id, state)
		})
		footer := widget.Row(sonar, widget.Expanded(widget.HugY(widget.Align(bar.controls).Right()))).Align(widget.AlignCenter)
		box = widget.Column(box, widget.Padding(footer, 0, 6)).Gap(4).Stretch()
	}
	return widget.Column(
		m.ompDesktopPanels(id, state),
		m.ompQueueInline(id, state.ompPanelOpen("queue")),
		metaPromptRunningBar(state.metaPrompts),
		composerMenu(m, id, state), box,
	).Stretch()
}

// composerMaxHeight is as tall as the composer's text grows, about ten
// lines, before it scrolls.
const composerMaxHeight = 220

// composerField wraps a multiline text field so it grows up to
// composerMaxHeight and scrolls smoothly beyond that, both with the mouse
// wheel / scrollbar and as typing or cursor movement moves the caret. Its
// words can be looked up, as the conversation's can.
func composerField(m *model, field *ui.TextFieldWidget) ggui.Widget {
	return lookUpDraft(m, field.Input(), widget.Box(inlineField(field)).MaxHeight(composerMaxHeight))
}

// ghostComposerField is composerField for a session's chat composer: it
// also paints the agent's inline ghost text suggestion.
func ghostComposerField(m *model, id string, state *chatState, field *ui.TextFieldWidget, defaultPlaceholder string) ggui.Widget {
	tracked := panePrimaryFocus(m, state.composerFocus.Attach(inlineField(field)))
	ghost := surface.Widget(newGhostField(m, id, state, field, tracked, defaultPlaceholder))
	return lookUpDraft(m, field.Input(), widget.Box(ghost).MaxHeight(composerMaxHeight))
}

// inlineField drops a text field's own chrome inside the composer box, so
// the box is the one surface, as in Paseo.
func inlineField(field *ui.TextFieldWidget) *ui.TextFieldWidget {
	return field.Ghost()
}

// Details panel --------------------------------------------------------------

// panelTabs is the right panel's strip of tabs: as tall as the workspace
// header, so the line under it runs on from the header's, and drawn as the
// panes' tabs are, flat cells underlined when chosen.
func panelTabs(chosen ggui.Readable[int], choose func(int), labels ...string) ggui.Widget {
	return ggui.View(chosen, func(current int) ggui.Widget {
		cells := make([]ggui.Widget, len(labels))
		for i, label := range labels {
			fg, line := skin.Muted, color.Color(skin.Surface0)
			if i == current {
				fg, line = skin.Fg, skin.AccentBright
			}
			content := []ggui.Widget{widget.Text(label).Size(13).Color(fg).NoWrap()}
			if label == T("Source Control") {
				content = append([]ggui.Widget{tabGlyph(gitTab, i == current)}, content...)
			}
			btn := ui.ButtonWith(widget.Box(widget.Row(content...).Gap(5).Align(widget.AlignCenter)).Height(headerHeight),
				func(ggui.UI) { choose(i) }).Ghost().Pad(0, 9).Radius(0).Name(label)
			cells[i] = surface.Widget(&underlined{child: btn, color: line})
		}
		// Too narrow for them all, the tabs scroll sideways.
		return widget.Box(widget.Scroll(widget.Row(cells...)).Horizontal().Bar(color.Transparent)).Height(headerHeight).Pad(0, 4)
	})
}

func prop(label, value string) ggui.Widget {
	return widget.Column(
		widget.Text(label).Size(11.5).Color(skin.ExtraMuted),
		widget.Text(value).Size(13).Selectable(),
	).Gap(3).Stretch()
}

// nodeRows are the settings' rows of nodes, this computer and those on the
// mesh with it.
func nodeRows(m *model, nodes []*protocol.Node) []ggui.Widget {
	rows := make([]ggui.Widget, 0, len(nodes))
	for _, n := range nodes {
		var ask ggui.Widget = widget.EmptyBox()
		switch {
		case n.GetSource() == "self":
			ask = ui.Button(T("Set up"), func(ggui.UI) { m.settings.show("computer", "") }).Outline().Name(T("Set up this computer"))
		case reachable(n):
			id := n.GetId()
			actions := []ggui.Widget{
				iconButton("hard-drive", T("Browse files"), func() { m.openBrowser(id, "~", "") }),
				iconButton("arrow-right-left", T("Forward a port…"), func() { m.askTunnel(id) }),
			}
			if linkDown(n) { // reached through another node meanwhile
				actions = append(actions, iconButton("refresh-cw", T("Reconnect"), func() { m.relink(n) }))
			}
			ask = widget.Row(actions...).Gap(2)
		case linkDown(n):
			// Not let in reads the same as not linked: only a link made
			// says which.
			ask = relinkButton(m, n)
		case n.GetPeerId() != "":
			ask = ui.Button(T("Ask to be let in"), func(ggui.UI) { m.requestAccess(n) }).Outline()
		}
		self := n.GetSource() == "self"
		rows = append(rows, deviceRow(pick(self, "laptop", "monitor"), n.GetName(),
			joinNonEmpty(pick(self, T("This computer"), n.GetAddr()), n.Platform()), nodeLinkLine(m, n),
			[]ggui.Widget{nodeDot(n), trustBadge(n, nodes), outdatedBadge(n), legacyDaemonBadge(n)}, ask))
	}
	return rows
}

// deviceRow is a device in the settings' list: its name with how it stands,
// over what it is and how its link is, and what to do with it.
func deviceRow(glyph, name, about string, link ggui.Widget, marks []ggui.Widget, actions ggui.Widget) ggui.Widget {
	title := append([]ggui.Widget{
		widget.Shrinkable(ui.OverflowTooltip(widget.Text(name).Size(13.5).NoWrap().Ellipsis())),
	}, marks...)
	lines := []ggui.Widget{widget.Row(title...).Gap(8).Align(widget.AlignCenter)}
	if about != "" {
		lines = append(lines, ui.OverflowTooltip(muted(widget.Text(about).Size(12)).NoWrap().Ellipsis()))
	}
	return widget.Box(widget.Row(
		icon(glyph).Size(17).Color(skin.Muted),
		widget.Expanded(widget.Column(append(lines, link)...).Gap(3).Stretch()),
		actions,
	).Gap(14).Align(widget.AlignCenter)).Pad(12, 16)
}

// legacyDaemonBadge marks an SSH host where a makod an older build started
// for SSH alone still runs: it is what shows beside the host as a node that
// lets no one in.
func legacyDaemonBadge(n *protocol.Node) ggui.Widget {
	home := sshremote.LegacyDaemonHome(n)
	if home == "" {
		return widget.EmptyBox()
	}
	return ui.Tooltip(badge(T("old daemon left running"), skin.DotWaiting), Tf("A makod that an older mako started in %s still runs on this host. It can keep the mesh port from the makod in use, and show as a node of its own that lets no one in. Stop it on the host with %s; its sessions stop with it.", home, sshremote.LegacyDaemonStopCommand(home)))
}

// trustBadge says how this node and n stand: whether each lets the other
// in, or which of nodes this one reaches n through.
func trustBadge(n *protocol.Node, nodes []*protocol.Node) ggui.Widget {
	if linkDown(n) && n.Standing() == protocol.StandingNone {
		return widget.EmptyBox() // unknown until it is linked
	}
	switch n.Standing() {
	case protocol.StandingSelf:
		return widget.EmptyBox()
	case protocol.StandingBoth:
		return badge(T("Both ways"), skin.DotRunning)
	case protocol.StandingUs:
		return badge(T("You can use it"), skin.DotRunning)
	case protocol.StandingVia:
		return badge(Tf("Via %s", nodeName(nodes, n.GetVia())), skin.Muted)
	case protocol.StandingThem:
		return badge(T("It can use this one"), skin.Muted)
	}
	return badge(T("No access"), skin.Muted)
}

// outdatedBadge marks a node whose daemon is from an older build than the
// window's, which leaves newer parts of its replies out.
func outdatedBadge(n *protocol.Node) ggui.Widget {
	if !n.Outdated() {
		return widget.EmptyBox()
	}
	return badge(T("out of date"), skin.DotWaiting)
}
