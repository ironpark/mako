package workspace

import (
	"encoding/json"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// docOf is a window's document of the spaces, projects and pins given.
func docOf(spaces []docSpace, projects []docProject, pinned []string) []byte {
	body, _ := json.Marshal(document{Spaces: spaces, Projects: projects, Pinned: pinned})
	return body
}

// The edit from one of a window's documents to the next is what the
// window changed, and nothing of what another node changed meanwhile.
func TestDiff(t *testing.T) {
	n := newNode("n", realTime, true)
	spaces := []docSpace{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}, {ID: "c", Name: "C"}}
	projects := []docProject{{ID: "p", Name: "P", Roots: []docRoot{{Locations: []docFolder{{"n", "/p"}}}}}}
	first := docOf(spaces, projects, []string{"t1", "t2"})
	file, _ := json.Marshal(docFile{Version: 1, NodeID: "n", Doc: document{Spaces: spaces, Projects: projects, Pinned: []string{"t1", "t2"}}})
	st, err := FromLegacy(file, n.phys)
	if err != nil {
		t.Fatal(err)
	}
	n.st = st
	// Another node adds a space, and pins a session, meanwhile.
	theirs := &protocol.WorkspaceState{}
	theirSpace := space(theirs, "theirs")
	theirSpace.CreatedAt, theirSpace.Rank = mark(), sreg(crdt.Between(st.GetSpaces()["c"].GetRank().GetValue(), ""))
	add(&theirs.PinnedSessions, "t9")
	other := newNode("o", realTime, true)
	other.edit(t, theirs)
	n.pull(other)

	// The window renames a, moves c to the front, deletes b, adds a
	// project folder, and unpins t1.
	spaces = []docSpace{{ID: "c", Name: "C"}, {ID: "a", Name: "A2"}}
	projects[0].Roots[0].Locations = append(projects[0].Roots[0].Locations, docFolder{"n", "/q"})
	second := docOf(spaces, projects, []string{"t2"})
	delta, err := Diff(n.st, first, second)
	if err != nil {
		t.Fatal(err)
	}
	// Of the two spaces left, one moved: one rank is written.
	ranked := 0
	for _, sp := range delta.GetSpaces() {
		if sp.GetRank() != nil {
			ranked++
		}
	}
	if ranked != 1 {
		t.Errorf("%d ranks written: %v", ranked, delta.GetSpaces())
	}
	n.edit(t, delta)
	if got := spaceIDs(n.st); !slices.Equal(got, []string{"c", "a", "theirs"}) {
		t.Errorf("spaces %v", got)
	}
	if got := n.st.GetSpaces()["a"].GetName().GetValue(); got != "A2" {
		t.Errorf("a's name %q", got)
	}
	if got := PinnedSessions(n.st); !slices.Equal(got, []string{"t2", "t9"}) && !slices.Equal(got, []string{"t9", "t2"}) {
		t.Errorf("pins %v", got)
	}
	if got := Scopes(n.st, "n"); len(got) != 1 || !slices.Equal(got[0].GetPaths(), []string{"/p", "/q"}) {
		t.Errorf("scopes %v", got)
	}

	// The same document again is no edit; nor is a first that was none.
	if d, _ := Diff(n.st, second, second); !Empty(d) {
		t.Errorf("no edit gave %v", d)
	}
	if _, err := Diff(n.st, []byte("tabs"), second); err != nil {
		t.Errorf("a prev that is no document: %v", err)
	}
	if _, err := Diff(n.st, second, []byte("tabs")); err == nil {
		t.Error("a next that is no document gave a delta")
	}
}

// edited is a state's view, as a window holds it, changed by edit.
func edited(t *testing.T, st *protocol.WorkspaceState, edit func(*document)) []byte {
	t.Helper()
	var d document
	if err := json.Unmarshal(View(st), &d); err != nil {
		t.Fatal(err)
	}
	edit(&d)
	body, _ := json.Marshal(d)
	return body
}

