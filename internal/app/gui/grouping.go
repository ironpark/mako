package gui

import (
	"cmp"
	"slices"
	"sort"
	"strings"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// How the sidebar sorts sessions into its sections, and the projects it
// keeps.

// sessionGroup is one sidebar section: the sessions sharing a node and a
// project, the way Paseo groups workspaces under a repository.
type sessionGroup struct {
	Key      string
	NodeID   string
	Project  string
	Owner    string // the owner of the project's repository, host/name
	Remote   string // the repository its origin is of, host/path
	Sessions []*protocol.SessionInfo
	// Roots are the folders of the section, on their nodes: more than one
	// for the clones of one repository on several nodes, or a project's
	// folders, NodeID and Project being the one a new session starts in
	// by default.
	Roots []fileRoot
	// Name is the section's name, as a project gives it; "" for its
	// folder's.
	Name string
	// None says it is no project: the chats in this machine's home folder,
	// which the sidebar lists without a project or a heading.
	None bool
	// Def is the project the section is, nil for one the sidebar groups
	// itself; RootOf is the root of it each session is in, by ID.
	Def    *project
	RootOf map[string]int
	// In a space, as whereabouts.groups lists them: Owners are the owners
	// of all its repositories; Elsewhere is how many of its sessions other
	// spaces list; and KeptIn is the ID of the space, if the section is in
	// another and shows for the sessions kept there alone.
	Owners    []string
	Elsewhere int
	KeptIn    string
}

// keptProject is a folder the sidebar keeps, with the owner of its
// repository and the repository its origin is of, as its sessions last
// said, so the folder stays in its owner's group, and with the other
// clones of its repository, once they are gone.
type keptProject struct {
	fileRoot
	Owner  string `json:"owner,omitempty"`
	Remote string `json:"remote,omitempty"`
	// Added says the user added it with +, rather than the sidebar for a
	// session there: this machine's home folder is a project only then.
	Added bool `json:"added,omitempty"`
}

// keepProjects remembers the folders the sidebar groups sessions into,
// and whose repositories they are. A folder with nothing in it says
// nothing here, so the list only grows.
func (m *model) keepProjects(sessions []*protocol.SessionInfo) {
	if len(sessions) == 0 {
		return
	}
	projects := signal.Peek(m.Prefs).Projects
	var index map[fileRoot]int
	if len(projects) > 64 {
		index = make(map[fileRoot]int, len(projects))
		for i, r := range projects {
			index[r.fileRoot] = i
		}
	}
	find := func(root fileRoot, cur []keptProject) (int, bool) {
		if index != nil {
			i, ok := index[root]
			return i, ok
		}
		for i := range cur {
			if cur[i].fileRoot == root {
				return i, true
			}
		}
		return -1, false
	}
	var changed []keptProject // a copy, made at the first change
	for _, s := range sessions {
		r := keptProject{fileRoot: fileRoot{Node: s.GetNodeId(), Path: projectOf(s)}, Owner: s.GetOwner(), Remote: s.GetRemote()}
		if r.Path == "" {
			continue
		}
		cur := projects
		if changed != nil {
			cur = changed
		}
		i, ok := find(r.fileRoot, cur)
		if ok {
			r.Added = cur[i].Added
			if cur[i] == r {
				continue
			}
		}
		if changed == nil {
			changed = slices.Clone(projects)
			if index == nil && len(changed) > 64 {
				index = make(map[fileRoot]int, len(changed))
				for idx, p := range changed {
					index[p.fileRoot] = idx
				}
			}
		}
		if ok {
			changed[i] = r
		} else {
			if index != nil {
				index[r.fileRoot] = len(changed)
			}
			changed = append(changed, r)
		}
	}
	if changed != nil {
		signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = changed; return p })
	}
}

// forgetProject drops a folder from the sidebar. It is offered for a folder
// with no sessions, whose groups would not bring it back.
func (m *model) forgetProject(r fileRoot) { m.forgetProjects([]fileRoot{r}) }

