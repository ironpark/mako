package gui

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The new sessions not started yet, listed with the sidebar's agents: under
// them in one list, and below the last group in groups, unless they
// are in one of those (launchGroup). The numbers (agentslots.go)
// count them as listed, so that a tab opened is reached before anything is
// asked in it. None has a place in the user's order until the user drags it
// among the agents (agentorder.go), where it then stays, as does the session
// started from it.

// listedLaunches are the new sessions' tabs a sidebar scoped to scope lists,
// the oldest first: those among the tabs of the scope's project in space
// spaceID, or of the whole space, and those of the layout shown.
func (m *model) listedLaunches(spaceID, shown string, scope scopeKey) []string {
	m.layout.watchRev()
	var ids []string
	add := func(key string, root *layoutNode) {
		if root == nil || keySpace(key) != spaceID {
			return
		}
		_, context, _ := strings.Cut(key, "|")
		if of, _ := contextScope(context); key != shown && !scope.holds(of) {
			return
		}
		for _, g := range root.groups() {
			for _, id := range g.Tabs {
				if isLaunchTab(id) && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
	}
	add(m.ws.layoutKey, m.layout.tree())
	for key, root := range m.ws.layouts {
		if key != m.ws.layoutKey {
			add(key, root)
		}
	}
	seq := func(id string) int {
		n, _ := strconv.Atoi(strings.TrimPrefix(id, launchPrefix))
		return n
	}
	slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(seq(a), seq(b)) })
	return ids
}

// spaceLaunches are the new sessions' tabs the main window's sidebar lists in
// space i with the agents filtered by filter: a new session has no status.
func (m *model) spaceLaunches(i int, filter string) []string {
	if filter != "" {
		return nil
	}
	return m.listedLaunches(m.spaces().spaceID(i), m.ws.layoutKey, m.scopeIn(i))
}

// spaceWindowLaunches is spaceLaunches of Space window sw.
func (m *model) spaceWindowLaunches(sw *spaceWindowState) []string {
	return m.listedLaunches(sw.spaceID, sw.layoutKey(), signal.Get(sw.scope))
}

// launchContext is the project, as a space keeps tabs by, whose tabs new
// session's tab id is among in space spaceID.
func (m *model) launchContext(spaceID, id string) (context string, ok bool) {
	space, context, _ := strings.Cut(m.findLayoutOfTab(id), "|")
	return context, isLaunchTab(id) && space == spaceID
}

// placeRows are the rows agents with those of launches among them: each after
// the nearest row before it in order that is listed, and those order lacks
// last.
func placeRows[T comparable](agents, launches, order []T) []T {
	rows := slices.Clone(agents)
	for i, id := range order {
		if !slices.Contains(launches, id) {
			continue
		}
		at := 0
		for _, before := range slices.Backward(order[:i]) {
			if j := slices.Index(rows, before); j >= 0 {
				at = j + 1
				break
			}
		}
		rows = slices.Insert(rows, at, id)
	}
	for _, id := range launches {
		if !slices.Contains(order, id) {
			rows = append(rows, id)
		}
	}
	return rows
}

// groupedRows are the rows of each of l's groups, with the new sessions
// launches among them. Those in none of the groups are at own, after them all;
// own is -1 if there are none.
func (m *model) groupedRows(l agentList, launches []string) (rows [][]string, own int) {
	var order []string
	if l.sort == agentSortManual {
		order = signal.Get(m.sessions.RowOrder)
	}
	in := make([][]string, len(l.groups)+1)
	for _, id := range launches {
		at := m.launchGroup(l, id)
		in[at] = append(in[at], id)
	}
	for i, g := range l.groups {
		shown := slices.DeleteFunc(slices.Clone(g.IDs), l.hidden)
		rows = append(rows, teamed(placeRows(shown, in[i], order), l.leads, true))
	}
	none := in[len(l.groups)]
	if len(none) == 0 {
		return rows, -1
	}
	return append(rows, placeRows(nil, none, order)), len(rows)
}

