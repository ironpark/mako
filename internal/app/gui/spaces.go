package gui

import (
	"cmp"
	"context"
	"encoding/json"
	"image/color"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// Spaces: the sidebar's sessions divided by project, as views of them. A
// project section is in one space: the one it was moved to, else the
// first holding an owner of its repositories, else the default one; see
// placeOf. The space of every session, first unless left out, shows
// every section. A space's colour washes the sidebar faintly while it
// shows. A swipe of two fingers across the sidebar moves to the space
// beside.

// space is a named set of project sections.
type space struct {
	ID    string `json:"id"` // what it is shown by, and its tabs and panes kept by
	Name  string `json:"name"`
	Color string `json:"color,omitempty"` // among lookColors, by name; none unless set
	// Owners place a section none of the spaces was moved to in the first
	// space holding one of its owners.
	Owners []string `json:"owners,omitempty"`
	// Projects are the sections moved to the space, by ID: in the first
	// space listing one, whatever its owners. Hidden are those older
	// windows left out of the space though its owners hold them, which no
	// owner of its places there.
	Projects []string `json:"projects,omitempty"`
	Hidden   []string `json:"hidden,omitempty"`
	// Sessions are those kept in the space whichever their section is in,
	// by shared.SessionKey; see sessionspace.go.
	Sessions []string `json:"sessions,omitempty"`
	// Layout names the window layout document the space shows; "" for
	// the default (winsync.go).
	Layout string `json:"layout,omitempty"`
}

// color is the space's colour; nil for none.
func (sp space) color() color.Color {
	if i := lookColorIndex(sp.Color); i >= 0 {
		return lookColors[i].Color
	}
	return nil
}

// spaceList is the spaces, and whether the space of every session is among
// them: part of the workspace (workspace.go), which writes them down and
// shares them with the other nodes.
type spaceList struct {
	Spaces []space `json:"spaces,omitempty"`
	// NoAll leaves the space of every session out, while there are others.
	NoAll bool `json:"no_all,omitempty"`
	// Default is the ID of the space a section goes to that nothing else
	// places; the first when it names none.
	Default string `json:"default_space,omitempty"`
	// Projects are the folders the user put together or named; see
	// projects.go.
	Projects []project `json:"projects,omitempty"`
	// Names are the names given to the sections the sidebar groups itself,
	// by their keys.
	Names map[string]string `json:"names,omitempty"`
	// Looks are the icons and colours of the project sections, by their
	// IDs; see projectlook.go.
	Looks map[string]projectLook `json:"looks,omitempty"`
	// PinnedProjects are the projects, and folders of them, and Pinned the
	// sessions, the sidebar lists first.
	PinnedProjects []scopeKey `json:"pinned_projects,omitempty"`
	Pinned         []string   `json:"pinned,omitempty"`
	// ArchivedProjects and Archived are the same of what is archived; see
	// archive.go.
	ArchivedProjects []scopeKey `json:"archived_projects,omitempty"`
	Archived         []string   `json:"archived,omitempty"`
	// WindowLayouts are the window layout documents, by name, as their
	// JSON; see winsync.go.
	WindowLayouts map[string]json.RawMessage `json:"window_layouts,omitempty"`
}

// spaceSet is the spaces with the one the window shows, by index: 0 for
// every session, then the spaces in order. The window keeps the one shown
// by its ID, so the spaces changing on another node shows the same space
// still, or every session once it is gone.
type spaceSet struct {
	spaceList
	Space int
}

// spaceSetOf is list with the space whose ID is shown, or the first there
// is.
func spaceSetOf(list spaceList, shown string) spaceSet {
	p := spaceSet{spaceList: list}
	i := slices.IndexFunc(list.Spaces, func(sp space) bool { return sp.ID == shown })
	p.Space = max(i+1, p.firstSpace())
	return p
}

// spacesNow is the spaces, and the one shown, as they are.
func (m *model) spacesNow() spaceSet { return signal.Peek(m.spaceSet) }

// spaces is spacesNow, followed by the reactive context reading it.
func (m *model) spaces() spaceSet { return signal.Get(m.spaceSet) }

// allSpace is the index of the space of every session.
const allSpace = 0

// spaceOf is the space at index i, 0 for every session; ok is false for
// that one, which holds no owners of its own.
func (p spaceSet) spaceOf(i int) (sp space, ok bool) {
	if i <= allSpace || i > len(p.Spaces) {
		return space{}, false
	}
	return p.Spaces[i-1], true
}

// firstSpace is the index of the first space shown: that of every
// session, unless it is left out for the others.
func (p spaceSet) firstSpace() int {
	if p.NoAll && len(p.Spaces) > 0 {
		return allSpace + 1
	}
	return allSpace
}

// hasSpace reports whether there is a space at index i: the first shown
// through the last.
func (p spaceSet) hasSpace(i int) bool { return i >= p.firstSpace() && i <= len(p.Spaces) }

// lacks reports whether the space the layout key is of is not there, as one
// deleted.
func (p spaceSet) lacks(key string) bool {
	space := keySpace(key)
	return spaceIndex(p.Spaces, space) < 0 && (space != allSpaceID || !p.hasSpace(allSpace))
}

// spaceName is the name the sidebar shows for space i.
func (p spaceSet) spaceName(i int) string {
	sp, ok := p.spaceOf(i)
	if !ok {
		return T("All sessions")
	}
	return cmp.Or(sp.Name, Tf("Space %d", i))
}

// setSpace shows space i in the sidebar, as far as there is one.
func (m *model) setSpace(i int) {
	set := m.spacesNow()
	id := set.spaceID(min(max(i, set.firstSpace()), len(set.Spaces)))
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = id; return p })
}

