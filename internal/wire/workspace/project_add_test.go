package workspace

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func addSpace(t *testing.T, n *node, id, name string) {
	t.Helper()
	n.edit(t, &protocol.WorkspaceState{
		Spaces: map[string]*protocol.SpaceEntry{
			id: {
				Id:        id,
				CreatedAt: mark(),
				Name:      sreg(name),
			},
		},
	})
}

func deleteSpace(t *testing.T, n *node, id string) {
	t.Helper()
	n.edit(t, &protocol.WorkspaceState{
		Spaces: map[string]*protocol.SpaceEntry{
			id: {
				Id:        id,
				DeletedAt: mark(),
			},
		},
	})
}

func TestPlanProjectAddFreshWithAndWithoutRemote(t *testing.T) {
	// Nil state, git remote present -> repo:<remote> ID and rootID = remote.
	plan, err := PlanProjectAdd(nil, ProjectAddOptions{
		NodeID: "node-a",
		Path:   "/work/mako",
		Owner:  "github.com/ironpark",
		Remote: "github.com/ironpark/mako",
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd: %v", err)
	}
	if plan.ProjectID != "repo:github.com/ironpark/mako" {
		t.Fatalf("ProjectID = %q, want repo:github.com/ironpark/mako", plan.ProjectID)
	}
	if plan.DisplayName != "mako" {
		t.Fatalf("DisplayName = %q, want mako", plan.DisplayName)
	}
	if plan.AlreadyExisted || plan.JoinedExisting {
		t.Fatalf("AlreadyExisted=%v JoinedExisting=%v, want both false", plan.AlreadyExisted, plan.JoinedExisting)
	}
	if plan.Delta == nil {
		t.Fatal("expected non-nil delta")
	}

	pe := plan.Delta.GetProjects()[plan.ProjectID]
	if pe == nil || pe.GetCreatedAt().GetWallTime() != 1 {
		t.Fatalf("project entry created marker = %+v, want WallTime=1", pe)
	}
	re := pe.GetRoots()["github.com/ironpark/mako"]
	if re == nil || re.GetCreatedAt().GetWallTime() != 1 {
		t.Fatalf("root entry = %+v, want created root keyed by remote", re)
	}
	locKey := LocationKey("node-a", "/work/mako")
	if re.GetLocations()[locKey].GetAddedAt().GetWallTime() != 1 {
		t.Fatalf("location meta = %+v, want AddedAt WallTime=1", re.GetLocations()[locKey])
	}
	if re.GetRemote().GetValue() != "github.com/ironpark/mako" || re.GetOwner().GetValue() != "github.com/ironpark" {
		t.Fatalf("remote/owner = (%q, %q)", re.GetRemote().GetValue(), re.GetOwner().GetValue())
	}

	// Verify CRDT round-trip via Stamp + Merge.
	n := newNode("node-a", realTime, true)
	n.edit(t, plan.Delta)
	projs := Projects(n.st)
	if len(projs) != 1 || projs[0].GetId() != plan.ProjectID {
		t.Fatalf("visible projects after merge = %+v", projs)
	}
	roots := Roots(projs[0])
	if len(roots) != 1 || !slices.Equal(Members(roots[0].GetLocations()), []string{locKey}) {
		t.Fatalf("visible roots after merge = %+v", roots)
	}

	// Non-git folder without NewID -> random "p<12-hex>" ID, rootID = locKey.
	localPlan, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:     "node-a",
		Path:       "/work/scratch",
		CustomName: "  Scratch Pad  ",
	})
	if err != nil {
		t.Fatalf("local PlanProjectAdd: %v", err)
	}
	if !strings.HasPrefix(localPlan.ProjectID, "p") || len(localPlan.ProjectID) != 13 {
		t.Fatalf("fallback ProjectID = %q, want p + 12 hex chars", localPlan.ProjectID)
	}
	if localPlan.DisplayName != "Scratch Pad" {
		t.Fatalf("DisplayName = %q, want Scratch Pad", localPlan.DisplayName)
	}
	localPE := localPlan.Delta.GetProjects()[localPlan.ProjectID]
	if localPE.GetName().GetValue() != "Scratch Pad" {
		t.Fatalf("Name = %q, want Scratch Pad", localPE.GetName().GetValue())
	}
	scratchKey := LocationKey("node-a", "/work/scratch")
	if localPE.GetRoots()[scratchKey] == nil {
		t.Fatalf("expected root keyed by locKey %q, got %+v", scratchKey, localPE.GetRoots())
	}
}

