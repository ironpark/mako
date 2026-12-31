package gui

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// The workspace: the window's tabs and panes in each space, and the spaces,
// projects, names, looks and pins. The panes shown are the space shown's;
// moving to another space puts them by and brings out that space's.
//
// The daemon holds the workspace, as a CRDT it shares with the nodes that
// trust it both ways (internal/workspace). The window holds it as its
// document, the view of the daemon's state it last took, and edits that,
// as it always has. Once its edits pause, the edit from the document it
// last took or gave to the one it has goes to the daemon as a delta
// (workspace.Diff), and the daemon's answer, the workspace after, is taken
// up. A state the daemon has meanwhile, from another window or node, is
// taken up as it comes, but never over an edit of the window's: an edit not
// yet given goes first, and the answer to it, which holds both, is the one
// taken up. The window writes its document down in workspace.json, with
// what is the window's own, to show before the daemon answers.

// workspaceDoc is the workspace as the window holds it: its document.
type workspaceDoc struct {
	spaceList
	Layouts map[string]*layoutNode `json:"layouts,omitempty"` // by layoutKey
	// TabNodes are the nodes of the session tabs, by tab; see leftover.go.
	TabNodes map[string]string `json:"tab_nodes,omitempty"`
}

// workspaceFile is workspace.json: the window's document, as it last had
// it, and what is the window's own.
type workspaceFile struct {
	// Version and NodeID are those of a workspace kept before it was a
	// CRDT, the edit it was, in Unix nanoseconds or counted, and where it
	// was made: the daemon takes it in, stamped so, once (giveEdit). A
	// file written since has none.
	Version int64        `json:"version,omitempty"`
	NodeID  string       `json:"node_id,omitempty"`
	Doc     workspaceDoc `json:"doc"`
	// Base is the document as the window last took it from its daemon or
	// gave it the edit to it, while Doc holds edits the daemon has not
	// had: the window started again gives it the edit from Base to Doc.
	// Left out when there are none.
	Base json.RawMessage `json:"base,omitempty"`
	// Contexts are the window's own, not shared: by space, the owner or
	// project whose tabs it showed last.
	Contexts map[string]string `json:"contexts,omitempty"`
	// Scopes are the window's own too: by space, the project or folder of one
	// picked last in the sidebar, zero or left out for none. Null in a file
	// written before they were kept.
	Scopes map[string]scopeKey `json:"scopes"`
}

// allSpaceID is the ID of the space of every session, whose layout is kept
// as the others' are.
const allSpaceID = "all"

// A space keeps tabs and panes for each project, and for each folder of one
// of several (foldertabs.go), the one shown following the project last picked in the sidebar, or the session last picked;
// those of a space before any project was picked are its own.

// layoutKey is what a set of tabs and panes is kept by: its space's ID, and
// within the space the project it is for, "" for none.
func layoutKey(spaceID, context string) string { return spaceID + "|" + context }

// keySpace is the space a layout key is in.
func keySpace(key string) string { s, _, _ := strings.Cut(key, "|"); return s }

// projectContext is the set of tabs a project section of one folder is kept
// by in a space; see scopeKey.context.
func projectContext(section string) string { return "project:" + section }

// fits reports whether context is a project's, as a space keeps tabs by;
// one kept by an owner, as spaces once could, is not.
func fits(context string) bool { return context == "" || strings.HasPrefix(context, "project:") }

// shownKey is the layout key of what the window shows: the space shown's,
// and in it the project's last picked.
func (m *model) shownKey() string {
	p := m.spacesNow()
	id := p.spaceID(p.Space)
	context := m.ws.contexts[id]
	if !fits(context) {
		context = ""
	}
	return layoutKey(id, context)
}

// newSpaceID is a fresh space's ID.
func newSpaceID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// spaceID is the ID of space i, as its layout is kept by.
func (p spaceSet) spaceID(i int) string {
	if sp, ok := p.spaceOf(i); ok {
		return sp.ID
	}
	return allSpaceID
}

// workspaceSave is how long the workspace waits, after a change, to be
// written down and given to the daemon: a divider dragged is one change.
const workspaceSave = 400 * time.Millisecond

// setupWorkspace brings back the workspace written down, and from then on
// keeps the panes by space, writes changes down and follows the daemon's.
// It runs under the app's owner.
func setupWorkspace(m *model) {
	var f workspaceFile
	if path, err := configFile("workspace.json"); err == nil {
		m.ws.path = path
		if _, err := m.ws.writer.load(path, &f); err != nil {
			// Not what of it was read: the window's edits, of a base read
			// and layouts that were not, would take those from every node.
			f = workspaceFile{}
		} else {
			m.ws.layouts = keyedLayouts(f.Doc.Layouts)
			maps.Copy(m.layout.tabNodes, f.Doc.TabNodes)
			if f.Contexts != nil {
				m.ws.contexts = f.Contexts
			}
			if f.Version != 0 {
				m.ws.old = &workspaceFile{Version: f.Version, NodeID: f.NodeID, Doc: f.Doc}
			}
		}
	}
	if m.ws.give == nil {
		m.ws.give = m.giveDaemon
	}
	signal.Set(m.Spaces, f.Doc.spaceList)
	m.ws.layoutKey = m.shownKey()
	m.setLayout(m.takeLayout(m.ws.layoutKey))
	// What the window had is what its edits are of, but for edits it had
	// not given; what settling it in changes below is an edit like any.
	m.ws.base = m.docNow()
	if len(f.Base) > 0 {
		m.ws.base = slices.Clone([]byte(f.Base))
	}
	moveOldSpaces(m)
	m.pickScopes(f.Scopes)
	m.migrateProjectKeys()
	m.splitFolders()
	m.showLayout(m.shownKey())
	// Another space shows its own, and the sidebar follows its active tab.
	shown := ggui.Derived(func(read ggui.Read) string { p := m.spaces(); return p.spaceID(p.Space) })
	signal.Watch(shown, func(string) {
		m.showLayout(m.shownKey())
		m.syncScopeToTab(m.layout.peekActiveTab(), false)
	})
	signal.Watch(m.sessions.Sessions, func([]*protocol.SessionInfo) {
		m.splitFolders() // of tabs whose sessions were not known
		m.noteAgents()
		m.syncScopeToTab(m.layout.peekActiveTab(), false)
	})
	signal.Watch(m.Spaces, func(spaceList) { m.workspaceChanged() })
	// The daemons hear of the projects as they change, not at the next poll.
	projects := ggui.Distinct(ggui.Map(m.Spaces, func(l spaceList) []project { return l.Projects }), slicesEqual)
	signal.Watch(projects, func([]project) { m.pushProjects(m.sessions.peekNodes()) })
	signal.Watch(m.layout.Layout, func(*layoutNode) { m.workspaceChanged() })
	signal.Watch(m.chrome.scopes, func(map[string]scopeKey) { m.workspaceChanged() })
	followWindowLayout(m)
}

