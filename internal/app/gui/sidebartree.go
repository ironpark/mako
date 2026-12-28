package gui

import (
	"cmp"
	"fmt"
	"image/color"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The sidebar's projects: the project sections of the space shown, under
// their owners, each with the icon the user gave it, and the folders of a
// project of several hanging from it on a dotted line, marked #. Nothing
// folds, and no sessions show here: picking a project or one of its
// folders scopes the agents below to it (sidebaragents.go), and shows the
// project's tabs. Projects and folders pinned show first.

// scopeKey names what the sidebar's projects pick for its agents: a
// project section, by its ID, or a folder of one, by rootKey; zero for
// every section of the space.
type scopeKey struct {
	Section string `json:"section"`
	Root    string `json:"root,omitempty"`
}

// sidebarScope is the scope picked, in the space it was picked in, by ID.
type sidebarScope struct {
	Space string
	scopeKey
}

// scopeSync is a tab to sync the sidebar's active project to, in its space.
type scopeSync struct {
	space string
	tab   string
}

// projectTreeScrollKey identifies a space's project list scroll view across rebuilds.
type projectTreeScrollKey struct{ space int }

// rootKey names a project's folder: its repository, else where it first
// is.
func rootKey(r projectRoot) string {
	switch {
	case r.Remote != "":
		return r.Remote
	case len(r.Locations) > 0:
		return dirKey(r.Locations[0].Node, r.Locations[0].Path)
	}
	return r.Label
}

// sessionScope is the scope a session is in: its section, and its folder
// when the section is a project of several.
func sessionScope(defs []project, s *protocol.SessionInfo) scopeKey {
	if pl := placeSession(defs, s); pl.At >= 0 {
		k := scopeKey{Section: defs[pl.At].ID}
		if len(defs[pl.At].Roots) > 1 {
			k.Root = rootKey(defs[pl.At].Roots[pl.Root])
		}
		return k
	}
	return scopeKey{Section: sectionID(defs, s)}
}

// rootScope is the scope a file root is in: its section, and its folder
// when the section is a project of several.
func rootScope(defs []project, r fileRoot) scopeKey {
	if pl := placeIn(defs, r.Node, r.Path, "", ""); pl.At >= 0 {
		k := scopeKey{Section: defs[pl.At].ID}
		if len(defs[pl.At].Roots) > 1 {
			k.Root = rootKey(defs[pl.At].Roots[pl.Root])
		}
		return k
	}
	return scopeKey{Section: sectionKey(defs, implicitKey(r.Node, r.Path, ""))}
}

// scopeLocation is the node and folder of the sidebar's selected project or
// sub-project in the space shown, or ("", "", false) when none is picked.
func (m *model) scopeLocation() (node, dir string, ok bool) {
	p := m.spaces()
	cur := m.chrome.scope()
	if cur.Section == "" || cur.Space != p.spaceID(p.Space) {
		return "", "", false
	}
	return m.scopeKeyLocation(cur.scopeKey, p)
}

func (m *model) scopeKeyLocation(cur scopeKey, p spaceSet) (node, dir string, ok bool) {
	if cur.Section == "" {
		return "", "", false
	}
	nodes := m.sessions.nodes()
	if i := projectByID(p.Projects, cur.Section); i >= 0 {
		g := projectGroup(p.Projects[i], nodes)
		if cur.Root != "" {
			if j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == cur.Root }); j >= 0 {
				node, dir = m.rootLocation(g, g.Def.Roots[j])
				return node, dir, node != "" || dir != ""
			}
		}
		node, dir = m.groupLocation(g)
		return node, dir, node != "" || dir != ""
	}
	groups := signal.Get(m.allSections)
	if i := slices.IndexFunc(groups, func(g sessionGroup) bool { return g.Key == cur.Section }); i >= 0 {
		node, dir = m.groupLocation(groups[i])
		return node, dir, node != "" || dir != ""
	}
	return "", "", false
}

// holds reports whether scope k takes in what is in scope in.
func (k scopeKey) holds(in scopeKey) bool {
	return k.Section == "" || k.Section == in.Section && (k.Root == "" || k.Root == in.Root)
}

// scopeIn is the scope picked for space i, zero when none was picked
// there.
func (m *model) scopeIn(i int) scopeKey {
	return m.chrome.scopeOf(m.spaces().spaceID(i))
}

// pickScope scopes the agents to k in the space shown, and shows the
// tabs of its project, or of its folder; picking the scope shown again shows every agent of
// the space.
func (m *model) pickScope(k scopeKey) {
	p := m.spacesNow()
	id := p.spaceID(p.Space)
	if cur := m.chrome.peekScope(); cur.Space == id && cur.scopeKey == k {
		k = scopeKey{}
	}
	m.setScope(k)
}

// setScope scopes the agents to k in the space shown, and shows the tabs
// of its project. If a sub-project (or project) is picked and the currently
// active tab is not in it, it activates an agent of that project if available.
func (m *model) setScope(k scopeKey) {
	m.clearSidebarPage()
	m.chrome.withPickingScope(func() {
		p := m.spacesNow()
		m.chrome.setScope(sidebarScope{Space: p.spaceID(p.Space), scopeKey: k})
		if k.Section != "" {
			m.activateScopedSession(m.showProjectTabs(k))
		}
	}, func() scopeSync {
		p := m.spacesNow()
		return scopeSync{space: p.spaceID(p.Space), tab: m.layout.peekActiveTab()}
	})
}

// activateScopedSession switches the active tab in the layout to an agent
// of scope k, if the active tab is not already in k and an agent of k exists.
func (m *model) activateScopedSession(k scopeKey) {
	if k.Section == "" {
		return
	}
	defs := m.spacesNow().Projects
	curTab := m.layout.peekActiveTab()
	if s, ok := m.session(curTab); ok && m.opensIn(k, defs, s) {
		return // already active in k
	}
	// 1. Look for a tab already in the layout that belongs to k.
	for _, g := range m.layout.peekTree().groups() {
		for _, id := range g.Tabs {
			if s, ok := m.session(id); ok && m.opensIn(k, defs, s) {
				m.showTab(id)
				return
			}
		}
	}
	// 2. Look for any existing session of k that is not archived.
	for _, s := range m.sessions.peekList() {
		if m.opensIn(k, defs, s) {
			m.showTab(s.GetId())
			return
		}
	}
}

// opensIn reports whether picking scope k may show session s: one waiting to
// move out of k is no longer listed there, and one waiting to move into it has
// its tab where it still is. An archived chat opens only as itself.
func (m *model) opensIn(k scopeKey, defs []project, s *protocol.SessionInfo) bool {
	return !m.archived(s.GetId()) && k.holds(sessionScope(defs, s)) && k.holds(m.listedScope(defs, s))
}

