package workspace

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Placement is what places sections and sessions in spaces. Every front-end
// places them by it, or, on Android, by a port of it.
type Placement struct {
	Spaces  []SpacePlaces
	Default string // the ID of the space of what nothing else places; "" for the first
}

// SpacePlaces is what one space places in it; see protocol.SpaceEntry.
type SpacePlaces struct {
	ID                                 string
	Owners, Projects, Hidden, Sessions []string
}

// PlacementOf is the placement of the spaces of st that show.
func PlacementOf(st *protocol.WorkspaceState) Placement {
	p := Placement{Default: st.GetDefaultSpace().GetValue()}
	for _, sp := range Spaces(st) {
		p.Spaces = append(p.Spaces, SpacePlaces{
			ID:       sp.GetId(),
			Owners:   Members(sp.GetOwners()),
			Projects: SpaceProjects(st, sp),
			Hidden:   SpaceHidden(st, sp),
			Sessions: Members(sp.GetSessions()),
		})
	}
	return p
}

// Reason is why a section is in the space it is.
type Reason int

const (
	ByDefault Reason = iota // no other space places it
	ByProject               // it was moved there
	ByOwner                 // an owner of its repositories is the space's
)

// Section is the index in Spaces of the space section key, whose
// repositories owners hold, is in, and why: the first it was moved to, else
// the first holding one of its owners, else the default. It is -1 when
// there are no spaces.
func (p Placement) Section(key string, owners []string) (int, Reason) {
	for i, sp := range p.Spaces {
		if slices.Contains(sp.Projects, key) {
			return i, ByProject
		}
	}
	for i, sp := range p.Spaces {
		if !slices.Contains(sp.Hidden, key) && slices.ContainsFunc(owners, func(o string) bool { return HasOwner(sp.Owners, o) }) {
			return i, ByOwner
		}
	}
	return p.Fallback(), ByDefault
}

// Fallback is the index of the space of what nothing else places: the
// default, else the first; -1 when there are none.
func (p Placement) Fallback() int {
	if len(p.Spaces) == 0 {
		return -1
	}
	return max(slices.IndexFunc(p.Spaces, func(sp SpacePlaces) bool { return sp.ID == p.Default }), 0)
}

// HasOwner reports whether want is among owners, whatever its case.
func HasOwner(owners []string, want string) bool {
	return slices.ContainsFunc(owners, func(o string) bool { return strings.EqualFold(o, want) })
}

// KeptSessions are the sessions kept in a space whichever their section is
// in, by SessionKey, each with the index of its space.
type KeptSessions map[string]int

// Kept are the sessions the spaces keep; the first space to list one has it.
func (p Placement) Kept() KeptSessions {
	kept := KeptSessions{}
	for i, sp := range p.Spaces {
		for _, key := range sp.Sessions {
			if _, ok := kept[key]; !ok {
				kept[key] = i
			}
		}
	}
	return kept
}

// Space is the index of the space that keeps the session of key, itself or
// with the one that spawned it (Nearest); ok is false for one that goes with
// its section.
func (k KeptSessions) Space(key string, parents SessionParents) (i int, ok bool) {
	near, ok := k.Nearest(key, parents)
	return k[near], ok
}

// Nearest is the kept session the one of key is listed with: itself, or else
// the nearest of those that spawned it, as parents says. A parent that has
// ended counts still, for as long as it is kept.
func (k KeptSessions) Nearest(key string, parents SessionParents) (near string, ok bool) {
	for seen := map[string]bool{}; key != "" && !seen[key]; key = parents[key] {
		if _, ok := k[key]; ok {
			return key, true
		}
		seen[key] = true
	}
	return "", false
}

// SessionParents are the sessions that spawned others, by the SessionKeys
// of those.
type SessionParents map[string]string

// ParentsOf are the parents sessions say they have.
func ParentsOf(sessions []*protocol.SessionInfo) SessionParents {
	parents := SessionParents{}
	for _, s := range sessions {
		if id := s.GetParentSessionId(); id != "" {
			parents[KeyOf(s)] = SessionKey(cmp.Or(s.GetParentNodeId(), s.GetNodeId()), id)
		}
	}
	return parents
}

// SessionKey is what a space keeps a session by: its node and its ID.
func SessionKey(node, id string) string { return node + "\x00" + id }

// KeyOf is the SessionKey of s.
func KeyOf(s *protocol.SessionInfo) string { return SessionKey(s.GetNodeId(), s.GetId()) }
