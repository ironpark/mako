package gui

import (
	"image/color"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// Settings ▸ Spaces: a board of the spaces, a column each, holding their
// projects. A project is dragged across, or picked and sent with one more
// tap, however many are picked; nothing has to be opened first.

// spacesSettings is the board, then what applies to every space.
func spacesSettings(m *model) ggui.Widget {
	general := card(
		row(T("Show “All sessions” first"), T("A space of every session, before the others."),
			ui.Switch(ggui.Bind(func(read ggui.Read) bool { return !read.Get(m.Spaces).NoAll }, func(turn ggui.UI, on bool) {
				turn.Update(m.Spaces, func(l spaceList) spaceList { l.NoAll = !on; return l })
			}), "").Name(T("Show “All sessions” first"))),
		row(T("New projects go to"), T("Unless their owner belongs to a space."), defaultSpaceMenu(m)),
		row(T("Replace with another device's spaces"), T("Their projects, names, looks and pins too. It has to let this computer in."),
			copySpacesMenu(m)),
	)
	return page(
		newSpaceBoard(m).view(),
		section(T("All spaces"), general),
		section(T("Panels on a phone"), compactSection(m)),
	)
}

// spaceBoard is the board and what is being done on it.
type spaceBoard struct {
	m        *model
	sections ggui.Readable[[]spaceSection]
	owners   ggui.Readable[[]string]
	picked   *ggui.StateValue[[]string] // the sections picked to be moved, by ID
	find     *ggui.StateValue[string]
}

// boardDrag is what is dragged on the board: a space, by its ID, or else
// projects, by their sections' IDs.
type boardDrag struct {
	Space    string
	Projects []string
}

func newSpaceBoard(m *model) *spaceBoard {
	return &spaceBoard{
		m: m,
		sections: ggui.Derived(func(read ggui.Read) []spaceSection {
			l := read.Get(m.Spaces)
			return sectionsOf(groupProjects(m.sessions.list(), m.sessions.nodes(), read.Get(m.Prefs).Projects, l.Projects, l.Names), l)
		}).WithEqual(deepEqual),
		owners: ggui.Map(m.sessions.Sessions, func(s []*protocol.SessionInfo) []string {
			return knownOwners(s, signal.Peek(m.Prefs).Projects)
		}).WithEqual(slices.Equal),
		picked: ggui.State([]string(nil)),
		find:   ggui.State(""),
	}
}

func (b *spaceBoard) view() ggui.Widget {
	ids := ggui.Map(b.m.Spaces, func(l spaceList) []string {
		out := make([]string, len(l.Spaces))
		for i, sp := range l.Spaces {
			out[i] = sp.ID
		}
		return out
	}).WithEqual(slices.Equal)
	columns := ggui.View(ids, func(ids []string) ggui.Widget {
		cols := make([]ggui.Widget, 0, len(ids)+1)
		for _, id := range ids {
			cols = append(cols, b.column(id))
		}
		return surface.Widget(&boardLayout{columns: append(cols, b.newColumn())})
	})
	return widget.Column(b.bar(), columns).Gap(12).Stretch()
}

// bar finds projects by name and says what can be done, or what is picked.
func (b *spaceBoard) bar() ggui.Widget {
	field := widget.Box(ui.TextField(b.find).Placeholder(T("Find a project")).Name(T("Find a project"))).Width(220)
	hint := ggui.Reactive(func() ggui.Widget {
		secs, find := signal.Get(b.sections), signal.Get(b.find)
		text := func(s string) ggui.Widget { return muted(widget.Text(s).Size(12.5)) }
		if n := len(b.pickedNow(secs)); n > 0 {
			return widget.Row(
				text(pick(n == 1, T("1 project picked. Choose where to move it."), Tf("%d projects picked. Choose where to move them.", n))),
				ui.ButtonWith(widget.Text(T("Clear")).Size(12.5), func(ggui.UI) { signal.Set(b.picked, nil) }).Ghost().Pad(4, 8).Radius(6).Name(T("Clear")),
			).Gap(4).Align(widget.AlignCenter)
		}
		if strings.TrimSpace(find) != "" {
			n := 0
			for _, sec := range secs {
				if sec.matches(find) {
					n++
				}
			}
			return text(pick(n == 1, T("1 project found."), pick(n == 0, T("No project has that in its name."), Tf("%d projects found.", n))))
		}
		return text(T("Drag a project to another space, or click projects and choose where to move them."))
	})
	return widget.Row(widget.Expanded(hint), field).Gap(12).Align(widget.AlignCenter)
}

// pickedNow are the sections picked that there still are.
func (b *spaceBoard) pickedNow(secs []spaceSection) []string {
	picked := signal.Get(b.picked)
	var out []string
	for _, sec := range secs {
		if slices.Contains(picked, sec.Key) {
			out = append(out, sec.Key)
		}
	}
	return out
}

// away are those of keys that are in another space than that of ID id.
func (b *spaceBoard) away(set spaceSet, secs []spaceSection, id string, keys []string) []string {
	var out []string
	for _, sec := range secs {
		if !slices.Contains(keys, sec.Key) {
			continue
		}
		at, _ := set.placeOf(sec.Key, sec.Owners)
		if sp, ok := set.spaceOf(at); !ok || sp.ID != id {
			out = append(out, sec.Key)
		}
	}
	return out
}

// called names the sections of IDs keys in a notice: the one's name, or how
// many they are.
func (b *spaceBoard) called(keys []string) string {
	if len(keys) == 1 {
		for _, sec := range signal.Peek(b.sections) {
			if sec.Key == keys[0] {
				return sec.Name
			}
		}
	}
	return Tf("%d projects", len(keys))
}

// move moves the sections of IDs keys to the space of ID id, but for those
// already there, and lets go of what was picked.
func (b *spaceBoard) move(id string, keys []string) {
	if keys = b.away(b.m.spacesNow(), signal.Peek(b.sections), id, keys); len(keys) > 0 {
		b.m.moveSections(id, b.called(keys), keys...)
	}
	signal.Set(b.picked, nil)
}

// add adds a space, in a colour none of the others has while there is one,
// and moves the sections of IDs keys to it, with a notice that offers to
// undo both.
func (b *spaceBoard) add(keys []string) {
	m := b.m
	before := signal.Peek(m.Spaces).Spaces
	sp := space{ID: newSpaceID(), Name: T("New space")}
	for _, c := range lookColors[1:] {
		if !slices.ContainsFunc(before, func(sp space) bool { return sp.Color == c.Name }) {
			sp.Color = c.Name
			break
		}
	}
	name := b.called(keys)
	m.addSpace(sp, keys...)
	signal.Set(b.picked, nil)
	if len(keys) == 0 {
		return
	}
	back := m.undoMove(before, keys)
	undo := func() {
		back()
		m.updateSpaces(func(spaces []space) []space {
			return slices.DeleteFunc(spaces, func(s space) bool { return s.ID == sp.ID })
		})
	}
	m.toaster.Push(ui.Toast(Tf("Moved %s to a new space", name), "").Action(T("Undo"), signal.Action(undo)))
}

// column is the space of ID id: its handle, colour and name over its
// projects, and at its foot the owners whose new projects it takes in.
func (b *spaceBoard) column(id string) ggui.Widget {
	m := b.m
	grip := ui.MenuWith(ui.Icon(icons.Grip).Size(14).Color(skin.Muted),
		ui.MenuItem(T("Move left"), func(ggui.UI) { m.shiftSpace(id, spaceIndex(signal.Peek(m.Spaces).Spaces, id)-1) }),
		ui.MenuItem(T("Move right"), func(ggui.UI) { m.shiftSpace(id, spaceIndex(signal.Peek(m.Spaces).Spaces, id)+1) }),
	).Name(T("Move space"))
	grip.Trigger().Ghost().Pad(6, 3).Radius(6)
	act := func(name, label string, run func()) ggui.Widget {
		return ui.Tooltip(ui.ButtonWith(icon(name).Size(14).Color(skin.Muted), signal.Action(run)).Ghost().Pad(6).Radius(6).Name(label), label)
	}
	head := widget.Row(
		widget.DragSource(borderless(grip), boardDrag{Space: id}).Preview(b.ghost(id)),
		spaceColorPicker(m, id),
		widget.Expanded(ui.TextField(spaceField(m, id, func(sp *space) *string { return &sp.Name })).Ghost().Placeholder(T("Space name")).Name(T("Space name"))),
		act("external-link", T("Open in new window"), func() { m.openSpaceWindow(id) }),
		act("trash-2", T("Delete space"), func() { m.deleteSpace(spaceIndex(signal.Peek(m.Spaces).Spaces, id)) }),
	).Align(widget.AlignCenter)
	body := widget.Column(widget.Box(head).Pad(6, 6, 0, 4), widget.Box(b.tiles(id)).Pad(4, 10, 10, 10)).Stretch()
	return b.zone(false, &boardColumn{body: body, foot: widget.Box(b.foot(id)).Pad(0, 12, 12, 12)},
		func(d boardDrag) bool {
			if d.Space != "" {
				return d.Space != id
			}
			return len(b.away(m.spacesNow(), signal.Peek(b.sections), id, d.Projects)) > 0
		},
		func(d boardDrag) {
			if d.Space != "" {
				m.shiftSpace(d.Space, spaceIndex(signal.Peek(m.Spaces).Spaces, id))
				return
			}
			b.move(id, d.Projects)
		})
}

// ghost is the space of ID id under the pointer that drags it: its colour
// and name.
func (b *spaceBoard) ghost(id string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		l := signal.Get(b.m.Spaces)
		i := spaceIndex(l.Spaces, id)
		if i < 0 {
			return widget.EmptyBox()
		}
		return widget.Row(spaceMark(l.Spaces[i]), widget.Text(spaceLabel(l.Spaces[i], i+1)).Size(13).NoWrap()).Gap(8).Align(widget.AlignCenter)
	})
}