func TestPlanProjectAddEmptyPathError(t *testing.T) {
	if _, err := PlanProjectAdd(nil, ProjectAddOptions{NodeID: "node-a"}); err == nil {
		t.Fatal("expected error for empty path")
	}
}

func TestPlanProjectAddSpaces(t *testing.T) {
	n := newNode("node-a", realTime, true)
	addSpace(t, n, "sp-work", "Work")
	addSpace(t, n, "sp-gone", "Archived")
	deleteSpace(t, n, "sp-gone")

	// Unknown space returns an error.
	if _, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:   "node-a",
		Path:     "/work/app",
		SpaceRef: "nonexistent",
	}); err == nil || !strings.Contains(err.Error(), `unknown space "nonexistent"`) {
		t.Fatalf("err = %v, want unknown space error", err)
	}

	// Deleted (tombstoned) space is rejected as unknown.
	if _, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:   "node-a",
		Path:     "/work/app",
		SpaceRef: "Archived",
	}); err == nil {
		t.Fatal("expected error for tombstoned space")
	}

	// Case-insensitive name match resolves to space ID and emits placement delta.
	plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:   "node-a",
		Path:     "/work/app",
		SpaceRef: "wOrK",
		NewID:    func() string { return "p-app" },
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd: %v", err)
	}
	if plan.SpaceID != "sp-work" {
		t.Fatalf("SpaceID = %q, want sp-work", plan.SpaceID)
	}
	if plan.Delta.GetSpaces()["sp-work"].GetProjects()["p-app"].GetAddedAt().GetWallTime() != 1 {
		t.Fatalf("space delta = %+v", plan.Delta.GetSpaces())
	}

	n.edit(t, plan.Delta)
	sp := Spaces(n.st)[0]
	if got := SpaceProjects(n.st, sp); !slices.Equal(got, []string{"p-app"}) {
		t.Fatalf("SpaceProjects = %v, want [p-app]", got)
	}

	// Exact space ID match also works (and takes precedence over another space's name).
	addSpace(t, n, "work", "Renamed")
	byID, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:   "node-a",
		Path:     "/work/app2",
		SpaceRef: "work",
		NewID:    func() string { return "p-app2" },
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd by ID: %v", err)
	}
	if byID.SpaceID != "work" {
		t.Fatalf("SpaceID = %q, want exact ID match %q", byID.SpaceID, "work")
	}
}

