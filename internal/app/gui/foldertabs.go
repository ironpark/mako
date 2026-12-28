package gui

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A project of several folders keeps tabs and panes for each of its folders,
// as a project of one does for itself: the context a space keeps them by
// (layoutKey) is a scope, the project's section with, of several folders, the
// one they are for. As folders join a project, leave it or are keyed anew,
// the tabs kept for each go along (followFolders); those kept for a project of
// several as a whole, as they once were, go each to its own folder's
// (splitFolders).

// folderMark sets the folder apart from the section in a context.
const folderMark = "\x1f"

// context is the set of tabs scope k is kept by in a space.
func (k scopeKey) context() string {
	if k.Root == "" {
		return projectContext(k.Section)
	}
	return projectContext(k.Section) + folderMark + k.Root
}

// contextScope is the scope context is of, false for one of no project.
func contextScope(context string) (scopeKey, bool) {
	id, ok := strings.CutPrefix(context, "project:")
	if !ok {
		return scopeKey{}, false
	}
	section, root, _ := strings.Cut(id, folderMark)
	return scopeKey{Section: section, Root: root}, true
}

// severalFolders is the project of defs that k names as a whole, if it has
// several folders.
func (k scopeKey) severalFolders(defs []project) (project, bool) {
	if i := projectByID(defs, k.Section); k.Root == "" && i >= 0 && len(defs[i].Roots) > 1 {
		return defs[i], true
	}
	return project{}, false
}

// folderShown is the scope whose tabs show in space for k: k, or for a
// project of several folders, the one of them shown there, else the first
// with tabs open, or with sessions. One archived is none of them while
// another is not.
func (m *model) folderShown(space string, k scopeKey) scopeKey {
	p, ok := k.severalFolders(m.projectsNow())
	if !ok {
		return k
	}
	of := func(r projectRoot) scopeKey { return scopeKey{Section: p.ID, Root: rootKey(r)} }
	set := m.spacesNow()
	roots := slices.DeleteFunc(slices.Clone(p.Roots), func(r projectRoot) bool {
		if !slices.Contains(set.ArchivedProjects, of(r)) {
			return false
		}
		where := m.whereabouts()
		return !slices.ContainsFunc(m.sessions.peekList(), func(s *protocol.SessionInfo) bool {
			return !m.archived(s.GetId()) && sessionScope(set.Projects, s) == of(r) &&
				(space == set.spaceID(allSpace) || space == set.spaceID(where.of(s)))
		})
	})
	if len(roots) == 0 {
		roots = p.Roots
	}
	if cur, ok := contextScope(m.ws.contexts[space]); ok && slices.ContainsFunc(roots, func(r projectRoot) bool { return of(r) == cur }) {
		return cur
	}
	tabs := func(k scopeKey) bool {
		return !empty(m.peekLayoutForKey(layoutKey(space, k.context())))
	}
	for _, r := range roots {
		if tabs(of(r)) {
			return of(r)
		}
	}
	if tabs(k) {
		return k // not known yet to be of which
	}
	for _, r := range roots {
		if slices.ContainsFunc(m.sessions.peekList(), func(s *protocol.SessionInfo) bool {
			return !m.archived(s.GetId()) && sessionScope(set.Projects, s) == of(r)
		}) {
			return of(r)
		}
	}
	return of(roots[0])
}

// contextKeys are the keys of every set of tabs held, in order.
func (m *model) contextKeys() []string {
	keys := slices.Collect(maps.Keys(m.ws.layouts))
	if m.ws.layoutKey != "" && !slices.Contains(keys, m.ws.layoutKey) {
		keys = append(keys, m.ws.layoutKey)
	}
	slices.Sort(keys)
	return keys
}

