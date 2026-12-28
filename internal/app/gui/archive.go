package gui

import (
	"maps"
	"slices"
	"sync"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The archive keeps chats and projects for later: they leave the sidebar's
// lists and their tabs close, but nothing of them ends or is deleted. It is
// pulled up over the sidebar's foot, see archivepull.go, or opened from the
// command palette, and lists what is archived under the space it is in. The
// search finds archived chats still.
//
// A project archived is hidden for as long as it lists no chat: one started
// in it, or taken out of the archive, brings it back.

// archived reports whether chat id is in the archive.
func (m *model) archived(id string) bool { return slices.Contains(signal.Peek(m.Spaces).Archived, id) }

// hideArchived leaves the archived chats out of groups, a space's, and with
// them the sections that show for nothing else: those archived, and those
// of another space. What it leaves out of a section counts as elsewhere.
func hideArchived(groups []sessionGroup, l spaceList) []sessionGroup {
	if len(l.Archived) == 0 && len(l.ArchivedProjects) == 0 {
		return groups
	}
	var hidden map[string]bool
	if len(l.Archived) > 0 {
		hidden = make(map[string]bool, len(l.Archived))
		for _, id := range l.Archived {
			hidden[id] = true
		}
	}
	var out []sessionGroup
	for idx, g := range groups {
		changed := false
		if len(hidden) > 0 && len(g.Sessions) > 0 {
			for si, s := range g.Sessions {
				if !hidden[s.GetId()] {
					continue
				}
				filtered := make([]*protocol.SessionInfo, si, len(g.Sessions)-1)
				copy(filtered, g.Sessions[:si])
				for _, rest := range g.Sessions[si+1:] {
					if !hidden[rest.GetId()] {
						filtered = append(filtered, rest)
					}
				}
				g.Elsewhere += len(g.Sessions) - len(filtered)
				g.Sessions = filtered
				changed = true
				break
			}
		}
		drop := len(g.Sessions) == 0 && (g.KeptIn != "" || slices.Contains(l.ArchivedProjects, scopeKey{Section: g.Key}))
		if !changed && !drop {
			if out != nil {
				out = append(out, g)
			}
			continue
		}
		if out == nil {
			out = make([]sessionGroup, idx, len(groups))
			copy(out, groups[:idx])
		}
		if !drop {
			out = append(out, g)
		}
	}
	if out == nil {
		return groups
	}
	return out
}

// rootArchived reports whether folder j of project g is among archived and
// lists no chat.
func rootArchived(archived []scopeKey, g sessionGroup, j int) bool {
	return slices.Contains(archived, scopeKey{Section: g.Key, Root: rootKey(g.Def.Roots[j])}) &&
		!slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool { at, ok := g.RootOf[s.GetId()]; return ok && at == j })
}

// shownRoots are the folders of project g its row shows with the projects
// filtered by machine, by index: all of them if none is on it, but those
// archived that list no chat.
func (m *model) shownRoots(g sessionGroup, machine string) []int {
	var on, all []int
	archived := m.spaces().ArchivedProjects
	for j, r := range g.Def.Roots {
		if rootArchived(archived, g, j) {
			continue
		}
		all = append(all, j)
		if rootHasMachine(g, j, r, machine) {
			on = append(on, j)
		}
	}
	if len(on) == 0 {
		return all
	}
	return on
}

// setArchived puts chats and projects in the archive, the latest last, or
// takes them out.
func (m *model) setArchived(on bool, ids []string, projects []scopeKey) {
	before := signal.Peek(m.Spaces)
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Archived = without(l.Archived, ids)
		l.ArchivedProjects = without(l.ArchivedProjects, projects)
		if on {
			l.Archived = append(l.Archived, ids...)
			l.ArchivedProjects = append(l.ArchivedProjects, projects...)
		}
		return l
	})
	m.leaveArchived(before)
}