func TestPlanProjectAddExistingLocationAndLegacyNode(t *testing.T) {
	n := newNode("node-a", realTime, true)
	addSpace(t, n, "sp-1", "Personal")

	// Seed a project with a local location and another with a legacy empty node ID.
	n.edit(t, &protocol.WorkspaceState{
		Projects: map[string]*protocol.ProjectEntry{
			"p-local": {
				Id:        "p-local",
				CreatedAt: mark(),
				Name:      sreg("Local App"),
				Roots: map[string]*protocol.ProjectRootEntry{
					"r1": {
						Id:        "r1",
						CreatedAt: mark(),
						Locations: map[string]*protocol.ElementMeta{
							LocationKey("node-a", "/real/path/app"): {AddedAt: mark()},
						},
					},
				},
			},
			"p-legacy": {
				Id:        "p-legacy",
				CreatedAt: mark(),
				Roots: map[string]*protocol.ProjectRootEntry{
					"r2": {
						Id:        "r2",
						CreatedAt: mark(),
						Locations: map[string]*protocol.ElementMeta{
							LocationKey("", "/srv/legacy"): {AddedAt: mark()},
						},
					},
				},
			},
		},
	})

	// 1. Exact re-add produces nil delta and AlreadyExisted=true.
	exact, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID: "node-a",
		Path:   "/real/path/app",
	})
	if err != nil {
		t.Fatalf("exact re-add: %v", err)
	}
	if !exact.AlreadyExisted || exact.ProjectID != "p-local" || exact.DisplayName != "Local App" {
		t.Fatalf("exact = %+v", exact)
	}
	if exact.Delta != nil {
		t.Fatalf("expected nil delta for no-op re-add, got %+v", exact.Delta)
	}

	// 2. Symlink canonicalization matches via CleanPath callback.
	symlink, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID: "node-a",
		Path:   "/link/app",
		CleanPath: func(p string) string {
			if p == "/link/app" {
				return "/real/path/app"
			}
			return p
		},
	})
	if err != nil {
		t.Fatalf("symlink re-add: %v", err)
	}
	if !symlink.AlreadyExisted || symlink.ProjectID != "p-local" || symlink.Delta != nil {
		t.Fatalf("symlink = %+v", symlink)
	}

	// 3. Re-add with custom display name override updates Name only.
	renamed, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:     "node-a",
		Path:       "/real/path/app",
		CustomName: "Renamed App",
	})
	if err != nil {
		t.Fatalf("renamed re-add: %v", err)
	}
	if !renamed.AlreadyExisted || renamed.DisplayName != "Renamed App" {
		t.Fatalf("renamed = %+v", renamed)
	}
	if renamed.Delta.GetProjects()["p-local"].GetName().GetValue() != "Renamed App" {
		t.Fatalf("renamed delta = %+v", renamed.Delta)
	}

	// 4. Re-add with space placement emits space delta while keeping AlreadyExisted=true.
	placed, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:   "node-a",
		Path:     "/real/path/app",
		SpaceRef: "personal",
	})
	if err != nil {
		t.Fatalf("placed re-add: %v", err)
	}
	if !placed.AlreadyExisted || placed.SpaceID != "sp-1" || len(placed.Delta.GetProjects()) != 0 || len(placed.Delta.GetSpaces()) != 1 {
		t.Fatalf("placed = %+v", placed)
	}

	// 5. Legacy empty node ID matches when AllowEmptyLegacyNode=true (local node).
	localLegacy, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:               "node-a",
		Path:                 "/srv/legacy",
		AllowEmptyLegacyNode: true,
	})
	if err != nil {
		t.Fatalf("localLegacy: %v", err)
	}
	if !localLegacy.AlreadyExisted || localLegacy.ProjectID != "p-legacy" || localLegacy.DisplayName != "legacy" {
		t.Fatalf("localLegacy = %+v", localLegacy)
	}

	// 6. Legacy empty node ID MUST NOT match when AllowEmptyLegacyNode=false (remote node target).
	remoteTarget, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID:               "node-remote",
		Path:                 "/srv/legacy",
		AllowEmptyLegacyNode: false,
		NewID:                func() string { return "p-remote-new" },
	})
	if err != nil {
		t.Fatalf("remoteTarget: %v", err)
	}
	if remoteTarget.AlreadyExisted {
		t.Fatalf("remote node falsely matched local legacy empty-node location: %+v", remoteTarget)
	}
	if remoteTarget.ProjectID != "p-remote-new" {
		t.Fatalf("ProjectID = %q, want p-remote-new", remoteTarget.ProjectID)
	}
}

