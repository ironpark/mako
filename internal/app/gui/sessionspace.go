package gui

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// A session is in the space of its section, but for one kept in another, as
// it was started there or dropped there: that space lists its section with
// the sessions kept there alone, and the section's own space the rest. The
// agents a session spawned are listed with it.

// Where sessions are ----------------------------------------------------------

// sessionRef identifies a session by node and ID without allocating a
// NUL-joined SessionKey string.
type sessionRef struct {
	node string
	id   string
}

func refOf(s *protocol.SessionInfo) sessionRef {
	return sessionRef{node: s.GetNodeId(), id: s.GetId()}
}

func parseSessionRef(key string) sessionRef {
	node, id, _ := shared.SplitLocation(key)
	return sessionRef{node: node, id: id}
}

// whereabouts are the spaces of every section and session, as of the
// sessions they were made of. Making them goes over every session, so make
// them once for many questions.
type whereabouts struct {
	set          spaceSet
	pl           shared.Placement
	kept         map[sessionRef]int
	parents      map[sessionRef]sessionRef
	homes        map[string]int     // the space of each section, by its ID
	moving       map[sessionRef]int // the space each session on the move is listed in
	fromProjects bool               // groups were built by groupProjects with set.Projects
}

// whereaboutsIn are the whereabouts in the spaces of set of groups, the
// sections of every session, whose sessions' parents remembered adds those
// not listed any more to.
func whereaboutsIn(set spaceSet, groups []sessionGroup, remembered shared.SessionParents) whereabouts {
	return newWhereabouts(set, groups, false, func(parents *map[sessionRef]sessionRef) {
		if len(remembered) == 0 {
			return
		}
		m := make(map[sessionRef]sessionRef, len(remembered))
		for k, v := range remembered {
			m[parseSessionRef(k)] = parseSessionRef(v)
		}
		*parents = m
	})
}

// whereaboutsInState builds whereabouts directly from subagentParents without
// allocating intermediate SessionKey strings.
func whereaboutsInState(set spaceSet, groups []sessionGroup, remembered map[string]subagentParent, fromProjects bool) whereabouts {
	return newWhereabouts(set, groups, fromProjects, func(parents *map[sessionRef]sessionRef) {
		if len(remembered) == 0 {
			return
		}
		m := make(map[sessionRef]sessionRef, len(remembered))
		for id, p := range remembered {
			m[sessionRef{node: p.nodeID, id: id}] = sessionRef{node: p.parentNodeID, id: p.parentID}
		}
		*parents = m
	})
}

func newWhereabouts(set spaceSet, groups []sessionGroup, fromProjects bool, seedParents func(*map[sessionRef]sessionRef)) whereabouts {
	w := whereabouts{set: set, fromProjects: fromProjects}
	if len(set.Spaces) == 0 {
		return w
	}
	w.pl = set.placement()
	totalKept := 0
	for _, sp := range set.Spaces {
		totalKept += len(sp.Sessions)
	}
	if totalKept > 0 {
		w.kept = make(map[sessionRef]int, totalKept)
		for i, sp := range set.Spaces {
			for _, key := range sp.Sessions {
				ref := parseSessionRef(key)
				if _, ok := w.kept[ref]; !ok {
					w.kept[ref] = i
				}
			}
		}
		if seedParents != nil {
			seedParents(&w.parents)
		}
	}
	w.homes = make(map[string]int, len(groups))
	for _, g := range groups {
		at, _ := w.pl.Section(g.Key, groupOwners(g))
		w.homes[g.Key] = at + 1
		if len(w.kept) > 0 {
			for _, s := range g.Sessions {
				if id := s.GetParentSessionId(); id != "" {
					if w.parents == nil {
						w.parents = map[sessionRef]sessionRef{}
					}
					w.parents[refOf(s)] = sessionRef{node: cmp.Or(s.GetParentNodeId(), s.GetNodeId()), id: id}
				}
			}
		}
	}
	return w
}