// leaveArchived has what is picked in each space, in the Space windows too, be
// what the sidebar still shows of it, now that things not archived before are,
// here or in another window. A pick that before hid already stays: the chats
// that show a project archived earlier may not be known, as at a start or with
// their node away.
func (m *model) leaveArchived(before spaceList) {
	set := m.spacesNow()
	if !anyNew(set.Archived, before.Archived) && !anyNew(set.ArchivedProjects, before.ArchivedProjects) {
		return
	}
	shown := m.shownScopes(set)
	left := func(space string, k scopeKey) scopeKey {
		if shown(before, space, k) != k {
			return k
		}
		return shown(set.spaceList, space, k)
	}
	m.chrome.moveScopes(left)
	for _, sw := range m.layout.spaceWindows {
		if sw == nil {
			continue
		}
		k := signal.Peek(sw.scope)
		if to := left(sw.spaceID, k); to != k {
			m.noteSpaceWindowScope(sw, to)
		}
	}
}

// shownScope is scope k, picked in space, or the nearest to it that is not
// archived: its project, else every agent. One the space does not list is
// itself, as its sessions may not be known yet.
func (m *model) shownScope(space string, k scopeKey) scopeKey {
	p := m.spacesNow()
	return m.shownScopes(p)(p.spaceList, space, k)
}

// shownScopes is shownScope in the spaces p, with the archive of l. It groups
// the sessions once for however many scopes it is asked of, and not for one
// nothing archived can hide.
func (m *model) shownScopes(p spaceSet) func(l spaceList, space string, k scopeKey) scopeKey {
	sections := sync.OnceValues(func() (whereabouts, []sessionGroup) {
		all := m.sectionsNow(p.spaceList, m.sessions.peekList())
		return whereaboutsInState(p, all, m.sessions.subagentParents, true), all
	})
	return func(l spaceList, space string, k scopeKey) scopeKey {
		i, _, ok := spaceIndexInSet(p, space)
		if !ok || k.Section == "" || len(l.Archived) == 0 && len(l.ArchivedProjects) == 0 {
			return k
		}
		where, all := sections()
		at := slices.IndexFunc(all, func(g sessionGroup) bool { return !g.None && g.Key == k.Section })
		if at < 0 {
			return k
		}
		picked := where.groups(i, all[at:at+1])
		if len(picked) == 0 {
			return k
		}
		shown := hideArchived(picked, l)
		if len(shown) == 0 {
			return scopeKey{}
		}
		if g := shown[0]; g.Def != nil {
			if j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == k.Root }); j >= 0 && rootArchived(l.ArchivedProjects, g, j) {
				return scopeKey{Section: k.Section}
			}
		}
		return k
	}
}

// anyNew reports whether list has any that before has not. Most often they are
// the same, as every change of the workspace asks.
func anyNew[T comparable](list, before []T) bool {
	return !slices.Equal(list, before) && slices.ContainsFunc(list, func(v T) bool { return !slices.Contains(before, v) })
}

// without is a copy of list with none of drop in it.
func without[T comparable](list, drop []T) []T {
	return slices.DeleteFunc(slices.Clone(list), func(v T) bool { return slices.Contains(drop, v) })
}

// archive puts chats and projects, called name, in the archive and closes
// the chats' tabs, with a notice that offers to undo it. An older daemon would
// drop what is archived, and it would come back by itself.
func (m *model) archive(name string, ids []string, projects []scopeKey) {
	if rev := m.sessions.peekConn().Self.GetRevision(); rev > 0 && rev < protocol.RevisionArchive {
		m.toast(ui.Toast(T("Could not archive"), T("Restart the daemon with this version of mako to archive chats.")))
		return
	}
	shown, before := m.layout.peekActiveTab(), signal.Peek(m.Spaces).ArchivedProjects
	returned := m.returned(ids, projects)
	m.setArchived(false, nil, returned)
	m.setArchived(true, ids, projects)
	var panes []closedFrom
	for _, key := range append(slices.Collect(maps.Keys(m.ws.layouts)), m.ws.layoutKey) {
		for _, g := range m.peekLayoutForKey(key).groups() {
			panes = append(panes, closedFrom{key: key, group: g.ID, tabs: slices.Clone(g.Tabs), active: g.Active})
		}
		for _, id := range ids {
			m.closeTabInKey(key, id)
		}
	}
	m.toastRemoved(Tf("Archived %s", name), func() bool {
		l := signal.Peek(m.Spaces)
		// Only the chats not taken out meanwhile, whose tabs are the user's.
		chats := without(ids, without(ids, l.Archived))
		if len(chats) == 0 && len(without(projects, l.ArchivedProjects)) == len(projects) {
			return false
		}
		// Archived until then too, shown for a chat alone, they are again, but
		// for those taken out meanwhile, or whose project was.
		var again []scopeKey
		for _, k := range before {
			in := slices.Contains(l.ArchivedProjects, k)
			if slices.Contains(projects, k) && in || slices.Contains(returned, k) && !in && slices.Contains(l.ArchivedProjects, scopeKey{Section: k.Section}) {
				again = append(again, k)
			}
		}
		m.setArchived(false, chats, projects)
		signal.Update(m.Spaces, func(l spaceList) spaceList {
			l.ArchivedProjects = placeRows(l.ArchivedProjects, again, before)
			return l
		})
		m.putBackTabs(chats, panes)
		if _, ok := m.session(shown); ok && slices.Contains(chats, shown) {
			m.openInboxSession(nil, shown, false)
		}
		return true
	})
}