// locationScope finds the deepest project section (and sub-project root for a
// multi-root project) in groups that holds from.
func locationScope(from fileRoot, groups []sessionGroup) (scopeKey, bool) {
	if from.Path == "" {
		return scopeKey{}, false
	}
	section, root, depth := -1, -1, -1
	holds := func(r fileRoot) bool {
		return r.Node == from.Node && pathscope.Within(from.Path, r.Path) && len(r.Path) > depth
	}
	for i, g := range groups {
		if g.multiRoot() {
			for j, pr := range g.Def.Roots {
				for _, l := range pr.Locations {
					if holds(l) {
						section, root, depth = i, j, len(l.Path)
					}
				}
			}
			continue
		}
		for _, r := range g.Roots {
			if holds(r) {
				section, root, depth = i, -1, len(r.Path)
			}
		}
	}
	if section < 0 {
		return scopeKey{}, false
	}
	g := groups[section]
	k := scopeKey{Section: g.Key}
	if root >= 0 && g.Def != nil && root < len(g.Def.Roots) {
		k.Root = rootKey(g.Def.Roots[root])
	}
	return k, true
}

// tabScopeInGroups resolves tab id (session, file, diff, or new-session tab) to
// its project or sub-project scope among groups.
func (m *model) tabScopeInGroups(id string, defs []project, groups []sessionGroup) (scopeKey, bool) {
	if id == "" || len(groups) == 0 {
		return scopeKey{}, false
	}
	switch tabKindOf(id) {
	case tabKindLaunch:
		l := m.sessions.peekLaunch(id)
		if l == nil {
			return scopeKey{}, false
		}
		f := signal.Peek(l.Form)
		return locationScope(fileRoot{Node: f.NodeID, Path: f.Project}, groups)
	case tabKindDoc, tabKindDiff, tabKindPlugin, tabKindWeb:
		meta := m.layout.peekTabMeta()
		if sec, root := tabPlace(id, groups, meta); sec >= 0 {
			g := groups[sec]
			k := scopeKey{Section: g.Key}
			if root >= 0 && g.Def != nil && root < len(g.Def.Roots) {
				k.Root = rootKey(g.Def.Roots[root])
			}
			return k, true
		}
		if isDocTab(id) {
			if d, ok := meta.Docs[id]; ok {
				return locationScope(d.Root, groups)
			}
		}
		return scopeKey{}, false
	default:
		s, ok := m.session(id)
		if !ok {
			return scopeKey{}, false
		}
		k := m.listedScope(defs, s)
		if !slices.ContainsFunc(groups, func(g sessionGroup) bool { return g.Key == k.Section }) {
			return scopeKey{}, false
		}
		return k, true
	}
}

// tabScope resolves tab id to its project or sub-project scope in spaceIdx,
// the whole space for one in no project.
func (m *model) tabScope(id string, spaceIdx int) (scopeKey, bool) {
	if id == "" {
		return scopeKey{}, false
	}
	p := m.spacesNow()
	sessions, moving := m.previewMoves(m.sessions.peekList())
	all := m.sectionsNow(p.spaceList, sessions)
	groups := whereaboutsInState(p, all, m.sessions.subagentParents, true).with(moving).groups(spaceIdx, all)
	k, ok := m.tabScopeInGroups(id, p.Projects, groups)
	if slices.ContainsFunc(groups, func(g sessionGroup) bool { return g.None && g.Key == k.Section }) {
		return scopeKey{}, ok
	}
	return k, ok
}

// syncScopeToTab moves the left sidebar's active project (or sub-project) to
// match tab id in the space shown, unless the one picked takes the tab in
// already: with none picked every agent stays listed, and with a parent
// project its other sub-projects do. When force is false, it skips work if
// (space, id) was already synced so background polls do not undo an explicit
// unscope or parent-project click in the sidebar.
func (m *model) syncScopeToTab(id string, force bool) {
	if id == "" {
		return
	}
	p := m.spacesNow()
	spaceID := p.spaceID(p.Space)
	syncKey := scopeSync{space: spaceID, tab: id}
	if !m.chrome.shouldSyncScope(syncKey, force) {
		return
	}
	k, ok := m.tabScope(id, p.Space)
	if !ok {
		return
	}
	cur := signal.Peek(m.chrome.scopes)[spaceID]
	if !cur.holds(k) { // else it stays, though the chats that show it may not be known
		k = m.shownScope(spaceID, k)
	}
	if cur.holds(k) {
		k = cur
	}
	m.chrome.markScopeSynced(syncKey, sidebarScope{Space: spaceID, scopeKey: k})
}

// pinnedScope reports whether the sidebar lists a project or folder first.
func (m *model) pinnedScope(k scopeKey) bool {
	return slices.Contains(signal.Peek(m.Spaces).PinnedProjects, k)
}

// togglePinScope pins a project or folder to the top of the sidebar, or
// unpins it.
func (m *model) togglePinScope(k scopeKey) {
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.PinnedProjects = toggled(l.PinnedProjects, k)
		return l
	})
}

// liveSpaceSections returns the memoized DerivedValue of space i's sections
// for the live session list when no folder moves are being previewed.
func (m *model) liveSpaceSections(i int) *ggui.DerivedValue[[]sessionGroup] {
	if m.liveSpaceSec == nil {
		m.liveSpaceSec = map[int]*ggui.DerivedValue[[]sessionGroup]{}
	}
	if d, ok := m.liveSpaceSec[i]; ok {
		return d
	}
	d := ggui.Derived(func(read ggui.Read) []sessionGroup {
		l := read.Get(m.Spaces)
		all := read.Get(m.allSections)
		w := read.Get(m.liveWhereabouts)
		return hideArchived(w.groups(i, all), l)
	})
	m.liveSpaceSec[i] = d
	return d
}

// spaceSections are the project sections of space i, by name.
func (m *model) spaceSections(st sidebarState, i int) []sessionGroup {
	return m.spaceSectionsOf(st, i, m.sessions.list())
}

// spaceSectionsOf is spaceSections of sessions in place of those known.
func (m *model) spaceSectionsOf(st sidebarState, i int, sessions []*protocol.SessionInfo) []sessionGroup {
	sessions, moving := m.previewMoves(sessions)
	live := m.sessions.list()
	if m.liveWhereabouts != nil && len(moving) == 0 && sameSessionSlice(sessions, live) {
		return signal.Get(m.liveSpaceSections(i))
	}
	p := m.spaces()
	var all []sessionGroup
	if len(moving) == 0 && sameSessionSlice(sessions, live) {
		all = signal.Get(m.allSections)
	} else {
		all = groupProjects(sessions, m.sessions.nodes(), signal.Get(st.kept), p.Projects, p.Names)
	}
	w := whereaboutsInState(p, all, m.sessions.subagentParents, true).with(moving)
	return hideArchived(w.groups(i, all), p.spaceList)
}