// pickScopes picks in each space, in the sidebar, the scope picked there
// last, for a window just started: saved, or, of a file that kept none, the
// project whose tabs the space showed last.
func (m *model) pickScopes(saved map[string]scopeKey) {
	if saved == nil {
		saved = map[string]scopeKey{}
		for space, context := range m.ws.contexts {
			if k, ok := contextScope(context); ok {
				saved[space] = scopeKey{Section: k.Section}
			}
		}
	}
	for space, k := range saved {
		m.chrome.setScope(sidebarScope{Space: space, scopeKey: k})
	}
}

// moveOldSpaces moves the spaces the settings kept, before the workspace
// kept them, into the workspace, the one shown with them.
func moveOldSpaces(m *model) {
	p := signal.Peek(m.Prefs)
	if len(p.OldPinned) > 0 || len(p.OldPinnedProjects) > 0 {
		signal.Update(m.Spaces, func(l spaceList) spaceList {
			if len(l.Pinned) == 0 && len(l.PinnedProjects) == 0 {
				l.Pinned, l.PinnedProjects = p.OldPinned, p.OldPinnedProjects
			}
			return l
		})
		signal.Update(m.Prefs, func(q prefs) prefs { q.OldPinned, q.OldPinnedProjects = nil, nil; return q })
	}
	if len(p.OldSpaces) == 0 {
		return
	}
	if len(signal.Peek(m.Spaces).Spaces) == 0 {
		old := slices.Clone(p.OldSpaces)
		for i := range old {
			if old[i].ID == "" {
				old[i].ID = newSpaceID()
			}
		}
		signal.Set(m.Spaces, spaceList{Spaces: old})
		if p.OldSpace > 0 && p.OldSpace <= len(old) {
			p.ShownSpace = old[p.OldSpace-1].ID
		}
	}
	signal.Update(m.Prefs, func(q prefs) prefs {
		q.ShownSpace = p.ShownSpace
		q.OldSpaces, q.OldSpace = nil, 0
		return q
	})
}

// slicesEqual compares slices of anything by value.
func slicesEqual[T any](a, b []T) bool { return reflect.DeepEqual(a, b) }

// keyedLayouts is layouts written down by space alone, as before spaces
// kept them by owner or project, keyed as the whole space's.
func keyedLayouts(layouts map[string]*layoutNode) map[string]*layoutNode {
	out := make(map[string]*layoutNode, len(layouts))
	for key, root := range layouts {
		if !strings.Contains(key, "|") {
			key = layoutKey(key, "")
		}
		out[key] = root
	}
	return out
}

// showContext shows, in the space shown, the tabs and panes of the project
// of session s.
func (m *model) showContext(s *protocol.SessionInfo) {
	m.showProjectTabs(sessionScope(m.projectsNow(), s))
}

// showProjectTabs shows, in the space shown, the tabs and panes of scope k,
// which it returns: of a project of several folders, one of them (folderShown).
func (m *model) showProjectTabs(k scopeKey) scopeKey {
	id := m.spacesNow().spaceID(m.spacesNow().Space)
	k = m.folderShown(id, k)
	m.ws.contexts[id] = k.context()
	m.showLayout(layoutKey(id, m.ws.contexts[id]))
	return k
}

// takeLayout takes key's panes out of those put by, or one empty pane for
// a key with none yet.
func (m *model) takeLayout(key string) *layoutNode {
	root := m.ws.layouts[key]
	delete(m.ws.layouts, key)
	if root == nil {
		root = newLayout()
	}
	return root
}

// showLayout puts the panes shown by, under the key they belong to, and
// brings out key's.
func (m *model) showLayout(key string) {
	if key == m.ws.layoutKey {
		return
	}
	m.clearTabEases()
	m.ws.layouts[m.ws.layoutKey] = m.layout.peekTree()
	m.ws.layoutKey = key
	m.setLayout(m.takeLayout(key))
	m.bumpWorkspaceRev()
}

// setLayout shows root's panes, bringing back what each tab shows, as
// its kind does (bringBack); a tab that cannot come back leaves.
func (m *model) setLayout(root *layoutNode) {
	m.setLayoutFocus(root, 0)
}

// setLayoutFocus is setLayout, keeping focus on pane focus when it is
// non-zero and present in root rather than resetting to the first pane.
func (m *model) setLayoutFocus(root *layoutNode, focus int) {
	root = root.clone()
	root.removeTabs(func(id string) bool { return !m.bringBack(id) })
	active := m.layout.replaceTree(m.ws.layoutKey, root, focus, m.tabKeys)
	m.syncScopeToTab(active, false)
	m.forgetClosedTabs()
	m.attachVisible()
}

