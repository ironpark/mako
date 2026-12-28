package workspace

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/sys/pathscope"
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

// Reason is why a section, or a session, is in the space it is.
type Reason int

const (
	ByDefault Reason = iota // no other space places it
	ByProject               // it was moved there
	ByOwner                 // an owner of its repositories is the space's
	ByKeeping               // the space keeps the session, or the one that spawned it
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
	total := 0
	for _, sp := range p.Spaces {
		total += len(sp.Sessions)
	}
	if total == 0 {
		return nil
	}
	kept := make(KeptSessions, total)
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
	if len(k) == 0 || key == "" {
		return "", false
	}
	if _, ok := k[key]; ok {
		return key, true
	}
	if len(parents) == 0 {
		return "", false
	}
	var seenBuf [8]string
	seenBuf[0] = key
	seenLen := 1
	var seenMap map[string]bool
	for key = parents[key]; key != ""; key = parents[key] {
		if seenMap != nil {
			if seenMap[key] {
				return "", false
			}
			seenMap[key] = true
		} else {
			for i := range seenLen {
				if seenBuf[i] == key {
					return "", false
				}
			}
			if seenLen < len(seenBuf) {
				seenBuf[seenLen] = key
				seenLen++
			} else {
				seenMap = make(map[string]bool, seenLen+1)
				for i := range seenLen {
					seenMap[seenBuf[i]] = true
				}
				seenMap[key] = true
			}
		}
		if _, ok := k[key]; ok {
			return key, true
		}
	}
	return "", false
}

// SessionParents are the sessions that spawned others, by the SessionKeys
// of those.
type SessionParents map[string]string

// ParentsOf are the parents sessions say they have.
func ParentsOf(sessions []*protocol.SessionInfo) SessionParents {
	var parents SessionParents
	for _, s := range sessions {
		if id := s.GetParentSessionId(); id != "" {
			if parents == nil {
				parents = SessionParents{}
			}
			parents[KeyOf(s)] = SessionKey(cmp.Or(s.GetParentNodeId(), s.GetNodeId()), id)
		}
	}
	return parents
}

// SessionKey is what a space keeps a session by: its node and its ID.
func SessionKey(node, id string) string { return node + "\x00" + id }

// KeyOf is the SessionKey of s.
func KeyOf(s *protocol.SessionInfo) string { return SessionKey(s.GetNodeId(), s.GetId()) }

// freePrefix sets a section the sidebar makes itself apart from a project
// that has its key as its ID. It mirrors internal/app/gui.freePrefix.
const freePrefix = "free:"

// SessionSection is the ID of the section session s is in: that of the
// project of projs that holds its folder, else of the one it joins by its
// remote, else the one the sidebar makes of its repository or folder. It
// mirrors internal/app/gui.sectionID, so that all agree on it.
func SessionSection(projs []*protocol.ProjectEntry, s *protocol.SessionInfo) string {
	node := s.GetNodeId()
	dir := s.GetProject()
	repo := s.GetRepo()
	remote := s.GetRemote()

	bestProj := ""
	bestDepth := -1
	for _, p := range projs {
		for _, r := range Roots(p) {
			for _, locKey := range Members(r.GetLocations()) {
				locNode, locPath, ok := SplitLocation(locKey)
				if ok && locNode == node && pathscope.Covers(locPath, dir, repo) && len(locPath) > bestDepth {
					bestProj = p.GetId()
					bestDepth = len(locPath)
				}
			}
		}
	}
	if bestDepth >= 0 {
		return bestProj
	}
	if remote != "" {
		atKey := LocationKey(node, cmp.Or(repo, dir))
		claims := 0
		remoteProj := ""
		for _, p := range projs {
			for _, r := range Roots(p) {
				if !strings.EqualFold(r.GetRemote().GetValue(), remote) {
					continue
				}
				claims++
				if !p.GetNoJoin().GetValue() && !slices.Contains(Members(r.GetDeclined()), atKey) {
					remoteProj = p.GetId()
				}
			}
		}
		if claims == 1 && remoteProj != "" {
			return remoteProj
		}
	}

	projFolder := cmp.Or(repo, dir)
	var impKey string
	if remote != "" {
		impKey = "repo:" + remote
	} else {
		impKey = LocationKey(node, projFolder)
	}
	for _, p := range projs {
		if p.GetId() == impKey {
			return freePrefix + impKey
		}
	}
	return impKey
}