// moveSpace shows the space by beside the one shown, as far as there is
// one: 1 the next, -1 the one before.
func (m *model) moveSpace(by int) { m.setSpace(m.spacesNow().Space + by) }

// updateSpaces changes the spaces, on a copy so the list they were stays
// as it was.
func (m *model) updateSpaces(fn func([]space) []space) {
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		spaces := slices.Clone(l.Spaces)
		for i := range spaces {
			spaces[i].Owners = slices.Clone(spaces[i].Owners)
			spaces[i].Projects = slices.Clone(spaces[i].Projects)
			spaces[i].Hidden = slices.Clone(spaces[i].Hidden)
			spaces[i].Sessions = slices.Clone(spaces[i].Sessions)
		}
		l.Spaces = fn(spaces)
		return l
	})
}

// updateSpace changes the space of ID id, as updateSpaces does.
func (m *model) updateSpace(id string, fn func(*space)) {
	m.updateSpaces(func(spaces []space) []space {
		if i := slices.IndexFunc(spaces, func(sp space) bool { return sp.ID == id }); i >= 0 {
			fn(&spaces[i])
		}
		return spaces
	})
}

// toggleOwner adds owner to the space of ID id, or takes it out.
func (m *model) toggleOwner(id, owner string) {
	m.updateSpace(id, func(sp *space) { sp.Owners = toggled(sp.Owners, owner) })
}

// newSpace adds a space holding owners and shows it.
func (m *model) newSpace(name string, owners ...string) { m.newSpaceOf(name, owners) }

// newSpaceOf adds a space holding owners, moves what groups list to it and
// shows it.
func (m *model) newSpaceOf(name string, owners []string, groups ...sessionGroup) {
	sp := space{ID: newSpaceID(), Name: name, Owners: owners}
	sections, sessions := contents(groups)
	m.updateSpaces(func(spaces []space) []space { return append(spaces, sp) })
	m.moveTo(sp.ID, sections, sessions)
	m.setSpace(len(signal.Peek(m.Spaces).Spaces))
}

// addSpace adds sp after the others, with the sections of IDs keys moved
// to it.
func (m *model) addSpace(sp space, keys ...string) {
	m.updateSpaces(func(spaces []space) []space { return append(spaces, sp) })
	m.moveToSpace(sp.ID, keys...)
}

// shiftSpace moves the space of ID id to index to among the spaces, or as
// near to it as there is.
func (m *model) shiftSpace(id string, to int) {
	m.updateSpaces(func(spaces []space) []space {
		from := spaceIndex(spaces, id)
		if from < 0 {
			return spaces
		}
		sp := spaces[from]
		spaces = slices.Delete(spaces, from, from+1)
		return slices.Insert(spaces, min(max(to, 0), len(spaces)), sp)
	})
}

// spaceMark is a dot of a space's colour, as menus and its settings mark
// it with; room for one when it has none.
func spaceMark(sp space) ggui.Widget {
	c := sp.color()
	if c == nil {
		return widget.EmptyBox().Size(8, 8).Radius(4).Border(1.2, skin.ExtraMuted)
	}
	return sizedDot(8, c)
}