// isSSHWorkspaceKey reports whether a sidebar section, project-pin, or layout
// key references a node-local SSH host ("ssh:<id>").
func isSSHWorkspaceKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if config.IsSSHNodeID(key) {
		return true
	}
	if _, ctx, ok := strings.Cut(key, "|"); ok {
		if k, ok := contextScope(ctx); ok {
			if k.Root != "" && isSSHWorkspaceKey(k.Root) {
				return true
			}
			key = k.Section
		}
	}
	key = strings.TrimPrefix(key, "free:")
	if config.IsSSHNodeID(key) {
		return true
	}
	if first, second, ok := strings.Cut(key, "\x00"); ok {
		if config.IsSSHNodeID(strings.TrimPrefix(first, "free:")) || config.IsSSHNodeID(strings.TrimPrefix(second, "free:")) {
			return true
		}
	}
	return false
}

// isSSHTab reports whether tab id belongs to a node-local SSH host or a
// direct-SSH session. Direct-SSH tabs stay local to this window and are never
// written into the shared workspace CRDT.
func (m *model) isSSHTab(id string) bool {
	if id == "" {
		return false
	}
	if config.IsSSHNodeID(m.layout.tabNodes[id]) {
		return true
	}
	if s, ok := sessionIn(m.sessions.peekList(), id); ok {
		return config.IsSSHNodeID(s.GetNodeId()) || s.GetCaps()&protocol.CapDirectSSH != 0
	}
	return false
}

func (m *model) isKeptTab(id string) bool {
	return keptTab(id) && !m.isSSHTab(id)
}

func (m *model) sharedSpaceList(p spaceList) spaceList {
	out := p
	if len(p.Spaces) > 0 {
		out.Spaces = make([]space, len(p.Spaces))
		for i, sp := range p.Spaces {
			sp.Owners = slices.Clone(sp.Owners)
			sp.Projects = slices.DeleteFunc(slices.Clone(sp.Projects), isSSHWorkspaceKey)
			sp.Hidden = slices.DeleteFunc(slices.Clone(sp.Hidden), isSSHWorkspaceKey)
			sp.Sessions = slices.DeleteFunc(slices.Clone(sp.Sessions), isSSHWorkspaceKey)
			out.Spaces[i] = sp
		}
	}
	if len(p.Projects) > 0 {
		out.Projects = make([]project, len(p.Projects))
		for i, pr := range p.Projects {
			if len(pr.Roots) > 0 {
				pr.Roots = make([]projectRoot, len(pr.Roots))
				for j, r := range p.Projects[i].Roots {
					r.Locations = slices.DeleteFunc(slices.Clone(r.Locations), func(loc fileRoot) bool {
						return config.IsSSHNodeID(loc.Node)
					})
					r.Declined = slices.DeleteFunc(slices.Clone(r.Declined), func(loc fileRoot) bool {
						return config.IsSSHNodeID(loc.Node)
					})
					pr.Roots[j] = r
				}
			}
			out.Projects[i] = pr
		}
	}
	if len(p.Names) > 0 {
		names := make(map[string]string, len(p.Names))
		for k, v := range p.Names {
			if m.isSSHTab(k) || isSSHWorkspaceKey(k) {
				continue
			}
			names[k] = v
		}
		if len(names) > 0 {
			out.Names = names
		} else {
			out.Names = nil
		}
	}
	if len(p.Looks) > 0 {
		looks := make(map[string]projectLook, len(p.Looks))
		for k, v := range p.Looks {
			if m.isSSHTab(k) || isSSHWorkspaceKey(k) {
				continue
			}
			looks[k] = v
		}
		if len(looks) > 0 {
			out.Looks = looks
		} else {
			out.Looks = nil
		}
	}
	if len(p.Pinned) > 0 {
		pinned := slices.DeleteFunc(slices.Clone(p.Pinned), m.isSSHTab)
		if len(pinned) > 0 {
			out.Pinned = pinned
		} else {
			out.Pinned = nil
		}
	}
	if len(p.PinnedProjects) > 0 {
		pinnedProjects := slices.DeleteFunc(slices.Clone(p.PinnedProjects), func(sc scopeKey) bool {
			return isSSHWorkspaceKey(sc.Section) || isSSHWorkspaceKey(sc.Root)
		})
		if len(pinnedProjects) > 0 {
			out.PinnedProjects = pinnedProjects
		} else {
			out.PinnedProjects = nil
		}
	}
	if len(p.Archived) > 0 {
		out.Archived = slices.DeleteFunc(slices.Clone(p.Archived), m.isSSHTab)
	}
	if len(p.ArchivedProjects) > 0 {
		out.ArchivedProjects = slices.DeleteFunc(slices.Clone(p.ArchivedProjects), func(sc scopeKey) bool {
			return isSSHWorkspaceKey(sc.Section) || isSSHWorkspaceKey(sc.Root)
		})
	}
	return out
}

