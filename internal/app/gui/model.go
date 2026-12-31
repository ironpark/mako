package gui

import (
	"cmp"
	"context"
	"image"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ggstaxx/ggtex/texview"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/lookup"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/shaderfx"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// newSession is the new-session dialog's form.
type newSession struct {
	Agent                string // a target: agent, or agent:profile
	Model                string
	Effort               string
	OrchestratorPlanner  string
	OrchestratorExecutor string
	Yolo                 *bool // nil inherits agent/profile default
	Name                 string
	NodeID               string
	Project              string
	ParentSessionID      string
	// Worktree starts the session in a new git worktree, on Branch, or
	// without one on a branch the node names after the repository.
	Worktree bool
	Branch   string
	Base     string // the branch the worktree merges into, "" for the one checked out
	Start    string // the commit it starts at, when not Base
	// Prompt is the agent's first prompt.
	Prompt string
	// Attached are the files Prompt goes with, by their paths on this
	// machine, wherever the session starts: submitLaunch sends another
	// node copies, whose paths are never kept here.
	Attached []string
	// Team is the name of the team the agent leads, started with it; ""
	// for none.
	Team string
	// RaceTargets are extra agent targets run in parallel isolated worktrees
	// alongside Agent for A/B comparison. Picking another Agent or node
	// drops them.
	RaceTargets []string
}

// firstPrompt is what the agent starts with: Prompt, and files, where its
// node keeps those attached, by their whole paths, as a new worktree has
// none of the folder's uncommitted files.
func (f newSession) firstPrompt(files outgoing) string {
	return strings.TrimSpace(files.message(cmp.Or(files.prompt, f.Prompt), files.files, ""))
}

// model is the GUI's state. Signals are touched on the UI goroutine only;
// workers hand results back through post.
type model struct {
	cfg  *config.Config
	post func(func())
	// hostDial, when set, gives the client session hosts' actions go
	// through, in place of the link's: a test's.
	hostDial func(context.Context) (hostActor, error)
	// host is the app's, or a probe's, which shows the notifications;
	// notifyFailed says once why one could not be shown.
	app          *ggui.App // nil under a probe
	host         ggui.Host
	notifyFailed sync.Once
	// Optional platform test hooks (nil in production).
	setBadgeHook            func(string)
	setProgressHook         func(ggui.ProgressState, float64)
	traySupported           func() bool
	globalShortcutSupported func() bool
	globalShortcutRegister  func(chord string, fn func()) (func(), error)
	// transfers tracks active file uploads/downloads for Window.SetProgress.
	transfers *transferTracker
	// pendingDeepLink holds a mako:// deep link received before the first
	// daemon poll populates Sessions and Spaces. UI goroutine only.
	pendingDeepLink *deepLink
	// renderMarks paints what is drawn on an image, for its copy: on the
	// GPU, but for a test's.
	renderMarks func([]annotate.Item, ggui.Size) []annotate.Layer
	// mediaPixels reads an image shown back, for its copy: on the GPU too.
	mediaPixels func(mdview.Image) image.Image
	// link is the daemon the window talks to, shared with the workers
	// that poll it; see link.go.
	link *daemonLink

	Prefs *ggui.StateValue[prefs]
	// Spaces are the spaces, the workspace's, and spaceSet them with the
	// one shown; see spaces.go.
	Spaces   *ggui.StateValue[spaceList]
	spaceSet *ggui.DerivedValue[spaceSet]
	// Themes are the user's themes, by name; ThemesRead counts their
	// readings from disk, so the editor starts again on what was read.
	Themes     *ggui.StateValue[map[string]skin.Palette]
	ThemesRead *ggui.StateValue[int]
	// Shaders holds compiled built-in presets and user WGSL shaders from
	// ~/.mako/shaders; ShadersRead advances on every reload.
	Shaders     *shaderfx.Catalog
	ShadersRead *ggui.StateValue[int]
	// Fonts holds the discovered installed system font families, loaded off
	// the UI goroutine; FontsGen advances on every refresh.
	Fonts      *ggui.StateValue[fontCatalog]
	FontsGen   *ggui.StateValue[uint64]
	fontLoader *fontLoader
	// termFont is the terminals' font, nil for the code font.
	termFont *ggui.Font
	// settings is the Settings page's: navigation, drafts, configuration
	// mirrors, catalogs, daemon control and access; see settings_state.go.
	// UI goroutine only.
	settings *settingsState
	// daemonLog is the daemon log tail shared with the poll goroutine; see
	// daemon_log_state.go.
	daemonLog daemonLogState
	// overlays owns transient dialogs, find/search bars, review drawer, and
	// in-memory approval/inbox drafts; see overlay_state.go. UI goroutine only.
	overlays *overlayState
	// chrome owns sidebar/details panels, scope, scaled bar heights, backdrop
	// sizes, tray/visibility, badge, global shortcut, and quit state; see
	// chrome_state.go. UI goroutine only.
	chrome *chromeState

	pickers     *pickerState // the command palette and quick open; see pickers.go
	chatSearch  *chatSearch  // the sidebar's, pulled down over its pages; see chatsearch.go
	chatArchive *chatArchive // the sidebar's, pulled up over its foot; see archive.go
	appearance  *ggui.StateValue[windowAppearance]
	toaster     *toaster // notices over the window, such as a dropped file sent

	openExternalURL func(string) error           // optional override for platform.OpenURL in tests
	openTempDir     string                       // optional temp root for staged remote OpenTarget files in tests
	openFwdMu       sync.Mutex                   // guards lazy initialization of openForwarder
	openForwarder   *openforward.Forwarder       // 5-min idle auto-forwarder for OpenTargetEvent URLs
	openBrowserHook func(node, path, sel string) // optional override for openBrowser in headless tests
	ws              *wsState                     // how the workspace is kept and written down; see wsstate.go
	layout          *layoutState                 // UI-goroutine-only tab, pane, drag, multi-window, and doc state; see layout_state.go
	windows         *windowRegistry              // cross-goroutine thread-safe secondary window registry; see window_registry.go
	sessions        *sessionViewState            // UI-goroutine-only mesh/node/session/attach/unread/launch state; see session_view_state.go
	prefsWriter     *fileWriter                  // writes gui.json
	launches        launchFile                   // the new sessions not started yet
	persist         *persister                   // writes config.json and themes; see editConfig
	titleCache      *titleCache                  // titles.json; see titlecache.go
	// Devices are the mesh's devices, and those the daemon borrows;
	// devicesAt is when the poll last asked for them, on its goroutine.
	Devices      *ggui.StateValue[deviceList]
	devicesAt    time.Time
	window       *ggui.Window       // nil under a probe
	lookUps      lookup.Tracker     // force clicks that look words up; see lookup.go
	AccountUsage *accountUsageState // session-independent global account quotas; see accountusage.go
	Races        *raceState         // multi-agent A/B comparison races; see race.go

	files *filesState // the Files tab's; see filesstate.go

	hl  *highlighter // highlighting, which takes languages from ext; see highlight.go
	ext *extState    // the extensions and MCP servers; see extstate.go
	// plugins are the daemon's plugins; see plugins.go.
	plugins       *pluginsState
	customActions *customActionsState // lightweight QuickJS actions.js & cross-device prompts; see custom_actions.go
	providers     *providersState     // decision-model & API keys; see providers.go
	policies      *policiesState      // the daemon's permission policies; see policies.go
	// store is the plugin store's: the registries' listings and the
	// registries themselves; see pluginstore.go.
	store *storeState
	// addons is what the stores are searched for; see addons.go.
	addons *addonSearch

	diffChanges *diffChangesState // open diff tabs' change lists; see diffchanges.go
	diffSearch  *diffSearchState  // workspace-level cross-file diff search; see diffsearch.go
	// Roots are the folders the Files, Git and forge tabs show; see
	// panelRoots.
	Roots *ggui.DerivedValue[panelRoots] // the project's folder the tab shows; see repoFolder
	// dark is whether the theme shown is dark, for what changes with that
	// alone, as a page's diagrams: not every setting the theme is read from.
	dark *ggui.DerivedValue[bool]

	// formulas are the mathematics pages show, laid out (math.go): made
	// for the first.
	formulas *texview.Cache
	// openChat says the settings open an agent's tab in its chat.
	openChat ggui.Readable[bool]
	// botAvatar follows Prefs.BotAvatar so sidebar avatars ignore unrelated
	// preference writes.
	botAvatar ggui.Readable[botAvatarPrefs]
	// keptProjects, projectDefs, allSections, liveWhereabouts, and liveSpaceSec
	// memoize Prefs.Projects, groupProjects, whereabouts, and per-space sections
	// across the sidebar, agent list, and per-pane tab bars.
	keptProjects    ggui.Readable[[]keptProject]
	projectDefs     *ggui.DerivedValue[projectDefsState]
	allSections     *ggui.DerivedValue[[]sessionGroup]
	liveWhereabouts *ggui.DerivedValue[whereabouts]
	liveSpaceSec    map[int]*ggui.DerivedValue[[]sessionGroup]

	Forge   forgeState   // the GitHub tab, and the watch on the branch
	Tunnels *tunnelState // ports of other nodes forwarded here
	web     *webManager  // in-app browser proxies, panel views, and local persistence
	Pick    *folderPick  // the New session dialog's folder picker
	Proj    *projectAsk  // the project dialogs; see projectmenu.go
	Shell   *shellView   // a background command shown in full; see tasks.go
	// treeLines are the lines sessions' work trees have changed, for the
	// header; see sessionheader.go. UI goroutine only.
	treeLines *treeLines

	// recorder keeps the terminal streams the developer option records.
	recorder *streamRecorder

	// updater drives in-app Sparkle 2 updates via ggui/ship/updater.
	updater *updaterState

	// remoteControl holds this window's in-memory opt-in for incoming remote
	// UI actions; it always starts false per window and is never written to
	// shared gui.json.
	remoteControl *ggui.StateValue[bool]
	// clientActions registers this desktop window with makod and executes
	// opt-in remote client actions; see client_actions.go.
	clientActions *guiClientActions
}

func newModel(cfg *config.Config, addr string) *model {
	go i18n.System() // asks the platform, so not on the first frame
	launches := launchesFileFor(addr)
	if addr == "" {
		// The configuration's socket, found now: requests dial it from
		// goroutines, which must not find another should MAKO_HOME change,
		// as it does when a test ends.
		addr, _ = config.SocketPath("")
	}
	prefsWriter := &fileWriter{what: "settings"}
	p := readPrefs(prefsWriter)
	prefsSig := ggui.State(p)
	blocks := builtinBlocks()
	doc := layoutdoc.Default()
	m := &model{
		renderMarks:   annotate.Render,
		mediaPixels:   mediaPixels,
		cfg:           cfg,
		link:          newDaemonLink(addr, p.Daemon),
		Prefs:         prefsSig,
		Spaces:        ggui.State(spaceList{}).WithEqual(func(a, b spaceList) bool { return reflect.DeepEqual(a, b) }),
		Themes:        ggui.State(loadThemes()).WithEqual(maps.Equal),
		ThemesRead:    ggui.State(0),
		Shaders:       shaderfx.NewCatalog(shadersDir),
		ShadersRead:   ggui.State(0),
		Fonts:         ggui.State(fontCatalog{}),
		FontsGen:      ggui.State(uint64(0)),
		fontLoader:    newFontLoader(),
		settings:      newSettingsState(cfg),
		overlays:      newOverlayState(),
		chrome:        newChromeState(prefsSig, p.SidebarSplit, p.SidebarMenu),
		pickers:       newPickerState(),
		ext:           newExtState(cfg),
		plugins:       newPluginsState(),
		customActions: newCustomActionsState(),
		providers:     newProvidersState(),
		policies:      newPoliciesState(),
		store:         newStoreState(),
		addons:        newAddonSearch(),
		files:         newFilesState(),
		ws:            newWsState(),
		layout:        newLayoutState(doc, blocks, prefsSig),
		windows:       newWindowRegistry(),
		sessions:      newSessionViewState(cfg),
		prefsWriter:   prefsWriter,
		launches:      launchFile{name: launches, writer: fileWriter{what: "new sessions"}},
		titleCache:    loadTitleCache(time.Now()),
		hl:            newHighlighter(),
		appearance:    ggui.State(windowAppearance{theme: skin.Theme(skin.Dark), scale: 1}),
		toaster:       newToaster(),
		Devices:       ggui.State(deviceList{}).WithEqual(deepEqual[deviceList]),
		AccountUsage:  newAccountUsageState(),
		Races:         newRaceState(),
		diffChanges:   newDiffChangesState(),
		diffSearch:    newDiffSearchState(),
		Forge:         newForgeState(),
		Tunnels:       newTunnelState(),
		web:           newWebManager(),
		Shell:         newShellView(),
		updater:       newUpdaterState(),
		remoteControl: ggui.State(false),
	}
	m.transfers = newTransferTracker(m)
	m.Shaders.Reload()
	m.layout.initNodeStates(m.builtinNodeStates())
	m.drawWindowDoc(doc)
	m.link.setApproveInApp(p.ApproveInApp)
	m.recorder = newStreamRecorder(recordDir())
	m.recorder.on.Store(p.RecordStreams)
	m.Roots = signal.Derived(m.panelRoots).WithEqual(deepEqual)
	m.diffChanges.FileGroups = signal.Derived(m.fileGitGroups).WithEqual(slices.Equal)
	m.dark = ggui.Derived(func(read ggui.Read) bool { return m.themePalette().Dark })
	m.openChat = ggui.Map(m.Prefs, func(p prefs) bool { return p.OpenView == openChat })
	m.botAvatar = ggui.Map(m.Prefs, func(p prefs) botAvatarPrefs { return p.BotAvatar })
	m.keptProjects = ggui.Map(m.Prefs, func(p prefs) []keptProject { return p.Projects }).WithEqual(slices.Equal)
	m.projectDefs = ggui.Map(m.Spaces, func(l spaceList) projectDefsState {
		return projectDefsState{projects: l.Projects, names: l.Names}
	}).WithEqual(projectDefsState.equal)
	m.allSections = ggui.Derived(func(read ggui.Read) []sessionGroup {
		d := read.Get(m.projectDefs)
		return groupProjects(m.sessions.list(), m.sessions.nodes(), read.Get(m.keptProjects), d.projects, d.names)
	})
	m.liveWhereabouts = ggui.Derived(func(read ggui.Read) whereabouts {
		l := read.Get(m.Spaces)
		all := read.Get(m.allSections)
		read.Get(m.sessions.subagentParentsVer)
		return whereaboutsInState(spaceSet{spaceList: l}, all, m.sessions.subagentParents, true)
	})
	m.liveSpaceSec = map[int]*ggui.DerivedValue[[]sessionGroup]{}
	m.spaceSet = ggui.Combine(m.Spaces, ggui.Map(m.Prefs, func(p prefs) string { return p.ShownSpace }), spaceSetOf).
		WithEqual(func(a, b spaceSet) bool { return reflect.DeepEqual(a, b) })
	m.chrome.Scope = ggui.Combine(m.spaceSet, m.chrome.scopes, func(p spaceSet, scopes map[string]scopeKey) sidebarScope {
		id := p.spaceID(p.Space)
		return sidebarScope{Space: id, scopeKey: scopes[id]}
	})
	m.Pick = newFolderPick(m)
	m.Proj = newProjectAsk()
	m.persist = newPersister(func() func(func()) { return m.post })
	m.clientActions = newGUIClientActions(m.buildClientInfoSnapshot())
	m.chatSearch = newChatSearch(m)
	m.chatArchive = newChatArchive(m)
	return m
}

// swapSidebars returns a shallow copy of d with the sidebar and details
// panels swapped in the root row, leaving d untouched. Documents without
// both panels in the root row are returned unchanged.
func swapSidebars(d *layoutdoc.Doc) *layoutdoc.Doc {
	if d == nil || d.Root == nil || d.Root.Kind != layoutdoc.KindRow {
		return d
	}
	left, right := -1, -1
	for i, c := range d.Root.Children {
		switch c.ID {
		case layoutdoc.SidebarNode:
			left = i
		case layoutdoc.DetailsNode:
			right = i
		}
	}
	if left < 0 || right < 0 {
		return d
	}
	kids := slices.Clone(d.Root.Children)
	kids[left], kids[right] = kids[right], kids[left]
	root := *d.Root
	root.Children = kids
	out := *d
	out.Root = &root
	return &out
}

// Lookups ------------------------------------------------------------------

// busy reports whether a session's program says it is at work: from its
// terminal here, which hears a report at once, or from its daemon, which
// heard any it sent before the terminal here attached.
func (m *model) busy(id string) bool { return m.sessions.busy(id) }

func (m *model) session(id string) (*protocol.SessionInfo, bool) { return m.sessions.find(id) }

func nodeName(nodes []*protocol.Node, id string) string {
	if n, ok := nodeIn(nodes, id); ok {
		return n.GetName()
	}
	return short(id)
}

func nodeIn(nodes []*protocol.Node, id string) (*protocol.Node, bool) {
	for _, n := range nodes {
		if n.GetId() == id {
			return n, true
		}
	}
	return &protocol.Node{}, false
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// projectName is how a working directory is shown: its last element, as a
// repository name is.
func projectName(dir string) string {
	if dir == "" {
		return "~"
	}
	return filepath.Base(dir)
}

// prettyPath shortens the home directory to ~.
func prettyPath(dir string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rel, err := filepath.Rel(home, dir); err == nil && rel != ".." && !filepath.IsAbs(rel) && (len(rel) < 2 || rel[:2] != "..") {
			if rel == "." {
				return "~"
			}
			return filepath.Join("~", rel)
		}
	}
	return dir
}

// Actions -------------------------------------------------------------------

// selectSession shows a session: in the pane that has it as a tab, or as a
// new tab of the current pane, attaching its terminal if it is not already.
// A new session's tab, not started yet, is shown among the tabs it is with.
func (m *model) selectSession(id string) {
	if id == "" {
		return
	}
	// The space shows the tabs of the session's project, and the
	// sidebar's active project follows the tab shown.
	if s, ok := m.session(id); ok {
		m.showContext(s)
	} else if space := m.spacesNow().spaceID(m.spacesNow().Space); isLaunchTab(id) {
		if ctx, ok := m.launchContext(space, id); ok {
			m.ws.contexts[space] = ctx
			m.showLayout(layoutKey(space, ctx))
		}
	}
	m.showTab(id)
}

// attachVisible resumes only the active tab of each visible pane. A
// terminal whose stream failed is dialed again too, while its session has
// not exited: a poll that loses the daemon closes the client, and with it
// every stream, and those tabs would otherwise stay disconnected until
// each is clicked.
func (m *model) attachVisible() {
	for _, group := range m.layout.peekTree().groups() {
		id := group.Active
		if id == "" || m.sessions.peekResuming(id) {
			continue
		}
		conn := m.sessions.connOf(id)
		switch {
		case conn != nil && !conn.Failed():
			m.heldUp(id)
		case conn != nil && !m.sessionLive(id):
			// exited: its last screen stays
		default:
			if _, ok := m.session(id); ok && m.redialDue(id) {
				m.attach(id)
			}
		}
	}
	m.attachVisibleMultiWindow()
}

// A terminal dialed again and again, as its stream fails as soon as it
// is made or the daemon is not there, is dialed less and less often: the
// wait after each try doubles from redialMin to redialMax, and starts over
// once one has held for redialMax. Showing the tab dials it at once.
const (
	redialMin = pollInterval
	redialMax = time.Minute
)

// redial is when a tab's terminal was last dialed of itself, and the
// wait before the next.
type redial struct {
	next  time.Time
	delay time.Duration
}

// redialDue reports whether tab id may be dialed again now, noting the try
// if it may.
func (m *model) redialDue(id string) bool { return m.sessions.redialDue(id, time.Now()) }

// heldUp notes that tab id's terminal holds, starting its waits over once
// it has for redialMax past the last.
func (m *model) heldUp(id string) { m.sessions.heldUp(id, time.Now()) }

// sessionLive reports whether the session of tab id is known and has not
// exited.
func (m *model) sessionLive(id string) bool { return m.sessions.isLive(id) }

// attach dials a session's terminal on a worker.
func (m *model) attach(id string) {
	if m.post == nil || m.sessions.isDialing(id) || !isSessionTab(id) {
		return
	}
	if conn := m.sessions.connOf(id); conn != nil {
		if !conn.Failed() {
			return
		}
		m.sessions.detachConn(id)
	}
	info, ok := m.session(id)
	if !ok {
		return
	}
	m.sessions.setDialing(id, true)
	post, wake := m.post, m.wake
	n, _ := m.nodeInfo(info.GetNodeId())
	goos, remote := n.GetOs(), m.remoteID(info.GetNodeId()) != ""
	tap := m.recorder.tap(id, info.GetAgent(), goos)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		var conn *termConn
		if err == nil {
			conn, err = dialTerm(context.Background(), c, info, goos, remote, tap, wake, func() { post(m.syncTitles) }, clipboardWriter(post))
		}
		post(func() {
			m.sessions.setDialing(id, false)
			if err != nil {
				m.connErr(err)
				return
			}
			if !slices.Contains(m.allTabs(), id) {
				conn.Close() // the tab closed while dialing
				return
			}
			m.sessions.setConn(id, conn)
			m.syncTitles()
			m.sessions.markAttached(id)
		})
	}()
}

