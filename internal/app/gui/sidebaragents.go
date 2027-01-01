package gui

import (
	"cmp"
	"fmt"
	"image"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ggstaxx/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The sidebar's agents: the sessions of the project or folder picked
// above (sidebartree.go), or of the whole space, under a heading that
// counts them and picks how they are sorted and grouped, and a filter by
// status. Pinned sessions come first, whatever is picked. Each row says
// what its group does not: its folder or project, and its machine.

// How the agents are grouped: in one list, by the folder of the project
// picked (or by project, with none picked), by machine, by agent, or by
// status.
const (
	agentGroupNone    = "none"
	agentGroupFolder  = "folder"
	agentGroupMachine = "machine"
	agentGroupAgent   = "agent"
	agentGroupStatus  = "status"
)

// agentGroups are the groupings in the order the view menu offers them,
// with their labels in English for T.
var (
	agentGroups      = []string{agentGroupNone, agentGroupFolder, agentGroupMachine, agentGroupAgent, agentGroupStatus}
	agentGroupLabels = map[string]string{
		agentGroupNone: "None", agentGroupFolder: "Sub-project", agentGroupMachine: "Machine",
		agentGroupAgent: "Agent", agentGroupStatus: "Status",
	}
	// agentGroupCommands are the palette's commands for them.
	agentGroupCommands = map[string]string{
		agentGroupNone: "List agents in one list", agentGroupFolder: "Group agents by sub-project",
		agentGroupMachine: "Group agents by machine", agentGroupAgent: "Group agents by agent", agentGroupStatus: "Group agents by status",
	}
)

// How the agents are sorted: the latest to say something first, by name,
// those waiting on the user first, or as the user dragged them.
const (
	agentSortRecent = "recent"
	agentSortName   = "name"
	agentSortStatus = "status"
	agentSortManual = "manual"
)

// agentSorts are the sorts in the order the sort menu offers them, with
// their labels and their short labels for the button, in English for T.
var (
	agentSorts       = []string{agentSortRecent, agentSortName, agentSortStatus, agentSortManual}
	agentSortLabels  = map[string]string{agentSortRecent: "Recent activity", agentSortName: "Name", agentSortStatus: "Status, waiting first", agentSortManual: "Your order"}
	agentSortButtons = map[string]string{agentSortRecent: "Activity", agentSortName: "Name", agentSortStatus: "Status", agentSortManual: "Yours"}
)

// agentStatus is what an agent is doing, as the filter and the status
// grouping and sort have it, in the order the sort puts them.
type agentStatus int

const (
	agentWaiting agentStatus = iota
	agentWorking
	agentDone
	agentIdle
)

// agentFilters are the filter's choices: every agent, then those of a
// status, by name.
var (
	agentFilters      = []string{"", "working", "waiting", "done"}
	agentFilterStatus = map[string]agentStatus{"working": agentWorking, "waiting": agentWaiting, "done": agentDone}
	agentFilterLabels = map[string]string{"": "All", "working": "Working", "waiting": "Waiting", "done": "Done"}
	agentStatusLabels = map[agentStatus]string{agentWaiting: "Waiting for you", agentWorking: "Working", agentDone: "Done", agentIdle: "Idle"}
)

// statusOf is what session s's agent is doing: as its dot shows, or done
// once it finished a turn, though seen.
func (m *model) statusOf(s *protocol.SessionInfo) agentStatus {
	switch m.dotOf(s) {
	case dotError, dotWaiting:
		return agentWaiting
	case dotWorking:
		return agentWorking
	case dotDone:
		return agentDone
	}
	if s.GetStatus() == protocol.AgentDone && s.GetState() == protocol.StateRunning {
		return agentDone
	}
	return agentIdle
}

// agentView is how the settings have the agents listed.
type agentView struct {
	Group, Sort, Filter string
	Compact             bool
}

// sidebarState is what of the settings the sidebar follows.
type sidebarState struct {
	kept           ggui.Readable[[]keptProject]
	pinned         ggui.Readable[[]string]
	pinnedProjects ggui.Readable[[]scopeKey]
	projectMachine ggui.Readable[string]
	view           ggui.Readable[agentView]
	agentOrder     ggui.Readable[[]string]
	slotLabels     ggui.Readable[[]string] // agentSlotLabels
}

func newSidebarState(m *model) sidebarState {
	return sidebarState{
		kept:           m.keptProjects,
		pinned:         ggui.Map(m.Spaces, func(l spaceList) []string { return l.Pinned }).WithEqual(slices.Equal),
		pinnedProjects: ggui.Map(m.Spaces, func(l spaceList) []scopeKey { return l.PinnedProjects }).WithEqual(slices.Equal),
		projectMachine: ggui.Map(m.Prefs, func(p prefs) string { return p.ProjectMachine }),
		view: ggui.Map(m.Prefs, func(p prefs) agentView {
			return agentView{Group: p.AgentGroup, Sort: p.AgentSort, Filter: p.AgentFilter, Compact: p.AgentCompact}
		}),
		agentOrder: ggui.Map(m.Prefs, func(p prefs) []string { return p.AgentOrder }).WithEqual(slices.Equal),
		slotLabels: ggui.Combine(m.Prefs, m.customActions.List, agentSlotLabels).WithEqual(slices.Equal),
	}
}

// agentList is the agents of a space as the sidebar lists them: which, and
// where. What a row shows of its agent the row follows itself.
type agentList struct {
	scope   scopeKey
	section *sessionGroup // the scope's, nil for the whole space
	// sections are the space's projects, whose groups take agents dropped.
	sections []sessionGroup
	by       string // the grouping, as far as it means something here
	sort     string
	counts   map[string]int
	groups   []agentGroup
	gone     []string // the agents only their folding rows still show
	// leads are the agents listed under the one that leads their team, by
	// each, under those each lead's chevron folds away, folded the leads whose
	// teams are folded, and hides the agents that are; see sidebarteams.go.
	leads  map[string]string
	under  map[string][]string
	folded map[string]bool
	hides  map[string]bool
	// unfolds is whether the list has every team open, whatever is folded.
	unfolds bool
	// where is what each session's row says of where it is in the scope:
	// its folder, or its project, unless its group says so.
	where map[string]string
}

// agentGroup is a group of the list: Key as the grouping has it, and the
// IDs of its sessions, sorted.
type agentGroup struct {
	Key    string
	Pinned bool
	IDs    []string
}

// sameRows reports whether l and o list the same rows in the same places,
// their counts aside.
func (l agentList) sameRows(o agentList) bool {
	return l.scope == o.scope && (l.section == nil) == (o.section == nil) && l.by == o.by && l.sort == o.sort && l.unfolds == o.unfolds &&
		slices.EqualFunc(l.groups, o.groups, func(a, b agentGroup) bool {
			return a.Key == b.Key && a.Pinned == b.Pinned && slices.Equal(a.IDs, b.IDs)
		}) &&
		slices.Equal(l.gone, o.gone) && maps.Equal(l.where, o.where) &&
		maps.Equal(l.leads, o.leads) && maps.EqualFunc(l.under, o.under, slices.Equal) && maps.Equal(l.folded, o.folded) && slices.EqualFunc(l.sections, o.sections, sameSection)
}

// sameSection reports whether a and b are one section with the same sessions
// in the same folders, whatever those are doing.
func sameSection(a, b sessionGroup) bool {
	if !slices.EqualFunc(a.Sessions, b.Sessions, func(a, b *protocol.SessionInfo) bool {
		return a == b || a.GetId() == b.GetId() && a.GetNodeId() == b.GetNodeId() && a.GetProject() == b.GetProject() &&
			a.GetRepo() == b.GetRepo() && a.GetOwner() == b.GetOwner() && a.GetRemote() == b.GetRemote()
	}) {
		return false
	}
	a.Sessions, b.Sessions = nil, nil
	return deepEqual(a, b)
}

// byProject reports whether the list's groups are the space's projects.
func (l agentList) byProject() bool { return l.by == agentGroupFolder && l.section == nil }

// loose reports whether g is the chats in no project, which have no heading.
func (l agentList) loose(g agentGroup) bool {
	return l.byProject() && !g.Pinned && slices.ContainsFunc(l.sections, func(s sessionGroup) bool { return s.None && s.Key == g.Key })
}

// shown is how many agents the list has, those of folded teams included.
func (l agentList) shown() int {
	n := 0
	for _, g := range l.groups {
		n += len(g.IDs)
	}
	return n
}

// ids are the agents the list has, from its top, those of folded teams
// included.
func (l agentList) ids() []string {
	var ids []string
	for _, g := range l.groups {
		ids = append(ids, g.IDs...)
	}
	return ids
}

// listAgents lists the agents of space i as v has them.
func (m *model) listAgents(st sidebarState, i int, v agentView) agentList {
	return m.listAgentsOf(st, i, m.scopeIn(i), signal.Get(st.pinnedProjects), v, m.sessions.list(), nil)
}

// listAgentsOf is listAgents of sessions, folds among them, scoped to scope,
// beside a project tree with pins at its top.
func (m *model) listAgentsOf(st sidebarState, i int, scope scopeKey, pins []scopeKey, v agentView, sessions []*protocol.SessionInfo, folds []rowFold) agentList {
	groups := looseLast(inTreeOrder(m.spaceSectionsOf(st, i, sessions), pins))
	l := agentList{scope: scope, counts: map[string]int{}, where: map[string]string{}, by: v.Group, sort: v.Sort, sections: groups}
	defs := m.spaces().Projects
	if at := slices.IndexFunc(groups, func(g sessionGroup) bool { return !g.None && g.Key == l.scope.Section }); at >= 0 {
		l.section = &groups[at]
	} else {
		l.scope = scopeKey{}
	}
	// By folder means something across the folders of a project, or the
	// projects of the space; within one folder the list is one.
	multi := l.section != nil && l.section.multiRoot() && l.scope.Root == ""
	if l.by == agentGroupFolder && l.section != nil && !multi {
		l.by = agentGroupNone
	}
	pinnedSessions := signal.Get(st.pinned)
	family := indexSessions(sessions)
	var listed []*protocol.SessionInfo
	projects := map[string]string{}
	sectionOf := map[string]int{}
	for gi, g := range groups {
		for _, s := range g.Sessions {
			sectionOf[s.GetId()] = gi
			status := m.statusOf(s)
			in := l.scope.holds(sessionScope(defs, s))
			if f, moving := foldOf(folds, s.GetId()); in && (!moving || f.open) {
				l.counts[""]++
				for name, fs := range agentFilterStatus {
					if fs == status {
						l.counts[name]++
					}
				}
			}
			if v.Filter != "" && agentFilterStatus[v.Filter] != status {
				continue
			}
			if in || slices.Contains(pinnedSessions, s.GetId()) {
				listed = append(listed, s)
				projects[s.GetId()] = projectKey(g)
			}
			switch {
			case multi:
				if r := g.rootOf(s); r != nil {
					l.where[s.GetId()] = "#" + r.label()
				}
			case l.section == nil && !g.None:
				l.where[s.GetId()] = groupName(g)
			}
		}
	}
	if v.Group != agentGroupFolder {
		projects = nil
	}
	var pinned, rest []*protocol.SessionInfo
	under := family.underPins(sessionIDs(listed), pinnedSessions, projects)
	for _, s := range listed {
		if under[s.GetId()] {
			pinned = append(pinned, s)
		} else {
			rest = append(rest, s)
		}
	}
	m.sortAgents(st, pinned, v.Sort, folds...)
	m.sortAgents(st, rest, v.Sort, folds...)
	if len(pinned) > 0 {
		l.groups = append(l.groups, agentGroup{Pinned: true, IDs: sessionIDs(pinned)})
	}
	none := slices.IndexFunc(groups, func(g sessionGroup) bool { return g.None })
	key := func(s *protocol.SessionInfo) string {
		switch l.by {
		case agentGroupFolder:
			if multi {
				if j, ok := l.section.RootOf[s.GetId()]; ok {
					return strconv.Itoa(j)
				}
				return ""
			}
			g := groups[sectionOf[s.GetId()]]
			if g.None { // one group, by whichever path of the home folder
				g = groups[none]
			}
			return g.Key
		case agentGroupMachine:
			return s.GetNodeId()
		case agentGroupAgent:
			return s.GetAgent()
		case agentGroupStatus:
			return strconv.Itoa(int(m.statusOf(s)))
		}
		return ""
	}
	var order []agentGroup
	index := map[string]int{}
	for _, s := range rest {
		k := key(s)
		j, ok := index[k]
		if !ok {
			j = len(order)
			index[k] = j
			order = append(order, agentGroup{Key: k})
		}
		order[j].IDs = append(order[j].IDs, s.GetId())
	}
	// The folders in the project's order, then any in none of them; the
	// projects as the tree lists them; the machines this one first, then by name; the
	// statuses waiting first.
	nodes := m.sessions.nodes()
	rank := func(g agentGroup) (int, string) {
		switch l.by {
		case agentGroupFolder:
			if multi {
				if j, err := strconv.Atoi(g.Key); err == nil {
					return j, ""
				}
				return len(l.section.Def.Roots), ""
			}
			return slices.IndexFunc(groups, func(o sessionGroup) bool { return o.Key == g.Key }), ""
		case agentGroupMachine:
			n, _ := nodeIn(nodes, g.Key)
			return pick(n.GetSource() == "self", 0, 1), strings.ToLower(nodeName(nodes, g.Key))
		case agentGroupStatus:
			st, _ := strconv.Atoi(g.Key)
			return st, ""
		}
		return 0, ""
	}
	slices.SortStableFunc(order, func(a, b agentGroup) int {
		ra, sa := rank(a)
		rb, sb := rank(b)
		return cmp.Or(cmp.Compare(ra, rb), cmp.Compare(sa, sb))
	})
	l.groups = append(l.groups, order...)
	m.listTeams(&l, family, projects, v)
	return l
}

// sortAgents sorts sessions as the sort called by has them, those of folds
// staying where they were.
func (m *model) sortAgents(st sidebarState, sessions []*protocol.SessionInfo, by string, folds ...rowFold) {
	if by == agentSortManual {
		agentOrdered(sessions, signal.Get(st.agentOrder))
		return
	}
	printed, titles := m.sessions.printed(), m.sessions.titles()
	recent := func(a, b *protocol.SessionInfo) int {
		at := func(id string) time.Time {
			if t, ok := printed[id]; ok {
				return t
			}
			f, _ := foldOf(folds, id)
			return f.printed
		}
		return at(b.GetId()).Compare(at(a.GetId()))
	}
	name := func(a, b *protocol.SessionInfo) int {
		label := func(s *protocol.SessionInfo) string {
			f, _ := foldOf(folds, s.GetId())
			return strings.ToLower(sessionTitle(s, cmp.Or(titles[s.GetId()], f.title)))
		}
		return cmp.Compare(label(a), label(b))
	}
	slices.SortStableFunc(sessions, func(a, b *protocol.SessionInfo) int {
		switch by {
		case agentSortName:
			return name(a, b)
		case agentSortStatus:
			return cmp.Or(cmp.Compare(m.statusOf(a), m.statusOf(b)), recent(a, b))
		}
		return recent(a, b)
	})
}

// agentsPanel is the sidebar's agents in space i: the heading, the filter,
// and the list, which fades out at its foot under the dots of the spaces.
func agentsPanel(m *model, st sidebarState, i int) ggui.Widget {
	// The list ends above the spaces' dots, which float over the foot of the
	// sidebar (sidebar), staying put as a swipe moves the list.
	band := func() float64 { return pick(m.spaces().showsDots(), spaceDotsCover, 0) }
	foot := listFoot(func() float64 { return agentListFoot - band() })
	reveal := &rowReveal{foot: foot}
	scroll := &widget.ScrollController{}
	m.chrome.agentScrolls[i] = scroll
	opened := &launchReveal{foot: foot, list: scroll}
	listed := ggui.Derived(func(read ggui.Read) agentList {
		m.sessions.unread() // the statuses follow what is unread
		known, folds := m.sessions.list(), read.Get(m.sessions.Folds)
		all := withFolding(known, folds)
		l := m.listAgentsOf(st, i, m.scopeIn(i), read.Get(st.pinnedProjects), read.Get(st.view), all, folds)
		l.gone = sessionIDs(all[len(known):])
		return l
	}).WithEqual(func(a, b agentList) bool { return false })
	// An agent's status changes often, and moves nothing in most views: the
	// counts and its row follow it, and the list only what moves its rows.
	counts := ggui.Map(listed, func(l agentList) map[string]int { return l.counts }).WithEqual(maps.Equal)
	list := ggui.Map(listed, func(l agentList) agentList { l.counts = nil; return l }).WithEqual(agentList.sameRows)
	head := ggui.Reactive(func() ggui.Widget { return agentsHeading(m, signal.Get(st.view), signal.Get(list)) })
	filter := ggui.Reactive(func() ggui.Widget { return agentFilter(m, signal.Get(st.view).Filter, signal.Get(counts)) })
	drags := agentDrags{}
	launches := ggui.Derived(func(read ggui.Read) []string {
		return m.spaceLaunches(i, read.Get(st.view).Filter)
	}).WithEqual(slices.Equal)
	rows := ggui.Reactive(func() ggui.Widget {
		return agentRows(m, signal.Get(st.view), signal.Get(list), signal.Get(launches), signal.Get(st.slotLabels), reveal, opened, drags)
	})
	// Fade only when more rows lie below the viewport; on an opaque sidebar
	// paint a bottom gradient scrim instead of wrapping the whole list in an
	// offscreen FadeEdges layer, so avatars and activity dots keep compositor
	// offload active and zero full-height offscreen textures are allocated.
	spaceCol := ggui.Derived(func(ggui.Read) color.Color {
		sp, _ := m.spaces().spaceOf(i)
		return sp.color()
	})
	sc := skin.Scroll(widget.Padding(widget.Column(reveal.rows(rows), foot.spacer()).Stretch(), 0, 0, 0, 8)).Gutter().Controller(scroll)
	body := surface.Widget(&agentListFade{child: sc, scroll: scroll, space: spaceCol, foot: foot, below: band})
	return widget.Column(head, filter, widget.Expanded(body)).Stretch()
}

// agentListFoot is the room under the last agent at rest, down to the foot of
// the sidebar. The fade stays agentListFadeGap short of it, so that the rows at
// rest there sit above the fade.
const (
	agentListFoot    = 44.0
	agentListFadeGap = 4.0
)

// listFoot is the room under a list's last row, nil for none.
type listFoot func() float64

// now is the room as it is, with nothing following it.
func (f listFoot) now() float64 {
	if f == nil {
		return 0
	}
	return signal.Untrack(f)
}

// spacer takes the room, in the list.
func (f listFoot) spacer() ggui.Widget {
	return ggui.Reactive(func() ggui.Widget { return widget.EmptyBox().Height(f()) })
}

// agentListFade softens the bottom edge of the agents scroll list whenever more
// content lies below the viewport. When the sidebar background is opaque (no
// behind-UI window backdrop), it paints a bottom smoothstep scrim directly over
// the scrolled content with zero offscreen layers and without occluding
// compositor-offloaded avatars/dots; when transparent (behind-UI backdrop), it
// falls back to Canvas.FadeEdges so the backdrop shows through. The list ends
// short of the panel's foot by what is below it, and so do its rows, its bar and
// what is revealed in it.
type agentListFade struct {
	child  ggui.Widget
	scroll *widget.ScrollController
	space  ggui.Readable[color.Color]
	foot   listFoot
	below  func() float64

	band   float64
	fade   float64
	opaque bool
	gutter float64
	bg     color.NRGBA
}

func (f *agentListFade) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	base := color.NRGBAModel.Convert(skin.Sidebar.Resolve(env)).(color.NRGBA)
	f.opaque = base.A == 0xff
	f.band = min(f.below(), c.MaxH)
	f.fade = f.foot() - agentListFadeGap
	style := env.ScrollStyle()
	// skin.Scroll always supplies a non-nil scrollbar color (&content.ink), so
	// its Gutter() always reserves this lane width.
	f.gutter = max(10, max(style.Thickness, style.HoverThickness)+2*style.Margin)
	if f.opaque {
		bg := base
		if f.space != nil {
			if accent := signal.Get(f.space); accent != nil {
				bg = blendSidebarBottomWash(base, color.NRGBAModel.Convert(accent).(color.NRGBA))
			}
		}
		f.bg = bg
	}
	within := c
	within.MaxH -= f.band
	within.MinH = max(c.MinH-f.band, 0)
	size := ggui.MeasureWidget(f.child, within, env)
	size.H += f.band
	return size
}