// withLaunchGroups is l with a group, where the project tree lists it, for each
// project without agents listed that the user put one of the new sessions
// launches in, so that they are under its heading as its agents would be.
func (m *model) withLaunchGroups(l agentList, launches []string) agentList {
	if !l.byProject() {
		return l
	}
	at := func(key string) int {
		return slices.IndexFunc(l.sections, func(g sessionGroup) bool { return g.Key == key })
	}
	groups := l.groups
	for _, id := range launches {
		launch := m.sessions.peekLaunch(id)
		if launch == nil || !signal.Get(launch.Placed) {
			continue
		}
		key := m.launchSection(l.sections, launch)
		in := at(key)
		if in < 0 || slices.ContainsFunc(groups, func(g agentGroup) bool { return !g.Pinned && g.Key == key }) {
			continue
		}
		to := slices.IndexFunc(groups, func(g agentGroup) bool { return !g.Pinned && at(g.Key) > in })
		if to < 0 {
			to = len(groups)
		}
		groups = slices.Insert(slices.Clone(groups), to, agentGroup{Key: key})
	}
	l.groups = groups
	return l
}

// launchSection is the key of the project, of sections if it is one of them,
// that new session launch is to start in.
func (m *model) launchSection(sections []sessionGroup, launch *launchState) string {
	dir := signal.Get(ggui.Map(launch.Form, func(f newSession) fileRoot { return fileRoot{Node: f.NodeID, Path: f.Project} }).
		WithEqual(func(a, b fileRoot) bool { return a == b }))
	if i := slices.IndexFunc(sections, func(g sessionGroup) bool { return startsIn(g, dir) }); i >= 0 {
		return sections[i].Key
	}
	return sectionID(m.spaces().Projects, &protocol.SessionInfo{NodeId: dir.Node, Project: dir.Path})
}

// launchTarget is what a new session is to start: an agent in a folder.
type launchTarget struct {
	Agent string
	Dir   fileRoot
}

// launchTargets are what the new sessions not started yet in space spaceID,
// whose layout shown is the one shown, are to start, by the project of
// sections each is in, for the project tree to count with its sessions.
func (m *model) launchTargets(spaceID, shown string, sections []sessionGroup) map[string][]launchTarget {
	in := map[string][]launchTarget{}
	for _, id := range m.listedLaunches(spaceID, shown, scopeKey{}) {
		l := m.sessions.peekLaunch(id)
		if l == nil {
			continue
		}
		to := signal.Get(ggui.Map(l.Form, func(f newSession) launchTarget {
			agent, _, _ := strings.Cut(f.Agent, ":")
			return launchTarget{Agent: agent, Dir: fileRoot{Node: f.NodeID, Path: f.Project}}
		}).WithEqual(func(a, b launchTarget) bool { return a == b }))
		key := m.launchSection(sections, l)
		in[key] = append(in[key], to)
	}
	return in
}

// launchesIn counts those of launches that are to start in root r.
func launchesIn(launches []launchTarget, r projectRoot) int {
	n := 0
	for _, l := range launches {
		if slices.Contains(r.Locations, l.Dir) {
			n++
		}
	}
	return n
}

// launchGroup is the index of the group of l that new session id is in: the
// one of a list that is not grouped, that of the chats in no project if it is
// to be one, or its project's. Until the user puts it in its project's it is
// only there if that has all the agents. It is len(l.groups) for one in none.
func (m *model) launchGroup(l agentList, id string) int {
	last, none := len(l.groups)-1, len(l.groups)
	if last < 0 || l.groups[last].Pinned {
		return none
	}
	if l.by == agentGroupNone {
		return last
	}
	launch := m.sessions.peekLaunch(id)
	if !l.byProject() || launch == nil {
		return none
	}
	section := m.launchSection(l.sections, launch)
	at := slices.IndexFunc(l.groups, func(g agentGroup) bool { return !g.Pinned && g.Key == section })
	if at < 0 || !l.loose(l.groups[at]) && len(l.groups[at].IDs) < l.shown() && !signal.Get(launch.Placed) {
		return none
	}
	return at
}

