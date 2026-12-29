package gui

import (
	"cmp"
	"context"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Projects: the sidebar's sections, by the folders they hold. Left alone,
// the sidebar groups a session itself: by its repository, the clones of
// one on every node together, or outside a repository by its own folder
// (groupSessions). A project the user puts together holds folders of its
// own, a repository or not, on any node: a server's and a web app's
// repositories, or a folder of notes. Projects are part of the workspace
// (spaceList), shared with the other nodes as the spaces are, and so are
// the names given to the sections the sidebar groups itself (Names).
//
// Every section has an ID that stays put: a project's own, and a section
// the sidebar groups by itself the key it groups by, "repo:" and the
// repository's remote, or the node and folder (implicitKey). A project
// made of such a section keeps its ID, so the tabs it kept, whether it
// was folded, and the spaces showing it carry on.

// projectDefsState holds the subset of spaceList that groupProjects depends on
// so unrelated spaceList edits (pins, archive, looks, spaces, layouts) do not
// invalidate allSections.
type projectDefsState struct {
	projects []project
	names    map[string]string
}

func (a projectDefsState) equal(b projectDefsState) bool {
	return slices.EqualFunc(a.projects, b.projects, projectEqual) && maps.Equal(a.names, b.names)
}

func projectEqual(a, b project) bool {
	return a.ID == b.ID && a.Name == b.Name && a.NoJoin == b.NoJoin && a.GiveDirs == b.GiveDirs &&
		slices.EqualFunc(a.Roots, b.Roots, projectRootEqual)
}

func projectRootEqual(a, b projectRoot) bool {
	return a.ID == b.ID && a.Label == b.Label && a.Remote == b.Remote && a.Owner == b.Owner &&
		slices.Equal(a.Locations, b.Locations) && slices.Equal(a.Declined, b.Declined)
}

// project is a set of folders the user put together.
type project struct {
	ID    string        `json:"id"`
	Name  string        `json:"name,omitempty"`
	Roots []projectRoot `json:"roots,omitempty"`
	// NoJoin keeps new clones of its roots' repositories, on other nodes or
	// in other folders, out until they are added.
	NoJoin bool `json:"no_join,omitempty"`
	// GiveDirs gives an agent started in one of its folders the others on
	// its node too, as an agent that takes more folders than its own does.
	GiveDirs bool `json:"give_dirs,omitempty"`
}

// projectRoot is one of a project's folders: one repository, or one
// folder outside any, where it is on each node it is on.
type projectRoot struct {
	// ID is the root's in the workspace the daemon holds, which an edit of
	// it is of; empty for a root made here until the daemon gives it one.
	ID    string `json:"id,omitempty"`
	Label string `json:"label,omitempty"` // as its sessions are marked, the folder's name when empty
	// Remote and Owner are the repository's, host/path and host/name, as
	// its sessions last said; "" outside a repository.
	Remote    string     `json:"remote,omitempty"`
	Owner     string     `json:"owner,omitempty"`
	Locations []fileRoot `json:"locations,omitempty"`
	// Declined are the clones taken out after they joined by their
	// remote, which do not join again.
	Declined []fileRoot `json:"declined,omitempty"`
}

// label is how the root's sessions and its start entries name it.
func (r projectRoot) label() string { return cmp.Or(r.Label, r.folderName()) }

// folderName is the root's name when it has no label: its folder's.
func (r projectRoot) folderName() string {
	if len(r.Locations) > 0 {
		return projectName(r.Locations[0].Path)
	}
	if r.Remote != "" {
		return projectName(r.Remote)
	}
	return "~"
}

// clone is p with nothing shared with p.
func (p project) clone() project {
	p.Roots = slices.Clone(p.Roots)
	for i := range p.Roots {
		p.Roots[i].Locations = slices.Clone(p.Roots[i].Locations)
		p.Roots[i].Declined = slices.Clone(p.Roots[i].Declined)
	}
	return p
}

// locations are the folders of every root, in order.
func (p project) locations() []fileRoot {
	total := 0
	for _, r := range p.Roots {
		total += len(r.Locations)
	}
	if total == 0 {
		return nil
	}
	out := make([]fileRoot, 0, total)
	for _, r := range p.Roots {
		out = append(out, r.Locations...)
	}
	return out
}

// implicitKey is the key the sidebar groups a folder by on its own: its
// repository's, by the remote, which the clones on every node share, or
// else the node's folder.
func implicitKey(node, root, remote string) string {
	if remote != "" {
		return "repo:" + remote
	}
	return dirKey(node, root)
}

// freePrefix sets a section the sidebar grouped itself apart from a
// project that has the key as its ID, as one made of the section and then
// left by the folder has.
const freePrefix = "free:"

// sectionKey is the ID of the section the sidebar groups itself by key:
// the key, set apart from a project's of the same ID.
func sectionKey(defs []project, key string) string {
	if projectByID(defs, key) >= 0 {
		return freePrefix + key
	}
	return key
}

// placement is where a session or folder goes among the projects: the
// project whose root holds it, At its index in the projects, -1 when the
// sidebar groups it itself.
type placement struct {
	At   int
	Root int // an index into the project's Roots
	// Join says the root holds it by its repository's remote only: a new
	// clone, which joinClones adds to the root's locations.
	Join bool
}

// placeIn finds the project a session or folder on node is in: the one with
// a folder that holds it, the deepest when several do, else the one root
// whose repository it is a clone of. A clone that two roots claim, or that
// was taken out, the sidebar groups itself.
func placeIn(defs []project, node, dir, repo, remote string) placement {
	best, depth := placement{At: -1}, -1
	for i, p := range defs {
		for j, r := range p.Roots {
			for _, l := range r.Locations {
				if l.Node == node && pathscope.Covers(l.Path, dir, repo) && len(l.Path) > depth {
					best, depth = placement{At: i, Root: j}, len(l.Path)
				}
			}
		}
	}
	if depth >= 0 || remote == "" {
		return best
	}
	at := fileRoot{Node: node, Path: cmp.Or(repo, dir)}
	claims := 0
	for i, p := range defs {
		for j, r := range p.Roots {
			if !strings.EqualFold(r.Remote, remote) {
				continue
			}
			claims++
			if !p.NoJoin && !slices.Contains(r.Declined, at) {
				best = placement{At: i, Root: j, Join: true}
			}
		}
	}
	if claims == 1 {
		return best
	}
	return placement{At: -1}
}

// placeSession is placeIn for a session.
func placeSession(defs []project, s *protocol.SessionInfo) placement {
	return placeIn(defs, s.GetNodeId(), s.GetProject(), s.GetRepo(), s.GetRemote())
}

// placeKept is placeIn for a folder the sidebar keeps, which it knows is a
// repository's when it knows the repository's owner or remote.
func placeKept(defs []project, r keptProject) placement {
	repo := ""
	if r.Owner != "" || r.Remote != "" {
		repo = r.Path
	}
	return placeIn(defs, r.Node, r.Path, repo, r.Remote)
}

// sectionID is the ID of the section a session is in: its project's, or
// the key the sidebar groups it by.
func sectionID(defs []project, s *protocol.SessionInfo) string {
	if pl := placeSession(defs, s); pl.At >= 0 {
		return defs[pl.At].ID
	}
	return sectionKey(defs, implicitKey(s.GetNodeId(), projectOf(s), s.GetRemote()))
}

// projectByID is the index of the project with id, -1 for none.
func projectByID(defs []project, id string) int {
	return slices.IndexFunc(defs, func(p project) bool { return p.ID == id })
}

// groupProjects is the sidebar's project sections: the projects', and
// those it groups itself of the sessions and kept folders no project
// holds, named as names says, by name. The chats in no project take no name
// of names, which would show in every space with such a chat.
func groupProjects(sessions []*protocol.SessionInfo, nodes []*protocol.Node, kept []keptProject, defs []project, names map[string]string) []sessionGroup {
	self := selfNode(nodes)
	var own []sessionGroup
	rest := sessions
	if len(defs) > 0 {
		own = make([]sessionGroup, len(defs))
		for i, p := range defs {
			own[i] = projectGroupWithSelf(p, self)
		}
		rest = make([]*protocol.SessionInfo, 0, len(sessions))
		for _, s := range sessions {
			pl := placeSession(defs, s)
			if pl.At < 0 {
				rest = append(rest, s)
				continue
			}
			own[pl.At].Sessions = append(own[pl.At].Sessions, s)
			if own[pl.At].RootOf == nil {
				own[pl.At].RootOf = map[string]int{}
			}
			own[pl.At].RootOf[s.GetId()] = pl.Root
		}
		for i, r := range kept {
			if placeKept(defs, r).At < 0 {
				continue
			}
			filtered := make([]keptProject, i, len(kept)-1)
			copy(filtered, kept[:i])
			for _, other := range kept[i+1:] {
				if placeKept(defs, other).At < 0 {
					filtered = append(filtered, other)
				}
			}
			kept = filtered
			break
		}
	}
	groups := groupSessions(rest, nodes, kept)
	added := homeAdded(self, kept)
	for i := range groups {
		groups[i].Key = sectionKey(defs, groups[i].Key)
		groups[i].None = !added && groups[i].Owner == "" && inNoProject(self, defs, groups[i].NodeID, groups[i].Project, "", groups[i].Remote) &&
			!slices.ContainsFunc(groups[i].Sessions, func(s *protocol.SessionInfo) bool { return s.GetRepo() != "" })
		if !groups[i].None {
			groups[i].Name = names[groups[i].Key]
		}
	}
	groups = append(groups, own...)
	sort.SliceStable(groups, func(a, b int) bool { return groupName(groups[a]) < groupName(groups[b]) })
	for i := range groups {
		groups[i].Owners = groupOwners(groups[i])
	}
	return groups
}

// projectGroup is the section of project p, before its sessions: its
// folders, the one a new session starts in by default preferring a folder
// on this machine (the first root's if local, else any local root), else
// its first, and the owner its roots share.
func projectGroup(p project, nodes []*protocol.Node) sessionGroup {
	return projectGroupWithSelf(p, selfNode(nodes))
}

func projectGroupWithSelf(p project, self string) sessionGroup {
	g := sessionGroup{Key: p.ID, Name: p.Name, Def: &p, Roots: p.locations()}
	if len(p.Roots) > 0 && len(p.Roots[0].Locations) > 0 {
		first := p.Roots[0].Locations
		at := first[0]
		if i := slices.IndexFunc(first, func(l fileRoot) bool { return isLocalNode(self, l.Node) && l.Path != "" }); i >= 0 {
			at = first[i]
		} else if i := slices.IndexFunc(g.Roots, func(l fileRoot) bool { return isLocalNode(self, l.Node) && l.Path != "" }); i >= 0 {
			at = g.Roots[i]
		}
		g.NodeID, g.Project = at.Node, at.Path
	} else if len(g.Roots) > 0 {
		at := g.Roots[0]
		if i := slices.IndexFunc(g.Roots, func(l fileRoot) bool { return isLocalNode(self, l.Node) && l.Path != "" }); i >= 0 {
			at = g.Roots[i]
		}
		g.NodeID, g.Project = at.Node, at.Path
	}
	for i, r := range p.Roots {
		if i == 0 {
			g.Owner = r.Owner
		} else if r.Owner != g.Owner {
			g.Owner = "" // a project of several owners is no one's
			break
		}
	}
	if len(p.Roots) == 1 {
		g.Remote = p.Roots[0].Remote
	}
	return g
}

// selfNode is this machine's node's ID among nodes.
func selfNode(nodes []*protocol.Node) string {
	for _, n := range nodes {
		if n.GetSource() == "self" {
			return n.GetId()
		}
	}
	return ""
}

// isLocalNode reports whether node is this machine's node.
func isLocalNode(self, node string) bool {
	return node == "" || (self != "" && node == self)
}

// localLocationOf resolves (nodeID, project) to this machine's folder for
// the same project root or repository when one is available locally, and
// returns (nodeID, project) unchanged otherwise.
func localLocationOf(self, nodeID, project, repo, remote string, defs []project, sessions []*protocol.SessionInfo, kept []keptProject) (string, string) {
	if isLocalNode(self, nodeID) || project == "" {
		return nodeID, project
	}
	if pl := placeIn(defs, nodeID, project, repo, remote); pl.At >= 0 {
		r := defs[pl.At].Roots[pl.Root]
		if k := slices.IndexFunc(r.Locations, func(l fileRoot) bool {
			return isLocalNode(self, l.Node) && l.Path != ""
		}); k >= 0 {
			return r.Locations[k].Node, r.Locations[k].Path
		}
		if remote == "" {
			remote = r.Remote
		}
	}
	if remote == "" {
		bestDepth := -1
		for _, s := range sessions {
			if s.GetNodeId() == nodeID && s.GetRemote() != "" {
				root := projectOf(s)
				if pathscope.Covers(root, project, repo) && len(root) > bestDepth {
					remote, bestDepth = s.GetRemote(), len(root)
				}
			}
		}
		for _, r := range kept {
			if r.Node == nodeID && r.Remote != "" && pathscope.Covers(r.Path, project, repo) && len(r.Path) > bestDepth {
				remote, bestDepth = r.Remote, len(r.Path)
			}
		}
	}
	if remote != "" {
		for _, p := range defs {
			for _, r := range p.Roots {
				if r.Remote != remote {
					continue
				}
				if k := slices.IndexFunc(r.Locations, func(l fileRoot) bool {
					return isLocalNode(self, l.Node) && l.Path != ""
				}); k >= 0 {
					return r.Locations[k].Node, r.Locations[k].Path
				}
			}
		}
		for _, s := range sessions {
			if isLocalNode(self, s.GetNodeId()) && s.GetRemote() == remote {
				if dir := projectOf(s); dir != "" {
					return s.GetNodeId(), dir
				}
			}
		}
		for _, r := range kept {
			if isLocalNode(self, r.Node) && r.Remote == remote && r.Path != "" {
				return r.Node, r.Path
			}
		}
	}
	return nodeID, project
}

// groupName is how a section is named and sorted: its project's name, or
// its folder's.
func groupName(g sessionGroup) string {
	if g.None {
		return T("No project")
	}
	return cmp.Or(g.Name, projectName(g.Project))
}

// isHome reports whether dir, on this machine, is the home folder: as the
// system gives it, or with its links resolved, as a program in it may say.
// Case is left aside where the file system leaves it. The home folders of
// other machines are not known here.
func isHome(dir string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || dir == "" {
		return false
	}
	same := func(a, b string) bool {
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	dir, home = filepath.Clean(dir), filepath.Clean(home)
	return same(dir, home) || same(dir, resolvedPath(home))
}

// resolvedPaths are the folders resolvedPath was asked for, resolved.
var resolvedPaths sync.Map

// resolvedPath is dir with its links resolved, once for each dir.
func resolvedPath(dir string) string {
	if p, ok := resolvedPaths.Load(dir); ok {
		return p.(string)
	}
	p, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	resolvedPaths.Store(dir, p)
	return p
}

// homeInProject reports whether dir (or its symlink-resolved form) belongs to
// any explicit project in defs on node.
func homeInProject(defs []project, node, dir string) bool {
	if placeIn(defs, node, dir, "", "").At >= 0 {
		return true
	}
	if real := resolvedPath(dir); real != dir && placeIn(defs, node, real, "", "").At >= 0 {
		return true
	}
	return false
}

// inNoProject reports whether a session in dir is in no project: dir is this
// machine's home folder, no repository, and no project of defs has it.
func inNoProject(self string, defs []project, node, dir, repo, remote string) bool {
	return isLocalNode(self, node) && repo == "" && remote == "" && isHome(dir) && !homeInProject(defs, node, dir)
}

// homeAdded reports whether the user added this machine's home folder to the
// sidebar, which makes it a project. It is a kept folder like any other then,
// and not one of the projects defined, whose folders hold those inside them:
// every folder of the user's that is no repository would be in it.
func homeAdded(self string, kept []keptProject) bool {
	return slices.ContainsFunc(kept, func(r keptProject) bool { return r.Added && isLocalNode(self, r.Node) && isHome(r.Path) })
}

// noProject is the section of the chats on this machine that are in no
// project. There is none if its home folder is not known, is inside a
// repository, or is in a project or one itself: a chat there is in that.
func (m *model) noProject(node string) (sessionGroup, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || !m.onThisMachine(node) {
		return sessionGroup{}, false
	}
	home = filepath.Clean(home)
	defs := m.projectsNow()
	if gitref.Repo(home) != "" || homeInProject(defs, node, home) || homeAdded(m.sessions.selfID(), signal.Peek(m.Prefs).Projects) {
		return sessionGroup{}, false
	}
	return sessionGroup{Key: sectionKey(defs, dirKey(node, home)), NodeID: node, Project: home, None: true}, true
}

// leavesProject is the section session id goes to when taken out of its
// project, false if it is in none or cannot be.
func (m *model) leavesProject(id string) (sessionGroup, bool) {
	s, ok := m.session(id)
	if !ok || s.GetAgent() == agentspec.ShellName || m.onThisMachine(s.GetNodeId()) && isHome(s.GetProject()) || m.cannotMove(s) != "" {
		return sessionGroup{}, false
	}
	return m.noProject(s.GetNodeId())
}

// sessionProject names the project session s works in, by its folder; false if
// it is in none.
func (m *model) sessionProject(s *protocol.SessionInfo) (string, bool) {
	defs := m.projectsNow()
	self := m.sessions.selfID()
	if inNoProject(self, defs, s.GetNodeId(), s.GetProject(), s.GetRepo(), s.GetRemote()) && !homeAdded(self, signal.Peek(m.Prefs).Projects) {
		return "", false
	}
	return projectName(s.GetProject()), true
}

// sessionPlace names where session s works: its folder, or that it is in no
// project.
func (m *model) sessionPlace(s *protocol.SessionInfo) string {
	if name, ok := m.sessionProject(s); ok {
		return name
	}
	return T("No project")
}

// homeFolder is what a new session's folder is set to for node's home, and
// how that is called: no project where it is none.
func (m *model) homeFolder(node string) (dir, name string) {
	if g, ok := m.noProject(node); ok {
		return g.Project, groupName(g)
	}
	if config.IsSSHNodeID(node) {
		return "~", T("Home folder") // "" is the host's default folder
	}
	return "", T("Home folder")
}

// isHomeLaunchFolder reports whether dir selects node's home/no-project option.
func (m *model) isHomeLaunchFolder(node, dir string) bool {
	home, _ := m.homeFolder(node)
	trimmed := strings.TrimRight(dir, `/\`)
	if trimmed == "~" || dir == home {
		return true
	}
	if m.onThisMachine(node) && (dir == "" || isHome(dir)) {
		return true
	}
	if dir == "" {
		if h, ok := m.sshHostFor(node); ok && strings.TrimRight(h.DefaultDir, `/\`) == "~" {
			return true
		}
	}
	return false
}

// launchFolder names the folder a new session on node is to work in.
func (m *model) launchFolder(node, dir string) string {
	if m.isHomeLaunchFolder(node, dir) {
		_, name := m.homeFolder(node)
		return name
	}
	if dir == "" {
		if h, ok := m.sshHostFor(node); ok && h.DefaultDir != "" {
			dir = h.DefaultDir
		}
	}
	if name := path.Base(strings.ReplaceAll(dir, `\`, "/")); dir != "" && name != "." {
		return name
	}
	return T("Home folder")
}

// multiRoot reports whether a section is a project of several folders,
// whose sessions say which they are in.
func (g sessionGroup) multiRoot() bool { return g.Def != nil && len(g.Def.Roots) > 1 }

// rootCount is how many folders a section is: a project's roots, or the
// one the sidebar grouped itself.
func (g sessionGroup) rootCount() int {
	if g.Def == nil {
		return 1
	}
	return len(g.Def.Roots)
}

// rootOf is the project root a session of the section is in, nil outside
// a project.
func (g sessionGroup) rootOf(s *protocol.SessionInfo) *projectRoot {
	if r, ok := g.RootOf[s.GetId()]; ok && g.Def != nil {
		return &g.Def.Roots[r]
	}
	return nil
}

// emptyOwners is a non-nil empty slice reused for ownerless groups so
// groupOwners hits the g.Owners != nil fast path without allocating.
var emptyOwners = []string{}

// groupOwners are the owners of a section's repositories: its own, its
// sessions' and its roots'.
func groupOwners(g sessionGroup) []string {
	if g.Owners != nil {
		return g.Owners
	}
	// Fast path: collect up to one distinct owner without heap allocation.
	first := g.Owner
	multiple := false
	check := func(o string) {
		if o == "" || o == first {
			return
		}
		if first == "" {
			first = o
			return
		}
		multiple = true
	}
	for _, s := range g.Sessions {
		check(s.GetOwner())
		if multiple {
			break
		}
	}
	if !multiple && g.Def != nil {
		for _, r := range g.Def.Roots {
			check(r.Owner)
			if multiple {
				break
			}
		}
	}
	if !multiple {
		if first == "" {
			return emptyOwners
		}
		return []string{first}
	}
	owners := make([]string, 0, 2+len(g.Sessions))
	if g.Owner != "" {
		owners = append(owners, g.Owner)
	}
	for _, s := range g.Sessions {
		if o := s.GetOwner(); o != "" {
			owners = append(owners, o)
		}
	}
	if g.Def != nil {
		for _, r := range g.Def.Roots {
			if r.Owner != "" {
				owners = append(owners, r.Owner)
			}
		}
	}
	slices.Sort(owners)
	return slices.Compact(owners)
}

// asProject is the project section g is, to change: its project, or one
// made of the section the sidebar grouped itself, of one root holding its
// folders, under its key, so what was kept by the key carries on. A key
// set apart from a project's cannot be another's ID, and the project
// takes a new one.
func asProject(g sessionGroup) project {
	if g.Def != nil {
		return g.Def.clone()
	}
	id := g.Key
	if strings.HasPrefix(id, freePrefix) {
		id = "p" + newSpaceID()
	}
	root := projectRoot{Remote: g.Remote, Owner: g.Owner, Locations: slices.Clone(g.Roots)}
	if len(root.Locations) == 0 && g.Project != "" {
		root.Locations = []fileRoot{{Node: g.NodeID, Path: g.Project}}
	}
	return project{ID: id, Name: g.Name, Roots: []projectRoot{root}}
}

// setProject puts p among the projects in place of the one of its ID; a
// project of no folders is gone.
func setProject(defs []project, p project) []project {
	out := slices.DeleteFunc(slices.Clone(defs), func(o project) bool { return o.ID == p.ID })
	if len(p.Roots) == 0 {
		return out
	}
	return append(out, p)
}

// Changes ---------------------------------------------------------------------

// projectsNow are the projects, as the workspace holds them.
func (m *model) projectsNow() []project { return signal.Peek(m.Spaces).Projects }

// changeProjects changes the projects, the sections' names and the spaces
// showing them, and moves what was kept by each section's ID in moved to
// the ID it maps to: the tabs a space kept for it, its look and its pins.
// A notice,
// unless it is "", offers to put the projects, names and spaces back as
// they were, and moves back what moved.
func (m *model) changeProjects(notice string, moved map[string]string, fn func(l spaceList) spaceList) {
	before := signal.Peek(m.Spaces)
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Projects = slices.Clone(l.Projects)
		l.Spaces = slices.Clone(l.Spaces)
		l.Names = maps.Clone(l.Names)
		l = fn(l)
		l.Looks = maps.Clone(l.Looks)
		for from, to := range moved {
			if look, ok := l.Looks[from]; ok && from != to {
				if _, taken := l.Looks[to]; !taken {
					l.Looks[to] = look
				}
				delete(l.Looks, from)
			}
			for i := range l.Spaces {
				l.Spaces[i].Projects = replaceID(l.Spaces[i].Projects, from, to)
				l.Spaces[i].Hidden = slices.DeleteFunc(slices.Clone(l.Spaces[i].Hidden), func(id string) bool { return id == from })
			}
		}
		return l
	})
	m.moveContexts(before.Projects, moved)
	m.settleSections(slices.Collect(maps.Values(moved))...)
	after := signal.Peek(m.Spaces).Spaces
	if notice == "" || m.toaster == nil {
		return
	}
	m.toaster.Push(ui.Toast(notice, "").Action(T("Undo"), func(turn ggui.UI) {
		undone := m.projectsNow()
		turn.Update(m.Spaces, func(now spaceList) spaceList {
			// The projects, names and spaces' projects as they were; the
			// rest as it is now.
			now.Projects, now.Names, now.Looks = before.Projects, before.Names, before.Looks
			spaces := slices.Clone(now.Spaces)
			for i := range spaces {
				if j := slices.IndexFunc(before.Spaces, func(sp space) bool { return sp.ID == spaces[i].ID }); j >= 0 {
					spaces[i].Projects, spaces[i].Hidden = before.Spaces[j].Projects, before.Spaces[j].Hidden
				}
			}
			now.Spaces = restoreSessions(spaces, before.Spaces, after)
			return now
		})
		back := map[string]string{}
		for from, to := range moved {
			back[to] = from
		}
		m.moveContexts(undone, back)
	}))
}

// renameProject names a section, or gives it back its folder's name. A
// section the sidebar grouped itself keeps grouping so.
func (m *model) renameProject(g sessionGroup, name string) {
	name = strings.TrimSpace(name)
	m.changeProjects("", nil, func(l spaceList) spaceList {
		if g.Def != nil {
			p := g.Def.clone()
			p.Name = name
			l.Projects = setProject(l.Projects, p)
			return l
		}
		if l.Names == nil {
			l.Names = map[string]string{}
		}
		l.Names[g.Key] = name
		if name == "" {
			delete(l.Names, g.Key)
		}
		return l
	})
}

// saveProject keeps p, made of section g, as a project: what was kept by
// g's key moves to p's ID, and g's name, if the sidebar named it, is p's.
func (m *model) saveProject(notice string, g sessionGroup, p project) {
	m.changeProjects(notice, map[string]string{g.Key: p.ID}, func(l spaceList) spaceList {
		delete(l.Names, g.Key)
		l.Projects = setProject(l.Projects, p)
		return l
	})
}

// addFolder adds a folder on node to section g, as a root of its own,
// making the section a project if it was not one.
func (m *model) addFolder(g sessionGroup, node, dir string) {
	at := fileRoot{Node: node, Path: dir}
	if slices.Contains(g.Roots, at) {
		return
	}
	p := asProject(g)
	p.Roots = append(p.Roots, projectRoot{Locations: []fileRoot{at}})
	m.saveProject(Tf("Added %s to %s", projectName(dir), groupName(g)), g, p)
}

// mergeProjects puts the folders of section from into section into, which
// keeps its ID and name; the spaces that showed from show into, and the
// tabs from kept are into's where into kept none.
func (m *model) mergeProjects(from, into sessionGroup) {
	dst, src := asProject(into), asProject(from)
	dst.Roots = append(dst.Roots, src.Roots...)
	m.setArchived(false, nil, []scopeKey{{Section: from.Key}}) // or into would be, with it
	m.changeProjects(Tf("Merged %s into %s", groupName(from), groupName(into)), map[string]string{from.Key: dst.ID, into.Key: dst.ID}, func(l spaceList) spaceList {
		delete(l.Names, from.Key)
		delete(l.Names, into.Key)
		l.Projects = setProject(slices.DeleteFunc(l.Projects, func(p project) bool { return p.ID == from.Key }), dst)
		return l
	})
}

// replaceID is ids with old as new, once.
func replaceID(ids []string, old, new string) []string {
	if old == new || !slices.Contains(ids, old) {
		return ids
	}
	out := slices.Clone(ids)
	for i := range out {
		if out[i] == old {
			out[i] = new
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// removeRoot takes root i out of project section g; its folders go back
// to the sidebar's own grouping. A project left with no folders is gone.
func (m *model) removeRoot(g sessionGroup, i int) {
	if g.Def == nil || i < 0 || i >= len(g.Def.Roots) {
		return
	}
	before := g.Def.clone()
	p := before.clone()
	root := p.Roots[i]
	p.Roots = slices.Delete(p.Roots, i, i+1)
	m.changeProjects("", nil, func(l spaceList) spaceList {
		l.Projects = setProject(l.Projects, p)
		return l
	})
	m.toastRemoved(Tf("Took %s out of %s", root.label(), groupName(g)), func() bool {
		return m.putBackRoots(before, i, i)
	})
}

// putBackRoots puts the roots of snapshot at indexes pick (all roots when pick
// is empty), minus folders another project has now, back into snapshot's
// project at index i, and reports whether any were restored. A project gone
// since comes back with only the restored roots. An archived one stays archived.
func (m *model) putBackRoots(snapshot project, i int, pick ...int) bool {
	defs := m.projectsNow()
	var p project
	if at := projectByID(defs, snapshot.ID); at >= 0 {
		p = defs[at].clone()
	} else {
		p = snapshot.clone()
		p.Roots = nil
	}
	if len(pick) == 0 {
		pick = make([]int, len(snapshot.Roots))
		for k := range snapshot.Roots {
			pick[k] = k
		}
	}
	type candidate struct {
		idx  int
		root projectRoot
	}
	var free []candidate
	for _, k := range pick {
		if k < 0 || k >= len(snapshot.Roots) {
			continue
		}
		if got := freeRoots(defs, []projectRoot{snapshot.Roots[k]}); len(got) > 0 {
			free = append(free, candidate{idx: k, root: got[0]})
		}
	}
	if len(free) == 0 {
		return false
	}
	// Only roots already present before this restore are join targets; newly
	// inserted roots from this snapshot stay distinct.
	existing := make([]bool, len(p.Roots))
	for j := range existing {
		existing[j] = true
	}
	i = min(i, len(p.Roots))
	var back []projectRoot
	for _, c := range free {
		if !joinRoot(p.Roots, existing, snapshot.Roots, c.idx, c.root) {
			p.Roots = slices.Insert(p.Roots, i, c.root)
			existing = slices.Insert(existing, i, false)
			back = append(back, c.root)
			i++
		}
	}
	m.changeProjects("", nil, func(l spaceList) spaceList {
		l.Projects = setProject(l.Projects, p)
		// One archived by itself meanwhile, or before it left, stays so.
		l.ArchivedProjects = rekeyed(l.ArchivedProjects, func(k scopeKey) scopeKey {
			folder, own := k.folder(defs)
			if folder == nil || own {
				return k
			}
			if j := slices.IndexFunc(back, folder.same); j >= 0 {
				return scopeKey{Section: p.ID, Root: rootKey(back[j])}
			}
			return k
		})
		return l
	})
	return true
}

// joinRoot puts the folders of r (root at index self in snapshot) into the
// pre-existing root of roots that is the same root, or a newly created root of
// the same repository. A root that was already a separate sibling of r in
// snapshot is never fused into r.
func joinRoot(roots []projectRoot, existing []bool, snapshot []projectRoot, self int, r projectRoot) bool {
	wasSibling := func(o projectRoot) bool {
		for j, s := range snapshot {
			if j == self {
				continue
			}
			if o.ID != "" && s.ID == o.ID && s.ID != r.ID {
				return true
			}
			if slices.ContainsFunc(o.Locations, func(l fileRoot) bool { return slices.Contains(s.Locations, l) }) {
				return true
			}
		}
		return false
	}
	for idx, o := range roots {
		if !existing[idx] {
			continue
		}
		sameID := o.ID != "" && o.ID == r.ID
		sameRemote := o.Remote != "" && strings.EqualFold(o.Remote, r.Remote) && !wasSibling(o)
		if !sameID && !sameRemote {
			continue
		}
		into := &roots[idx]
		into.Locations = append(into.Locations, r.Locations...)
		into.Declined = slices.DeleteFunc(into.Declined, func(l fileRoot) bool { return slices.Contains(r.Locations, l) })
		return true
	}
	return false
}

// freeRoots is roots without the folders a project has now, and without the
// roots that leaves with none.
func freeRoots(defs []project, roots []projectRoot) []projectRoot {
	var out []projectRoot
	for _, r := range roots {
		r.Locations = slices.DeleteFunc(slices.Clone(r.Locations), func(at fileRoot) bool {
			return slices.ContainsFunc(defs, func(p project) bool { return slices.Contains(p.locations(), at) })
		})
		if len(r.Locations) > 0 {
			out = append(out, r)
		}
	}
	return out
}

// ungroup ends project section g: its folders go back to the sidebar's
// own grouping.
func (m *model) ungroup(g sessionGroup) {
	if g.Def == nil {
		return
	}
	m.toastRemoved(Tf("Ungrouped %s", groupName(g)), m.dropProjects(g))
}

// dropProjects drops the projects that groups are, passing over the sections
// the sidebar grouped itself. restore puts back their folders, but those
// another project has by then, and reports whether there were any; it is nil
// if no project was dropped.
func (m *model) dropProjects(groups ...sessionGroup) (restore func() bool) {
	var gone []project
	for _, g := range groups {
		if g.Def != nil {
			gone = append(gone, g.Def.clone())
		}
	}
	if len(gone) == 0 {
		return nil
	}
	m.changeProjects("", nil, func(l spaceList) spaceList {
		l.Projects = slices.DeleteFunc(l.Projects, func(p project) bool { return projectByID(gone, p.ID) >= 0 })
		return l
	})
	return func() bool {
		restored := false
		for _, p := range gone {
			restored = m.putBackRoots(p, math.MaxInt) || restored
		}
		return restored
	}
}

// moveContexts has the tabs and panes the spaces kept for each folder follow
// it, now that the projects before changed (followFolders), and those of each
// section in moved go to the one it maps to; the pins move as well.
func (m *model) moveContexts(before []project, moved map[string]string) {
	m.movePins(moved)
	m.followFolders(before, moved)
	m.splitFolders()
	m.workspaceChanged()
}

// rekeyContexts moves the tabs and panes the spaces kept under each layout
// context in moved to the context it maps to, beside those that one has, and
// the spaces and windows showing the one to the other. One may move to where
// another moves from.
func (m *model) rekeyContexts(moved map[string]string) {
	dest := func(key string) (string, bool) {
		space, ctx, _ := strings.Cut(key, "|")
		to, ok := moved[ctx]
		return layoutKey(space, to), ok
	}
	type move struct {
		to   string
		root *layoutNode
	}
	var moves []move
	for _, key := range slices.Sorted(maps.Keys(m.ws.layouts)) {
		if to, ok := dest(key); ok {
			if key != m.ws.layoutKey { // whose panes are the window's
				moves = append(moves, move{to, m.ws.layouts[key]})
			}
			delete(m.ws.layouts, key)
		}
	}
	if to, ok := dest(m.ws.layoutKey); ok && m.ws.layoutKey != "" {
		if root := m.ws.layouts[to]; root != nil {
			moves = append(moves, move{to, root})
			delete(m.ws.layouts, to)
		}
		was := m.ws.layoutKey
		m.ws.layoutKey = to
		m.rekeyTabEases(was, to)
	}
	for _, mv := range moves {
		if m.ws.layouts[mv.to] == nil && mv.to != m.ws.layoutKey {
			m.ws.layouts[mv.to] = mv.root
		} else {
			m.giveTabs(mv.to, mv.root, func(string) bool { return true })
		}
	}
	for space, ctx := range m.ws.contexts {
		if to, ok := moved[ctx]; ok {
			m.ws.contexts[space] = to
		}
	}
	for _, sw := range m.layout.spaceWindows {
		if sw == nil {
			continue
		}
		if to, ok := moved[signal.Peek(sw.context)]; ok {
			signal.Set(sw.context, to)
		}
	}
}

// joinClones adds the new clones of the projects' repositories to their
// roots, each with a notice that takes it out again, and fills in the
// repository of a root added as a folder once a session in it says.
func (m *model) joinClones(sessions []*protocol.SessionInfo) {
	defs := m.projectsNow()
	if len(defs) == 0 {
		return
	}
	type edit struct {
		id   string
		root int
		fn   func(*projectRoot)
	}
	var edits []edit
	type join struct {
		undo edit
		at   fileRoot
		into string
	}
	var joins []join
	for _, s := range sessions {
		pl := placeSession(defs, s)
		if pl.At < 0 {
			continue
		}
		p := defs[pl.At]
		r := p.Roots[pl.Root]
		at := fileRoot{Node: s.GetNodeId(), Path: projectOf(s)}
		switch {
		case pl.Join && !slices.ContainsFunc(joins, func(j join) bool { return j.at == at }):
			e := edit{p.ID, pl.Root, func(r *projectRoot) { r.Locations = append(r.Locations, at) }}
			edits = append(edits, e)
			joins = append(joins, join{edit{p.ID, pl.Root, func(r *projectRoot) {
				r.Locations = slices.DeleteFunc(r.Locations, func(l fileRoot) bool { return l == at })
				r.Declined = append(r.Declined, at)
			}}, at, cmp.Or(p.Name, r.label())})
		case !pl.Join && r.Remote == "" && s.GetRemote() != "" && slices.Contains(r.Locations, at):
			remote, owner := s.GetRemote(), s.GetOwner()
			edits = append(edits, edit{p.ID, pl.Root, func(r *projectRoot) { r.Remote, r.Owner = remote, owner }})
		}
	}
	apply := func(edits ...edit) {
		before := m.projectsNow()
		defer func() { m.followFolders(before, nil) }() // a folder is keyed by its repository
		signal.Update(m.Spaces, func(l spaceList) spaceList {
			for _, e := range edits {
				i := projectByID(l.Projects, e.id)
				if i < 0 || e.root >= len(l.Projects[i].Roots) {
					continue
				}
				p := l.Projects[i].clone()
				e.fn(&p.Roots[e.root])
				l.Projects = setProject(l.Projects, p)
			}
			return l
		})
	}
	if len(edits) == 0 {
		return
	}
	apply(edits...)
	if m.toaster == nil {
		return
	}
	nodes := m.sessions.peekNodes()
	for _, j := range joins {
		body := Tf("%s on %s joined %s, as a clone of its repository.", projectName(j.at.Path), nodeName(nodes, j.at.Node), j.into)
		m.toaster.Push(ui.Toast(T("A new place for a project's folder"), body).Action(T("Take out"), func(ggui.UI) { apply(j.undo) }))
	}
}

// migrateProjectKeys moves what was kept by the key a section of one
// clone of a repository had, its node and folder, to the key it has now,
// its repository's, which the kept folders remember: its pins, and the
// tabs a space kept for it.
func (m *model) migrateProjectKeys() {
	sections, moved := map[string]string{}, map[string]string{}
	for _, r := range signal.Peek(m.Prefs).Projects {
		if r.Remote != "" {
			sections[dirKey(r.Node, r.Path)] = "repo:" + r.Remote
			moved[projectContext(dirKey(r.Node, r.Path))] = projectContext("repo:" + r.Remote)
		}
	}
	if len(moved) == 0 {
		return
	}
	m.movePins(sections)
	m.chrome.moveScopes(func(_ string, k scopeKey) scopeKey {
		k.Section = cmp.Or(sections[k.Section], k.Section)
		return k
	})
	m.rekeyContexts(moved)
}

// movePins moves the pins of each section in moved, and its place in the
// archive, to the one it maps to.
func (m *model) movePins(moved map[string]string) {
	follow := func(k scopeKey) scopeKey {
		k.Section = cmp.Or(moved[k.Section], k.Section)
		return k
	}
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.PinnedProjects, l.ArchivedProjects = rekeyed(l.PinnedProjects, follow), rekeyed(l.ArchivedProjects, follow)
		return l
	})
}

// rekeyed are keys as now maps them, each once; keys itself if none changes.
func rekeyed(keys []scopeKey, now func(k scopeKey) scopeKey) []scopeKey {
	if !slices.ContainsFunc(keys, func(k scopeKey) bool { return now(k) != k }) {
		return keys
	}
	out := make([]scopeKey, 0, len(keys))
	for _, k := range keys {
		if k = now(k); !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// Daemons --------------------------------------------------------------------

// nodeScopes are the projects as node's daemon is told of them: the
// folders each has there, for those with any.
func nodeScopes(defs []project, node string) []*protocol.ProjectScope {
	var out []*protocol.ProjectScope
	for _, p := range defs {
		s := &protocol.ProjectScope{Id: p.ID, Name: p.Name, GiveDirs: p.GiveDirs}
		for _, l := range p.locations() {
			if l.Node == node && !slices.Contains(s.Paths, l.Path) {
				s.Paths = append(s.Paths, l.Path)
			}
		}
		if len(s.Paths) > 0 {
			out = append(out, s)
		}
	}
	return out
}

// pushProjects tells each reachable node's daemon that knows of projects
// the ones with folders there, when they are not as it was last told: its
// agents in one project's folders are then one project's. UI goroutine.
func (m *model) pushProjects(nodes []*protocol.Node) {
	if m.post == nil {
		return
	}
	defs := m.projectsNow()
	for _, n := range nodes {
		// A daemon from revision 23 has its projects of the workspace.
		if !reachable(n) || n.GetRevision() < protocol.RevisionProjects || n.GetRevision() >= protocol.RevisionWorkspaceCRDT {
			continue
		}
		node := n.GetId()
		scopes := nodeScopes(defs, node)
		if !m.sessions.claimProjectsPush(node, scopes) {
			continue
		}
		req := &protocol.SetProjects{NodeId: m.remoteID(node), Projects: scopes}
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Projects, error) {
			return c.SetProjects(ctx, req)
		}, func(_ *protocol.Projects, err error) {
			if err != nil {
				m.sessions.clearProjectsPush(node) // told again at the next poll
			}
		})
	}
}