func (m *model) preserveLocalSSHSpaceEntries(incoming, prev spaceList) spaceList {
	out := incoming
	for k, v := range prev.Names {
		if m.isSSHTab(k) || isSSHWorkspaceKey(k) {
			if out.Names == nil {
				out.Names = map[string]string{}
			}
			out.Names[k] = v
		}
	}
	for k, v := range prev.Looks {
		if m.isSSHTab(k) || isSSHWorkspaceKey(k) {
			if out.Looks == nil {
				out.Looks = map[string]projectLook{}
			}
			out.Looks[k] = v
		}
	}
	for _, id := range prev.Pinned {
		if m.isSSHTab(id) && !slices.Contains(out.Pinned, id) {
			out.Pinned = append(out.Pinned, id)
		}
	}
	for _, sc := range prev.PinnedProjects {
		if (isSSHWorkspaceKey(sc.Section) || isSSHWorkspaceKey(sc.Root)) && !slices.Contains(out.PinnedProjects, sc) {
			out.PinnedProjects = append(out.PinnedProjects, sc)
		}
	}
	for _, id := range prev.Archived {
		if m.isSSHTab(id) && !slices.Contains(out.Archived, id) {
			out.Archived = append(out.Archived, id)
		}
	}
	for _, sc := range prev.ArchivedProjects {
		if (isSSHWorkspaceKey(sc.Section) || isSSHWorkspaceKey(sc.Root)) && !slices.Contains(out.ArchivedProjects, sc) {
			out.ArchivedProjects = append(out.ArchivedProjects, sc)
		}
	}
	if len(prev.Projects) > 0 && len(out.Projects) > 0 {
		prevByID := make(map[string]project, len(prev.Projects))
		for _, pr := range prev.Projects {
			prevByID[pr.ID] = pr
		}
		out.Projects = slices.Clone(out.Projects)
		for i, pr := range out.Projects {
			ppr, ok := prevByID[pr.ID]
			if !ok || len(pr.Roots) == 0 || len(ppr.Roots) == 0 {
				continue
			}
			prevRoots := make(map[string]projectRoot, len(ppr.Roots))
			for _, r := range ppr.Roots {
				if r.ID != "" {
					prevRoots[r.ID] = r
				}
			}
			pr.Roots = slices.Clone(pr.Roots)
			for j, r := range pr.Roots {
				prPrev, ok := prevRoots[r.ID]
				if !ok {
					continue
				}
				for _, loc := range prPrev.Locations {
					if config.IsSSHNodeID(loc.Node) && !slices.Contains(r.Locations, loc) {
						r.Locations = append(r.Locations, loc)
					}
				}
				for _, loc := range prPrev.Declined {
					if config.IsSSHNodeID(loc.Node) && !slices.Contains(r.Declined, loc) {
						r.Declined = append(r.Declined, loc)
					}
				}
				pr.Roots[j] = r
			}
			out.Projects[i] = pr
		}
	}
	return out
}

// workspaceDocNow is the workspace as it stands: every space's panes, with
// transient tabs and node-local direct-SSH state left out so they are never
// written into the shared workspace CRDT.
func (m *model) workspaceDocNow() workspaceDoc {
	layouts := maps.Clone(m.ws.layouts)
	layouts[m.ws.layoutKey] = m.layout.peekTree()
	p := m.sharedSpaceList(signal.Peek(m.Spaces))
	for id, root := range layouts {
		if isSSHWorkspaceKey(id) {
			delete(layouts, id)
			continue
		}
		if s := keySpace(id); s != allSpaceID && !slices.ContainsFunc(p.Spaces, func(sp space) bool { return sp.ID == s }) {
			delete(layouts, id) // a deleted space's
			continue
		}
		root = root.clone()
		root.removeTabs(func(id string) bool { return !m.isKeptTab(id) })
		if root = root.prune(); root == nil || len(root.groups()) == 1 && len(root.groups()[0].Tabs) == 0 {
			delete(layouts, id)
			continue
		}
		layouts[id] = root
	}
	tabNodes := m.keptTabNodes(layouts)
	for tab, node := range tabNodes {
		if config.IsSSHNodeID(node) || m.isSSHTab(tab) {
			delete(tabNodes, tab)
		}
	}
	if len(tabNodes) == 0 {
		tabNodes = nil
	}
	return workspaceDoc{spaceList: p, Layouts: layouts, TabNodes: tabNodes}
}

// workspaceChanged notes that the workspace may have changed: once changes
// pause, it is written down and given to the daemon.
func (m *model) workspaceChanged() {
	post := m.post
	if post == nil {
		return // not started, as in a test
	}
	if m.ws.timer != nil {
		m.ws.timer.Stop()
	}
	m.ws.timer = time.AfterFunc(workspaceSave, func() { post(m.saveWorkspace) })
}

// saveWorkspace writes the workspace down and gives the daemon the edit it
// is. UI goroutine.
func (m *model) saveWorkspace() {
	m.saveLaunches() // whose tabs may have moved
	m.writeWorkspace()
	m.giveEdit()
}

// docNow is the window's document as it stands, as JSON.
func (m *model) docNow() []byte {
	body, _ := json.Marshal(m.workspaceDocNow())
	return body
}

// giveEdit gives the daemon the edit the window's document is of the one
// it last took or gave, if it is one, unless an edit is on its way, whose
// answer gives the next. The workspace the window kept before it was a
// CRDT goes first, whole. UI goroutine.
func (m *model) giveEdit() {
	if m.ws.giving || m.ws.give == nil {
		return
	}
	if old := m.ws.old; old != nil {
		body, err := json.Marshal(old)
		if err != nil {
			return
		}
		m.ws.giving = true
		gen := m.ws.gen
		m.ws.give(&protocol.Workspace{Doc: body}, func(ws *protocol.Workspace, err error) {
			if gen != m.ws.gen {
				return // an answer of the daemon the window left
			}
			m.ws.giving = false
			if err == nil {
				m.ws.old = nil
				m.takeWorkspace(ws)
				m.writeWorkspace()
				return
			}
			askAgain(&m.link.wsStale, true, err)
		})
		return
	}
	now := m.docNow()
	if bytes.Equal(now, m.ws.base) {
		return
	}
	delta, err := shared.Diff(m.ws.state, m.ws.base, now)
	if err != nil {
		return
	}
	prev := m.ws.base
	m.ws.base = now
	if shared.Empty(delta) {
		return
	}
	m.ws.giving = true
	gen := m.ws.gen
	m.ws.give(&protocol.Workspace{State: delta}, func(ws *protocol.Workspace, err error) {
		if gen != m.ws.gen {
			return // an answer of the daemon the window left
		}
		m.ws.giving = false
		if err != nil {
			// Given again with the next, as an edit of what the daemon
			// last had, or if it was lost on the way, once the next poll
			// has the daemon's workspace; and so written down, should the
			// window close first.
			m.ws.base = prev
			m.writeWorkspace()
			askAgain(&m.link.wsStale, true, err)
			return
		}
		// Shown though it is as before the edit: the daemon may have left out
		// some of it, as a chat archived that was deleted meanwhile.
		m.ws.applied = nil
		m.takeWorkspace(ws)
		m.writeWorkspace()
	})
}