// spaceTint is the colour of the space shown, easing from one space's to
// the next's; clear for a space of none. It needs an owner, as a tween
// does.
func spaceTint(m *model) ggui.Readable[color.NRGBA] {
	target := ggui.Derived(func(read ggui.Read) color.NRGBA {
		p := m.spaces()
		sp, _ := p.spaceOf(p.Space)
		if c := sp.color(); c != nil {
			return color.NRGBAModel.Convert(c).(color.NRGBA)
		}
		return color.NRGBA{}
	})
	return ggui.TweenOfWith(target, motionDuration, func(a, b color.NRGBA, t float64) color.NRGBA {
		// To or from none, only the alpha moves: the hue stays the space's.
		if a.A == 0 {
			a.R, a.G, a.B = b.R, b.G, b.B
		}
		if b.A == 0 {
			b.R, b.G, b.B = a.R, a.G, a.B
		}
		at := func(x, y uint8) uint8 { return uint8(math.Round(float64(x) + (float64(y)-float64(x))*t)) }
		return color.NRGBA{at(a.R, b.R), at(a.G, b.G), at(a.B, b.B), at(a.A, b.A)}
	})
}

// spaceWash is the faint wash of a space's colour c down the sidebar,
// from its very top: strongest there, thinning along a curve rather than
// a line, so it has no edge where it fades; none for a clear c.
func spaceWash(c color.NRGBA) ggui.Gradient {
	if c.A == 0 {
		return ggui.Gradient{}
	}
	const steps = 8
	stops := make([]ggui.GradientStop, steps+1)
	for i := range stops {
		t := float64(i) / steps
		a := float64(c.A) / 255 * 0.13 * (0.12 + 0.88*(1-t)*(1-t))
		stops[i] = ggui.GradientStop{Offset: t, Color: color.NRGBA{c.R, c.G, c.B, uint8(math.Round(a * 255))}}
	}
	return ggui.LinearGradient(math.Pi/2, stops...)
}

// knownOwners are the owners the sidebar's sessions and kept folders say
// their repositories have, by name and then host.
func knownOwners(sessions []*protocol.SessionInfo, projects []keptProject) []string {
	var owners []string
	for _, s := range sessions {
		owners = append(owners, s.GetOwner())
	}
	for _, r := range projects {
		owners = append(owners, r.Owner)
	}
	owners = slices.DeleteFunc(owners, func(o string) bool { return o == "" })
	slices.SortFunc(owners, compareOwners)
	return slices.Compact(owners)
}

// compareOwners orders owners by name, and one name's services by host.
func compareOwners(a, b string) int {
	na, ha := ownerName(a)
	nb, hb := ownerName(b)
	return cmp.Or(cmp.Compare(strings.ToLower(na), strings.ToLower(nb)), cmp.Compare(ha, hb))
}

// spaceSwitcher is the sidebar heading's title: the space shown, and a
// menu of the others.
func spaceSwitcher(m *model) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		p := m.spaces()
		current := p.Space
		items := make([]ui.MenuEntry, 0, len(p.Spaces)+3)
		for i := p.firstSpace(); i <= len(p.Spaces); i++ {
			item := ui.MenuItem(p.spaceName(i), func(ggui.UI) { m.setSpace(i) }).Checked(i == current)
			if sp, ok := p.spaceOf(i); ok {
				item = item.Leading(spaceMark(sp))
			}
			items = append(items, item)
		}
		items = append(items, ui.MenuSeparator(),
			ui.Submenu(T("Open in new window"), openSpaceWindowItems(m, p)...),
			ui.MenuItem(T("Edit spaces…"), func(ggui.UI) { m.openSettings("spaces") }))
		parts := []ggui.Widget{
			widget.Text(p.spaceName(current)).Size(14).Weight(ggui.WeightSemibold).NoWrap().Ellipsis(),
			icon("chevron-down").Size(13).Color(skin.Muted),
		}
		if sp, _ := p.spaceOf(current); sp.color() != nil {
			parts = append([]ggui.Widget{widget.Box(spaceMark(sp)).Pad(0, 2, 0, 0)}, parts...)
		}
		title := widget.Row(parts...).Gap(4).Align(widget.AlignCenter)
		return iconMenu(ui.MenuWith(title, items...).Name(T("Spaces")), 2)
	})
}

// spaceDotsFoot is how far the dots' buttons are above the foot of the
// sidebar's agents, and spaceDotsCover how much of it the dots take: up to
// just above the dots, which are in the middle of their buttons.
const (
	spaceDotsFoot  = 6.0
	spaceDotsSide  = 22.0
	spaceDotsCover = spaceDotsFoot + spaceDotsSide/2 + 7
)