func sameSessionSlice(a, b []*protocol.SessionInfo) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// setProjectMachine sets the machine filter for the sidebar's project list
// ("" for all machines).
func (m *model) setProjectMachine(nodeID string) {
	signal.Update(m.Prefs, func(p prefs) prefs { p.ProjectMachine = nodeID; return p })
}

// groupHasMachine reports whether project section g has a folder or session on
// machine ("" matches every section).
func groupHasMachine(g sessionGroup, machine string) bool {
	if machine == "" || g.NodeID == machine {
		return true
	}
	for _, r := range g.Roots {
		if r.Node == machine {
			return true
		}
	}
	for _, s := range g.Sessions {
		if s.GetNodeId() == machine {
			return true
		}
	}
	return false
}

// rootHasMachine reports whether root j of project section g has a location or
// session on machine ("" matches every root).
func rootHasMachine(g sessionGroup, j int, r projectRoot, machine string) bool {
	if machine == "" {
		return true
	}
	for _, l := range r.Locations {
		if l.Node == machine {
			return true
		}
	}
	for _, s := range g.Sessions {
		if s.GetNodeId() == machine {
			if at, ok := g.RootOf[s.GetId()]; ok && at == j {
				return true
			}
		}
	}
	return false
}

// filterGroupsByMachine returns the project sections that belong to machine,
// preserving order without modifying the sections.
func filterGroupsByMachine(groups []sessionGroup, machine string) []sessionGroup {
	if machine == "" {
		return groups
	}
	var out []sessionGroup
	for _, g := range groups {
		if groupHasMachine(g, machine) {
			out = append(out, g)
		}
	}
	return out
}

// projectMachines returns the machine IDs offered in the project list's machine
// filter: those referenced by groups, known non-mobile nodes, and any active
// selection, with this machine first and the rest by name.
func projectMachines(groups []sessionGroup, nodes []*protocol.Node, selected string) []string {
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" {
			seen[id] = true
		}
	}
	for _, g := range groups {
		add(g.NodeID)
		for _, r := range g.Roots {
			add(r.Node)
		}
		for _, s := range g.Sessions {
			add(s.GetNodeId())
		}
	}
	for _, n := range nodes {
		if n.GetOs() == "android" || n.GetOs() == "ios" {
			continue
		}
		add(n.GetId())
	}
	add(selected)
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.SortStableFunc(out, func(a, b string) int {
		na, _ := nodeIn(nodes, a)
		nb, _ := nodeIn(nodes, b)
		return cmp.Or(
			cmp.Compare(pick(na.GetSource() == "self", 0, 1), pick(nb.GetSource() == "self", 0, 1)),
			cmp.Compare(strings.ToLower(nodeName(nodes, a)), strings.ToLower(nodeName(nodes, b))),
			cmp.Compare(a, b),
		)
	})
	return out
}

type projectMachineEntry struct {
	id    string
	name  string
	os    string
	count int
}

type projectMachineBarState struct {
	machine string
	total   int
	shown   int
	entries []projectMachineEntry
}

func (a projectMachineBarState) equal(b projectMachineBarState) bool {
	return a.machine == b.machine && a.total == b.total && a.shown == b.shown && slices.Equal(a.entries, b.entries)
}

func buildProjectMachineBarState(allGroups []sessionGroup, nodes []*protocol.Node, machine string) projectMachineBarState {
	machines := projectMachines(allGroups, nodes, machine)
	if len(machines) <= 1 && machine == "" {
		return projectMachineBarState{}
	}
	entries := make([]projectMachineEntry, len(machines))
	for i, id := range machines {
		n, _ := nodeIn(nodes, id)
		entries[i] = projectMachineEntry{
			id:    id,
			name:  nodeName(nodes, id),
			os:    n.GetOs(),
			count: len(filterGroupsByMachine(allGroups, id)),
		}
	}
	return projectMachineBarState{
		machine: machine,
		total:   len(allGroups),
		shown:   len(filterGroupsByMachine(allGroups, machine)),
		entries: entries,
	}
}

func renderProjectMachineBar(m *model, s projectMachineBarState) ggui.Widget {
	if len(s.entries) <= 1 && s.machine == "" {
		return widget.EmptyBox().Height(4)
	}
	items := make([]ui.MenuEntry, 0, len(s.entries)+2)
	items = append(items,
		ui.MenuItem(T("All machines"), func(ggui.UI) { m.setProjectMachine("") }).
			Leading(icon("monitor").Size(13)).
			Checked(s.machine == "").
			Shortcut(fmt.Sprint(s.total)),
		ui.MenuSeparator(),
	)
	glyph, label := "monitor", T("All machines")
	glyphColor, textColor := color.Color(skin.Muted), color.Color(skin.Muted)
	for _, e := range s.entries {
		nodeID := e.id
		items = append(items, ui.MenuItem(e.name, func(ggui.UI) { m.setProjectMachine(nodeID) }).
			Leading(icon(osIcon(e.os)).Size(13)).
			Checked(s.machine == nodeID).
			Shortcut(fmt.Sprint(e.count)))
		if s.machine == nodeID {
			glyph, label = osIcon(e.os), e.name
			glyphColor, textColor = skin.AccentBright, skin.Fg
		}
	}
	labelText := widget.Text(label).Size(12).Color(textColor).NoWrap().Ellipsis()
	if s.machine != "" {
		labelText.Weight(ggui.WeightMedium)
	}
	face := widget.Box(widget.Row(
		icon(glyph).Size(12.5).Color(glyphColor),
		widget.Box(labelText).MaxWidth(120),
		icon("chevron-down").Size(10).Color(pick[color.Color](s.machine != "", skin.Muted, skin.ExtraMuted)),
	).Gap(4).Align(widget.AlignCenter)).Pad(0, 6).Height(24)
	if s.machine != "" {
		face = face.Fill(skin.Surface2).Radius(6)
	}
	menu := iconMenu(ui.MenuWith(face, items...).Name(T("Filter projects by machine")), 0)
	count := widget.Box(widget.Text(fmt.Sprint(s.shown)).Size(11).Color(skin.Muted).NoWrap()).Pad(1, 6).Radius(9).Fill(skin.Surface2)
	row := []ggui.Widget{
		widget.Text(T("Projects")).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		count,
		widget.Spacer(),
		menu,
	}
	if s.machine != "" {
		row = append(row, ui.Tooltip(
			ui.ButtonWith(icon("x").Size(12).Color(skin.Muted), func(ggui.UI) { m.setProjectMachine("") }).
				Ghost().Pad(4).Radius(6).Name(T("Show all machines")),
			T("Show all machines"),
		))
	}
	return widget.Box(widget.Row(row...).Gap(4).Align(widget.AlignCenter)).Pad(8, 8, 2, 16)
}