// giveDaemon gives the window's daemon ws, and hands its answer to done on
// the UI goroutine. A daemon from before the workspace was a CRDT takes
// nothing.
func (m *model) giveDaemon(ws *protocol.Workspace, done func(*protocol.Workspace, error)) {
	if m.sessions.peekConn().Self.GetRevision() < protocol.RevisionWorkspaceCRDT {
		done(nil, errors.New("the daemon is too old to keep the workspace"))
		return
	}
	fetch(m, 5*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Workspace, error) {
		return c.SetWorkspace(ctx, ws)
	}, done)
}

// writeWorkspace writes the window's document down, with its contexts,
// which are its own, and the document its edits not given are of.
func (m *model) writeWorkspace() {
	f := workspaceFile{Doc: m.workspaceDocNow(), Contexts: m.ws.contexts, Scopes: m.chrome.lastScopes}
	if doc, _ := json.Marshal(f.Doc); !bytes.Equal(doc, m.ws.base) {
		f.Base = m.ws.base
	}
	if old := m.ws.old; old != nil {
		// Not yet taken in: still the workspace from before.
		f.Version, f.NodeID = old.Version, old.NodeID
	}
	body, err := json.Marshal(f)
	if err != nil {
		return
	}
	if m.ws.path != "" {
		m.ws.writer.write(m.ws.path, body)
	}
}

// takeWorkspace takes up the workspace the daemon holds, as it answered an
// edit or the poll. A state that comes while an edit is on its way is left
// for the edit's answer, which is newer; and an edit of the window's not
// yet given is given first, the daemon's answer, holding both, taken up in
// its place. Taking one up is no edit of the window's. UI goroutine.
func (m *model) takeWorkspace(ws *protocol.Workspace) {
	st := ws.GetState()
	if st == nil {
		return // a daemon from before the workspace was a CRDT
	}
	// A change staged is the daemon's to say, whatever the window edits.
	m.layout.setStage(ws.GetStage())
	if m.ws.giving {
		m.link.wsStale.Store(true) // asked for again once the answer is in
		return
	}
	// A daemon's workspace only grows, as states merge into it: joined
	// with the last the window took, one the poll asked for before the
	// answer to an edit, and brings after it, changes nothing.
	first := m.ws.state == nil
	if first {
		m.ws.state = &protocol.WorkspaceState{}
	}
	changed := shared.Merge(m.ws.state, st, nil, math.MaxInt64)
	m.showAgentLinks(m.ws.state)
	m.importLayoutFile(m.ws.state)
	if m.ws.old == nil && shared.Empty(st) && !bytes.Equal(m.ws.base, emptyDoc) {
		// A daemon that holds nothing has lost what the window has, or
		// never had it: it is given whole, counted, so that whatever the
		// other nodes have of it wins.
		var doc workspaceDoc
		if json.Unmarshal(m.ws.base, &doc) == nil {
			m.ws.old = &workspaceFile{Version: 1, Doc: doc}
		}
	}
	if m.ws.old != nil || !bytes.Equal(m.docNow(), m.ws.base) {
		m.giveEdit()
		return
	}
	if !first && !changed && m.ws.applied != nil {
		return
	}
	view := shared.View(m.ws.state)
	if bytes.Equal(view, m.ws.applied) {
		return
	}
	var doc workspaceDoc
	if json.Unmarshal(view, &doc) != nil {
		return
	}
	m.ws.applied = view
	m.showDoc(doc)
	m.ws.base = m.docNow()
	m.splitFolders() // an edit of the window's
	m.writeWorkspace()
}

// leaveWorkspace forgets the workspace of the daemon the window leaves for
// another: the window brings its workspace along to none, but takes up the
// next daemon's, or gives it its own when it holds nothing. Edits not yet
// given to the daemon left are dropped, as is its answer to one on its
// way. A window that has taken nothing yet, as one just started, leaves
// nothing, and gives its next daemon what it holds. UI goroutine.
func (m *model) leaveWorkspace() {
	m.clearSecretDrafts()
	clear(m.plugins.icons)
	m.chatSearch.leaveDaemon()
	m.chatArchive.hide()
	m.overlays.closeRename()
	m.resetExternalTabAdoption()
	m.sessions.clearTransientLifecycle()
	m.syncShortcuts()
	m.clearTabEases()
	if m.ws.state == nil && !m.ws.giving {
		return
	}
	m.ws.gen++
	m.ws.giving = false
	m.layout.clearStage() // the daemon left holds it
	m.ws.state, m.ws.applied = nil, nil
	m.showAgentLinks(nil)
	m.ws.base = m.docNow()
	m.link.wsStale.Store(true)
}

// emptyDoc is an empty document, as the window writes one.
var emptyDoc, _ = json.Marshal(workspaceDoc{})

// spaceWindowForKey returns an open secondary Space window currently displaying
// layout key, or nil if none is.
func (m *model) spaceWindowForKey(key string) *spaceWindowState {
	if sw := m.layout.spaceWindow(keySpace(key)); sw != nil && sw.peekLayoutKey() == key {
		return sw
	}
	for _, sw := range m.layout.spaceWindows {
		if sw != nil && sw.peekLayoutKey() == key {
			return sw
		}
	}
	return nil
}

