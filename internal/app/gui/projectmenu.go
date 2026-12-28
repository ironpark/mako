package gui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A project section's menu, from its heading's ⋯ or a right click on it:
// naming it, adding a folder to it, merging it into another, taking its
// folders apart again, and the spaces it shows in. Its dialogs ask for a
// name, for a folder on a node, and for the project to merge into.

// projectAsk is the state of the project dialogs: the section each is
// about, and what is typed in them.
type projectAsk struct {
	section sessionGroup // the section the dialog open is about

	NameOpen *ggui.StateValue[bool]
	Name     *ggui.StateValue[string]
	NameErr  *ggui.StateValue[string]

	AddOpen       *ggui.StateValue[bool]
	AddOwner      *ggui.StateValue[string] // "" for main window, or Space window's spaceID
	AddStandalone *ggui.StateValue[bool]   // true when adding a standalone project folder (from Space +)
	AddNode       *ggui.StateValue[string]
	AddPath       *ggui.StateValue[string]
	AddErr        *ggui.StateValue[string]
	AddBusy       *ggui.StateValue[bool] // true while resolving a remote relative path
	addSpaceID    string                 // target space ID when AddStandalone is true
	addGen        uint64                 // incremented on open/cancel/submit to discard stale async results
	addSession    uint64                 // incremented on open/cancel/finish (not child modal hide) to guard nested callbacks

	MergeOpen  *ggui.StateValue[bool]
	MergeQuery *ggui.StateValue[string]
	merge      *picker
	targets    []sessionGroup // what the section can merge into, as the picker opened

	// SettingsOpen edits a copy of the project, Draft, until it is saved.
	SettingsOpen *ggui.StateValue[bool]
	Draft        *ggui.StateValue[project]

	// Import scans a folder for git repositories to add to the sidebar.
	Import *importAsk
	// Clone clones a repository from a Git URL and adds it to the sidebar.
	Clone *cloneAsk
}

func newProjectAsk() *projectAsk {
	return &projectAsk{
		NameOpen: ggui.State(false), Name: ggui.State(""), NameErr: ggui.State(""),
		AddOpen: ggui.State(false), AddOwner: ggui.State(""), AddStandalone: ggui.State(false), AddNode: ggui.State(""), AddPath: ggui.State(""), AddErr: ggui.State(""), AddBusy: ggui.State(false),
		MergeOpen: ggui.State(false), MergeQuery: ggui.State(""),
		SettingsOpen: ggui.State(false),
		Draft:        ggui.State(project{}).WithEqual(deepEqual[project]),
		Import:       newImportAsk(),
		Clone:        newCloneAsk(),
	}
}

// projectMenu is a project section's menu entries.
func projectMenu(m *model, g sessionGroup, name string) []ui.MenuEntry {
	own := g.Def != nil
	items := []ui.MenuEntry{
		ui.MenuItem(T("Project settings…"), func(ggui.UI) { m.openProjectSettings(g) }),
		ui.MenuItem(T("Rename project…"), func(ggui.UI) { m.askProjectName(g) }),
		ui.MenuItem(T("Add folder…"), func(ggui.UI) { m.askAddFolder(g) }),
		ui.MenuItem(T("Merge into another project…"), func(ggui.UI) { m.askMerge(g) }),
	}
	if own && len(g.Def.Roots) > 1 {
		items = append(items, ui.MenuSeparator())
		for i, r := range g.Def.Roots {
			items = append(items, ui.MenuItem(Tf("Take %s out of the project", r.label()), func(ggui.UI) { m.removeRoot(g, i) }))
		}
	}
	if own {
		items = append(items, ui.MenuItem(T("Ungroup folders"), func(ggui.UI) { m.ungroup(g) }))
	}
	// A section with no sessions, in any space, has nothing to bring it
	// back once it leaves, so its menu can drop it. One that waits to move
	// out of it still works there.
	if _, leaving := m.movers([]sessionGroup{g}); len(g.Sessions) == 0 && g.Elsewhere == 0 && !leaving {
		items = append(items, ui.MenuItem(T("Remove from sidebar"), func(ggui.UI) { m.removeSection(g) }))
	}
	return append(items, projectSpaceItems(m, g, name)...)
}

// startItems are the folders a section can start a session in, each on
// its node, for its heading's chevron: a project's by root, a
// repository's clones by node. A folder on a node that is not reachable
// is offered still, and says so.
func startItems(m *model, g sessionGroup, nodes []*protocol.Node) []ui.MenuEntry {
	var items []ui.MenuEntry
	add := func(label string, at fileRoot) {
		if n, up := nodeIn(nodes, at.Node); !up || !reachable(n) {
			label = Tf("%s (not reachable)", label)
		}
		items = append(items, ui.MenuItem(label, func(ggui.UI) { m.openNew(at.Node, at.Path) }).Checked(at.Node == g.NodeID && at.Path == g.Project))
	}
	if g.Def == nil {
		for _, r := range g.Roots {
			add(Tf("On %s, in %s", nodeName(nodes, r.Node), tail(r.Path, 2)), r)
		}
		return items
	}
	for _, r := range g.Def.Roots {
		for _, l := range r.Locations {
			add(Tf("%s on %s", r.label(), nodeName(nodes, l.Node)), l)
		}
	}
	return items
}

// Spaces ----------------------------------------------------------------------

// A section is in one space: the first that it was moved to, else the
// first holding an owner of its repositories, as a new project is placed,
// else the default space. The space of every session shows every one.

// sectionReason is why a section is in the space it is.
type sectionReason = shared.Reason

const (
	byDefault    = shared.ByDefault // no other space places it
	byProject    = shared.ByProject // it was moved there
	shownByOwner = shared.ByOwner   // an owner of its repositories is the space's
)