// projectsPanel is the sidebar's project list in space i: the machine filter
// heading when several machines are known (or a filter is active), over the
// scrollable project tree.
func projectsPanel(m *model, st sidebarState, i int) ggui.Widget {
	headState := ggui.Derived(func(read ggui.Read) projectMachineBarState {
		return buildProjectMachineBarState(projectsOf(m.spaceSections(st, i)), m.sessions.nodes(), read.Get(st.projectMachine))
	}).WithEqual(projectMachineBarState.equal)
	head := ggui.View(headState, func(s projectMachineBarState) ggui.Widget {
		return renderProjectMachineBar(m, s)
	})
	tree := skin.Scroll(widget.Padding(projectTree(m, st, i), 6, 0, 10, 8)).Gutter().Key(projectTreeScrollKey{i})
	return widget.Column(head, widget.Expanded(tree)).Stretch()
}

type spaceProjectData struct {
	allGroups []sessionGroup
	groups    []sessionGroup
	byKey     map[string]sessionGroup
	nodes     []*protocol.Node
	machine   string
	launches  map[string][]launchTarget
}

type projectRowLive struct {
	working bool
	badges  []kindCount
}

func (a projectRowLive) equal(b projectRowLive) bool {
	return a.working == b.working && slices.Equal(a.badges, b.badges)
}

type folderRowLive struct {
	working bool
	count   int
}

func (d spaceProjectData) projectLive(key string) projectRowLive {
	g, ok := d.byKey[key]
	if !ok {
		return projectRowLive{}
	}
	return projectRowLive{
		working: working(g.Sessions),
		badges:  countKinds(g.Sessions, d.launches[key]),
	}
}

func (d spaceProjectData) folderLive(sectionKey, root string) folderRowLive {
	g, ok := d.byKey[sectionKey]
	if !ok || g.Def == nil {
		return folderRowLive{}
	}
	j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == root })
	if j < 0 {
		return folderRowLive{}
	}
	var in []*protocol.SessionInfo
	for _, s := range g.Sessions {
		if at, ok := g.RootOf[s.GetId()]; ok && at == j {
			in = append(in, s)
		}
	}
	return folderRowLive{
		working: working(in),
		count:   len(in) + launchesIn(d.launches[sectionKey], g.Def.Roots[j]),
	}
}

type projectTreeEmpty uint8

const (
	projectTreeHasRows projectTreeEmpty = iota
	projectTreeNoProjects
	projectTreeNoMachineProjects
)

type folderRowSpec struct {
	rootIdx  int
	rootKey  string
	label    string
	selected bool
	pinned   bool
	last     bool
}

type projectRowSpec struct {
	key            string
	name           string
	groupName      string
	look           projectLook
	pinned         bool
	selected       bool
	inScopeSection bool
	multiRoot      bool
	folders        []folderRowSpec
}

func (a projectRowSpec) equal(b projectRowSpec) bool {
	return a.key == b.key &&
		a.name == b.name &&
		a.groupName == b.groupName &&
		a.look == b.look &&
		a.pinned == b.pinned &&
		a.selected == b.selected &&
		a.inScopeSection == b.inScopeSection &&
		a.multiRoot == b.multiRoot &&
		slices.Equal(a.folders, b.folders)
}

type pinnedFolderSpec struct {
	sectionKey string
	rootIdx    int
	rootKey    string
	name       string
	parent     string
	selected   bool
}

type pinnedEntrySpec struct {
	isFolder bool
	project  projectRowSpec
	folder   pinnedFolderSpec
}

func (a pinnedEntrySpec) equal(b pinnedEntrySpec) bool {
	if a.isFolder != b.isFolder {
		return false
	}
	if a.isFolder {
		return a.folder == b.folder
	}
	return a.project.equal(b.project)
}

type ownerSectionSpec struct {
	owner    string
	projects []projectRowSpec
}

func (a ownerSectionSpec) equal(b ownerSectionSpec) bool {
	return a.owner == b.owner && slices.EqualFunc(a.projects, b.projects, projectRowSpec.equal)
}

type projectTreePlan struct {
	empty         projectTreeEmpty
	inNamedSpace  bool
	machineName   string
	scope         scopeKey
	spaceColor    color.NRGBA
	hasSpaceColor bool
	machine       string
	pinned        []pinnedEntrySpec
	sections      []ownerSectionSpec
}

func (a projectTreePlan) equal(b projectTreePlan) bool {
	return a.empty == b.empty &&
		a.inNamedSpace == b.inNamedSpace &&
		a.machineName == b.machineName &&
		a.scope == b.scope &&
		a.spaceColor == b.spaceColor &&
		a.hasSpaceColor == b.hasSpaceColor &&
		a.machine == b.machine &&
		slices.EqualFunc(a.pinned, b.pinned, pinnedEntrySpec.equal) &&
		slices.EqualFunc(a.sections, b.sections, ownerSectionSpec.equal)
}

func buildProjectRowSpec(m *model, g sessionGroup, name string, look projectLook, scope scopeKey, pins []scopeKey, machine string) projectRowSpec {
	key := scopeKey{Section: g.Key}
	spec := projectRowSpec{
		key:            g.Key,
		name:           name,
		groupName:      groupName(g),
		look:           look,
		pinned:         slices.Contains(pins, key),
		selected:       scope == key,
		inScopeSection: scope.Section == g.Key,
		multiRoot:      g.multiRoot(),
	}
	if !spec.multiRoot {
		return spec
	}
	var shown []int
	for _, j := range m.shownRoots(g, machine) {
		if spec.pinned || !slices.Contains(pins, scopeKey{Section: g.Key, Root: rootKey(g.Def.Roots[j])}) {
			shown = append(shown, j)
		}
	}
	spec.folders = make([]folderRowSpec, len(shown))
	for n, j := range shown {
		r := g.Def.Roots[j]
		rk := rootKey(r)
		fk := scopeKey{Section: g.Key, Root: rk}
		spec.folders[n] = folderRowSpec{
			rootIdx:  j,
			rootKey:  rk,
			label:    r.label(),
			selected: scope == fk,
			pinned:   slices.Contains(pins, fk),
			last:     n == len(shown)-1,
		}
	}
	return spec
}

