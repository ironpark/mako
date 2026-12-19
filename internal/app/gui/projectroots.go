package gui

import (
	"slices"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The Files and Git tabs of a session in a project of several folders show
// the project's other folders too: the Files tab each of them, as a folder
// of its own at the top of the tree, the session's open; the Git tab one
// at a time, the session's unless another was picked over its changes.

// panelRoot is one of the folders a panel shows: where it is, and how the
// panel names it.
type panelRoot struct {
	fileRoot
	Label string
}

// panelRoots are the folders a panel shows of the project of the selected
// session or tab.
type panelRoots struct {
	Name  string // the project's, "" for a lone folder
	Roots []panelRoot
	Own   int // the index in Roots of the session's, or tab's, own folder
}

// multi reports whether there are several to show.
func (p panelRoots) multi() bool { return len(p.Roots) > 1 }

// rootFolder is the folder a project root shows when own was placed in it:
// the deepest location of r on own's node that holds own (so a session
// started in a subfolder still browses the root whose name it bears), or
// own itself when own sits outside r's locations or in a nested linked git
// worktree.
func rootFolder(r projectRoot, own fileRoot, local bool) fileRoot {
	best, depth := own, -1
	for _, l := range r.Locations {
		if l.Node == own.Node && pathWithin(own.Path, l.Path, local) && len(l.Path) > depth {
			best, depth = l, len(l.Path)
		}
	}
	if depth >= 0 && local {
		if sameRealOrClean(own.Path, best.Path, true) {
			return own
		}
		if wt := nestedWorkTreeRoot(own.Path, best.Path); wt != "" {
			return fileRoot{Node: own.Node, Path: wt}
		}
	}
	return best
}

// projectRoots are the folders of the project own is in, as pl places it:
// one for each of its roots, own's root folder (or own itself for an external
// or nested worktree) and, for the others, their folder on own's node, else on
// one of reachable; own alone outside a project of several.
func projectRoots(defs []project, nodes []*protocol.Node, own fileRoot, pl placement, reachable func(string) bool) panelRoots {
	return projectRootsAt(defs, nodes, own, pl, reachable, true, false)
}

func projectRootsAt(defs []project, nodes []*protocol.Node, own fileRoot, pl placement, reachable func(string) bool, local, keepOwn bool) panelRoots {
	if own.Path == "" {
		return panelRoots{}
	}
	if pl.At < 0 {
		return panelRoots{Roots: []panelRoot{{fileRoot: own}}}
	}
	p := defs[pl.At]
	if !keepOwn {
		own = rootFolder(p.Roots[pl.Root], own, local)
	}
	if len(p.Roots) < 2 {
		return panelRoots{Roots: []panelRoot{{fileRoot: own}}}
	}
	out := panelRoots{Name: projectLabel(defs, p.ID)}
	for i, r := range p.Roots {
		if i == pl.Root {
			out.Own = len(out.Roots)
			out.Roots = append(out.Roots, panelRoot{own, r.label()})
			continue
		}
		at := slices.IndexFunc(r.Locations, func(l fileRoot) bool { return l.Node == own.Node })
		if at < 0 {
			at = slices.IndexFunc(r.Locations, func(l fileRoot) bool { return reachable(l.Node) })
		}
		if at < 0 {
			continue // on no node this window reaches
		}
		l := r.Locations[at]
		if l == own {
			continue // own is shown already, at its own root
		}
		if slices.ContainsFunc(out.Roots, func(o panelRoot) bool { return o.fileRoot == l }) {
			continue // two roots at one folder show it once
		}
		label := r.label()
		if l.Node != own.Node {
			label += " · " + nodeName(nodes, l.Node)
		}
		out.Roots = append(out.Roots, panelRoot{l, label})
	}
	return out
}

// workspaceContext captures the active tab, sidebar scope, and space set for
// either the main window (sw == nil) or a detached Space window (sw != nil),
// so built-in panels and scoped plugin blocks resolve identical context.
type workspaceContext struct {
	tabID      string
	curScope   scopeKey
	scopedHere bool
	spaces     spaceSet
}

func (m *model) activeTabIDIn(sw *spaceWindowState) string {
	if sw != nil {
		return m.spaceWindowActiveTab(sw)
	}
	return m.activeTabID()
}

func (m *model) activeWorkspaceContext(sw *spaceWindowState) workspaceContext {
	p := m.spaces()
	if sw != nil {
		cur := signal.Get(sw.scope)
		return workspaceContext{
			tabID:      m.spaceWindowActiveTab(sw),
			curScope:   cur,
			scopedHere: cur.Section != "",
			spaces:     p,
		}
	}
	mainScope := signal.Get(m.chrome.Scope)
	return workspaceContext{
		tabID:      m.activeTabID(),
		curScope:   mainScope.scopeKey,
		scopedHere: mainScope.Section != "" && (mainScope.Space == "" || mainScope.Space == p.spaceID(p.Space)),
		spaces:     p,
	}
}

// panelRoots are the folders the Files, Git and forge tabs show now; the
// model keeps them as m.Roots.
func (m *model) panelRoots() panelRoots {
	return m.panelRootsIn(nil)
}

// panelRootsIn resolves the multi-root project folder set for sw (or the main
// window when sw == nil).
func (m *model) panelRootsIn(sw *spaceWindowState) panelRoots {
	own := m.filesRootIn(sw)
	defs := signal.Get(m.Spaces).Projects
	local := m.remoteID(own.Node) == ""
	var pl placement
	keepOwn := false
	// The selected session places the folder only when the folder is its:
	// a scope's folder, or a tab's, is placed by where it is, or it would
	// take the session's root and show twice.
	tabID := m.activeTabIDIn(sw)
	if s, ok := sessionIn(m.sessions.list(), tabID); ok && s.GetNodeId() == own.Node &&
		(s.GetProject() == own.Path || m.sessionRoot(s) == own.Path) {
		pl = placeSession(defs, s) // its repository places a worktree
		keepOwn = s.GetWorktree().GetPath() != "" && sameRealOrClean(own.Path, s.GetWorktree().GetPath(), local)
	} else {
		pl = placeIn(defs, own.Node, own.Path, "", "")
	}
	nodes := m.sessions.nodes()
	return projectRootsAt(defs, nodes, own, pl, func(id string) bool {
		n, ok := nodeIn(nodes, id)
		return ok && reachable(n)
	}, local, keepOwn)
}

// own is the folder of the selected session, or tab, itself.
func (p panelRoots) own() fileRoot {
	if len(p.Roots) == 0 {
		return fileRoot{}
	}
	return p.Roots[p.Own].fileRoot
}

// repoFolder is the folder the Git and forge tabs show: the one picked over
// them, when it was picked for the folder the panels follow now, else that
// folder.
func (m *model) repoFolder() fileRoot {
	roots := signal.Get(m.Roots)
	pick := signal.Get(m.overlays.RepoPick)
	if pick.For == roots.own() && slices.ContainsFunc(roots.Roots, func(r panelRoot) bool { return r.fileRoot == pick.At }) {
		return pick.At
	}
	return roots.own()
}

// repoFolderIn resolves the active repository folder for sw (or the main
// window when sw == nil), honoring multi-root projects and linked worktrees
// identically across main and Space windows.
func (m *model) repoFolderIn(sw *spaceWindowState) fileRoot {
	if sw == nil {
		return m.repoFolder()
	}
	return m.panelRootsIn(sw).own()
}

// repoPick is a folder picked for the Git and forge tabs, At, while they
// follow the folder For.
type repoPick struct{ For, At fileRoot }

// showRepoFolder has the Git and forge tabs show at, one of the project's
// folders, while they follow the folder they do now; the one they follow
// for at "" or that folder.
func (m *model) showRepoFolder(at fileRoot) {
	own := signal.Peek(m.Roots).own()
	if at.Path == "" || at == own {
		signal.Set(m.overlays.RepoPick, repoPick{})
		return
	}
	signal.Set(m.overlays.RepoPick, repoPick{For: own, At: at})
}