// returned are the folders of projects in the archive that one of the chats
// ids, about to be archived, had brought back: they are archived with their
// project now, not by themselves.
func (m *model) returned(ids []string, projects []scopeKey) (back []scopeKey) {
	defs := m.projectsNow()
	for _, id := range ids {
		if s, ok := m.session(id); ok {
			if in := sessionScope(defs, s); in.Root != "" && slices.Contains(projects, scopeKey{Section: in.Section}) {
				back = append(back, in)
			}
		}
	}
	return back
}

// closedFrom is a pane of the layout of key as it was before tabs of it closed.
type closedFrom struct {
	key    string
	group  int
	tabs   []string
	active string
}

// putBackTabs opens the tabs of chats ids again among those of panes, where
// they were, but those of chats gone since or open there already. With a pane
// gone they go in the first of its layout.
func (m *model) putBackTabs(ids []string, panes []closedFrom) {
	for _, p := range panes {
		root := m.peekLayoutForKey(p.key)
		back := slices.DeleteFunc(slices.Clone(p.tabs), func(id string) bool {
			_, ok := m.session(id)
			return !ok || !slices.Contains(ids, id) || root.groupOf(id) != nil
		})
		if len(back) == 0 {
			continue
		}
		for _, id := range back {
			m.layout.clearDetachedTab(id)
		}
		m.editLayoutForKey(p.key, func(root *layoutNode) int {
			g := root.group(p.group)
			if g == nil {
				g = root.groups()[0]
			}
			g.Tabs = placeRows(g.Tabs, back, p.tabs)
			if g.Active == "" || slices.Contains(back, p.active) {
				g.Active = pick(slices.Contains(g.Tabs, p.active), p.active, back[0])
			}
			return 0
		})
	}
	m.attachVisible()
}

// toggleArchived archives chat id, or takes it out of the archive.
func (m *model) toggleArchived(id string) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	if m.archived(id) {
		m.unarchiveChat(id)
		return
	}
	m.archive(sessionTitle(s, m.sessions.peekTitles()[id]), []string{id}, nil)
}

// unarchiveChat takes chat id out of the archive and goes to it, in its
// space. The project it is in comes back with it, to stay, but not for a chat
// kept in another space.
func (m *model) unarchiveChat(id string) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	l := signal.Peek(m.Spaces)
	in, where := sessionScope(l.Projects, s), m.whereabouts()
	var projects []scopeKey
	if where.of(s) == where.homes[in.Section] {
		projects = slices.DeleteFunc(slices.Clone(l.ArchivedProjects), func(k scopeKey) bool { return !k.holds(in) })
	}
	m.setArchived(false, []string{id}, projects)
	m.openInboxSession(nil, id, false)
}

// archiveItem archives chat id, or takes it out of the archive, from its menu.
func archiveItem(m *model, id string) ui.MenuEntry {
	return ui.MenuItem(pick(m.archived(id), T("Move out of archive"), T("Archive")), func(ggui.UI) { m.toggleArchived(id) }).
		Shortcut(chordLabel(m.shortcutChord("archive_chat")))
}