func TestPlanProjectAddJoinUniqueRemoteAndOwnerBackfill(t *testing.T) {
	n := newNode("node-a", realTime, true)
	// Existing project with remote but NO owner yet.
	n.edit(t, &protocol.WorkspaceState{
		Projects: map[string]*protocol.ProjectEntry{
			"repo:github.com/acme/api": {
				Id:        "repo:github.com/acme/api",
				CreatedAt: mark(),
				Name:      sreg("Acme API"),
				Roots: map[string]*protocol.ProjectRootEntry{
					"github.com/acme/api": {
						Id:        "github.com/acme/api",
						CreatedAt: mark(),
						Remote:    sreg("github.com/acme/api"),
						Locations: map[string]*protocol.ElementMeta{
							LocationKey("node-a", "/a/api"): {AddedAt: mark()},
						},
					},
				},
			},
		},
	})

	// Second checkout on node-b matches case-insensitively and backfills empty Owner.
	joined, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID: "node-b",
		Path:   "/b/api",
		Remote: "GITHUB.COM/ACME/API",
		Owner:  "github.com/acme",
	})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if joined.AlreadyExisted || !joined.JoinedExisting {
		t.Fatalf("AlreadyExisted=%v JoinedExisting=%v, want false/true", joined.AlreadyExisted, joined.JoinedExisting)
	}
	if joined.ProjectID != "repo:github.com/acme/api" || joined.DisplayName != "Acme API" {
		t.Fatalf("joined = %+v", joined)
	}
	rootDelta := joined.Delta.GetProjects()["repo:github.com/acme/api"].GetRoots()["github.com/acme/api"]
	if rootDelta.GetOwner().GetValue() != "github.com/acme" {
		t.Fatalf("expected owner backfill, got %+v", rootDelta)
	}
	if rootDelta.GetLocations()[LocationKey("node-b", "/b/api")].GetAddedAt().GetWallTime() != 1 {
		t.Fatalf("expected added location in root delta, got %+v", rootDelta)
	}

	// Merge the backfill, then add a third checkout on node-c with a different owner:
	// existing Owner must be preserved (rootDelta.Owner must stay nil).
	n.edit(t, joined.Delta)
	third, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID: "node-c",
		Path:   "/c/api",
		Remote: "github.com/acme/api",
		Owner:  "github.com/other-org",
	})
	if err != nil {
		t.Fatalf("third join: %v", err)
	}
	if !third.JoinedExisting || third.ProjectID != "repo:github.com/acme/api" {
		t.Fatalf("third = %+v", third)
	}
	thirdRoot := third.Delta.GetProjects()["repo:github.com/acme/api"].GetRoots()["github.com/acme/api"]
	if thirdRoot.GetOwner() != nil {
		t.Fatalf("expected existing owner to be preserved (nil in delta), got %+v", thirdRoot.GetOwner())
	}
}

func TestPlanProjectAddRefusesJoinOnNoJoinOrMultipleClaims(t *testing.T) {
	t.Run("NoJoin prevents join and avoids repo: ID collision", func(t *testing.T) {
		n := newNode("node-a", realTime, true)
		n.edit(t, &protocol.WorkspaceState{
			Projects: map[string]*protocol.ProjectEntry{
				"repo:github.com/acme/mono": {
					Id:        "repo:github.com/acme/mono",
					CreatedAt: mark(),
					NoJoin:    breg(true),
					Roots: map[string]*protocol.ProjectRootEntry{
						"github.com/acme/mono": {
							Id:        "github.com/acme/mono",
							CreatedAt: mark(),
							Remote:    sreg("github.com/acme/mono"),
							Locations: map[string]*protocol.ElementMeta{
								LocationKey("node-a", "/a/mono"): {AddedAt: mark()},
							},
						},
					},
				},
			},
		})

		plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
			NodeID: "node-a",
			Path:   "/b/mono",
			Remote: "github.com/acme/mono",
			Owner:  "github.com/acme",
			NewID:  func() string { return "p-split-1" },
		})
		if err != nil {
			t.Fatalf("PlanProjectAdd: %v", err)
		}
		if plan.AlreadyExisted || plan.JoinedExisting {
			t.Fatalf("expected fresh project when NoJoin=true, got %+v", plan)
		}
		if plan.ProjectID != "p-split-1" {
			t.Fatalf("ProjectID = %q, want p-split-1 (must not collide with repo:github.com/acme/mono)", plan.ProjectID)
		}
	})

	t.Run("Multiple remote claims prevent join", func(t *testing.T) {
		n := newNode("node-a", realTime, true)
		n.edit(t, &protocol.WorkspaceState{
			Projects: map[string]*protocol.ProjectEntry{
				"p-one": {
					Id:        "p-one",
					CreatedAt: mark(),
					Roots: map[string]*protocol.ProjectRootEntry{
						"r1": {
							Id:        "r1",
							CreatedAt: mark(),
							Remote:    sreg("github.com/acme/shared"),
							Locations: map[string]*protocol.ElementMeta{
								LocationKey("node-a", "/a/shared"): {AddedAt: mark()},
							},
						},
					},
				},
				"p-two": {
					Id:        "p-two",
					CreatedAt: mark(),
					Roots: map[string]*protocol.ProjectRootEntry{
						"r2": {
							Id:        "r2",
							CreatedAt: mark(),
							Remote:    sreg("github.com/acme/shared"),
							Locations: map[string]*protocol.ElementMeta{
								LocationKey("node-a", "/b/shared"): {AddedAt: mark()},
							},
						},
					},
				},
			},
		})

		plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
			NodeID: "node-a",
			Path:   "/c/shared",
			Remote: "github.com/acme/shared",
		})
		if err != nil {
			t.Fatalf("PlanProjectAdd: %v", err)
		}
		if plan.AlreadyExisted || plan.JoinedExisting {
			t.Fatalf("expected fresh project when claims > 1, got %+v", plan)
		}
		// Since neither p-one nor p-two holds repo:github.com/acme/shared, it is free to claim.
		if plan.ProjectID != "repo:github.com/acme/shared" {
			t.Fatalf("ProjectID = %q, want repo:github.com/acme/shared", plan.ProjectID)
		}
	})
}

