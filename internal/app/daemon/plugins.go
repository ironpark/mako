package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/instructions"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/sys/testhooks"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// The node's plugins run here (internal/plugin), each a folder of
// plugins/ beside config.json; what each keeps on this node, and what the
// user allowed them, is in plugin-data/. A node's front-ends list them and
// act on them; a peer may not: what a plugin is allowed is the user's to
// say on the node it runs on. The blocks plugins and agents draw are
// served to a node let in as well (watch_block, block_event,
// list_agent_blocks, revision 30), routed by node_id: a node let in starts
// sessions there already, which run any program, so seeing a block and
// tapping it gives it nothing it lacked. A phone shows the blocks of the
// computer it shows so.

var errPluginPeer = errors.New("a node's plugins are its own front-ends' alone")

// blockSource serves the blocks of a namespace to the front-ends: a
// plugin's, plugin:<id>/<block>, or an agent's, agent:<session>/<id>. Both
// are trees of one vocabulary (internal/uiblock), sent whole and then as
// patches; the window draws them alike, framed with where they come from.
type blockSource interface {
	Watch(ctx context.Context, name, scope, locale string, view plugin.View, send func(*protocol.BlockUpdate) error) error
	Event(ctx context.Context, ev *protocol.BlockEvent) (*protocol.PluginDone, error)
}

// pluginBlocks adapts *plugin.Manager to blockSource, forwarding the watch
// request's canonical scope key, locale, and view to WatchScopedView.
type pluginBlocks struct{ m *plugin.Manager }

func (p pluginBlocks) Watch(ctx context.Context, name, scope, locale string, view plugin.View, send func(*protocol.BlockUpdate) error) error {
	return p.m.WatchScopedView(ctx, name, scope, locale, view, send)
}

func (p pluginBlocks) Event(ctx context.Context, ev *protocol.BlockEvent) (*protocol.PluginDone, error) {
	return p.m.Event(ctx, ev)
}

// agentBlocks makes the agents' blocks a blockSource: an event goes to
// the agent as a message. Agent blocks are already session-addressed by name
// so scope, locale, and view are safely ignored.
type agentBlocks struct{ d *Daemon }

func (a agentBlocks) Watch(ctx context.Context, name, _, _ string, _ plugin.View, send func(*protocol.BlockUpdate) error) error {
	return a.d.agentUI.Watch(ctx, name, send)
}

func (a agentBlocks) Event(_ context.Context, ev *protocol.BlockEvent) (*protocol.PluginDone, error) {
	return a.d.agentUIEvent(ev)
}

// blockSource is the source of the block of the name.
func (d *Daemon) blockSource(name string) (blockSource, error) {
	switch {
	case strings.HasPrefix(name, "plugin:") && d.plugins != nil:
		return pluginBlocks{d.plugins}, nil
	case strings.HasPrefix(name, "agent:"):
		return agentBlocks{d}, nil
	case strings.HasPrefix(name, "plugin:"):
		return nil, &protocol.CodedError{Code: protocol.CodeNoPlugin, Message: "this node runs no plugins"}
	}
	return nil, fmt.Errorf("%q is no plugin's or agent's block", name)
}