func (f *agentListFade) Paint(dst *ggui.Canvas, r ggui.Rect) {
	r.Size.H = max(r.Size.H-f.band, 0)
	trail := min(f.fade, r.Size.H, max(f.scroll.MaxOffset()-f.scroll.Offset(), 0))
	if !f.opaque && trail > 0 {
		dst.FadeEdges(r, false, 0, trail, func(dst *ggui.Canvas) { dst.Paint(f.child, r) })
		return
	}
	dst.Paint(f.child, r)
	if dst == nil || dst.Image == nil || trail <= 0 || r.Size.W <= f.gutter {
		return
	}
	strip := ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-trail), ggui.Sz(r.Size.W-f.gutter, trail))
	clip := dst.Clip(strip)
	if clip == nil || clip.Image == nil || clip.Image.Bounds().Empty() {
		return
	}
	ramp := bottomScrimRampImage()
	var op ggfx.DrawImageOptions
	op.Filter = ggfx.FilterLinear
	op.ColorScale.ScaleWithColor(f.bg)
	op.GeoM.Scale(strip.Size.W, strip.Size.H/float64(ramp.Bounds().Dy()))
	op.GeoM.Concat(clip.Geo(strip.Origin))
	clip.Image.DrawImage(ramp, &op)
}

// blendSidebarBottomWash blends the bottom stop of spaceWash(accent) over an
// opaque sidebar base colour.
func blendSidebarBottomWash(base, accent color.NRGBA) color.NRGBA {
	if accent.A == 0 {
		return base
	}
	// Matches spaceWash(accent) at t = 1.0: alpha = (accent.A/255) * 0.13 * 0.12.
	a := float64(accent.A) / 255 * 0.13 * 0.12
	mix := func(b, s uint8) uint8 {
		return uint8(math.Round(float64(b)*(1-a) + float64(s)*a))
	}
	return color.NRGBA{R: mix(base.R, accent.R), G: mix(base.G, accent.G), B: mix(base.B, accent.B), A: 0xff}
}

