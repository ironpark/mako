package workspace

import (
	"fmt"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSectionPlacement(t *testing.T) {
	p := Placement{Default: "c", Spaces: []SpacePlaces{
		{ID: "a", Owners: []string{"github.com/acme"}, Hidden: []string{"left"}},
		{ID: "b", Owners: []string{"github.com/acme"}, Projects: []string{"moved"}},
		{ID: "c"},
	}}
	acme := []string{"github.com/ACME"}
	for _, c := range []struct {
		key    string
		owners []string
		at     int
		why    Reason
	}{
		{"moved", acme, 1, ByProject},
		{"owned", acme, 0, ByOwner},
		{"left", acme, 1, ByOwner},
		{"other", nil, 2, ByDefault},
	} {
		if at, why := p.Section(c.key, c.owners); at != c.at || why != c.why {
			t.Errorf("%s is in %d by %d, want %d by %d", c.key, at, why, c.at, c.why)
		}
	}
	if p.Default = "gone"; p.Fallback() != 0 {
		t.Error("without the default the first is not it")
	}
	if at, _ := (Placement{}).Section("x", nil); at != -1 {
		t.Errorf("in space %d of none", at)
	}
}

// Whatever parents sessions say they have, circles too, a session is in the
// space that keeps the nearest of them, as a plain walk of them finds.
func TestKeptSessionsFollowTheNearestParent(t *testing.T) {
	r := seeded(t)
	for range 2000 {
		var sessions []*protocol.SessionInfo
		parent := map[string]string{}
		for i := range 6 {
			s := &protocol.SessionInfo{Id: fmt.Sprint(i % 3), NodeId: fmt.Sprint("n", i/3)}
			if r.IntN(3) > 0 {
				s.ParentSessionId = fmt.Sprint(r.IntN(4)) // 3 is not listed
				node := s.GetNodeId()
				if r.IntN(2) == 0 {
					s.ParentNodeId = fmt.Sprint("n", r.IntN(2))
					node = s.GetParentNodeId()
				}
				parent[KeyOf(s)] = SessionKey(node, s.GetParentSessionId())
			}
			sessions = append(sessions, s)
		}
		p := Placement{Spaces: make([]SpacePlaces, 3)}
		in := map[string]int{}
		for i := range p.Spaces {
			for range r.IntN(3) {
				key := SessionKey(fmt.Sprint("n", r.IntN(2)), fmt.Sprint(r.IntN(4)))
				p.Spaces[i].Sessions = append(p.Spaces[i].Sessions, key)
				if _, ok := in[key]; !ok {
					in[key] = i
				}
			}
		}
		kept, parents := p.Kept(), ParentsOf(sessions)
		for _, s := range sessions {
			want, found, at := 0, false, KeyOf(s)
			for range 20 {
				if want, found = in[at]; found || at == "" {
					break
				}
				at = parent[at]
			}
			if got, ok := kept.Space(KeyOf(s), parents); ok != found || got != want {
				t.Fatalf("%q is in %d %v, want %d %v\nkept %v\nparents %q", KeyOf(s), got, ok, want, found, kept, parents)
			}
		}
	}
}

// A session is in the space that keeps it, or the one that spawned it, else
// in that of its project, by where it was moved or its owner, else the
// default.
func TestSpaceOfSession(t *testing.T) {
	n := newNode("n", realTime, true)
	at := func() *protocol.HLC { return &protocol.HLC{WallTime: 1} }
	set := func(keys ...string) map[string]*protocol.ElementMeta {
		m := map[string]*protocol.ElementMeta{}
		for _, k := range keys {
			m[k] = &protocol.ElementMeta{AddedAt: at()}
		}
		return m
	}
	home := &protocol.SessionInfo{Id: "home", NodeId: "n", Project: "/home/me"}
	if got, _ := SpaceOfSession(n.st, []*protocol.SessionInfo{home}, home); got != nil {
		t.Fatalf("in space %v of none", got)
	}
	n.edit(t, &protocol.WorkspaceState{
		DefaultSpace: sreg("hub"),
		Projects: map[string]*protocol.ProjectEntry{"p": {Id: "p", CreatedAt: at(), Roots: map[string]*protocol.ProjectRootEntry{
			"r": {Id: "r", CreatedAt: at(), Locations: set(LocationKey("n", "/w/app"))},
		}}},
		Spaces: map[string]*protocol.SpaceEntry{
			"hub":   {Id: "hub", CreatedAt: at(), Name: sreg("Hub")},
			"kept":  {Id: "kept", CreatedAt: at(), Name: sreg("Kept"), Sessions: set(SessionKey("n", "kept"))},
			"moved": {Id: "moved", CreatedAt: at(), Name: sreg("Moved"), Projects: set("p")},
			"owned": {Id: "owned", CreatedAt: at(), Name: sreg("Owned"), Owners: set("github.com/acme")},
		},
	})
	sessions := []*protocol.SessionInfo{
		home,
		{Id: "kept", NodeId: "n", Project: "/home/me"},
		{Id: "child", NodeId: "n", Project: "/w/app", ParentSessionId: "kept"},
		{Id: "app", NodeId: "n", Project: "/w/app/src"},
		{Id: "acme", NodeId: "n", Project: "/w/x", Repo: "/w/x", Remote: "github.com/acme/x", Owner: "github.com/acme"},
	}
	want := map[string]struct {
		space string
		why   Reason
	}{
		"home": {"hub", ByDefault}, "kept": {"kept", ByKeeping}, "child": {"kept", ByKeeping},
		"app": {"moved", ByProject}, "acme": {"owned", ByOwner},
	}
	for _, s := range sessions {
		sp, why := SpaceOfSession(n.st, sessions, s)
		if w := want[s.GetId()]; sp.GetId() != w.space || why != w.why {
			t.Errorf("%s is in %q by %d, want %q by %d", s.GetId(), sp.GetId(), why, w.space, w.why)
		}
	}
}

func TestKeptSessionsNearestDeepChainCyclesAndAllocs(t *testing.T) {
	// Deep chain (> 8 hops) spills past stack buffer into seenMap without error.
	parents := SessionParents{}
	for i := 1; i <= 14; i++ {
		parents[SessionKey("n", fmt.Sprintf("s%d", i))] = SessionKey("n", fmt.Sprintf("s%d", i-1))
	}
	rootKey := SessionKey("n", "s0")
	leafKey := SessionKey("n", "s14")
	kept := KeptSessions{rootKey: 2}
	if near, ok := kept.Nearest(leafKey, parents); !ok || near != rootKey {
		t.Fatalf("deep chain Nearest = (%q, %v), want (%q, true)", near, ok, rootKey)
	}
	if at, ok := kept.Space(leafKey, parents); !ok || at != 2 {
		t.Fatalf("deep chain Space = (%d, %v), want (2, true)", at, ok)
	}

	// Cycle deeper than the 8-slot stack buffer must terminate cleanly.
	cyclic := SessionParents{}
	for i := 1; i <= 12; i++ {
		cyclic[SessionKey("n", fmt.Sprintf("c%d", i))] = SessionKey("n", fmt.Sprintf("c%d", i-1))
	}
	cyclic[SessionKey("n", "c0")] = SessionKey("n", "c12")
	if near, ok := kept.Nearest(SessionKey("n", "c12"), cyclic); ok || near != "" {
		t.Fatalf("deep cycle Nearest = (%q, %v), want (\"\", false)", near, ok)
	}

	// Empty Placement.Kept returns nil without allocating.
	empty := Placement{Spaces: []SpacePlaces{{ID: "a"}, {ID: "b"}}}
	if allocs := testing.AllocsPerRun(100, func() {
		if k := empty.Kept(); len(k) != 0 {
			t.Fatal("expected empty kept map")
		}
	}); allocs != 0 {
		t.Fatalf("empty Placement.Kept allocated %v allocs/run, want 0", allocs)
	}

	// Shallow chain lookup (<= 8 hops) and direct hits must not allocate.
	shallowKey := SessionKey("n", "s4")
	if allocs := testing.AllocsPerRun(100, func() {
		if at, ok := kept.Space(shallowKey, parents); !ok || at != 2 {
			t.Fatalf("shallow Space = (%d, %v), want (2, true)", at, ok)
		}
		if _, ok := KeptSessions(nil).Space(shallowKey, parents); ok {
			t.Fatal("nil KeptSessions matched")
		}
	}); allocs != 0 {
		t.Fatalf("KeptSessions.Space allocated %v allocs/run, want 0", allocs)
	}
}