// placement is how the spaces place sections and sessions.
func (p spaceSet) placement() shared.Placement {
	out := shared.Placement{Default: p.Default, Spaces: make([]shared.SpacePlaces, len(p.Spaces))}
	for i, sp := range p.Spaces {
		out.Spaces[i] = shared.SpacePlaces{ID: sp.ID, Owners: sp.Owners, Projects: sp.Projects, Hidden: sp.Hidden, Sessions: sp.Sessions}
	}
	return out
}

// defaultSpace is the index of the space a section goes to that nothing
// else places: the one chosen, else the first; allSpace with none.
func (p spaceSet) defaultSpace() int { return p.placement().Fallback() + 1 }

// placeOf is the index of the space the section of ID key, whose
// repositories owners hold, is in, and why.
func (p spaceSet) placeOf(key string, owners []string) (int, sectionReason) {
	i, why := p.placement().Section(key, owners)
	return i + 1, why
}

// showsGroup reports whether space i shows section g: the space of every
// session shows every one, the others those in them or listed there.
func (p spaceSet) showsGroup(i int, g sessionGroup) bool {
	sp, ok := p.spaceOf(i)
	if !ok {
		return true
	}
	if g.KeptIn != "" {
		return sp.ID == g.KeptIn
	}
	at, _ := p.placeOf(g.Key, groupOwners(g))
	return at == i
}

// placeSections moves the sections of IDs keys into the space of ID to,
// out of any other, whatever their owners say.
func placeSections(spaces []space, to string, keys ...string) []space {
	for i := range spaces {
		sp := &spaces[i]
		sp.Projects = slices.DeleteFunc(slices.Clone(sp.Projects), func(id string) bool { return slices.Contains(keys, id) })
		sp.Hidden = slices.DeleteFunc(slices.Clone(sp.Hidden), func(id string) bool { return slices.Contains(keys, id) })
		if sp.ID == to {
			sp.Projects = append(sp.Projects, keys...)
		}
	}
	return spaces
}

// moveToSpace moves the sections of IDs keys into the space of ID to.
func (m *model) moveToSpace(to string, keys ...string) { m.moveTo(to, keys, nil) }

// moveGroupsTo moves what groups, called name together, list to space i, an
// index into the spaces after the first, with a notice that names where it
// went and offers to put it back.
func (m *model) moveGroupsTo(i int, name string, groups ...sessionGroup) {
	if spaces := signal.Peek(m.Spaces).Spaces; i >= 0 && i < len(spaces) {
		sections, sessions := contents(groups)
		m.moveWithUndo(spaces[i].ID, name, sections, sessions)
	}
}

// moveSections is moveGroupsTo for the sections of IDs keys, and the space
// of ID to.
func (m *model) moveSections(to, name string, keys ...string) { m.moveWithUndo(to, name, keys, nil) }

func (m *model) moveWithUndo(to, name string, sections []string, sessions []*protocol.SessionInfo) {
	before := signal.Peek(m.Spaces).Spaces
	i := spaceIndex(before, to)
	if i < 0 {
		return
	}
	type change struct{ was, is folderMove }
	ahead := map[*folderMove]change{} // where sessions on the move were to go, and now are
	for _, mv := range signal.Peek(m.sessions.Moves) {
		if mv = mv.shown(); mv != nil {
			ahead[mv] = change{was: *mv}
		}
	}
	m.moveTo(to, sections, sessions)
	for mv, c := range ahead {
		c.is = *mv
		ahead[mv] = c
	}
	// One put elsewhere since stays there.
	same := func(a, b *folderMove) bool { return a.space == b.space && a.section == b.section && a.from == b.from }
	putBack := m.undoMove(before, sections)
	undo := func() {
		for mv, c := range ahead {
			if cur, was := m.moveOf(mv.id), c.was; cur.shown() == mv && same(mv, &c.is) {
				mv.space, mv.section, mv.owners, mv.from = was.space, was.section, was.owners, was.from
				m.setMove(cur.id, cur)
			}
		}
		putBack()
	}
	m.toaster.Push(ui.Toast(Tf("Moved %s to %s", name, spaceLabel(before[i], i+1)), "").Action(T("Undo"), signal.Action(undo)))
}

// undoMove undoes the move that made of the spaces before those there are:
// it puts the sections of IDs sections back where they were, and the
// sessions it moved, but for those moved again since.
func (m *model) undoMove(before []space, sections []string) func() {
	after := signal.Peek(m.Spaces).Spaces
	return func() {
		m.movingTabs(m.sessions.peekList(), func() {
			m.updateSpaces(func(spaces []space) []space {
				return restoreSessions(restoreSections(spaces, before, sections), before, after)
			})
		})
	}
}

// restoreSections puts the sections of IDs keys where before had them,
// leaving the rest of spaces as it is now.
func restoreSections(spaces, before []space, keys []string) []space {
	moved := func(id string) bool { return slices.Contains(keys, id) }
	for i := range spaces {
		sp := &spaces[i]
		sp.Projects = slices.DeleteFunc(sp.Projects, moved)
		k := spaceIndex(before, sp.ID)
		if k < 0 {
			continue
		}
		for _, id := range before[k].Projects {
			if moved(id) {
				sp.Projects = append(sp.Projects, id)
			}
		}
		for _, id := range before[k].Hidden {
			if moved(id) && !slices.Contains(sp.Hidden, id) {
				sp.Hidden = append(sp.Hidden, id)
			}
		}
	}
	return spaces
}

// spaceLabel is how a space at index i is named: its name, else its place.
func spaceLabel(sp space, i int) string { return cmp.Or(sp.Name, Tf("Space %d", i)) }