// whereabouts are those of the sessions listed.
func (m *model) whereabouts() whereabouts {
	if m.liveWhereabouts != nil {
		return signal.Peek(m.liveWhereabouts)
	}
	return m.whereaboutsOf(m.sessions.peekList())
}

// whereaboutsOf is whereabouts of sessions in place of those listed.
func (m *model) whereaboutsOf(sessions []*protocol.SessionInfo) whereabouts {
	set := m.spacesNow()
	return whereaboutsInState(set, m.sectionsNow(set.spaceList, sessions), m.sessions.subagentParents, true)
}

// sectionsNow are the sections of sessions, and of the folders kept, as l
// has the projects.
func (m *model) sectionsNow(l spaceList, sessions []*protocol.SessionInfo) []sessionGroup {
	return groupProjects(sessions, m.sessions.peekNodes(), signal.Peek(m.Prefs).Projects, l.Projects, l.Names)
}

// with is w with the sessions of moving listed in the spaces it has them in,
// as previewMoves gives them. Those they spawned stay where they are.
func (w whereabouts) with(moving map[string]string) whereabouts {
	if len(moving) == 0 {
		w.moving = nil
		return w
	}
	w.moving = make(map[sessionRef]int, len(moving))
	for key, space := range moving {
		if at := spaceIndex(w.set.Spaces, space); at >= 0 {
			w.moving[parseSessionRef(key)] = at + 1
		}
	}
	return w
}

func (w whereabouts) keptNearest(ref sessionRef) (sessionRef, bool) {
	if len(w.kept) == 0 || ref == (sessionRef{}) {
		return sessionRef{}, false
	}
	if _, ok := w.kept[ref]; ok {
		return ref, true
	}
	if len(w.parents) == 0 {
		return sessionRef{}, false
	}
	var seenBuf [8]sessionRef
	seenBuf[0] = ref
	seenLen := 1
	var seenMap map[sessionRef]bool
	for ref = w.parents[ref]; ref != (sessionRef{}); ref = w.parents[ref] {
		if seenMap != nil {
			if seenMap[ref] {
				return sessionRef{}, false
			}
			seenMap[ref] = true
		} else {
			for i := range seenLen {
				if seenBuf[i] == ref {
					return sessionRef{}, false
				}
			}
			if seenLen < len(seenBuf) {
				seenBuf[seenLen] = ref
				seenLen++
			} else {
				seenMap = make(map[sessionRef]bool, seenLen+1)
				for i := range seenLen {
					seenMap[seenBuf[i]] = true
				}
				seenMap[ref] = true
			}
		}
		if _, ok := w.kept[ref]; ok {
			return ref, true
		}
	}
	return sessionRef{}, false
}

func (w whereabouts) keptSpace(ref sessionRef) (int, bool) {
	near, ok := w.keptNearest(ref)
	if !ok {
		return 0, false
	}
	return w.kept[near], true
}

// of is the index of the space that lists session s.
func (w whereabouts) of(s *protocol.SessionInfo) int {
	ref := refOf(s)
	if at, ok := w.moving[ref]; ok {
		return at
	}
	if i, ok := w.keptSpace(ref); ok {
		return i + 1
	}
	return w.home(s)
}

// ofInGroup is w.of(s) for a session already placed in group g whose home is home.
func (w whereabouts) ofInGroup(s *protocol.SessionInfo, g sessionGroup, home int) int {
	ref := refOf(s)
	if at, ok := w.moving[ref]; ok {
		return at
	}
	if i, ok := w.keptSpace(ref); ok {
		return i + 1
	}
	if w.fromProjects && (g.Def != nil || s.GetRemote() == g.Remote) {
		return home
	}
	return w.home(s)
}

// unkept is the index of the space that would list session s if none kept
// it itself: that of the session that spawned it, or of its section.
func (w whereabouts) unkept(s *protocol.SessionInfo) int {
	if len(w.kept) > 0 {
		if i, ok := w.keptSpace(w.parents[refOf(s)]); ok {
			return i + 1
		}
	}
	return w.home(s)
}