// configurePlugins creates the manager before any restored session can
// report a lifecycle event. Plugin execution starts after core recovery.
func (d *Daemon) configurePlugins(dir string) {
	d.pluginsDir = filepath.Join(dir, "plugins")
	pluginDataDir := filepath.Join(dir, "plugin-data")
	metaprompt.SetCacheDir(d.jsCacheDir())
	instructions.SetCacheDir(d.jsCacheDir())
	d.store = newPluginStore(pluginDataDir, d.log)
	// Plugins' secrets go in the system's keychain; a node without one
	// keeps them in a file of each plugin's, and says so.
	kc, why := keychain.System()
	note := ""
	if why != nil {
		note = why.Error()
		d.log.Info("plugins' secrets are kept in files: no keychain", "why", note)
	}
	d.initDecisionStore(dir, kc, note)
	d.plugins = plugin.New(plugin.Config{
		Keychain:          kc,
		KeychainNote:      note,
		Dir:               d.pluginsDir,
		DataDir:           filepath.Join(dir, "plugin-data"),
		Log:               d.log,
		Sessions:          func() []*protocol.SessionInfo { return d.listSessionsForCaller(true) },
		Nodes:             d.nodesForPeer,
		MeshSessions:      d.pluginMeshSessions,
		Transcript:        d.pluginTranscript,
		Projects:          d.pluginProjects,
		ResolveScope:      d.resolvePluginScope,
		Agents:            pluginAgents{d},
		Decisions:         pluginDecisions{d},
		Asks:              pluginAsks{d},
		Layout:            pluginLayout{d},
		Git:               d.pluginGitHost(),
		Forge:             d.pluginForgeHost(),
		Bundled:           builtin.FS,
		BundledDev:        os.Getenv("MAKO_DEV_BUNDLED_PLUGINS"),
		NodeID:            d.config().NodeID,
		SyncChanged:       func() { d.pokeStatus() },
		ConfigSyncChanged: func() { d.onPluginConfigLocalChange() },
		Changed: func() {
			d.configSyncWG.Go(func() { d.applyPendingPluginSettings() })
			d.changes.firePlugins()
			d.syncProjectAgents()
		},
		Installs: d.store,
		NetTest:  testhooks.NetTest(),
	})
	d.store.Attach(d.plugins)
}

func (d *Daemon) startPlugins(ctx context.Context, dir string) (done <-chan struct{}) {
	if d.plugins == nil {
		d.configurePlugins(dir)
	}
	// What a daemon stopped midway through an install left is settled
	// before the folder is first read.
	d.store.Reconcile()
	ch := make(chan struct{})
	d.projectAgents.messages.added = d.pluginMessage
	go func() {
		defer close(ch)
		var wg sync.WaitGroup
		wg.Go(func() { d.store.Run(ctx) })
		d.plugins.Run(ctx)
		wg.Wait()
	}()
	return ch
}

// pluginMeshSessions lists peer-visible sessions on this node and reachable
// trusted peers, deduplicated by session ID with local entries taking
// precedence. Direct-SSH sessions are unconditionally excluded.
func (d *Daemon) pluginMeshSessions() []*protocol.SessionInfo {
	out := d.listSessionsForCaller(true)
	seen := make(map[string]struct{}, len(out))
	for _, s := range out {
		seen[s.GetId()] = struct{}{}
	}
	for _, s := range d.meshSessions(d.routing()) {
		if !d.peerVisibleSessionInfo(s) {
			continue
		}
		if _, ok := seen[s.GetId()]; ok {
			continue
		}
		seen[s.GetId()] = struct{}{}
		out = append(out, s)
	}
	return out
}

// pluginDir is where a plugin in development is written: a folder of
// the daemon's, made if need be, so that an agent can write one into it.
func (d *Daemon) pluginDir() string {
	if d.pluginsDir == "" {
		return ""
	}
	_ = os.MkdirAll(d.pluginsDir, 0o755)
	return d.pluginsDir
}

// blockCatalog is every block a layout document may place on this node:
// the window's own and the plugins'.
func (d *Daemon) blockCatalog() layoutdoc.Catalog { return catalog{d} }

type catalog struct{ d *Daemon }

func (c catalog) BlockProps(name string) (map[string]any, bool) {
	if props, ok := layoutdoc.BuiltinCatalog().BlockProps(name); ok {
		return props, true
	}
	if props, ok := c.d.agentUI.BlockProps(name); ok {
		return props, true
	}
	if c.d.plugins != nil {
		return c.d.plugins.BlockProps(name)
	}
	return nil, false
}

// blocks is the catalog as list_blocks gives it.
func (d *Daemon) blocks() []layoutdoc.Block {
	out := layoutdoc.Builtin()
	if d.plugins != nil {
		out = append(out, d.plugins.Blocks()...)
	}
	return out
}

func (d *Daemon) handleListPlugins(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer || d.plugins == nil {
		return errPluginPeer
	}
	store, note := d.plugins.SecretStore()
	return stream.Send(protocol.TypePlugins, env.GetId(), &protocol.Plugins{Plugins: d.plugins.List(), Secrets: store, SecretsNote: note})
}