// moveItems are a menu's entries moving groups to each space, the one they
// are in checked: groups, from a project's menu, or an owner's.
func moveItems(m *model, name string, groups ...sessionGroup) []ui.MenuEntry {
	set := m.spacesNow()
	var items []ui.MenuEntry
	for i, sp := range set.Spaces {
		in := len(groups) > 0 && !slices.ContainsFunc(groups, func(g sessionGroup) bool { return !set.showsGroup(i+1, g) })
		items = append(items, ui.MenuItem(spaceLabel(sp, i+1), func(ggui.UI) { m.moveGroupsTo(i, name, groups...) }).
			Leading(spaceMark(sp)).Checked(in))
	}
	return items
}

// projectSpaceItems are a project section's menu entries for the spaces:
// moving it to another, and a new space of it.
func projectSpaceItems(m *model, g sessionGroup, name string) []ui.MenuEntry {
	items := []ui.MenuEntry{ui.MenuSeparator()}
	if to := moveItems(m, name, g); len(to) > 0 {
		items = append(items, ui.Submenu(T("Move to space"), to...))
	}
	return append(items, ui.MenuItem(T("New space with this project"), func(ggui.UI) { m.newSpaceOf(name, nil, g) }))
}

// projectLabel is how a space's settings name a section it holds by ID:
// its project's name, else its repository's or folder's.
func projectLabel(defs []project, id string) string {
	if i := projectByID(defs, id); i >= 0 {
		p := defs[i]
		if p.Name != "" {
			return p.Name
		}
		if len(p.Roots) > 0 {
			return p.Roots[0].label()
		}
	}
	id = strings.TrimPrefix(id, freePrefix)
	if remote, ok := strings.CutPrefix(id, "repo:"); ok {
		return projectName(remote)
	}
	_, path := splitKey(id)
	return projectName(path)
}

// Dialogs ---------------------------------------------------------------------

// askProjectName opens the dialog naming section g.
func (m *model) askProjectName(g sessionGroup) {
	a := m.Proj
	a.section = g
	signal.Set(a.Name, groupName(g))
	signal.Set(a.NameErr, "")
	signal.Set(a.NameOpen, true)
}

func (m *model) submitProjectName() {
	a := m.Proj
	g := a.section
	name := strings.TrimSpace(signal.Peek(a.Name))
	if g.Name == "" && name == groupName(g) {
		name = "" // as it was
	}
	m.renameProject(g, name)
	signal.Set(a.NameOpen, false)
}

