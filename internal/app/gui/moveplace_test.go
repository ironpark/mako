package gui

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// spaceRows are the sessions the sidebar lists in space i, each with its folder.
func spaceRows(m *model, i int) []string {
	var out []string
	for _, g := range m.spaceSections(newSidebarState(m), i) {
		for _, s := range g.Sessions {
			out = append(out, s.GetId()+" "+s.GetProject())
		}
	}
	slices.Sort(out)
	return out
}

// tabPlaces are the projects the tabs ids pick in each of spaces.
func tabPlaces(m *model, spaces []int, ids ...string) string {
	var out strings.Builder
	for _, id := range ids {
		for _, i := range spaces {
			if k, ok := m.tabScope(id, i); ok {
				fmt.Fprintf(&out, "%s in %d: %q\n", id, i, k)
			}
		}
	}
	return out.String()
}

// Only the session that moves changes places: those it spawned, and those
// they spawned, stay in their projects and spaces while it waits, once it has
// moved, and when the move is taken back or goes somewhere else instead.
func TestMoveLeavesThoseItSpawned(t *testing.T) {
	lab, mog, far := dirKey("local", "/w/lab"), dirKey("local", "/w/mog"), dirKey("local", "/w/far")
	for _, kept := range []string{"", "auto", "helper", "auto2"} {
		for _, end := range []string{"moves", "cancelled", "elsewhere", "other space"} {
			t.Run(fmt.Sprintf("%s, kept %q", end, kept), func(t *testing.T) {
				home := setHome(t)
				child := func(id, project, parent string) *protocol.SessionInfo {
					s := idleIn(id, project)
					s.ParentSessionId, s.ParentNodeId = parent, "local"
					return s
				}
				auto := idleIn("auto", home)
				auto.Status = protocol.AgentWorking
				m, p, _, answers := moveRig(t, auto, child("now", "/w/lab", "auto"), child("fold", "/w/lab", "auto"),
					child("auto2", "/w/mog", "auto"), child("lost", "/w/mog", "auto2"), child("deep", "/w/mog", "lost"),
					child("helper", home, "auto"), idleIn("far", "/w/far"))
				hub := space{ID: "hub", Projects: []string{lab}}
				mogwa := space{ID: "mogwa", Projects: []string{mog}}
				if kept == "auto" { // which takes along those it spawned
					hub.Sessions = []string{shared.SessionKey("local", kept)}
				} else if kept != "" {
					mogwa.Sessions = []string{shared.SessionKey("local", kept)}
				}
				signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{hub, mogwa, {ID: "third", Projects: []string{far}}}})
				m.setSpace(1)
				places := func() (out [3][]string) {
					for i := range out {
						out[i] = spaceRows(m, i+1)
					}
					return out
				}
				teamTabs := func() string { return tabPlaces(m, []int{1, 2, 3}, "now", "fold", "auto2", "lost", "deep", "helper") }
				was, tabs := places(), teamTabs()
				check := func(when string, at int, row string) {
					t.Helper()
					want := was
					for i := range want {
						want[i] = slices.DeleteFunc(slices.Clone(was[i]), func(r string) bool { return r == "auto "+home })
					}
					want[at-1] = append(want[at-1], row)
					slices.Sort(want[at-1])
					if got := places(); fmt.Sprint(got) != fmt.Sprint(want) {
						t.Errorf("%s:\n got %q\nwant %q", when, got, want)
					}
					if got := teamTabs(); got != tabs {
						t.Errorf("%s: the tabs of those it spawned are at\n%s\nwant\n%s", when, got, tabs)
					}
					if _, ok := m.tabScope("auto", at); !ok {
						t.Errorf("%s: its tab is not in the space it goes to", when)
					}
				}
				drop := func(key, dir string) {
					m.moveSession("auto", sessionGroup{Key: key, NodeID: "local", Project: dir})
				}
				drop(lab, "/w/lab")
				check("waiting", 1, "auto /w/lab")
				at, dir := 1, "/w/lab"
				switch end {
				case "cancelled":
					m.cancelMove("auto")
					check("taken back", 1, "auto "+home)
					return
				case "elsewhere": // dropped where it is listed in a space that is not the project's
					dir = "/w/far"
					drop(far, dir)
				case "other space":
					at, dir = 3, "/w/far"
					m.setSpace(3)
					drop(far, dir)
				}
				check("waiting there", at, "auto "+dir)
				m.editSession("auto", func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
				now := time.Now().Add(time.Hour)
				m.checkMoves(now)
				m.checkMoves(now.Add(moveSettle))
				answers <- nil
				probeUntil(t, p, "the move", func() bool { s, _ := m.session("auto"); return s.GetProject() == dir })
				check("moved", at, "auto "+dir)
			})
		}
	}
}

