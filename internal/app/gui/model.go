package gui

import (
	"context"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// newSession is the new-session dialog's form.
type newSession struct {
	Agent           string // a target: agent, or agent:profile
	Model           string
	NodeID          string
	Project         string
	ParentSessionID string
	// Worktree starts the session in a new git worktree, on Branch, or
	// without one on a branch the node names after the repository.
	Worktree bool
	Branch   string
	Base     string // the branch the worktree merges into, "" for the one checked out
	Start    string // the commit it starts at, when not Base
	// Prompt is the agent's first prompt.
	Prompt string
	// Team is the name of the team the agent leads, started with it; ""
	// for none.
	Team string
	// RaceTargets are extra agent targets run in parallel isolated worktrees
	// alongside Agent for A/B comparison. Picking another Agent or node
	// drops them.
	RaceTargets []string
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
	// link is the daemon the window talks to, shared with the workers
	// that poll it; see link.go.
	link *daemonLink

	Prefs *ggui.StateValue[prefs]
	// Spaces are the spaces, the workspace's, and spaceSet them with the
	// one shown; see spaces.go.
	Spaces   *ggui.StateValue[spaceList]
	spaceSet *ggui.DerivedValue[spaceSet]
	// backdropSeen is the size each background image was last laid out
	// at, which the settings' preview of it takes the shape of; for the
	// sessions', the pane laid out last.
	backdropSeen [2]ggui.Size
	// Themes are the user's themes, by name; ThemesRead counts their
	// readings from disk, so the editor starts again on what was read.
	Themes     *ggui.StateValue[map[string]skin.Palette]
	ThemesRead *ggui.StateValue[int]
	// Fonts holds the discovered installed system font families, loaded off
	// the UI goroutine; FontsGen advances on every refresh.
	Fonts      *ggui.StateValue[fontCatalog]
	FontsGen   *ggui.StateValue[uint64]
	fontLoader *fontLoader
	// Reactive chrome dimensions scaled by Prefs.UIScale.
	uiScale  *ggui.DerivedValue[float64]
	headerH  *ggui.DerivedValue[float64]
	tabBarH  *ggui.DerivedValue[float64]
	footerH  *ggui.DerivedValue[float64]
	Page     *ggui.StateValue[string] // "workspace" or "settings"
	Section  *ggui.StateValue[string] // the settings page shown
	Host     *ggui.StateValue[hostDraft]
	formBase hostFormBase
	// WorkspaceSync, PluginSync, and AgentSync control whether this node
	// shares workspace, plugin config, and agent config with mutually trusted
	// peers (config.Workspace), editable in Settings.
	WorkspaceSync       *ggui.StateValue[bool]
	PluginSync          *ggui.StateValue[bool]
	AgentSync           *ggui.StateValue[bool]
	IsolateHome         *ggui.StateValue[bool]
	HandoffBudget       *ggui.StateValue[int]
	SwitchAgent         *switchAgentState
	PromoteWorktree     *promoteWorktreeState
	ProjectDirs         *ggui.StateValue[[]string]
	SSHHosts            *ggui.StateValue[[]config.SSHHost]
	SSH                 *sshHostAsk
	AgentDraft          *ggui.StateValue[[]agentDraft]
	AgentCatalogs       *ggui.StateValue[map[string][]*protocol.AgentModel]
	AgentCatalogLoading *ggui.StateValue[map[string]bool]
	catalogAsked        map[string]bool // UI goroutine only
	HomeMigrate         *homeMigrateState
	HostNote            *ggui.StateValue[string]
	// HostSaves counts each time the configuration Settings compares and
	// shows was saved or read again by a sync: a signal for what reads it,
	// which is none, as the note and the drafts may be left as they were.
	HostSaves *ggui.StateValue[int]
	// meshEditsOverABreak is set when a sync read a mesh that no longer
	// reads while the page held edits of one that did: they are not to
	// be saved over it until a revert shows what the file holds.
	meshEditsOverABreak bool
	// meshHeld is the page's mesh fields as the sync that set
	// meshEditsOverABreak left them: edits made since, over the mesh then
	// shown, are the user's to save.
	meshHeld hostDraft
	// meshHeldFrom is the mesh fields the sync read: a field of meshHeld
	// that differs from it is held.
	meshHeldFrom         hostDraft
	RenameOpen           *ggui.StateValue[bool]
	RenameText           *ggui.StateValue[string]
	RenameErr            *ggui.StateValue[string]
	renaming             string // the session RenameOpen names
	GoalOpen             *ggui.StateValue[bool]
	GoalText             *ggui.StateValue[string]
	GoalErr              *ggui.StateValue[string]
	goalSession          string                   // the session GoalOpen edits
	FindOpen             *ggui.StateValue[bool]   // the find bar is over the active tab; see find.go
	FindText             *ggui.StateValue[string] // the words it finds
	FindOwner            *ggui.StateValue[string] // window owner ("", spaceID, or paneWindowOwner) showing find
	FindTab              *ggui.StateValue[string] // tab ID showing find ("" falls back to Selected in main window)
	findFocus            ggui.FocusRef            // focuses the find bar's field when opened in main window
	secFindFocus         map[string]*ggui.FocusRef
	findStep             func(dir int) // steps the currently mounted findBar (+1 next, -1 prev)
	findStepGen          uint64
	quitting             bool
	quitAsked            bool                     // a quit, not the close button, is closing the window; see tray.go
	quitDaemon           quitDaemonAction         // local daemon action chosen for this quit; see tray.go
	windowHidden         bool                     // main window is hidden into the tray
	hiddenWins           []*ggui.Window           // windows hidden into the tray while keeping the macOS Dock icon
	tray                 *ggui.Tray               // the menu bar / system tray icon, in tray mode
	badge                string                   // the count of sessions waiting, as the Dock's badge shows it
	GlobalToggleShortcut *ggui.StateValue[string] // optional OS-wide toggle-window shortcut; "" disables it

	pickers *pickerState      // the command palette and quick open; see pickers.go
	toaster *ui.ToasterWidget // notices over the window, such as a dropped file sent
	// The Search tab: what is typed, what was found, and whether its field
	// is to take the keys when it next shows.
	SearchQuery *ggui.StateValue[string]
	SearchOpen  *ggui.StateValue[bool]
	Search      *ggui.StateValue[searchView]
	searchFocus ggui.FocusRef

	DaemonState      *ggui.StateValue[daemonState]
	DaemonLog        *ggui.StateValue[[]string]
	daemonLogViewers atomic.Int32 // active Settings ▸ Daemon log views; atomic across UI and poll goroutines
	lastTailedLogMu  sync.Mutex   // serializes background tailing and guards lastTailedInit and lastTailedLog
	lastTailedInit   bool
	lastTailedLog    []string
	daemonGen        int  // UI goroutine only; see startAutoDaemon
	daemonProbing    bool // a probe of the daemon is under way; see recoverLocalDaemon

	Conn  *ggui.StateValue[connState]
	Nodes *ggui.StateValue[[]*protocol.Node]
	// Access is who the daemon lets in and the requests waiting; nil while
	// unknown, or with the mesh off.
	Access          *ggui.StateValue[*protocol.AccessInfo]
	AccessNote      *ggui.StateValue[string]     // the last access change's outcome
	AccessKey       *ggui.StateValue[string]     // a key being let in, as typed
	asked           map[string]ui.ToastID        // requests told of, by their toasts; UI goroutine only
	hooksNoted      map[string]time.Time         // command files told of as skipped, when; see worktreehooks.go
	openExternalURL func(string) error           // optional override for platform.OpenURL in tests
	openBrowserHook func(node, path, sel string) // optional override for openBrowser in headless tests
	ws              *wsState                     // how the workspace is kept and written down; see wsstate.go
	prefsWriter     *fileWriter                  // writes gui.json
	persist         *persister                   // writes config.json and themes; see editConfig
	titleCache      *titleCache                  // titles.json; see titlecache.go
	// tabNodes are the nodes of session tabs, and missing when each tab's
	// session went missing from the list; see leftover.go.
	tabNodes map[string]string
	missing  map[string]time.Time
	// External session tab adoption state; see external_tabs.go. UI goroutine only.
	seenSessions   map[string]bool
	seenNodes      map[string]bool
	detachedTabs   map[string]string // session ID -> node ID explicitly detached by the user
	sessionsPolled bool
	wsAdopted      bool
	// Devices are the mesh's devices, and those the daemon borrows;
	// devicesAt is when the poll last asked for them, on its goroutine.
	Devices   *ggui.StateValue[deviceList]
	devicesAt time.Time
	Sessions  *ggui.StateValue[[]*protocol.SessionInfo]
	Agents    *ggui.StateValue[[]string] // what this node can launch, as agent:profile targets

	Selected      *ggui.StateValue[string]          // the tab the current pane shows
	Tabs          *ggui.StateValue[[]string]        // every pane's tabs, in order
	Layout        *ggui.StateValue[*layoutNode]     // the panes; see layout.go
	FocusGroup    *ggui.StateValue[int]             // the current pane
	Dragging      *ggui.StateValue[bool]            // a tab is being dragged
	StackDragging *ggui.StateValue[bool]            // a right-panel / stack tab is being dragged
	DragItem      *ggui.StateValue[tabDrag]         // tab or project chip currently dragged from a tab bar
	DragGhost     *ggui.StateValue[*dragGhost]      // floating preview of the dragged tab or chip
	ChipHeld      *ggui.StateValue[string]          // foldKey of a project chip currently held down
	TabHint       *ggui.StateValue[tabHint]         // where in a tab bar it would drop
	Attached      *ggui.StateValue[[]string]        // tabs whose terminal is connected
	Resuming      *ggui.StateValue[map[string]bool] // sessions with a ResumeSession RPC in flight
	Titles        *ggui.StateValue[map[string]string]
	// Unread are the sessions that finished or asked out of view; see
	// attention.go.
	Unread *ggui.StateValue[map[string]bool]
	// seeing is the attention, by session, the window last told a daemon
	// the user saw, so it tells each once; UI goroutine only.
	seeing map[string]uint64
	// toastedNotices tracks the latest session Notice (by session start time
	// and seq) already surfaced as a toast in this window; UI goroutine only.
	toastedNotices map[string]toastedNotice
	// Printed is when each session last said something, its conversation's
	// last message or else its last print, to the minute, kept apart
	// from Sessions so a busy program does not redraw every list of them;
	// Minute moves on each minute, so the times shown age.
	Printed   *ggui.StateValue[map[string]time.Time]
	Minute    *ggui.StateValue[time.Time]
	window    *ggui.Window                      // nil under a probe
	ChatModes *ggui.StateValue[map[string]bool] // true shows chat; terminal stays attached
	chats     map[string]*chatState
	// chatImages are the images Chat and pages show, read once, by node
	// and path or by address, the latest used of them; see imageCache.
	chatImages   *imageCache
	usages       map[string]*usageState // for the usage overlay
	AccountUsage *accountUsageState     // session-independent global account quotas; see accountusage.go
	Races        *raceState             // multi-agent A/B comparison races; see race.go
	// UsagesRev counts the entries put in usages, which is no signal: a
	// view listing them reads it to see the ones added since it was built.
	UsagesRev *ggui.StateValue[int]

	files *filesState // the Files tab's; see filesstate.go

	// The files open in tabs, by tab ID; see docs.go.
	Docs *ggui.StateValue[map[string]docInfo]
	// Diffs are the diffs open in tabs, by tab.
	Diffs *ggui.StateValue[map[string]diffTab]
	// PluginTabs are custom plugin blocks open as workspace tabs, by tab ID.
	PluginTabs *ggui.StateValue[map[string]pluginTab]
	docs       map[string]*document // UI goroutine only

	hl  *highlighter // highlighting, which takes languages from ext; see highlight.go
	ext *extState    // the extensions and MCP servers; see extstate.go
	// plugins are the daemon's plugins; see plugins.go.
	plugins   *pluginsState
	providers *providersState // decision-model & API keys; see providers.go
	policies  *policiesState  // the daemon's permission policies; see policies.go
	// store is the plugin store's: the registries' listings and the
	// registries themselves; see pluginstore.go.
	store *storeState
	// AgentBlocks are the blocks the daemon's agents show, and winBase the
	// document the window draws them over; see agentblocks.go.
	AgentBlocks *ggui.StateValue[[]*protocol.AgentBlock]
	winBase     *layoutdoc.Doc

	diffChanges     *diffChangesState // open diff tabs' change lists; see diffchanges.go
	diffSearch      *diffSearchState  // workspace-level cross-file diff search; see diffsearch.go
	DraftReview     *ggui.StateValue[[]draftReviewComment]
	DraftReviewOpen *ggui.StateValue[bool] // the draft review's drawer, under every diff tab
	draftReviewSeq  int
	Rewind          *rewindDialogState
	Branch          *branchDialogState
	RepoPick        *ggui.StateValue[repoPick]
	// Roots are the folders the Files, Git and forge tabs show; see
	// panelRoots.
	Roots *ggui.DerivedValue[panelRoots] // the project's folder the tab shows; see repoFolder
	// dark is whether the theme shown is dark, for what changes with that
	// alone, as a page's diagrams: not every setting the theme is read from.
	dark *ggui.DerivedValue[bool]
	// openChat says the settings open an agent's tab in its chat.
	openChat ggui.Readable[bool]
	// An operation that loses work, asking to be sure; see confirm.go.
	Confirmation *ggui.StateValue[confirmation]
	// A repository's command file the user is asked to trust; see
	// repotrust.go.
	RepoTrust   *ggui.StateValue[repoTrustAsk]
	AgentsSplit *ggui.StateValue[float64] // the agents panel's agents over its messages

	// repoHooksNoted are the repositories' hooks files the node answered
	// for, by node and file, when; repoHooksAsking those it is asked of
	// now. See repohooks.go. UI goroutine only.
	repoHooksNoted  map[string]time.Time
	repoHooksAsking map[string]bool

	SidebarOpen *ggui.StateValue[bool]
	SidebarPage *ggui.StateValue[string] // "" for Projects/Agents, or "plugin:<id>/<block>" for a sidebar plugin page
	DetailsOpen *ggui.StateValue[bool]
	// DetailsWidth is the right panel's width, following a drag of its
	// edge; the settings keep it when the drag ends.
	DetailsWidth *ggui.StateValue[float64]
	SidebarWidth *ggui.StateValue[float64] // the sidebar's, as DetailsWidth
	SidebarSplit *ggui.StateValue[float64] // the sidebar's projects' height, as SidebarWidth
	// Scope is the project, or folder of one, picked in the sidebar for
	// the agents it lists; see sidebartree.go.
	Scope         *ggui.StateValue[sidebarScope]
	pickingScope  bool             // true inside setScope so syncing tabs to a sidebar pick doesn't bounce back
	lastScopeSync scopeSync        // last (space, tab) synced to Scope
	revealedScope map[int]scopeKey // last scope each space's project tree scrolled into view
	// DetailTab is the block the right panel, the details stack, shows:
	// one of filesTab, agentsTab and gitTab, the source control tab, in the default
	// layout.
	DetailTab *ggui.StateValue[string]
	// WinDoc is the window's layout document: the one the space shown
	// uses, or a change of it an agent asked for, which the daemon holds
	// staged, LayoutStage (winsync.go). blocks are what it can place, and
	// winStates its nodes' state on this device, by ID (winstate.go). UI
	// goroutine only. winDocBody is the JSON WinDoc was read from, and
	// winDocBad that of the last that could not be read, told once.
	WinDoc *ggui.StateValue[*layoutdoc.Doc]
	// ShownDoc is WinDoc as the window draws it, with the sidebars swapped
	// when the SwapSidebars setting is on. Layout edits always operate on
	// WinDoc so saved documents keep their canonical order.
	ShownDoc              ggui.Readable[*layoutdoc.Doc]
	blocks                *blockRegistry
	winStates             map[string]*nodeState
	winDocBody            string
	winDocBad             string
	LayoutStage           *ggui.StateValue[*protocol.LayoutStage]
	ProjectAgents         *ggui.StateValue[projectAgentsView]
	projectAgentsGen      uint64
	projectAgentsBusy     bool                                // UI goroutine only: RPC in flight for projectAgentsBusyRoot
	projectAgentsBusyRoot fileRoot                            // UI goroutine only
	Forge                 forgeState                          // the GitHub tab, and the watch on the branch
	Tunnels               *tunnelState                        // ports of other nodes forwarded here
	Pick                  *folderPick                         // the New session dialog's folder picker
	Proj                  *projectAsk                         // the project dialogs; see projectmenu.go
	projectsSent          map[string][]*protocol.ProjectScope // by node, the projects its daemon was last told; UI goroutine only
	Shell                 *shellView                          // a background command shown in full; see tasks.go
	// launches are the new sessions' tabs' states, by tab; launchSeq
	// numbers the next, and lastAgent is the agent the last one started.
	// UI goroutine only.
	launches  map[string]*launchState
	launchSeq int
	lastAgent string

	conns map[string]*termConn // UI goroutine only
	// killed are the sessions killed here, by when, which a poll begun
	// before the kill still lists; they stay out of the list until the
	// daemon's leaves them out too. UI goroutine only.
	killed map[string]time.Time
	// opened are sessions just started here whose initial c.Open response
	// arrived before a poll that began earlier finished; keepOpened preserves
	// them until the daemon's ListSessions includes them or openedLinger elapses.
	// UI goroutine only.
	opened map[string]openedSession
	// subagentParents remembers parent link and node metadata for spawned
	// subagent sessions so offline or exiting subagents stay grouped with
	// their parent and clean up without flashing as bare shell tabs.
	// UI goroutine only.
	subagentParents map[string]subagentParent
	// lastSession is the session tab shown last, which a note from a diff
	// goes to first.
	lastSession string
	lastTap     tabTap // the last tap on a diff's or file's tab, which a second keeps
	// revealedTab is the tab each pane last scrolled its tab bar to, so it
	// does so once per tab it comes to show.
	revealedTab map[int]string
	// tabEases is each pane's tabs' widths, easing as they come and go, keyed
	// by layout key and pane ID so switching layouts starts fresh.
	tabEases map[paneRef]*tabEase
	// FoldedTabs are the projects' runs of tabs folded away under their
	// labels, by pane and project (foldKey); hiddenTabs how many of each
	// pane's tabs are out of sight, scrolled or folded away.
	FoldedTabs *ggui.StateValue[map[string]bool]
	hiddenTabs map[int]*ggui.StateValue[int]
	dialing    map[string]bool
	redials    map[string]redial // see redialDue
	sleeps     sleeps            // see sleepIdle

	// Multi-window state: detached split panes (ephemeral view-only; never
	// persisted into m.Layout or workspace.json) and independent Space windows.
	DetachedPanes *ggui.StateValue[map[paneRef]bool]
	SpaceWindows  *ggui.StateValue[map[string]bool]
	paneWindows   map[paneRef]*paneWindow
	paneOwners    map[paneRef]*spaceWindowState
	spaceWindows  map[string]*spaceWindowState
	wsRev         *ggui.StateValue[uint64]
	secWinMu      sync.RWMutex
	secWins       map[*ggui.Window]struct{}

	// Persistent drafts for the Needs You inbox so background polls never wipe
	// in-progress deny reasons or quick replies.
	inboxDeny  map[string]*ggui.StateValue[string]
	inboxReply map[string]*ggui.StateValue[string]

	// secretDrafts are the secrets being typed for agents, by session and
	// approval, kept in memory only (secretapproval.go).
	secretDrafts map[string]*secretDraft

	// recorder keeps the terminal streams the developer option records.
	recorder *streamRecorder

	// updater drives in-app Sparkle 2 updates via ggui/ship/updater.
	updater *updaterState
}

func newModel(cfg *config.Config, addr string) *model {
	go i18n.System() // asks the platform, so not on the first frame
	if addr == "" {
		// The configuration's socket, found now: requests dial it from
		// goroutines, which must not find another should MAKO_HOME change,
		// as it does when a test ends.
		addr, _ = config.SocketPath("")
	}
	p := loadPrefs()
	blocks := builtinBlocks()
	doc := layoutdoc.Default()
	m := &model{
		cfg:                  cfg,
		link:                 newDaemonLink(addr, p.Daemon),
		Prefs:                ggui.State(p),
		Spaces:               ggui.State(spaceList{}).WithEqual(func(a, b spaceList) bool { return reflect.DeepEqual(a, b) }),
		Themes:               ggui.State(loadThemes()).WithEqual(maps.Equal),
		ThemesRead:           ggui.State(0),
		Fonts:                ggui.State(fontCatalog{}),
		FontsGen:             ggui.State(uint64(0)),
		fontLoader:           newFontLoader(),
		Page:                 ggui.State("workspace"),
		Section:              ggui.State("general"),
		Host:                 ggui.State(draftFrom(cfg)),
		formBase:             newHostFormBase(cfg, nil),
		WorkspaceSync:        ggui.State(workspaceSyncs(cfg)),
		PluginSync:           ggui.State(cfg.Workspace.PluginsEnabled()),
		AgentSync:            ggui.State(cfg.Workspace.AgentsEnabled()),
		IsolateHome:          ggui.State(cfg.IsolateHome),
		HandoffBudget:        ggui.State(transcript.NormalizeHandoffBudget(cfg.Handoff.BudgetTokens)),
		SwitchAgent:          newSwitchAgentState(),
		PromoteWorktree:      newPromoteWorktreeState(),
		ProjectDirs:          ggui.State(config.NormalizeProjectDirs(cfg.ProjectDirs)).WithEqual(slices.Equal),
		SSHHosts:             ggui.State(config.NormalizeSSHHosts(cfg.SSHHosts)).WithEqual(equalSSHHosts),
		SSH:                  newSSHHostAsk(),
		AgentDraft:           ggui.State(draftAgents(cfg.Agents)).WithEqual(slices.Equal),
		AgentCatalogs:        ggui.State(map[string][]*protocol.AgentModel{}).WithEqual(equalCatalogMaps),
		AgentCatalogLoading:  ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		catalogAsked:         map[string]bool{},
		HomeMigrate:          newHomeMigrateState(),
		HostNote:             ggui.State(""),
		HostSaves:            ggui.State(0),
		RenameOpen:           ggui.State(false),
		RenameText:           ggui.State(""),
		RenameErr:            ggui.State(""),
		GoalOpen:             ggui.State(false),
		GoalText:             ggui.State(""),
		GoalErr:              ggui.State(""),
		FindOpen:             ggui.State(false),
		FindText:             ggui.State(""),
		FindOwner:            ggui.State(""),
		FindTab:              ggui.State(""),
		GlobalToggleShortcut: ggui.State(strings.TrimSpace(os.Getenv("MAKO_GLOBAL_SHORTCUT"))),
		SearchQuery:          ggui.State(""),
		SearchOpen:           ggui.State(false),
		Search:               ggui.State(searchView{}).WithEqual(deepEqual),
		Docs:                 ggui.State(map[string]docInfo{}).WithEqual(maps.Equal),
		docs:                 map[string]*document{},
		Diffs:                ggui.State(map[string]diffTab{}).WithEqual(deepEqual),
		PluginTabs:           ggui.State(map[string]pluginTab{}).WithEqual(deepEqual),
		pickers:              newPickerState(),
		ext:                  newExtState(cfg),
		plugins:              newPluginsState(),
		providers:            newProvidersState(),
		policies:             newPoliciesState(),
		store:                newStoreState(),
		AgentBlocks:          ggui.State([]*protocol.AgentBlock(nil)).WithEqual(protocol.Equal),
		files:                newFilesState(),
		ws:                   newWsState(),
		prefsWriter:          &fileWriter{what: "settings"},
		titleCache:           loadTitleCache(time.Now()),
		hl:                   newHighlighter(),
		DaemonState:          ggui.State(daemonState{}),
		DaemonLog:            ggui.State([]string(nil)).WithEqual(slices.Equal),
		toaster:              ui.NewToaster(),
		tabNodes:             map[string]string{},
		missing:              map[string]time.Time{},
		seenSessions:         map[string]bool{},
		seenNodes:            map[string]bool{},
		detachedTabs:         map[string]string{},
		Conn:                 ggui.State(connState{}).WithEqual(deepEqual),
		Nodes:                ggui.State([]*protocol.Node(nil)).WithEqual(protocol.Equal),
		Access:               ggui.State((*protocol.AccessInfo)(nil)).WithEqual(func(a, b *protocol.AccessInfo) bool { return proto.Equal(a, b) }),
		Devices:              ggui.State(deviceList{}).WithEqual(deepEqual[deviceList]),
		AccessNote:           ggui.State(""),
		AccessKey:            ggui.State(""),
		asked:                map[string]ui.ToastID{},
		Sessions:             ggui.State([]*protocol.SessionInfo(nil)).WithEqual(protocol.Equal),
		Agents:               ggui.State(agentspec.Targets(cfg.Agents)).WithEqual(slices.Equal),
		Selected:             ggui.State(""),
		Tabs:                 ggui.State([]string(nil)).WithEqual(slices.Equal),
		Layout:               ggui.State(newLayout()).WithEqual(func(a, b *layoutNode) bool { return reflect.DeepEqual(a, b) }),
		FocusGroup:           ggui.State(1),
		Dragging:             ggui.State(false),
		StackDragging:        ggui.State(false),
		DragItem:             ggui.State(tabDrag{}).WithEqual(tabDragEqual),
		DragGhost:            ggui.State((*dragGhost)(nil)),
		ChipHeld:             ggui.State(""),
		TabHint:              ggui.State(tabHint{}),
		Attached:             ggui.State([]string(nil)).WithEqual(slices.Equal),
		Resuming:             ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Titles:               ggui.State(map[string]string{}).WithEqual(func(a, b map[string]string) bool { return reflect.DeepEqual(a, b) }),
		Unread:               ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Printed:              ggui.State(map[string]time.Time{}).WithEqual(func(a, b map[string]time.Time) bool { return reflect.DeepEqual(a, b) }),
		Minute:               ggui.State(time.Now().Truncate(time.Minute)),
		ChatModes:            ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		chats:                map[string]*chatState{},
		chatImages:           newImageCache(),
		usages:               map[string]*usageState{},
		UsagesRev:            ggui.State(0),
		AccountUsage:         newAccountUsageState(),
		Races:                newRaceState(),
		diffChanges:          newDiffChangesState(),
		diffSearch:           newDiffSearchState(),
		DraftReview:          ggui.State([]draftReviewComment(nil)),
		DraftReviewOpen:      ggui.State(false),
		Rewind:               newRewindDialogState(),
		Branch:               newBranchDialogState(),
		RepoPick:             ggui.State(repoPick{}),
		// Its functions do not compare: each asking is new.
		Confirmation:    ggui.State(confirmation{}).WithEqual(func(a, b confirmation) bool { return false }),
		RepoTrust:       ggui.State(repoTrustAsk{}),
		AgentsSplit:     ggui.State(0.4),
		SidebarOpen:     ggui.State(true),
		SidebarPage:     ggui.State(""),
		DetailsOpen:     ggui.State(true),
		DetailsWidth:    ggui.State(float64(detailsWidth)), // as the document and the settings say, below
		SidebarWidth:    ggui.State(float64(sidebarWidth)),
		SidebarSplit:    ggui.State(p.SidebarSplit),
		Scope:           ggui.State(sidebarScope{}),
		revealedScope:   map[int]scopeKey{},
		DetailTab:       ggui.State(""),
		WinDoc:          ggui.State(doc),
		blocks:          blocks,
		LayoutStage:     ggui.State((*protocol.LayoutStage)(nil)).WithEqual(func(a, b *protocol.LayoutStage) bool { return proto.Equal(a, b) }),
		ProjectAgents:   ggui.State(projectAgentsView{}).WithEqual(deepEqual),
		Forge:           newForgeState(),
		Tunnels:         newTunnelState(),
		Shell:           newShellView(),
		launches:        map[string]*launchState{},
		conns:           map[string]*termConn{},
		killed:          map[string]time.Time{},
		opened:          map[string]openedSession{},
		subagentParents: map[string]subagentParent{},
		revealedTab:     map[int]string{},
		tabEases:        map[paneRef]*tabEase{},
		FoldedTabs:      ggui.State(map[string]bool{}).WithEqual(maps.Equal[map[string]bool]),
		hiddenTabs:      map[int]*ggui.StateValue[int]{},
		dialing:         map[string]bool{},
		redials:         map[string]redial{},
		DetachedPanes:   ggui.State(map[paneRef]bool{}).WithEqual(maps.Equal[map[paneRef]bool]),
		SpaceWindows:    ggui.State(map[string]bool{}).WithEqual(maps.Equal[map[string]bool]),
		paneWindows:     map[paneRef]*paneWindow{},
		paneOwners:      map[paneRef]*spaceWindowState{},
		spaceWindows:    map[string]*spaceWindowState{},
		wsRev:           ggui.State(uint64(0)),
		secWins:         map[*ggui.Window]struct{}{},
		inboxDeny:       map[string]*ggui.StateValue[string]{},
		inboxReply:      map[string]*ggui.StateValue[string]{},
		updater:         newUpdaterState(),
	}
	m.transfers = newTransferTracker(m)
	m.winStates = m.builtinNodeStates()
	m.drawWindowDoc(doc)
	m.link.setApproveInApp(p.ApproveInApp)
	m.recorder = newStreamRecorder(recordDir())
	m.recorder.on.Store(p.RecordStreams)
	m.Roots = ggui.Derived(m.panelRoots).WithEqual(deepEqual)
	m.uiScale = ggui.Derived(func() float64 { return m.Prefs.Get().uiScaleFactor() })
	m.headerH = ggui.Derived(func() float64 { return scaledHeaderHeight(m.uiScale.Get()) })
	m.tabBarH = ggui.Derived(func() float64 { return scaledChromeHeight(tabBarHeight, m.uiScale.Get()) })
	m.footerH = ggui.Derived(func() float64 { return scaledChromeHeight(52, m.uiScale.Get()) })
	m.dark = ggui.Derived(func() bool { return m.themePalette().Dark })
	m.openChat = ggui.Map(m.Prefs, func(p prefs) bool { return p.OpenView == openChat })
	m.ShownDoc = ggui.Combine(m.WinDoc, ggui.Map(m.Prefs, func(p prefs) bool { return p.SwapSidebars }), func(d *layoutdoc.Doc, swapped bool) *layoutdoc.Doc {
		if !swapped {
			return d
		}
		return swapSidebars(d)
	})
	m.spaceSet = ggui.Combine(m.Spaces, ggui.Map(m.Prefs, func(p prefs) string { return p.ShownSpace }), spaceSetOf).
		WithEqual(func(a, b spaceSet) bool { return reflect.DeepEqual(a, b) })
	m.Pick = newFolderPick(m)
	m.Proj = newProjectAsk()
	m.projectsSent = map[string][]*protocol.ProjectScope{}
	m.persist = newPersister(func() func(func()) { return m.post })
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
func (m *model) busy(id string) bool {
	if conn := m.conns[id]; conn != nil {
		if busy, known := conn.BusyState(); known {
			return busy
		}
	}
	s, ok := m.session(id)
	return ok && s.GetBusy() && s.GetState() != protocol.StateExited
}

func (m *model) session(id string) (*protocol.SessionInfo, bool) {
	for _, s := range ggui.Peek(m.Sessions) {
		if s.GetId() == id {
			return s, true
		}
	}
	return &protocol.SessionInfo{}, false
}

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
func (m *model) selectSession(id string) {
	if id == "" {
		return
	}
	// The space shows the tabs of the session's project, and the
	// sidebar's active project follows the tab shown.
	if s, ok := m.session(id); ok {
		m.showContext(s)
	}
	m.showTab(id)
}

// attachVisible resumes only the active tab of each visible pane. A
// terminal whose stream failed is dialed again too, while its session has
// not exited: a poll that loses the daemon closes the client, and with it
// every stream, and those tabs would otherwise stay disconnected until
// each is clicked.
func (m *model) attachVisible() {
	resuming := ggui.Peek(m.Resuming)
	for _, group := range ggui.Peek(m.Layout).groups() {
		id := group.Active
		if id == "" || resuming[id] {
			continue
		}
		conn := m.conns[id]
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
func (m *model) redialDue(id string) bool {
	r, now := m.redials[id], time.Now()
	if now.Before(r.next) {
		return false
	}
	r.delay = min(max(2*r.delay, redialMin), redialMax)
	r.next = now.Add(r.delay)
	m.redials[id] = r
	return true
}

// heldUp notes that tab id's terminal holds, starting its waits over once
// it has for redialMax past the last.
func (m *model) heldUp(id string) {
	if r, ok := m.redials[id]; ok && time.Since(r.next) >= redialMax {
		delete(m.redials, id)
	}
}

// sessionLive reports whether the session of tab id is known and has not
// exited.
func (m *model) sessionLive(id string) bool {
	s, ok := m.session(id)
	return ok && s.GetState() != protocol.StateExited
}

// attach dials a session's terminal on a worker.
func (m *model) attach(id string) {
	if m.post == nil || m.dialing[id] || !isSessionTab(id) {
		return
	}
	if conn := m.conns[id]; conn != nil {
		if !conn.Failed() {
			return
		}
		m.dropConn(id)
		m.Attached.Set(slices.DeleteFunc(slices.Clone(ggui.Peek(m.Attached)), func(tab string) bool { return tab == id }))
	}
	info, ok := m.session(id)
	if !ok {
		return
	}
	m.dialing[id] = true
	post, wake := m.post, m.wake
	n, _ := m.nodeInfo(info.GetNodeId())
	goos := n.GetOs()
	tap := m.recorder.tap(id, info.GetAgent(), goos)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		var conn *termConn
		if err == nil {
			conn, err = dialTerm(context.Background(), c, info, goos, tap, wake, func() { post(m.syncTitles) })
		}
		post(func() {
			delete(m.dialing, id)
			if err != nil {
				m.connErr(err)
				return
			}
			if !slices.Contains(m.allTabs(), id) {
				conn.Close() // the tab closed while dialing
				return
			}
			m.conns[id] = conn
			m.syncTitles()
			m.Attached.Set(append(slices.Clone(ggui.Peek(m.Attached)), id))
		})
	}()
}

// closeTab detaches a session's tab, closing its pane if it was the last
// there; the session keeps running.
func (m *model) closeTab(id string) {
	m.clearFindForTab(id)
	if !slices.Contains(ggui.Peek(m.Tabs), id) {
		return
	}
	if isSessionTab(id) {
		if s, ok := m.session(id); ok {
			m.markDetachedTab(id, s.GetNodeId())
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
	m.forgetTabs(func(t string) bool { return t == id })
}

// forgetClosedTabs forgets every tab that is in no layout, shown or not.
// A tab leaves a space not shown, or with a layout another node gave,
// without closeTab, which closes only the tabs shown.
func (m *model) forgetClosedTabs() {
	open := map[string]bool{}
	for _, id := range m.allTabs() {
		open[id] = true
	}
	m.forgetTabs(func(id string) bool { return !open[id] })
	if m.PluginTabs != nil {
		var dropped []pluginTab
		m.PluginTabs.Update(func(v map[string]pluginTab) map[string]pluginTab {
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
	if ft := ggui.Peek(m.FindTab); ft != "" && gone(ft) {
		m.clearFindForTab(ft)
	}
	for id := range m.conns {
		if gone(id) {
			m.dropConn(id)
		}
	}
	maps.DeleteFunc(m.chats, func(id string, st *chatState) bool {
		if !gone(id) {
			return false
		}
		if st != nil && st.side != nil {
			st.side.close()
		}
		return true
	})
	maps.DeleteFunc(m.launches, func(id string, _ *launchState) bool { return gone(id) })
	maps.DeleteFunc(m.usages, func(id string, _ *usageState) bool { return gone(id) })
	maps.DeleteFunc(m.redials, func(id string, _ redial) bool { return gone(id) })
	for id := range ggui.Peek(m.ChatModes) {
		if gone(id) {
			modes := maps.Clone(ggui.Peek(m.ChatModes))
			maps.DeleteFunc(modes, func(id string, _ bool) bool { return gone(id) })
			m.ChatModes.Set(modes)
			break
		}
	}
	if attached := ggui.Peek(m.Attached); slices.ContainsFunc(attached, gone) {
		m.Attached.Set(slices.DeleteFunc(slices.Clone(attached), gone))
	}
}

// defaultSessionAgent chooses the initial non-shell agent for a new-session
// tab on nodeID: the last agent launched, else the configured default agent,
// else the first non-shell agent available on nodeID.
func (m *model) defaultSessionAgent(nodeID string) string {
	if m.lastAgent != "" && !isShellTarget(m.lastAgent) {
		return m.lastAgent
	}
	if def := ggui.Peek(m.Prefs).DefaultAgent; def != "" && !isShellTarget(def) {
		return def
	}
	if targets := sessionAgentTargets(nodeTargets(ggui.Peek(m.Nodes), nodeID, ggui.Peek(m.Agents))); len(targets) > 0 {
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
		if pl := placeIn(m.projectsNow(), f.NodeID, f.Project, "", ""); pl.At >= 0 {
			m.showProjectTabs(m.projectsNow()[pl.At].ID)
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
		nodeID = ggui.Peek(m.Conn).Self.GetId()
	}
	f := newSession{
		Agent:           m.defaultSessionAgent(nodeID),
		NodeID:          nodeID,
		Project:         project,
		ParentSessionID: parentID,
	}
	if sw != nil {
		if sw.sidebarPage != nil && ggui.Peek(sw.sidebarPage) != "" {
			sw.sidebarPage.Set("")
		}
		if sec := sectionID(m.projectsNow(), s); sec != "" {
			ctx := projectContext(sec)
			sw.context.Set(ctx)
			m.ws.contexts[sw.spaceID] = ctx
		}
		m.launchSeq++
		id := launchPrefix + strconv.Itoa(m.launchSeq)
		l := m.launchOf(id)
		l.Form.Set(f)
		focus := m.activateTabInKey(sw.peekLayoutKey(), ggui.Peek(sw.focusGroup), id)
		if sw.focusGroup != nil {
			sw.focusGroup.Set(focus)
		}
		return l
	}
	if f.Project != "" {
		if pl := placeIn(m.projectsNow(), f.NodeID, f.Project, "", ""); pl.At >= 0 {
			m.showProjectTabs(m.projectsNow()[pl.At].ID)
		}
	}
	_, l := m.newLaunch(f)
	return l
}

// launching reports whether a new session's tab is open.
func (m *model) launching() bool { return slices.ContainsFunc(ggui.Peek(m.Tabs), isLaunchTab) }

// launch starts a session directly, as the tab bar's quick buttons do.
func (m *model) launch(agent, nodeID, project string) {
	m.startSession("", newSession{Agent: agent, NodeID: nodeID, Project: project})
}

// submitLaunch starts the session new session's tab id describes.
func (m *model) submitLaunch(id string) {
	l := m.launchOf(id)
	if ggui.Peek(l.Starting) {
		return
	}
	f := ggui.Peek(l.Form)
	if len(raceTargetSet(f.Agent, f.RaceTargets)) >= 2 {
		m.startRace(id, f)
		return
	}
	m.startSession(id, f)
}

// startSession starts the session f describes, with its prompt and its
// team: in the place of new session's tab tab, or of none, in a tab of
// its own. A session that does not start says why in its tab, opened for
// one started from none.
func (m *model) startSession(tab string, f newSession) {
	fail := func(why string) {
		if tab == "" || m.launches[tab] == nil {
			tab, _ = m.newLaunch(f)
		}
		l := m.launchOf(tab)
		l.Starting.Set(false)
		l.Err.Set(why)
	}
	if tab != "" {
		l := m.launchOf(tab)
		l.Err.Set("")
		l.Starting.Set(true)
	}
	// Without a working directory the node starts the session in its home.
	nodeID := m.remoteID(f.NodeID)
	agent, profile := agentspec.SplitTarget(f.Agent)
	prompt := strings.TrimSpace(f.Prompt)
	req := &protocol.OpenSession{NodeId: nodeID, Agent: agent, Profile: profile, Project: f.Project, ParentSessionId: f.ParentSessionID, Prompt: prompt, Model: f.Model, Cols: 120, Rows: 36}
	var team agentTeam // the one the agent leads
	if agent != "shell" {
		if t, ok := m.teamNamed(f.Team); ok && len(t.Members) > 0 {
			team, req.Prompt = t, strings.TrimSpace(teamBrief(t)+"\n"+prompt)
		}
	}
	if f.Worktree {
		// Without a branch the node names one after the repository.
		req.Worktree = &protocol.Worktree{Branch: strings.TrimSpace(f.Branch), Base: f.Base, Start: f.Start}
	}
	wait := openTimeout(req, 10*time.Second)
	ggui.Async(func() (*protocol.SessionInfo, error) {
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
		if !isShellTarget(f.Agent) {
			m.lastAgent = f.Agent
		}
		m.noteRepoHooks(info)
		m.noteOpenedSession(info)
		if _, exists := m.session(info.GetId()); !exists {
			sessions := slices.Clone(ggui.Peek(m.Sessions))
			m.Sessions.Set(append(sessions, info))
		}
		m.noteSkippedHooks(info)
		if isOMPStructuredSession(info) || (agent != "shell" && req.GetPrompt() != "") {
			m.setChatMode(info.GetId(), true)
		}
		m.showStarted(tab, info)
		if len(team.Members) > 0 {
			m.startTeam(info.GetId(), team, prompt)
		}
	})
}

// showStarted shows session info, just started from new session's tab
// tab, in the tab's place: in a secondary Space window or a detached pane
// the tab is replaced where it is, without taking over the main window;
// in the main window, or with no tab, the session is selected.
func (m *model) showStarted(tab string, info *protocol.SessionInfo) {
	inMain := slices.Contains(ggui.Peek(m.Tabs), tab)
	otherKey := ""
	if tab != "" && !inMain {
		otherKey = m.findLayoutOfTab(tab)
	}
	if otherKey != "" {
		m.editLayoutForKey(otherKey, func(root *layoutNode) int {
			return root.replace(tab, info.GetId())
		})
		delete(m.launches, tab)
		m.attach(info.GetId())
		return
	}
	targetKey := layoutKey(m.spacesNow().spaceID(m.spacesNow().Space), projectContext(sectionID(m.projectsNow(), info)))
	if inMain {
		if m.ws.layoutKey == targetKey {
			m.replaceTab(tab, info.GetId())
		} else {
			m.closeTab(tab)
		}
	}
	delete(m.launches, tab)
	m.selectSession(info.GetId())
}

// syncTitles publishes the titles programs set on their terminals.
func (m *model) syncTitles() {
	titles := map[string]string{}
	sessions := ggui.Peek(m.Sessions)
	ids := make([]string, len(sessions))
	for i, info := range sessions {
		ids[i] = info.GetId()
		if title := protocol.BareTitle(info.GetTitle()); title != "" {
			titles[info.GetId()] = title
		}
	}
	live := map[string]bool{}
	for id, conn := range m.conns {
		if title, known := conn.WindowTitle(); known {
			title = protocol.BareTitle(title)
			live[id] = true
			// Even an empty live title overrides an older polling result.
			if title == "" {
				delete(titles, id)
			} else {
				titles[id] = title
			}
		}
	}
	m.Titles.Set(m.titleCache.merge(titles, live, ids, time.Now()))
}

// themePalette is the palette the theme preference picks; it subscribes
// the caller.
func (m *model) themePalette() skin.Palette {
	pal := skin.Pick(m.Prefs.Get().Theme, ggui.SystemDark().Get(), m.Themes.Get())
	if ggui.SystemHighContrast().Get() {
		pal = skin.HighContrast(pal)
	}
	return pal
}

// reloadThemes reads the user's themes from disk again, and starts the
// editor again on them if they changed.
func (m *model) reloadThemes() {
	themes := loadThemes()
	if maps.Equal(themes, ggui.Peek(m.Themes)) {
		return
	}
	m.Themes.Set(themes)
	m.ThemesRead.Update(func(n int) int { return n + 1 })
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
	if m != nil && m.headerH != nil {
		return m.headerH
	}
	return ggui.Const(float64(headerHeight))
}

func (m *model) tabBarHeightVal() ggui.Readable[float64] {
	if m != nil && m.tabBarH != nil {
		return m.tabBarH
	}
	return ggui.Const(float64(tabBarHeight))
}

func (m *model) footerHeightVal() ggui.Readable[float64] {
	if m != nil && m.footerH != nil {
		return m.footerH
	}
	return ggui.Const(52.0)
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
		m.Fonts.Set(cat)
		if m.FontsGen != nil {
			m.FontsGen.Update(func(n uint64) uint64 { return n + 1 })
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
	m.Prefs.Update(func(p prefs) prefs {
		p.UIScale = defaultUIScale
		return p.normalized()
	})
}

func (m *model) stepUIScale(delta int) {
	m.Prefs.Update(func(p prefs) prefs {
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

// openSettings shows the settings page, at a section when one is named.
func (m *model) openSettings(section string) {
	if section != "" {
		m.Section.Set(canonicalSettingsSection(section))
	}
	if path, err := config.Path(); err == nil {
		if doc, rerr := config.ReadDocument(path); rerr == nil && doc.Exists {
			m.applyLoadedDocument(doc)
		} else {
			m.formBase = newHostFormBase(m.cfg, nil)
		}
	} else {
		m.formBase = newHostFormBase(m.cfg, nil)
	}
	m.Host.Set(draftFrom(&m.formBase.Config))
	m.AgentDraft.Set(draftAgents(m.formBase.Config.Agents))
	// The draft is put back to what the window holds: no mesh edits are
	// held over a break any more, the page showing the mesh as read.
	m.meshEditsOverABreak = false
	m.HostNote.Set("")
	m.reloadThemes()
	m.Page.Set("settings")
}

// shutdown detaches every terminal, flushes state, and closes windows while
// leaving the standalone daemon and its sessions running undisturbed.
func (m *model) shutdown() {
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
	m.persist.wait()
	for _, chat := range m.chats {
		if chat.side.history != nil {
			chat.side.history.writer.wait()
		}
	}
	m.titleCache.flush(time.Now())
	m.titleCache.writer.wait()
	m.hl.close()
	m.closeTunnels()
	m.dropConns()
	m.link.hangUp()
	m.stopDaemonOnShutdown()
}