func buildProjectTreePlan(m *model, st sidebarState, i int, d spaceProjectData) projectTreePlan {
	p := m.spaces()
	_, hasSpace := p.spaceOf(i)
	if len(d.allGroups) == 0 {
		return projectTreePlan{empty: projectTreeNoProjects, inNamedSpace: hasSpace}
	}
	if len(d.groups) == 0 {
		return projectTreePlan{empty: projectTreeNoMachineProjects, machineName: nodeName(d.nodes, d.machine)}
	}
	scope := m.scopeIn(i)
	pins := signal.Get(st.pinnedProjects)
	looks := p.Looks
	labels := projectLabels(d.groups, d.nodes)
	nameOf := func(g sessionGroup) string { return cmp.Or(g.Name, labels[g.Key], groupName(g)) }

	var spColor color.NRGBA
	var hasColor bool
	if sp, ok := p.spaceOf(i); ok {
		if c := sp.color(); c != nil {
			spColor = color.NRGBAModel.Convert(c).(color.NRGBA)
			hasColor = true
		}
	}

	plan := projectTreePlan{
		empty:         projectTreeHasRows,
		scope:         scope,
		spaceColor:    spColor,
		hasSpaceColor: hasColor,
		machine:       d.machine,
	}

	for _, k := range pins {
		idx := slices.IndexFunc(d.groups, func(g sessionGroup) bool { return g.Key == k.Section })
		if idx < 0 {
			continue
		}
		g := d.groups[idx]
		if k.Root == "" {
			plan.pinned = append(plan.pinned, pinnedEntrySpec{
				project: buildProjectRowSpec(m, g, nameOf(g), lookOf(looks, g.Key), scope, pins, d.machine),
			})
			continue
		}
		if slices.Contains(pins, scopeKey{Section: g.Key}) {
			continue
		}
		j := -1
		if g.Def != nil {
			j = slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == k.Root })
		}
		if j < 0 || !rootHasMachine(g, j, g.Def.Roots[j], d.machine) || rootArchived(p.ArchivedProjects, g, j) {
			continue
		}
		r := g.Def.Roots[j]
		plan.pinned = append(plan.pinned, pinnedEntrySpec{
			isFolder: true,
			folder: pinnedFolderSpec{
				sectionKey: g.Key,
				rootIdx:    j,
				rootKey:    k.Root,
				name:       r.label(),
				parent:     nameOf(g),
				selected:   scope == k,
			},
		})
	}

	sections := byOwner(d.groups)
	if sections == nil {
		sections = []ownerSection{{Groups: d.groups}}
	}
	for _, o := range sections {
		var under []projectRowSpec
		for _, g := range o.Groups {
			if !slices.Contains(pins, scopeKey{Section: g.Key}) {
				under = append(under, buildProjectRowSpec(m, g, nameOf(g), lookOf(looks, g.Key), scope, pins, d.machine))
			}
		}
		if len(under) > 0 {
			plan.sections = append(plan.sections, ownerSectionSpec{owner: o.Owner, projects: under})
		}
	}
	return plan
}

// projectTree is the sidebar's projects in space i: those pinned, then
// every other one under its owner. A project pinned shows at the top as
// it would below, its folders under it; a folder pinned shows there on
// its own, and neither shows again below.
func projectTree(m *model, st sidebarState, i int) ggui.Widget {
	spaceData := ggui.Derived(func(read ggui.Read) spaceProjectData {
		allGroups := projectsOf(m.spaceSections(st, i))
		nodes := m.sessions.nodes()
		machine := read.Get(st.projectMachine)
		groups := filterGroupsByMachine(allGroups, machine)
		byKey := make(map[string]sessionGroup, len(groups))
		for _, g := range groups {
			byKey[g.Key] = g
		}
		launches := m.launchTargets(m.spaces().spaceID(i), m.ws.layoutKey, allGroups)
		return spaceProjectData{
			allGroups: allGroups,
			groups:    groups,
			byKey:     byKey,
			nodes:     nodes,
			machine:   machine,
			launches:  launches,
		}
	})
	plan := ggui.Derived(func(read ggui.Read) projectTreePlan {
		return buildProjectTreePlan(m, st, i, read.Get(spaceData))
	}).WithEqual(projectTreePlan.equal)

	return ggui.View(plan, func(p projectTreePlan) ggui.Widget {
		switch p.empty {
		case projectTreeNoProjects:
			empty := T("No projects yet. Add a folder with +.")
			if p.inNamedSpace {
				empty = T("No projects in this space. Add a folder with +, or move a project here from its menu.")
			}
			return widget.Box(muted(widget.Text(empty).Size(12))).Pad(8)
		case projectTreeNoMachineProjects:
			return widget.Box(widget.Column(
				muted(widget.Text(Tf("No projects on %s.", p.machineName)).Size(12)),
				widget.HugY(widget.Align(ui.ButtonWith(widget.Text(T("Show all machines")).Size(12).Color(skin.Fg).NoWrap(), func(ggui.UI) { m.setProjectMachine("") }).Outline().Pad(4, 8).Radius(6).Name(T("Show all machines"))).Left()),
			).Gap(6)).Pad(8)
		}
		var spColor color.Color
		if p.hasSpaceColor {
			spColor = p.spaceColor
		}
		tree := treeRows{m: m, space: i, scope: p.scope, spaceColor: spColor, machine: p.machine, liveData: spaceData}
		var rows []ggui.Widget
		if len(p.pinned) > 0 {
			pinned := make([]ggui.Widget, 0, len(p.pinned))
			for _, item := range p.pinned {
				if item.isFolder {
					pinned = append(pinned, tree.pinnedFolderFromSpec(item.folder))
				} else {
					pinned = append(pinned, tree.projectFromSpec(item.project)...)
				}
			}
			rows = append(rows, widget.Column(append([]ggui.Widget{treeHeading(icon("pin").Size(13), T("Pinned"), nil)}, pinned...)...).Gap(1).Stretch(),
				widget.Box(hline()).Pad(6, 0, 8, 0))
		}
		for _, sec := range p.sections {
			if sec.owner != "" {
				rows = append(rows, ownerHeadingLive(m, sec.owner, spaceData))
			}
			for _, proj := range sec.projects {
				rows = append(rows, tree.projectFromSpec(proj)...)
			}
		}
		return widget.Column(rows...).Gap(1).Stretch()
	})
}

func projectLiveSuffix(spaceData *ggui.DerivedValue[spaceProjectData], key string) ggui.Widget {
	live := ggui.Derived(func(read ggui.Read) projectRowLive {
		return read.Get(spaceData).projectLive(key)
	}).WithEqual(projectRowLive.equal)
	return ggui.View(live, func(s projectRowLive) ggui.Widget {
		if !s.working && len(s.badges) == 0 {
			return widget.EmptyBox()
		}
		var parts []ggui.Widget
		if s.working {
			parts = append(parts, workingDot())
		}
		if len(s.badges) > 0 {
			parts = append(parts, renderKindBadges(s.badges))
		}
		return widget.Box(widget.Row(parts...).Gap(6).Align(widget.AlignCenter)).Pad(0, 0, 0, 6)
	})
}