// startsIn reports whether dir is a folder of section g, or of a session in it.
func startsIn(g sessionGroup, dir fileRoot) bool {
	return dir == fileRoot{Node: g.NodeID, Path: g.Project} || slices.Contains(g.Roots, dir) ||
		slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool {
			return dir == fileRoot{Node: s.GetNodeId(), Path: s.GetProject()}
		})
}

// listedRows are groupedRows from the top of the list.
func (m *model) listedRows(l agentList, launches []string) []string {
	rows, _ := m.groupedRows(m.withLaunchGroups(l, launches), launches)
	return slices.Concat(rows...)
}

// arrangeLaunches keeps launches, new sessions listed in none of the agents'
// groups, in that order, beside rows, those listed in them. The places the
// user gave some of them among the agents stay, for them to share; one with
// none goes right before the next that has, else last.
func (m *model) arrangeLaunches(rows, launches []string) {
	saved := signal.Peek(m.sessions.RowOrder)
	placed := slices.DeleteFunc(slices.Clone(launches), func(id string) bool { return !slices.Contains(saved, id) })
	rows = mergeOrder(placeRows(rows, placed, saved), placed)
	next := len(rows)
	for _, id := range slices.Backward(launches) {
		if slices.Contains(placed, id) {
			next = slices.Index(rows, id)
		} else {
			rows = slices.Insert(rows, next, id)
		}
	}
	m.arrangeAgents(rows)
}

// keepRowOrder keeps order, without the new sessions gone since, for as long
// as it has one.
func (m *model) keepRowOrder(order []string) {
	order = slices.DeleteFunc(slices.Clone(order), func(id string) bool {
		return isLaunchTab(id) && m.sessions.peekLaunch(id) == nil
	})
	if !slices.ContainsFunc(order, isLaunchTab) {
		order = nil
	}
	signal.Set(m.sessions.RowOrder, order)
}

// startInPlace gives session id the place in the user's order that new
// session's tab, which it was started from, was dragged to.
func (m *model) startInPlace(tab, id string) {
	order := signal.Peek(m.sessions.RowOrder)
	if signal.Peek(m.Prefs).AgentSort != agentSortManual || !slices.Contains(order, tab) {
		return
	}
	order = slices.DeleteFunc(slices.Clone(order), func(o string) bool { return o == id })
	order[slices.Index(order, tab)] = id
	rows := slices.DeleteFunc(m.tabOrder(), func(o string) bool { return o == id || o == tab })
	signal.Set(m.sessions.RowOrder, order)
	m.arrangeAgents(placeRows(rows, []string{id}, order))
}

// moveLaunch has new session's tab id start in section g, where g's own new
// sessions do, and puts it among g's agents and tabs. One already starting
// stays, and moveLaunch reports false.
func (m *model) moveLaunch(id string, g sessionGroup) bool {
	l := m.sessions.peekLaunch(id)
	if l == nil || signal.Peek(l.Starting) {
		return false
	}
	f := signal.Peek(l.Form)
	here := startsIn(g, fileRoot{Node: f.NodeID, Path: f.Project})
	signal.Set(l.Placed, true)
	if !here {
		node, dir := m.launchLocation(m.groupLocation(g))
		m.setLaunchNode(l, node)
		signal.Update(l.Form, func(f newSession) newSession {
			f.Project = dir
			f.ParentSessionID = ""
			f.Branch, f.Base, f.Start = "", "", ""
			return f
		})
		signal.Set(l.Err, "")
	}
	if key := m.findLayoutOfTab(id); key != "" {
		to := scopeKey{Section: g.Key}
		if g.multiRoot() {
			f := signal.Peek(l.Form)
			if in := rootScope(m.projectsNow(), fileRoot{Node: f.NodeID, Path: f.Project}); in.Section == g.Key {
				to = in
			}
		}
		m.carryTab(id, key, layoutKey(keySpace(key), m.folderShown(keySpace(key), to).context()))
	}
	if !here {
		m.toastIn(m.moveWindow(id), ui.Toast(movedTitle(groupName(g), g.None), ""))
	}
	return true
}