// keeps reports whether a space keeps session s, itself or with the one
// that spawned it.
func (w whereabouts) keeps(s *protocol.SessionInfo) bool {
	_, ok := w.keptNearest(refOf(s))
	return ok
}

// home is the index of the space the section of session s is in.
func (w whereabouts) home(s *protocol.SessionInfo) int {
	if len(w.pl.Spaces) == 0 {
		return allSpace
	}
	if len(w.set.Projects) > 0 {
		if pl := placeSession(w.set.Projects, s); pl.At >= 0 {
			sec := w.set.Projects[pl.At].ID
			if at, ok := w.homes[sec]; ok {
				return at
			}
			at, _ := w.pl.Section(sec, []string{s.GetOwner()})
			return at + 1
		}
	}
	node, dir, remote := s.GetNodeId(), projectOf(s), s.GetRemote()
	if at, ok := w.lookupImplicitHome(node, dir, remote); ok {
		return at
	}
	sec := sectionKey(w.set.Projects, implicitKey(node, dir, remote))
	if at, ok := w.homes[sec]; ok {
		return at
	}
	at, _ := w.pl.Section(sec, []string{s.GetOwner()})
	return at + 1
}

// lookupImplicitHome looks up an implicit section key ("repo:<remote>" or
// "<node>\x00<dir>", with optional "free:" prefix) in w.homes using a stack
// buffer so normal lookups perform zero heap allocations.
func (w whereabouts) lookupImplicitHome(node, dir, remote string) (int, bool) {
	if len(w.homes) == 0 {
		return 0, false
	}
	var buf [256]byte
	var key []byte
	if remote != "" {
		const prefix = "repo:"
		if n := len(prefix) + len(remote); n <= len(buf) {
			copy(buf[:], prefix)
			copy(buf[len(prefix):n], remote)
			key = buf[:n]
		}
	} else if n := len(node) + 1 + len(dir); n <= len(buf) {
		copy(buf[:], node)
		buf[len(node)] = 0
		copy(buf[len(node)+1:n], dir)
		key = buf[:n]
	}
	if key == nil {
		return 0, false
	}
	if len(w.set.Projects) > 0 {
		collides := false
		for i := range w.set.Projects {
			if len(w.set.Projects[i].ID) == len(key) && w.set.Projects[i].ID == string(key) {
				collides = true
				break
			}
		}
		if collides {
			n := len(freePrefix) + len(key)
			if n > len(buf) {
				return 0, false
			}
			copy(buf[len(freePrefix):n], key)
			copy(buf[:len(freePrefix)], freePrefix)
			key = buf[:n]
		}
	}
	at, ok := w.homes[string(key)]
	return at, ok
}

// hasMismatchedRemote reports whether an implicit group holds a session whose
// remote differs from the group's remote.
func hasMismatchedRemote(g sessionGroup) bool {
	for _, s := range g.Sessions {
		if s.GetRemote() != g.Remote {
			return true
		}
	}
	return false
}

// groups are the sections of groups space i shows, each with the sessions
// it has there.
func (w whereabouts) groups(i int, groups []sessionGroup) []sessionGroup {
	sp, ok := w.set.spaceOf(i)
	if !ok {
		return groups
	}
	if len(w.kept) == 0 && len(w.moving) == 0 && w.fromProjects {
		out := make([]sessionGroup, 0, len(groups))
		for _, g := range groups {
			home := w.homes[g.Key]
			if g.Def == nil && hasMismatchedRemote(g) {
				if filtered, keep := w.filterGroup(i, sp.ID, g, home); keep {
					out = append(out, filtered)
				}
				continue
			}
			if home != i {
				continue
			}
			g.Owners = groupOwners(g)
			g.Elsewhere = 0
			g.KeptIn = ""
			out = append(out, g)
		}
		return out
	}
	out := make([]sessionGroup, 0, len(groups))
	for _, g := range groups {
		if filtered, keep := w.filterGroup(i, sp.ID, g, w.homes[g.Key]); keep {
			out = append(out, filtered)
		}
	}
	return out
}