// trimFolderPath strips surrounding whitespace and trailing path separators
// while preserving POSIX root ("/") and Windows drive roots ("C:\", "C:/").
func trimFolderPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	trimmed := strings.TrimRight(s, `/\`)
	if trimmed == "" {
		if strings.TrimLeft(s, "/") == "" {
			return "/"
		}
		return ""
	}
	if len(trimmed) == 2 && trimmed[1] == ':' && len(s) >= 3 && (s[2] == '\\' || s[2] == '/') {
		return s[:3]
	}
	return trimmed
}

// askAddFolder opens the dialog adding a folder to section g, on the node
// it starts in.
func (m *model) askAddFolder(g sessionGroup) {
	a := m.Proj
	a.addGen++
	a.addSession++
	signal.Set(a.AddBusy, false)
	a.section = g
	a.addSpaceID = ""
	signal.Set(a.AddOwner, "")
	signal.Set(a.AddStandalone, false)
	signal.Set(a.AddNode, cmp.Or(g.NodeID, m.sessions.selfID()))
	signal.Set(a.AddPath, "")
	signal.Set(a.AddErr, "")
	signal.Set(a.AddOpen, true)
}

// openAddProjectFolder opens the Add folder dialog to add a standalone folder
// on this machine or a remote/SSH host to the sidebar (and into spaceID when set).
func (m *model) openAddProjectFolder(spaceID string) {
	a := m.Proj
	a.addGen++
	a.addSession++
	signal.Set(a.AddBusy, false)
	a.section = sessionGroup{}
	a.addSpaceID = spaceID
	signal.Set(a.AddOwner, m.dialogOwnerForSpace(spaceID))
	signal.Set(a.AddStandalone, true)
	node := m.sessions.selfID()
	if filtered := signal.Peek(m.Prefs).ProjectMachine; filtered != "" {
		if n, ok := nodeIn(m.sessions.peekNodes(), filtered); ok && reachable(n) {
			node = filtered
		} else if _, ok := m.sshHostFor(filtered); ok {
			node = filtered
		}
	}
	signal.Set(a.AddNode, node)
	if h, ok := m.sshHostFor(node); ok && h.DefaultDir != "" {
		signal.Set(a.AddPath, h.DefaultDir)
	} else {
		signal.Set(a.AddPath, "")
	}
	signal.Set(a.AddErr, "")
	signal.Set(a.AddOpen, true)
}

// cancelAddFolder closes the Add folder dialog and invalidates any in-flight
// remote path resolution.
func (m *model) cancelAddFolder() {
	a := m.Proj
	a.addGen++
	a.addSession++
	signal.Set(a.AddBusy, false)
	signal.Set(a.AddOpen, false)
}

func (m *model) submitAddFolder() {
	a := m.Proj
	if signal.Peek(a.AddBusy) {
		return
	}
	signal.Set(a.AddErr, "")
	node := signal.Peek(a.AddNode)
	if addFolderDeletedSSHNode(m.sessions.peekNodes(), signal.Peek(m.settings.SSHHosts), node) {
		node = addFolderSelfNodeID(m.sessions.peekConn(), m.sessions.peekNodes())
		signal.Set(a.AddNode, node)
	}
	standalone := signal.Peek(a.AddStandalone)
	spaceID := a.addSpaceID
	section := a.section

	dir := trimFolderPath(signal.Peek(a.AddPath))
	if dir == "" {
		signal.Set(a.AddErr, T("Choose a folder, by its whole path."))
		return
	}
	if m.onThisMachine(node) {
		dir = trimFolderPath(fsutil.ExpandHome(dir))
	}

	a.addGen++
	gen := a.addGen

	finish := func(resolved string) {
		resolved = trimFolderPath(resolved)
		if resolved == "" {
			signal.Set(a.AddErr, T("Choose a folder, by its whole path."))
			return
		}
		if standalone {
			m.keepProjectFolder(node, resolved, spaceID)
			a.addSession++
			signal.Set(a.AddOpen, false)
			return
		}
		for _, r := range section.Roots {
			if r.Node == node && pathscope.Within(resolved, r.Path) {
				signal.Set(a.AddErr, Tf("%s is in the project already.", projectName(resolved)))
				return
			}
		}
		m.addFolder(section, node, resolved)
		a.addSession++
		signal.Set(a.AddOpen, false)
	}
	if !isAbsPath(dir) {
		if !m.onThisMachine(node) && m.post != nil {
			if err := m.canTransfer(node); err != nil {
				signal.Set(a.AddErr, nodeErr(err))
				return
			}
			resolvePath := homeRelativePath(dir)
			signal.Set(a.AddBusy, true)
			m.resolveHome(node, resolvePath, func(resolved string) {
				if a.addGen != gen || !signal.Peek(a.AddOpen) {
					return
				}
				signal.Set(a.AddBusy, false)
				finish(resolved)
			}, func(why string) {
				if a.addGen != gen || !signal.Peek(a.AddOpen) {
					return
				}
				signal.Set(a.AddBusy, false)
				signal.Set(a.AddErr, why)
			})
			return
		}
		signal.Set(a.AddErr, T("Choose a folder, by its whole path."))
		return
	}
	finish(dir)
}

// sections are every project section there is, whatever space shows it.
func (m *model) sections() []sessionGroup {
	l := signal.Peek(m.Spaces)
	return groupProjects(m.sessions.peekList(), m.sessions.peekNodes(), signal.Peek(m.Prefs).Projects, l.Projects, l.Names)
}

// askMerge opens the picker of the section to merge section g into.
func (m *model) askMerge(g sessionGroup) {
	a := m.Proj
	a.section = g
	a.targets = slices.DeleteFunc(m.sections(), func(o sessionGroup) bool { return o.Key == g.Key })
	signal.Set(a.MergeQuery, "")
	if a.merge != nil {
		a.merge.refresh()
	}
	signal.Set(a.MergeOpen, true)
}

// mergeRows are the sections the one asked about can merge into, every
// one but itself, whatever space shows them, matching what is typed.
func (m *model) mergeRows(q string) []pickRow {
	from := m.Proj.section
	nodes := m.sessions.peekNodes()
	q = strings.ToLower(strings.TrimSpace(q))
	var rows []pickRow
	for _, g := range m.Proj.targets {
		name := groupName(g)
		if q != "" && !strings.Contains(strings.ToLower(name), q) {
			continue
		}
		detail := nodeName(nodes, g.NodeID) + " · " + prettyPath(g.Project)
		if g.multiRoot() {
			detail = Tf("%d folders", g.rootCount())
		}
		rows = append(rows, pickRow{Label: name, Detail: detail, Icon: icon("folder").Size(15), Run: func() { m.confirmMerge(from, g) }})
	}
	return rows
}

// confirmMerge says what merging from into into makes, and does it once
// agreed.
func (m *model) confirmMerge(from, into sessionGroup) {
	folders := into.rootCount() + from.rootCount()
	sessions := len(from.Sessions) + len(into.Sessions)
	m.askConfirm(confirmation{
		Title:  Tf("Merge %s into %s?", groupName(from), groupName(into)),
		Body:   Tf("%s then holds %d folders and %d sessions, in one section of the sidebar. Its sessions say which folder they are in, and its agents on one node see and message each other as one project's. Its menu takes a folder out again.", groupName(into), folders, sessions),
		Action: T("Merge"), Safe: true,
		Run: func() { m.mergeProjects(from, into) },
	})
}

// projectDialogs are the project dialogs, over the window.
func projectDialogs(m *model) ggui.Widget {
	a := m.Proj
	a.merge = newPicker(a.MergeOpen, a.MergeQuery, m.mergeRows)
	a.merge.Placeholder = T("Merge into…")
	a.merge.Name = T("Projects")
	a.merge.Empty = T("No other projects")
	a.merge.Action = T("Merge")
	name := nameDialog(nameAsk{
		Open: a.NameOpen, Text: a.Name, Err: a.NameErr,
		Title: T("Rename project"), Field: T("Project name"), Action: T("Rename"),
		Placeholder: T("Its folder's name"), Submit: m.submitProjectName,
	})
	return widget.Stack(name, addFolderDialog(m), a.merge.dialog(), projectSettingsDialog(m), importProjectsDialog(m), cloneProjectDialog(m))
}

func addFolderSelfNodeID(conn connState, nodes []*protocol.Node) string {
	if id := conn.Self.GetId(); id != "" {
		return id
	}
	for _, n := range nodes {
		if n.GetSource() == "self" {
			return n.GetId()
		}
	}
	return ""
}

func addFolderDeletedSSHNode(nodes []*protocol.Node, sshHosts []config.SSHHost, id string) bool {
	if !config.IsSSHNodeID(id) {
		return false
	}
	for _, h := range sshHosts {
		if h.NodeID() == id {
			return false
		}
	}
	if n, ok := nodeIn(nodes, id); ok && reachable(n) {
		return false
	}
	return true
}

// addFolderNodeOptions returns reachable nodes plus all configured SSH hosts
// (even while connecting or offline) and their current formatted labels. A
// deleted SSH host is omitted rather than kept selectable.
func addFolderNodeOptions(nodes []*protocol.Node, sshHosts []config.SSHHost, conn connState, cur string) ([]string, map[string]string) {
	ids := make([]string, 0, len(nodes)+len(sshHosts)+1)
	seen := make(map[string]bool, len(nodes)+len(sshHosts)+1)
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for _, n := range nodes {
		if reachable(n) {
			add(n.GetId())
		}
	}
	for _, h := range sshHosts {
		add(h.NodeID())
	}
	if cur != "" && !seen[cur] {
		if config.IsSSHNodeID(cur) {
			add(addFolderSelfNodeID(conn, nodes))
		} else {
			add(cur)
		}
	}
	labels := make(map[string]string, len(ids))
	for _, id := range ids {
		labels[id] = addFolderNodeLabel(nodes, sshHosts, id)
	}
	return ids, labels
}

func addFolderNodeLabel(nodes []*protocol.Node, sshHosts []config.SSHHost, id string) string {
	for _, h := range sshHosts {
		if h.NodeID() != id {
			continue
		}
		name := h.DisplayName()
		if h.Disabled {
			return Tf("%s (SSH · %s)", name, T("disconnected"))
		}
		if n, ok := nodeIn(nodes, id); ok {
			if reachable(n) {
				return Tf("%s (SSH)", name)
			}
			if n.GetLink() == protocol.LinkLinking {
				return Tf("%s (SSH · %s)", name, T("connecting…"))
			}
		}
		return Tf("%s (SSH · %s)", name, T("offline"))
	}
	if n, ok := nodeIn(nodes, id); ok {
		name := nodeName(nodes, id)
		switch {
		case n.GetSource() == "self":
			if len(nodes) > 1 || len(sshHosts) > 0 {
				return Tf("%s (Local)", name)
			}
			return name
		case n.GetSource() == "ssh":
			if reachable(n) {
				return Tf("%s (SSH)", name)
			}
		default:
			return name
		}
	}
	return nodeName(nodes, id)
}

// addFolderDialog renders the Add folder modal over the main window.
func addFolderDialog(m *model) ggui.Widget {
	return addFolderDialogFor(m, "")
}

// addFolderDialogFor renders the Add folder modal only in the window matching
// owner ("" for the main window, or sw.spaceID for a Space window).
func addFolderDialogFor(m *model, owner string) ggui.Widget {
	a := m.Proj
	open := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(a.AddOpen) && read.Get(a.AddOwner) == owner
	}, func(turn ggui.UI, v bool) {
		if !v && turn.Peek(a.AddOwner) == owner {
			m.cancelAddFolder()
		}
	})
	was := false
	signal.Watch(open, func(on bool) {
		if was && !on && signal.Peek(a.AddOwner) == owner && !signal.Peek(a.AddOpen) {
			a.addGen++
			signal.Set(a.AddBusy, false)
		}
		was = on
	})
	return ggui.If(open, func() ggui.Widget {
		return ggui.View(a.AddStandalone, func(standalone bool) ggui.Widget {
			title := T("Add a folder to the project")
			if standalone {
				title = T("Add folder")
			}
			return surface.Present(open, ui.Dialog(title, skin.ScrollControls(addFolderForm(m))).Width(520))
		})
	})
}

// addFolderForm asks for a folder to add to the sidebar or to a project: the
// node (local, mesh peer, or SSH host — with quick SSH host setup) and its
// path, browsed in this machine's folder dialog or, on another node, in mako's.
func addFolderForm(m *model) ggui.Widget {
	a := m.Proj
	deletedCur := ggui.Derived(func(read ggui.Read) bool {
		return addFolderDeletedSSHNode(m.sessions.nodes(), read.Get(m.settings.SSHHosts), read.Get(a.AddNode))
	})
	signal.Watch(deletedCur, func(deleted bool) {
		if !deleted {
			return
		}
		self := addFolderSelfNodeID(m.sessions.peekConn(), m.sessions.peekNodes())
		if signal.Peek(a.AddNode) != self {
			signal.Set(a.AddNode, self)
			signal.Set(a.AddPath, "")
			signal.Set(a.AddErr, "")
		}
	})
	effectiveNode := ggui.Derived(func(read ggui.Read) string {
		cur := read.Get(a.AddNode)
		if addFolderDeletedSSHNode(m.sessions.nodes(), read.Get(m.settings.SSHHosts), cur) {
			return addFolderSelfNodeID(m.sessions.conn(), m.sessions.nodes())
		}
		return cur
	})
	nodeBind := signal.Bind(signal.Getter(effectiveNode), func(id string) {
		if id == signal.Peek(a.AddNode) {
			return
		}
		signal.Set(a.AddNode, id)
		signal.Set(a.AddErr, "")
		if h, ok := m.sshHostFor(id); ok && h.DefaultDir != "" {
			signal.Set(a.AddPath, h.DefaultDir)
		} else {
			signal.Set(a.AddPath, "")
		}
	})
	// Key the Select by the full (id, label) sequence so link transitions and
	// SSH host renames rebuild the popup items immediately, while plain
	// selection changes leave the widget and its focus untouched.
	nodeSelectSig := ggui.Derived(func(read ggui.Read) string {
		ids, labels := addFolderNodeOptions(m.sessions.nodes(), read.Get(m.settings.SSHHosts), m.sessions.conn(), read.Get(effectiveNode))
		var b strings.Builder
		for i, id := range ids {
			if i > 0 {
				b.WriteByte('\x01')
			}
			b.WriteString(id)
			b.WriteByte('\x00')
			b.WriteString(labels[id])
		}
		return b.String()
	})
	nodeSelect := ggui.Remount(nodeSelectSig, func(ggui.Build, string) ggui.Widget {
		ids, labels := addFolderNodeOptions(
			m.sessions.peekNodes(),
			signal.Peek(m.settings.SSHHosts),
			m.sessions.peekConn(),
			signal.Peek(effectiveNode),
		)
		return ui.Select(nodeBind).Options(ids).Format(func(id string) string {
			if l, ok := labels[id]; ok {
				return l
			}
			return addFolderNodeLabel(m.sessions.peekNodes(), signal.Peek(m.settings.SSHHosts), id)
		}).BindDisabled(a.AddBusy).Name(T("Node"))
	})
	browse := browseButton(a.AddPath, func(d platform.Dialogs) (string, error) {
		return d.PickFolder(platform.FileDialog{Title: T("Add folder"), Directory: signal.Peek(a.AddPath)})
	}).BindDisabled(a.AddBusy)
	browseRemoteDisabled := ggui.Derived(func(read ggui.Read) bool {
		if read.Get(a.AddBusy) {
			return true
		}
		node := read.Get(effectiveNode)
		nodes := m.sessions.nodes()
		for _, h := range read.Get(m.settings.SSHHosts) {
			if h.NodeID() == node {
				if h.Disabled {
					return true
				}
				live, ok := nodeIn(nodes, node)
				return !ok || !reachable(live)
			}
		}
		if config.IsSSHNodeID(node) {
			live, ok := nodeIn(nodes, node)
			return !ok || !reachable(live)
		}
		if live, ok := nodeIn(nodes, node); ok && !reachable(live) {
			return true
		}
		return false
	})
	childModal := func() (owner string, hide, restore func(), sameSession func() bool) {
		owner = signal.Peek(a.AddOwner)
		session := a.addSession
		sameSession = func() bool {
			return a.addSession == session && signal.Peek(a.AddOwner) == owner
		}
		hide = func() { signal.Set(a.AddOpen, false) }
		restore = func() {
			if sameSession() {
				signal.Set(a.AddOpen, true)
			}
		}
		return owner, hide, restore, sameSession
	}
	browseRemote := ui.Button(T("Browse…"), func(turn ggui.UI) {
		if turn.Peek(browseRemoteDisabled) {
			return
		}
		owner, hide, restore, sameSession := childModal()
		m.pickFolderOver(owner, hide, restore, turn.Peek(effectiveNode), turn.Peek(a.AddPath), func(why string) {
			if sameSession() {
				signal.Set(a.AddErr, why)
			}
		}, func(dir string) {
			if sameSession() && dir != "" {
				signal.Set(a.AddPath, dir)
			}
		})
	}).Outline().BindDisabled(browseRemoteDisabled)
	addSSHBtn := ui.ButtonWith(
		widget.Row(icon("server").Size(14), widget.Text(T("Add SSH host…")).Size(12.5).NoWrap()).Gap(6).Align(widget.AlignCenter),
		func(ggui.UI) {
			owner, hide, restore, sameSession := childModal()
			m.openAddSSHHostOverIn(owner, hide, restore, func(nodeID string) {
				if !sameSession() {
					return
				}
				signal.Set(a.AddNode, nodeID)
				signal.Set(a.AddErr, "")
				if h, ok := m.sshHostFor(nodeID); ok && h.DefaultDir != "" {
					signal.Set(a.AddPath, h.DefaultDir)
				} else {
					signal.Set(a.AddPath, "")
				}
			})
		},
	).Outline().BindDisabled(a.AddBusy).Name(T("Add SSH host…"))
	editSSHBtn := ggui.Reactive(func() ggui.Widget {
		node := signal.Get(effectiveNode)
		for _, h := range signal.Get(m.settings.SSHHosts) {
			if h.NodeID() == node {
				host := h
				btn := ui.ButtonWith(icon("pencil"), func(ggui.UI) {
					owner, hide, restore, sameSession := childModal()
					m.openEditSSHHostOverIn(owner, hide, restore, host, func(nodeID string) {
						if !sameSession() {
							return
						}
						signal.Set(a.AddNode, nodeID)
						if updated, ok := m.sshHostFor(nodeID); ok && updated.DefaultDir != "" && strings.TrimSpace(signal.Peek(a.AddPath)) == "" {
							signal.Set(a.AddPath, updated.DefaultDir)
						}
					})
				}).Ghost().Pad(6).Radius(6).BindDisabled(a.AddBusy).Name(T("Edit SSH host"))
				return ui.Tooltip(btn, T("Edit SSH host"))
			}
		}
		return widget.EmptyBox()
	})
	sshStatusRow := ggui.Reactive(func() ggui.Widget {
		node := signal.Get(effectiveNode)
		var host config.SSHHost
		found := false
		for _, h := range signal.Get(m.settings.SSHHosts) {
			if h.NodeID() == node {
				host = h
				found = true
				break
			}
		}
		if !found {
			return widget.EmptyBox()
		}
		live, hasLive := nodeIn(m.sessions.nodes(), node)
		if !host.Disabled && hasLive && reachable(live) {
			return widget.EmptyBox()
		}
		var msg string
		var action ggui.Widget
		switch {
		case host.Disabled:
			msg = T("This SSH host is disconnected.")
			action = ui.Button(T("Connect"), func(ggui.UI) { m.setSSHHostDisabled(host.ID, false) }).Outline().BindDisabled(a.AddBusy)
		case hasLive && live.GetLink() == protocol.LinkLinking:
			msg = T("Connecting to this SSH host…")
		default:
			msg = T("This SSH host is offline.")
			if hasLive {
				n := live
				action = ui.Button(T("Retry"), func(ggui.UI) { m.relink(n) }).Outline().BindDisabled(a.AddBusy)
			}
		}
		parts := []ggui.Widget{widget.Expanded(muted(widget.Text(msg).Size(12)))}
		if action != nil {
			parts = append(parts, action)
		}
		return widget.Row(parts...).Gap(8).Align(widget.AlignCenter)
	})
	local := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(effectiveNode) == addFolderSelfNodeID(m.sessions.conn(), m.sessions.nodes())
	})
	hasErr := ggui.Map(a.AddErr, func(s string) bool { return s != "" })
	intro := ggui.View(a.AddStandalone, func(standalone bool) ggui.Widget {
		if standalone {
			return muted(widget.Text(T("Add a folder on this machine or a remote node to the sidebar.")).Size(12))
		}
		return muted(widget.Text(T("The folder becomes one of the project's: its sessions show in the project's section, marked with the folder's name. A repository's clones on other nodes join it as they show up.")).Size(12))
	})
	submitBtn := ui.ButtonWith(ggui.View(a.AddBusy, func(busy bool) ggui.Widget {
		return widget.Text(pick(busy, T("Adding…"), T("Add folder"))).Size(13).NoWrap()
	}), signal.Action(m.submitAddFolder)).BindDisabled(a.AddBusy).Name(T("Add folder"))
	return widget.Column(
		intro,
		ui.Field(T("Node"), widget.Column(
			widget.Row(
				widget.Expanded(nodeSelect),
				editSSHBtn,
				addSSHBtn,
			).Gap(8).Align(widget.AlignCenter),
			sshStatusRow,
		).Gap(6).Stretch()),
		ui.Field(T("Folder"), widget.Row(
			widget.Expanded(ui.TextField(a.AddPath).Placeholder(T("Its whole path")).Name(T("Folder")).BindDisabled(a.AddBusy).OnSubmit(func(string) { m.submitAddFolder() })),
			ggui.If(local, func() ggui.Widget { return browse }).Else(func() ggui.Widget { return browseRemote }),
		).Gap(8)),
		ggui.If(hasErr, func() ggui.Widget { return widget.TextOf(a.AddErr).Size(12).Color(skin.DotDown) }),
		widget.Row(
			ui.Button(T("Cancel"), signal.Action(m.cancelAddFolder)).Outline(),
			submitBtn,
		).Gap(8).Justify(widget.JustifyEnd),
	).Gap(16).Stretch()
}

// Settings --------------------------------------------------------------------

// openProjectSettings opens the settings of section g, on a copy of it.
func (m *model) openProjectSettings(g sessionGroup) {
	a := m.Proj
	a.section = g
	signal.Set(a.Draft, asProject(g))
	signal.Set(a.SettingsOpen, true)
}

// saveProjectSettings keeps the draft: a section the sidebar grouped
// itself whose folders and ways the draft left as they were keeps
// grouping so, named as the draft says.
func (m *model) saveProjectSettings() {
	a := m.Proj
	g, p := a.section, signal.Peek(a.Draft)
	signal.Set(a.SettingsOpen, false)
	p.Name = strings.TrimSpace(p.Name)
	if g.Def == nil {
		was := asProject(g)
		was.Name = p.Name
		if deepEqual(was, p) {
			m.renameProject(g, p.Name) // as it was, but for its name
			return
		}
	}
	m.saveProject(Tf("Saved %s", cmp.Or(p.Name, groupName(g))), g, p)
}

// draftField binds a field of the draft.
func draftField[T any](a *projectAsk, field func(*project) *T) ggui.Binding[T] {
	return ggui.Bind(func(read ggui.Read) T { p := read.Get(a.Draft); return *field(&p) }, func(turn ggui.UI, v T) {
		turn.Update(a.Draft, func(p project) project { p = p.clone(); *field(&p) = v; return p })
	})
}

// projectSettingsDialog edits a project: its name, its folders, which
// starts sessions by default, and whether new clones join it and its
// agents are given its other folders.
func projectSettingsDialog(m *model) ggui.Widget {
	a := m.Proj
	// The folders' rows are made again as folders come, go or move, not
	// as a label is typed, which would take the field's focus.
	shape := ggui.Map(a.Draft, func(p project) string {
		ids := make([]string, len(p.Roots))
		for i, r := range p.Roots {
			ids[i] = r.Remote + "\x00" + fmt.Sprint(r.Locations)
		}
		return strings.Join(ids, "\x01")
	})
	folders := ggui.View(shape, func(string) ggui.Widget {
		p := signal.Peek(a.Draft)
		nodes := m.sessions.peekNodes()
		var rows []ggui.Widget
		for i, r := range p.Roots {
			rows = append(rows, rootSettingsRow(a, i, r, len(p.Roots), nodes))
		}
		return card(rows...)
	})
	join := ggui.Bind(func(read ggui.Read) bool { return !read.Get(a.Draft).NoJoin }, func(turn ggui.UI, on bool) {
		turn.Update(a.Draft, func(p project) project { p = p.clone(); p.NoJoin = !on; return p })
	})
	give := draftField(a, func(p *project) *bool { return &p.GiveDirs })
	form := widget.Column(
		ui.Field(T("Name"), ui.TextField(draftField(a, func(p *project) *string { return &p.Name })).
			Placeholder(T("Its folder's name")).Name(T("Project name"))),
		section(T("Folders"), folders,
			muted(widget.Text(T("The first folder is where its plus starts a session. Agents in any of its folders on one node see and message each other as one project's.")).Size(12))),
		card(
			row(T("Connect new clones"), T("A clone of one of its repositories, on another node or in another folder, joins the project as it shows up."),
				ui.Switch(join, "").Name(T("Connect new clones"))),
			row(T("Give agents its other folders"), T("An agent that works in folders besides its own, as Claude Code and Codex do, starts with the project's other folders on its node. A running agent has them once it starts again."),
				ui.Switch(give, "").Name(T("Give agents its other folders"))),
		),
		widget.Row(
			ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(a.SettingsOpen, false) }).Outline(),
			ui.Button(T("Save"), signal.Action(m.saveProjectSettings)),
		).Gap(8).Justify(widget.JustifyEnd),
	).Gap(16).Stretch()
	return surface.Present(a.SettingsOpen, ui.Dialog(T("Project settings"), skin.ScrollControls(skin.Scroll(form))).Width(520))
}

// rootSettingsRow is one of the draft's folders: its label, where it is on
// each node, and buttons that make it the first and take it out.
func rootSettingsRow(a *projectAsk, i int, r projectRoot, n int, nodes []*protocol.Node) ggui.Widget {
	label := ggui.Bind(func(read ggui.Read) string {
		p := read.Get(a.Draft)
		if i < len(p.Roots) {
			return p.Roots[i].Label
		}
		return ""
	}, func(turn ggui.UI, v string) {
		turn.Update(a.Draft, func(p project) project {
			p = p.clone()
			if i < len(p.Roots) {
				p.Roots[i].Label = strings.TrimSpace(v)
			}
			return p
		})
	})
	where := make([]ggui.Widget, 0, len(r.Locations))
	for _, l := range r.Locations {
		where = append(where, muted(widget.Text(nodeName(nodes, l.Node)+" · "+prettyPath(l.Path)).Size(11.5).NoWrap().Ellipsis()))
	}
	if r.Remote != "" {
		where = append(where, widget.Text(r.Remote).Size(11).Color(skin.ExtraMuted).NoWrap().Ellipsis())
	}
	buttons := []ggui.Widget{}
	if i > 0 {
		buttons = append(buttons, iconButton("arrow-up", T("Start sessions here by default"), func() {
			signal.Update(a.Draft, func(p project) project {
				p = p.clone()
				root := p.Roots[i]
				p.Roots = append([]projectRoot{root}, slices.Delete(p.Roots, i, i+1)...)
				return p
			})
		}))
	}
	if n > 1 {
		buttons = append(buttons, iconButton("x", Tf("Take %s out of the project", r.label()), func() {
			signal.Update(a.Draft, func(p project) project {
				p = p.clone()
				p.Roots = slices.Delete(p.Roots, i, i+1)
				return p
			})
		}))
	}
	field := ui.TextField(label).Placeholder(r.folderName()).Name(T("Folder label"))
	return widget.Box(widget.Row(
		widget.Expanded(widget.Column(append([]ggui.Widget{field}, where...)...).Gap(4).Stretch()),
		widget.Row(buttons...).Gap(2),
	).Gap(8).Align(widget.AlignStart)).Pad(10, 14)
}

// Dragging --------------------------------------------------------------------

// projectDrag is a project section's heading, dragged onto another's to
// merge into it.
type projectDrag struct{ Key, Name string }

// projectDragged makes a project section's heading one to drag onto
// another's, which offers to merge it there: the merge is asked about as
// from the menu, and the heading dropped on says beforehand what it
// would do. A session dropped on it starts there again, as before.
func projectDragged(m *model, head ggui.Widget, g sessionGroup) ggui.Widget {
	over := ggui.State("")
	into := groupName(g)
	marked := ggui.View(over, func(from string) ggui.Widget {
		if from == "" {
			return head
		}
		hint := widget.Box(widget.Text(Tf("Drop to merge %s into %s", from, into)).Size(11.5).Color(skin.AccentBright).NoWrap().Ellipsis()).Pad(0, 8, 4, 8)
		return widget.Box(widget.Column(head, hint).Stretch()).Border(1.5, skin.AccentBright).Radius(7)
	})
	zone := widget.DropZone(marked, func(d widget.Dropped[projectDrag]) {
		signal.Set(over, "")
		if d.Value.Key == g.Key {
			return
		}
		groups := m.sections()
		if i := slices.IndexFunc(groups, func(o sessionGroup) bool { return o.Key == d.Value.Key }); i >= 0 {
			target := g
			if j := slices.IndexFunc(groups, func(o sessionGroup) bool { return o.Key == g.Key }); j >= 0 {
				target = groups[j]
			}
			m.confirmMerge(groups[i], target)
		}
	}).OnHover(func(on bool) {
		if !on {
			signal.Set(over, "")
		}
	})
	zone = zone.OnOver(func(d widget.Dropped[projectDrag]) {
		if d.Value.Key != g.Key {
			signal.Set(over, d.Value.Name)
		}
	})
	return widget.DragSource(zone, projectDrag{Key: g.Key, Name: into})
}

// reachableNodeIDs are the nodes a session can start on, or a folder be
// picked on: those this one reaches.
func reachableNodeIDs(m *model) ggui.Readable[[]string] {
	return ggui.Map(m.sessions.Nodes, func(nodes []*protocol.Node) []string {
		var ids []string
		for _, n := range nodes {
			if reachable(n) {
				ids = append(ids, n.GetId())
			}
		}
		return ids
	})
}