// bottomScrimRampImage is a shared 1x64 premultiplied white smoothstep ramp
// (3t² - 2t³, top transparent to bottom opaque) tinted at draw time to match
// the sidebar's bottom colour without allocating offscreen layers.
var bottomScrimRampImage = sync.OnceValue(func() *ggfx.Image {
	const h = 64
	px := image.NewRGBA(image.Rect(0, 0, 1, h))
	for y := range h {
		t := float64(y) / (h - 1)
		s := t * t * (3 - 2*t)
		v := uint8(math.Round(s * 255))
		px.SetRGBA(0, y, color.RGBA{R: v, G: v, B: v, A: v})
	}
	return ggfx.NewImageFromImage(px)
})

// agentsHeading is the agents' title, how many are listed, the sort and
// the view, and a button to start one in the scope.
func agentsHeading(m *model, v agentView, l agentList) ggui.Widget {
	count := widget.Box(widget.Text(fmt.Sprint(l.shown())).Size(11).Color(skin.Muted).NoWrap()).Pad(1, 6).Radius(9).Fill(skin.Surface2)
	sorts := make([]ui.MenuEntry, len(agentSorts))
	for i, by := range agentSorts {
		sorts[i] = ui.MenuItem(T(agentSortLabels[by]), func(ggui.UI) { m.sortAgentsBy(by) }).Checked(v.Sort == by)
	}
	sort := iconMenu(ui.MenuWith(toolFace("arrow-down-wide-narrow", T(agentSortButtons[v.Sort])), sorts...).
		Name(Tf("Sort: %s", T(agentSortLabels[v.Sort]))), 0)
	views := []ui.MenuEntry{ui.MenuLabel(T("Group"))}
	for _, by := range agentGroups {
		item := ui.MenuItem(T(agentGroupLabels[by]), func(ggui.UI) { m.setAgentView(func(p *prefs) { p.AgentGroup = by }) }).Checked(v.Group == by)
		if by == agentGroupFolder && l.section != nil && l.by != agentGroupFolder {
			item = item.Shortcut(T("with several folders"))
		}
		views = append(views, item)
	}
	views = append(views, ui.MenuSeparator(), ui.MenuLabel(T("Show")),
		ui.MenuItem(T("Detailed"), func(ggui.UI) { m.setAgentView(func(p *prefs) { p.AgentCompact = false }) }).Checked(!v.Compact),
		ui.MenuItem(T("Compact"), func(ggui.UI) { m.setAgentView(func(p *prefs) { p.AgentCompact = true }) }).Checked(v.Compact))
	summary := pick(l.by == agentGroupNone, T("List"), T(agentGroupLabels[l.by]))
	// Wide enough for a label and the hint beside it, at any interface scale.
	view := iconMenu(ui.MenuWith(toolFace("sliders-horizontal", ""), views...).Width(280*signal.Get(m.appearance).scale).Name(Tf("View: %s", summary)), 0)
	add := ui.Tooltip(ui.ButtonWith(icon("plus").Size(15), func(ggui.UI) { m.newInScope(l) }).Ghost().Pad(5).Radius(6).Name(T("New session")), T("New session"))
	return widget.Box(widget.Row(
		widget.Text(T("Agents")).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
		count,
		widget.Spacer(),
		widget.Shrinkable(sort),
		view,
		widget.EmptyBox().Size(1, 14).Fill(skin.Border),
		add,
	).Gap(2).Align(widget.AlignCenter)).Pad(10, 6, 8, 16)
}