// followFolders moves the tabs kept for each folder to where it is now that
// the projects, before until now, changed: into a project it joined, out of
// one it left, or under its new key. A section with no folder that says where
// it went goes where moved, by the sections' IDs, says.
func (m *model) followFolders(before []project, moved map[string]string) {
	defs := m.projectsNow()
	contexts := map[string]string{}
	note := func(context string) {
		k, ok := contextScope(context)
		if !ok {
			return
		}
		if to := k.after(before, defs, moved); to != k {
			contexts[context] = to.context()
		}
	}
	for _, key := range m.contextKeys() {
		_, context, _ := strings.Cut(key, "|")
		note(context)
	}
	for _, context := range m.ws.contexts {
		note(context)
	}
	for _, sw := range m.layout.spaceWindows {
		if sw != nil {
			note(signal.Peek(sw.context))
		}
	}
	// What is picked in the sidebar follows too: the folder, or the whole
	// project its tabs went to.
	m.chrome.moveScopes(func(_ string, k scopeKey) scopeKey {
		to := k.after(before, defs, moved)
		if k.Root == "" {
			to.Root = ""
		}
		return to
	})
	// A folder archived is so by its key there.
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.ArchivedProjects = rekeyed(l.ArchivedProjects, func(k scopeKey) scopeKey {
			// As the only folder left it stays one, not its project whole.
			if to := k.after(before, defs, moved); k.Root != "" && to != (scopeKey{Section: k.Section}) {
				return to
			}
			return k
		})
		return l
	})
	if len(contexts) > 0 {
		m.rekeyContexts(contexts)
	}
}

// after is where the tabs of scope k go as the projects before become defs.
func (k scopeKey) after(before, defs []project, moved map[string]string) scopeKey {
	if k.Section == "" {
		return k
	}
	folder, own := k.folder(before)
	if folder == nil {
		if to, ok := moved[k.Section]; ok {
			k.Section = to
		}
		return k
	}
	in := func(defs []project, id string) (scopeKey, bool) {
		for _, p := range defs {
			if id != "" && p.ID != id {
				continue
			}
			for _, r := range p.Roots {
				if !folder.same(r) {
					continue
				}
				if len(p.Roots) == 1 {
					return scopeKey{Section: p.ID}, true
				}
				return scopeKey{Section: p.ID, Root: rootKey(r)}, true
			}
		}
		return scopeKey{}, false
	}
	if to, ok := in(defs, k.Section); ok && own {
		return to
	}
	// A folder the sidebar grouped itself, as a clone taken out of a
	// project, stays so until a project takes it in.
	_, was := in(before, "")
	to, ok := in(defs, "")
	switch {
	case ok && (own || !was):
		return to
	case !own:
		if to, ok := moved[k.Section]; ok && !was {
			return scopeKey{Section: to}
		}
		// Its section is named otherwise while a project has the name.
		return scopeKey{Section: sectionKey(defs, strings.TrimPrefix(k.Section, freePrefix))}
	case len(folder.Locations) > 0:
		at := folder.Locations[0]
		return scopeKey{Section: sectionKey(defs, implicitKey(at.Node, at.Path, folder.Remote))}
	case folder.Remote != "":
		return scopeKey{Section: sectionKey(defs, implicitKey("", "", folder.Remote))}
	}
	return k
}

// folder is the one folder scope k is of among defs, nil if it says none, and
// whether it is a project's own.
func (k scopeKey) folder(defs []project) (_ *projectRoot, own bool) {
	if i := projectByID(defs, k.Section); i >= 0 {
		for _, r := range defs[i].Roots {
			if k.Root == "" && len(defs[i].Roots) == 1 || k.Root != "" && rootKey(r) == k.Root {
				return &r, true
			}
		}
		if k.Root == "" {
			return nil, true
		}
	}
	key, own := strings.TrimPrefix(k.Section, freePrefix), false
	if k.Root != "" {
		key, own = k.Root, true
		if !strings.Contains(key, "\x00") {
			return &projectRoot{Remote: key}, own
		}
	}
	if remote, ok := strings.CutPrefix(key, "repo:"); ok {
		return &projectRoot{Remote: remote}, own
	}
	if node, dir, ok := strings.Cut(key, "\x00"); ok {
		return &projectRoot{Locations: []fileRoot{{Node: node, Path: dir}}}, own
	}
	return nil, own
}

// same reports whether r and o are one folder, though its repository or
// where it is may have become known, or changed, since.
func (r projectRoot) same(o projectRoot) bool {
	return r.ID != "" && r.ID == o.ID ||
		r.Remote != "" && strings.EqualFold(r.Remote, o.Remote) ||
		slices.ContainsFunc(r.Locations, func(l fileRoot) bool { return slices.Contains(o.Locations, l) })
}

