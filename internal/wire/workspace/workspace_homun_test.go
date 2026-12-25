package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

const (
	homunBasePhys    = int64(1_763_000_000_000)
	homunRetentionMs = int64(crdt.TombstoneRetention / time.Millisecond)
	homunAheadDrift  = int64(2 * time.Hour / time.Millisecond)
)

func genWorkspaceDelta() homun.Gen[*protocol.WorkspaceState] {
	spaceIDs := []string{"sp1", "sp2", "sp3"}
	projIDs := []string{"p1", "p2", "p3"}
	rootIDs := []string{"r1", "r2"}
	nodeIDs := []string{"na", "nb", "nc"}
	layoutKeys := []string{"sp1|p1", "sp2|p2", "sp1"}
	winLayoutNames := []string{"default", "wide"}
	ranks := []string{"A", "F", "V", "k", "z"}

	return homun.Custom(func(s *homun.Source) *protocol.WorkspaceState {
		d := &protocol.WorkspaceState{}
		switch s.Draw(gen.IntRange(0, 9)) {
		case 0:
			d.NoAll = &protocol.BoolReg{Value: s.Draw(gen.Bool())}
			if s.Draw(gen.Bool()) {
				d.DefaultSpace = &protocol.StringReg{Value: s.Draw(gen.OneOf("", "sp1", "sp2"))}
			}
		case 1: // Create or update space
			id := s.Draw(gen.OneOf(spaceIDs...))
			sp := &protocol.SpaceEntry{
				Name:   &protocol.StringReg{Value: s.Draw(gen.OneOf("Work", "Home", "Lab", ""))},
				Color:  &protocol.StringReg{Value: s.Draw(gen.OneOf("", "#ff0000", "#00ff00"))},
				Layout: &protocol.StringReg{Value: s.Draw(gen.OneOf("", "default", "wide"))},
				Rank:   &protocol.StringReg{Value: s.Draw(gen.OneOf(ranks...))},
			}
			if s.Draw(gen.Bool()) {
				sp.CreatedAt = &protocol.HLC{Logical: 1}
			}
			if s.Draw(gen.Bool()) {
				sp.Projects = map[string]*protocol.ElementMeta{
					s.Draw(gen.OneOf(projIDs...)): {AddedAt: &protocol.HLC{Logical: 1}, Rank: s.Draw(gen.OneOf(ranks...))},
				}
			}
			if s.Draw(gen.Bool()) {
				sp.Owners = map[string]*protocol.ElementMeta{
					s.Draw(gen.OneOf(nodeIDs...)): {AddedAt: &protocol.HLC{Logical: 1}},
				}
			}
			if s.Draw(gen.Bool()) {
				sp.Hidden = map[string]*protocol.ElementMeta{
					s.Draw(gen.OneOf(projIDs...)): {RemovedAt: &protocol.HLC{Logical: 1}},
				}
			}
			if s.Draw(gen.Bool()) {
				sp.Sessions = map[string]*protocol.ElementMeta{
					SessionKey(s.Draw(gen.OneOf(nodeIDs...)), "s1"): {AddedAt: &protocol.HLC{Logical: 1}},
				}
			}
			d.Spaces = map[string]*protocol.SpaceEntry{id: sp}
		case 2: // Delete space
			id := s.Draw(gen.OneOf(spaceIDs...))
			d.Spaces = map[string]*protocol.SpaceEntry{
				id: {DeletedAt: &protocol.HLC{Logical: 1}},
			}
		case 3: // Create or update project + root
			pid := s.Draw(gen.OneOf(projIDs...))
			rid := s.Draw(gen.OneOf(rootIDs...))
			root := &protocol.ProjectRootEntry{
				CreatedAt: &protocol.HLC{Logical: 1},
				Label:     &protocol.StringReg{Value: s.Draw(gen.OneOf("main", "alt", ""))},
				Remote:    &protocol.StringReg{Value: s.Draw(gen.OneOf("", "git@example:repo.git"))},
				Owner:     &protocol.StringReg{Value: s.Draw(gen.OneOf(nodeIDs...))},
				Rank:      &protocol.StringReg{Value: s.Draw(gen.OneOf(ranks...))},
				Locations: map[string]*protocol.ElementMeta{
					LocationKey(s.Draw(gen.OneOf(nodeIDs...)), "/work/"+pid): {AddedAt: &protocol.HLC{Logical: 1}},
				},
			}
			if s.Draw(gen.Bool()) {
				root.Declined = map[string]*protocol.ElementMeta{
					LocationKey(s.Draw(gen.OneOf(nodeIDs...)), "/tmp/"+pid): {AddedAt: &protocol.HLC{Logical: 1}},
				}
			}
			d.Projects = map[string]*protocol.ProjectEntry{
				pid: {
					CreatedAt: &protocol.HLC{Logical: 1},
					Name:      &protocol.StringReg{Value: s.Draw(gen.OneOf("Mako", "Ggui", "Srv"))},
					NoJoin:    &protocol.BoolReg{Value: s.Draw(gen.Bool())},
					GiveDirs:  &protocol.BoolReg{Value: s.Draw(gen.Bool())},
					Rank:      &protocol.StringReg{Value: s.Draw(gen.OneOf(ranks...))},
					Roots:     map[string]*protocol.ProjectRootEntry{rid: root},
				},
			}
		case 4: // Delete project or root
			pid := s.Draw(gen.OneOf(projIDs...))
			if s.Draw(gen.Bool()) {
				d.Projects = map[string]*protocol.ProjectEntry{
					pid: {DeletedAt: &protocol.HLC{Logical: 1}},
				}
			} else {
				rid := s.Draw(gen.OneOf(rootIDs...))
				d.Projects = map[string]*protocol.ProjectEntry{
					pid: {
						Roots: map[string]*protocol.ProjectRootEntry{
							rid: {DeletedAt: &protocol.HLC{Logical: 1}},
						},
					},
				}
			}
		case 5: // Names
			pid := s.Draw(gen.OneOf(projIDs...))
			d.Names = map[string]*protocol.StringReg{
				pid: {Value: s.Draw(gen.OneOf("", "CustomA", "CustomB"))},
			}
		case 6: // Looks
			pid := s.Draw(gen.OneOf(projIDs...))
			d.Looks = map[string]*protocol.LookEntry{
				pid: {
					Icon:  &protocol.StringReg{Value: s.Draw(gen.OneOf("", "star", "code"))},
					Color: &protocol.StringReg{Value: s.Draw(gen.OneOf("", "#123456", "#abcdef"))},
				},
			}
		case 7: // PinnedProjects & PinnedSessions
			pinKey := s.Draw(gen.OneOf(projIDs...)) + "\x00" + s.Draw(gen.OneOf("", "r1"))
			if s.Draw(gen.Bool()) {
				d.PinnedProjects = map[string]*protocol.ElementMeta{
					pinKey: {AddedAt: &protocol.HLC{Logical: 1}, Rank: s.Draw(gen.OneOf(ranks...))},
				}
			} else {
				d.PinnedProjects = map[string]*protocol.ElementMeta{
					pinKey: {RemovedAt: &protocol.HLC{Logical: 1}},
				}
			}
			sessID := s.Draw(gen.OneOf("s1", "s2", "s3"))
			if s.Draw(gen.Bool()) {
				d.PinnedSessions = map[string]*protocol.ElementMeta{
					sessID: {AddedAt: &protocol.HLC{Logical: 1}, Rank: s.Draw(gen.OneOf(ranks...))},
				}
			} else {
				d.PinnedSessions = map[string]*protocol.ElementMeta{
					sessID: {RemovedAt: &protocol.HLC{Logical: 1}},
				}
			}
		case 8: // Layouts
			lk := s.Draw(gen.OneOf(layoutKeys...))
			if s.Draw(gen.Bool()) {
				docBytes, _ := json.Marshal(PaneNode{ID: 1, Group: &PaneGroup{Tabs: []string{"t1"}}})
				d.Layouts = map[string]*protocol.LayoutEntry{
					lk: {Doc: docBytes, TabNodes: map[string]string{"t1": s.Draw(gen.OneOf(nodeIDs...))}},
				}
			} else {
				d.Layouts = map[string]*protocol.LayoutEntry{
					lk: {Deleted: true},
				}
			}
		default: // WindowLayouts
			wk := s.Draw(gen.OneOf(winLayoutNames...))
			if s.Draw(gen.Bool()) {
				d.WindowLayouts = map[string]*protocol.LayoutEntry{
					wk: {Doc: []byte(`{"cols":2}`)},
				}
			} else {
				d.WindowLayouts = map[string]*protocol.LayoutEntry{
					wk: {Deleted: true},
				}
			}
		}
		return d
	})
}