func (w whereabouts) filterGroup(i int, spID string, g sessionGroup, home int) (sessionGroup, bool) {
	inHome := home == i
	all := g.Sessions
	if len(all) == 0 {
		if !inHome {
			return sessionGroup{}, false
		}
		g.Owners = groupOwners(g)
		g.Elsewhere = 0
		g.KeptIn = ""
		return g, true
	}
	if inHome {
		var filtered []*protocol.SessionInfo
		for idx, s := range all {
			if w.ofInGroup(s, g, home) != i {
				filtered = make([]*protocol.SessionInfo, idx, len(all)-1)
				copy(filtered, all[:idx])
				for _, rest := range all[idx+1:] {
					if w.ofInGroup(rest, g, home) == i {
						filtered = append(filtered, rest)
					}
				}
				break
			}
		}
		g.Owners = groupOwners(g) // of the sessions left out too
		if filtered != nil {
			g.Elsewhere = len(all) - len(filtered)
			g.Sessions = filtered
		} else {
			g.Elsewhere = 0
		}
		g.KeptIn = ""
		return g, true
	}
	var filtered []*protocol.SessionInfo
	for _, s := range all {
		if w.ofInGroup(s, g, home) == i {
			if filtered == nil {
				filtered = make([]*protocol.SessionInfo, 0, 1)
			}
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		return sessionGroup{}, false
	}
	g.Owners = groupOwners(g) // of the sessions left out too
	g.Elsewhere = len(all) - len(filtered)
	g.Sessions = filtered
	g.KeptIn = spID
	return g, true
}

// Moving between spaces -------------------------------------------------------

// moveTo moves the sections of IDs sections, with the sessions listed with
// them, and sessions, which leave their sections, to the space of ID to. Of
// a session listed where it is still to move, only where it goes changes.
func (m *model) moveTo(to string, sections []string, sessions []*protocol.SessionInfo) {
	sessions = slices.DeleteFunc(slices.Clone(sessions), func(s *protocol.SessionInfo) bool { return m.moveAhead(to, sections, s) })
	m.movingTabs(m.withSessions(sessions), func() { m.updateSpaces(m.moving(to, sections, sessions)) })
}

// movingTabs makes edit, a change of the spaces, and moves the tabs of those
// of sessions it puts in another space, if they were kept apart from their
// section, or are now, themselves or with the session that spawned them.
func (m *model) movingTabs(sessions []*protocol.SessionInfo, edit func()) {
	was := m.whereaboutsOf(sessions)
	edit()
	now := m.whereaboutsOf(sessions)
	for _, s := range sessions {
		if was.keeps(s) || now.keeps(s) {
			m.moveSessionTab(s, was.set.spaceID(was.of(s)), now.set.spaceID(now.of(s)))
		}
	}
}

// moving is the edit of the spaces moveTo makes.
func (m *model) moving(to string, sections []string, sessions []*protocol.SessionInfo) func([]space) []space {
	l := signal.Peek(m.Spaces)
	all := m.withSessions(sessions)
	groups := m.sectionsNow(l, all)
	in := func(spaces []space) whereabouts {
		l.Spaces = spaces
		return whereaboutsInState(spaceSet{spaceList: l}, groups, m.sessions.subagentParents, true)
	}
	return func(spaces []space) []space {
		at := spaceIndex(spaces, to)
		if at < 0 {
			return spaces
		}
		was := in(spaces)
		affected := slices.Clone(sections)
		takes := map[string]*protocol.SessionInfo{}
		for _, s := range sessions {
			if !directSSH(s) { // this window's alone, and spaces are shared
				takes[shared.KeyOf(s)] = s
				affected = append(affected, sectionID(l.Projects, s))
			}
		}
		for _, s := range all {
			sec := sectionID(l.Projects, s)
			if slices.Contains(sections, sec) && was.of(s) == was.homes[sec] && !directSSH(s) {
				takes[shared.KeyOf(s)] = s
			}
		}
		for i := range spaces {
			spaces[i].Sessions = slices.DeleteFunc(spaces[i].Sessions, func(key string) bool { return takes[key] != nil })
		}
		spaces = placeSections(spaces, to, sections...)
		now := in(spaces)
		for _, key := range slices.Sorted(maps.Keys(takes)) {
			if now.unkept(takes[key]) != at+1 {
				spaces[at].Sessions = append(spaces[at].Sessions, key)
			}
		}
		return dropRedundant(in(spaces), spaces, all, affected)
	}
}

// holdSpawned is edit, a change of the spaces for a move of session s to
// another folder, which leaves those s spawned, and those they did, in the
// spaces was has them in.
func (m *model) holdSpawned(s *protocol.SessionInfo, was whereabouts, edit func([]space) []space) func([]space) []space {
	l, sessions := signal.Peek(m.Spaces), m.sessions.peekList()
	groups := m.sectionsNow(l, sessions)
	parents := parentMap(m.sessions.subagentParents, sessions, was.parents)
	return func(spaces []space) []space {
		spaces = edit(spaces)
		now := func() whereabouts {
			l.Spaces = spaces
			return whereaboutsInState(spaceSet{spaceList: l}, groups, m.sessions.subagentParents, true)
		}
		// Those nearest to s first, as one held holds those below it.
		for _, o := range spawnedBy(s, sessions, parents) {
			key, at := shared.KeyOf(o), was.of(o)-1
			if directSSH(o) || at < 0 || at >= len(spaces) || now().of(o) == at+1 {
				continue
			}
			for i := range spaces {
				spaces[i].Sessions = slices.DeleteFunc(spaces[i].Sessions, func(k string) bool { return k == key })
			}
			if now().of(o) != at+1 {
				spaces[at].Sessions = append(spaces[at].Sessions, key)
			}
		}
		return spaces
	}
}

func parentMap(remembered map[string]subagentParent, sessions []*protocol.SessionInfo, extra map[sessionRef]sessionRef) map[sessionRef]sessionRef {
	var parents map[sessionRef]sessionRef
	if n := len(remembered) + len(extra); n > 0 {
		parents = make(map[sessionRef]sessionRef, n)
		for id, p := range remembered {
			parents[sessionRef{node: p.nodeID, id: id}] = sessionRef{node: p.parentNodeID, id: p.parentID}
		}
		maps.Copy(parents, extra)
	}
	for _, s := range sessions {
		if id := s.GetParentSessionId(); id != "" {
			if parents == nil {
				parents = map[sessionRef]sessionRef{}
			}
			parents[refOf(s)] = sessionRef{node: cmp.Or(s.GetParentNodeId(), s.GetNodeId()), id: id}
		}
	}
	return parents
}

// spawnedBy are those of sessions that s spawned, as parents says, and those
// they did, the nearest to s first.
func spawnedBy(s *protocol.SessionInfo, sessions []*protocol.SessionInfo, parents map[sessionRef]sessionRef) []*protocol.SessionInfo {
	top := refOf(s)
	if len(parents) == 0 || s == nil || top == (sessionRef{}) {
		return nil
	}
	depth := map[sessionRef]int{}
	var out []*protocol.SessionInfo
	for _, o := range sessions {
		ref := refOf(o)
		n, seen := 0, map[sessionRef]bool{}
		at := ref
		for ; at != (sessionRef{}) && at != top && !seen[at]; at = parents[at] {
			seen[at] = true
			n++
		}
		if at == top && ref != top {
			depth[ref] = n
			out = append(out, o)
		}
	}
	slices.SortStableFunc(out, func(a, b *protocol.SessionInfo) int {
		return cmp.Compare(depth[refOf(a)], depth[refOf(b)])
	})
	return out
}

// dropRedundant takes out of spaces, whose whereabouts w are, the sessions
// of the sections of IDs sections that are where they are kept without it.
func dropRedundant(w whereabouts, spaces []space, sessions []*protocol.SessionInfo, sections []string) []space {
	if len(w.kept) == 0 {
		return spaces
	}
	for _, s := range sessions {
		ref := refOf(s)
		i, ok := w.kept[ref]
		if !ok || i+1 != w.unkept(s) || !slices.Contains(sections, sectionID(w.set.Projects, s)) {
			continue
		}
		delete(w.kept, ref)
		key := shared.KeyOf(s)
		for j := range spaces {
			spaces[j].Sessions = slices.DeleteFunc(spaces[j].Sessions, func(k string) bool { return k == key })
		}
	}
	return spaces
}

// settleSections drops what the sections of IDs sections, just changed or
// put in another space, leave redundant.
func (m *model) settleSections(sections ...string) {
	l, sessions := signal.Peek(m.Spaces), m.sessions.peekList()
	groups := m.sectionsNow(l, sessions)
	m.updateSpaces(func(spaces []space) []space {
		l.Spaces = spaces
		return dropRedundant(whereaboutsInState(spaceSet{spaceList: l}, groups, m.sessions.subagentParents, true), spaces, sessions, sections)
	})
}

// changedSessions are the keys of the sessions kept elsewhere in after than
// in before, or in only one of them.
func changedSessions(before, after []space) []string {
	keeper := func(spaces []space) map[string]string {
		out := map[string]string{}
		for _, sp := range spaces {
			for _, key := range sp.Sessions {
				out[key] = cmp.Or(out[key], sp.ID)
			}
		}
		return out
	}
	was, now := keeper(before), keeper(after)
	var out []string
	for key, id := range was {
		if now[key] != id {
			out = append(out, key)
		}
	}
	for key := range now {
		if was[key] == "" {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// restoreSessions undoes in spaces what the edit from before to after
// changed of the sessions they keep, but for those moved again since.
func restoreSessions(spaces, before, after []space) []space {
	since := changedSessions(after, spaces)
	keys := slices.DeleteFunc(changedSessions(before, after), func(key string) bool { return slices.Contains(since, key) })
	for i := range spaces {
		sp := &spaces[i]
		sp.Sessions = slices.DeleteFunc(slices.Clone(sp.Sessions), func(key string) bool { return slices.Contains(keys, key) })
		if k := spaceIndex(before, sp.ID); k >= 0 {
			for _, key := range before[k].Sessions {
				if slices.Contains(keys, key) {
					sp.Sessions = append(sp.Sessions, key)
				}
			}
		}
	}
	return spaces
}

// contents are what groups list, for moveTo: the sections, but those only
// lent to the space for the sessions it keeps, and the sessions.
func contents(groups []sessionGroup) (sections []string, sessions []*protocol.SessionInfo) {
	for _, g := range groups {
		if g.KeptIn == "" {
			sections = append(sections, g.Key)
		}
		sessions = append(sessions, g.Sessions...)
	}
	return sections, sessions
}

// withSessions are the sessions listed, with those of news as they are
// there.
func (m *model) withSessions(news []*protocol.SessionInfo) []*protocol.SessionInfo {
	list := slices.Clone(m.sessions.peekList())
	for _, s := range news {
		if i := slices.IndexFunc(list, func(o *protocol.SessionInfo) bool { return o.GetId() == s.GetId() }); i >= 0 {
			list[i] = s
		} else {
			list = append(list, s)
		}
	}
	return list
}

func directSSH(s *protocol.SessionInfo) bool {
	return config.IsSSHNodeID(s.GetNodeId()) || s.GetCaps()&protocol.CapDirectSSH != 0
}

// moveSessionTab moves session s's tab, if space from (by ID) has one, to
// space to (by ID).
func (m *model) moveSessionTab(s *protocol.SessionInfo, from, to string) {
	if from == to || from == allSpaceID || from == "" || to == "" {
		return
	}
	set, id := m.spacesNow(), s.GetId()
	held := m.layoutsOfTab(from, id)
	if len(held) == 0 {
		return
	}
	m.addTabTo(layoutKey(to, sessionScope(set.Projects, s).context()), id)
	m.removeTabFrom(id, held)
}

// addTabTo gives the layout of key tab id, behind the one it shows, unless it
// has it.
func (m *model) addTabTo(key, id string) {
	m.editLayoutForKey(key, func(root *layoutNode) int {
		if root.groupOf(id) == nil {
			g := root.groups()[0]
			g.Tabs = append(g.Tabs, id)
			g.Active = cmp.Or(g.Active, id)
		}
		return 0
	})
}

// layoutsOfTab are the keys of the layouts of the space of ID space that
// have tab id.
func (m *model) layoutsOfTab(space, id string) (keys []string) {
	for _, key := range append(slices.Collect(maps.Keys(m.ws.layouts)), m.ws.layoutKey) {
		if keySpace(key) == space && m.peekLayoutForKey(key).groupOf(id) != nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// removeTabFrom takes tab id out of the layouts of keys, which another has
// it in place of.
func (m *model) removeTabFrom(id string, keys []string) {
	for _, key := range keys {
		m.editLayoutForKey(key, func(root *layoutNode) int {
			root.removeTabs(func(tab string) bool { return tab == id })
			return 0
		})
	}
}

// Opening sessions ------------------------------------------------------------

// origin is where the user asked for a session. It is taken as they ask: by
// the time the session has started they may have gone to another space.
type origin struct {
	tab    string // the new session's tab, "" for none
	window string // the Space window, by its space's ID; "" for the main window
	space  string // the space to keep the session in, by ID
	shown  string // the space the main window showed
}

// originOf is the origin of a session started from new session's tab tab,
// or, for "", from the window the user is in.
func (m *model) originOf(tab string) origin {
	set := m.spacesNow()
	shown := set.spaceID(set.Space)
	o := origin{tab: tab, space: shown, shown: shown}
	key := m.findLayoutOfTab(tab)
	if ref, ok := paneOfOwner(m.focusedWindow()); key == "" && ok {
		key = ref.Key
	}
	if key != "" {
		o.space = keySpace(key)
		if key != m.ws.layoutKey {
			o.window = m.dialogOwnerForSpace(o.space)
		}
	} else if owner := m.focusedOwner(); owner != "" {
		o.window, o.space = owner, owner
	}
	return o
}

// originFrom is the origin of a session made from session id, as a branch
// of it: the window id is used in, and the space that lists id.
func (m *model) originFrom(id string) origin {
	set := m.spacesNow()
	shown := set.spaceID(set.Space)
	o := origin{window: m.dialogOwnerForSpace(m.windowOwnerForSession(id)), space: shown, shown: shown}
	if s, ok := m.session(id); ok {
		o.space = set.spaceID(m.whereabouts().of(s))
	}
	return o
}

// opened takes in session info, just opened for what the user asked at o,
// and keeps it in its space.
func (m *model) opened(o origin, info *protocol.SessionInfo) {
	m.noteRepoHooks(info)
	m.noteOpenedSession(info)
	m.sessions.appendIfMissing(info)
	m.moveTo(o.space, nil, []*protocol.SessionInfo{info})
}

// showOpened shows session info, opened from o, where it was asked for: in
// the Space window, or in the main window while that has not gone to
// another space. Else its tab waits in its space.
func (m *model) showOpened(o origin, info *protocol.SessionInfo) {
	id := info.GetId()
	if sw := m.layout.spaceWindow(o.window); o.window != "" && sw != nil {
		m.spaceWindowSelectSession(sw, id)
		return
	}
	set := m.spacesNow()
	at := spaceIndex(set.Spaces, o.space) + 1
	if at == allSpace && (o.space != allSpaceID || !set.hasSpace(allSpace)) {
		at = m.whereabouts().of(info) // the space is gone
	}
	switch shown := set.spaceID(set.Space); {
	case set.Space == allSpace || set.Space == at:
	case at != allSpace && o.window == "" && shown == o.shown:
		m.setSpace(at)
	default:
		space, context := set.spaceID(at), sessionScope(set.Projects, info).context()
		m.ws.contexts[space] = context
		m.activateTabInKey(layoutKey(space, context), 0, id)
		return
	}
	m.selectSession(id)
}

// Tidying up ------------------------------------------------------------------

// tidyKeptSessions lets go of the sessions kept in a space that are gone
// for good: missing for leftoverAfter while their node was live, and not to
// be brought back with an undo. Those one of them spawned are kept in its
// place, once all are listed or gone for good too: until then one may come
// back, as its node does, and only the kept one says where it belongs. UI
// goroutine.
func (m *model) tidyKeptSessions(sessions []*protocol.SessionInfo, live map[string]bool, now time.Time) {
	set := m.spacesNow()
	hasKept := false
	for _, sp := range set.Spaces {
		if len(sp.Sessions) > 0 {
			hasKept = true
			break
		}
	}
	missing := m.sessions.keptMissing
	if !hasKept {
		clear(missing)
		return
	}
	kept := set.placement().Kept()
	if len(kept) == 0 {
		clear(missing)
		return
	}
	parents := maps.Clone(m.sessions.rememberedParents())
	if parents == nil {
		parents = shared.SessionParents{}
	}
	listed := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		key := shared.KeyOf(s)
		listed[key] = true
		if id := s.GetParentSessionId(); id != "" {
			parents[key] = shared.SessionKey(cmp.Or(s.GetParentNodeId(), s.GetNodeId()), id)
		}
	}
	watched := map[string]bool{}
	gone := func(key string) bool {
		watched[key] = true
		node, id, _ := shared.SplitLocation(key)
		if listed[key] || !live[node] || m.sessions.canUndoClose(id) {
			delete(missing, key)
			return false
		}
		if _, ok := missing[key]; !ok {
			missing[key] = now
		}
		return now.Sub(missing[key]) >= leftoverAfter
	}
	edits := map[string]int{} // by session, the space that keeps it from now on, -1 for none
	for _, s := range sessions {
		key := shared.KeyOf(s)
		parent := parents[key]
		if _, own := kept[key]; own || parent == "" || directSSH(s) || !gone(parent) {
			continue
		}
		if i, ok := kept.Space(parent, parents); ok {
			edits[key] = i
		}
	}
	var awaited []string // the sessions that may come back
	awaiting := map[string]bool{}
	for key := range parents {
		near, ok := kept.Nearest(key, parents)
		node, id, _ := shared.SplitLocation(key)
		if ok && near != key && !listed[key] && !config.IsSSHNodeID(node) && !gone(key) {
			awaited, awaiting[near] = append(awaited, id), true
		}
	}
	for key := range kept {
		if gone(key) && !awaiting[key] {
			edits[key] = -1
		}
	}
	m.sessions.pruneSubagentParents(sessions, append(awaited, m.allTabs()...), nil)
	maps.DeleteFunc(missing, func(key string, _ time.Time) bool { return !watched[key] })
	if len(edits) == 0 {
		return
	}
	m.updateSpaces(func(spaces []space) []space {
		for i := range spaces {
			spaces[i].Sessions = slices.DeleteFunc(spaces[i].Sessions, func(key string) bool { _, ok := edits[key]; return ok })
		}
		for _, key := range slices.Sorted(maps.Keys(edits)) {
			if i := edits[key]; i >= 0 {
				spaces[i].Sessions = append(spaces[i].Sessions, key)
			}
		}
		return spaces
	})
}