func (d *Daemon) handleInspectPlugin(stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer || d.plugins == nil {
		return errPluginPeer
	}
	req, err := protocol.Body[*protocol.InspectPluginRequest](env)
	if err != nil {
		return err
	}
	inspection, err := d.plugins.Inspect(req.GetPluginId())
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypePluginInspection, env.GetId(), inspection)
}

func (d *Daemon) handlePluginAction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer || d.plugins == nil {
		return errPluginPeer
	}
	req, err := protocol.Body[*protocol.PluginAction](env)
	if err != nil {
		return err
	}
	done, err := d.plugins.Act(ctx, req)
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypePluginDone, env.GetId(), done)
}

// denyPeerBlockTarget rejects peer-originated WatchBlock and BlockEvent
// requests that target any node-local SSH host ("ssh:<id>"), any folder scope
// referencing an SSH host, any session scope referencing a direct-SSH session,
// or any agent UI block belonging to a direct-SSH session.
func (d *Daemon) denyPeerBlockTarget(ctx context.Context, nodeID, block, scope string) error {
	if !isFromPeer(ctx) {
		return nil
	}
	if err := d.denyPeerSSHTarget(ctx, nodeID, ""); err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(block), "agent:") && d.hidesAgentBlock(ctx, agentBlockSession(block)) {
		return errPeerSSHHostDenied
	}
	trimmedScope := strings.TrimSpace(scope)
	if trimmedScope == "" {
		return nil
	}
	kind, rest, ok := strings.Cut(trimmedScope, ":")
	if !ok {
		return nil
	}
	switch kind {
	case protocol.ScopeSession:
		return d.denyPeerSSHTarget(ctx, "", rest)
	case protocol.ScopeFolder:
		if scopeNode, _, parsed := protocol.ParseFolderScope(trimmedScope); parsed {
			return d.denyPeerSSHTarget(ctx, scopeNode, "")
		}
		// Defense-in-depth for unparsed or non-canonical folder:ssh:... forms.
		nodePart, _, _ := strings.Cut(rest, "/")
		if err := d.denyPeerSSHTarget(ctx, nodePart, ""); err != nil {
			return err
		}
		return d.denyPeerSSHTarget(ctx, rest, "")
	}
	return nil
}

// handleBlockEvent gives the block's source the user's action on a node
// of its tree, on the node the block is on.
func (d *Daemon) handleBlockEvent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer || peerOf(ctx) != "" || hopsOf(ctx) > 0 {
		ctx = plugin.WithPeerOrigin(ctx)
	}
	return serve(d, ctx, stream, env, protocol.TypePluginDone, func(req *protocol.BlockEvent) (*protocol.PluginDone, error) {
		if err := d.denyPeerBlockTarget(ctx, req.GetNodeId(), req.GetBlock(), req.GetScope()); err != nil {
			return nil, err
		}
		src, err := d.blockSource(req.GetBlock())
		if err != nil {
			return nil, err
		}
		return src.Event(ctx, req)
	})
}