func TestWorkspaceMultiReplicaConvergenceHomun(t *testing.T) {
	deltaGen := genWorkspaceDelta()

	homun.Check(t, func(t *homun.T) {
		phys := homunBasePhys
		// Replica 0: anchored normal clock.
		// Replica 1: initially unanchored (counted), anchors on first peer merge.
		// Replica 2: initially drifted ahead, later heals back to phys.
		states := []*protocol.WorkspaceState{{}, {}, {}}
		clocks := []*crdt.Clock{
			crdt.NewClock("na", true),
			crdt.NewClock("nb", false),
			crdt.NewClock("nc", true),
		}

		nEdits := t.Draw("n_edits", gen.IntRange(3, 18))
		cDrifted := true
		healedOnce := false

		for i := range nEdits {
			who := t.Draw(fmt.Sprintf("who_%d", i), gen.IntRange(0, 2))
			delta := t.Draw(fmt.Sprintf("delta_%d", i), deltaGen)
			phys += t.Draw(fmt.Sprintf("dt_%d", i), gen.IntRange[int64](0, 50))
			stampTime := phys
			if who == 2 && cDrifted {
				stampTime = phys + homunAheadDrift
			}
			Stamp(delta, clocks[who], stampTime)

			// Verify Merge does not mutate src and is idempotent.
			srcSnap := proto.CloneOf(delta)
			mergePhys := stampTime
			if who == 2 && cDrifted {
				mergePhys = stampTime
			}
			Merge(states[who], delta, clocks[who], mergePhys)
			if !proto.Equal(delta, srcSnap) {
				t.Fatalf("Merge mutated src delta")
			}
			if Merge(states[who], delta, clocks[who], mergePhys) {
				t.Fatalf("Merge not idempotent on same delta")
			}

			// Mid-run gossip or clock healing on replica 2.
			if i == nEdits/2 {
				// Replica 1 merges from replica 0 -> should anchor if replica 0 had any stamps.
				if Merge(states[1], states[0], clocks[1], phys) && !clocks[1].Anchored() && Anchored(states[1], "nb") {
					clocks[1].Anchor()
				}
				// Replica 2 clock returns to normal and heals its quarantined entries.
				cDrifted = false
				if Heal(states[2], clocks[2], phys) {
					healedOnce = true
					// Second Heal must be a no-op.
					if Heal(states[2], clocks[2], phys) {
						t.Fatalf("workspace.Heal not idempotent")
					}
				}
			}
		}

		// Ensure replica 2 is healed before full convergence check.
		if cDrifted {
			cDrifted = false
			if Heal(states[2], clocks[2], phys) {
				healedOnce = true
			}
		}
		t.Cover("healed_drifted_replica", 20, healedOnce)

		// Strong Eventual Consistency across two distinct gossip orders (with duplicate delivery).
		perm1 := t.Draw("perm1", gen.Permutation([]int{0, 1, 2}))
		perm2 := t.Draw("perm2", gen.Permutation([]int{0, 1, 2}))

		mergeAll := func(order []int, mergePhys int64) *protocol.WorkspaceState {
			out := &protocol.WorkspaceState{}
			for _, idx := range order {
				srcSnap := proto.CloneOf(states[idx])
				Merge(out, states[idx], nil, mergePhys)
				if !proto.Equal(states[idx], srcSnap) {
					t.Fatalf("Merge mutated replica %d state", idx)
				}
			}
			// Duplicate delivery must be a complete no-op.
			for _, idx := range order {
				if Merge(out, states[idx], nil, mergePhys) {
					t.Fatalf("duplicate Merge of replica %d changed converged state", idx)
				}
			}
			return out
		}

		convA := mergeAll(perm1, phys)
		convB := mergeAll(perm2, phys)
		if !proto.Equal(convA, convB) {
			t.Fatalf("replicas diverged across merge orders %v vs %v", perm1, perm2)
		}
		convAll := mergeAll(perm1, math.MaxInt64)
		if !proto.Equal(convA, convAll) {
			t.Fatalf("healed states still held quarantined stamps")
		}

		// Compact after retention must preserve visible View and be idempotent.
		viewBefore := View(convA)
		compactPhys := phys + homunRetentionMs + 1000
		compacted := Compact(convA, compactPhys)
		t.Cover("compacted_something", 10, compacted)
		viewAfter := View(convA)
		if !bytes.Equal(viewBefore, viewAfter) {
			t.Fatalf("Compact changed visible View:\nbefore=%s\nafter=%s", viewBefore, viewAfter)
		}
		if Compact(convA, compactPhys) {
			t.Fatalf("second Compact at same physNow was not idempotent")
		}
	}, homun.WithChecks(250))
}