func TestPlanProjectAddTombstoneCollisionAndNewIDRetry(t *testing.T) {
	n := newNode("node-a", realTime, true)
	// Create then delete repo:github.com/acme/old so it remains as a tombstone in st.GetProjects().
	n.edit(t, &protocol.WorkspaceState{
		Projects: map[string]*protocol.ProjectEntry{
			"repo:github.com/acme/old": {
				Id:        "repo:github.com/acme/old",
				CreatedAt: mark(),
				Roots: map[string]*protocol.ProjectRootEntry{
					"github.com/acme/old": {
						Id:        "github.com/acme/old",
						CreatedAt: mark(),
						Remote:    sreg("github.com/acme/old"),
						Locations: map[string]*protocol.ElementMeta{
							LocationKey("node-a", "/a/old"): {AddedAt: mark()},
						},
					},
				},
			},
			"p-taken": {
				Id:        "p-taken",
				CreatedAt: mark(),
			},
		},
	})
	n.edit(t, &protocol.WorkspaceState{
		Projects: map[string]*protocol.ProjectEntry{
			"repo:github.com/acme/old": {
				Id:        "repo:github.com/acme/old",
				DeletedAt: mark(),
			},
		},
	})

	// Visible projects should not contain the deleted project.
	if len(Projects(n.st)) != 1 || Projects(n.st)[0].GetId() != "p-taken" {
		t.Fatalf("unexpected visible projects: %+v", Projects(n.st))
	}

	// Re-adding the same path/remote must NOT treat the tombstoned project as
	// AlreadyExisted, must NOT reuse the tombstoned repo: ID, and must skip
	// colliding IDs from NewID.
	ids := []string{"p-taken", "p-fresh"}
	idx := 0
	plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
		NodeID: "node-a",
		Path:   "/a/old",
		Remote: "github.com/acme/old",
		NewID: func() string {
			id := ids[idx]
			idx++
			return id
		},
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd: %v", err)
	}
	if plan.AlreadyExisted || plan.JoinedExisting {
		t.Fatalf("tombstoned project should not match or join: %+v", plan)
	}
	if plan.ProjectID != "p-fresh" {
		t.Fatalf("ProjectID = %q, want p-fresh", plan.ProjectID)
	}
}