// showDoc shows the document doc in place of the window's: the space shown
// stays shown, by its ID, if doc has it, and the panes shown are doc's for
// it, keeping open window-local tabs (new-session launch tabs, open diff
// tabs, and files with unsaved edits) and each pane's active tab selection
// when that tab is still present. UI goroutine.
func (m *model) showDoc(doc workspaceDoc) {
	prevSpaces := signal.Peek(m.Spaces)
	signal.Set(m.Spaces, m.preserveLocalSSHSpaceEntries(doc.spaceList, prevSpaces))
	m.followFolders(prevSpaces.Projects, nil)
	shownKey, shown := m.ws.layoutKey, m.layout.peekTree().clone()
	prevFocus := m.layout.peekFocusGroup()
	prevLayouts := m.ws.layouts
	m.ws.layouts = keyedLayouts(doc.Layouts)
	maps.Copy(m.layout.tabNodes, doc.TabNodes)
	m.migrateProjectKeys()
	m.followSections()
	m.leaveArchived(prevSpaces)
	// Keep window-local transient tabs (launch tabs and open diff tabs) and
	// local active tab selections in background layouts and secondary windows.
	bgChanged := false
	for key, prev := range prevLayouts {
		if prev == nil || key == shownKey {
			continue
		}
		cur := m.ws.layouts[key]
		sw := m.spaceWindowForKey(key)
		bgFocus := 0
		if sw != nil {
			bgFocus = signal.Peek(sw.focusGroup)
		}
		if m.hasOpenTransient(prev) {
			if sameLayout(nonNilLayout(cur), m.keptLayout(prev)) {
				m.ws.layouts[key] = prev
				continue
			}
			cur = m.restoreTransientTabs(cur, prev, bgFocus)
			focus := preserveActiveTabs(cur, prev, bgFocus, m.subagentParentID)
			if sw != nil && focus != 0 && focus != bgFocus {
				signal.Set(sw.focusGroup, focus)
			}
			m.ws.layouts[key] = cur
			if !sameLayout(cur, prev) {
				bgChanged = true
			}
			continue
		}
		if cur != nil {
			next := cur.clone()
			focus := preserveActiveTabs(next, prev, bgFocus, m.subagentParentID)
			if sw != nil && focus != 0 && focus != bgFocus {
				signal.Set(sw.focusGroup, focus)
			}
			m.ws.layouts[key] = next
			if !sameLayout(next, prev) {
				bgChanged = true
			}
		} else {
			bgChanged = true
		}
	}
	for key, cur := range m.ws.layouts {
		if key == shownKey || cur == nil {
			continue
		}
		if prevLayouts[key] == nil {
			bgChanged = true
			if sw := m.spaceWindowForKey(key); sw != nil {
				bgFocus := signal.Peek(sw.focusGroup)
				if cur.group(bgFocus) == nil && len(cur.groups()) > 0 {
					signal.Set(sw.focusGroup, cur.groups()[0].ID)
				}
			}
		}
	}
	m.ws.layoutKey = m.shownKey()
	root := m.takeLayout(m.ws.layoutKey)
	focus := 0
	if m.ws.layoutKey == shownKey {
		// If the persisted (kept) layout for the current view did not change,
		// keep the live layout intact so transient tabs, splits and focus are
		// untouched.
		if sameLayout(root, shown) || (m.hasOpenTransient(shown) && sameLayout(root, m.keptLayout(shown))) {
			if bgChanged {
				m.forgetClosedTabs()
				m.attachVisible()
			}
			m.bumpWorkspaceRev()
			return
		}
		root = root.clone()
		incomingFocus := root.Focused
		var incomingActive string
		if incomingFocus != 0 {
			if g := root.group(incomingFocus); g != nil {
				incomingActive = g.Active
			}
		}
		focus = preserveActiveTabs(root, shown, prevFocus, m.subagentParentID)
		if incomingFocus != 0 && incomingFocus != shown.Focused && root.group(incomingFocus) != nil {
			focus = incomingFocus
			if incomingActive != "" && slices.Contains(root.group(incomingFocus).Tabs, incomingActive) {
				root.group(incomingFocus).Active = incomingActive
			}
		}
		if root.Zoomed != 0 && root.Zoomed != shown.Zoomed && root.group(root.Zoomed) != nil {
			focus = root.Zoomed
		}
		if m.hasOpenTransient(shown) {
			root = m.restoreTransientTabs(root, shown, prevFocus)
			if pg := shown.group(prevFocus); pg != nil && m.isOpenTransient(pg.Active) {
				if tg := root.groupOf(pg.Active); tg != nil {
					tg.Active = pg.Active
					focus = tg.ID
				}
			}
		}
		if sameLayout(root, shown) {
			if bgChanged {
				m.forgetClosedTabs()
				m.attachVisible()
			}
			m.bumpWorkspaceRev()
			return
		}
	} else {
		m.clearTabEases()
		sw := m.spaceWindowForKey(shownKey)
		shownFocus := prevFocus
		if sw != nil {
			shownFocus = signal.Peek(sw.focusGroup)
		}
		if m.hasOpenTransient(shown) {
			cur := m.ws.layouts[shownKey]
			if sameLayout(nonNilLayout(cur), m.keptLayout(shown)) {
				m.ws.layouts[shownKey] = shown
			} else {
				next := m.restoreTransientTabs(cur, shown, shownFocus)
				nextFocus := preserveActiveTabs(next, shown, shownFocus, m.subagentParentID)
				if sw != nil && nextFocus != 0 && nextFocus != shownFocus {
					signal.Set(sw.focusGroup, nextFocus)
				}
				m.ws.layouts[shownKey] = next
			}
		} else if cur := m.ws.layouts[shownKey]; cur != nil {
			next := cur.clone()
			nextFocus := preserveActiveTabs(next, shown, shownFocus, m.subagentParentID)
			if sw != nil && nextFocus != 0 && nextFocus != shownFocus {
				signal.Set(sw.focusGroup, nextFocus)
			}
			m.ws.layouts[shownKey] = next
		}
	}
	// A file with edits not saved stays open, whatever the other node had.
	for _, id := range m.dirtyDocs() {
		if root.groupOf(id) == nil {
			g := root.groups()[0]
			g.insert(id, len(g.Tabs))
		}
	}
	if focus == 0 && m.ws.layoutKey == shownKey && root.group(prevFocus) != nil {
		focus = prevFocus
	}
	m.setLayoutFocus(root, focus)
}