// archiveProjectItem archives section g, or its folder k names, with the
// chats it lists. A section in another space, here for its chats alone,
// leaves with them.
func archiveProjectItem(m *model, g sessionGroup, k scopeKey, name string) ui.MenuEntry {
	return ui.MenuItem(T("Archive"), func(ggui.UI) {
		defs := m.projectsNow()
		var ids []string
		for _, s := range g.Sessions {
			if k.holds(sessionScope(defs, s)) {
				ids = append(ids, s.GetId())
			}
		}
		var projects []scopeKey
		if g.KeptIn == "" {
			projects = []scopeKey{k}
		}
		m.archive(name, ids, projects)
	})
}

// archivedRow is a row of the archive: a chat's, or with no Chat that of the
// project Key names, over the chats in it.
type archivedRow struct {
	Chat  *protocol.SessionInfo
	Key   scopeKey
	Name  string   // the project's, or that of the one the chat is in
	Under bool     // the chat is under its project's row
	Chats []string // that leave the archive with the project
}

// archivedSpace is what of a space is archived.
type archivedSpace struct {
	Space int
	Rows  []archivedRow
}

// archivedSpaces are the spaces with anything archived, the one shown first:
// the projects hidden with their chats, then the other chats, the latest
// archived first.
func (m *model) archivedSpaces() []archivedSpace {
	p := m.spaces()
	if len(p.Archived) == 0 && len(p.ArchivedProjects) == 0 {
		return nil
	}
	all := signal.Get(m.allSections)
	where := whereaboutsIn(p, all, m.sessions.rememberedParents())
	rows := make([][]archivedRow, len(p.Spaces)+1)
	under := map[string]bool{}
	sessions := m.sessions.list()
	for _, k := range slices.Backward(p.ArchivedProjects) {
		at := slices.IndexFunc(all, func(g sessionGroup) bool { return g.Key == k.Section })
		if at < 0 {
			continue
		}
		g, space := all[at], where.homes[k.Section]
		// One that lists a chat is back in the sidebar.
		lists := func(k scopeKey) bool {
			return slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool {
				return where.of(s) == space && k.holds(sessionScope(p.Projects, s)) && !slices.Contains(p.Archived, s.GetId())
			})
		}
		whole := scopeKey{Section: k.Section}
		if lists(k) || k != whole && slices.Contains(p.ArchivedProjects, whole) && !lists(whole) {
			continue
		}
		row := archivedRow{Key: k, Name: groupName(g)}
		if k.Root != "" {
			if g.Def == nil {
				continue
			}
			j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == k.Root })
			if j < 0 {
				continue
			}
			row.Name = "#" + g.Def.Roots[j].label()
		}
		var chats []archivedRow
		for _, s := range g.Sessions {
			if where.of(s) != space || !k.holds(sessionScope(p.Projects, s)) {
				continue
			}
			chats = append(chats, archivedRow{Chat: s, Under: true})
			under[s.GetId()] = true
			// A folder archived by itself stays so, with its chats.
			if in := sessionScope(p.Projects, s); k != whole || in == whole || !slices.Contains(p.ArchivedProjects, in) {
				row.Chats = append(row.Chats, s.GetId())
			}
		}
		rows[space] = append(append(rows[space], row), chats...)
	}
	for _, id := range slices.Backward(p.Archived) {
		s, ok := sessionIn(sessions, id)
		if !ok || under[id] {
			continue
		}
		row, sec := archivedRow{Chat: s}, sectionID(p.Projects, s)
		if at := slices.IndexFunc(all, func(g sessionGroup) bool { return g.Key == sec }); at >= 0 && !all[at].None {
			row.Name = groupName(all[at])
		}
		space := where.of(s)
		rows[space] = append(rows[space], row)
	}
	var out []archivedSpace
	for i, r := range rows {
		if len(r) == 0 {
			continue
		}
		if at := (archivedSpace{Space: i, Rows: r}); i == p.Space {
			out = slices.Insert(out, 0, at)
		} else {
			out = append(out, at)
		}
	}
	return out
}

// chatArchive is the sidebar's archive as the window shows it.
type chatArchive struct {
	m      *model
	open   *ggui.StateValue[bool]
	scroll widget.ScrollController
}