// showsDots is whether there is more than one space to go between.
func (p spaceSet) showsDots() bool { return len(p.Spaces) > p.firstSpace() }

// spaceDots float at the foot of the sidebar's agents, outside the swipe
// that moves them, while there is more than one space: a dot for each, the one shown drawn long and bright.
func spaceDots(m *model) ggui.Widget {
	// The dots are made again as spaces come, go or are renamed, not as
	// the current one changes, which each dot follows itself.
	type dotList struct {
		First  int
		Names  []string
		Colors []color.Color
	}
	list := ggui.Derived(func(read ggui.Read) dotList {
		p := m.spaces()
		l := dotList{First: p.firstSpace()}
		if !p.showsDots() {
			return l
		}
		for i := l.First; i <= len(p.Spaces); i++ {
			sp, _ := p.spaceOf(i)
			l.Names = append(l.Names, p.spaceName(i))
			l.Colors = append(l.Colors, sp.color())
		}
		return l
	}).WithEqual(deepEqual)
	current := ggui.Derived(func(read ggui.Read) int { return m.spaces().Space })
	return ggui.View(list, func(l dotList) ggui.Widget {
		if len(l.Names) == 0 {
			return widget.EmptyBox()
		}
		var dots []ggui.Widget
		for j, name := range l.Names {
			i := l.First + j
			dots = append(dots, ui.ButtonWith(spaceDot(current, i, l.Colors[j]), func(ggui.UI) { m.setSpace(i) }).Ghost().Pad(0).Radius(6).Name(name))
		}
		return widget.Row(dots...).Gap(2).Align(widget.AlignCenter)
	})
}

// spaceDot is space i's dot: a pill while it is the current space, which
// grows from a dot, and brightens, as the space comes in, and shrinks back
// as it goes; in the space's colour c while it is, unless it has none.
func spaceDot(current ggui.Readable[int], i int, c color.Color) ggui.Widget {
	var lit color.Color = skin.Muted
	if c != nil {
		lit = c
	}
	return ggui.Component(func(ggui.Build) ggui.Widget {
		on := ggui.TweenOf(ggui.Map(current, func(c int) float64 { return pick(c == i, 1.0, 0.0) }), motionDuration).Easing(ggui.EaseOut)
		return ggui.View(on, func(t float64) ggui.Widget {
			w := 6 + 10*t
			pill := widget.Stack(
				widget.EmptyBox().Size(w, 6).Radius(3).Fill(skin.Surface3),
				widget.Opacity(widget.EmptyBox().Size(w, 6).Radius(3).Fill(lit), t),
			)
			return widget.Box(widget.Center(pill)).Size(spaceDotsSide, spaceDotsSide)
		})
	})
}

// The trackpad swipe that moves between spaces. The list follows the
// fingers, pixel for pixel, or swipePixels to a wheel's unit; when they lift
// past swipeCommit of its width, or swipeFar of a wide one, it moves to the
// space beside, and short of that springs back.
// Past the first or last space the list gives only swipeEdge of the way. A
// scroll that says nothing of the fingers, a wheel's, ends at a pause of
// swipeGap.
const (
	swipePixels = 10
	swipeCommit = 0.15
	swipeFar    = 48
	swipeEdge   = 0.3
	swipeGap    = 200 * time.Millisecond
	swipeSettle = 220 * time.Millisecond
)

// spaceSwipe is a two-finger swipe across the sidebar, moving its list
// between spaces. Its slide is the list that moves; pageSwipe has where it
// is taken.
type spaceSwipe struct {
	can  func(by int) bool // whether there is a space that way
	move func(by int)      // shows the space that way
	post func(func())      // runs work on the UI goroutine

	drag     float64   // where the fingers have the list, while active
	active   bool      // a gesture is moving the list
	vertical bool      // the gesture began down the list, and scrolls it
	last     time.Time // the latest scroll
	at       ggui.Rect // the list, as last painted
	rest     func()    // told as the list comes to rest, if set
	commit   int       // a move made, for the list to come in at the next paint
	settle   ggui.Motion
	// moving is set while the list is off its place, so the lists beside
	// it are made only then.
	moving *ggui.StateValue[bool]
}