// launchReveal scrolls the list to a new session's row as it is opened.
type launchReveal struct {
	foot listFoot // kept under the row
	list *widget.ScrollController
}

// row is w, the row of the new session l, nil once closed, shown if on. Only the list
// scrolls: a Canvas.RequestReveal is taken by the project tree above it too, if
// that is long enough to reach as far down as the row.
func (v *launchReveal) row(w ggui.Widget, l *launchState, on bool) ggui.Widget {
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		return ggui.MeasureWidget(w, c, env)
	}, func(dst *ggui.Canvas, r ggui.Rect) {
		dst.Paint(w, r)
		if !on || l == nil || l.revealed {
			return
		}
		foot := v.foot.now()
		view, ok := dst.ClipBounds()
		if !ok || view.Size.H < r.Size.H+foot {
			return // no room to show it in yet
		}
		l.revealed = true
		above := r.Origin.Y - view.Origin.Y
		below := r.Origin.Y + r.Size.H + foot - (view.Origin.Y + view.Size.H)
		switch {
		case above < 0:
			v.list.JumpTo(v.list.Offset() + above)
		case below > 0:
			v.list.JumpTo(v.list.Offset() + below)
		}
	})
}

// launchRow is a new session's tab as agentRow has an agent: what it is, the
// shortcut that goes to it, and, in a detailed row, the folder picked. rowKey
// is its identity in the list, and buttons how many hover buttons to keep room
// for at its end so its shortcut stays put on hover (and lines up beside
// agentRow in the main sidebar).
func launchRow(m *model, id string, rowKey agentRowKey, selected bool, key string, compact bool, buttons int, show func(id string)) ggui.Widget {
	title := widget.Text(T("New session")).Size(pick(compact, 13.0, 13.5)).NoWrap().Ellipsis()
	if !compact {
		title.Weight(ggui.WeightMedium)
	}
	head := []ggui.Widget{widget.Expanded(title)}
	if key != "" {
		head = append(head, agentKeyHint(key))
	}
	lines := []ggui.Widget{widget.Row(head...).Gap(8).Align(widget.AlignCenter)}
	if l := m.sessions.peekLaunch(id); !compact && l != nil {
		folder := ggui.Map(l.Form, func(f newSession) string { return m.launchFolder(f.NodeID, f.Project) })
		lines = append(lines, ggui.Reactive(func() ggui.Widget {
			return widget.Text(signal.Get(folder)).Size(12).Color(skin.ExtraMuted).NoWrap().Ellipsis()
		}))
	}
	hover := ggui.State(false)
	end := ggui.If(hover, func() ggui.Widget {
		return ui.ButtonWith(icon("x").Size(13), func(ggui.UI) { m.closeLaunch(id) }).Ghost().Pad(3).Radius(4).Name(T("Close New session"))
	}).Else(func() ggui.Widget { return widget.EmptyBox().Size(rowButtonSize, rowButtonSize) })
	frame := pick(compact, 24.0, 36.0) // as sessionProfileAvatar's
	content := widget.Row(
		widget.Box(widget.Center(icon("plus").Size(14).Color(skin.Muted))).Size(frame, frame),
		widget.Expanded(widget.Column(lines...).Gap(3).Stretch()),
		rowEnd(end, buttons),
	).Gap(pick(compact, 8.0, 10.0)).Align(widget.AlignCenter)
	var w ggui.Widget = ui.ButtonWith(content, func(ggui.UI) { show(id) }).Ghost().Pad(pick(compact, 5.0, 8.0), 10).Radius(8).Name(T("New session")).Key(rowKey)
	if selected {
		w = widget.Box(w).Fill(skin.SidebarSel).Radius(8)
	}
	return widget.Pointer(w).OnHover(signal.Setter(hover))
}