func newChatArchive(m *model) *chatArchive { return &chatArchive{m: m, open: ggui.State(false)} }

// openArchive opens the archive from anywhere in the main window.
func (m *model) openArchive() {
	m.showSidebar()
	m.chatSearch.hide()
	m.chatArchive.show()
}

func (a *chatArchive) show() { signal.Set(a.open, true) }

func (a *chatArchive) hide() {
	if signal.Peek(a.open) {
		signal.Set(a.open, false)
		a.scroll.JumpTo(0)
	}
}

// view is the archive: its heading over what is in it.
func (a *chatArchive) view() ggui.Widget {
	m := a.m
	head := widget.Box(widget.Row(
		icon("archive").Size(14),
		widget.Text(T("Archive")).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		widget.Spacer(),
		iconButton("x", T("Close archive"), a.hide),
	).Gap(6).Align(widget.AlignCenter)).Pad(8, 8, 4, 16)
	list := skin.Scroll(ggui.Reactive(func() ggui.Widget {
		spaces := m.archivedSpaces()
		if len(spaces) == 0 {
			return widget.Box(widget.Center(muted(widget.Text(T("Nothing archived.")).Size(12.5)))).Pad(8, 12, 20, 12)
		}
		set, titles := m.spaces(), m.sessions.titles()
		var rows []ggui.Widget
		for _, sp := range spaces {
			if len(set.Spaces) > 0 {
				rows = append(rows, widget.Box(widget.Text(set.spaceName(sp.Space)).Size(12).Color(skin.Muted).NoWrap().Ellipsis()).Pad(8, 10, 4, 10))
			}
			for _, r := range sp.Rows {
				if r.Chat == nil {
					rows = append(rows, a.projectRow(r))
				} else {
					rows = append(rows, a.chatRow(r, sessionTitle(r.Chat, titles[r.Chat.GetId()])))
				}
			}
		}
		return widget.Box(widget.Column(rows...).Gap(1).Stretch()).Pad(0, 8, 8, 8)
	})).Controller(&a.scroll)
	return widget.Column(hline(), head, widget.Shrinkable(list)).Stretch()
}

// chatRow is an archived chat. A click on it offers what can be done with it,
// deleting it as any chat is among that.
func (a *chatArchive) chatRow(r archivedRow, name string) ggui.Widget {
	m, id := a.m, r.Chat.GetId()
	face := []ggui.Widget{
		agentGlyph(r.Chat.GetAgent(), skin.Muted).Size(14),
		widget.Expanded(widget.Text(name).Size(13).NoWrap().Ellipsis()),
	}
	if r.Name != "" {
		face = append(face, widget.Shrinkable(widget.Box(widget.Text(r.Name).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()).MaxWidth(90)))
	}
	return archiveRowMenu(face, name, pick(r.Under, 28.0, 10.0),
		ui.MenuItem(T("Move out of archive"), func(ggui.UI) { m.unarchiveChat(id) }),
		ui.MenuItem(T("Rename…"), func(ggui.UI) { m.askRename(id) }),
		ui.MenuSeparator(),
		m.deleteItem(m.focusedWindow, id))
}

// projectRow is an archived project, whose chats leave the archive with it, but
// for those of a folder of it archived by itself.
func (a *chatArchive) projectRow(r archivedRow) ggui.Widget {
	return archiveRowMenu([]ggui.Widget{
		icon("folder").Size(14),
		widget.Expanded(widget.Text(r.Name).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
	}, r.Name, 10, ui.MenuItem(T("Move out of archive"), func(ggui.UI) { a.m.setArchived(false, r.Chats, []scopeKey{r.Key}) }))
}

// archiveRowMenu is a row of the archive, face, whose click opens a menu.
func archiveRowMenu(face []ggui.Widget, name string, indent float64, items ...ui.MenuEntry) ggui.Widget {
	menu := ui.MenuWith(widget.Row(face...).Gap(8).Align(widget.AlignCenter), items...).Name(name)
	menu.Trigger().Ghost().Pad(6, 10, 6, indent).Radius(7)
	return menu
}