// zone is a column of the board that takes what accept does, outlined
// while that is over it. An empty one stands for a space there is not yet.
func (b *spaceBoard) zone(empty bool, content surface.Renderer, accept func(boardDrag) bool, drop func(boardDrag)) ggui.Widget {
	over := ggui.State(false)
	return widget.DropZone(ggui.View(over, func(on bool) ggui.Widget {
		box := widget.Box(surface.Widget(content)).Radius(10).Fill(skin.Surface1).Border(1, skin.Border)
		if empty {
			box = box.Fill(color.Transparent).Dashed(4, 4)
		}
		if on {
			box = box.Fill(skin.Surface3).Border(1, skin.Fg)
		}
		return box
	}), func(d widget.Dropped[boardDrag]) { drop(d.Value) }).Accept(accept).OnHover(signal.Setter(over))
}

// tiles are the projects in the space of ID id, under a button that moves
// those picked in the others here.
func (b *spaceBoard) tiles(id string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		set, secs, find := b.m.spaces(), signal.Get(b.sections), signal.Get(b.find)
		i := spaceIndex(set.Spaces, id)
		if i < 0 {
			return widget.EmptyBox()
		}
		picked := b.pickedNow(secs)
		var w []ggui.Widget
		if away := b.away(set, secs, id, picked); len(away) > 0 {
			label := pick(len(away) == 1, T("Move here"), Tf("Move %d here", len(away)))
			w = append(w, ui.Button(label, func(ggui.UI) { b.move(id, away) }).
				Name(spaceLabel(set.Spaces[i], i+1)+": "+label))
		}
		in, shown := 0, 0
		for _, sec := range secs {
			at, why := set.placeOf(sec.Key, sec.Owners)
			if at != i+1 {
				continue
			}
			in++
			if sec.matches(find) {
				shown++
				w = append(w, b.tile(set, set.Spaces[i], sec, why, picked))
			}
		}
		switch {
		case in == 0:
			w = append(w, widget.Box(muted(widget.Text(T("No projects yet.")).Size(12.5))).Pad(6, 4))
		case shown == 0:
			w = append(w, widget.Box(muted(widget.Text(T("Nothing here matches.")).Size(12.5))).Pad(6, 4))
		}
		return widget.Column(w...).Gap(6).Stretch()
	})
}