func newSpaceSwipe(m *model) *pageSwipe {
	s := newPageSwipe(m, func(by int) bool {
		p := m.spacesNow()
		return p.hasSpace(p.Space + by)
	}, m.moveSpace)
	s.alone = true
	return s
}

// slide is the list of the space shown, moved as the swipe has it, with
// the list of the space it moves toward, prev or next, beside it.
func (s *spaceSwipe) slide(prev, cur, next ggui.Widget) ggui.Widget {
	return surface.Widget(&swipeSlide{s: s, prev: prev, cur: cur, next: next})
}

// scroll takes a scroll of the fingers across, until they lift, and
// leaves the rest.
func (s *spaceSwipe) scroll(d ggui.Point, phase ggui.ScrollPhase, pixels bool) bool {
	now := time.Now()
	gap := now.Sub(s.last) > swipeGap
	s.last = now
	switch phase {
	case ggui.ScrollPhaseMomentum, ggui.ScrollPhaseMomentumEnded:
		// What the fingers threw goes on down the list, not across it.
		return false
	case ggui.ScrollPhaseBegan:
		s.vertical = false
	case ggui.ScrollPhaseNone, ggui.ScrollPhaseEnded:
		if gap {
			s.vertical = false
		}
	}
	if !s.active && (s.vertical || math.Abs(d.X) <= math.Abs(d.Y)) {
		s.vertical = s.vertical || d != (ggui.Point{})
		return false // scrolling the list
	}
	if !s.active {
		s.active = true
		signal.Set(s.moving, true)
		s.drag = s.settle.Value(ggui.FrameTime())
		if phase == ggui.ScrollPhaseNone {
			s.watchEnd()
		}
	}
	step := d.X
	if !pixels {
		step *= swipePixels
	}
	// Fingers to the left, d.X below 0, bring the next space in.
	if !s.can(pick(s.drag+step < 0, 1, -1)) {
		step *= swipeEdge
	}
	s.drag += step
	// A frame's scrolls come as one, in the phase of the last: after a slow
	// frame the lift brings the movement before it, even all of the swipe.
	if phase == ggui.ScrollPhaseEnded {
		s.release()
	}
	return true
}

// watchEnd releases a gesture whose scrolls say nothing of the fingers
// once they pause, which brings no event of its own.
func (s *spaceSwipe) watchEnd() {
	time.AfterFunc(swipeGap, func() {
		s.post(func() {
			switch {
			case !s.active:
			case time.Since(s.last) >= swipeGap:
				s.release()
			default:
				s.watchEnd()
			}
		})
	})
}

// release ends the gesture: on to the space it was dragged toward if it
// went far enough, or back. The list settles at the next paint.
func (s *spaceSwipe) release() {
	s.active = false
	by := pick(s.drag < 0, 1, -1)
	if w := s.at.Size.W; w > 0 && math.Abs(s.drag) >= min(w*swipeCommit, swipeFar) && s.can(by) {
		s.commit = by
		s.move(by)
	}
}

// offset is where the list is drawn at now, across.
func (s *spaceSwipe) offset(now time.Time) float64 {
	switch {
	case s.active:
		return s.drag
	case s.commit != 0:
		// The next space's list comes in from the side the fingers left,
		// from as far as the old one had gone.
		s.settle.MoveTo(s.drag+float64(s.commit)*s.at.Size.W, now, 0)
		s.settle.MoveTo(0, now, swipeSettle)
		s.commit = 0
	case s.drag != 0:
		s.settle.MoveTo(s.drag, now, 0)
		s.settle.MoveTo(0, now, swipeSettle)
	}
	s.drag = 0
	x := s.settle.Value(now)
	if x == 0 && signal.Peek(s.moving) {
		s.post(func() {
			if s.active || s.commit != 0 {
				return
			}
			signal.Set(s.moving, false)
			if s.rest != nil {
				s.rest()
			}
		})
	}
	return x
}

// swipeSlide is the lists a spaceSwipe moves: the space shown, and the
// one beside it the fingers bring in, edge to edge.
type swipeSlide struct {
	s               *spaceSwipe
	prev, cur, next ggui.Widget
}

// Layout lays out the lists beside too, which are there only while the
// list moves.
func (l *swipeSlide) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := ggui.MeasureWidget(l.cur, c, env)
	ggui.MeasureWidget(l.prev, c, env)
	ggui.MeasureWidget(l.next, c, env)
	return size
}