// closeTab detaches a session's tab, closing its pane if it was the last
// there; the session keeps running.
func (m *model) closeTab(id string) {
	m.clearFindForTab(id)
	if !m.layout.hasTab(id) {
		return
	}
	if isSessionTab(id) {
		if s, ok := m.session(id); ok {
			m.layout.markDetachedTab(id, s.GetNodeId())
		}
	}
	m.editLayout(func(root *layoutNode) int {
		root.remove(id)
		return 0
	})
	m.forgetTab(id)
}

// forgetTab lets go of what the window holds for a tab no layout has: its
// terminal, with the stream and goroutine reading it, its chat and usage,
// and its view.
func (m *model) forgetTab(id string) {
	if state := m.sessions.chats[id]; state != nil {
		state.archived = false // forgetTabs asks again
	}
	m.forgetTabs(func(t string) bool { return t == id })
}

// forgetClosedTabs forgets every tab that is in no layout, shown or not.
// A tab leaves a space not shown, or with a layout another node gave,
// without closeTab, which closes only the tabs shown.
func (m *model) forgetClosedTabs() {
	open := map[string]bool{}
	for _, id := range m.allTabs() {
		open[id] = true
		if state := m.sessions.chats[id]; state != nil {
			state.archived = false
		}
	}
	m.forgetTabs(func(id string) bool { return !open[id] })
	// A file edited and unsaved stays, for opening it again to show the edits.
	var dropDocs []string
	for id, d := range signal.Peek(m.layout.Docs) {
		if !open[id] && !d.Dirty && !d.Saving {
			dropDocs = append(dropDocs, id)
		}
	}
	m.forgetDocs(dropDocs...)
	if m.layout.PluginTabs != nil {
		var dropped []pluginTab
		signal.Update(m.layout.PluginTabs, func(v map[string]pluginTab) map[string]pluginTab {
			var next map[string]pluginTab
			for id, pt := range v {
				if !open[id] {
					if next == nil {
						next = maps.Clone(v)
					}
					delete(next, id)
					dropped = append(dropped, pt)
				}
			}
			if next == nil {
				return v
			}
			return next
		})
		for _, pt := range dropped {
			m.deleteCachedBlockInstance(pt.Block, pt.Scope, pt.Key)
		}
	}
}