// One it spawned that is put in another space while it waits, as in another
// window, stays there once it has moved; the spaces as they were are not
// written to, as the edit another window gets is told by them.
func TestMoveLeavesOneItSpawnedWhereItWasPutMeanwhile(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	bee, sub := idleIn("bee", "/w/from"), idleIn("sub", "/w/from")
	bee.Status, sub.ParentSessionId, sub.ParentNodeId = protocol.AgentWorking, "bee", "local"
	m, p, _, answers := moveRig(t, bee, sub, idleIn("cat", "/w/dest"))
	key := func(id string) string { return shared.SessionKey("local", id) }
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{
		{ID: "one", Projects: []string{from}}, {ID: "two", Projects: []string{dest}}, {ID: "three", Sessions: []string{key("bee")}},
	}})
	m.setSpace(2)
	m.moveSession("bee", sessionGroup{Key: dest, NodeID: "local", Project: "/w/dest"})
	m.updateSpaces(func(spaces []space) []space {
		spaces[1].Sessions = append(spaces[1].Sessions, key("sub"))
		return spaces
	})
	before := signal.Peek(m.Spaces).Spaces
	was := fmt.Sprint(before)
	m.editSession("bee", func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
	now := time.Now().Add(time.Hour)
	m.checkMoves(now)
	m.checkMoves(now.Add(moveSettle))
	answers <- nil
	probeUntil(t, p, "the move", func() bool { s, _ := m.session("bee"); return s.GetProject() == "/w/dest" })
	if got := spaceRows(m, 2); !slices.Equal(got, []string{"bee /w/dest", "cat /w/dest", "sub /w/from"}) {
		t.Errorf("space two lists %q", got)
	}
	if got := signal.Peek(m.Spaces).Spaces; len(got[2].Sessions) != 0 || !slices.Equal(got[1].Sessions, []string{key("sub")}) {
		t.Errorf("two keeps %q and three %q, want sub alone in two", got[1].Sessions, got[2].Sessions)
	}
	if fmt.Sprint(before) != was {
		t.Errorf("the spaces before were changed to %v, from %s", before, was)
	}
}

// A lead kept in one space leaves its agents, two levels deep in another, there
// with their tabs, though that is not the space of their project.
func TestMoveLeavesAgentsDeepInAnotherSpace(t *testing.T) {
	from, dest := dirKey("local", "/w/from"), dirKey("local", "/w/dest")
	lead, sub, deep := idleIn("lead", "/w/from"), idleIn("sub", "/w/from"), idleIn("deep", "/w/from")
	lead.Status = protocol.AgentWorking
	sub.ParentSessionId, sub.ParentNodeId = "lead", "local"
	deep.ParentSessionId, deep.ParentNodeId = "sub", "local"
	m, p, _, answers := moveRig(t, lead, sub, deep, idleIn("cat", "/w/dest"))
	key := func(id string) string { return shared.SessionKey("local", id) }
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{
		{ID: "home", Projects: []string{from}}, {ID: "dest", Projects: []string{dest}},
		{ID: "lead", Sessions: []string{key("lead")}}, {ID: "team", Sessions: []string{key("sub")}},
	}})
	m.setSpace(2)
	// Not space 3, which shows their project for the lead alone.
	places := []int{1, 2, 4}
	tabs := tabPlaces(m, places, "sub", "deep")
	check := func(when, dir string) {
		t.Helper()
		want := []string{"deep /w/from", "sub /w/from"}
		if got := spaceRows(m, 4); !slices.Equal(got, want) {
			t.Errorf("%s: the team's space lists %q, want %q", when, got, want)
		}
		if got := tabPlaces(m, places, "sub", "deep"); got != tabs {
			t.Errorf("%s: their tabs are at\n%s\nwant\n%s", when, got, tabs)
		}
		if got := spaceRows(m, 2); !slices.Equal(got, []string{"cat /w/dest", "lead " + dir}) {
			t.Errorf("%s: the target's space lists %q", when, got)
		}
	}
	m.moveSession("lead", sessionGroup{Key: dest, NodeID: "local", Project: "/w/dest"})
	check("waiting", "/w/dest")
	m.editSession("lead", func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
	now := time.Now().Add(time.Hour)
	m.checkMoves(now)
	m.checkMoves(now.Add(moveSettle))
	answers <- nil
	probeUntil(t, p, "the move", func() bool { s, _ := m.session("lead"); return s.GetProject() == "/w/dest" })
	check("moved", "/w/dest")
}