func TestWorkspaceDiffStampMergeRoundTripHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		phys := homunBasePhys
		clkA := crdt.NewClock("na", true)
		clkB := crdt.NewClock("nb", true)

		// Build a shared base workspace with 3 spaces, 2 projects, names, looks, pins.
		base := &protocol.WorkspaceState{
			Spaces: map[string]*protocol.SpaceEntry{
				"sp1": {CreatedAt: &protocol.HLC{Logical: 1}, Name: &protocol.StringReg{Value: "One"}, Rank: &protocol.StringReg{Value: crdt.Initial(0, 3)}},
				"sp2": {CreatedAt: &protocol.HLC{Logical: 1}, Name: &protocol.StringReg{Value: "Two"}, Rank: &protocol.StringReg{Value: crdt.Initial(1, 3)}},
				"sp3": {CreatedAt: &protocol.HLC{Logical: 1}, Name: &protocol.StringReg{Value: "Three"}, Rank: &protocol.StringReg{Value: crdt.Initial(2, 3)}},
			},
			Projects: map[string]*protocol.ProjectEntry{
				"p1": {CreatedAt: &protocol.HLC{Logical: 1}, Name: &protocol.StringReg{Value: "Alpha"}, Rank: &protocol.StringReg{Value: crdt.Initial(0, 2)}},
				"p2": {CreatedAt: &protocol.HLC{Logical: 1}, Name: &protocol.StringReg{Value: "Beta"}, Rank: &protocol.StringReg{Value: crdt.Initial(1, 2)}},
			},
			Names: map[string]*protocol.StringReg{
				"p1": {Value: "AlphaName"},
			},
			PinnedSessions: map[string]*protocol.ElementMeta{
				"s1": {AddedAt: &protocol.HLC{Logical: 1}, Rank: crdt.Initial(0, 1)},
			},
		}
		Stamp(base, clkA, phys)
		stateA := proto.CloneOf(base)
		stateB := proto.CloneOf(base)
		Observe(stateB, clkB, phys)

		// Peer A edits via View -> document mutation -> Diff -> Stamp -> Merge.
		prevView := View(stateA)
		var doc document
		if err := json.Unmarshal(prevView, &doc); err != nil {
			t.Fatalf("unmarshal View: %v", err)
		}
		newOrder := t.Draw("space_order", gen.Permutation([]int{0, 1, 2}))
		reordered := make([]docSpace, len(doc.Spaces))
		for i, idx := range newOrder {
			reordered[i] = doc.Spaces[idx]
		}
		renamed := t.Draw("rename_sp1", gen.OneOf("One", "OneEdited", "Focus"))
		for i := range reordered {
			if reordered[i].ID == "sp1" {
				reordered[i].Name = renamed
			}
		}
		doc.Spaces = reordered
		pinS2 := t.Draw("pin_s2", gen.Bool())
		if pinS2 {
			doc.Pinned = append(doc.Pinned, "s2")
		}
		nextView, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal nextView: %v", err)
		}
		deltaA, err := Diff(stateA, prevView, nextView)
		if err != nil {
			t.Fatalf("Diff: %v", err)
		}
		Stamp(deltaA, clkA, phys+10)
		Merge(stateA, deltaA, clkA, phys+10)

		// Concurrently, Peer B edits a disjoint field (project p2 name + looks).
		p2Name := t.Draw("p2_name", gen.OneOf("BetaB", "GammaB"))
		deltaB := &protocol.WorkspaceState{
			Names: map[string]*protocol.StringReg{
				"p2": {Value: p2Name},
			},
			Looks: map[string]*protocol.LookEntry{
				"p2": {Icon: &protocol.StringReg{Value: "rocket"}},
			},
		}
		Stamp(deltaB, clkB, phys+12)
		Merge(stateB, deltaB, clkB, phys+12)

		// Merge in both orders and check convergence + preservation of both edits.
		ab := proto.CloneOf(stateA)
		Merge(ab, stateB, nil, phys+20)
		ba := proto.CloneOf(stateB)
		Merge(ba, stateA, nil, phys+20)
		if !proto.Equal(ab, ba) {
			t.Fatalf("Diff+Stamp+Merge diverged between orders")
		}

		// Peer A's space order & rename must hold.
		gotSpaces := Spaces(ab)
		var gotIDs []string
		var sp1Name string
		for _, sp := range gotSpaces {
			gotIDs = append(gotIDs, sp.GetId())
			if sp.GetId() == "sp1" {
				sp1Name = sp.GetName().GetValue()
			}
		}
		var wantIDs []string
		for _, sp := range reordered {
			wantIDs = append(wantIDs, sp.ID)
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("space order mismatch: got=%v want=%v", gotIDs, wantIDs)
		}
		if sp1Name != renamed {
			t.Fatalf("sp1 name=%q want=%q", sp1Name, renamed)
		}
		if pinS2 && !slices.Contains(PinnedSessions(ab), "s2") {
			t.Fatalf("pinned s2 lost after merge")
		}
		// Peer B's concurrent disjoint edits must survive.
		if Names(ab)["p2"] != p2Name {
			t.Fatalf("concurrent peer B name=%q want=%q", Names(ab)["p2"], p2Name)
		}
		if Looks(ab)["p2"].Icon != "rocket" {
			t.Fatalf("concurrent peer B look=%+v want icon=rocket", Looks(ab)["p2"])
		}
	}, homun.WithChecks(200))
}