// forgetTabs forgets the tabs gone says are, setting the window's state
// once for them all.
func (m *model) forgetTabs(gone func(id string) bool) {
	if ft := signal.Peek(m.overlays.FindTab); ft != "" && gone(ft) {
		m.clearFindForTab(ft)
	}
	// Archived here or in another window, before its tab closes.
	for _, id := range signal.Peek(m.Spaces).Archived {
		if state := m.sessions.chats[id]; state != nil {
			state.archived = true
		}
	}
	m.sessions.forgetTabs(gone)
}

// defaultSessionAgent chooses the initial non-shell agent for a new-session
// tab on nodeID: the last agent launched, else the configured default agent,
// else the first non-shell agent available on nodeID.
func (m *model) defaultSessionAgent(nodeID string) string {
	if last := m.sessions.lastLaunchedAgent(); last != "" && !isShellTarget(last) {
		return last
	}
	if def := signal.Peek(m.Prefs).DefaultAgent; def != "" && !isShellTarget(def) {
		return def
	}
	if targets := sessionAgentTargets(nodeTargets(m.sessions.peekNodes(), nodeID, m.sessions.peekAgents())); len(targets) > 0 {
		return targets[0]
	}
	return "claude"
}

// openNew opens another new session's tab, prefilled for a node and
// project, and gives its state.
func (m *model) openNew(nodeID, project string) *launchState {
	if nodeID == "" && project == "" {
		if n, d, ok := m.scopeLocation(); ok {
			nodeID, project = n, d
		}
	}
	nodeID, project = m.launchLocation(nodeID, project)
	return m.openNewAt(nodeID, project)
}