// toolFace is a quiet button's face in the agents' heading: an icon, a
// label unless it is "", and a chevron.
func toolFace(glyph, label string) ggui.Widget {
	face := []ggui.Widget{icon(glyph).Size(13)}
	if label != "" {
		face = append(face, widget.Shrinkable(widget.Text(label).Size(12).Color(skin.Muted).NoWrap().Ellipsis()))
	}
	face = append(face, icon("chevron-down").Size(10).Color(skin.ExtraMuted))
	return widget.Box(widget.Row(face...).Gap(4).Align(widget.AlignCenter)).Pad(0, 6).Height(26)
}

// setAgentView changes how the sidebar lists agents. Which of them are together
// as a team depends on the grouping, so the tabs follow a change of it.
func (m *model) setAgentView(fn func(*prefs)) {
	group := signal.Peek(m.Prefs).AgentGroup
	signal.Update(m.Prefs, func(p prefs) prefs { fn(&p); return p })
	if signal.Peek(m.Prefs).AgentGroup != group {
		m.arrangeTabs()
	}
}

// newInScope starts a session where the scope is: in the folder picked,
// on this machine if it is there, else in the project's folder by
// default; with nothing picked, wherever the dialog says.
func (m *model) newInScope(l agentList) {
	g := l.section
	if g == nil {
		m.openNew("", "")
		return
	}
	if l.scope.Root != "" && g.Def != nil {
		if j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == l.scope.Root }); j >= 0 {
			m.openNew(m.rootLocation(*g, g.Def.Roots[j]))
			return
		}
	}
	m.openNew(m.groupLocation(*g))
}