// forgetProjects drops folders from the sidebar. restore keeps them again,
// and reports whether any was not kept already; it is nil if none was dropped.
func (m *model) forgetProjects(roots []fileRoot) (restore func() bool) {
	var gone []keptProject
	for _, o := range signal.Peek(m.Prefs).Projects {
		if slices.Contains(roots, o.fileRoot) {
			gone = append(gone, o)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Projects = slices.DeleteFunc(slices.Clone(p.Projects), func(o keptProject) bool { return slices.Contains(roots, o.fileRoot) })
		return p
	})
	return func() bool {
		var changed bool
		signal.Update(m.Prefs, func(p prefs) prefs {
			next := slices.Clone(p.Projects)
			for _, r := range gone {
				if i := slices.IndexFunc(next, func(o keptProject) bool { return o.fileRoot == r.fileRoot }); i >= 0 {
					if r.Added && !next[i].Added {
						next[i].Added = true
						changed = true
					}
					continue
				}
				next = append(next, r)
				changed = true
			}
			if changed {
				p.Projects = next
			}
			return p
		})
		return changed
	}
}

// removeSection takes section g, which has no sessions, off the sidebar.
func (m *model) removeSection(g sessionGroup) {
	restore := restoreAll(m.forgetProjects(g.Roots), m.dropProjects(g))
	switch {
	case restore == nil:
	case g.Def == nil:
		m.noteRemoved(restore)
	default:
		m.toastRemoved(Tf("Ungrouped %s", groupName(g)), restore)
	}
}

// restoreAll calls every one of restores that is not nil, and reports whether
// any had something to put back; it is nil if they all are.
func restoreAll(restores ...func() bool) func() bool {
	restores = slices.DeleteFunc(restores, func(f func() bool) bool { return f == nil })
	if len(restores) == 0 {
		return nil
	}
	return func() bool {
		restored := false
		for _, f := range restores {
			restored = f() || restored
		}
		return restored
	}
}

// projectOf is the folder a session's section is for: the main work tree
// of its repository, so a repository's subfolders and worktrees share one,
// and outside a repository its own folder. One folder inside another is
// not otherwise the other's: a home folder holds every project.
func projectOf(s *protocol.SessionInfo) string {
	if s.GetRepo() != "" {
		return s.GetRepo()
	}
	return s.GetProject()
}

// groupSessions sorts sessions into the sidebar's sections: a session
// goes in its repository's section, as projectOf says, which the clones of
// one repository on several nodes share. Remembered projects keep a
// section when they have no sessions.
func groupSessions(sessions []*protocol.SessionInfo, nodes []*protocol.Node, projects []keptProject) []sessionGroup {
	capHint := min(len(sessions)+len(projects), 32)
	var groups []sessionGroup
	var index map[string]int
	if len(sessions) > 0 || len(projects) > 0 {
		groups = make([]sessionGroup, 0, capHint)
		index = make(map[string]int, capHint)
	}
	for _, s := range sessions {
		node, proj := s.GetNodeId(), projectOf(s)
		k := dirKey(node, proj)
		i, ok := index[k]
		if !ok {
			i = len(groups)
			index[k] = i
			groups = append(groups, sessionGroup{
				Key:     k,
				NodeID:  node,
				Project: proj,
				Owner:   s.GetOwner(),
				Remote:  s.GetRemote(),
			})
		}
		groups[i].Sessions = append(groups[i].Sessions, s)
	}
	for _, r := range projects {
		if r.Path == "" {
			continue
		}
		dk := dirKey(r.Node, r.Path)
		if _, ok := index[dk]; ok {
			continue
		}
		index[dk] = len(groups)
		groups = append(groups, sessionGroup{Key: dk, NodeID: r.Node, Project: r.Path, Owner: r.Owner, Remote: r.Remote})
	}
	groups = byRemote(groups, nodes)
	sort.SliceStable(groups, func(a, b int) bool {
		return projectName(groups[a].Project) < projectName(groups[b].Project)
	})
	return groups
}