// tile is a project in sp. A tap picks it, or lets it go; a drag takes it,
// and with it the others picked when it is one of them.
func (b *spaceBoard) tile(set spaceSet, sp space, sec spaceSection, why sectionReason, picked []string) ggui.Widget {
	on := slices.Contains(picked, sec.Key)
	face := []ggui.Widget{lookOf(set.Looks, sec.Key).glyph(14), widget.Expanded(widget.Text(sec.Name).Size(13).NoWrap().Ellipsis())}
	if on {
		face = append(face, icon("check").Size(14))
	}
	button := ui.ButtonWith(widget.Row(face...).Gap(8).Align(widget.AlignCenter), func(ggui.UI) {
		signal.Update(b.picked, func(keys []string) []string { return toggled(keys, sec.Key) })
	}).Ghost().Pad(8, 10).Radius(8).Name(sec.Name).Role(ggui.RoleCheckbox).Selected(on)
	box := widget.Box(button).Radius(8).Fill(skin.Surface0).Border(1, skin.Border)
	if on {
		box = box.Fill(skin.SidebarSel).Border(1, skin.Fg)
	}
	drag := boardDrag{Projects: []string{sec.Key}}
	if on {
		drag.Projects = picked
	}
	return widget.DragSource(ui.Tooltip(box, placedBecause(sp, sec, why)), drag)
}