// agentFilter picks the status the agents are of, each but All counting
// those of the scope. A cell is as wide as its label and count, and the
// cells share what the row has beyond that; in a sidebar too narrow for
// them the labels of those that count are cut short, All and the counts
// kept.
func agentFilter(m *model, current string, counts map[string]int) ggui.Widget {
	cells := make([]ggui.Widget, len(agentFilters))
	for i, f := range agentFilters {
		on := f == current
		label := widget.Text(T(agentFilterLabels[f])).Size(12).Color(pick[color.Color](on, skin.Fg, skin.Muted)).NoWrap()
		face := []ggui.Widget{label}
		if f != "" {
			face[0] = widget.Shrinkable(label.Ellipsis())
			face = append(face, widget.Text(fmt.Sprint(counts[f])).Size(11).Color(pick[color.Color](on, skin.Muted, skin.ExtraMuted)).NoWrap())
		}
		btn := ui.ButtonWith(widget.Box(widget.Center(widget.Row(face...).Gap(4).Align(widget.AlignCenter))).Height(26).Pad(0, 6),
			func(ggui.UI) { m.setAgentView(func(p *prefs) { p.AgentFilter = f }) }).Ghost().Pad(0).Radius(6).Name(T(agentFilterLabels[f]))
		var cell ggui.Widget = btn
		if on {
			cell = widget.Box(btn).Fill(skin.Surface3).Radius(6)
		}
		cells[i] = cell
		if f != "" {
			cells[i] = widget.Shrinkable(cell)
		}
	}
	return widget.Box(widget.Box(widget.Row(cells...).Gap(2).Justify(widget.SpaceBetween)).Pad(2).Radius(8).Fill(skin.Surface2)).Pad(0, 8, 6, 8)
}

// agentRows are the list's groups, each under a heading but the list's
// one, with the new sessions' tabs launches under or among them. slotLabels
// are the agent shortcuts' labels, reveal scrolls to the row being renamed, and
// opened to that of a new session as it opens.
func agentRows(m *model, v agentView, l agentList, launches, slotLabels []string, reveal *rowReveal, opened *launchReveal, drags agentDrags) ggui.Widget {
	if l.shown() == 0 && len(launches) == 0 {
		return widget.Box(widget.Center(muted(widget.Text(T("No agents here.")).Size(12.5)))).Pad(24, 12)
	}
	nodes, looks, folds := m.sessions.nodes(), m.spaces().Looks, signal.Get(m.sessions.Folds)
	signal.Get(ggui.Map(m.sessions.Conn, func(c connState) string { return c.Self.GetId() })) // whose agents are on this machine
	active := ggui.Derived(func(ggui.Read) string { return m.tabInView(m.layout.activeTab(), m.chrome.SidebarPage) })
	selected := func(id string) ggui.Readable[bool] {
		return ggui.Map(active, func(tab string) bool { return tab == id })
	}
	ids := slices.DeleteFunc(m.listedRows(l, launches), func(id string) bool { return slices.Contains(l.gone, id) })
	keys := agentSlotKeys(slotLabels, ids)
	return agentGroupRows(m, l, ids, launches, nodes, looks, folds, drags, "", func(id string, key agentRowKey) ggui.Widget {
		f, moving := foldOf(folds, id)
		known, on := m.sessions.follow(id), selected(id)
		title := ggui.Map(m.sessions.Titles, func(titles map[string]string) string { return titles[id] })
		var row ggui.Widget = ggui.Reactive(func() ggui.Widget {
			s := cmp.Or(signal.Get(known), f.info, &protocol.SessionInfo{Id: id})
			return agentRow(m, s, key, signal.Get(on), cmp.Or(signal.Get(title), f.title), agentTagOf(m, l, s, nodes), keys[id], v.Compact)
		})
		if moving {
			row = folding(row, f, !slices.Contains(l.gone, id))
		} else if ask := signal.Get(m.overlays.Renaming); ask.inRowOf("", id) {
			row = reveal.row(row, ask.Turn)
		}
		return row
	}, func(id string, key agentRowKey) ggui.Widget {
		return ggui.View(selected(id), func(on bool) ggui.Widget {
			return opened.row(launchRow(m, id, key, on, keys[id], v.Compact, agentRowButtons, m.selectSession), m.sessions.peekLaunch(id), on)
		})
	})
}