// openNewAt uses the location already chosen by the caller.
func (m *model) openNewAt(nodeID, project string) *launchState {
	f := newSession{Agent: m.defaultSessionAgent(nodeID), NodeID: nodeID, Project: project}
	if f.Project != "" {
		if placeIn(m.projectsNow(), f.NodeID, f.Project, "", "").At >= 0 {
			m.showProjectTabs(rootScope(m.projectsNow(), fileRoot{Node: f.NodeID, Path: f.Project}))
		}
	}
	_, l := m.newLaunch(f)
	return l
}

// openSubagentIn opens a new-session tab prefilled as a subagent of parentID
// inside sw (or the main workspace when sw is nil).
func (m *model) openSubagentIn(sw *spaceWindowState, parentID string) *launchState {
	s, ok := m.session(parentID)
	if !ok {
		return nil
	}
	nodeID, project := s.GetNodeId(), s.GetProject()
	if nodeID == "" {
		nodeID = m.sessions.selfID()
	}
	f := newSession{
		Agent:           m.defaultSessionAgent(nodeID),
		NodeID:          nodeID,
		Project:         project,
		ParentSessionID: parentID,
	}
	if sw != nil {
		if sw.sidebarPage != nil && signal.Peek(sw.sidebarPage) != "" {
			signal.Set(sw.sidebarPage, "")
		}
		if k := sessionScope(m.projectsNow(), s); k.Section != "" {
			ctx := k.context()
			signal.Set(sw.context, ctx)
			m.ws.contexts[sw.spaceID] = ctx
		}
		id, l := m.sessions.nextLaunch(f)
		focus := m.activateTabInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), id)
		if sw.focusGroup != nil {
			signal.Set(sw.focusGroup, focus)
		}
		return l
	}
	if f.Project != "" {
		if placeIn(m.projectsNow(), f.NodeID, f.Project, "", "").At >= 0 {
			m.showProjectTabs(rootScope(m.projectsNow(), fileRoot{Node: f.NodeID, Path: f.Project}))
		}
	}
	_, l := m.newLaunch(f)
	return l
}