// A new project goes to the space it is added in, unless another is named or
// its section was moved before; one there already stays where it is.
func TestPlanProjectAddAddedIn(t *testing.T) {
	n := newNode("node-a", realTime, true)
	at := func() *protocol.HLC { return &protocol.HLC{WallTime: 1} }
	n.edit(t, &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{
		"hub":  {Id: "hub", CreatedAt: at(), Name: sreg("Hub")},
		"work": {Id: "work", CreatedAt: at(), Name: sreg("Work")},
		"past": {Id: "past", CreatedAt: at(), Name: sreg("Past"), Projects: map[string]*protocol.ElementMeta{
			"repo:github.com/acme/moved": {AddedAt: at()},
		}},
	}})
	add := func(path, remote, spaceRef, addedIn string) ProjectAddPlan {
		t.Helper()
		plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
			NodeID: "node-a", Path: path, Remote: remote, SpaceRef: spaceRef, AddedIn: addedIn,
		})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Delta != nil {
			n.edit(t, plan.Delta)
		}
		return plan
	}
	for _, c := range []struct {
		what, path, remote, spaceRef, addedIn string
		placed, listed                        string
	}{
		{"new", "/w/new", "github.com/acme/new", "", "work", "work", "work"},
		{"with no remote", "/w/plain", "", "", "work", "work", "work"},
		{"with another named", "/w/named", "", "Past", "work", "past", "past"},
		{"moved before", "/w/moved", "github.com/acme/moved", "", "work", "", "past"},
		{"added again elsewhere", "/w/new", "github.com/acme/new", "", "hub", "", "work"},
		{"joined from elsewhere", "/w/new-too", "github.com/acme/new", "", "hub", "", "work"},
		{"in a space that is gone", "/w/gone", "", "", "gone", "", ""},
		{"in no space", "/w/none", "", "", "", "", ""},
	} {
		plan := add(c.path, c.remote, c.spaceRef, c.addedIn)
		places := PlacementOf(n.st)
		listed := ""
		if i, why := places.Section(plan.ProjectID, nil); why == ByProject {
			listed = places.Spaces[i].ID
		}
		if plan.SpaceID != c.placed || listed != c.listed {
			t.Errorf("%s: placed in %q and listed in %q, want %q and %q", c.what, plan.SpaceID, listed, c.placed, c.listed)
		}
	}
}

// Named a space, a project moves there out of the one it was in, whether it
// was placed there or left out of the space asked for.
func TestPlanProjectAddMovesToTheSpaceNamed(t *testing.T) {
	n := newNode("node-a", realTime, true)
	addSpace(t, n, "a", "A")
	addSpace(t, n, "b", "B")
	add := func(spaceRef, addedIn string) ProjectAddPlan {
		t.Helper()
		plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
			NodeID: "node-a", Path: "/w/app", Remote: "github.com/acme/app", SpaceRef: spaceRef, AddedIn: addedIn,
		})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Delta != nil {
			n.edit(t, plan.Delta)
		}
		return plan
	}
	id := add("", "a").ProjectID
	n.edit(t, &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{
		"b": {Hidden: map[string]*protocol.ElementMeta{id: {AddedAt: mark()}}},
	}})
	for _, to := range []string{"b", "a", "b", "b"} {
		if plan := add(to, "a"); plan.SpaceID != to || plan.ProjectID != id {
			t.Fatalf("moved %q to %q, want %q to %q", plan.ProjectID, plan.SpaceID, id, to)
		}
		for _, sp := range PlacementOf(n.st).Spaces {
			if has := slices.Contains(sp.Projects, id); has != (sp.ID == to) || slices.Contains(sp.Hidden, id) {
				t.Errorf("moved to %q: space %q has projects %q, hidden %q", to, sp.ID, sp.Projects, sp.Hidden)
			}
		}
	}
}