// agentGroupRows are l's groups, each under a heading but the list's one,
// their rows made by row and reordered within the group, and the new sessions
// launches where groupedRows has them, made by launch. ids are the rows listed,
// without the agents on their way out, which stay put, as does the one being
// renamed in window owner, whose text the pointer selects. One dropped on
// another project's group moves to that project.
func agentGroupRows(m *model, l agentList, ids, launches []string, nodes []*protocol.Node, looks map[string]projectLook, folds []rowFold, drags agentDrags, owner string, row, launch func(string, agentRowKey) ggui.Widget) ggui.Widget {
	listed := func(id string) bool { return slices.Contains(ids, id) }
	ask := signal.Get(m.overlays.Renaming)
	movable := func(id string) bool { return listed(id) && !ask.inRowOf(owner, id) }
	l = m.withLaunchGroups(l, launches)
	var shown []string // the rows of the groups so far
	dragged := map[string]bool{}
	var rows []ggui.Widget
	grouped, ownAt := m.groupedRows(l, launches)
	// The rows as a drag in group has them ordered, without the new sessions
	// whose place is none the user gave them: those in no group, and those the
	// list put in another by itself.
	order := func(group []string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
			if ownAt >= 0 && slices.Contains(grouped[ownAt], id) {
				return true
			}
			launch := m.sessions.peekLaunch(id)
			return launch != nil && !signal.Peek(launch.Placed) && !slices.Contains(group, id)
		})
	}
	groups := l.groups
	lined := false // whether the chats in no project are above, under their line
	for i, groupIDs := range grouped {
		var g agentGroup
		own := i == ownAt // the new sessions'
		if !own {
			g, groups = groups[0], groups[1:]
		}
		var group []ggui.Widget
		above := slices.Clone(shown)
		shown = append(shown, groupIDs...)
		loose := !own && l.loose(g)
		if loose && len(groupIDs) == 0 {
			continue // all folded away, with no heading to stay
		}
		switch {
		case i > 0 && (loose || own && l.by != agentGroupNone && !lined): // apart from the group above
			group = append(group, widget.Box(hline()).Pad(6, 10))
		case g.Pinned || l.by != agentGroupNone && !own && !loose:
			heading := agentGroupHeading(m, l, g, staying(g, folds), nodes, looks)
			if f, ok := groupFold(g, folds); ok {
				heading = folding(heading, f, true)
			}
			group = append(group, heading)
		}
		lined = lined || loose
		name := l.by + ":" + g.Key
		switch {
		case g.Pinned:
			name = "pinned"
		case own && l.by != agentGroupNone:
			name = "new"
		}
		drag := drags.of(name)
		dragged[name] = true
		drag.above, drag.below = agentDragSlop, agentDragSlop
		if l.byProject() {
			// Past its ends are the groups of other projects, which take the row,
			// or new sessions in none, which do not. Chats in no project that are
			// all folded away are not in between.
			next := i + 1
			if len(groups) > 0 && !own && l.loose(groups[0]) && len(grouped[next]) == 0 {
				next++
			}
			drag.above, drag.below = pick((own || loose) && i > 0, 0, pick(own || loose, agentDragSlop, agentHeadingSlop)), pick(next == len(grouped) || next == ownAt, agentDragSlop, 0)
		}
		at := slices.IndexFunc(l.sections, func(s sessionGroup) bool { return s.Key == g.Key })
		if own || g.Pinned || !l.byProject() {
			at = -1
		}
		var target sessionGroup
		if at >= 0 {
			target = l.sections[at]
			if loose {
				target.Sessions = nil
				for _, sec := range l.sections {
					if sec.None {
						target.Sessions = append(target.Sessions, sec.Sessions...)
					}
				}
			}
		}
		drops := &teamDrops{m: m, list: l, rows: func() []string { return order(groupIDs) }}
		kids := map[string]*agentDrag{}
		var stays func(id string)
		if at >= 0 { // back in its project's group, it is not to move to another
			stays = func(id string) {
				if isLaunchTab(id) {
					return
				}
				dest := target
				if loose {
					if j := slices.IndexFunc(l.sections, func(sec sessionGroup) bool {
						return sec.None && slices.ContainsFunc(sec.Sessions, func(o *protocol.SessionInfo) bool { return o.GetId() == id })
					}); j >= 0 {
						dest = l.sections[j]
					}
				}
				m.moveSession(id, dest)
			}
			drops.group, drops.stays = &target, stays
		}
		arrange := func(moved []string) {
			m.arrangeAgents(l.withFolded(mergeOrder(order(groupIDs), slices.DeleteFunc(moved, func(id string) bool { return !listed(id) }))))
		}
		// A team moves as one row of the group, its agents within it.
		teams := l.teams(groupIDs)
		var heads []string
		var in []ggui.Widget
		for _, team := range teams {
			id := team[0]
			heads = append(heads, id)
			key := agentRowKey{drag: drag, id: id}
			switch {
			case !slices.Contains(g.IDs, id):
				in = append(in, launch(id, key))
			case !l.leading(id):
				in = append(in, row(id, key))
			default:
				lead := row(id, key)
				if !l.unfolds {
					lead = teamLeadRow(m, lead, key, l.foldedUnder(id), len(team) > 1)
				}
				if len(team) == 1 {
					in = append(in, lead)
					continue
				}
				within := drags.of(name + ":" + id)
				dragged[name+":"+id] = true
				kids[id] = within
				within.above, within.below = agentTeamSlop, agentTeamSlop
				var rows []ggui.Widget
				for _, kid := range team[1:] {
					rows = append(rows, row(kid, agentRowKey{drag: within, id: kid}))
				}
				in = append(in, teamRows(lead, agentOrderRows(m, within, team[1:], rows, movable, arrange, stays), team, folds))
			}
		}
		list := agentOrderRows(m, drag, heads, in, movable, func(moved []string) {
			for _, id := range moved {
				if isLaunchTab(id) && at >= 0 {
					signal.Set(m.launchOf(id).Placed, true)
				}
			}
			if own {
				m.arrangeLaunches(l.withFolded(order(groupIDs)), slices.DeleteFunc(moved, func(id string) bool { return !listed(id) }))
				return
			}
			arrange(inTeams(moved, teams))
		}, stays)
		group = append(group, surface.Widget(&teamDropRows{teamDrops: drops, child: list, drag: drag, teams: teams, kids: kids}))
		w := ggui.Widget(widget.Column(group...).Gap(agentRowGap).Stretch())
		if at >= 0 {
			w = agentGroupDrop(m, w, target, groupIDs, drops, func(id string, foot float64) {
				others := slices.DeleteFunc(order(groupIDs), func(o string) bool { return o == id })
				to := 0
				if len(teams) == 0 { // all folded away: after the row above
					for _, o := range above {
						to = max(to, slices.Index(others, o)+1)
					}
				} else if at := min(drag.rowAt(foot), len(teams)); at < len(teams) {
					to = slices.Index(others, teams[at][0])
				} else {
					last := teams[at-1]
					to = slices.Index(others, last[len(last)-1]) + 1
				}
				m.arrangeAgents(l.withFolded(slices.Insert(others, max(to, 0), id)))
			})
		}
		rows = append(rows, w)
	}
	drags.keep(dragged)
	return widget.Column(rows...).Gap(agentRowGap).Stretch()
}

// staying is how many of the group's sessions are not on their way out.
func staying(g agentGroup, folds []rowFold) int {
	n := 0
	for _, id := range g.IDs {
		if f, moving := foldOf(folds, id); !moving || f.open {
			n++
		}
	}
	return n
}

// groupFold is the fold a group's heading goes with: that of a session
// coming back if there is one, and none while a row in the group stays put.
func groupFold(g agentGroup, folds []rowFold) (with rowFold, ok bool) {
	for _, id := range g.IDs {
		f, moving := foldOf(folds, id)
		if !moving {
			return rowFold{}, false
		}
		if !ok || f.open {
			with, ok = f, true
		}
	}
	return with, ok
}

// agentGroupHeading names a group of the list and says its count, with a line
// on to the end, where a machine's says how it is.
func agentGroupHeading(m *model, l agentList, g agentGroup, count int, nodes []*protocol.Node, looks map[string]projectLook) ggui.Widget {
	var lead ggui.Widget
	name, note := g.Key, ""
	switch {
	case g.Pinned:
		lead, name = icon("pin").Size(12).Color(skin.ExtraMuted), T("Pinned")
	case l.by == agentGroupFolder && l.section != nil:
		lead, name = hashMark(12), T("Elsewhere")
		if j, err := strconv.Atoi(g.Key); err == nil && l.section.Def != nil && j < len(l.section.Def.Roots) {
			name = l.section.Def.Roots[j].label()
		}
	case l.by == agentGroupFolder:
		lead = lookOf(looks, g.Key).glyph(12)
		if len(g.IDs) > 0 {
			name = cmp.Or(l.where[g.IDs[0]], name)
		} else if j := slices.IndexFunc(l.sections, func(s sessionGroup) bool { return s.Key == g.Key }); j >= 0 {
			name = groupName(l.sections[j]) // of new sessions only
		}
	case l.by == agentGroupMachine:
		n, up := nodeIn(nodes, g.Key)
		lead, name = icon(osIcon(n.GetOs())).Size(12).Color(skin.Muted), cmp.Or(n.GetName(), short(g.Key))
		switch {
		case n.GetSource() == "self":
			note = T("This machine")
		case up && reachable(n):
			note = T("Connected")
		default:
			note = T("Not reachable")
		}
	case l.by == agentGroupAgent:
		lead, name = agentGlyph(g.Key, skin.Muted).Size(12), cmp.Or(g.Key, "shell")
	case l.by == agentGroupStatus:
		st, _ := strconv.Atoi(g.Key)
		lead, name = widget.EmptyBox().Size(7, 7).Radius(3.5).Fill(statusColor(agentStatus(st))), T(agentStatusLabels[agentStatus(st)])
	}
	row := []ggui.Widget{
		lead,
		widget.Text(name).Size(12).Color(skin.Muted).NoWrap().Ellipsis(),
	}
	if len(g.IDs) > 0 {
		row = append(row, widget.Text(fmt.Sprint(count)).Size(12).Color(skin.ExtraMuted).NoWrap())
	}
	row = append(row, widget.Expanded(widget.EmptyBox().Height(1).Fill(skin.Surface3)))
	if note != "" {
		row = append(row, widget.Text(note).Size(11).Color(skin.ExtraMuted).NoWrap())
	}
	return widget.Box(widget.Row(row...).Gap(6).Align(widget.AlignCenter)).Pad(8, 10, 4, 10)
}