// splitFolders gives each folder of a project of several the tabs of its own
// among those kept for the project as a whole, in the panes they were in. A
// tab of no folder goes with the one before it, and a session not known yet
// waits until it is.
func (m *model) splitFolders() {
	defs := m.projectsNow()
	groups := sync.OnceValue(func() []sessionGroup { return m.sectionsNow(signal.Peek(m.Spaces), m.sessions.peekList()) })
	changed := false
	for _, key := range m.contextKeys() {
		space, context, _ := strings.Cut(key, "|")
		k, _ := contextScope(context)
		p, ok := k.severalFolders(defs)
		root := m.peekLayoutForKey(key)
		if !ok || empty(root) {
			continue
		}
		of := m.foldersOf(root, p, defs, groups())
		if len(of) == 0 {
			continue
		}
		changed = true
		shown := root.group(root.Focused)
		if key == m.ws.layoutKey {
			shown = root.group(m.layout.peekFocusGroup())
		}
		if shown == nil {
			shown = root.groups()[0]
		}
		front := scopeKey{Section: p.ID, Root: cmp.Or(of[shown.Active], of[firstTab(root, of)])}
		for _, r := range p.Roots {
			m.giveTabs(layoutKey(space, scopeKey{Section: p.ID, Root: rootKey(r)}.context()), root, func(id string) bool { return of[id] == rootKey(r) })
		}
		rest := root.clone()
		rest.removeTabs(func(id string) bool { return of[id] != "" })
		if m.ws.contexts[space] == context {
			m.ws.contexts[space] = front.context()
		}
		for _, sw := range m.layout.spaceWindows {
			if sw != nil && sw.peekLayoutKey() == key {
				signal.Set(sw.context, front.context())
			}
		}
		if key == m.ws.layoutKey {
			m.showLayout(layoutKey(space, front.context()))
		}
		delete(m.ws.layouts, key)
		if rest = rest.prune(); rest != nil && !empty(rest) {
			m.ws.layouts[key] = rest
		}
	}
	// A project picked as a whole shows one of its folders.
	for space, context := range m.ws.contexts {
		if k, ok := contextScope(context); ok {
			m.ws.contexts[space] = m.folderShown(space, k).context()
		}
	}
	for _, sw := range m.layout.spaceWindows {
		if sw == nil {
			continue
		}
		if k, ok := contextScope(signal.Peek(sw.context)); ok {
			signal.Set(sw.context, m.folderShown(sw.spaceID, k).context())
		}
	}
	space, context, _ := strings.Cut(m.ws.layoutKey, "|")
	if k, ok := contextScope(context); ok {
		m.showLayout(layoutKey(space, m.folderShown(space, k).context()))
	}
	if changed {
		m.forgetClosedTabs()
		m.bumpWorkspaceRev()
		m.workspaceChanged()
	}
}

// firstTab is the first tab of root that is in of.
func firstTab(root *layoutNode, of map[string]string) string {
	for _, g := range root.groups() {
		for _, id := range g.Tabs {
			if of[id] != "" {
				return id
			}
		}
	}
	return ""
}

// foldersOf are the folders, by rootKey, of project p that the tabs of root
// are of, without those of sessions not known yet.
func (m *model) foldersOf(root *layoutNode, p project, defs []project, groups []sessionGroup) map[string]string {
	of := map[string]string{}
	known := ""
	var none []string // before the first tab of a folder
	for _, g := range root.groups() {
		for _, id := range g.Tabs {
			if _, ok := m.session(id); isSessionTab(id) && !ok {
				continue
			}
			if k, ok := m.tabScopeInGroups(id, defs, groups); ok && k.Section == p.ID && k.Root != "" {
				known = k.Root
			} else if known == "" {
				none = append(none, id)
				continue
			}
			of[id] = known
		}
	}
	for _, id := range none {
		of[id] = cmp.Or(of[firstTab(root, of)], rootKey(p.Roots[0]))
	}
	return of
}

// giveTabs gives the layout of key those tabs of from that pick says, in the
// panes from has them in, or beside those it has already.
func (m *model) giveTabs(key string, from *layoutNode, pick func(id string) bool) {
	part := from.clone()
	part.removeTabs(func(id string) bool { return !pick(id) })
	if part = part.prune(); part == nil || empty(part) {
		return
	}
	if key != m.ws.layoutKey && (m.ws.layouts[key] == nil || empty(m.ws.layouts[key])) {
		m.ws.layouts[key] = part
		return
	}
	for _, g := range part.groups() {
		for _, id := range g.Tabs {
			if key != m.ws.layoutKey || m.bringBack(id) {
				m.addTabTo(key, id)
			}
		}
	}
}
