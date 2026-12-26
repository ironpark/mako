package workspace

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ProjectAddOptions configures PlanProjectAdd.
type ProjectAddOptions struct {
	// NodeID is the target node that holds Path.
	NodeID string
	// Path is the folder path on NodeID to register.
	Path string
	// CustomName, when non-empty after trimming, sets the project's display
	// name on creation or updates it when the location already exists.
	CustomName string
	// Owner is the optional git repository owner/org (e.g. "github.com/acme").
	Owner string
	// Remote is the optional normalized git remote (e.g. "github.com/acme/repo").
	Remote string
	// SpaceRef optionally selects a target space by ID or case-insensitive name.
	SpaceRef string
	// AddedIn is the ID of the space the project is added in, if any. A new
	// project goes there when SpaceRef names no other, unless it, or its
	// folder, was moved to a space before.
	AddedIn string
	// AllowEmptyLegacyNode treats legacy locations stored with an empty node ID
	// as belonging to NodeID. Set true for the local node and false when
	// targeting a remote node.
	AllowEmptyLegacyNode bool
	// CleanPath optionally normalizes paths before matching against existing
	// locations (for example, resolving symlinks on the local node). Defaults
	// to filepath.Clean when nil.
	CleanPath func(string) string
	// NewID optionally produces fallback project IDs when no repo:<remote> ID
	// is available or when it collides with an existing or tombstoned entry.
	// Defaults to a random "p<12-hex>" ID via crypto/rand.
	NewID func() string
}

// ProjectAddPlan is the result of planning a workspace project registration.
type ProjectAddPlan struct {
	// Delta is the unstamped workspace CRDT delta to apply, or nil when no
	// workspace change is needed.
	Delta *protocol.WorkspaceState
	// ProjectID is the matched, joined, or newly created project ID.
	ProjectID string
	// DisplayName is the resolved display name for reporting.
	DisplayName string
	// SpaceID is the ID of the space the plan places the project in, by
	// SpaceRef, AddedIn or where its folder was; "" when it places it in none.
	SpaceID string
	// AlreadyExisted reports whether (NodeID, Path) was already registered
	// under a visible project.
	AlreadyExisted bool
	// JoinedExisting reports whether the location was attached to an existing
	// project root matched by git Remote.
	JoinedExisting bool
}