// launching reports whether a new session's tab is open.
func (m *model) launching() bool { return slices.ContainsFunc(m.layout.peekTabs(), isLaunchTab) }

// launch starts a session directly, as the tab bar's quick buttons do.
func (m *model) launch(agent, nodeID, project string) {
	m.startSession("", newSession{Agent: agent, NodeID: nodeID, Project: project}, outgoing{})
}

// submitLaunch starts the session new session's tab id describes, once the
// images pasted in it are written.
func (m *model) submitLaunch(id string) {
	l := m.launchOf(id)
	if signal.Peek(l.Starting) {
		return
	}
	if l.pasting > 0 {
		l.submitPasted = true
		signal.Set(l.Err, "")
		signal.Set(l.Starting, true)
		return
	}
	f := signal.Peek(l.Form)
	if isShellTarget(f.Agent) {
		m.startLaunch(id, l, f, f.Prompt)
		return
	}
	signal.Set(l.Err, "")
	// A prompt that calls a meta prompt starts the session with what it
	// makes; f keeps the call, should the session not start.
	f.Attached, f.RaceTargets = slices.Clone(f.Attached), slices.Clone(f.RaceTargets)
	l.submitted = f
	m.expandDraft(m.submittedMetaPrompts(id, l, f), f.Prompt, func(prompt string) {
		m.startLaunch(id, l, f, prompt)
	})
}

