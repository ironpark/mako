package workspace

import (
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// Compact drops from st, in place, what has been deleted for longer than
// crdt.TombstoneRetention at physNow, and reports whether it dropped
// anything. Nothing that shows is dropped, and nothing whose stamps are not
// all expired (crdt.Expired): what has a counted stamp, a quarantined one,
// or one made within the retention stays, so that every node, compacting at
// about the same time, drops the same. What it drops:
//
//   - an element of a set that is not in it;
//   - a layout or window layout deleted, and a layout of a deleted space;
//   - a name or look cleared, and one that went with a deleted project;
//   - a pin or a membership of a space that went with a deleted project;
//   - a deleted root of a project.
//
// A deleted space or project is kept, as only its creation and deletion:
// that a project is deleted, rather than never was, is what hides what
// still refers to it, and a state holding projects is what says what the
// projects are.
//
// A node that held what is dropped, never having seen it deleted, and
// comes back after the retention, brings it back; that is what bounds what
// a state accumulates.
func Compact(st *protocol.WorkspaceState, physNow int64) (changed bool) {
	if st == nil {
		return false
	}
	c := compactor{physNow}
	gone := func(section func(key string) string) func(string, *protocol.ElementMeta) bool {
		return func(key string, e *protocol.ElementMeta) bool { return goneWith(st, section(key), e.GetAddedAt()) }
	}
	for id, sp := range st.GetSpaces() {
		if !visible(sp.GetCreatedAt(), sp.GetDeletedAt(), spaceKey(id)) && c.expired(func(fn func(*protocol.HLC)) { spaceClocks(sp, fn) }) {
			changed = shrink(sp, &protocol.SpaceEntry{Id: sp.GetId(), CreatedAt: sp.GetCreatedAt(), DeletedAt: sp.GetDeletedAt()}) || changed
		}
		changed = c.set(sp.GetOwners(), nil) || changed
		changed = c.set(sp.GetProjects(), gone(itself)) || changed
		changed = c.set(sp.GetHidden(), gone(itself)) || changed
		changed = c.set(sp.GetSessions(), nil) || changed
	}
	for id, p := range st.GetProjects() {
		if !visible(p.GetCreatedAt(), p.GetDeletedAt(), projectKey(id)) && c.expired(func(fn func(*protocol.HLC)) { projectClocks(p, fn) }) {
			changed = shrink(p, &protocol.ProjectEntry{Id: p.GetId(), CreatedAt: p.GetCreatedAt(), DeletedAt: p.GetDeletedAt()}) || changed
			continue
		}
		for rid, r := range p.GetRoots() {
			if !visible(r.GetCreatedAt(), r.GetDeletedAt(), rootKey(projectKey(id), rid)) && c.expired(func(fn func(*protocol.HLC)) { rootClocks(r, fn) }) {
				delete(p.Roots, rid)
				changed = true
				continue
			}
			changed = c.set(r.GetLocations(), nil) || changed
			changed = c.set(r.GetDeclined(), nil) || changed
		}
	}
	for key, n := range st.GetNames() {
		if (n.GetValue() == "" || goneWith(st, key, n.GetClock())) && c.expired(func(fn func(*protocol.HLC)) { visit(fn, n.GetClock()) }) {
			delete(st.Names, key)
			changed = true
		}
	}
	for key, l := range st.GetLooks() {
		if lookOf(st, key, l) == (Look{}) && c.expired(func(fn func(*protocol.HLC)) { visit(fn, l.GetIcon().GetClock(), l.GetColor().GetClock()) }) {
			delete(st.Looks, key)
			changed = true
		}
	}
	changed = c.set(st.GetPinnedProjects(), gone(scopeSection(st))) || changed
	changed = c.set(st.GetPinnedSessions(), nil) || changed
	changed = c.set(st.GetArchivedProjects(), gone(scopeSection(st))) || changed
	changed = c.set(st.GetArchivedSessions(), nil) || changed
	// What was taken back of agent_links stays, however old: a node long away
	// would otherwise bring back what the user took from agents. There is one
	// entry for each pair of projects they ever allowed.
	for key, l := range st.GetLayouts() {
		space, _, scoped := strings.Cut(key, "|")
		if (l.GetDeleted() || scoped && deletedSpace(st, space)) && crdt.Expired(hlc(l.GetClock()), physNow) {
			delete(st.Layouts, key)
			changed = true
		}
	}
	for name, l := range st.GetWindowLayouts() {
		if l.GetDeleted() && crdt.Expired(hlc(l.GetClock()), physNow) {
			delete(st.WindowLayouts, name)
			changed = true
		}
	}
	return changed
}

// compactor compacts one state at one time.
type compactor struct{ physNow int64 }

// expired reports whether every stamp walk visits has expired.
func (c compactor) expired(walk func(fn func(*protocol.HLC))) bool {
	all := true
	walk(func(h *protocol.HLC) { all = all && crdt.Expired(hlc(h), c.physNow) })
	return all
}

// set drops the elements of a set whose stamps have all expired and that
// are not in it, or, by gone when not nil, refer to what no longer shows.
func (c compactor) set(set map[string]*protocol.ElementMeta, gone func(key string, e *protocol.ElementMeta) bool) (changed bool) {
	for k, e := range set {
		if (!metaOf(e).Active(k) || gone != nil && gone(k, e)) && c.expired(func(fn func(*protocol.HLC)) { metaClocks(e, fn) }) {
			delete(set, k)
			changed = true
		}
	}
	return changed
}

// shrink makes entity hold only what kept holds, and reports whether it
// held more.
func shrink[M proto.Message](entity, kept M) bool {
	if proto.Equal(entity, kept) {
		return false
	}
	proto.Reset(entity)
	proto.Merge(entity, kept)
	return true
}