// placedBecause says why sec is in sp.
func placedBecause(sp space, sec spaceSection, why sectionReason) string {
	switch why {
	case byProject:
		return T("Moved here")
	case shownByOwner:
		var by []string
		for _, o := range sec.Owners {
			if shared.HasOwner(sp.Owners, o) {
				name, _ := ownerName(o)
				by = append(by, name)
			}
		}
		return Tf("Through %s", strings.Join(by, ", "))
	}
	return T("The default space")
}

// foot says which new projects the space of ID id takes in: those of its
// owners, each a chip that lets it go beside a menu of the others the
// sidebar knows, and, in the default space, those nothing else places.
func (b *spaceBoard) foot(id string) ggui.Widget {
	m := b.m
	return ggui.Reactive(func() ggui.Widget {
		set := m.spaces()
		i := spaceIndex(set.Spaces, id)
		if i < 0 {
			return widget.EmptyBox()
		}
		in := slices.Clone(set.Spaces[i].Owners)
		slices.SortFunc(in, compareOwners)
		var w []ggui.Widget
		for _, o := range in {
			label := ownerLabel(o)
			w = append(w, removableChip(label, Tf("Take %s out", label), func() { m.toggleOwner(id, o) }))
		}
		var rest []ui.MenuEntry
		for _, o := range signal.Get(b.owners) {
			if !slices.Contains(in, o) {
				rest = append(rest, ui.MenuItem(ownerLabel(o), func(ggui.UI) { m.toggleOwner(id, o) }))
			}
		}
		if len(rest) > 0 {
			w = append(w, addMenu(T("Add owner"), rest))
		}
		var says string
		switch isDefault := set.defaultSpace() == i+1; {
		case isDefault && len(in) > 0:
			says = T("New projects go here, and those of these owners.")
		case isDefault:
			says = T("New projects go here.")
		case len(in) > 0:
			says = T("New projects of these owners go here.")
		case len(rest) > 0:
			says = T("Add an owner to bring in its new projects.")
		default:
			return widget.EmptyBox()
		}
		content := []ggui.Widget{muted(widget.Text(says).Size(12))}
		if len(w) > 0 {
			content = append(content, widget.Wrap(w...).Gap(6))
		}
		return widget.Column(content...).Gap(8).Stretch()
	})
}

// newColumn stands after the spaces: a tap adds one, with what is picked,
// and a project dropped on it starts one.
func (b *spaceBoard) newColumn() ggui.Widget {
	button := ggui.Reactive(func() ggui.Widget {
		picked := b.pickedNow(signal.Get(b.sections))
		label := T("New space")
		switch n := len(picked); {
		case n == 1:
			label = T("Move to a new space")
		case n > 1:
			label = Tf("Move %d to a new space", n)
		}
		return ui.ButtonWith(widget.Row(icon("plus").Size(14), widget.Text(label).Size(13)).Gap(6).Align(widget.AlignCenter),
			func(ggui.UI) { b.add(picked) }).Ghost().Name(label)
	})
	return b.zone(true, &boardColumn{body: widget.Box(widget.Center(button)).Pad(24, 10)},
		func(d boardDrag) bool { return d.Space == "" },
		func(d boardDrag) { b.add(d.Projects) })
}

// boardColumn is a column of the board: its body, and its foot, if it has
// one, at the bottom of whatever height it is given.
type boardColumn struct {
	body, foot   ggui.Widget
	bodyH, footH float64
}

func (b *boardColumn) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	free := ggui.Constraints{MinW: c.MaxW, MaxW: c.MaxW, MaxH: ggui.Unbounded}
	b.bodyH, b.footH = ggui.MeasureWidget(b.body, free, env).H, 0
	if b.foot != nil {
		b.footH = ggui.MeasureWidget(b.foot, free, env).H
	}
	h := b.bodyH + b.footH
	if c.MaxH < ggui.Unbounded {
		h = c.MaxH // the height of its line
	}
	return c.Constrain(ggui.Sz(c.MaxW, h))
}