// statusColor is the colour of a status's dot.
func statusColor(s agentStatus) color.Color {
	switch s {
	case agentWaiting:
		return skin.DotWaiting
	case agentWorking:
		return skin.DotRunning
	case agentDone:
		return skin.DotDone
	}
	return skin.DotExited
}

// osIcon is the mark of an operating system, as a node names its own.
func osIcon(goos string) string {
	switch goos {
	case "darwin", "ios":
		return "os-macos"
	case "windows":
		return "os-windows"
	case "linux", "android", "freebsd", "openbsd", "netbsd":
		return "os-linux"
	}
	return "monitor"
}

// agentTag is what a row says of where its session is, beyond its group.
type agentTag struct {
	Where  string // its folder, or its project
	Host   string // its machine, "" when its group says
	OS     string
	Here   bool     // the machine is this one
	InTeam bool     // it is under the agent that leads its team
	InCard bool     // it is a row of an open team, whose card has some of its margin
	Folded []string // the agents of its own team, while that is folded
}

// side is the margin in the row, before its icon and after its end.
func (t agentTag) side() float64 { return pick(t.InCard, agentRowSide-teamFrameSide, agentRowSide) }

// agentTagOf is session s's tag in list l.
func agentTagOf(m *model, l agentList, s *protocol.SessionInfo, nodes []*protocol.Node) agentTag {
	t := agentTag{InTeam: l.leads[s.GetId()] != "", Folded: l.foldedUnder(s.GetId())}
	t.InCard = t.InTeam || l.carded(s.GetId())
	if l.by != agentGroupFolder {
		t.Where = l.where[s.GetId()]
	}
	if l.by != agentGroupMachine {
		n, _ := nodeIn(nodes, s.GetNodeId())
		t.Host, t.OS, t.Here = nodeName(nodes, s.GetNodeId()), n.GetOs(), m.onThisMachine(s.GetNodeId())
	}
	return t
}

// agentRow is a session in the agents list: its agent's icon, its title
// and when it last said something, or how long its job is to take yet, and under them where it is, its ID and
// its branch, or in a compact row, after the title, the first of where it
// is and its machine, if not this one. rowKey is its identity, and
// key the shortcut that goes to it, "" for none. Its dot is at the end, and
// on hover a pin and a button that closes it. While it is renamed its title
// is a field, and nothing else in it takes the pointer.
func agentRow(m *model, s *protocol.SessionInfo, rowKey agentRowKey, selected bool, title string, tag agentTag, key string, compact bool) ggui.Widget {
	id := s.GetId()
	label := sessionTitle(s, title)
	titleText := widget.Text(label).Size(pick(compact, 13.0, 13.5)).NoWrap().Ellipsis()
	if !compact {
		titleText.Weight(ggui.WeightMedium)
	}
	line := &agentHead{title: foldedTeam(m, titleText, tag.Folded)}
	if compact {
		switch {
		case tag.Where != "":
			line.tag = widget.Text(tag.Where).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
		case tag.Host != "" && !tag.Here:
			line.tag = widget.Row(
				icon(osIcon(tag.OS)).Size(10).Color(skin.ExtraMuted),
				widget.Shrinkable(widget.Text(tag.Host).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()),
			).Gap(3).Align(widget.AlignCenter)
		}
	}
	printed := ggui.Map(m.sessions.Printed, func(p map[string]time.Time) time.Time { return p[id] })
	line.when = ggui.Reactive(func() ggui.Widget {
		m.sessions.minute()
		if left := jobLeftText(m, id); left != nil {
			return left
		}
		t := signal.Get(printed)
		if t.IsZero() || s.GetState() != protocol.StateRunning {
			return widget.EmptyBox()
		}
		return widget.Text(ago(t)).Size(11).Color(skin.ExtraMuted).NoWrap()
	})
	if key != "" {
		line.key = agentKeyHint(key)
	}
	var head ggui.Widget = surface.Widget(line)
	ask := signal.Get(m.overlays.Renaming)
	editing := ask.inRowOf("", id)
	if editing {
		head = renameField(m, ask, compact)
	}
	lines := []ggui.Widget{head}
	if !compact {
		lines = append(lines, agentMeta(s, tag))
	}
	hover := ggui.State(false)
	end := ggui.If(hover, func() ggui.Widget {
		pin := pick(m.pinned(id), T("Unpin"), T("Pin to top"))
		return widget.Row(
			ui.Tooltip(ui.ButtonWith(icon("pin").Size(13).Color(pick[color.Color](m.pinned(id), skin.DotWaiting, skin.Muted)), func(ggui.UI) { m.togglePin(id) }).
				Ghost().Pad(3).Radius(4).Name(pin), pin),
			ui.ButtonWith(icon("x").Size(13), func(ggui.UI) { m.askKill(id) }).Ghost().Pad(3).Radius(4).Name(Tf("Close %s", label)),
		).Gap(0).Align(widget.AlignCenter)
	}).Else(func() ggui.Widget {
		return widget.Box(widget.Center(surface.Widget(&activityDot{state: m.dotFor(id)}))).Size(rowButtonSize, rowButtonSize)
	})
	content := widget.Row(
		sessionProfileAvatar(m, s, compact),
		widget.Expanded(widget.Column(lines...).Gap(3).Stretch()),
		rowEnd(end, agentRowButtons),
	).Gap(pick(compact, 8.0, 10.0)).Align(widget.AlignCenter)
	if editing {
		return renamingRow(content, pick(compact, 5.0, 8.0))
	}
	btn := ui.ButtonWith(content, func(ggui.UI) { m.selectSession(id) }).Ghost().Pad(pick(compact, 5.0, 8.0), tag.side()).Radius(8).Name(label).Key(rowKey)
	var w ggui.Widget = sessionMenu(m, btn, id, label, false).Key(rowKey.ofMenu())
	w = rowProgress(m, id, "sidebar", tag.InTeam, w)
	if selected {
		w = widget.Box(w).Fill(skin.SidebarSel).Radius(8)
	}
	return widget.Pointer(w).OnHover(signal.Setter(hover))
}

// rowButtonSize is the side of a button at a row's end, and of the dot shown
// in its place, and agentRowButtons how many an agent's row has on hover.
const (
	rowButtonSize   = 19.0
	agentRowButtons = 2
	agentRowSide    = 10.0 // the margin at either side in a row
)

// rowEnd is a row's end with room for its buttons kept while they are hidden,
// so that what is before it, as the shortcut, stays put as they come and go.
func rowEnd(end ggui.Widget, buttons int) ggui.Widget {
	return widget.Box(widget.Row(end).Justify(widget.JustifyEnd).Align(widget.AlignCenter)).Width(rowButtonSize * float64(buttons))
}