// A window's edit of its view, as a delta merged into the state, is what
// the state's view then is; a view not edited is no edit.
func TestViewRoundTrip(t *testing.T) {
	r := seeded(t)
	for range 20 {
		n := newNode("n", realTime, true)
		for _, d := range generate(t, r, testNodes(), 60) {
			Merge(n.st, d, n.clock, never)
		}
		if d, err := Diff(n.st, View(n.st), View(n.st)); err != nil || !Empty(d) {
			t.Fatalf("an unedited view gave %v, %v", d, err)
		}
		next := edited(t, n.st, func(d *document) {
			d.Spaces = append([]docSpace{{ID: "new", Name: "New", Owners: []string{"o"}}}, d.Spaces...)
			if len(d.Spaces) > 2 {
				d.Spaces[1], d.Spaces[2] = d.Spaces[2], d.Spaces[1]
				d.Spaces[2].Name += " renamed"
			}
			if len(d.Projects) > 0 {
				// A deleted project's references go from the view with it.
				gone := d.Projects[0].ID
				d.Projects = d.Projects[1:]
				delete(d.Names, gone)
				delete(d.Looks, gone)
				d.PinnedProjects = slices.DeleteFunc(d.PinnedProjects, func(s docScope) bool { return s.Section == gone })
				d.ArchivedProjects = slices.DeleteFunc(d.ArchivedProjects, func(s docScope) bool { return s.Section == gone })
				for i := range d.Spaces {
					d.Spaces[i].Projects = slices.DeleteFunc(d.Spaces[i].Projects, func(id string) bool { return id == gone })
					d.Spaces[i].Hidden = slices.DeleteFunc(d.Spaces[i].Hidden, func(id string) bool { return id == gone })
				}
			}
			d.Pinned = append(d.Pinned, "t-new")
			d.Archived = append(d.Archived, "t-old")
			d.NoAll = !d.NoAll
		})
		delta, err := Diff(n.st, View(n.st), next)
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
		if got := View(n.st); string(got) != string(next) {
			t.Fatalf("after the edit the view is\n%s\nnot\n%s", got, next)
		}
	}
}

// A root keeps its ID through the window's view, so an edit of it is of
// the same root, though its first folder is not the one it was made with.
func TestARootKeepsItsID(t *testing.T) {
	n := newNode("n", realTime, true)
	d := &protocol.WorkspaceState{}
	p := project(d, "p")
	p.CreatedAt = mark()
	rt := root(p, LocationKey("n", "/a"))
	rt.CreatedAt = mark()
	add(&rt.Locations, LocationKey("n", "/a"))
	add(&rt.Locations, LocationKey("n", "/b"))
	n.edit(t, d)
	d = &protocol.WorkspaceState{}
	remove(&root(project(d, "p"), LocationKey("n", "/a")).Locations, LocationKey("n", "/a"))
	n.edit(t, d)

	delta, err := Diff(n.st, View(n.st), edited(t, n.st, func(d *document) { d.Projects[0].Roots[0].Label = "B" }))
	if err != nil {
		t.Fatal(err)
	}
	roots := delta.GetProjects()["p"].GetRoots()
	if len(roots) != 1 || roots[LocationKey("n", "/a")].GetLabel().GetValue() != "B" {
		t.Fatalf("delta %v", delta)
	}
}

