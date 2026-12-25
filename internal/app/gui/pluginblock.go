package gui

import (
	"cmp"
	"context"
	"fmt"
	"image/color"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// activeBlockTrees tracks the last full UiNode tree rendered for each live
// (model, block, scope, instance) stream so GUI tests can inspect rendered
// plugin trees without modifying model.go. Entries are cleared when the
// block's Effect ends.
type blockTreeKey struct {
	model    *model
	block    string
	scope    string
	instance string
}

type blockTreeEntry struct {
	tree *protocol.UiNode
	gen  uint64
}

var (
	activeBlockTreesMu sync.RWMutex
	activeBlockTrees   = map[blockTreeKey]blockTreeEntry{}
	blockTreeGen       atomic.Uint64
	// watchBlockFunc overrides Client.WatchBlockView in unit tests when non-nil.
	watchBlockFunc func(ctx context.Context, block, scope, locale string, standalone bool, fn func(*protocol.BlockUpdate)) error
	// watchBlockRequestFunc overrides Client.WatchBlockRequest in unit tests when non-nil.
	watchBlockRequestFunc func(ctx context.Context, req *protocol.WatchBlock, fn func(*protocol.BlockUpdate)) error
)

func recordBlockTree(m *model, block, scope string, tree *protocol.UiNode, gen uint64) {
	recordBlockTreeInstance(m, block, scope, "", tree, gen)
}

func recordBlockTreeInstance(m *model, block, scope, instance string, tree *protocol.UiNode, gen uint64) {
	if m == nil || block == "" {
		return
	}
	activeBlockTreesMu.Lock()
	defer activeBlockTreesMu.Unlock()
	k := blockTreeKey{model: m, block: block, scope: scope, instance: instance}
	if tree == nil {
		if cur, ok := activeBlockTrees[k]; ok && (gen == 0 || cur.gen == gen) {
			delete(activeBlockTrees, k)
		}
		return
	}
	if cur, ok := activeBlockTrees[k]; ok && gen != 0 && cur.gen > gen {
		return
	}
	activeBlockTrees[k] = blockTreeEntry{tree: tree, gen: gen}
}

func clearBlockTree(m *model, block, scope string, gen uint64) {
	clearBlockTreeInstance(m, block, scope, "", gen)
}

func clearBlockTreeInstance(m *model, block, scope, instance string, gen uint64) {
	if m == nil || block == "" {
		return
	}
	activeBlockTreesMu.Lock()
	k := blockTreeKey{model: m, block: block, scope: scope, instance: instance}
	if cur, ok := activeBlockTrees[k]; ok && (gen == 0 || cur.gen == gen) {
		delete(activeBlockTrees, k)
	}
	activeBlockTreesMu.Unlock()
}

// blockTreeFor returns the latest full UiNode tree rendered for block in this
// model. If an explicit non-empty scope is given, it matches that canonical
// scope key; otherwise it returns the active tree for block under any scope.
func (m *model) blockTreeFor(name string, scope ...string) *protocol.UiNode {
	if m == nil || name == "" {
		return nil
	}
	activeBlockTreesMu.RLock()
	defer activeBlockTreesMu.RUnlock()
	if len(scope) > 0 && scope[0] != "" {
		if e, ok := activeBlockTrees[blockTreeKey{model: m, block: name, scope: scope[0]}]; ok && e.tree != nil {
			return e.tree
		}
		for k, e := range activeBlockTrees {
			if k.model == m && k.block == name && k.scope == scope[0] && e.tree != nil {
				return e.tree
			}
		}
		return nil
	}
	if e, ok := activeBlockTrees[blockTreeKey{model: m, block: name, scope: ""}]; ok && e.tree != nil {
		return e.tree
	}
	for k, e := range activeBlockTrees {
		if k.model == m && k.block == name && e.tree != nil {
			return e.tree
		}
	}
	return nil
}

type blockCacheKey struct {
	block    string
	scope    string
	instance string
}

// blockCacheCap bounds the idle entries m.plugins.blockCache keeps. Entries a
// live view has pinned are never evicted, so the cache holds at most this
// many entries plus the ones on screen.
const blockCacheCap = 64

// cachedBlockState is what a (block, scope, instance) keeps across remounts
// and scope switches: its last feed and its own form. Each entry owns a
// distinct form; a view switching scope swaps to the other entry's form by
// reference, so no two scopes ever share fields, locals or widget state.
type cachedBlockState struct {
	feed blockFeed
	form *blockview.Form
	key  blockCacheKey
	// pins counts the live views drawing this entry's form. A pinned entry
	// is never evicted; dropping it forgets its feed at once and removes it
	// when the last pin is released.
	pins int
	// dropped marks a pinned entry to remove on its last release.
	dropped bool
	// used is the entry's least-recently-used stamp.
	used uint64
}

// blockCacheClock stamps cache entries in use order across all models.
var blockCacheClock atomic.Uint64

func (c *cachedBlockState) touch() { c.used = blockCacheClock.Add(1) }

func (m *model) cachedBlock(name, scope string) *cachedBlockState {
	return m.cachedBlockInstance(name, scope, "")
}

func (m *model) cachedBlockInstance(name, scope, instance string) *cachedBlockState {
	if m == nil || m.plugins == nil || name == "" {
		return nil
	}
	c := m.plugins.blockCache[blockCacheKey{block: name, scope: scope, instance: instance}]
	if c != nil {
		c.touch()
	}
	return c
}

func (m *model) saveCachedBlock(name, scope string, feed blockFeed, form *blockview.Form) {
	m.saveCachedBlockInstance(name, scope, "", feed, form)
}

// saveCachedBlockInstance records feed and form for (name, scope, instance),
// evicting the least recently used idle entries beyond blockCacheCap.
func (m *model) saveCachedBlockInstance(name, scope, instance string, feed blockFeed, form *blockview.Form) {
	if m == nil || m.plugins == nil || name == "" {
		return
	}
	k := blockCacheKey{block: name, scope: scope, instance: instance}
	if c := m.plugins.blockCache[k]; c != nil {
		c.feed = feed
		c.dropped = false
		c.touch()
		if c.form != form {
			old := c.form
			c.form = form
			m.closeUnownedBlockForm(old)
		}
		return
	}
	m.insertCachedBlock(k, &cachedBlockState{feed: feed, form: form})
}

// acquireCachedBlock returns the entry for (name, scope), creating it with a
// fresh form of its own, and pins it for a live view until releaseCachedBlock.
func (m *model) acquireCachedBlock(name, scope string) *cachedBlockState {
	return m.acquireCachedBlockInstance(name, scope, "")
}

// acquireCachedBlockInstance returns the entry for (name, scope, instance),
// creating it with a fresh form of its own, and pins it for a live view until
// releaseCachedBlock.
func (m *model) acquireCachedBlockInstance(name, scope, instance string) *cachedBlockState {
	k := blockCacheKey{block: name, scope: scope, instance: instance}
	c := m.plugins.blockCache[k]
	if c == nil {
		c = &cachedBlockState{feed: blockFeed{Scope: scope}, form: blockview.NewForm()}
		m.insertCachedBlock(k, c)
	} else if c.form == nil {
		c.form = blockview.NewForm()
	}
	c.pins++
	c.touch()
	return c
}

// keepFeed records feed as the last a live view had for its pinned entry c.
// A feed coming after a drop (the block back after it was gone) keeps the
// entry cached after all.
func (c *cachedBlockState) keepFeed(feed blockFeed) {
	c.feed = feed
	c.dropped = false
	c.touch()
}

// releaseCachedBlock unpins c. The entry stays cached, now evictable (the
// next insertion trims the cache back to its bound), unless it was dropped
// while pinned: then the last release removes it and closes its form.
func (m *model) releaseCachedBlock(c *cachedBlockState) {
	if c == nil || c.pins == 0 {
		return
	}
	c.pins--
	if c.pins == 0 && c.dropped && m.plugins.blockCache[c.key] == c {
		delete(m.plugins.blockCache, c.key)
		m.closeUnownedBlockForm(c.form)
	}
}

func (m *model) insertCachedBlock(k blockCacheKey, c *cachedBlockState) {
	if m.plugins.blockCache == nil {
		m.plugins.blockCache = map[blockCacheKey]*cachedBlockState{}
	}
	c.key = k
	c.touch()
	m.plugins.blockCache[k] = c
	m.trimBlockCache(k)
}

// trimBlockCache evicts the least recently used unpinned entries, never keep,
// until the cache is back within blockCacheCap, closing each evicted form.
func (m *model) trimBlockCache(keep blockCacheKey) {
	cache := m.plugins.blockCache
	for len(cache) > blockCacheCap {
		var victim blockCacheKey
		var oldest *cachedBlockState
		for k, c := range cache {
			if k == keep || c.pins > 0 {
				continue
			}
			if oldest == nil || c.used < oldest.used {
				victim, oldest = k, c
			}
		}
		if oldest == nil {
			return // everything else is on screen
		}
		delete(cache, victim)
		m.closeUnownedBlockForm(oldest.form)
	}
}

// dropCachedBlock removes the entry under k and closes its form. A pinned
// entry is in use: it forgets its feed now and goes when its view does.
func (m *model) dropCachedBlock(k blockCacheKey) {
	c := m.plugins.blockCache[k]
	if c == nil {
		return
	}
	if c.pins > 0 {
		c.feed = blockFeed{Scope: k.scope}
		c.dropped = true
		return
	}
	delete(m.plugins.blockCache, k)
	m.closeUnownedBlockForm(c.form)
}

// closeUnownedBlockForm closes f unless another cache entry still owns it.
func (m *model) closeUnownedBlockForm(f *blockview.Form) {
	if f == nil {
		return
	}
	for _, c := range m.plugins.blockCache {
		if c.form == f {
			return
		}
	}
	f.Close()
}

func (m *model) deleteCachedBlock(name, scope string) {
	m.deleteCachedBlockInstance(name, scope, "")
}

func (m *model) deleteCachedBlockInstance(name, scope, instance string) {
	if m == nil || m.plugins == nil || name == "" {
		return
	}
	m.dropCachedBlock(blockCacheKey{block: name, scope: scope, instance: instance})
}

func (m *model) evictCachedBlock(name string) {
	if m == nil || m.plugins == nil || name == "" {
		return
	}
	for k := range m.plugins.blockCache {
		if k.block == name {
			m.dropCachedBlock(k)
		}
	}
	if name == gitTab {
		m.evictCachedBlock(gitPluginBlock)
	}
}

// A plugin's or an agent's block is drawn inside a frame the window
// draws, naming the block and where it comes from, the plugin or the
// agent's session, so that nothing either draws can pass for the window's
// own. Inside, the window draws the tree with its own components, in its
// theme's colours; and in the tree's place, how a plugin stands when it
// does not run: what it asks for, to allow it here, or why it stopped.

// blockFeed is a block as its stream last had it.
type blockFeed struct {
	Update *protocol.BlockUpdate // the last update, its tree whole
	Scope  string                // canonical scope key the feed belongs to
	Seq    int                   // counts the feeds, so each is new
}

// blockOrigin is where a block comes from, which its frame names: a
// plugin, or an agent's session.
type blockOrigin struct {
	plugin         string
	session, agent string
}

// blockScopeState describes the declared scope, optional pin, and resolved
// canonical scope key of a rendered block.
type blockScopeState struct {
	BlockScope string // "", "global", "space", "project", "session"
	Pinned     string // non-empty canonical scope key when pinned via layout props
	Key        string // resolved canonical scope key; "" for global or empty-scope
}

// scopeOption is one selectable scope target in a block chip or settings menu.
type scopeOption struct {
	Key   string // "" for global default, or "<kind>:<id>"
	Label string
}

// isScoped reports whether scope is one of the non-global scopes.
func isScoped(scope string) bool {
	return scope == protocol.ScopeSpace || scope == protocol.ScopeProject || scope == protocol.ScopeSession || scope == protocol.ScopeFolder
}

// blockPropScope returns the raw string value of props["scope"], or "".
func blockPropScope(props map[string]any) string {
	if props == nil {
		return ""
	}
	s, _ := props["scope"].(string)
	return s
}

// pinnedBlockScope returns props["scope"] when it is a non-empty canonical
// scope key matching blockScope + ":", else "".
func pinnedBlockScope(blockScope string, props map[string]any) string {
	if !isScoped(blockScope) {
		return ""
	}
	raw := blockPropScope(props)
	if rest, ok := strings.CutPrefix(raw, blockScope+":"); ok && rest != "" {
		return raw
	}
	return ""
}

// activeTabID returns the active tab ID of the focused pane, falling back to
// m.Selected. Reactive: reads m.Layout, m.FocusGroup, and m.Selected.
func (m *model) activeTabID() string {
	return m.layout.activeTabOfFocusedPane()
}

// resolveActiveScope resolves the active canonical scope key ("space:<id>",
// "project:<id>", or "session:<id>") from the window's active context.
// Returns "" when no active target exists for blockScope. Reactive.
func (m *model) resolveActiveScope(blockScope string) string {
	return m.resolveActiveScopeIn(nil, blockScope)
}

// resolveActiveScopeIn resolves the active canonical scope key from sw (or the
// main window when sw is nil). Returns "" when no active target exists. Reactive.
func (m *model) resolveActiveScopeIn(sw *spaceWindowState, blockScope string) string {
	switch blockScope {
	case protocol.ScopeSpace:
		p := m.spaces()
		if sw != nil {
			if sw.spaceID != "" && sw.spaceID != allSpaceID {
				if spaceIndex(p.Spaces, sw.spaceID) >= 0 {
					return protocol.ScopeSpace + ":" + sw.spaceID
				}
			}
			return ""
		}
		if sp, ok := p.spaceOf(p.Space); ok && sp.ID != "" {
			return protocol.ScopeSpace + ":" + sp.ID
		}
		return ""

	case protocol.ScopeProject:
		wc := m.activeWorkspaceContext(sw)
		p := wc.spaces
		tabID := wc.tabID
		docs, diffs := signal.Get(m.layout.Docs), signal.Get(m.layout.Diffs)
		sessions := m.sessions.list()

		if d, ok := docs[tabID]; ok && d.Root.Path != "" {
			if pl := placeIn(p.Projects, d.Root.Node, d.Root.Path, "", ""); pl.At >= 0 {
				return protocol.ScopeProject + ":" + p.Projects[pl.At].ID
			}
		}
		if d, ok := diffs[tabID]; ok && d.Root.Path != "" {
			if pl := placeIn(p.Projects, d.Root.Node, d.Root.Path, "", ""); pl.At >= 0 {
				return protocol.ScopeProject + ":" + p.Projects[pl.At].ID
			}
		}
		if pt, ok := signal.Get(m.layout.PluginTabs)[tabID]; ok {
			if pt.Root.Path != "" {
				if pl := placeIn(p.Projects, pt.Root.Node, pt.Root.Path, "", ""); pl.At >= 0 {
					return protocol.ScopeProject + ":" + p.Projects[pl.At].ID
				}
			}
			if rest, ok := strings.CutPrefix(pt.Scope, protocol.ScopeProject+":"); ok && rest != "" {
				return pt.Scope
			}
		}
		if cur, ok := sessionIn(sessions, tabID); ok {
			if !wc.scopedHere || wc.curScope.holds(sessionScope(p.Projects, cur)) {
				if pl := placeSession(p.Projects, cur); pl.At >= 0 {
					return protocol.ScopeProject + ":" + p.Projects[pl.At].ID
				}
			}
		}
		if wc.scopedHere {
			if i := projectByID(p.Projects, wc.curScope.Section); i >= 0 {
				return protocol.ScopeProject + ":" + p.Projects[i].ID
			}
		}
		if cur, ok := sessionIn(sessions, tabID); ok {
			if pl := placeSession(p.Projects, cur); pl.At >= 0 {
				return protocol.ScopeProject + ":" + p.Projects[pl.At].ID
			}
		}
		return ""

	case protocol.ScopeSession:
		tabID := m.activeTabIDIn(sw)
		sessions := m.sessions.list()
		if isSessionTab(tabID) {
			if _, ok := sessionIn(sessions, tabID); ok {
				return protocol.ScopeSession + ":" + tabID
			}
		}
		return ""

	case protocol.ScopeFolder:
		tabID := m.activeTabIDIn(sw)
		if tabKindOf(tabID) == tabKindPlugin {
			if pt, ok := signal.Get(m.layout.PluginTabs)[tabID]; ok && pt.Root.Path == "" && strings.HasPrefix(pt.Scope, protocol.ScopeFolder+":") {
				return pt.Scope
			}
		}
		r := m.repoFolderIn(sw)
		if r.Path == "" {
			return ""
		}
		return protocol.FolderScope(m.remoteID(r.Node), r.Path)
	}
	return ""
}

// scopeOptions lists the available targets for a scope kind. Reactive.
func (m *model) scopeOptions(kind string) []scopeOption {
	var out []scopeOption
	switch kind {
	case protocol.ScopeSpace:
		p := m.spaces()
		for i, sp := range p.Spaces {
			if sp.ID != "" {
				out = append(out, scopeOption{
					Key:   protocol.ScopeSpace + ":" + sp.ID,
					Label: spaceLabel(sp, i+1),
				})
			}
		}
	case protocol.ScopeProject:
		p := m.spaces()
		for _, proj := range p.Projects {
			if proj.ID != "" {
				out = append(out, scopeOption{
					Key:   protocol.ScopeProject + ":" + proj.ID,
					Label: projectLabel(p.Projects, proj.ID),
				})
			}
		}
	case protocol.ScopeSession:
		sessions := m.sessions.list()
		titles := m.sessions.titles()
		for _, s := range sessions {
			if id := s.GetId(); id != "" {
				out = append(out, scopeOption{
					Key:   protocol.ScopeSession + ":" + id,
					Label: sessionTitle(s, titles[id]),
				})
			}
		}
	case protocol.ScopeFolder:
		if roots := signal.Get(m.Roots).Roots; len(roots) > 0 {
			for _, r := range roots {
				if r.Path == "" {
					continue
				}
				key := protocol.FolderScope(m.remoteID(r.Node), r.Path)
				if key == "" {
					continue
				}
				label := r.Label
				if label == "" {
					label = projectName(r.Path)
				}
				out = append(out, scopeOption{Key: key, Label: label})
			}
			break
		}
		seen := map[string]bool{}
		for _, proj := range m.spaces().Projects {
			for _, r := range proj.Roots {
				for _, loc := range r.Locations {
					if loc.Path == "" {
						continue
					}
					key := protocol.FolderScope(m.remoteID(loc.Node), loc.Path)
					if key == "" || seen[key] {
						continue
					}
					seen[key] = true
					label := r.label()
					if label == "" {
						label = projectName(loc.Path)
					}
					out = append(out, scopeOption{Key: key, Label: label})
				}
			}
		}
	}
	return out
}

// scopeLabel returns a human-readable label for a canonical scope key. Reactive.
func (m *model) scopeLabel(scopeKey string) string {
	if scopeKey == "" {
		return T("Global default")
	}
	kind, id, ok := strings.Cut(scopeKey, ":")
	if !ok {
		return scopeKey
	}
	switch kind {
	case protocol.ScopeSpace:
		p := m.spaces()
		if i := spaceIndex(p.Spaces, id); i >= 0 {
			return spaceLabel(p.Spaces[i], i+1)
		}
	case protocol.ScopeProject:
		p := m.spaces()
		if i := projectByID(p.Projects, id); i >= 0 {
			return projectLabel(p.Projects, id)
		}
	case protocol.ScopeSession:
		sessions := m.sessions.list()
		titles := m.sessions.titles()
		if s, ok := sessionIn(sessions, id); ok {
			return sessionTitle(s, titles[id])
		}
		return short(id)
	case protocol.ScopeFolder:
		node, path, ok := protocol.ParseFolderScope(scopeKey)
		if !ok {
			return id
		}
		for _, r := range signal.Get(m.Roots).Roots {
			if r.Path == path && (m.remoteID(r.Node) == node || (node == protocol.LocalScopeNode && m.remoteID(r.Node) == "")) {
				if r.Label != "" {
					return r.Label
				}
			}
		}
		return projectName(path)
	}
	return id
}

// activeLocale returns the active GUI locale (BCP-47 tag), reacting to m.Prefs
// language changes while also honoring direct i18n.Set overrides in tests.
func (m *model) activeLocale() string {
	p := signal.Get(m.Prefs)
	if p.Language != "" && p.Language != "system" {
		return i18n.Resolve(p.Language)
	}
	return i18n.Current()
}

// currentLocale returns the active GUI locale without subscribing to m.Prefs.
func (m *model) currentLocale() string {
	p := signal.Peek(m.Prefs)
	if p.Language != "" && p.Language != "system" {
		return i18n.Resolve(p.Language)
	}
	return i18n.Current()
}

// pluginBlock follows the block of the name, of plugin id, while it is
// drawn in standalone card-framed contexts (previews, store, compact views).
func pluginBlock(m *model, name, id, title, blockScope string, props map[string]any) ggui.Widget {
	return treeBlock(m, name, blockOrigin{plugin: id}, title, blockScope, props)
}

// pluginBlockView follows a plugin block inside layout chrome, returning a
// blockView whose Tools, Accessory, Menu, and TitleInTools integrate directly
// with the solo dock header or tabbed stack bar.
func pluginBlockView(m *model, name, id, title, blockScope string, props map[string]any, at blockPlace) blockView {
	return treeBlockView(m, name, blockOrigin{plugin: id}, title, blockScope, props, at)
}

// pluginUpdateShowsTree reports whether u is in a state that renders its tree
// (rather than a waiting/denied/blocked/disabled notice).
func pluginUpdateShowsTree(u *protocol.BlockUpdate) bool {
	if u == nil || u.GetGone() || u.GetTree() == nil {
		return false
	}
	switch u.GetState() {
	case protocol.PluginWaiting, protocol.PluginDenied, protocol.PluginBlocked, protocol.PluginDisabled:
		return false
	}
	return true
}

// provenanceBadge renders the non-droppable provenance indicator for third-party
// plugins (package glyph + plugin id chip with "Plugin · <id>" tooltip) and for
// agent blocks (bot glyph + agent · session chip). Bundled first-party plugins
// return nil.
func provenanceBadge(m *model, origin blockOrigin) ggui.Widget {
	if origin.plugin != "" {
		if m.isBundledPlugin(origin.plugin) {
			return nil
		}
		tip := Tf("Plugin · %s", origin.plugin)
		badge := widget.Row(
			icon("package").Size(12).Color(skin.Muted),
			chip(origin.plugin),
		).Gap(4).Align(widget.AlignCenter)
		return ui.Tooltip(widget.Semantics(badge, ggui.RoleGroup, tip), tip)
	}
	who := cmpTone(origin.agent, T("Agent")) + " · " + short(origin.session)
	return widget.Row(
		icon("bot").Size(12).Color(skin.Muted),
		chip(who),
	).Gap(4).Align(widget.AlignCenter)
}

// blockStreamTarget describes one mounted WatchBlock subscription managed by
// mountCachedBlockStream (shared by layout panels and custom plugin tabs).
type blockStreamTarget struct {
	Block      string
	Scope      string
	CacheInst  string // cache key instance ("" for layout panels, tab key for plugin tabs)
	ViewerInst string // WatchBlock viewer instance (e.g. gitViewerInstance(sw) or tab key)
	Params     string
	Standalone bool
	BlockScope string // manifest scope kind ("", "space", "project", "session", "folder")
}

// initCachedBlockStream returns the initial cache entry and feed for a mounted
// block view, seeding a fresh blockview.Form if none is cached yet.
func (m *model) initCachedBlockStream(block, scope, cacheInst string) (*cachedBlockState, blockFeed) {
	var initEntry *cachedBlockState
	if block != "" {
		initEntry = m.cachedBlockInstance(block, scope, cacheInst)
		if initEntry == nil || initEntry.form == nil {
			m.saveCachedBlockInstance(block, scope, cacheInst, blockFeed{Scope: scope}, blockview.NewForm())
			initEntry = m.cachedBlockInstance(block, scope, cacheInst)
		}
	} else {
		initEntry = &cachedBlockState{form: blockview.NewForm()}
	}
	initFeed := initEntry.feed
	if initFeed.Scope != scope {
		initFeed = blockFeed{Scope: scope}
	}
	return initEntry, initFeed
}

// mountCachedBlockStream pins the cache entry for target, synchronizes entry
// and feed, starts followBlockInstance, and returns a cleanup that cancels the
// stream, clears its tree registration, and releases the cache pin.
func (m *model) mountCachedBlockStream(target blockStreamTarget, entry *ggui.StateValue[*cachedBlockState], feed *ggui.StateValue[blockFeed]) ggui.Cleanup {
	if target.Block == "" {
		return nil
	}
	cached := m.acquireCachedBlockInstance(target.Block, target.Scope, target.CacheInst)
	signal.Set(entry, cached)
	if cur := signal.Peek(feed); cur.Scope != target.Scope || (cached.feed.Scope == target.Scope && cached.feed.Update != cur.Update) {
		if cached.feed.Scope == target.Scope {
			signal.Set(feed, cached.feed)
		} else {
			signal.Set(feed, blockFeed{Scope: target.Scope})
		}
	}
	release := func() { m.releaseCachedBlock(cached) }
	if isScoped(target.BlockScope) && target.Scope == "" {
		clearBlockTreeInstance(m, target.Block, target.Scope, target.CacheInst, 0)
		return release
	}
	gen := blockTreeGen.Add(1)
	if cur := signal.Peek(feed); cur.Scope == target.Scope && cur.Update != nil && cur.Update.GetTree() != nil {
		recordBlockTreeInstance(m, target.Block, target.Scope, target.CacheInst, cur.Update.GetTree(), gen)
	}
	if m.post == nil && watchBlockFunc == nil && watchBlockRequestFunc == nil {
		return release
	}
	post := m.post
	if post == nil {
		post = func(fn func()) { fn() }
	}
	locale := m.activeLocale()
	ctx, cancel := context.WithCancel(context.Background())
	go m.followBlockInstance(ctx, target.Block, target.Scope, locale, target.Standalone, target.ViewerInst, target.Params, func(u *protocol.BlockUpdate) {
		post(func() {
			if ctx.Err() != nil {
				return
			}
			if u.GetGone() && agentBlockSessionID(target.Block) != "" {
				// Its tab goes with it, rather than say so until the next listing.
				m.deleteCachedBlockInstance(target.Block, target.Scope, target.CacheInst)
				m.hideAgentBlock(target.Block, true)
				return
			}
			recordBlockTreeInstance(m, target.Block, target.Scope, target.CacheInst, u.GetTree(), gen)
			var next blockFeed
			signal.Update(feed, func(f blockFeed) blockFeed {
				next = blockFeed{Update: u, Scope: target.Scope, Seq: f.Seq + 1}
				return next
			})
			if u.GetGone() {
				m.deleteCachedBlockInstance(target.Block, target.Scope, target.CacheInst)
			} else {
				cached.keepFeed(next)
			}
		})
	})
	return func() {
		cancel()
		clearBlockTreeInstance(m, target.Block, target.Scope, target.CacheInst, gen)
		release()
	}
}

// treeBlockView follows a plugin or agent UI tree block and returns a blockView
// integrated with layout chrome: Body has no outer card frame, a leading
// variant:"toolbar" row is lifted into Tools, Accessory holds the scope chip
// and third-party/agent provenance badge, Menu provides Reload and Pin scope,
// and at.Solo is propagated to WatchBlock.Standalone.
func treeBlockView(m *model, name string, origin blockOrigin, title, blockScope string, props map[string]any, at blockPlace) blockView {
	pinned := pinnedBlockScope(blockScope, props)
	resolved := ggui.Derived(func(read ggui.Read) string {
		if !isScoped(blockScope) {
			return ""
		}
		if pinned != "" {
			return pinned
		}
		return m.resolveActiveScopeIn(at.SpaceWindow, blockScope)
	})
	// Each scope has a cache entry with a form of its own. The view draws
	// the entry of the scope it shows and, switching scope, swaps to the
	// other entry by reference: the scope left keeps its form untouched.
	initScope := signal.Peek(resolved)
	initEntry, initFeed := m.initCachedBlockStream(name, initScope, "")
	entry := ggui.State(initEntry)
	formOf := func() *blockview.Form { return signal.Get(entry).form }
	feed := ggui.State(initFeed)
	solo := ggui.State(at.Solo)

	currentUpdate := func() *protocol.BlockUpdate {
		f := signal.Get(feed)
		scopeKey := signal.Get(resolved)
		if f.Scope == scopeKey {
			return f.Update
		}
		return nil
	}

	showScopeChip := origin.plugin != "" && isScoped(blockScope) && name != gitPluginBlock
	thirdParty := origin.plugin != "" && !m.isBundledPlugin(origin.plugin)
	isAgent := origin.plugin == ""
	hasStaticAccessory := showScopeChip || thirdParty || isAgent
	viewerInst := ""
	if name == gitPluginBlock && at.SpaceWindow != nil {
		viewerInst = gitViewerInstance(at.SpaceWindow)
	}
	viewerParams := ggui.Derived(func(read ggui.Read) string {
		if name != gitPluginBlock {
			return ""
		}
		return m.gitViewerSessionParams(at.SpaceWindow, read.Get(resolved))
	})

	// held is what the body draws in place of what the plugin last sent,
	// as a swipe takes it out.
	held := ggui.State[*protocol.BlockUpdate](nil)
	var swipe *optionSwipe
	body := ggui.Component(func(build ggui.Build) ggui.Widget {
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			read.Get(feed)
			if m.post != nil {
				m.post(swipe.show)
			}
			return nil
		})
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			scopeKey := read.Get(resolved)
			return m.mountCachedBlockStream(blockStreamTarget{
				Block:      name,
				Scope:      scopeKey,
				ViewerInst: viewerInst,
				Params:     read.Get(viewerParams),
				Standalone: read.Get(solo),
				BlockScope: blockScope,
			}, entry, feed)
		})
		return ggui.Reactive(func() ggui.Widget {
			scopeKey := signal.Get(resolved)
			u := cmp.Or(signal.Get(held), currentUpdate())
			st := blockScopeState{BlockScope: blockScope, Pinned: pinned, Key: scopeKey}
			return blockBodyContentIn(m, name, viewerInst, origin, st, u, formOf(), true, at)
		})
	})

	tools := ggui.Reactive(func() ggui.Widget {
		u := currentUpdate()
		if !pluginUpdateShowsTree(u) {
			return widget.EmptyBox()
		}
		tree := u.GetTree()
		tb, _ := liftToolbar(tree)
		if tb == nil {
			return widget.EmptyBox()
		}
		return renderTreeNodeInstanceIn(m, name, signal.Get(resolved), viewerInst, origin.plugin, formOf(), tree, tb, at.SpaceWindow)
	})

	var accessory ggui.Widget
	if hasStaticAccessory {
		accessory = ggui.Reactive(func() ggui.Widget {
			var parts []ggui.Widget
			if showScopeChip {
				st := blockScopeState{BlockScope: blockScope, Pinned: pinned, Key: signal.Get(resolved)}
				parts = append(parts, blockScopeChip(m, name, st))
			}
			if badge := provenanceBadge(m, origin); badge != nil {
				parts = append(parts, badge)
			}
			if len(parts) == 0 {
				return widget.EmptyBox()
			}
			if len(parts) == 1 {
				return parts[0]
			}
			return widget.Row(parts...).Gap(6).Align(widget.AlignCenter)
		})
	}

	hasToolbar := ggui.Derived(func(read ggui.Read) bool {
		u := currentUpdate()
		if !pluginUpdateShowsTree(u) {
			return false
		}
		tb, _ := liftToolbar(u.GetTree())
		return tb != nil
	})

	hasTools := ggui.Derived(func(read ggui.Read) bool {
		if hasStaticAccessory {
			return true
		}
		return read.Get(hasToolbar)
	})

	titleInToolsOf := ggui.Derived(func(read ggui.Read) bool {
		u := currentUpdate()
		if !pluginUpdateShowsTree(u) {
			return false
		}
		return u.GetChrome() == "toolbar"
	})

	menu := func() []ui.MenuEntry {
		var items []ui.MenuEntry
		if origin.plugin != "" {
			pid := origin.plugin
			if p := m.pluginOf(pid); p != nil && !p.GetInstalled() && !p.GetBundled() {
				items = append(items, ui.MenuItem(T("Reload block"), func(ggui.UI) {
					m.actOnPlugin(&protocol.PluginAction{PluginId: pid, Op: protocol.PluginReload})
				}))
			}
			if showScopeChip {
				st := blockScopeState{BlockScope: blockScope, Pinned: pinned, Key: signal.Peek(resolved)}
				items = append(items, ui.Submenu(T("Pin scope"), blockScopeMenuItems(m, name, st)...))
			}
		}
		return items
	}

	swipe = newOptionSwipe(m, func() (opts []blockview.Option, picked int) {
		picked = -1
		signal.UntrackDo(func() {
			u := currentUpdate()
			if !pluginUpdateShowsTree(u) {
				return
			}
			v := blockview.NewTreeView(guiBlockHost{m: m, sw: at.SpaceWindow}, name, signal.Get(resolved), formOf(), u.GetTree())
			v.SetPlugin(origin.plugin)
			v.SetInstance(viewerInst)
			opts, picked = v.Options(u.GetTree())
		})
		return opts, picked
	}, func(on bool) {
		signal.UntrackDo(func() {
			if on {
				signal.Set(held, currentUpdate())
			} else {
				signal.Set(held, nil)
			}
		})
	})

	return blockView{
		Body:           swipe.body(body),
		Tools:          swipe.area(tools),
		Accessory:      accessory,
		Menu:           menu,
		hasTools:       hasTools,
		hasToolbar:     hasToolbar,
		titleInToolsOf: titleInToolsOf,
	}
}