// startLaunch starts the session f, of new session's tab id, describes, with
// prompt, what f's makes, once the files it goes with are on its node.
func (m *model) startLaunch(id string, l *launchState, f newSession, prompt string) {
	tooLong := func(firstArg, most int, why string) bool {
		if len("--cloud=")+firstArg <= most {
			return false
		}
		signal.Set(l.Starting, false)
		signal.Set(l.Err, why)
		return true
	}
	start := func(files outgoing) {
		files.prompt = prompt
		if isCloudTarget(f.Agent) && len(files.files) == 0 &&
			tooLong(len(f.firstPrompt(files)), cloudFirstArgMax, T("The first message is too long for a cloud session.")) {
			return
		}
		if isCloudTarget(f.Agent) && len(files.files) > 0 {
			withFiles := T("The first message with its attached text is too long for a cloud session.")
			if tooLong(len(strings.TrimSpace(prompt)), cloudFirstArgMax-(2<<10), withFiles) {
				return
			}
			signal.Set(l.Err, "")
			signal.Set(l.Starting, true)
			m.attachForCloud(f.NodeID, f.Project, files, func(files outgoing, err error) {
				if m.sessions.peekLaunch(id) != l {
					return // closed meanwhile
				}
				if err != nil {
					signal.Set(l.Starting, false)
					signal.Set(l.Err, Tf("Could not attach the files: %s", nodeErr(err)))
					return
				}
				if tooLong(len(f.firstPrompt(files)), cloudFirstArgMax, withFiles) {
					return
				}
				m.startSession(id, f, files)
			})
			return
		}
		if len(raceTargetSet(f.Agent, f.RaceTargets)) >= 2 {
			m.startRace(id, f, files)
			return
		}
		m.startSession(id, f, files)
	}
	here, marked := m.onThisMachine(f.NodeID), l.marks.has(f.Attached...)
	if len(f.Attached) == 0 || here && !marked {
		start(outgoing{files: f.Attached})
		return
	}
	signal.Set(l.Err, "")
	signal.Set(l.Starting, true)
	fail := func(why string) {
		signal.Set(l.Starting, false)
		signal.Set(l.Err, why)
	}
	// send starts the session with the files, those marked as copies with
	// their marks. Another node gets the images themselves too.
	send := func(copies []markedCopy) {
		if here {
			start(outgoingOf(f.Attached, copies, copyPaths(copies)))
			return
		}
		m.sendFiles(f.NodeID, append(slices.Clone(f.Attached), copyPaths(copies)...), func(sent []string, err error) {
			if m.sessions.peekLaunch(id) != l {
				return // closed while they were sent
			}
			if err != nil {
				fail(Tf("Could not send to %s", nodeName(m.sessions.peekNodes(), f.NodeID)) + ": " + err.Error())
				return
			}
			n := len(f.Attached)
			start(outgoingOf(sent[:n:n], copies, sent[n:]))
		})
	}
	if !marked {
		send(nil)
		return
	}
	m.copyMarked(m.sessions.selfID(), f.Attached, &l.marks, func(copies []markedCopy, err error) {
		if m.sessions.peekLaunch(id) != l {
			return // closed while they were made
		}
		if err != nil {
			fail(Tf("Could not send the images: %s", nodeErr(err)))
			return
		}
		send(copies)
	})
}

// startSession starts the session f describes, with its prompt, the files
// it goes with as the node has them, and its team: in the place of new
// session's tab tab, or of none, in a tab of its own. A session that does
// not start says why in its tab, opened for one started from none.
func (m *model) startSession(tab string, f newSession, files outgoing) {
	m.startSessionFrom(m.originOf(tab), f, files)
}