// PlanProjectAdd computes the unstamped workspace CRDT delta needed to register
// (opts.NodeID, opts.Path) into st without performing any filesystem I/O.
//
// Matching rules:
//  1. If opts.SpaceRef is non-empty, it must match a visible space by ID or
//     case-insensitive name; otherwise an error is returned.
//  2. If (opts.NodeID, opts.Path) — or a legacy empty-node location when
//     opts.AllowEmptyLegacyNode is true — already belongs to a visible project,
//     no new project or root is created; CustomName (if set) updates its name
//     and SpaceRef (if set) moves it to that space, out of any other.
//  3. Otherwise, if opts.Remote is non-empty and exactly one visible root
//     claims it case-insensitively and its project does not have NoJoin set,
//     the location is added to that root (backfilling Owner if currently empty).
//  4. Otherwise, a new project entry is created with ID "repo:"+opts.Remote
//     when untaken (including tombstoned entries in st.GetProjects()), or a
//     unique fallback ID otherwise. Without a SpaceRef it stays in the space
//     it, or the section the sidebar had its folder in, was moved to before,
//     else is placed in the space opts.AddedIn.
func PlanProjectAdd(st *protocol.WorkspaceState, opts ProjectAddOptions) (ProjectAddPlan, error) {
	if opts.Path == "" {
		return ProjectAddPlan{}, errors.New("project path is required")
	}

	clean := opts.CleanPath
	if clean == nil {
		clean = filepath.Clean
	}
	cleanTarget := clean(opts.Path)
	locKey := LocationKey(opts.NodeID, opts.Path)
	customName := strings.TrimSpace(opts.CustomName)
	spaceRef := strings.TrimSpace(opts.SpaceRef)
	addMark := func() *protocol.HLC { return &protocol.HLC{WallTime: 1} }

	// Resolve optional target space by ID (preferred) or case-insensitive name.
	var targetSpaceID string
	if spaceRef != "" {
		for _, sp := range Spaces(st) {
			if sp.GetId() == spaceRef {
				targetSpaceID = sp.GetId()
				break
			}
			if targetSpaceID == "" && strings.EqualFold(sp.GetName().GetValue(), spaceRef) {
				targetSpaceID = sp.GetId()
			}
		}
		if targetSpaceID == "" {
			return ProjectAddPlan{}, fmt.Errorf("unknown space %q", spaceRef)
		}
	}

	// ofFolder is whether key is of the section the sidebar makes of the
	// folder by itself, which no project has as its ID.
	projects := Projects(st)
	ofFolder := func(key string) bool {
		if slices.ContainsFunc(projects, func(p *protocol.ProjectEntry) bool { return p.GetId() == key }) {
			return false
		}
		n, path, ok := SplitLocation(strings.TrimPrefix(key, freePrefix))
		return ok && (n == opts.NodeID || (n == "" && opts.AllowEmptyLegacyNode)) && clean(path) == cleanTarget
	}

	delta := &protocol.WorkspaceState{}
	var projectID, displayName string
	var alreadyExisted, joinedExisting bool

	// 1. Check if this location already belongs to a visible project.
	for _, p := range Projects(st) {
		for _, r := range Roots(p) {
			for _, key := range Members(r.GetLocations()) {
				n, path, ok := SplitLocation(key)
				if ok && (n == opts.NodeID || (n == "" && opts.AllowEmptyLegacyNode)) && clean(path) == cleanTarget {
					projectID = p.GetId()
					displayName = cmp.Or(p.GetName().GetValue(), filepath.Base(opts.Path))
					alreadyExisted = true
					break
				}
			}
			if alreadyExisted {
				break
			}
		}
		if alreadyExisted {
			break
		}
	}

	// 2. If not already listed by path, join a unique project root sharing the same git remote.
	if !alreadyExisted && opts.Remote != "" {
		var matchProj *protocol.ProjectEntry
		var matchRoot *protocol.ProjectRootEntry
		claims := 0
		for _, p := range Projects(st) {
			for _, r := range Roots(p) {
				if strings.EqualFold(r.GetRemote().GetValue(), opts.Remote) {
					claims++
					if !p.GetNoJoin().GetValue() {
						matchProj, matchRoot = p, r
					}
				}
			}
		}
		if claims == 1 && matchProj != nil && matchRoot != nil {
			projectID = matchProj.GetId()
			joinedExisting = true
			displayName = cmp.Or(matchProj.GetName().GetValue(), filepath.Base(opts.Path))
			rootDelta := &protocol.ProjectRootEntry{
				Id: matchRoot.GetId(),
				Locations: map[string]*protocol.ElementMeta{
					locKey: {AddedAt: addMark()},
				},
			}
			if matchRoot.GetOwner().GetValue() == "" && opts.Owner != "" {
				rootDelta.Owner = &protocol.StringReg{Value: opts.Owner}
			}
			delta.Projects = map[string]*protocol.ProjectEntry{
				projectID: {
					Id:    projectID,
					Roots: map[string]*protocol.ProjectRootEntry{matchRoot.GetId(): rootDelta},
				},
			}
		}
	}

	// 3. Otherwise create a brand new project entry (or update name on existing).
	if !alreadyExisted && projectID == "" {
		projectID = allocateProjectID(st, opts.Remote, opts.NewID)
		rootID := cmp.Or(opts.Remote, locKey)
		rootEntry := &protocol.ProjectRootEntry{
			Id:        rootID,
			CreatedAt: addMark(),
			Locations: map[string]*protocol.ElementMeta{
				locKey: {AddedAt: addMark()},
			},
		}
		if opts.Remote != "" {
			rootEntry.Remote = &protocol.StringReg{Value: opts.Remote}
		}
		if opts.Owner != "" {
			rootEntry.Owner = &protocol.StringReg{Value: opts.Owner}
		}
		projEntry := &protocol.ProjectEntry{
			Id:        projectID,
			CreatedAt: addMark(),
			Roots:     map[string]*protocol.ProjectRootEntry{rootID: rootEntry},
		}
		if customName != "" {
			projEntry.Name = &protocol.StringReg{Value: customName}
		}
		delta.Projects = map[string]*protocol.ProjectEntry{projectID: projEntry}
		displayName = cmp.Or(customName, filepath.Base(opts.Path))
		if targetSpaceID == "" {
			targetSpaceID = spaceForNew(st, projectID, opts, ofFolder)
		}
	} else if alreadyExisted && customName != "" {
		delta.Projects = map[string]*protocol.ProjectEntry{
			projectID: {
				Id:   projectID,
				Name: &protocol.StringReg{Value: customName},
			},
		}
		displayName = customName
	}

	// 4. Place the project in the space asked for, the one its folder was in,
	// or the one it was added in.
	if targetSpaceID != "" {
		delta.Spaces = moveToSpace(st, targetSpaceID, projectID, ofFolder)
	}

	if len(delta.Projects) == 0 && len(delta.Spaces) == 0 {
		delta = nil
	}

	return ProjectAddPlan{
		Delta:          delta,
		ProjectID:      projectID,
		DisplayName:    displayName,
		SpaceID:        targetSpaceID,
		AlreadyExisted: alreadyExisted,
		JoinedExisting: joinedExisting,
	}, nil
}