// treeBlock follows a block of a tree while it is drawn inside the standalone
// card frame (for contexts without layout chrome such as previews and tests).
func treeBlock(m *model, name string, origin blockOrigin, title, blockScope string, props map[string]any) ggui.Widget {
	return ggui.Component(func(build ggui.Build) ggui.Widget {
		pinned := pinnedBlockScope(blockScope, props)
		resolved := ggui.Derived(func(read ggui.Read) string {
			if !isScoped(blockScope) {
				return ""
			}
			if pinned != "" {
				return pinned
			}
			return m.resolveActiveScope(blockScope)
		})
		feed := ggui.State(blockFeed{})
		// A scope switch starts a fresh form; the old one is closed.
		form := ggui.State(blockview.NewForm())
		build.OnCleanup(func() { signal.Peek(form).Close() })
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			scopeKey := read.Get(resolved)
			locale := m.activeLocale()
			if signal.Peek(feed).Scope != scopeKey {
				signal.Set(feed, blockFeed{Scope: scopeKey})
				old := signal.Peek(form)
				signal.Set(form, blockview.NewForm())
				old.Close()
			}
			if isScoped(blockScope) && scopeKey == "" {
				return nil // empty-scope: do not open a stream
			}
			if m.post == nil && watchBlockFunc == nil {
				return nil // not started, as under a test
			}
			post := m.post
			if post == nil {
				post = func(fn func()) { fn() }
			}
			ctx, cancel := context.WithCancel(context.Background())
			gen := blockTreeGen.Add(1)
			go m.followBlockScoped(ctx, name, scopeKey, locale, false, func(u *protocol.BlockUpdate) {
				post(func() {
					if ctx.Err() != nil {
						return
					}
					recordBlockTree(m, name, scopeKey, u.GetTree(), gen)
					signal.Update(feed, func(f blockFeed) blockFeed {
						return blockFeed{Update: u, Scope: scopeKey, Seq: f.Seq + 1}
					})
				})
			})
			return func() {
				cancel()
				clearBlockTree(m, name, scopeKey, gen)
			}
		})
		return ggui.Reactive(func() ggui.Widget {
			f := signal.Get(feed)
			scopeKey := signal.Get(resolved)
			var u *protocol.BlockUpdate
			if f.Scope == scopeKey {
				u = f.Update
			}
			st := blockScopeState{BlockScope: blockScope, Pinned: pinned, Key: scopeKey}
			return blockFrame(m, name, origin, title, st, u, signal.Get(form))
		})
	})
}

