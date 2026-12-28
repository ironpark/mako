package workspace

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// Reading the state. An entity shows while it was created later than it
// was deleted: a deletion wins over edits made to it meanwhile, which are
// kept. A window that creates it again removes what its document of it does
// not have (Diff). What refers to an entity that does not show, a space
// listing a deleted project, a pin of it, its name or look, the layouts of
// a deleted space, is kept too, and left out here. A project's ID can be the
// key of the section the sidebar groups its folder in once it is gone, so
// what was written of it since its deletion is of that section, and shows.

// visible reports whether an entity created and deleted at these stamps
// shows; key is its spaceKey, projectKey or rootKey.
func visible(created, deleted *protocol.HLC, key string) bool {
	return hlc(created).After(hlc(deleted), key)
}

// Spaces are the spaces that show, by rank and then by ID.
func Spaces(st *protocol.WorkspaceState) []*protocol.SpaceEntry {
	var out []*protocol.SpaceEntry
	for id, sp := range st.GetSpaces() {
		if visible(sp.GetCreatedAt(), sp.GetDeletedAt(), spaceKey(id)) {
			out = append(out, sp)
		}
	}
	slices.SortFunc(out, func(a, b *protocol.SpaceEntry) int {
		return cmp.Or(cmp.Compare(a.GetRank().GetValue(), b.GetRank().GetValue()), cmp.Compare(a.GetId(), b.GetId()))
	})
	return out
}

// Projects are the projects that show, by rank and then by ID.
func Projects(st *protocol.WorkspaceState) []*protocol.ProjectEntry {
	var out []*protocol.ProjectEntry
	for id, p := range st.GetProjects() {
		if visible(p.GetCreatedAt(), p.GetDeletedAt(), projectKey(id)) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b *protocol.ProjectEntry) int {
		return cmp.Or(cmp.Compare(a.GetRank().GetValue(), b.GetRank().GetValue()), cmp.Compare(a.GetId(), b.GetId()))
	})
	return out
}

// Roots are the roots of p that show, by rank and then by ID.
func Roots(p *protocol.ProjectEntry) []*protocol.ProjectRootEntry {
	var out []*protocol.ProjectRootEntry
	for id, r := range p.GetRoots() {
		if visible(r.GetCreatedAt(), r.GetDeletedAt(), rootKey(projectKey(p.GetId()), id)) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b *protocol.ProjectRootEntry) int {
		return cmp.Or(cmp.Compare(a.GetRank().GetValue(), b.GetRank().GetValue()), cmp.Compare(a.GetId(), b.GetId()))
	})
	return out
}

// Members are the elements in a set, by rank and then by themselves.
func Members(set map[string]*protocol.ElementMeta) []string {
	s := make(crdt.Set, len(set))
	for k, e := range set {
		s[k] = metaOf(e)
	}
	return s.Members()
}

// deletedProject reports whether id is a project that does not show. A
// section's ID that is no project's, one the sidebar groups by itself, is
// not.
func deletedProject(st *protocol.WorkspaceState, id string) bool {
	p, ok := st.GetProjects()[id]
	return ok && !visible(p.GetCreatedAt(), p.GetDeletedAt(), projectKey(id))
}

// goneWith reports whether what was written of section id at the stamp at
// went with a project of that ID: one deleted since. What is written in the
// edit that deletes it, as undoing the making of a project gives the section
// its name back, is the section's.
func goneWith(st *protocol.WorkspaceState, id string, at *protocol.HLC) bool {
	return deletedProject(st, id) && hlc(st.GetProjects()[id].GetDeletedAt()).After(hlc(at), projectKey(id))
}

// shownMembers are the elements in a set, in order, but those that went with
// a deleted project; section is the ID of the section an element refers to.
func shownMembers(st *protocol.WorkspaceState, set map[string]*protocol.ElementMeta, section func(key string) string) []string {
	return slices.DeleteFunc(Members(set), func(key string) bool { return goneWith(st, section(key), set[key].GetAddedAt()) })
}

// itself is the section of an element that is a section's ID.
func itself(id string) string { return id }

// scopeSection is the section of a "section\x00root" key of st.
func scopeSection(st *protocol.WorkspaceState) func(key string) string {
	return func(key string) string {
		section, _ := splitScope(st, key)
		return section
	}
}

// splitScope is the section and root of a "section\x00root" key. Either may
// hold a NUL itself, as a folder's "node\x00path" does; but only a project
// has roots, so what comes before one is a project's ID.
func splitScope(st *protocol.WorkspaceState, key string) (section, root string) {
	if section, whole := strings.CutSuffix(key, "\x00"); whole {
		return section, ""
	}
	for i := range len(key) {
		if key[i] != 0 {
			continue
		}
		if _, ok := st.GetProjects()[key[:i]]; ok {
			return key[:i], key[i+1:]
		}
	}
	section, root, _ = strings.Cut(key, "\x00")
	return section, root
}