// startSessionFrom is startSession for what the user asked at o.
func (m *model) startSessionFrom(o origin, f newSession, files outgoing) {
	tab := o.tab
	fail := func(why string) {
		if tab == "" || m.sessions.peekLaunch(tab) == nil {
			tab, _ = m.newLaunch(f)
		}
		l := m.launchOf(tab)
		signal.Set(l.Starting, false)
		signal.Set(l.Err, why)
	}
	if tab != "" {
		l := m.launchOf(tab)
		signal.Set(l.Err, "")
		signal.Set(l.Starting, true)
	}
	// Without a working directory the node starts the session in its home.
	nodeID := m.remoteID(f.NodeID)
	agent, profile := agentspec.SplitTarget(f.Agent)
	prompt := f.firstPrompt(files)
	req := &protocol.OpenSession{
		NodeId:          nodeID,
		Agent:           agent,
		Profile:         profile,
		Project:         f.Project,
		ParentSessionId: f.ParentSessionID,
		Name:            strings.TrimSpace(f.Name),
		Prompt:          prompt,
		Cols:            120,
		Rows:            36,
	}
	var team agentTeam // the one the agent leads
	if agent != "shell" {
		req.Model = strings.TrimSpace(f.Model)
		req.Effort = strings.TrimSpace(f.Effort)
		req.OrchestratorPlanner = strings.TrimSpace(f.OrchestratorPlanner)
		req.OrchestratorExecutor = strings.TrimSpace(f.OrchestratorExecutor)
		if f.Yolo != nil {
			v := *f.Yolo
			req.Yolo = &v
		}
		if t, ok := m.teamNamed(f.Team); ok && len(t.Members) > 0 {
			team, req.Prompt = t, strings.TrimSpace(teamBrief(t)+"\n"+prompt)
		}
	}
	if f.Worktree {
		// Without a branch the node names one after the repository.
		req.Worktree = &protocol.Worktree{
			Branch: strings.TrimSpace(f.Branch),
			Base:   strings.TrimSpace(f.Base),
			Start:  strings.TrimSpace(f.Start),
		}
	}
	wait := openTimeout(req, 10*time.Second)
	signal.Async(func() (*protocol.SessionInfo, error) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.Open(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		if err != nil {
			fail(err.Error())
			return
		}
		m.sessions.noteLastAgent(f.Agent)
		m.opened(o, info)
		m.noteSkippedHooks(info)
		// Shown first: a mode set for a tab in no layout yet is forgotten
		// when the session brings its project's tabs up.
		m.showStarted(o, info)
		if isOMPStructuredSession(info) || (agent != "shell" && req.GetPrompt() != "") {
			m.setChatMode(info.GetId(), true)
		}
		if len(team.Members) > 0 {
			m.startTeam(info.GetId(), team, prompt)
		}
	})
}

// showStarted shows session info, just started from o, in its tab's place:
// in a secondary Space window or a detached pane the tab is replaced where
// it is, without taking over the main window; in the main window the
// session is selected. With no tab left it is shown as showOpened does.
func (m *model) showStarted(o origin, info *protocol.SessionInfo) {
	tab := o.tab
	m.startInPlace(tab, info.GetId())
	inMain := false
	if tab != "" {
		if g := m.layout.peekTree().groupOf(tab); g != nil {
			if m.isPaneDetached(paneRef{Key: m.ws.layoutKey, GroupID: g.ID}) {
				m.showStartedIn(m.ws.layoutKey, tab, info)
				m.forgetLaunch(tab)
				return
			}
			inMain = true
		}
	}
	otherKey := ""
	if tab != "" && !inMain {
		otherKey = m.findLayoutOfTab(tab)
	}
	if otherKey != "" {
		m.showStartedIn(otherKey, tab, info)
		m.forgetLaunch(tab)
		return
	}
	if !inMain {
		m.forgetLaunch(tab)
		m.showOpened(o, info)
		return
	}
	targetKey := layoutKey(m.spacesNow().spaceID(m.spacesNow().Space), sessionScope(m.projectsNow(), info).context())
	if m.ws.layoutKey == targetKey {
		m.replaceTab(tab, info.GetId())
	} else {
		m.closeTab(tab)
	}
	m.forgetLaunch(tab)
	m.selectSession(info.GetId())
}

// showStartedIn shows session info in place of its tab, in the layout of
// key, which the main window does not show. If it was started in another
// project than the one whose tabs those are, its tab goes to that one's, but
// for a detached pane's, which stays where it is seen. A poll may have put
// it there before: it has the one tab in the space.
func (m *model) showStartedIn(key, tab string, info *protocol.SessionInfo) {
	id, space := info.GetId(), keySpace(key)
	context := sessionScope(m.projectsNow(), info).context()
	target := layoutKey(space, context)
	pane := paneRef{Key: key, GroupID: m.peekLayoutForKey(key).groupOf(tab).ID}
	if key == target || signal.Peek(m.layout.DetachedPanes)[pane] {
		m.editLayoutForKey(key, func(root *layoutNode) int { return root.replace(tab, id) })
		m.removeTabFrom(id, slices.DeleteFunc(m.layoutsOfTab(space, id), func(k string) bool { return k == key }))
		m.attach(id)
		return
	}
	sw := m.layout.spaceWindow(space)
	shown := sw != nil && sw.peekLayoutKey() == key
	m.closeTabInKey(key, tab)
	if shown {
		m.spaceWindowSelectSession(sw, id)
		return
	}
	if layoutKey(space, m.ws.contexts[space]) == key {
		m.ws.contexts[space] = context // what the space shows next
	}
	m.activateTabInKey(target, 0, id)
}