// gitViewerInstance returns a stable, tabKeyRe-safe instance key for a Space
// window's Git panel so concurrent viewers on the same folder do not overwrite
// each other's turn session selection.
func gitViewerInstance(sw *spaceWindowState) string {
	if sw == nil || sw.spaceID == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("sw:")
	for _, r := range sw.spaceID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 120 {
			break
		}
	}
	return b.String()
}

// gitViewerSessionParams returns a JSON object carrying the active session hint
// for sw (or the main window when sw == nil) when that session belongs to
// scopeKey's folder.
func (m *model) gitViewerSessionParams(sw *spaceWindowState, scopeKey string) string {
	node, folder, ok := protocol.ParseFolderScope(scopeKey)
	if !ok || folder == "" {
		return ""
	}
	tabID := m.activeTabID()
	if sw != nil {
		tabID = m.spaceWindowActiveTab(sw)
	}
	if !isSessionTab(tabID) {
		return ""
	}
	s, ok := sessionIn(m.sessions.list(), tabID)
	if !ok {
		return ""
	}
	if node != "" && s.GetNodeId() != "" && s.GetNodeId() != node {
		return ""
	}
	if s.GetProject() != folder && (s.GetWorktree() == nil || s.GetWorktree().GetPath() != folder) {
		return ""
	}
	return fmt.Sprintf(`{"activeSession":%q}`, s.GetId())
}