// A clone joined to a root is one location added, and nothing else.
func TestAJoinedCloneIsOneElement(t *testing.T) {
	n := newNode("n", realTime, true)
	d := &protocol.WorkspaceState{}
	p := project(d, "p")
	p.CreatedAt, p.Name = mark(), sreg("P")
	rt := root(p, "github.com/x/y")
	rt.CreatedAt, rt.Remote = mark(), sreg("github.com/x/y")
	element(&rt.Locations, LocationKey("n", "/a"), &protocol.ElementMeta{AddedAt: mark(), Rank: "V", RankClock: mark()})
	n.edit(t, d)
	delta, err := Diff(n.st, View(n.st), edited(t, n.st, func(d *document) {
		r := &d.Projects[0].Roots[0]
		r.Locations = append(r.Locations, docFolder{Node: "m", Path: "/clone"})
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := &protocol.WorkspaceState{Projects: map[string]*protocol.ProjectEntry{"p": {Roots: map[string]*protocol.ProjectRootEntry{
		"github.com/x/y": {Locations: map[string]*protocol.ElementMeta{
			LocationKey("m", "/clone"): {AddedAt: mark(), Rank: crdt.Between("V", ""), RankClock: mark()},
		}},
	}}}}
	if !proto.Equal(delta, want) {
		t.Fatalf("delta %v\nwant %v", delta, want)
	}
}

func TestDiffAndViewPreservePaneFocusAndZoom(t *testing.T) {
	n := newNode("n", realTime, true)
	makeDoc := func(focused, zoomed int) []byte {
		body, err := json.Marshal(document{
			Layouts: map[string]*docPane{
				"all|": {
					ID:      1,
					Ratio:   0.5,
					Focused: focused,
					Zoomed:  zoomed,
					First:   &docPane{ID: 3, Group: &docGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"}},
					Second:  &docPane{ID: 2, Group: &docGroup{ID: 2, Tabs: []string{"s2"}, Active: "s2"}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}

	base := makeDoc(0, 0)
	d0, err := Diff(n.st, nil, base)
	if err != nil {
		t.Fatal(err)
	}
	n.edit(t, d0)

	// Zooming pane 2 (with Focused=2) must produce a non-empty layout delta and survive View().
	zoomedDoc := makeDoc(2, 2)
	dZoom, err := Diff(n.st, View(n.st), zoomedDoc)
	if err != nil {
		t.Fatal(err)
	}
	if Empty(dZoom) || dZoom.GetLayouts()["all|"] == nil {
		t.Fatalf("zooming pane produced empty layout delta: %v", dZoom)
	}
	n.edit(t, dZoom)

	var viewed document
	if err := json.Unmarshal(View(n.st), &viewed); err != nil {
		t.Fatal(err)
	}
	gotTree := viewed.Layouts["all|"]
	if gotTree == nil || gotTree.Focused != 2 || gotTree.Zoomed != 2 {
		t.Fatalf("View() dropped Focused/Zoomed: got %+v, want Focused=2 Zoomed=2", gotTree)
	}

	// Unzooming back to Zoomed=0 must also emit a layout delta and clear Zoomed in View().
	unzoomedDoc := makeDoc(2, 0)
	dUnzoom, err := Diff(n.st, View(n.st), unzoomedDoc)
	if err != nil {
		t.Fatal(err)
	}
	if Empty(dUnzoom) || dUnzoom.GetLayouts()["all|"] == nil {
		t.Fatalf("unzooming pane produced empty layout delta: %v", dUnzoom)
	}
	n.edit(t, dUnzoom)
	viewed = document{}
	if err := json.Unmarshal(View(n.st), &viewed); err != nil {
		t.Fatal(err)
	}
	if gotTree = viewed.Layouts["all|"]; gotTree == nil || gotTree.Focused != 2 || gotTree.Zoomed != 0 {
		t.Fatalf("View() after unzoom = %+v, want Focused=2 Zoomed=0", gotTree)
	}
}

// Whatever a window deletes and creates again, with what it held changed or
// not, the state then shows as the window has it, and nothing its entries
// kept from before. A reference to a project still deleted stays kept.
func TestWhatIsCreatedAgainIsAsTheWindowHasIt(t *testing.T) {
	r := seeded(t)
	some := func(from []string) []string {
		var out []string
		for _, i := range r.Perm(len(from)) {
			if r.IntN(2) == 0 {
				out = append(out, from[i])
			}
		}
		return out
	}
	folders := func(from ...string) []docFolder {
		var out []docFolder
		for _, path := range some(from) {
			out = append(out, docFolder{"n", path})
		}
		return out
	}
	random := func() []byte {
		var spaces []docSpace
		for _, id := range some([]string{"a", "b"}) {
			spaces = append(spaces, docSpace{ID: id, Name: id, Owners: some([]string{"o1", "o2"}), Projects: some([]string{"x", "y", "z"}), Hidden: some([]string{"x", "y"}), Sessions: some([]string{SessionKey("n", "s1"), SessionKey("n", "s2")})})
		}
		var projects []docProject
		for _, id := range some([]string{"p", "q"}) {
			p := docProject{ID: id}
			for _, rid := range some([]string{"r1", "r2", "r3"}) {
				p.Roots = append(p.Roots, docRoot{ID: rid, Locations: folders("/1", "/2", "/3"), Declined: folders("/4", "/5")})
			}
			projects = append(projects, p)
		}
		return docOf(spaces, projects, nil)
	}
	for range 50 {
		n := newNode("n", realTime, true)
		for range 12 {
			next := random()
			delta, err := Diff(n.st, View(n.st), next)
			if err != nil {
				t.Fatal(err)
			}
			n.edit(t, delta)
			if got := View(n.st); string(got) != string(next) {
				t.Fatalf("the view is\n%s\nnot\n%s", got, next)
			}
		}
	}

	n := newNode("n", realTime, true)
	give := func(spaces []docSpace, projects []docProject) {
		t.Helper()
		delta, err := Diff(n.st, View(n.st), docOf(spaces, projects, nil))
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
	}
	p := []docProject{{ID: "p", Roots: []docRoot{{ID: "r", Locations: []docFolder{{"n", "/p"}}}}}}
	give([]docSpace{{ID: "a", Projects: []string{"p", "x"}}}, p)
	give([]docSpace{{ID: "a", Projects: []string{"p", "x"}}}, nil)
	give(nil, nil)
	give([]docSpace{{ID: "a", Projects: []string{"x"}}}, nil) // as the view has it, without p
	give([]docSpace{{ID: "a", Projects: []string{"x"}}}, p)
	if got := SpaceProjects(n.st, n.st.GetSpaces()["a"]); !slices.Contains(got, "p") || !slices.Contains(got, "x") {
		t.Fatalf("a holds %v", got)
	}
}

// A section whose key is the ID of a project deleted is named, looks, is
// placed and is pinned as any other: what it is given shows and stays, and
// what the project had does not come back.
func TestASectionOfADeletedProjectKeepsWhatItIsGiven(t *testing.T) {
	n := newNode("n", realTime, true)
	id := "repo:h/o/r"
	give := func(edit func(*document)) *document {
		t.Helper()
		delta, err := Diff(n.st, View(n.st), edited(t, n.st, edit))
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
		var d document
		if err := json.Unmarshal(View(n.st), &d); err != nil {
			t.Fatal(err)
		}
		return &d
	}
	home := docProject{ID: id, Name: "Home", Roots: []docRoot{{ID: id, Locations: []docFolder{{"n", "/r"}}}}}
	give(func(d *document) {
		d.Spaces = []docSpace{{ID: "a", Name: "A", Projects: []string{id}}, {ID: "b", Name: "B"}}
		d.Projects = []docProject{home}
		d.Looks = map[string]docLook{id: {Icon: "star", Color: "red"}}
		d.PinnedProjects = []docScope{{Section: id}}
	})
	d := give(func(d *document) { d.Projects = nil })
	if len(d.Names) != 0 || len(d.Looks) != 0 || len(d.PinnedProjects) != 0 || len(d.Spaces[0].Projects) != 0 {
		t.Fatalf("what the project had shows: %+v", d)
	}
	d = give(func(d *document) {
		d.Names = map[string]string{id: "Chats"}
		d.Looks = map[string]docLook{id: {Color: "teal"}}
		d.PinnedProjects = []docScope{{Section: id}}
		d.Spaces[1].Projects = []string{id}
	})
	if d.Names[id] != "Chats" || d.Looks[id] != (docLook{Color: "teal"}) || len(d.PinnedProjects) != 1 ||
		len(d.Spaces[0].Projects) != 0 || !slices.Equal(d.Spaces[1].Projects, []string{id}) {
		t.Fatalf("the section lost what it was given: %+v", d)
	}
	// Made a project and undone: the name is given back as the project goes.
	give(func(d *document) { d.Projects, d.Names = []docProject{home}, nil })
	d = give(func(d *document) { d.Projects, d.Names = nil, map[string]string{id: "Chats"} })
	if d.Names[id] != "Chats" {
		t.Fatalf("the name given back is lost: %+v", d)
	}
	// Undoing deletion of the space the section moved to after the ungroup
	// keeps the section there despite the older stale reference in space a.
	give(func(d *document) { d.Spaces = d.Spaces[:1] })
	d = give(func(d *document) {
		d.Spaces = append(d.Spaces, docSpace{ID: "b", Name: "B", Projects: []string{id}})
	})
	if len(d.Spaces[0].Projects) != 0 || !slices.Equal(d.Spaces[1].Projects, []string{id}) {
		t.Fatalf("restored space lost section placed after ungroup: %+v", d.Spaces)
	}
}

// However a window moves sections between spaces, and deletes and creates
// again projects and spaces, a section placed in one space at a time never
// comes to show in two, and shows in the space there it is moved to.
func TestASectionShowsInOneSpace(t *testing.T) {
	r := seeded(t)
	ids := []string{"p", "q", "s"}
	for range 200 {
		n := newNode("n", realTime, true)
		for range 25 {
			var moved, to string
			next := edited(t, n.st, func(d *document) {
				id, sid := ids[r.IntN(len(ids))], []string{"a", "b", "c"}[r.IntN(3)]
				moved, to = "", ""
				at := slices.IndexFunc(d.Spaces, func(s docSpace) bool { return s.ID == sid })
				drop := func() {
					for i := range d.Spaces {
						d.Spaces[i].Projects = slices.DeleteFunc(d.Spaces[i].Projects, func(o string) bool { return o == id })
					}
				}
				switch op := r.IntN(3); {
				case op == 0: // a project is deleted, or created
					if i := slices.IndexFunc(d.Projects, func(p docProject) bool { return p.ID == id }); i >= 0 {
						d.Projects = slices.Delete(d.Projects, i, i+1)
						drop()
					} else {
						d.Projects = append(d.Projects, docProject{ID: id, Roots: []docRoot{{Locations: []docFolder{{"n", "/" + id}}}}})
					}
				case op == 1 && at >= 0:
					d.Spaces = slices.Delete(d.Spaces, at, at+1)
				default: // a section moves to a space, there or not
					drop()
					if at >= 0 {
						moved, to = id, sid
					} else {
						at = len(d.Spaces)
						d.Spaces = append(d.Spaces, docSpace{ID: sid, Name: sid})
					}
					d.Spaces[at].Projects = append(d.Spaces[at].Projects, id)
				}
			})
			delta, err := Diff(n.st, View(n.st), next)
			if err != nil {
				t.Fatal(err)
			}
			n.edit(t, delta)
			in := map[string]string{}
			for _, sp := range Spaces(n.st) {
				for _, id := range SpaceProjects(n.st, sp) {
					if o, ok := in[id]; ok {
						t.Fatalf("%s shows in %s and %s after\n%s", id, o, sp.GetId(), next)
					}
					in[id] = sp.GetId()
				}
			}
			if in[moved] != to {
				t.Fatalf("%s moved to %s shows in %q after\n%s", moved, to, in[moved], next)
			}
		}
	}
}

// Recreating a project whose implicit section moved to another space clears
// an older hidden exclusion on the original space even when View hid both
// references while the project was deleted.
func TestRecreatedProjectClearsStaleHiddenAfterInferredMove(t *testing.T) {
	n := newNode("n", realTime, true)
	apply := func(next []byte) {
		t.Helper()
		delta, err := Diff(n.st, View(n.st), next)
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
	}
	id := "repo:h/o/r"
	proj := []docProject{{ID: id, Roots: []docRoot{{ID: "r", Locations: []docFolder{{"n", "/r"}}}}}}
	// Project exists with A hiding it.
	apply(docOf([]docSpace{{ID: "a", Hidden: []string{id}}, {ID: "b"}}, proj, nil))
	// Ungroup (delete project).
	apply(docOf([]docSpace{{ID: "a", Hidden: []string{id}}, {ID: "b"}}, nil, nil))
	// Move the now-implicit section to B.
	apply(edited(t, n.st, func(d *document) {
		for i := range d.Spaces {
			if d.Spaces[i].ID == "b" {
				d.Spaces[i].Projects = append(d.Spaces[i].Projects, id)
			}
		}
	}))
	// Recreate the project from View (where both B.Projects and A.Hidden hid id).
	apply(edited(t, n.st, func(d *document) {
		d.Projects = proj
	}))
	if got := SpaceProjects(n.st, n.st.GetSpaces()["b"]); !slices.Equal(got, []string{id}) {
		t.Fatalf("b projects = %v, want [%s]", got, id)
	}
	if got := SpaceHidden(n.st, n.st.GetSpaces()["a"]); len(got) != 0 {
		t.Fatalf("stale a.Hidden remained: %v", got)
	}
}

// A space created again keeps the sessions the window has it keep, and not
// those that went to another space while it was deleted.
func TestASpaceCreatedAgainKeepsWhatTheWindowSays(t *testing.T) {
	n := newNode("n", realTime, true)
	s1, s2 := SessionKey("n", "s1"), SessionKey("n", "s2")
	give := func(spaces ...docSpace) {
		t.Helper()
		next := docOf(spaces, nil, nil)
		delta, err := Diff(n.st, View(n.st), next)
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
		if got := View(n.st); string(got) != string(next) {
			t.Fatalf("the view is\n%s\nnot\n%s", got, next)
		}
	}
	give(docSpace{ID: "a", Name: "A", Sessions: []string{s1, s2}}, docSpace{ID: "b", Name: "B"})
	give(docSpace{ID: "b", Name: "B"})
	give(docSpace{ID: "b", Name: "B", Sessions: []string{s1}})
	give(docSpace{ID: "a", Name: "A", Sessions: []string{s2}}, docSpace{ID: "b", Name: "B", Sessions: []string{s1}})

	// Its projects, owners and the sections left out of it too.
	hub := docSpace{ID: "hub", Name: "Hub", Projects: []string{"p", "q"}, Owners: []string{"o", "u"}, Hidden: []string{"h", "i"}}
	give(hub, docSpace{ID: "game", Name: "Game"})
	give(docSpace{ID: "game", Name: "Game"})
	game := docSpace{ID: "game", Name: "Game", Projects: []string{"p"}, Owners: []string{"o"}, Hidden: []string{"h"}}
	give(game)
	give(docSpace{ID: "hub", Name: "Hub", Projects: []string{"q"}, Owners: []string{"u"}, Hidden: []string{"i"}}, game)
}

// What a window archives and takes out again reaches the other windows'
// documents, and leaves alone what another node archived meanwhile.
func TestDiffArchived(t *testing.T) {
	n := newNode("n", realTime, true)
	theirs := &protocol.WorkspaceState{}
	add(&theirs.ArchivedSessions, "theirs")
	add(&theirs.ArchivedProjects, "theirs\x00")
	before := View(n.st)
	n.edit(t, theirs)

	give := func(prev []byte, archived []string, projects []docScope) document {
		t.Helper()
		next, _ := json.Marshal(document{Archived: archived, ArchivedProjects: projects})
		delta, err := Diff(n.st, prev, next)
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
		var d document
		if err := json.Unmarshal(View(n.st), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	web, api := docScope{Section: "web"}, docScope{Section: "api", Root: "r"}
	d := give(before, []string{"s1", "s2"}, []docScope{web, api})
	for _, id := range []string{"theirs", "s1", "s2"} {
		if !slices.Contains(d.Archived, id) {
			t.Errorf("%s is not archived: %v", id, d.Archived)
		}
	}
	for _, s := range []docScope{{Section: "theirs"}, web, api} {
		if !slices.Contains(d.ArchivedProjects, s) {
			t.Errorf("%v is not archived: %v", s, d.ArchivedProjects)
		}
	}
	prev, _ := json.Marshal(document{Archived: []string{"s1", "s2"}, ArchivedProjects: []docScope{web, api}})
	d = give(prev, []string{"s2"}, []docScope{api})
	if slices.Contains(d.Archived, "s1") || !slices.Contains(d.Archived, "s2") || !slices.Contains(d.Archived, "theirs") {
		t.Errorf("archived %v", d.Archived)
	}
	if slices.Contains(d.ArchivedProjects, web) || !slices.Contains(d.ArchivedProjects, api) || len(d.ArchivedProjects) != 2 {
		t.Errorf("archived projects %v", d.ArchivedProjects)
	}
}

// What is pinned or archived of a folder, whose keys hold a NUL themselves,
// comes back from the daemon as it was given, and goes with its project.
func TestScopesOfFoldersRoundTrip(t *testing.T) {
	n := newNode("n", realTime, true)
	scopes := []docScope{
		{Section: "mac\x00/w/a"},                          // a folder the sidebar groups itself
		{Section: "p", Root: "mac\x00/w/b"},               // a folder of a project
		{Section: "mac\x00/w/c", Root: "mac\x00/w/c/sub"}, // and of one made of such a folder
		{Section: "mac\x00/w/c", Root: "github.com/me/d"},
		{Section: "mac\x00/w/c"},
	}
	root := func(id string) docRoot { return docRoot{ID: id, Label: id} }
	d := document{
		Projects:       []docProject{{ID: "p", Name: "P", Roots: []docRoot{root("r1")}}, {ID: "mac\x00/w/c", Name: "C", Roots: []docRoot{root("r2")}}},
		PinnedProjects: scopes, ArchivedProjects: scopes,
	}
	give := func(next document) (got document) {
		t.Helper()
		body, _ := json.Marshal(next)
		delta, err := Diff(n.st, View(n.st), body)
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, delta)
		if err := json.Unmarshal(View(n.st), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := give(d)
	if !slices.Equal(got.PinnedProjects, scopes) || !slices.Equal(got.ArchivedProjects, scopes) {
		t.Fatalf("pinned %q\narchived %q\nwant %q", got.PinnedProjects, got.ArchivedProjects, scopes)
	}
	got.Projects = got.Projects[:1]
	got = give(got)
	if want := scopes[:2]; !slices.Equal(got.PinnedProjects, want) || !slices.Equal(got.ArchivedProjects, want) {
		t.Fatalf("with its project deleted, pinned %q\narchived %q\nwant %q", got.PinnedProjects, got.ArchivedProjects, want)
	}
}