// A folder whose section was moved to a space before stays there as it is
// made a project, whatever ID the project gets.
func TestPlanProjectAddKeepsTheSpaceOfItsFolder(t *testing.T) {
	const remote = "github.com/acme/app"
	repo := "repo:" + remote
	dir := LocationKey("node-a", "/w/app")
	for _, c := range []struct {
		what, remote, section string
		taken, deleted        bool // a project has the repository's ID, and is deleted
		stays, goes           bool // the folder's section stays listed; the project goes to the space it is added in
	}{
		{what: "a plain folder", section: dir},
		{what: "a folder a repository was made in since", remote: remote, section: dir},
		{what: "a legacy folder", section: LocationKey("", "/w/app")},
		{what: "a folder set apart from a project", section: "free:" + dir},
		{what: "a clone set apart from a project", remote: remote, section: "free:" + repo, taken: true, stays: true},
		{what: "a clone of a deleted project", remote: remote, section: repo, taken: true, deleted: true, stays: true},
		{what: "a clone beside a project moved", remote: remote, section: repo, taken: true, stays: true, goes: true},
		{what: "a folder in another", section: LocationKey("node-a", "/w"), stays: true, goes: true},
		{what: "a folder on another node", section: LocationKey("node-b", "/w/app"), stays: true, goes: true},
	} {
		n := newNode("node-a", realTime, true)
		addSpace(t, n, "here", "Here")
		addSpace(t, n, "past", "Past")
		if c.taken {
			n.edit(t, &protocol.WorkspaceState{Projects: map[string]*protocol.ProjectEntry{repo: {CreatedAt: mark()}}})
		}
		n.edit(t, &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{
			"past": {Projects: map[string]*protocol.ElementMeta{c.section: {AddedAt: mark()}}},
		}})
		if c.deleted {
			n.edit(t, &protocol.WorkspaceState{Projects: map[string]*protocol.ProjectEntry{repo: {DeletedAt: mark()}}})
		}
		plan, err := PlanProjectAdd(n.st, ProjectAddOptions{
			NodeID: "node-a", Path: "/w/app", Remote: c.remote, AddedIn: "here", AllowEmptyLegacyNode: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		n.edit(t, plan.Delta)
		want := "past"
		if c.goes {
			want = "here"
		}
		places := PlacementOf(n.st)
		i, why := places.Section(plan.ProjectID, nil)
		if places.Spaces[i].ID != want || why != ByProject || plan.SpaceID != want {
			t.Errorf("%s: in %q by %d, reported in %q, want %q", c.what, places.Spaces[i].ID, why, plan.SpaceID, want)
		}
		if stays := slices.Contains(Members(n.st.GetSpaces()["past"].GetProjects()), c.section); stays != c.stays {
			t.Errorf("%s: its section still listed: %v, want %v", c.what, stays, c.stays)
		}
	}
}

// Whatever the spaces say of a folder and its project, naming a space puts
// it in that one alone, and naming none leaves a project where it is.
func TestPlanProjectAddPlacesWhereAsked(t *testing.T) {
	r := seeded(t)
	ids := []string{"a", "b", "c"}
	const remote = "github.com/acme/app"
	keys := []string{"repo:" + remote, "free:repo:" + remote, LocationKey("node-a", "/w/app"), "free:" + LocationKey("node-a", "/w/app")}
	for range 500 {
		n := newNode("node-a", realTime, true)
		for _, id := range ids {
			addSpace(t, n, id, id)
			sp := &protocol.SpaceEntry{}
			for _, key := range keys {
				switch r.IntN(4) {
				case 0:
					put(&sp.Projects, key, &protocol.ElementMeta{AddedAt: mark()})
				case 1:
					put(&sp.Hidden, key, &protocol.ElementMeta{AddedAt: mark()})
				}
			}
			n.edit(t, &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{id: sp}})
		}
		opts := ProjectAddOptions{NodeID: "node-a", Path: "/w/app", AddedIn: ids[r.IntN(3)]}
		if r.IntN(2) == 0 {
			opts.Remote = remote
		}
		in := ""
		for range 4 {
			opts.SpaceRef = ""
			if r.IntN(2) == 0 {
				opts.SpaceRef = ids[r.IntN(3)]
			}
			plan, err := PlanProjectAdd(n.st, opts)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Delta != nil {
				n.edit(t, plan.Delta)
			}
			places := PlacementOf(n.st)
			i, why := places.Section(plan.ProjectID, nil)
			at := places.Spaces[i].ID
			if why != ByProject {
				t.Fatalf("added with %+v, nothing places it", opts)
			}
			if want := cmp.Or(opts.SpaceRef, in, at); at != want || plan.SpaceID != "" && plan.SpaceID != at {
				t.Fatalf("added with %+v: in %q, reported in %q, want %q", opts, at, plan.SpaceID, want)
			}
			in = at
		}
	}
}