// followBlockScoped watches a block on the daemon under scope, locale, and
// standalone view flag, applying each update to the tree it holds and handing
// on the whole, until ctx ends.
func (m *model) followBlockScoped(ctx context.Context, name, scope, locale string, standalone bool, fn func(*protocol.BlockUpdate)) {
	m.followBlockInstance(ctx, name, scope, locale, standalone, "", "", fn)
}

// followBlockInstance watches a block instance (such as a custom plugin tab
// with an instance key and params JSON) on the daemon.
func (m *model) followBlockInstance(ctx context.Context, name, scope, locale string, standalone bool, instance, params string, fn func(*protocol.BlockUpdate)) {
	req := &protocol.WatchBlock{
		Block:      name,
		Scope:      scope,
		Locale:     locale,
		Standalone: standalone,
		Instance:   instance,
		Params:     params,
	}
	followStream(ctx, func(ctx context.Context, each func(*protocol.BlockUpdate)) error {
		if watchBlockRequestFunc != nil {
			return watchBlockRequestFunc(ctx, req, each)
		}
		if watchBlockFunc != nil {
			return watchBlockFunc(ctx, name, scope, locale, standalone, each)
		}
		c, err := m.link.client(ctx)
		if err != nil {
			return err
		}
		return c.WatchBlockRequest(ctx, req, each)
	}, time.Second, fn)
}