// deletedSpace reports whether id is a space that does not show; the
// space of every session is none.
func deletedSpace(st *protocol.WorkspaceState, id string) bool {
	sp, ok := st.GetSpaces()[id]
	return ok && !visible(sp.GetCreatedAt(), sp.GetDeletedAt(), spaceKey(id))
}

// SpaceProjects are the sections moved to sp, in order, but those that went
// with a deleted project.
func SpaceProjects(st *protocol.WorkspaceState, sp *protocol.SpaceEntry) []string {
	return shownMembers(st, sp.GetProjects(), itself)
}

// SpaceHidden are the sections left out of sp, but those that went with a
// deleted project.
func SpaceHidden(st *protocol.WorkspaceState, sp *protocol.SpaceEntry) []string {
	return shownMembers(st, sp.GetHidden(), itself)
}

// PinnedProjects are the pinned sections and roots, as "section\x00root",
// in order, but those that went with a deleted project.
func PinnedProjects(st *protocol.WorkspaceState) []string {
	return shownMembers(st, st.GetPinnedProjects(), scopeSection(st))
}

// PinnedSessions are the pinned sessions, by ID, in order.
func PinnedSessions(st *protocol.WorkspaceState) []string {
	return Members(st.GetPinnedSessions())
}

// ArchivedProjects are the archived sections and roots, as "section\x00root",
// in order, but those that went with a deleted project.
func ArchivedProjects(st *protocol.WorkspaceState) []string {
	return shownMembers(st, st.GetArchivedProjects(), scopeSection(st))
}

// ArchivedSessions are the archived sessions, by ID, in order.
func ArchivedSessions(st *protocol.WorkspaceState) []string {
	return Members(st.GetArchivedSessions())
}

// Names are the names given to sections, by section key, but those that went
// with a deleted project and those cleared.
func Names(st *protocol.WorkspaceState) map[string]string {
	out := map[string]string{}
	for key, n := range st.GetNames() {
		if n.GetValue() != "" && !goneWith(st, key, n.GetClock()) {
			out[key] = n.GetValue()
		}
	}
	return out
}

// Look is a section's icon and colour, by name; "" for none.
type Look struct{ Icon, Color string }

// Looks are the sections' looks, by section key, but what of them went with
// a deleted project and those with nothing set.
func Looks(st *protocol.WorkspaceState) map[string]Look {
	out := map[string]Look{}
	for key, l := range st.GetLooks() {
		if look := lookOf(st, key, l); look != (Look{}) {
			out[key] = look
		}
	}
	return out
}

// lookOf is what shows of l, the look of section key.
func lookOf(st *protocol.WorkspaceState, key string, l *protocol.LookEntry) Look {
	value := func(r *protocol.StringReg) string {
		if goneWith(st, key, r.GetClock()) {
			return ""
		}
		return r.GetValue()
	}
	return Look{Icon: value(l.GetIcon()), Color: value(l.GetColor())}
}

// Layout is the pane tree kept under key, "spaceID|context"; nil when there
// is none, it was deleted, or its space was.
func Layout(st *protocol.WorkspaceState, key string) *protocol.LayoutEntry {
	l := st.GetLayouts()[key]
	if l == nil || l.GetDeleted() {
		return nil
	}
	if space, _, ok := strings.Cut(key, "|"); ok && deletedSpace(st, space) {
		return nil
	}
	return l
}

// WindowLayout is the window layout named name; nil when there is none or
// it was deleted.
func WindowLayout(st *protocol.WorkspaceState, name string) *protocol.LayoutEntry {
	l := st.GetWindowLayouts()[name]
	if l == nil || l.GetDeleted() {
		return nil
	}
	return l
}

// LocationKey is the key of a root's location: a folder on a node. A path
// may hold a colon, and no node ID or path holds a NUL.
func LocationKey(node, path string) string { return node + "\x00" + path }

// SplitLocation is the node and path of a location's key; ok is false for
// a key that is none.
func SplitLocation(key string) (node, path string, ok bool) {
	return strings.Cut(key, "\x00")
}

// Scopes are the projects that show as node has them: for each with a
// folder there, its ID, name, whether it gives its agents the others, and
// its folders there, by its roots' order and their locations', each once.
// It is what a daemon keeps for its agents (SetProjects), as the window
// used to tell it.
func Scopes(st *protocol.WorkspaceState, node string) []*protocol.ProjectScope {
	var out []*protocol.ProjectScope
	for _, p := range Projects(st) {
		s := &protocol.ProjectScope{Id: p.GetId(), Name: p.GetName().GetValue(), GiveDirs: p.GetGiveDirs().GetValue()}
		for _, r := range Roots(p) {
			for _, key := range Members(r.GetLocations()) {
				n, path, ok := SplitLocation(key)
				if ok && n == node && path != "" && !slices.Contains(s.Paths, path) {
					s.Paths = append(s.Paths, path)
				}
			}
		}
		if len(s.Paths) > 0 {
			out = append(out, s)
		}
	}
	return out
}