// preserveActiveTabs keeps each pane's active tab from prev in dst whenever
// that tab still exists in dst, so remote workspace syncs that add or switch
// tabs on another node do not steal this window's focused tab. If a pane's
// active tab is gone from dst and parentOf is non-nil, it walks parentOf to
// fall back to the nearest ancestor still present instead of jumping to an
// unrelated remote tab. It returns the pane ID to keep focused (or 0 to fall
// back to the default).
func preserveActiveTabs(dst, prev *layoutNode, prevFocus int, parentOf func(string) string) int {
	if dst == nil || prev == nil {
		return 0
	}
	for _, pg := range prev.groups() {
		if pg.Active == "" {
			continue
		}
		tg := dst.group(pg.ID)
		if tg == nil {
			continue
		}
		if slices.Contains(tg.Tabs, pg.Active) {
			tg.Active = pg.Active
			continue
		}
		if parentOf != nil {
			seen := map[string]bool{pg.Active: true}
			for cur := parentOf(pg.Active); cur != "" && !seen[cur]; cur = parentOf(cur) {
				seen[cur] = true
				if slices.Contains(tg.Tabs, cur) {
					tg.Active = cur
					break
				}
			}
		}
	}
	if prevFocus == 0 {
		return 0
	}
	if pg := prev.group(prevFocus); pg != nil && pg.Active != "" {
		if tg := dst.group(pg.ID); tg != nil && slices.Contains(tg.Tabs, pg.Active) {
			tg.Active = pg.Active
			return tg.ID
		}
		if tg := dst.groupOf(pg.Active); tg != nil {
			tg.Active = pg.Active
			return tg.ID
		}
		if parentOf != nil {
			seen := map[string]bool{pg.Active: true}
			for cur := parentOf(pg.Active); cur != "" && !seen[cur]; cur = parentOf(cur) {
				seen[cur] = true
				if tg := dst.groupOf(cur); tg != nil {
					tg.Active = cur
					return tg.ID
				}
			}
		}
	}
	if dst.group(prevFocus) != nil {
		return prevFocus
	}
	return 0
}

// isOpenTransient reports whether id is an open window-local tab (a new
// session's launch tab, an open diff/plugin/browser tab, or a direct-SSH tab)
// not written down with the workspace.
func (m *model) isOpenTransient(id string) bool {
	switch tabKindOf(id) {
	case tabKindLaunch:
		return m.sessions.peekLaunch(id) != nil
	case tabKindDiff:
		_, open := m.layout.diffInfo(id)
		return open
	case tabKindPlugin:
		_, open := m.layout.pluginTabInfo(id)
		return open
	case tabKindWeb:
		return m.layout.webTab(id) != nil
	case tabKindSession:
		return m.isSSHTab(id)
	}
	return false
}

// hasOpenTransient reports whether root holds any open window-local tab.
func (m *model) hasOpenTransient(root *layoutNode) bool {
	if root == nil {
		return false
	}
	for _, g := range root.groups() {
		if slices.ContainsFunc(g.Tabs, m.isOpenTransient) {
			return true
		}
	}
	return false
}

// nonNilLayout returns root, or a fresh empty layout when root is nil.
func nonNilLayout(root *layoutNode) *layoutNode {
	if root == nil {
		return newLayout()
	}
	return root
}

// keptLayout returns root stripped of transient and direct-SSH tabs and pruned,
// matching what workspaceDocNow writes down for a layout.
func (m *model) keptLayout(root *layoutNode) *layoutNode {
	if root == nil {
		return newLayout()
	}
	c := root.clone()
	c.removeTabs(func(id string) bool { return !m.isKeptTab(id) })
	if c = c.prune(); c == nil {
		return newLayout()
	}
	return c
}

// restoreTransientTabs re-inserts open window-local tabs from prev into a
// copy of dst at their relative positions, keeping active transient tabs
// selected in their pane.
func (m *model) restoreTransientTabs(dst, prev *layoutNode, prevFocus int) *layoutNode {
	if prev == nil || !m.hasOpenTransient(prev) {
		return dst
	}
	out := nonNilLayout(dst).clone()
	for _, pg := range prev.groups() {
		if !slices.ContainsFunc(pg.Tabs, m.isOpenTransient) {
			continue
		}
		tg := out.group(pg.ID)
		if tg == nil {
			for _, id := range pg.Tabs {
				if m.isKeptTab(id) {
					if g := out.groupOf(id); g != nil {
						tg = g
						break
					}
				}
			}
		}
		if tg == nil {
			tg = out.groups()[0]
		}
		for i, id := range pg.Tabs {
			if !m.isOpenTransient(id) || out.groupOf(id) != nil {
				continue
			}
			at := len(tg.Tabs)
			found := false
			for j := i - 1; j >= 0; j-- {
				if k := slices.Index(tg.Tabs, pg.Tabs[j]); k >= 0 {
					at, found = k+1, true
					break
				}
			}
			if !found {
				for j := i + 1; j < len(pg.Tabs); j++ {
					if k := slices.Index(tg.Tabs, pg.Tabs[j]); k >= 0 {
						at = k
						break
					}
				}
			}
			tg.Tabs = slices.Insert(tg.Tabs, at, id)
			if tg.Active == "" {
				tg.Active = id
			}
		}
		if m.isOpenTransient(pg.Active) && (tg.ID == pg.ID || pg.ID == prevFocus) && slices.Contains(tg.Tabs, pg.Active) {
			tg.Active = pg.Active
		}
	}
	return out
}

// sameLayout reports whether two pane trees are the same, as written down.
func sameLayout(a, b *layoutNode) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