func (l *swipeSlide) Paint(dst *ggui.Canvas, r ggui.Rect) {
	l.s.at = r
	// FrameTime, not Now: the settle asks for frames itself while it
	// moves, and the list at rest asks for none. Now kept the window
	// painting every frame for as long as the sidebar showed.
	x := l.s.offset(ggui.FrameTime())
	if x == 0 || r.Size.W <= 0 {
		dst.Paint(l.cur, r)
		return
	}
	// Moved left, the next space follows on its right; moved right, the
	// one before comes in on its left.
	beside, at := l.next, x+r.Size.W
	if x > 0 {
		beside, at = l.prev, x-r.Size.W
	}
	// Drawn where they are, on whole pixels, their text is as sharp as at
	// rest; through a Transform it would be blurred as it moved.
	clip := dst.Clip(r)
	draw := func(w ggui.Widget, by float64) {
		by = math.Round(by*dst.Scale()) / dst.Scale()
		clip.Paint(w, ggui.Rect{Origin: r.Origin.Add(ggui.Pt(by, 0)), Size: r.Size})
	}
	draw(l.cur, x)
	draw(beside, at)
}

// ownerSpaceItems are an owner heading's menu entries for the spaces:
// moving its projects to one, and a new space of the owner, which they
// move to and which new projects of the owner go to.
func ownerSpaceItems(m *model, o ownerSection, name string) []ui.MenuEntry {
	items := []ui.MenuEntry{ui.MenuSeparator()}
	if to := moveItems(m, name, o.Groups...); len(to) > 0 {
		items = append(items, ui.Submenu(T("Move projects to space"), to...))
	}
	return append(items, ui.MenuItem(T("New space with this owner"), func(ggui.UI) { m.newSpaceOf(name, []string{o.Owner}, o.Groups...) }))
}

// deleteSpace deletes space i, an index into the spaces after the first,
// with a notice whose Undo brings it back, as the func returned does. Its
// projects go where the others place them, or to the default space.
func (m *model) deleteSpace(i int) (undo func()) {
	before := signal.Peek(m.Spaces).Spaces
	if i < 0 || i >= len(before) {
		return func() {}
	}
	gone := before[i]
	m.updateSpaces(func(spaces []space) []space { return slices.Delete(spaces, i, i+1) })
	m.keepPagesOf(gone.ID, false)
	return m.toastRemoved(Tf("Deleted %s", spaceLabel(gone, i+1)), func() bool {
		if spaceIndex(signal.Peek(m.Spaces).Spaces, gone.ID) >= 0 {
			return false
		}
		m.movingTabs(m.sessions.peekList(), func() {
			m.updateSpaces(func(spaces []space) []space {
				sp := gone
				// Those moved to another space since stay there.
				sp.Projects = slices.DeleteFunc(slices.Clone(gone.Projects), func(id string) bool {
					return slices.ContainsFunc(spaces, func(o space) bool { return slices.Contains(o.Projects, id) })
				})
				sp.Sessions = slices.DeleteFunc(slices.Clone(gone.Sessions), func(key string) bool {
					return slices.ContainsFunc(spaces, func(o space) bool { return slices.Contains(o.Sessions, key) })
				})
				return slices.Insert(spaces, min(i, len(spaces)), sp)
			})
		})
		m.keepPagesOf(gone.ID, true)
		return true
	})
}

// spaceIndex is the index of the space of ID id among the spaces after
// the first, -1 for none.
func spaceIndex(spaces []space, id string) int {
	return slices.IndexFunc(spaces, func(sp space) bool { return sp.ID == id })
}

// copySpaces takes the spaces of the workspace node holds in place of
// these, as an edit of the window's, which the nodes that follow it take
// up in turn.
func (m *model) copySpaces(node, name string) {
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Workspace, error) {
		return c.WorkspaceOf(ctx, node)
	}, func(ws *protocol.Workspace, err error) {
		var doc workspaceDoc
		switch {
		case err != nil:
			m.toaster.Push(ui.Toast(Tf("Could not copy the spaces of %s", name), err.Error()).Destructive())
			return
		case shared.Empty(ws.GetState()) || json.Unmarshal(shared.View(ws.GetState()), &doc) != nil:
			m.toaster.Push(ui.Toast(Tf("Could not copy the spaces of %s", name), T("Its windows have kept no spaces.")).Destructive())
			return
		}
		signal.Set(m.Spaces, doc.spaceList)
		m.migrateProjectKeys()
		m.toaster.Push(ui.Toast(Tf("Copied the spaces of %s", name), ""))
	})
}