func folderLiveSuffix(spaceData *ggui.DerivedValue[spaceProjectData], sectionKey, root string, gap float64) ggui.Widget {
	live := ggui.Derived(func(read ggui.Read) folderRowLive {
		return read.Get(spaceData).folderLive(sectionKey, root)
	})
	return ggui.View(live, func(s folderRowLive) ggui.Widget {
		var parts []ggui.Widget
		if s.working {
			parts = append(parts, workingDot())
		}
		parts = append(parts, widget.Text(fmt.Sprint(s.count)).Size(12).Color(skin.ExtraMuted).NoWrap())
		return widget.Box(widget.Row(parts...).Gap(gap).Align(widget.AlignCenter)).Pad(0, 0, 0, gap)
	})
}

func ownerHeadingLive(m *model, owner string, spaceData *ggui.DerivedValue[spaceProjectData]) ggui.Widget {
	name, host := ownerName(owner)
	var end ggui.Widget
	if host != "" {
		end = widget.Text(host).Size(11.5).Color(skin.ExtraMuted).NoWrap()
	}
	head := treeHeading(icon(ownerGlyph(host)).Size(14), name, end)
	return ui.ContextMenuFunc(head, func() []ui.MenuEntry {
		d := signal.Peek(spaceData)
		var o ownerSection
		for _, sec := range byOwner(d.groups) {
			if sec.Owner == owner {
				o = sec
				break
			}
		}
		if len(o.Groups) == 0 {
			o = ownerSection{Owner: owner}
		}
		items, spaces := ownerMenu(m, o, name), ownerSpaceItems(m, o, name)
		if len(items) == 0 {
			spaces = spaces[1:] // no separator over the first
		}
		return append(items, spaces...)
	}).Name(Tf("%s actions", name))
}

// treeRows draws the rows of the sidebar's projects.
type treeRows struct {
	m          *model
	space      int
	scope      scopeKey
	labels     map[string]string
	spaceColor color.Color
	machine    string
	liveData   *ggui.DerivedValue[spaceProjectData]
}

func (t treeRows) lookupGroup(key string) (sessionGroup, bool) {
	if t.liveData == nil {
		return sessionGroup{}, false
	}
	g, ok := signal.Peek(t.liveData).byKey[key]
	return g, ok
}

func (t treeRows) projectFromSpec(spec projectRowSpec) []ggui.Widget {
	m := t.m
	key := scopeKey{Section: spec.key}
	hover := ggui.State(false)
	titleText := widget.Expanded(widget.HugY(widget.Align(widget.Text(spec.name).Size(14).
		Weight(pick(spec.inScopeSection, ggui.WeightSemibold, ggui.WeightMedium)).
		Color(pick[color.Color](spec.inScopeSection, skin.Fg, skin.Muted)).NoWrap().Ellipsis()).Left()))
	btn := ui.ButtonWith(widget.Row(titleText, projectLiveSuffix(t.liveData, spec.key)).Gap(0).Align(widget.AlignCenter), func(ggui.UI) { m.pickScope(key) }).
		Ghost().Pad(6, 8, 6, 4).Radius(7).Name(spec.name)
	cells := []ggui.Widget{
		lookButton(m, spec.key, spec.name, spec.look),
		widget.Expanded(btn),
		pinButton(m, key, spec.name, hover),
	}
	if !spec.multiRoot {
		cells = append(cells, newSessionButton(spec.name, hover, func() {
			if g, ok := t.lookupGroup(spec.key); ok {
				m.openNew(m.groupLocation(g))
			}
		}))
	}
	row := widget.Row(cells...).Gap(0).Align(widget.AlignCenter)
	var w ggui.Widget = t.selectedRow(row, spec.selected)
	w = ui.ContextMenuFunc(w, func() []ui.MenuEntry {
		if g, ok := t.lookupGroup(spec.key); ok {
			return projectRowMenu(m, g, spec.name, key)
		}
		return nil
	}).Name(Tf("%s actions", spec.name))
	stub := sessionGroup{Key: spec.key, Name: spec.groupName}
	w = projectDragged(m, sectionDrop(m, w, stub), stub)
	rows := []ggui.Widget{widget.Pointer(w).OnHover(signal.Setter(hover))}
	if !spec.multiRoot {
		return rows
	}
	for _, f := range spec.folders {
		rows = append(rows, t.folderFromSpec(spec.key, f))
	}
	return rows
}

func (t treeRows) folderFromSpec(sectionKey string, f folderRowSpec) ggui.Widget {
	m := t.m
	key := scopeKey{Section: sectionKey, Root: f.rootKey}
	hover := ggui.State(false)
	lead := widget.Expanded(widget.Row(
		hashMark(14),
		widget.Expanded(widget.HugY(widget.Align(widget.Text(f.label).Size(13.5).Color(pick[color.Color](f.selected, skin.Fg, skin.Muted)).NoWrap().Ellipsis()).Left())),
	).Gap(6).Align(widget.AlignCenter))
	btn := ui.ButtonWith(widget.Row(lead, folderLiveSuffix(t.liveData, sectionKey, f.rootKey, 6)).Gap(0).Align(widget.AlignCenter), func(ggui.UI) { m.pickScope(key) }).
		Ghost().Pad(5, 8, 5, 6).Radius(7).Name("#" + f.label)
	lookupRoot := func() (sessionGroup, int, projectRoot, bool) {
		g, ok := t.lookupGroup(sectionKey)
		if !ok || g.Def == nil {
			return sessionGroup{}, -1, projectRoot{}, false
		}
		j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == f.rootKey })
		if j < 0 {
			return sessionGroup{}, -1, projectRoot{}, false
		}
		return g, j, g.Def.Roots[j], true
	}
	row := t.selectedRow(widget.Row(
		widget.Expanded(btn),
		pinButton(m, key, "#"+f.label, hover),
		newSessionButton("#"+f.label, hover, func() {
			if g, _, r, ok := lookupRoot(); ok {
				m.openNewInRoot(g, r)
			}
		}),
	).Align(widget.AlignCenter), f.selected)
	var w ggui.Widget = surface.Widget(&treeBranch{child: row, last: f.last})
	w = ui.ContextMenuFunc(w, func() []ui.MenuEntry {
		if g, j, r, ok := lookupRoot(); ok {
			return folderRowMenu(m, g, j, r)
		}
		return nil
	}).Name(Tf("%s actions", "#"+f.label))
	return widget.Pointer(w).OnHover(signal.Setter(hover))
}