// spaceForNew is the ID of the space new project projectID goes to: the one
// the section its folder was in was moved to, else opts.AddedIn. It is ""
// when that is gone, or a space lists the project already.
func spaceForNew(st *protocol.WorkspaceState, projectID string, opts ProjectAddOptions, ofFolder func(key string) bool) string {
	spaces := Spaces(st)
	// Where a deleted project was counts too, as it does for one created again.
	holding := func(holds func(key string) bool) string {
		for _, sp := range spaces {
			if slices.ContainsFunc(Members(sp.GetProjects()), holds) {
				return sp.GetId()
			}
		}
		return ""
	}
	if holding(func(key string) bool { return key == projectID }) != "" {
		return ""
	}
	if opts.Remote != "" {
		// Its repository's section, which the sidebar sets apart from the
		// project that has the key as its ID, if one shows.
		key := "repo:" + opts.Remote
		if slices.ContainsFunc(Projects(st), func(p *protocol.ProjectEntry) bool { return p.GetId() == key }) {
			key = freePrefix + key
		}
		if id := holding(func(k string) bool { return k == key }); id != "" {
			return id
		}
	}
	if id := holding(ofFolder); id != "" {
		return id
	}
	if !slices.ContainsFunc(spaces, func(sp *protocol.SpaceEntry) bool { return sp.GetId() == opts.AddedIn }) {
		return ""
	}
	return opts.AddedIn
}

// moveToSpace is the edit of the spaces of st that moves project projectID to
// the space of ID to, out of any other, whatever its owners say, as the
// window moves a section. What was said of the section its folder was in,
// whose keys ofFolder tells, goes: the project has the folder now.
func moveToSpace(st *protocol.WorkspaceState, to, projectID string, ofFolder func(key string) bool) map[string]*protocol.SpaceEntry {
	mark := func() *protocol.HLC { return &protocol.HLC{WallTime: 1} }
	moved := func(key string) bool { return key == projectID || ofFolder(key) }
	out := map[string]*protocol.SpaceEntry{}
	for _, sp := range Spaces(st) {
		e := &protocol.SpaceEntry{Id: sp.GetId()}
		for _, key := range Members(sp.GetProjects()) {
			if moved(key) {
				put(&e.Projects, key, &protocol.ElementMeta{RemovedAt: mark()})
			}
		}
		for _, key := range Members(sp.GetHidden()) {
			if moved(key) {
				put(&e.Hidden, key, &protocol.ElementMeta{RemovedAt: mark()})
			}
		}
		if sp.GetId() == to {
			put(&e.Projects, projectID, &protocol.ElementMeta{AddedAt: mark()})
		}
		if len(e.Projects) > 0 || len(e.Hidden) > 0 {
			out[sp.GetId()] = e
		}
	}
	return out
}

func allocateProjectID(st *protocol.WorkspaceState, remote string, newID func() string) string {
	projects := st.GetProjects()
	if remote != "" {
		candidate := "repo:" + remote
		if _, taken := projects[candidate]; !taken {
			return candidate
		}
	}
	if newID != nil {
		for range 16 {
			if id := newID(); id != "" {
				if _, taken := projects[id]; !taken {
					return id
				}
			}
		}
	}
	for {
		var b [6]byte
		_, _ = rand.Read(b[:])
		id := "p" + hex.EncodeToString(b[:])
		if _, taken := projects[id]; !taken {
			return id
		}
	}
}