func (b *boardColumn) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(b.body, ggui.Rct(r.Origin, ggui.Sz(r.Size.W, b.bodyH)))
	if b.foot != nil {
		dst.Paint(b.foot, ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-b.footH), ggui.Sz(r.Size.W, b.footH)))
	}
}

const (
	// boardColumnWidth is the narrowest a column of the board gets while
	// there is room for one.
	boardColumnWidth = 250
	// boardGap is the room between the board's columns.
	boardGap = 12
)

// boardLayout stands as many columns side by side as there is room for,
// those of a line all as tall as its tallest.
type boardLayout struct {
	columns []ggui.Widget
	rects   []ggui.Rect
}

func (l *boardLayout) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	n := min(max(int((c.MaxW+boardGap)/(boardColumnWidth+boardGap)), 1), len(l.columns))
	w := (c.MaxW - boardGap*float64(n-1)) / float64(n)
	l.rects = l.rects[:0]
	var y float64
	for line := range slices.Chunk(l.columns, n) {
		if y > 0 {
			y += boardGap
		}
		var h float64
		for _, col := range line {
			h = max(h, ggui.MeasureWidget(col, ggui.Constraints{MinW: w, MaxW: w, MaxH: ggui.Unbounded}, env).H)
		}
		for i, col := range line {
			ggui.MeasureWidget(col, ggui.Tight(ggui.Sz(w, h)), env)
			l.rects = append(l.rects, ggui.Rct(ggui.Pt(float64(i)*(w+boardGap), y), ggui.Sz(w, h)))
		}
		y += h
	}
	return c.Constrain(ggui.Sz(c.MaxW, y))
}

func (l *boardLayout) Paint(dst *ggui.Canvas, r ggui.Rect) {
	for i, col := range l.columns {
		dst.Paint(col, ggui.Rct(r.Origin.Add(l.rects[i].Origin), l.rects[i].Size))
	}
}

// defaultSpaceMenu picks the default space.
func defaultSpaceMenu(m *model) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		set := m.spaces()
		if len(set.Spaces) == 0 {
			return muted(widget.Text(T("No spaces yet")).Size(12.5))
		}
		at := set.defaultSpace()
		var items []ui.MenuEntry
		for i, sp := range set.Spaces {
			items = append(items, ui.MenuItem(spaceLabel(sp, i+1), func(turn ggui.UI) {
				turn.Update(m.Spaces, func(l spaceList) spaceList { l.Default = sp.ID; return l })
			}).Leading(spaceMark(sp)).Checked(i+1 == at))
		}
		sp, _ := set.spaceOf(at)
		face := widget.Row(spaceMark(sp), widget.Text(spaceLabel(sp, at)).Size(13).NoWrap(), icon("chevron-down").Size(14).Color(skin.Muted)).Gap(8).Align(widget.AlignCenter)
		return ui.MenuWith(face, items...).Name(T("New projects go to"))
	})
}

// spaceSection is a project section as the space settings list it: its
// ID, its name, and the owners of its repositories.
type spaceSection struct {
	Key, Name string
	Owners    []string
}

// matches reports whether the section's name holds find.
func (s spaceSection) matches(find string) bool {
	return strings.Contains(strings.ToLower(s.Name), strings.ToLower(strings.TrimSpace(find)))
}