// byRemote gathers the sections of one repository's clones on several
// nodes into one, keyed by the repository. Its folder by default is this
// machine's clone, else the first. Every section says its folders in
// Roots.
func byRemote(groups []sessionGroup, nodes []*protocol.Node) []sessionGroup {
	self := selfNode(nodes)
	out := make([]sessionGroup, 0, len(groups))
	var index map[string]int
	for _, g := range groups {
		root := fileRoot{Node: g.NodeID, Path: g.Project}
		if g.Remote == "" {
			g.Roots = []fileRoot{root}
			out = append(out, g)
			continue
		}
		i, ok := index[g.Remote]
		if !ok {
			if index == nil {
				index = make(map[string]int, len(groups))
			}
			g.Roots = []fileRoot{root}
			// A repository's section is keyed by it, so its key stays
			// as its clones come and go.
			g.Key = implicitKey(g.NodeID, g.Project, g.Remote)
			index[g.Remote] = len(out)
			out = append(out, g)
			continue
		}
		m := &out[i]
		m.Roots = append(m.Roots, root)
		m.Sessions = append(m.Sessions, g.Sessions...)
		if isLocalNode(self, g.NodeID) && !isLocalNode(self, m.NodeID) {
			m.NodeID, m.Project = g.NodeID, g.Project
		}
	}
	return out
}

// ownerSection is the project sections whose repositories one user or
// organization owns on one service, Owner being host/name as the daemon
// gives it; it is "" for those that no one does.
type ownerSection struct {
	Owner  string
	Groups []sessionGroup
}

// byOwner gathers project sections under their repositories' owners.
// Folders no one owns come last, outside any owner's. It is nil when no
// folder has an owner, so the sidebar groups only by project.
func byOwner(groups []sessionGroup) []ownerSection {
	var out []ownerSection
	index := map[string]int{}
	for _, g := range groups {
		i, ok := index[g.Owner]
		if !ok {
			i = len(out)
			index[g.Owner] = i
			out = append(out, ownerSection{Owner: g.Owner})
		}
		out[i].Groups = append(out[i].Groups, g)
	}
	if len(out) == 0 || len(out) == 1 && out[0].Owner == "" {
		return nil
	}
	sort.SliceStable(out, func(a, b int) bool {
		if (out[a].Owner == "") != (out[b].Owner == "") {
			return out[b].Owner == ""
		}
		// By name, and one name's services by host.
		na, ha := ownerName(out[a].Owner)
		nb, hb := ownerName(out[b].Owner)
		return cmp.Or(cmp.Compare(strings.ToLower(na), strings.ToLower(nb)), cmp.Compare(ha, hb)) < 0
	})
	return out
}

// projectsOf is groups without the chats in no project.
func projectsOf(groups []sessionGroup) []sessionGroup {
	for i, g := range groups {
		if !g.None {
			continue
		}
		out := make([]sessionGroup, i, len(groups)-1)
		copy(out, groups[:i])
		for _, rest := range groups[i+1:] {
			if !rest.None {
				out = append(out, rest)
			}
		}
		return out
	}
	return groups
}

// looseLast is groups with the chats in no project after the projects.
func looseLast(groups []sessionGroup) []sessionGroup {
	slices.SortStableFunc(groups, func(a, b sessionGroup) int { return cmp.Compare(pick(a.None, 1, 0), pick(b.None, 1, 0)) })
	return groups
}

// inTreeOrder is groups as the project tree lists them: the projects pinned,
// in the order of pins, then the rest under their owners.
func inTreeOrder(groups []sessionGroup, pins []scopeKey) []sessionGroup {
	out := make([]sessionGroup, 0, len(groups))
	for _, k := range pins {
		if i := slices.IndexFunc(groups, func(g sessionGroup) bool { return k == scopeKey{Section: g.Key} }); i >= 0 {
			out = append(out, groups[i])
		}
	}
	rest := slices.DeleteFunc(slices.Clone(groups), func(g sessionGroup) bool {
		return slices.Contains(pins, scopeKey{Section: g.Key})
	})
	owners := byOwner(rest)
	if owners == nil {
		return append(out, rest...)
	}
	for _, o := range owners {
		out = append(out, o.Groups...)
	}
	return out
}
