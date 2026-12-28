package workspace

import (
	"bytes"
	"maps"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// retentionMs is crdt.TombstoneRetention in milliseconds.
const retentionMs = int64(crdt.TombstoneRetention / 1e6)

// TestCompactKeepsWhatShows compacts random states at times around the
// retention of their stamps, and checks that nothing that shows changes,
// that compacting twice drops nothing more, and that a node that compacted
// and takes in the state of one that has not yet ends with what it had.
func TestCompactKeepsWhatShows(t *testing.T) {
	r := seeded(t)
	dropped := 0
	for range 40 {
		nodes := testNodes()
		generate(t, r, nodes, 120)
		exchange(nodes...)
		st := nodes[0].st
		// Some stamps expired, some not, or all of them.
		now := realTime + retentionMs + r.Int64N(60_000) - 20_000
		if r.IntN(4) == 0 {
			now = realTime + 10*retentionMs
		}

		compacted := proto.CloneOf(st)
		changed := Compact(compacted, now)
		if changed == proto.Equal(st, compacted) {
			t.Fatalf("Compact said changed %v", changed)
		}
		if changed {
			dropped++
		}
		if !bytes.Equal(View(st), View(compacted)) {
			t.Fatalf("Compact changed what shows:\nbefore %s\nafter  %s", View(st), View(compacted))
		}
		for _, n := range nodes {
			if !slices.EqualFunc(Scopes(st, n.id), Scopes(compacted, n.id), func(a, b *protocol.ProjectScope) bool { return proto.Equal(a, b) }) {
				t.Fatalf("Compact changed the scopes of %s", n.id)
			}
		}
		if (len(st.GetProjects()) > 0) != (len(compacted.GetProjects()) > 0) {
			t.Fatal("Compact changed whether the state holds projects")
		}
		if Compact(compacted, now) {
			t.Fatal("compacting again dropped more")
		}

		// The peer has not compacted yet: what it brings back is dropped again.
		merged := proto.CloneOf(compacted)
		Merge(merged, st, nil, never)
		Compact(merged, now)
		if !proto.Equal(merged, compacted) {
			t.Fatalf("merging an uncompacted peer did not settle back:\nwant %v\ngot  %v", compacted, merged)
		}
	}
	if dropped < 10 {
		t.Fatalf("only %d of 40 states had anything to drop", dropped)
	}
}

func TestCompactDropsOnlyExpiredTombstones(t *testing.T) {
	old := &protocol.HLC{WallTime: realTime, Logical: 1, NodeId: "a"}
	older := &protocol.HLC{WallTime: realTime - 1, NodeId: "a"}
	fresh := &protocol.HLC{WallTime: realTime + retentionMs, NodeId: "a"}
	counted := &protocol.HLC{Logical: 7, NodeId: "a"}
	now := realTime + retentionMs + 1

	st := &protocol.WorkspaceState{
		PinnedSessions: map[string]*protocol.ElementMeta{
			"unpinned-long-ago": {AddedAt: older, RemovedAt: old},
			"unpinned-recently": {AddedAt: older, RemovedAt: fresh},
			"unpinned-counted":  {AddedAt: older, RemovedAt: counted},
			"pinned-long-ago":   {AddedAt: old},
		},
		Projects: map[string]*protocol.ProjectEntry{
			"gone": {Id: "gone", CreatedAt: older, DeletedAt: old, Name: &protocol.StringReg{Value: "Gone", Clock: old},
				Roots: map[string]*protocol.ProjectRootEntry{"r": {Id: "r", CreatedAt: older}}},
			"home": {Id: "home", CreatedAt: older, DeletedAt: old},
			"live": {Id: "live", CreatedAt: old, Roots: map[string]*protocol.ProjectRootEntry{
				"dropped": {Id: "dropped", CreatedAt: older, DeletedAt: old},
				"kept":    {Id: "kept", CreatedAt: old},
			}},
		},
		Names: map[string]*protocol.StringReg{
			"gone":    {Value: "Gone", Clock: older},
			"home":    {Value: "Chats", Clock: old},
			"cleared": {Clock: old},
			"group":   {Value: "Group", Clock: old},
		},
		PinnedProjects:   map[string]*protocol.ElementMeta{"gone\x00": {AddedAt: older}, "home\x00": {AddedAt: old}},
		ArchivedProjects: map[string]*protocol.ElementMeta{"gone\x00": {AddedAt: older}, "home\x00": {AddedAt: old}},
		ArchivedSessions: map[string]*protocol.ElementMeta{
			"restored-long-ago": {AddedAt: older, RemovedAt: old},
			"restored-recently": {AddedAt: older, RemovedAt: fresh},
			"archived-long-ago": {AddedAt: old},
		},
		Spaces: map[string]*protocol.SpaceEntry{
			"s": {Id: "s", CreatedAt: older, DeletedAt: old, Name: &protocol.StringReg{Value: "S", Clock: old}},
			"kept": {Id: "kept", CreatedAt: old, Sessions: map[string]*protocol.ElementMeta{
				"n\x00ended": {AddedAt: older, RemovedAt: old}, "n\x00runs": {AddedAt: old},
			}},
		},
		Layouts: map[string]*protocol.LayoutEntry{
			"s|main":     {Doc: []byte(`{}`), Clock: old},
			"live|main":  {Doc: []byte(`{}`), Clock: old},
			"x|deleted":  {Deleted: true, Clock: old},
			"x|recently": {Deleted: true, Clock: fresh},
		},
	}
	if !Compact(st, now) {
		t.Fatal("Compact dropped nothing")
	}
	if got := slices.Sorted(maps.Keys(st.GetPinnedSessions())); !slices.Equal(got, []string{"pinned-long-ago", "unpinned-counted", "unpinned-recently"}) {
		t.Fatalf("pinned sessions kept = %v", got)
	}
	gone := st.GetProjects()["gone"]
	if want := (&protocol.ProjectEntry{Id: "gone", CreatedAt: older, DeletedAt: old}); !proto.Equal(gone, want) {
		t.Fatalf("deleted project = %v, want only its creation and deletion", gone)
	}
	if roots := slices.Sorted(maps.Keys(st.GetProjects()["live"].GetRoots())); !slices.Equal(roots, []string{"kept"}) {
		t.Fatalf("roots of live project = %v", roots)
	}
	if ids := slices.Sorted(maps.Keys(st.GetSpaces()["kept"].GetSessions())); !slices.Equal(ids, []string{"n\x00runs"}) {
		t.Fatalf("sessions kept = %q", ids)
	}
	if names := slices.Sorted(maps.Keys(st.GetNames())); !slices.Equal(names, []string{"group", "home"}) {
		t.Fatalf("names kept = %v", names)
	}
	if pins := slices.Sorted(maps.Keys(st.GetPinnedProjects())); !slices.Equal(pins, []string{"home\x00"}) {
		t.Fatalf("pins kept = %q", pins)
	}
	if keys := slices.Sorted(maps.Keys(st.GetArchivedProjects())); !slices.Equal(keys, []string{"home\x00"}) {
		t.Fatalf("archived projects kept = %q", keys)
	}
	if ids := slices.Sorted(maps.Keys(st.GetArchivedSessions())); !slices.Equal(ids, []string{"archived-long-ago", "restored-recently"}) {
		t.Fatalf("archived sessions kept = %q", ids)
	}
	if want := (&protocol.SpaceEntry{Id: "s", CreatedAt: older, DeletedAt: old}); !proto.Equal(st.GetSpaces()["s"], want) {
		t.Fatalf("deleted space = %v", st.GetSpaces()["s"])
	}
	if layouts := slices.Sorted(maps.Keys(st.GetLayouts())); !slices.Equal(layouts, []string{"live|main", "x|recently"}) {
		t.Fatalf("layouts kept = %v", layouts)
	}
}

// TestCompactWithinRetention drops nothing a node may still be sent anew.
func TestCompactWithinRetention(t *testing.T) {
	r := seeded(t)
	nodes := testNodes()
	generate(t, r, nodes, 200)
	exchange(nodes...)
	if Compact(nodes[0].st, realTime+retentionMs-60_000) {
		t.Fatal("Compact dropped tombstones within the retention")
	}
}