// syncTitles publishes the titles programs set on their terminals.
func (m *model) syncTitles() { m.sessions.syncTitles(m.titleCache, time.Now()) }

// themePalette is the palette the theme preference picks; it subscribes
// the caller.
func (m *model) themePalette() skin.Palette {
	pal := skin.Pick(signal.Get(m.Prefs).Theme, signal.Get(ggui.SystemDark()), signal.Get(m.Themes))
	if signal.Get(ggui.SystemHighContrast()) {
		pal = skin.HighContrast(pal)
	}
	return pal
}

// reloadThemes reads the user's themes from disk again, and starts the
// editor again on them if they changed.
func (m *model) reloadThemes() {
	themes := loadThemes()
	if maps.Equal(themes, signal.Peek(m.Themes)) {
		return
	}
	signal.Set(m.Themes, themes)
	signal.Update(m.ThemesRead, func(n int) int { return n + 1 })
}

func scaledChromeHeight(base, scale float64) float64 {
	return math.Round(base * scale)
}

func scaledHeaderHeight(scale float64) float64 {
	h := math.Round(headerHeight * scale)
	if titlebarHidden {
		// Keep room for the macOS traffic lights even at 50% UI scale.
		h = max(h, 30)
	}
	return h
}

func (m *model) headerHeightVal() ggui.Readable[float64] {
	if m == nil {
		return ggui.Const(float64(headerHeight))
	}
	return m.chrome.headerHeightVal()
}

func (m *model) tabBarHeightVal() ggui.Readable[float64] {
	if m == nil {
		return ggui.Const(float64(tabBarHeight))
	}
	return m.chrome.tabBarHeightVal()
}

func (m *model) footerHeightVal() ggui.Readable[float64] {
	if m == nil {
		return ggui.Const(52.0)
	}
	return m.chrome.footerHeightVal()
}

// reloadFonts rescans installed system fonts, running off the UI goroutine
// when a post callback is available.
func (m *model) reloadFonts() {
	if m == nil {
		return
	}
	if m.post == nil {
		m.loadSystemFonts(true)
		return
	}
	go m.loadSystemFonts(true)
}

// loadSystemFonts scans installed system fonts off the UI goroutine and posts
// the catalog back to m.Fonts.
func (m *model) loadSystemFonts(refresh bool) {
	if m == nil || m.Fonts == nil {
		return
	}
	var cat fontCatalog
	if refresh {
		cat = refreshSystemFonts()
	} else {
		cat = cachedSystemFonts()
	}
	apply := func() {
		signal.Set(m.Fonts, cat)
		if m.FontsGen != nil {
			signal.Update(m.FontsGen, func(n uint64) uint64 { return n + 1 })
		}
	}
	if m.post != nil {
		m.post(apply)
		return
	}
	apply()
}

// zoomIn increases overall UI scale by one step (10%), up to 200%.
func (m *model) zoomIn() {
	m.stepUIScale(uiScaleStep)
}

// zoomOut decreases overall UI scale by one step (10%), down to 50%.
func (m *model) zoomOut() {
	m.stepUIScale(-uiScaleStep)
}

// zoomReset resets overall UI scale to 100%.
func (m *model) zoomReset() {
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.UIScale = defaultUIScale
		return p.normalized()
	})
}

func (m *model) stepUIScale(delta int) {
	signal.Update(m.Prefs, func(p prefs) prefs {
		cur := p.UIScale
		if cur == 0 {
			cur = defaultUIScale
		}
		// Snap onto step boundaries when stepping from an intermediate slider value.
		var next int
		if delta > 0 {
			next = ((cur / uiScaleStep) + 1) * uiScaleStep
		} else {
			if cur%uiScaleStep == 0 {
				next = cur - uiScaleStep
			} else {
				next = (cur / uiScaleStep) * uiScaleStep
			}
		}
		p.UIScale = min(max(next, minUIScale), maxUIScale)
		return p.normalized()
	})
}

// openSettings shows the settings page, at a section when one is named,
// its drafts read again from config.json.
func (m *model) openSettings(section string) {
	if path, err := config.Path(); err == nil {
		if doc, rerr := config.ReadDocument(path); rerr == nil && doc.Exists {
			m.applyLoadedDocument(doc)
		} else {
			m.settings.readBase(m.cfg, nil)
		}
	} else {
		m.settings.readBase(m.cfg, nil)
	}
	m.reloadThemes()
	m.reloadShaders()
	m.settings.enter(section)
}

// shutdown detaches every terminal, flushes state, and closes windows while
// leaving the standalone daemon and its sessions running undisturbed.
func (m *model) shutdown() {
	m.launches.writer.wait() // to know of a write that failed
	m.saveLaunches()
	m.stopUpdaterBackground()
	m.unbindTransferTracker()
	m.clearSecretDrafts()
	m.closeAllSecondaryWindows()
	if m.ws.timer != nil {
		m.ws.timer.Stop()
	}
	if m.ws.give != nil {
		// The last edit, which the pause cut short, is written down, and
		// given at the next start.
		m.writeWorkspace()
	}
	m.ws.writer.wait()
	m.prefsWriter.wait()
	m.launches.writer.wait()
	m.persist.wait()
	m.sessions.waitChatSideHistories()
	m.titleCache.flush(time.Now())
	m.titleCache.writer.wait()
	m.hl.close()
	m.closeAllWebTabs()
	m.closeTunnels()
	m.closeOpenTargets()
	m.dropConns()
	m.link.hangUp()
	m.stopDaemonOnShutdown()
}
