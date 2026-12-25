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