// handleWatchBlock streams a block's tree until the front-end hangs up: a
// block of this node's, or, relayed, of the node the request names.
func (d *Daemon) handleWatchBlock(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) (err error) {
	if fromPeer {
		ctx = withFromPeer(ctx)
		ctx = plugin.WithPeerOrigin(ctx)
	}
	req, err := protocol.Body[*protocol.WatchBlock](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerBlockTarget(ctx, req.GetNodeId(), req.GetBlock(), req.GetScope()); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) {
		return d.relayToPeer(ctx, protocol.TypeWatchBlock, req, stream)
	}
	src, err := d.blockSource(req.GetBlock())
	if err != nil {
		return err
	}
	parentCtx := ctx
	ctx, cancel := context.WithCancel(parentCtx)
	h := watchStreamHangup(stream, cancel)
	defer func() {
		cancel()
		err = h.finish(parentCtx, env.GetId(), err)
	}()
	err = src.Watch(ctx, req.GetBlock(), req.GetScope(), req.GetLocale(), plugin.View{
		Standalone: req.GetStandalone(),
		Instance:   req.GetInstance(),
		Params:     req.GetParams(),
	}, func(u *protocol.BlockUpdate) error {
		return stream.Send(protocol.TypeBlockUpdate, env.GetId(), u)
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// resolvePluginScope enriches a canonical plugin scope key ("space:<id>",
// "project:<id>", "session:<id>") with metadata from the daemon's workspace
// state, projects, and sessions.
func (d *Daemon) resolvePluginScope(scopeKey string) plugin.ScopeContext {
	if scopeKey == "" {
		return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
	}
	kind, id, ok := strings.Cut(scopeKey, ":")
	if !ok || id == "" {
		return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
	}
	st := d.workspace.get(false).GetState()
	switch kind {
	case protocol.ScopeSpace:
		sc := plugin.ScopeContext{
			Scope:    protocol.ScopeSpace,
			ScopeKey: scopeKey,
			SpaceID:  id,
			Roots:    []string{},
		}
		for _, sp := range workspace.Spaces(st) {
			if sp.GetId() == id {
				sc.SpaceName = sp.GetName().GetValue()
				break
			}
		}
		return sc
	case protocol.ScopeProject:
		sc := plugin.ScopeContext{
			Scope:     protocol.ScopeProject,
			ScopeKey:  scopeKey,
			ProjectID: id,
			Roots:     []string{},
		}
		name, roots := d.projectMeta(st, id)
		sc.ProjectName = name
		if len(roots) > 0 {
			sc.Roots = roots
		}
		sc.SpaceID, sc.SpaceName = d.spaceForProject(st, id)
		return sc
	case protocol.ScopeSession:
		if !d.peerVisibleLocalSession(id) {
			return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
		}
		var info *protocol.SessionInfo
		if d.sessions != nil {
			if s, ok := d.sessions.get(id); ok {
				info = s.Info()
			}
		}
		if info == nil {
			if synth, ok := d.storeSessions().Info(id, nil); ok {
				info = synth
			}
		}
		if !d.peerVisibleSessionInfo(info) {
			return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
		}
		return d.sessionScopeContext(id, info)
	case protocol.ScopeFolder:
		node, folder, ok := protocol.ParseFolderScope(scopeKey)
		if !ok {
			return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
		}
		sc := plugin.ScopeContext{
			Scope:    protocol.ScopeFolder,
			ScopeKey: scopeKey,
			Node:     node,
			Folder:   folder,
			Roots:    []string{folder},
		}
		d.enrichFolderScope(&sc, st, node, folder)
		return sc
	default:
		return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
	}
}

// enrichFolderScope fills ProjectID, ProjectName, SpaceID, SpaceName, and
// SessionID on a folder-scoped ScopeContext when the folder belongs to a known
// project location or hosts a live/saved session on node.
func (d *Daemon) enrichFolderScope(sc *plugin.ScopeContext, st *protocol.WorkspaceState, node, folder string) {
	local := d.isLocalGitNode(node)
	nodeID := d.canonicalGitNode(node)
	defer func() { sc.Folders = d.projectFolders(st, sc.ProjectID, nodeID, local) }()

	var sessionRepo string
	if local {
		for _, info := range d.localSessionSnapshots() {
			if !d.peerVisibleSessionInfo(info) {
				continue
			}
			if sameLocalPath(info.GetProject(), folder) ||
				(info.GetWorktree() != nil && sameLocalPath(info.GetWorktree().GetPath(), folder)) {
				hasCP := d.turns.hasCheckpoint(info.GetId())
				sc.Sessions = append(sc.Sessions, plugin.FolderSession{
					ID:            info.GetId(),
					Name:          cmp.Or(info.GetName(), info.GetAgent()),
					Agent:         info.GetAgent(),
					Status:        info.GetStatus(),
					HasCheckpoint: hasCP,
				})
				if sc.SessionID == "" {
					sc.SessionID = info.GetId()
					sessionRepo = cmp.Or(info.GetWorktree().GetRepo(), info.GetRepo())
				} else if hasCP && !d.turns.hasCheckpoint(sc.SessionID) {
					sc.SessionID = info.GetId()
				}
			}
		}
		proj, _ := d.projectFor(folder, sessionRepo)
		if proj == nil && st != nil && nodeID != "" {
			var tmp projectStore
			tmp.resolveLocked(workspace.Scopes(st, nodeID))
			r := sessionRepo
			if r == "" {
				r = d.heads.of(folder).repo
			}
			if r != "" {
				r = cleanPath(r)
			}
			proj, _ = tmp.projectOf(cleanPath(folder), r)
		}
		if proj != nil {
			sc.ProjectID = proj.GetId()
			name, _ := d.projectMeta(st, proj.GetId())
			sc.ProjectName = cmp.Or(proj.GetName(), name)
		}
		h := d.heads.of(folder)
		sc.SpaceID, sc.SpaceName = d.spaceForFolder(st, &protocol.SessionInfo{
			NodeId: nodeID, Project: folder, Repo: cmp.Or(sessionRepo, h.repo), Remote: h.remote, Owner: h.owner,
		})
		return
	}

	at := &protocol.SessionInfo{NodeId: nodeID, Project: folder} // the folder, as a session in it says
	for _, info := range d.meshSessions(d.routing()) {
		if !d.peerVisibleSessionInfo(info) || info.GetNodeId() != nodeID {
			continue
		}
		if sameRemotePath(info.GetProject(), folder) ||
			(info.GetWorktree() != nil && sameRemotePath(info.GetWorktree().GetPath(), folder)) {
			sc.Sessions = append(sc.Sessions, plugin.FolderSession{
				ID:     info.GetId(),
				Name:   cmp.Or(info.GetName(), info.GetAgent()),
				Agent:  info.GetAgent(),
				Status: info.GetStatus(),
			})
			if sc.SessionID == "" {
				sc.SessionID = info.GetId()
				sessionRepo = cmp.Or(info.GetWorktree().GetRepo(), info.GetRepo())
				at.Repo, at.Remote, at.Owner = sessionRepo, info.GetRemote(), info.GetOwner()
			}
		}
	}
	if st == nil || nodeID == "" {
		return
	}
	var best *protocol.ProjectScope
	depth := -1
	for _, p := range workspace.Scopes(st, nodeID) {
		for _, loc := range p.GetPaths() {
			if pathscope.Covers(loc, folder, sessionRepo) && len(loc) > depth {
				best, depth = p, len(loc)
			}
		}
	}
	if best != nil {
		sc.ProjectID = best.GetId()
		name, _ := d.projectMeta(st, best.GetId())
		sc.ProjectName = cmp.Or(best.GetName(), name)
	}
	sc.SpaceID, sc.SpaceName = d.spaceForFolder(st, at)
}

// projectFolders are the folders of project id on node, in its order, when
// it has several: on this node, its own paths if the workspace has none
// there.
func (d *Daemon) projectFolders(st *protocol.WorkspaceState, id, node string, local bool) []string {
	if id == "" {
		return nil
	}
	var out []string
	if st != nil && node != "" {
		for _, p := range workspace.Scopes(st, node) {
			if p.GetId() == id {
				out = slices.Clone(p.GetPaths())
				break
			}
		}
	}
	if len(out) == 0 && local {
		_, out = d.projectMeta(st, id)
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// sessionScopeContext derives a strict ScopeContext for a session from its
// SessionInfo, matching project roots and owning space.
func (d *Daemon) sessionScopeContext(sessionID string, info *protocol.SessionInfo) plugin.ScopeContext {
	sc := plugin.ScopeContext{
		Scope:     protocol.ScopeSession,
		ScopeKey:  protocol.ScopeSession + ":" + sessionID,
		SessionID: sessionID,
		Roots:     []string{},
	}
	if info == nil || info.GetProject() == "" {
		return sc
	}
	st := d.workspace.get(false).GetState()
	// A session nothing places is listed in the default space, but has no
	// claim to what that space's plugins hold.
	if id, name, why := d.spaceForSession(st, info); why != workspace.ByDefault {
		sc.SpaceID, sc.SpaceName = id, name
	}
	repo := cmp.Or(info.GetWorktree().GetRepo(), info.GetRepo())
	proj, _ := d.projectFor(info.GetProject(), repo)
	nodeID := d.config().NodeID
	if proj == nil && st != nil && nodeID != "" {
		var tmp projectStore
		tmp.resolveLocked(workspace.Scopes(st, nodeID))
		r := repo
		if r == "" {
			r = d.heads.of(info.GetProject()).repo
		}
		if r != "" {
			r = cleanPath(r)
		}
		proj, _ = tmp.projectOf(cleanPath(info.GetProject()), r)
	}
	if proj != nil {
		sc.ProjectID = proj.GetId()
		name, roots := d.projectMeta(st, proj.GetId())
		sc.ProjectName = cmp.Or(proj.GetName(), name)
		if len(proj.GetPaths()) > 0 {
			sc.Roots = slices.Clone(proj.GetPaths())
		} else if len(roots) > 0 {
			sc.Roots = roots
		}
		return sc
	}
	sc.Roots = []string{info.GetProject()}
	return sc
}

// projectMeta looks up a project's display name and local roots from the
// daemon's project store, falling back to workspace state when needed.
func (d *Daemon) projectMeta(st *protocol.WorkspaceState, projectID string) (name string, roots []string) {
	for _, p := range d.projects.get() {
		if p.GetId() == projectID {
			name = p.GetName()
			roots = slices.Clone(p.GetPaths())
			break
		}
	}
	if st != nil {
		for _, wp := range workspace.Projects(st) {
			if wp.GetId() == projectID {
				if name == "" {
					name = wp.GetName().GetValue()
				}
				if nodeID := d.config().NodeID; len(roots) == 0 && nodeID != "" {
					for _, r := range workspace.Roots(wp) {
						for _, key := range workspace.Members(r.GetLocations()) {
							if n, path, ok := workspace.SplitLocation(key); ok && n == nodeID && path != "" && !slices.Contains(roots, path) {
								roots = append(roots, path)
							}
						}
					}
				}
				break
			}
		}
	}
	return name, roots
}

// spaceForSession returns the ID and name of the space that lists session
// info in the sidebar, and why: the one it was started in or moved to,
// whichever its project is in, else its project's, else the default. ID and
// name are "" when there are no spaces.
func (d *Daemon) spaceForSession(st *protocol.WorkspaceState, info *protocol.SessionInfo) (spaceID, spaceName string, why workspace.Reason) {
	if st == nil || info == nil {
		return "", "", workspace.ByDefault
	}
	places := workspace.PlacementOf(st)
	if len(places.Spaces) == 0 {
		return "", "", workspace.ByDefault
	}
	info = d.enrichSessionForPlacement(info)
	if i, ok := d.keptSpaceForSession(places, places.Kept(), info); ok {
		sp := st.GetSpaces()[places.Spaces[i].ID]
		return sp.GetId(), sp.GetName().GetValue(), workspace.ByKeeping
	}
	projs := workspace.Projects(st)
	sec := workspace.SessionSection(projs, info)
	sp, why := d.resolveSectionSpace(st, places, projs, sec, info.GetOwner())
	return sp.GetId(), sp.GetName().GetValue(), why
}

// enrichSessionForPlacement fills info's git head metadata (repo/remote/owner)
// and local parent link in O(1) without scanning every saved session.
func (d *Daemon) enrichSessionForPlacement(info *protocol.SessionInfo) *protocol.SessionInfo {
	if info == nil {
		return nil
	}
	cp := proto.Clone(info).(*protocol.SessionInfo)
	if id := cp.GetId(); id != "" {
		if rec, ok := d.storeSessions().Get(id); ok && rec != nil {
			rec.Def.Lead(cp)
		} else if rp, ok := d.storeSessions().RunPersist(id); ok {
			rp.Launch.Lead(cp)
		}
	}
	d.withHead(cp)
	return cp
}

// keptSpaceForSession resolves a session's ByKeeping space in O(depth) for
// local ancestry, falling back to allSessions only when an ancestor link
// crosses to a remote node.
func (d *Daemon) keptSpaceForSession(places workspace.Placement, kept workspace.KeptSessions, info *protocol.SessionInfo) (int, bool) {
	if len(kept) == 0 {
		return -1, false
	}
	if i, ok := kept[workspace.KeyOf(info)]; ok {
		return i, true
	}
	localNode := d.config().NodeID
	if info.GetNodeId() != "" && info.GetNodeId() != localNode && info.GetParentSessionId() == "" {
		return kept.Space(workspace.KeyOf(info), workspace.ParentsOf(d.allSessions()))
	}
	seen := map[string]bool{workspace.KeyOf(info): true}
	curNode, curParent := cmp.Or(info.GetParentNodeId(), info.GetNodeId()), info.GetParentSessionId()
	for curParent != "" {
		key := workspace.SessionKey(curNode, curParent)
		if seen[key] {
			return -1, false
		}
		seen[key] = true
		if i, ok := kept[key]; ok {
			return i, true
		}
		if curNode != "" && curNode != localNode {
			return kept.Space(workspace.KeyOf(info), workspace.ParentsOf(d.allSessions()))
		}
		if rec, ok := d.storeSessions().Get(curParent); ok && rec != nil {
			curNode, curParent = cmp.Or(rec.Def.ParentNodeID, localNode), rec.Def.ParentID
		} else if rp, ok := d.storeSessions().RunPersist(curParent); ok {
			curNode, curParent = cmp.Or(rp.Launch.ParentNodeID, localNode), rp.Launch.ParentID
		} else {
			return -1, false
		}
	}
	return -1, false
}

// resolveSectionSpace places sec in its space without scanning saved sessions
// whenever explicit project placement, absence of owner rules, or project root
// + caller owner metadata already determines the winning space.
func (d *Daemon) resolveSectionSpace(st *protocol.WorkspaceState, places workspace.Placement, projs []*protocol.ProjectEntry, sec, owner string) (*protocol.SpaceEntry, workspace.Reason) {
	if len(places.Spaces) == 0 {
		return nil, workspace.ByDefault
	}
	if i, why := places.Section(sec, nil); why == workspace.ByProject {
		return st.GetSpaces()[places.Spaces[i].ID], workspace.ByProject
	}
	if !places.HasOwnerRuleBefore(len(places.Spaces), sec) {
		return st.GetSpaces()[places.Spaces[places.Fallback()].ID], workspace.ByDefault
	}
	known := workspace.ProjectSectionOwners(projs, sec, owner)
	if i, why := places.Section(sec, known); why == workspace.ByOwner && !places.HasOwnerRuleBefore(i, sec) {
		return st.GetSpaces()[places.Spaces[i].ID], workspace.ByOwner
	}
	return workspace.SpaceOfSection(st, d.allSessions(), sec, owner)
}

// allSessions are this node's sessions and those of the nodes it reaches,
// which are what places a session or section: a session's parents may be on
// any of them.
func (d *Daemon) allSessions() []*protocol.SessionInfo {
	return append(d.listSessions(), d.meshSessions(d.routing())...)
}

// spaceForProject returns the ID and name of the space project projectID is
// placed in, by where it was moved or its owners, as spaceForSession does:
// "" when it is in the default one only because nothing places it.
func (d *Daemon) spaceForProject(st *protocol.WorkspaceState, projectID string) (spaceID, spaceName string) {
	return d.spaceForSection(st, projectID, "")
}

// spaceForFolder is spaceForProject for the section of the folder that at
// says, as a session in it would: its project's, or its own.
func (d *Daemon) spaceForFolder(st *protocol.WorkspaceState, at *protocol.SessionInfo) (spaceID, spaceName string) {
	return d.spaceForSection(st, workspace.SessionSection(workspace.Projects(st), at), at.GetOwner())
}

func (d *Daemon) spaceForSection(st *protocol.WorkspaceState, sec, owner string) (spaceID, spaceName string) {
	if st == nil || sec == "" {
		return "", ""
	}
	places := workspace.PlacementOf(st)
	if len(places.Spaces) == 0 {
		return "", ""
	}
	sp, why := d.resolveSectionSpace(st, places, workspace.Projects(st), sec, owner)
	if why == workspace.ByDefault {
		return "", ""
	}
	return sp.GetId(), sp.GetName().GetValue()
}