// agentHead is the first line of an agent's row: its title, and at the end
// its tag, when it last said something and its shortcut. On a line too narrow
// for all of them the title keeps agentTitleMin, or its own width if less: the
// tag gives way first, cut and then left out, then the time. The shortcut stays,
// cut only when it would take more than half the line.
type agentHead struct {
	title          ggui.Widget
	tag, when, key ggui.Widget // nil for none

	parts []agentHeadPart
}

type agentHeadPart struct {
	w ggui.Widget
	r ggui.Rect // from the line's start
}

// The least widths are at the text's own size, and grow with it.
const (
	agentTitleMin = 72.0
	agentTagMin   = 32.0 // a tag cut shorter says nothing
	agentTagMax   = 90.0
	agentHeadGap  = 8.0
)

// agentHeadTaken is the room a part w wide takes with the gap before it.
func agentHeadTaken(w float64) float64 { return pick(w > 0, w+agentHeadGap, 0) }

// fitAgentHead divides a line between parts of these natural widths, of text
// drawn at scale: the room for the tag and for the shortcut, 0 to leave it out,
// and whether the time is shown. The title has the rest.
func fitAgentHead(line, title, tag, when, key, scale float64) (tagRoom, keyRoom float64, timed bool) {
	keyRoom = min(key, max(line/2-agentHeadGap, 0))
	left := line - agentHeadTaken(keyRoom) - min(title, agentTitleMin*scale)
	if left < agentHeadTaken(when) {
		return 0, keyRoom, false
	}
	left -= agentHeadTaken(when)
	full := min(tag, agentTagMax)
	if room := min(full, left-agentHeadGap); room >= min(full, agentTagMin*scale) {
		return room, keyRoom, true
	}
	return 0, keyRoom, true
}

func (h *agentHead) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	free := ggui.Constraints{MaxW: math.Inf(1), MaxH: c.MaxH}
	size := func(w ggui.Widget) ggui.Size {
		if w == nil {
			return ggui.Size{}
		}
		return ggui.MeasureWidget(w, free, env)
	}
	when, key, tag := size(h.when), size(h.key), size(h.tag)
	title := ggui.MeasureWidget(h.title, ggui.Constraints{MaxW: c.MaxW, MaxH: c.MaxH}, env)
	tagW, keyW, timed := fitAgentHead(c.MaxW, title.W, tag.W, when.W, key.W, env.TextScale())
	if !timed {
		when = ggui.Size{}
	}
	cut := func(w ggui.Widget, s ggui.Size, room float64) ggui.Size {
		switch {
		case room >= s.W:
			return s
		case room <= 0:
			return ggui.Size{}
		}
		return ggui.MeasureWidget(w, ggui.Constraints{MaxW: room, MaxH: c.MaxH}, env)
	}
	tag, key = cut(h.tag, tag, tagW), cut(h.key, key, keyW)
	left := c.MaxW
	for _, s := range []ggui.Size{tag, when, key} {
		left -= agentHeadTaken(s.W)
	}
	left = max(left, 0)
	title = ggui.MeasureWidget(h.title, ggui.Constraints{MinW: left, MaxW: left, MaxH: c.MaxH}, env)

	h.parts = h.parts[:0]
	height := max(title.H, tag.H, when.H, key.H)
	var x float64
	put := func(w ggui.Widget, s ggui.Size) {
		if s.W > 0 {
			h.parts = append(h.parts, agentHeadPart{w, ggui.Rct(ggui.Pt(x, (height-s.H)/2), s)})
			x += s.W + agentHeadGap
		}
	}
	put(h.title, title)
	put(h.tag, tag)
	put(h.when, when)
	put(h.key, key)
	return c.Constrain(ggui.Sz(c.MaxW, height))
}

func (h *agentHead) Paint(dst *ggui.Canvas, r ggui.Rect) {
	for _, p := range h.parts {
		dst.Paint(p.w, ggui.Rct(r.Origin.Add(p.r.Origin), p.r.Size))
	}
}

// agentKeyHint says in an agent's row the shortcut that goes to it.
func agentKeyHint(key string) ggui.Widget {
	return widget.Text(key).Size(11).Color(skin.Muted).NoWrap().Ellipsis()
}

// agentMeta is a detailed row's second line, from its left edge: where
// its session is, its machine and ID, and at the end its branch and its
// tasks. The machine and ID show whole or not at all: on a line too
// narrow for both only the machine shows, and on one too narrow for that
// neither does, rather than crowd into what is left.
func agentMeta(s *protocol.SessionInfo, tag agentTag) ggui.Widget {
	quiet := func(t string) *widget.TextWidget { return widget.Text(t).Size(12).Color(skin.ExtraMuted).NoWrap() }
	var where []ggui.Widget
	if tag.Where != "" {
		where = append(where, quiet(tag.Where).Ellipsis())
	}
	// after is what follows where it is: a dot first when there is one.
	after := func(parts ...ggui.Widget) ggui.Widget {
		if tag.Where != "" {
			parts = append([]ggui.Widget{quiet("·")}, parts...)
		}
		return widget.Row(parts...).Gap(4).Align(widget.AlignCenter)
	}
	id := short(s.GetId())
	fits := []ggui.Widget{after(quiet(id))}
	if tag.Host != "" {
		osGlyph := func() ggui.Widget { return icon(osIcon(tag.OS)).Size(11).Color(skin.ExtraMuted) }
		fits = []ggui.Widget{after(osGlyph(), quiet(tag.Host+" ·"), quiet(id)), after(osGlyph(), quiet(tag.Host))}
	}
	where = append(where, surface.Widget(&firstFit{options: fits}))
	line := []ggui.Widget{widget.Expanded(widget.Row(where...).Gap(4).Align(widget.AlignCenter))}
	if s.GetBranch() != "" {
		line = append(line, widget.Row(
			icon("git-branch").Size(11).Color(skin.ExtraMuted),
			widget.Box(widget.Text(s.GetBranch()).Size(12).Color(skin.ExtraMuted).NoWrap().Ellipsis()).MaxWidth(110),
		).Gap(3).Align(widget.AlignCenter))
	}
	if chip := worktreeSetupChip(s); chip != nil {
		line = append(line, chip)
	}
	if badge := tasksBadge(s); badge != nil {
		line = append(line, badge)
	}
	return widget.Row(line...).Gap(8).Align(widget.AlignCenter)
}

// firstFit shows the first of its options that fits at its full width.
// When none does it shows nothing and is vacant, so a row leaves out the
// gap beside it.
type firstFit struct {
	options []ggui.Widget
	shown   ggui.Widget
}

func (f *firstFit) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f.shown = nil
	for _, o := range f.options {
		if ggui.MeasureWidget(o, ggui.Constraints{MaxW: math.Inf(1), MaxH: c.MaxH}, env).W <= c.MaxW {
			f.shown = o
			return ggui.MeasureWidget(o, c, env)
		}
	}
	return c.Constrain(ggui.Size{})
}

func (f *firstFit) Vacant() bool { return f.shown == nil }

func (f *firstFit) Baseline() (float64, bool) {
	if f.shown == nil {
		return 0, false
	}
	return ggui.BaselineOf(f.shown)
}

func (f *firstFit) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if f.shown != nil {
		dst.Paint(f.shown, r)
	}
}