// followStream follows a block's stream, which watch opens, as
// docs/protocol.md says: the first update holds the tree whole, those
// after it the ops from one render to the next. An op that does not apply
// to the tree held, or an op before any tree, leaves the tree unknown,
// which the stream will never send whole again: the stream is closed and
// opened again at once, for a whole tree. A stream that breaks is opened
// again after retry.
func followStream(ctx context.Context, watch func(context.Context, func(*protocol.BlockUpdate)) error, retry time.Duration, fn func(*protocol.BlockUpdate)) {
	const (
		lostBaseDelay = 50 * time.Millisecond
		lostMaxDelay  = 2 * time.Second
	)
	lostStreak := 0
	for ctx.Err() == nil {
		started := time.Now()
		var tree *protocol.UiNode
		var chrome string
		stream, restart := context.WithCancel(ctx)
		lost := false
		err := watch(stream, func(u *protocol.BlockUpdate) {
			if lost {
				return
			}
			if c := u.GetChrome(); c != "" {
				chrome = c
			}
			switch {
			case u.GetTree() != nil:
				tree = u.GetTree()
			case len(u.GetOps()) > 0:
				next, err := protocol.ApplyUi(tree, u.GetOps())
				if tree == nil || err != nil {
					lost = true
					restart()
					return
				}
				tree = next
			}
			whole := &protocol.BlockUpdate{Block: u.GetBlock(), Seq: u.GetSeq(), Tree: tree, Plugin: u.GetPlugin(),
				SessionId: u.GetSessionId(), Agent: u.GetAgent(), Title: u.GetTitle(), State: u.GetState(),
				Error: u.GetError(), Stale: u.GetStale(), Gone: u.GetGone(), Scope: u.GetScope(), Chrome: chrome,
				Instance: u.GetInstance()}
			fn(whole)
		})
		restart()
		if lost {
			if time.Since(started) >= time.Second {
				lostStreak = 0
			}
			var delay time.Duration
			if lostStreak > 0 {
				delay = min(lostBaseDelay<<min(lostStreak-1, 6), lostMaxDelay)
			}
			lostStreak++
			if delay == 0 {
				continue
			}
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			continue
		}
		lostStreak = 0
		if err != nil && ctx.Err() == nil && tree == nil {
			fn(&protocol.BlockUpdate{State: protocol.PluginFailed, Error: err.Error()})
		}
		t := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// pluginFrame is a plugin's block's frame, for a tree drawn once.
func pluginFrame(m *model, name, id, title string, u *protocol.BlockUpdate) ggui.Widget {
	return blockFrame(m, name, blockOrigin{plugin: id}, title, blockScopeState{}, u, blockview.NewForm())
}

// blockFrame is a block's frame: a strip naming it and where it comes
// from over what it draws, or how its plugin stands.
func blockFrame(m *model, name string, origin blockOrigin, title string, st blockScopeState, u *protocol.BlockUpdate, form *blockview.Form) ggui.Widget {
	if title == "" {
		title = name
	}
	if u != nil && u.GetTitle() != "" {
		title = u.GetTitle()
	}
	glyph, kind, who := "package", T("Plugin"), origin.plugin
	if origin.plugin == "" {
		glyph, kind = "bot", T("Agent")
		who = cmpTone(origin.agent, T("Agent")) + " · " + short(origin.session)
	}
	headItems := []ggui.Widget{
		icon(glyph).Size(14).Color(skin.Muted),
		widget.Expanded(widget.Text(title).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
	}
	if origin.plugin != "" && isScoped(st.BlockScope) {
		headItems = append(headItems, blockScopeChip(m, name, st))
	}
	headItems = append(headItems,
		muted(widget.Text(kind).Size(11).NoWrap()),
		chip(who),
	)
	if origin.plugin != "" {
		pid := origin.plugin
		if p := m.pluginOf(pid); p != nil && !p.GetInstalled() && !p.GetBundled() {
			headItems = append(headItems, ui.Tooltip(
				ui.ButtonWith(icon("refresh-cw").Size(12).Color(skin.Muted), func(ggui.UI) {
					m.actOnPlugin(&protocol.PluginAction{PluginId: pid, Op: protocol.PluginReload})
				}).Ghost().Pad(3).Radius(5).Name(T("Reload block")),
				T("Reload block"),
			))
		}
		headItems = append(headItems, ui.Tooltip(
			ui.ButtonWith(icon("x").Size(12).Color(skin.Muted), func(ggui.UI) {
				m.removePluginBlock(name)
			}).Ghost().Pad(3).Radius(5).Name(T("Close block")),
			T("Close block"),
		))
	}
	head := widget.Box(widget.Row(headItems...).Gap(6).Align(widget.AlignCenter)).Pad(6, 10).Fill(skin.Surface1)
	return widget.Box(widget.Box(widget.Column(
		head,
		hline(),
		widget.Expanded(blockBody(m, name, origin, st, u, form)),
	).Stretch()).Border(1, skin.Border).Radius(8)).Pad(6).Fill(skin.Surface0)
}

// scopeKindIcon returns the bundled icon name for a scope kind.
func scopeKindIcon(kind string) string {
	switch kind {
	case protocol.ScopeSpace:
		return "layers"
	case protocol.ScopeProject, protocol.ScopeFolder:
		return "folder"
	case protocol.ScopeSession:
		return "terminal"
	default:
		return "globe"
	}
}

// scopeFollowLabel returns the "Follow active <kind>" menu label.
func scopeFollowLabel(kind string) string {
	switch kind {
	case protocol.ScopeSpace:
		return T("Follow active space")
	case protocol.ScopeProject:
		return T("Follow active project")
	case protocol.ScopeSession:
		return T("Follow active session")
	case protocol.ScopeFolder:
		return T("Follow active folder")
	default:
		return T("Global default")
	}
}

// scopeEmptyChipLabel returns the chip label when no active target is selected.
func scopeEmptyChipLabel(kind string) string {
	switch kind {
	case protocol.ScopeSpace:
		return T("No space")
	case protocol.ScopeProject:
		return T("No project")
	case protocol.ScopeSession:
		return T("No session")
	case protocol.ScopeFolder:
		return T("No folder")
	default:
		return ""
	}
}

// blockScopeMenuItems returns the menu items for switching between Follow
// active and Pin to a target (shared by blockScopeChip and Pin scope submenus).
func blockScopeMenuItems(m *model, name string, st blockScopeState) []ui.MenuEntry {
	opts := m.scopeOptions(st.BlockScope)
	items := []ui.MenuEntry{
		ui.MenuItem(scopeFollowLabel(st.BlockScope), func(ggui.UI) {
			m.setPluginBlockScope(name, st.Pinned, "")
		}).Checked(st.Pinned == ""),
		ui.MenuSeparator(),
	}
	if len(opts) == 0 {
		var none string
		switch st.BlockScope {
		case protocol.ScopeSpace:
			none = T("No spaces available")
		case protocol.ScopeProject:
			none = T("No projects available")
		case protocol.ScopeFolder:
			none = T("No folders available")
		default:
			none = T("No sessions available")
		}
		items = append(items, ui.MenuItem(none, func(ggui.UI) {}).Disabled(true))
	} else {
		for _, opt := range opts {
			key := opt.Key
			items = append(items, ui.MenuItem(Tf("Pin to %s", opt.Label), func(ggui.UI) {
				m.setPluginBlockScope(name, st.Pinned, key)
			}).Checked(st.Pinned == key))
		}
	}
	if st.Pinned != "" && !slices.ContainsFunc(opts, func(o scopeOption) bool { return o.Key == st.Pinned }) {
		pinnedKey := st.Pinned
		items = append(items, ui.MenuItem(Tf("Pin to %s", m.scopeLabel(pinnedKey)), func(ggui.UI) {
			m.setPluginBlockScope(name, st.Pinned, pinnedKey)
		}).Checked(true))
	}
	return items
}

// blockScopeChip renders the compact clickable scope chip in a scoped block's
// header, letting the user switch between Follow active and Pin to a target.
func blockScopeChip(m *model, name string, st blockScopeState) ggui.Widget {
	items := blockScopeMenuItems(m, name, st)

	label := scopeEmptyChipLabel(st.BlockScope)
	if st.Key != "" {
		label = m.scopeLabel(st.Key)
	}
	glyph := scopeKindIcon(st.BlockScope)
	glyphColor := skin.Muted
	if st.Pinned != "" {
		glyph = "pin"
		glyphColor = skin.AccentBright
	}
	face := widget.Box(widget.Row(
		icon(glyph).Size(11).Color(glyphColor),
		widget.Text(label).Size(10.5).Weight(ggui.WeightMedium).Color(skin.Fg).NoWrap().Ellipsis(),
		icon("chevron-down").Size(11).Color(skin.Muted),
	).Gap(4).Align(widget.AlignCenter)).Pad(2, 6).Radius(5).Fill(skin.Surface2).MaxWidth(150)
	menuName := Tf("Block scope: %s", label)
	if st.Pinned != "" {
		face = face.Border(1, skin.AccentBright)
		menuName = Tf("Block scope: %s (pinned)", label)
	}
	return iconMenu(ui.MenuWith(face, items...).Name(menuName), 0)
}

// emptyScopeCard renders the native empty-scope card when a scoped block has no
// active target, offering a quick Pin selector when targets exist.
func emptyScopeCard(m *model, name string, st blockScopeState) ggui.Widget {
	var title, hint, pinLabel string
	switch st.BlockScope {
	case protocol.ScopeSpace:
		title = T("Select a space to view this block")
		hint = T("Switch to a space in the sidebar, or pin this block to a space.")
		pinLabel = T("Pin to a space")
	case protocol.ScopeProject:
		title = T("Select a project to view this block")
		hint = T("Open a session or pick a project in the sidebar, or pin this block to a project.")
		pinLabel = T("Pin to a project")
	case protocol.ScopeFolder:
		title = T("Select a folder to view this block")
		hint = T("Open a session to see its changes.")
		pinLabel = T("Pin to a folder")
	default:
		title = T("Select a session to view this block")
		hint = T("Focus a session tab, or pin this block to a session.")
		pinLabel = T("Pin to a session")
	}
	rows := []ggui.Widget{
		icon(scopeKindIcon(st.BlockScope)).Size(22).Color(skin.ExtraMuted),
		widget.Text(title).Size(13).Weight(ggui.WeightMedium),
		muted(widget.Text(hint).Size(12)),
	}
	if name != gitPluginBlock {
		if opts := m.scopeOptions(st.BlockScope); len(opts) > 0 {
			items := make([]ui.MenuEntry, 0, len(opts))
			for _, opt := range opts {
				key := opt.Key
				items = append(items, ui.MenuItem(opt.Label, func(ggui.UI) {
					m.setPluginBlockScope(name, st.Pinned, key)
				}))
			}
			face := widget.Row(
				icon("pin").Size(13).Color(skin.Muted),
				widget.Text(pinLabel).Size(12.5).NoWrap(),
				icon("chevron-down").Size(13).Color(skin.Muted),
			).Gap(6).Align(widget.AlignCenter)
			rows = append(rows, widget.EmptyBox().Height(4), ui.MenuWith(face, items...).Name(pinLabel))
		}
	}
	return widget.Center(widget.Box(widget.Column(rows...).Gap(6).Align(widget.AlignCenter)).
		Pad(18, 22).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).MaxWidth(340))
}

// blockBody is what goes in the frame (without lifting a leading toolbar).
func blockBody(m *model, name string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockview.Form) ggui.Widget {
	return blockBodyContent(m, name, origin, st, u, form, false)
}

// blockBodyContent renders the block's inner body; when liftTB is true, a
// leading toolbar row is stripped because the layout chrome draws it in Tools.
func blockBodyContent(m *model, name string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockview.Form, liftTB bool) ggui.Widget {
	return blockBodyContentInstance(m, name, "", origin, st, u, form, liftTB)
}

func blockBodyContentInstance(m *model, name, instance string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockview.Form, liftTB bool) ggui.Widget {
	return blockBodyContentIn(m, name, instance, origin, st, u, form, liftTB, blockPlace{})
}

func blockBodyContentIn(m *model, name, instance string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockview.Form, liftTB bool, at blockPlace) ggui.Widget {
	if origin.plugin != "" && isScoped(st.BlockScope) && st.Key == "" {
		return emptyScopeCard(m, name, st)
	}
	if u == nil {
		return emptyNote("loader-circle", T("Starting…"))
	}
	if u.GetGone() {
		return emptyNote("circle-slash", T("This block was closed."))
	}
	id := origin.plugin
	switch u.GetState() {
	case protocol.PluginWaiting:
		return pluginAsks(m, m.pluginOf(id))
	case protocol.PluginDenied:
		return pluginNote(T("You refused what this plugin asks for."),
			ui.Button(T("Review in Settings"), func(ggui.UI) { m.openSettings("plugins") }).Outline())
	case protocol.PluginBlocked:
		return pluginNote(Tf("This plugin is stopped: %s.", u.GetError()),
			ui.Button(T("Review in Settings"), func(ggui.UI) { m.openSettings("plugins") }).Outline())
	case protocol.PluginDisabled:
		return pluginNote(T("This plugin is disabled."),
			ui.Button(T("Enable"), func(ggui.UI) { m.actOnPlugin(&protocol.PluginAction{PluginId: id, Op: protocol.PluginEnable}) }).Outline())
	}
	var rows []ggui.Widget
	if u.GetError() != "" {
		rows = append(rows, pluginError(m, id, u))
	}
	if tree := u.GetTree(); tree != nil {
		if form == nil {
			form = blockview.NewForm()
		}
		form.Redraw()
		form.Turn()
		renderRoot := tree
		lifted := false
		if liftTB {
			if tb, rest := liftToolbar(tree); tb != nil {
				renderRoot = rest
				lifted = true
			}
		}
		v := blockview.NewTreeView(guiBlockHost{m: m, sw: at.SpaceWindow, panel: !at.Center}, name, st.Key, form, tree)
		v.SetPlugin(origin.plugin)
		v.SetInstance(instance)
		v.SetAnimate(true)
		if tree.GetFill() {
			content := v.Node(renderRoot, false)
			if !(lifted && u.GetChrome() == "toolbar") {
				content = widget.Padding(content, 10, 12)
			}
			rows = append(rows, widget.Expanded(content))
		} else {
			rows = append(rows, widget.Expanded(skin.Scroll(widget.Padding(v.Node(renderRoot, false), 10, 2, 10, 12)).Gutter()))
		}
	} else if u.GetError() == "" {
		rows = append(rows, widget.Expanded(emptyNote("loader-circle", T("Starting…"))))
	} else {
		rows = append(rows, widget.Expanded(widget.EmptyBox()))
	}
	return widget.Column(rows...).Stretch()
}

// pluginError is the plugin's error over its tree: why it stopped, with a
// way to start it again, or why its newer version is not the one running.
func pluginError(m *model, id string, u *protocol.BlockUpdate) ggui.Widget {
	head := T("The plugin failed")
	tone := skin.DiffRemoved
	switch {
	case u.GetStale():
		head, tone = T("The plugin's newer version failed; the last that worked runs"), skin.DotWaiting
	case u.GetState() != protocol.PluginFailed:
		head = T("The block's last call failed")
	}
	text := widget.Column(
		widget.Text(head).Size(12).Weight(ggui.WeightMedium).Color(tone),
		muted(widget.Text(u.GetError()).Size(11.5).Font(ggui.DefaultMonoFont())),
	).Gap(3).Stretch()
	row := []ggui.Widget{icon("shield-alert").Size(15).Color(tone), widget.Expanded(text)}
	if u.GetState() == protocol.PluginFailed {
		row = append(row, ui.Button(T("Restart"), func(ggui.UI) { m.actOnPlugin(&protocol.PluginAction{PluginId: id, Op: protocol.PluginEnable}) }).Outline())
	}
	return widget.Column(widget.Box(widget.Row(row...).Gap(8)).Pad(8, 10), hline()).Stretch()
}

// pluginNote says how a plugin stands, with what to do about it.
func pluginNote(text string, action ggui.Widget) ggui.Widget {
	return widget.Center(widget.Column(
		icon("package").Size(22).Color(skin.ExtraMuted),
		muted(widget.Text(text).Size(12.5)),
		action,
	).Gap(10).Align(widget.AlignCenter))
}

// pluginAsks is what a plugin asks for, in its block's place, to allow
// here: drawn by the window, not the plugin, which is not running.
func pluginAsks(m *model, p *protocol.PluginInfo) ggui.Widget {
	if p == nil {
		return emptyNote("package", T("Waiting for the plugin to be listed…"))
	}
	rows := []ggui.Widget{
		widget.Text(Tf("%s asks to", p.GetId())).Size(13).Weight(ggui.WeightMedium),
	}
	for _, perm := range p.GetAsked() {
		rows = append(rows, widget.Row(icon("check").Size(13).Color(skin.Muted),
			widget.Expanded(widget.Text(permissionText(perm)).Size(12.5)),
			chip(perm)).Gap(8).Align(widget.AlignCenter))
	}
	id := p.GetId()
	rows = append(rows, widget.EmptyBox().Height(4), widget.Row(
		widget.Spacer(),
		ui.Button(T("Deny"), func(ggui.UI) { m.actOnPlugin(&protocol.PluginAction{PluginId: id, Op: protocol.PluginDeny}) }).Outline(),
		ui.Button(T("Allow"), func(ggui.UI) { m.actOnPlugin(&protocol.PluginAction{PluginId: id, Op: protocol.PluginGrant}) }),
	).Gap(8))
	return widget.Padding(widget.Column(rows...).Gap(8).Stretch(), 12, 14)
}

// ---------------------------------------------------------------------------
// blockview integration layer (guiBlockHost, pluginPage, missingPluginBlock,
// and thin adapters for existing internal/gui callers and tests).
// ---------------------------------------------------------------------------

type guiBlockHost struct {
	blockview.Base
	m     *model
	sw    *spaceWindowState
	panel bool // the block stands in a panel of the layout
}

var _ blockview.Host = guiBlockHost{}

func (h guiBlockHost) WindowKey() any {
	if h.sw == nil {
		return nil
	}
	return h.sw
}

func (h guiBlockHost) YieldKey(ev ggui.KeyEvent) bool {
	if h.m == nil {
		return false
	}
	owner := ""
	if h.sw != nil {
		owner = h.sw.spaceID
	}
	return h.m.yieldKeyToKeymapFor(owner, ev)
}

func (h guiBlockHost) InterceptKey(ev ggui.KeyEvent) bool {
	if h.m == nil || ev.Kind != ggui.KeyPress {
		return false
	}
	owner := ""
	if h.sw != nil {
		owner = h.sw.spaceID
	}
	st := shortcutStateFor(h.m, owner)
	return h.m.handleKeymapKeyEventFor(st.host, owner, st.actionLookup, ev)
}

func (h guiBlockHost) IsBundledPlugin(pluginID string) bool {
	if h.m != nil {
		return h.m.isBundledPlugin(pluginID)
	}
	return h.Base.IsBundledPlugin(pluginID)
}

func (h guiBlockHost) BlockEvent(block, scope, instance, nodeID, kind, value string, values map[string]string) {
	if h.m == nil {
		return
	}
	h.m.blockEventInstanceIn(h.sw, block, scope, instance, nodeID, kind, value, values)
}

func (h guiBlockHost) MarkdownHost(block string, onLink func(dest string)) mdview.Host {
	page := pluginPage{pageHost: pageHost{m: h.m}, onLink: onLink}
	if block == gitPluginBlock && h.m != nil && h.m.isBundledPlugin(sourceControlPlugin) {
		return forgePage{pluginPage: page, fetcher: forgeImages}
	}
	return page
}

func (h guiBlockHost) BrowserWidget(block, nodeID, rawURL, tabID, variant string, height float64) ggui.Widget {
	if h.m == nil {
		return h.Base.BrowserWidget(block, nodeID, rawURL, tabID, variant, height)
	}
	browser := func() ggui.Widget { return h.m.renderBlockBrowser(block, nodeID, rawURL, tabID, variant, height) }
	if !h.panel || h.sw != nil {
		return browser()
	}
	// A block's web view is one native view, which cannot be drawn in two
	// places: while the block is open as the sidebar page or the page's
	// aside, that has it.
	onPage := ggui.Derived(func(ggui.Read) bool { return onSidebarPage(h.m, block) })
	return ggui.View(onPage, func(onPage bool) ggui.Widget {
		if !onPage {
			return browser()
		}
		return widget.Box(widget.Center(widget.Column(
			muted(widget.Text(T("Open in the main area.")).Size(12.5)),
			ui.Button(T("Show here"), func(ggui.UI) { h.m.clearSidebarPage() }).Outline(),
		).Gap(10).Align(widget.AlignCenter))).Height(height)
	})
}

func (h guiBlockHost) CodeWidget(src, lang string) ggui.Widget {
	if h.m != nil && h.m.hl != nil {
		l, ok := language{}, false
		if lang != "" {
			l, ok = h.m.hl.languageNamed(lang)
		}
		fontSz := 12.0
		if h.m.Prefs != nil {
			if fs := signal.Peek(h.m.Prefs).FontSize; fs > 0 {
				fontSz = max(fs-1, 11)
			}
		}
		return codeText(h.m, src, l, ok, fontSz)
	}
	return h.Base.CodeWidget(src, lang)
}

func (h guiBlockHost) DiffRows(diff *protocol.Diff, split, wrap bool, selIdx int, onPick func(i int, shift bool)) ggui.Widget {
	sel := noSel
	if selIdx >= 0 && diff != nil && selIdx < len(diff.GetLines()) {
		sel = lineSel{From: selIdx, To: selIdx}
	}
	return diffRows(diff, diffMode{Split: split, Wrap: wrap}, sel, onPick, func(int) ggui.Widget { return widget.EmptyBox() })
}

func (h guiBlockHost) Dialog(title string, content ggui.Widget) ui.DialogOverlay {
	return ui.Dialog(title, skin.ScrollControls(content))
}

func (h guiBlockHost) HasSession(sessionID string) bool {
	if h.m == nil {
		return false
	}
	_, exists := h.m.session(sessionID)
	return exists
}

func (h guiBlockHost) leavePluginSidebarPage() {
	if h.sw != nil {
		if h.sw.sidebarPage != nil && signal.Peek(h.sw.sidebarPage) != "" {
			signal.Set(h.sw.sidebarPage, "")
		}
		return
	}
	if h.m == nil {
		return
	}
	h.m.clearSidebarPage()
	h.m.settings.leaveSettings()
}

func (h guiBlockHost) OpenSession(sessionID string) {
	if h.m == nil || sessionID == "" {
		return
	}
	if h.sw != nil {
		h.m.spaceWindowSelectSession(h.sw, sessionID)
		return
	}
	h.leavePluginSidebarPage()
	h.m.selectSession(sessionID)
}

func (h guiBlockHost) SendSessionMessage(sessionID string) {
	if h.m == nil || sessionID == "" {
		return
	}
	h.leavePluginSidebarPage()
	h.m.askAgentIn(h.sw, sessionID, "")
}

func (h guiBlockHost) RunSubagent(sessionID string) {
	if h.m == nil || sessionID == "" {
		return
	}
	h.leavePluginSidebarPage()
	h.m.openSubagentIn(h.sw, sessionID)
}

func (h guiBlockHost) KillSession(sessionID string) {
	if h.m == nil || sessionID == "" {
		return
	}
	h.m.askKill(sessionID)
}

// pluginPage is the host of a plugin's Markdown. It reads no pictures,
// which would be fetched from wherever the plugin names, past the hosts
// it may reach, carrying what it put in their addresses; it draws local
// diagrams (pure Go, zero network); and it opens web links externally
// while forwarding internal/custom-scheme links to onLink when set.
type pluginPage struct {
	pageHost
	onLink func(dest string)
}

func (pluginPage) Image(string) *ggui.StateValue[mdview.Image] { return nil }
func (p pluginPage) Diagram(src, lang string) *ggui.StateValue[mdview.Image] {
	if p.m == nil || p.m.post == nil {
		return nil
	}
	return p.pageHost.Diagram(src, lang)
}
func (p pluginPage) Open(dest string) {
	if p.onLink != nil {
		if isHTTPURL(dest) {
			openPluginLink(dest)
			return
		}
		p.onLink(dest)
		return
	}
	openPluginLink(dest)
}

func (p pluginPage) OpenExternal(dest string) { p.Open(dest) }

// LinkMenu implements mdview.LinkMenuHost for plugin-rendered Markdown.
// It never delegates to pageHost.LinkMenu so plugin Markdown cannot expose
// host file actions or launch non-HTTP(S) OS protocol handlers.
func (p pluginPage) LinkMenu(dest string) []ui.MenuEntry {
	if dest == "" || strings.HasPrefix(dest, "#") {
		return nil
	}
	if isHTTPURL(dest) {
		return []ui.MenuEntry{
			ui.MenuItem(T("Open in browser"), func(ggui.UI) { p.Open(dest) }),
			ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(dest) }),
		}
	}
	if p.onLink != nil {
		return []ui.MenuEntry{
			ui.MenuItem(T("Open link"), func(ggui.UI) { p.onLink(dest) }),
			ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(dest) }),
		}
	}
	if !hasOtherScheme(dest) {
		return nil
	}
	return []ui.MenuEntry{
		ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(dest) }),
	}
}