func (t treeRows) pinnedFolderFromSpec(f pinnedFolderSpec) ggui.Widget {
	m := t.m
	k := scopeKey{Section: f.sectionKey, Root: f.rootKey}
	hover := ggui.State(false)
	label := f.parent + " / " + f.name
	lead := widget.Expanded(widget.Row(
		hashMark(16),
		widget.Text(f.name).Size(14).Color(pick[color.Color](f.selected, skin.Fg, skin.Muted)).NoWrap(),
		widget.Expanded(widget.HugY(widget.Align(widget.Text(f.parent).Size(12).Color(skin.ExtraMuted).NoWrap().Ellipsis()).Left())),
	).Gap(8).Align(widget.AlignCenter))
	btn := ui.ButtonWith(widget.Row(lead, folderLiveSuffix(t.liveData, f.sectionKey, f.rootKey, 8)).Gap(0).Align(widget.AlignCenter), func(ggui.UI) { m.pickScope(k) }).
		Ghost().Pad(6, 8).Radius(7).Name(label)
	lookupRoot := func() (sessionGroup, int, projectRoot, bool) {
		g, ok := t.lookupGroup(f.sectionKey)
		if !ok || g.Def == nil {
			return sessionGroup{}, -1, projectRoot{}, false
		}
		j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == f.rootKey })
		if j < 0 {
			return sessionGroup{}, -1, projectRoot{}, false
		}
		return g, j, g.Def.Roots[j], true
	}
	var w ggui.Widget = t.selectedRow(widget.Row(
		widget.Expanded(btn),
		pinButton(m, k, label, ggui.Const(true)),
		newSessionButton(label, hover, func() {
			if g, _, r, ok := lookupRoot(); ok {
				m.openNewInRoot(g, r)
			}
		}),
	).Align(widget.AlignCenter), f.selected)
	w = ui.ContextMenuFunc(w, func() []ui.MenuEntry {
		if g, j, r, ok := lookupRoot(); ok {
			return folderRowMenu(m, g, j, r)
		}
		return nil
	}).Name(Tf("%s actions", label))
	return widget.Pointer(w).OnHover(signal.Setter(hover))
}

// name is how section g is named in the tree.
func (t treeRows) name(g sessionGroup) string { return cmp.Or(g.Name, t.labels[g.Key], groupName(g)) }

// treeHeading is a quiet heading in the tree: an owner's, or the pins'.
func treeHeading(lead ggui.Widget, name string, end ggui.Widget) ggui.Widget {
	row := []ggui.Widget{lead, widget.Expanded(widget.HugY(widget.Align(widget.Text(name).Size(12).Weight(ggui.WeightMedium).Color(skin.Muted).NoWrap().Ellipsis()).Left()))}
	if end != nil {
		row = append(row, end)
	}
	return widget.Box(widget.Row(row...).Gap(8).Align(widget.AlignCenter)).Pad(6, 8, 6, 8)
}

// selectedRow marks a row of the tree as the scope picked and scrolls it into
// view once whenever the active scope changes.
func (t treeRows) selectedRow(row ggui.Widget, selected bool) ggui.Widget {
	if !selected {
		return widget.Box(row).Border(1, color.Transparent).Radius(7)
	}
	var box ggui.Widget
	if t.spaceColor != nil {
		fill := uitheme.Fade(t.spaceColor, float64(0x3c)/255)
		border := uitheme.Fade(t.spaceColor, float64(0x70)/255)
		box = widget.Box(row).Fill(fill).Border(1, border).Radius(7)
	} else {
		box = widget.Box(row).Fill(skin.SidebarSel).Border(1, color.Transparent).Radius(7)
	}
	scope := t.scope
	return surface.Widget(&paintHook{child: box, fn: func(dst *ggui.Canvas, r ggui.Rect) {
		if t.m.chrome.claimRevealScope(t.space, scope) {
			dst.RequestReveal(r)
		}
	}})
}

// projectRowMenu is a project row's menu: starting a session in it,
// opening its folder, its pin, and the project's own entries.
func projectRowMenu(m *model, g sessionGroup, name string, key scopeKey) []ui.MenuEntry {
	items := []ui.MenuEntry{ui.MenuItem(T("New session here"), func(ggui.UI) { m.openNew(m.groupLocation(g)) })}
	if len(g.Roots) > 1 {
		items = append(items, ui.Submenu(T("New session in…"), startItems(m, g, m.sessions.peekNodes())...))
	}
	if item := projectLocationItem(m, g); item != nil {
		items = append(items, item)
	}
	items = append(items, pinItem(m, key), archiveProjectItem(m, g, key, name), ui.MenuSeparator())
	return append(items, projectMenu(m, g, name)...)
}

// folderRowMenu is a sub-project row's context menu.
func folderRowMenu(m *model, g sessionGroup, j int, r projectRoot) []ui.MenuEntry {
	label := r.label()
	key := scopeKey{Section: g.Key, Root: rootKey(r)}
	items := []ui.MenuEntry{pinItem(m, key), archiveProjectItem(m, g, key, "#"+label)}
	for _, l := range r.Locations {
		items = append(items, ui.MenuItem(Tf("New session on %s", nodeName(m.sessions.peekNodes(), l.Node)), func(ggui.UI) { m.openNew(l.Node, l.Path) }))
	}
	if node, path := m.rootLocation(g, r); path != "" {
		items = append(items, openLocationItem(m, node, path))
	}
	return append(items, ui.MenuSeparator(), ui.MenuItem(Tf("Take %s out of the project", label), func(ggui.UI) { m.removeRoot(g, j) }))
}

// rootLocation picks where a sub-project root lives: on this machine when
// it is here, else its first location, else the section's own.
func (m *model) rootLocation(g sessionGroup, r projectRoot) (node, path string) {
	if k := slices.IndexFunc(r.Locations, func(f fileRoot) bool { return m.onThisMachine(f.Node) && f.Path != "" }); k >= 0 {
		return r.Locations[k].Node, r.Locations[k].Path
	}
	if len(r.Locations) > 0 {
		return r.Locations[0].Node, r.Locations[0].Path
	}
	return m.groupLocation(g)
}

// groupLocation picks where a project section starts a new session by
// default: on this machine when any of its folders is here (preferring the
// first root's local folder), else the section's default location. With
// some of its folders archived, it is among the others.
func (m *model) groupLocation(g sessionGroup) (node, path string) {
	if g.multiRoot() {
		shown := signal.Untrack(func() []int { return m.shownRoots(g, "") })
		if len(shown) < len(g.Def.Roots) {
			for _, j := range shown {
				// Without a folder, its location is the section's: this one.
				if r := g.Def.Roots[j]; len(r.Locations) > 0 {
					at, dir := m.rootLocation(g, r)
					if m.onThisMachine(at) && dir != "" {
						return at, dir
					}
					if node == "" && path == "" {
						node, path = at, dir
					}
				}
			}
			if node != "" || path != "" {
				return node, path
			}
		}
	}
	if g.Def != nil && len(g.Def.Roots) > 0 {
		if k := slices.IndexFunc(g.Def.Roots[0].Locations, func(f fileRoot) bool { return m.onThisMachine(f.Node) && f.Path != "" }); k >= 0 {
			return g.Def.Roots[0].Locations[k].Node, g.Def.Roots[0].Locations[k].Path
		}
	}
	if k := slices.IndexFunc(g.Roots, func(f fileRoot) bool { return m.onThisMachine(f.Node) && f.Path != "" }); k >= 0 {
		return g.Roots[k].Node, g.Roots[k].Path
	}
	return g.NodeID, g.Project
}