// sectionsOf are the sections of groups, by name, and those moved to the
// spaces of l that no group is now, as their IDs name them.
func sectionsOf(groups []sessionGroup, l spaceList) []spaceSection {
	out := make([]spaceSection, 0, len(groups))
	seen := map[string]bool{}
	for _, g := range groups {
		out = append(out, spaceSection{Key: g.Key, Name: groupName(g), Owners: groupOwners(g)})
		seen[g.Key] = true
	}
	for _, sp := range l.Spaces {
		for _, id := range sp.Projects {
			if !seen[id] {
				out = append(out, spaceSection{Key: id, Name: projectLabel(l.Projects, id)})
				seen[id] = true
			}
		}
	}
	slices.SortStableFunc(out, func(a, b spaceSection) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	return out
}

// spaceColorPicker is a swatch of the space's colour, which opens a choice
// of the others, and of none.
func spaceColorPicker(m *model, id string) ggui.Widget {
	set := func(c string) func() { return func() { m.updateSpace(id, func(sp *space) { sp.Color = c }) } }
	swatches := ggui.Reactive(func() ggui.Widget {
		l := signal.Get(m.Spaces)
		i := spaceIndex(l.Spaces, id)
		if i < 0 {
			return widget.EmptyBox()
		}
		now := l.Spaces[i].Color
		swatch := func(inner ggui.Widget, on bool, label string, fn func()) ggui.Widget {
			face := widget.Box(widget.Center(inner)).Size(24, 24).Radius(12)
			if on {
				face = face.Border(1.5, skin.Fg)
			}
			return ui.ButtonWith(face, signal.Action(fn)).Ghost().Pad(0).Radius(12).Name(label)
		}
		w := []ggui.Widget{swatch(icon("circle-slash").Size(14).Color(skin.Muted), lookColorIndex(now) < 0, T("No colour"), set(""))}
		for _, c := range lookColors {
			w = append(w, swatch(widget.EmptyBox().Size(14, 14).Radius(7).Fill(c.Color), c.Name == now, T(c.Label), set(c.Name)))
		}
		return widget.Column(muted(widget.Text(T("Colour")).Size(11.5)), widget.Row(w...).Gap(6)).Gap(8)
	})
	face := ggui.Reactive(func() ggui.Widget {
		l := signal.Get(m.Spaces)
		var sp space
		if i := spaceIndex(l.Spaces, id); i >= 0 {
			sp = l.Spaces[i]
		}
		if c := sp.color(); c != nil {
			return widget.Box(widget.Center(widget.EmptyBox().Size(14, 14).Radius(7).Fill(c))).Size(18, 18)
		}
		return widget.Box(widget.Center(icon("palette").Size(15).Color(skin.Muted))).Size(18, 18)
	})
	picker := ui.PopoverWith(face, swatches).Name(T("Space colour")).Pad(10).Align(widget.PopupStart)
	picker.Trigger().Ghost().Pad(5).Radius(6)
	return borderless(picker)
}

// ownerLabel names an owner, with its host when it has one.
func ownerLabel(o string) string {
	name, host := ownerName(o)
	if host != "" {
		return name + " · " + host
	}
	return name
}

// removableChip is a chip of label with a cross that runs remove.
func removableChip(label, name string, remove func()) ggui.Widget {
	return ui.ButtonWith(widget.Row(
		widget.Text(label).Size(12.5).NoWrap(),
		icon("x").Size(12).Color(skin.Muted),
	).Gap(6).Align(widget.AlignCenter), signal.Action(remove)).Outline().Name(name)
}

// addMenu is a button of label with a plus that opens items.
func addMenu(label string, items []ui.MenuEntry) ggui.Widget {
	return ui.MenuWith(widget.Row(icon("plus").Size(13), widget.Text(label).Size(12.5).NoWrap()).Gap(6).Align(widget.AlignCenter), items...).Name(label)
}

// spaceField binds a field of the space of ID id, as prefField does a
// setting's.
func spaceField(m *model, id string, field func(*space) *string) ggui.Binding[string] {
	return ggui.Bind(func(read ggui.Read) string {
		l := read.Get(m.Spaces)
		if i := spaceIndex(l.Spaces, id); i >= 0 {
			return *field(&l.Spaces[i])
		}
		return ""
	}, func(turn ggui.UI, v string) { m.updateSpace(id, func(sp *space) { *field(sp) = v }) })
}

// copySpacesMenu lists the nodes whose spaces can be copied: those of the
// mesh new enough to be asked for them.
func copySpacesMenu(m *model) ggui.Widget {
	return ggui.View(m.sessions.Nodes, func(nodes []*protocol.Node) ggui.Widget {
		var items []ui.MenuEntry
		for _, n := range nodes {
			if n.GetSource() == "self" || n.GetRevision() < protocol.RevisionWorkspaceCRDT {
				continue
			}
			id, name := n.GetId(), n.GetName()
			items = append(items, ui.MenuItem(name, func(ggui.UI) {
				m.askConfirm(confirmation{
					Title:  Tf("Copy the spaces of %s?", name),
					Body:   T("These spaces, projects, names, looks and pins are replaced, here and on the nodes that follow this one."),
					Action: T("Copy"),
					Run:    func() { m.copySpaces(id, name) },
				})
			}))
		}
		if len(items) == 0 {
			return muted(widget.Text(T("No other device")).Size(12.5))
		}
		return ui.MenuWith(widget.Row(widget.Text(T("Choose…")).Size(13), icon("chevron-down").Size(14).Color(skin.Muted)).Gap(8).Align(widget.AlignCenter),
			items...).Name(T("Replace with another device's spaces"))
	})
}