// missingPluginBlock stands for a plugin's block this node lacks.
func missingPluginBlock(m *model, name string) ggui.Widget {
	rest, ok := strings.CutPrefix(name, "plugin:")
	if !ok {
		return missingBlock(name)
	}
	id, block, ok := strings.Cut(rest, "/")
	if !ok || id == "" || block == "" || !m.storeOpen() {
		return missingBlock(name)
	}
	m.lookUpPlugin(id)
	return ggui.View(m.store.Known, func(known map[string][]*protocol.PluginListing) ggui.Widget {
		var offers []blockview.MissingOffer
		for _, l := range known[id] {
			if l.GetBlocked() != "" || l.GetOtherKey() || l.GetInstalled() != "" || len(offers) >= 3 {
				continue
			}
			registry := l.GetRegistry()
			offers = append(offers, blockview.MissingOffer{
				PluginID:    id,
				Version:     l.GetVersion(),
				Registry:    registryLabel(registry),
				Fingerprint: shortFingerprint(l.GetFingerprint()),
				Busy:        func() bool { return signal.Get(m.store.Busy)[id] },
				Install:     func() { m.installPlugin(protocol.InstallOp, id, registry) },
			})
		}
		if len(offers) == 0 {
			return missingBlock(name)
		}
		return blockview.MissingPluginCard(name, offers)
	})
}

// Thin wrappers delegating to internal/gui/blockview so existing callers
// across internal/gui keep compiling unchanged.

func errorText(err error) string                         { return blockview.ErrorText(err) }
func pluginIcon(name string) *icons.Widget               { return blockview.PluginIcon(name) }
func toneColor(tone string) color.Color                  { return blockview.ToneColor(tone) }
func cmpTone(a, b string) string                         { return blockview.CmpTone(a, b) }
func solidToneColors(tone string) (fill, fg color.Color) { return blockview.SolidToneColors(tone) }
func wcagContrast(a, b color.Color) float64              { return blockview.WCAGContrast(a, b) }
func liftToolbar(t *protocol.UiNode) (toolbar, rest *protocol.UiNode) {
	return blockview.LiftToolbar(t)
}

func renderTreeNodeInstanceIn(m *model, block, scope, instance, pluginID string, form *blockview.Form, root, node *protocol.UiNode, sw *spaceWindowState) ggui.Widget {
	return blockview.RenderTreeNode(guiBlockHost{m: m, sw: sw}, block, scope, instance, pluginID, form, root, node)
}