// openNewInRoot opens the new-session tab for a merged project's sub-project.
func (m *model) openNewInRoot(g sessionGroup, r projectRoot) {
	m.openNew(m.rootLocation(g, r))
}

// openLocationItem opens path in the desktop's file manager when on this
// machine, or in mako's remote file browser otherwise.
func openLocationItem(m *model, node, path string) ui.MenuEntry {
	if m.onThisMachine(node) {
		return ui.MenuItem(fileManagerLabel(), func(ggui.UI) { openURLAsync(path) })
	}
	return ui.MenuItem(Tf("Show in %s's files", nodeName(m.sessions.peekNodes(), node)), func(ggui.UI) {
		m.openBrowser(node, path, "")
	})
}

// projectLocationItem is a project row's menu item (or submenu for a
// merged project) that opens its folder in the desktop's file manager.
func projectLocationItem(m *model, g sessionGroup) ui.MenuEntry {
	if g.multiRoot() {
		var sub []ui.MenuEntry
		for _, r := range g.Def.Roots {
			node, path := m.rootLocation(g, r)
			if path == "" {
				continue
			}
			if m.onThisMachine(node) {
				sub = append(sub, ui.MenuItem(r.label(), func(ggui.UI) { openURLAsync(path) }))
			} else {
				sub = append(sub, ui.MenuItem(Tf("%s on %s", r.label(), nodeName(m.sessions.peekNodes(), node)), func(ggui.UI) {
					m.openBrowser(node, path, "")
				}))
			}
		}
		if len(sub) == 0 {
			return nil
		}
		return ui.Submenu(fileManagerLabel(), sub...)
	}
	node, path := g.NodeID, g.Project
	if k := slices.IndexFunc(g.Roots, func(r fileRoot) bool { return m.onThisMachine(r.Node) && r.Path != "" }); k >= 0 {
		node, path = g.Roots[k].Node, g.Roots[k].Path
	}
	if path == "" {
		return nil
	}
	return openLocationItem(m, node, path)
}

// newSessionButton starts a new session in a project or sub-project row,
// shown while the pointer is over the row.
func newSessionButton(name string, hover ggui.Readable[bool], run func()) ggui.Widget {
	return ggui.View(hover, func(h bool) ggui.Widget {
		if !h {
			return widget.EmptyBox()
		}
		label := Tf("New session in %s", name)
		return ui.Tooltip(ui.ButtonWith(icon("plus").Size(13).Color(skin.Muted), signal.Action(run)).
			Ghost().Pad(5).Radius(6).Name(label), label)
	})
}

// pinItem pins or unpins a project or folder, from its menu.
func pinItem(m *model, k scopeKey) ui.MenuEntry {
	return ui.MenuItem(pick(m.pinnedScope(k), T("Unpin"), T("Pin to top")), func(ggui.UI) { m.togglePinScope(k) })
}

// pinButton pins what a row is to the top, or unpins it: shown while the
// pointer is over the row, and always, in amber, once pinned.
func pinButton(m *model, k scopeKey, name string, hover ggui.Readable[bool]) ggui.Widget {
	on := m.pinnedScope(k)
	return ggui.View(hover, func(h bool) ggui.Widget {
		if !h && !on {
			return widget.EmptyBox().Size(23, 23)
		}
		label := pick(on, Tf("Unpin %s", name), Tf("Pin %s to the top", name))
		c := pick[color.Color](on, skin.DotWaiting, skin.Muted)
		return ui.Tooltip(ui.ButtonWith(icon("pin").Size(13).Color(c), func(ggui.UI) { m.togglePinScope(k) }).
			Ghost().Pad(5).Radius(6).Name(label), label)
	})
}

// working reports whether any of sessions has its agent at work.
func working(sessions []*protocol.SessionInfo) bool {
	return slices.ContainsFunc(sessions, func(s *protocol.SessionInfo) bool { return protocol.AtWork(s.GetStatus()) })
}

// workingDot marks a project or folder with an agent at work.
func workingDot() ggui.Widget { return sizedDot(6, skin.DotRunning) }

// hashMark is the # a project's folder is marked with.
func hashMark(size float64) ggui.Widget {
	return widget.Text("#").Size(size).Weight(ggui.WeightSemibold).Color(skin.ExtraMuted).NoWrap()
}

// treeBranch is a folder's row hanging from its project's on a dotted
// line: down the row, or to its middle for the last, and across to it.
type treeBranch struct {
	child     ggui.Widget
	last      bool
	size      ggui.Size
	lineColor color.Color
}

// The line runs treeTrunk in from the row's start, and the row starts
// treeIndent in; treeDash is a dash of the line, and the gap after it.
const (
	treeTrunk  = 15
	treeIndent = treeTrunk + 14
	treeDash   = 3
)

func (t *treeBranch) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	inner := c
	inner.MaxW = max(c.MaxW-treeIndent, 0)
	inner.MinW = max(c.MinW-treeIndent, 0)
	t.lineColor = skin.Surface3.Resolve(env)
	t.size = ggui.MeasureWidget(t.child, inner, env)
	return c.Constrain(ggui.Sz(t.size.W+treeIndent, t.size.H))
}

func (t *treeBranch) Paint(dst *ggui.Canvas, r ggui.Rect) {
	col := t.lineColor
	if col == nil {
		col = skin.Surface3
	}
	x, mid := r.Origin.X+treeTrunk, r.Origin.Y+r.Size.H/2
	end := r.Origin.Y + r.Size.H
	if t.last {
		end = mid
	}
	for y := r.Origin.Y; y < end; y += 2 * treeDash {
		dst.FillRect(ggui.Rct(ggui.Pt(x, y), ggui.Sz(1, min(treeDash, end-y))), col)
	}
	for dx := 0.0; dx < 10; dx += 2 * treeDash {
		dst.FillRect(ggui.Rct(ggui.Pt(x+dx, mid), ggui.Sz(min(treeDash, 10-dx), 1)), col)
	}
	dst.Paint(t.child, ggui.Rct(ggui.Pt(r.Origin.X+treeIndent, r.Origin.Y), t.size))
}
