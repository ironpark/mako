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
)

// The new sessions not started yet, listed under the sidebar's agents: the
// agents' numbers (agentslots.go) go on through them, so that a tab opened
// is reached before anything is asked in it. None takes an agent's number.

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
		if scope.Section != "" && key != shown && key != layoutKey(spaceID, projectContext(scope.Section)) {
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

// launchRows are the rows of the new sessions' tabs ids: active is the tab
// shown, keys the shortcuts that go to them, and show goes to one.
func launchRows(m *model, ids []string, active string, keys map[string]string, compact bool, show func(id string)) ggui.Widget {
	rows := make([]ggui.Widget, len(ids))
	for i, id := range ids {
		rows[i] = launchRow(m, id, id == active, keys[id], compact, func() { show(id) })
	}
	return widget.Column(rows...).Gap(agentRowGap).Stretch()
}

// launchRow is a new session's tab as agentRow has an agent: what it is, the
// shortcut that goes to it, and, in a detailed row, the folder picked.
func launchRow(m *model, id string, selected bool, key string, compact bool, show func()) ggui.Widget {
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
		folder := ggui.Map(l.Form, func(f newSession) string { return groupName(sessionGroup{Project: f.Project}) })
		lines = append(lines, ggui.Reactive(func() ggui.Widget {
			return widget.Text(signal.Get(folder)).Size(12).Color(skin.ExtraMuted).NoWrap().Ellipsis()
		}))
	}
	hover := ggui.State(false)
	end := ggui.If(hover, func() ggui.Widget {
		return ui.ButtonWith(icon("x").Size(13), func(ggui.UI) { m.closeLaunch(id) }).Ghost().Pad(3).Radius(4).Name(T("Close New session"))
	}).Else(func() ggui.Widget { return widget.EmptyBox().Size(19, 19) })
	frame := pick(compact, 24.0, 36.0) // as sessionProfileAvatar's
	content := widget.Row(
		widget.Box(widget.Center(icon("plus").Size(14).Color(skin.Muted))).Size(frame, frame),
		widget.Expanded(widget.Column(lines...).Gap(3).Stretch()),
		end,
	).Gap(pick(compact, 8.0, 10.0)).Align(widget.AlignCenter)
	var w ggui.Widget = ui.ButtonWith(content, func(ggui.UI) { show() }).Ghost().Pad(pick(compact, 5.0, 8.0), 10).Radius(8).Name(T("New session")).Key(id)
	if selected {
		w = widget.Box(w).Fill(skin.SidebarSel).Radius(8)
	}
	return widget.Pointer(w).OnHover(signal.Setter(hover))
}