// HasOwnerRuleBefore reports whether any space at index < limit has an owner
// rule that could match section sec (non-empty Owners and sec not Hidden).
func (p Placement) HasOwnerRuleBefore(limit int, sec string) bool {
	if limit > len(p.Spaces) {
		limit = len(p.Spaces)
	}
	for i := 0; i < limit; i++ {
		sp := p.Spaces[i]
		if len(sp.Owners) > 0 && !slices.Contains(sp.Hidden, sec) {
			return true
		}
	}
	return false
}

// ProjectSectionOwners returns the owners declared on the roots of project
// sec in projs, plus any non-empty extra owners, without scanning sessions.
func ProjectSectionOwners(projs []*protocol.ProjectEntry, sec string, extra ...string) []string {
	var owners []string
	add := func(o string) {
		if o != "" && !slices.Contains(owners, o) {
			owners = append(owners, o)
		}
	}
	for _, p := range projs {
		if p.GetId() != sec {
			continue
		}
		for _, r := range Roots(p) {
			add(r.GetOwner().GetValue())
		}
		break
	}
	for _, o := range extra {
		add(o)
	}
	return owners
}

// SectionOwners are the owners of the repositories of each section, by its
// ID: those of the roots of projs, and of sessions.
func SectionOwners(projs []*protocol.ProjectEntry, sessions []*protocol.SessionInfo) map[string][]string {
	owners := map[string][]string{}
	add := func(sec, owner string) {
		if owner != "" && !slices.Contains(owners[sec], owner) {
			owners[sec] = append(owners[sec], owner)
		}
	}
	for _, p := range projs {
		for _, r := range Roots(p) {
			add(p.GetId(), r.GetOwner().GetValue())
		}
	}
	for _, s := range sessions {
		if s.GetId() != "" && s.GetOwner() != "" {
			add(SessionSection(projs, s), s.GetOwner())
		}
	}
	return owners
}

// Session is the index in Spaces of the space that lists session s of
// section sec, whose repositories owners hold: the one that keeps it, else
// that of its section; and why. It is -1 when there are no spaces.
func (p Placement) Session(kept KeptSessions, parents SessionParents, s *protocol.SessionInfo, sec string, owners []string) (int, Reason) {
	if i, ok := kept.Space(KeyOf(s), parents); ok {
		return i, ByKeeping
	}
	return p.Section(sec, owners)
}

// SpaceOfSection is the space of st that section sec is in, sessions being
// those there are and owners what is known of its repositories' beyond them,
// and why; nil when there are no spaces.
func SpaceOfSection(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo, sec string, owners ...string) (*protocol.SpaceEntry, Reason) {
	places := PlacementOf(st)
	i, why := places.Section(sec, append(SectionOwners(Projects(st), sessions)[sec], owners...))
	if i < 0 {
		return nil, why
	}
	return st.GetSpaces()[places.Spaces[i].ID], why
}

// SpaceOfSession is the space of st that lists s, one of sessions, and why;
// nil when there are no spaces.
func SpaceOfSession(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo, s *protocol.SessionInfo) (*protocol.SpaceEntry, Reason) {
	places, projs := PlacementOf(st), Projects(st)
	sec := SessionSection(projs, s)
	i, why := places.Session(places.Kept(), ParentsOf(sessions), s, sec, SectionOwners(projs, sessions)[sec])
	if i < 0 {
		return nil, why
	}
	return st.GetSpaces()[places.Spaces[i].ID], why
}