// followSections points each space's context at the section it is now:
// the projects another node's workspace brings may have taken a section
// in, as one merged or made there does, its tabs moving with it, or done
// away with it.
func (m *model) followSections() {
	l := signal.Peek(m.Spaces)
	kept := signal.Peek(m.Prefs).Projects
	groups := groupProjects(m.sessions.peekList(), m.sessions.peekNodes(), kept, l.Projects, l.Names)
	for space, ctx := range m.ws.contexts {
		k, ok := contextScope(ctx)
		if !ok {
			continue
		}
		if to := sectionNow(k.Section, groups, l.Projects, kept); to != k.Section {
			m.ws.contexts[space] = ""
			if to != "" {
				m.ws.contexts[space] = projectContext(to)
			}
		}
	}
	// A pick of a section gone lists every agent, and is kept for when its
	// sessions are back.
	m.chrome.moveScopes(func(_ string, k scopeKey) scopeKey {
		k.Section = cmp.Or(sectionNow(k.Section, groups, l.Projects, kept), k.Section)
		return k
	})
}

// sectionNow is the section with ID id as the sidebar has it now: itself,
// while it has it; else the project that holds the folder it was for;
// else "" for none.
func sectionNow(id string, groups []sessionGroup, defs []project, kept []keptProject) string {
	if slices.ContainsFunc(groups, func(g sessionGroup) bool { return g.Key == id }) {
		return id
	}
	key := strings.TrimPrefix(id, freePrefix)
	for _, r := range kept {
		if implicitKey(r.Node, r.Path, r.Remote) != key {
			continue
		}
		if pl := placeKept(defs, r); pl.At >= 0 {
			return defs[pl.At].ID
		}
	}
	return ""
}

// workspaceSyncs is whether the node shares its workspace, as its
// configuration says, or, saying nothing, as the window's own setting
// from before did.
func workspaceSyncs(cfg *config.Config) bool {
	dir, err := config.Dir()
	if err != nil {
		return true
	}
	return cfg.Workspace.Syncs(dir)
}

// setWorkspaceSync has the node share its workspace or not: config.json
// says so, which the daemon follows as it changes. The window gives its
// daemon its edits and takes its workspace either way. The switch shows
// the change at once; the file is written on the persister.
func (m *model) setWorkspaceSync(on bool) {
	signal.Set(m.settings.WorkspaceSync, on)
	m.editConfig("workspace", func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.Workspace.Sync = &on
		doc.MarkSection("workspace")
		return config.MergeReport{}, nil
	}, takeWorkspaceSection, nil)
}

// setPluginSync toggles peer-to-peer plugin config sync in config.json.
func (m *model) setPluginSync(on bool) {
	signal.Set(m.settings.PluginSync, on)
	m.editConfig("workspace", func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.Workspace.SyncPlugins = &on
		doc.MarkSection("workspace")
		return config.MergeReport{}, nil
	}, takeWorkspaceSection, nil)
}

// setAgentSync toggles peer-to-peer agent config sync in config.json.
func (m *model) setAgentSync(on bool) {
	signal.Set(m.settings.AgentSync, on)
	m.editConfig("workspace", func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.Workspace.SyncAgents = &on
		doc.MarkSection("workspace")
		return config.MergeReport{}, nil
	}, takeWorkspaceSection, nil)
}

// setProjectDirs persists this node's default project storage locations in
// config.json by 3-way merging dirs against m.cfg.ProjectDirs and disk.
func (m *model) setProjectDirs(dirs []string) {
	baseDirs := slices.Clone(m.cfg.ProjectDirs)
	dirs = slices.Clone(dirs)
	m.editConfig("project_dirs", func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		doc.Config.ProjectDirs = config.MergeProjectDirs(baseDirs, dirs, doc.Config.ProjectDirs, &rep)
		doc.MarkSection("project_dirs")
		return rep, nil
	}, takeProjectDirs, nil)
}

// addProjectDir adds dir to this node's project locations, reporting
// whether there was one to add; the file is written on the persister.
func (m *model) addProjectDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	m.editConfig("project_dirs", func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.ProjectDirs = config.NormalizeProjectDirs(append(slices.Clone(doc.Config.ProjectDirs), dir))
		doc.MarkSection("project_dirs")
		return config.MergeReport{}, nil
	}, takeProjectDirs, nil)
	return true
}

func (m *model) setDefaultProjectDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	m.editConfig("project_dirs", func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		cur := config.NormalizeProjectDirs(doc.Config.ProjectDirs)
		targetKey := expandCleanPath(dir)
		idx := slices.IndexFunc(cur, func(p string) bool { return expandCleanPath(p) == targetKey })
		if idx >= 0 {
			chosen := cur[idx]
			cur = append([]string{chosen}, slices.Delete(cur, idx, idx+1)...)
		} else {
			cur = config.NormalizeProjectDirs(append([]string{dir}, cur...))
			rep.Revived = append(rep.Revived, "project_dirs."+dir)
		}
		doc.Config.ProjectDirs = cur
		doc.MarkSection("project_dirs")
		return rep, nil
	}, takeProjectDirs, nil)
}

func (m *model) removeProjectDir(dir string) {
	targetKey := expandCleanPath(dir)
	m.editConfig("project_dirs", func(doc *config.Document) (config.MergeReport, error) {
		cur := slices.DeleteFunc(config.NormalizeProjectDirs(doc.Config.ProjectDirs), func(p string) bool {
			return expandCleanPath(p) == targetKey
		})
		doc.Config.ProjectDirs = cur
		doc.MarkSection("project_dirs")
		return config.MergeReport{}, nil
	}, takeProjectDirs, nil)
}

// reloadSyncedConfig reloads config.json after the daemon applies peer-synced
// agents, MCP servers, skills, instructions, or prompt templates, rebasing any
// unsaved local edits in Settings onto the new base.
func (m *model) reloadSyncedConfig() {
	m.rebaseFromDisk()
	m.invalidateInstructions(false)
}
