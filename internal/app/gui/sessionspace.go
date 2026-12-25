package gui

import (
	"slices"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session is in the space of its section, but for one started in another
// space, as from an empty one in the home folder: it stays in the space it
// was started in, which lists its section with that session alone. The
// space keeps such sessions among its Projects, by sessionKey.

// sessionKeyPrefix marks a session among the sections moved to a space.
const sessionKeyPrefix = "session:"

func sessionKey(id string) string { return sessionKeyPrefix + id }

// sessionSpace is the index of the space session s was kept in apart from
// its section, or that the nearest of its parents was; ok is false for
// one that goes with its section.
func (p spaceSet) sessionSpace(s *protocol.SessionInfo, byID map[string]*protocol.SessionInfo) (at int, ok bool) {
	for seen := map[string]bool{}; s != nil && !seen[s.GetId()]; s = byID[s.GetParentSessionId()] {
		seen[s.GetId()] = true
		key := sessionKey(s.GetId())
		if i := slices.IndexFunc(p.Spaces, func(sp space) bool { return slices.Contains(sp.Projects, key) }); i >= 0 {
			return i + 1, true
		}
	}
	return 0, false
}

func sessionsByID(sessions []*protocol.SessionInfo) map[string]*protocol.SessionInfo {
	byID := make(map[string]*protocol.SessionInfo, len(sessions))
	for _, s := range sessions {
		byID[s.GetId()] = s
	}
	return byID
}

// sectionOwners are the owners of the repositories of section sec, as
// session s in it and the others of sessions say.
func (p spaceSet) sectionOwners(sec string, s *protocol.SessionInfo, sessions []*protocol.SessionInfo) []string {
	var owners []string
	if o := s.GetOwner(); o != "" {
		owners = append(owners, o)
	}
	for _, other := range sessions {
		if o := other.GetOwner(); o != "" && !slices.Contains(owners, o) && sectionID(p.Projects, other) == sec {
			owners = append(owners, o)
		}
	}
	return owners
}

// placeOfSession is the index of the space that lists session s, one of
// sessions.
func (p spaceSet) placeOfSession(s *protocol.SessionInfo, sessions []*protocol.SessionInfo) int {
	if at, ok := p.sessionSpace(s, sessionsByID(sessions)); ok {
		return at
	}
	sec := sectionID(p.Projects, s)
	at, _ := p.placeOf(sec, p.sectionOwners(sec, s, sessions))
	return at
}

// launchSpace is the ID of the space new session's tab tab is in, the one
// the window shows for none.
func (m *model) launchSpace(tab string) string {
	if key := m.findLayoutOfTab(tab); key != "" {
		return keySpace(key)
	}
	set := m.spacesNow()
	return set.spaceID(set.Space)
}

// keepSessionIn keeps session s in the space of ID spaceID, whichever its
// section is in. The space of every session keeps none.
func (m *model) keepSessionIn(spaceID string, s *protocol.SessionInfo) {
	set := m.spacesNow()
	sec := sectionID(set.Projects, s)
	m.keepInSpace(spaceID, s.GetId(), sec, set.sectionOwners(sec, s, m.sessions.peekList()))
}

// keepInSpace is keepSessionIn for session id of section sec, whose
// repositories owners hold: it goes with the section if that is there.
func (m *model) keepInSpace(spaceID, id, sec string, owners []string) {
	if m.isSSHTab(id) {
		return // this window's alone, and spaces are shared
	}
	set, key := m.spacesNow(), sessionKey(id)
	home, _ := set.placeOf(sec, owners)
	to := ""
	if i := spaceIndex(set.Spaces, spaceID); i >= 0 && i+1 != home {
		to = spaceID
	}
	at := ""
	if i := slices.IndexFunc(set.Spaces, func(sp space) bool { return slices.Contains(sp.Projects, key) }); i >= 0 {
		at = set.Spaces[i].ID
	}
	if at != to {
		m.moveToSpace(to, key)
	}
	if to == "" {
		return
	}
	// A poll that found the session before it was kept here opened its tab
	// with its section's.
	homeKey := layoutKey(set.spaceID(home), projectContext(sec))
	if root := m.ws.layouts[homeKey]; root != nil && root.groupOf(id) != nil {
		m.editLayoutForKey(homeKey, func(root *layoutNode) int {
			root.removeTabs(func(tab string) bool { return tab == id })
			return 0
		})
	}
}

// keptSessionKeys are the keys of the sessions of groups kept in a space
// apart from their section.
func (m *model) keptSessionKeys(groups []sessionGroup) []string {
	var keys []string
	spaces := signal.Peek(m.Spaces).Spaces
	for _, g := range groups {
		for _, s := range g.Sessions {
			key := sessionKey(s.GetId())
			if slices.ContainsFunc(spaces, func(sp space) bool { return slices.Contains(sp.Projects, key) }) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}
