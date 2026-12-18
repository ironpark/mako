package gui

import (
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
	form *blockForm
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

func (m *model) saveCachedBlock(name, scope string, feed blockFeed, form *blockForm) {
	m.saveCachedBlockInstance(name, scope, "", feed, form)
}

// saveCachedBlockInstance records feed and form for (name, scope, instance),
// evicting the least recently used idle entries beyond blockCacheCap.
func (m *model) saveCachedBlockInstance(name, scope, instance string, feed blockFeed, form *blockForm) {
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
		c = &cachedBlockState{feed: blockFeed{Scope: scope}, form: newBlockForm()}
		m.insertCachedBlock(k, c)
	} else if c.form == nil {
		c.form = newBlockForm()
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
func (m *model) closeUnownedBlockForm(f *blockForm) {
	if f == nil {
		return
	}
	for _, c := range m.plugins.blockCache {
		if c.form == f {
			return
		}
	}
	f.close()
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
		p := m.spaces()
		tabID := m.activeTabID()
		mainScope := signal.Get(m.chrome.Scope)
		curScope := mainScope.scopeKey
		scopedHere := curScope.Section != "" && (mainScope.Space == "" || mainScope.Space == p.spaceID(p.Space))
		if sw != nil {
			tabID = m.spaceWindowActiveTab(sw)
			curScope = signal.Get(sw.scope)
			scopedHere = curScope.Section != ""
		}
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
			if !scopedHere || curScope.holds(sessionScope(p.Projects, cur)) {
				if pl := placeSession(p.Projects, cur); pl.At >= 0 {
					return protocol.ScopeProject + ":" + p.Projects[pl.At].ID
				}
			}
		}
		if scopedHere {
			if i := projectByID(p.Projects, curScope.Section); i >= 0 {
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
		tabID := m.activeTabID()
		if sw != nil {
			tabID = m.spaceWindowActiveTab(sw)
		}
		sessions := m.sessions.list()
		if isSessionTab(tabID) {
			if _, ok := sessionIn(sessions, tabID); ok {
				return protocol.ScopeSession + ":" + tabID
			}
		}
		return ""

	case protocol.ScopeFolder:
		if sw != nil {
			tabID := m.spaceWindowActiveTab(sw)
			switch tabKindOf(tabID) {
			case tabKindDoc:
				if r := signal.Get(m.layout.Docs)[tabID].Root; r.Path != "" {
					return protocol.FolderScope(m.remoteID(r.Node), r.Path)
				}
			case tabKindDiff:
				if r := signal.Get(m.layout.Diffs)[tabID].Root; r.Path != "" {
					return protocol.FolderScope(m.remoteID(r.Node), r.Path)
				}
			case tabKindPlugin:
				if pt, ok := signal.Get(m.layout.PluginTabs)[tabID]; ok {
					if pt.Root.Path != "" {
						return protocol.FolderScope(m.remoteID(pt.Root.Node), pt.Root.Path)
					}
					if strings.HasPrefix(pt.Scope, protocol.ScopeFolder+":") {
						return pt.Scope
					}
				}
			case tabKindWeb:
				if wt, ok := signal.Get(m.layout.WebTabs)[tabID]; ok && wt.Root.Path != "" {
					return protocol.FolderScope(m.remoteID(wt.Root.Node), wt.Root.Path)
				}
			}
			if cur, ok := sessionIn(m.sessions.list(), tabID); ok {
				if dir := m.sessionRoot(cur); dir != "" {
					return protocol.FolderScope(m.remoteID(cur.GetNodeId()), dir)
				}
			}
			if node, dir, ok := m.scopeKeyLocation(signal.Get(sw.scope), m.spaces()); ok && dir != "" {
				return protocol.FolderScope(m.remoteID(node), dir)
			}
			return ""
		}
		r := m.repoFolder()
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
	initEntry := m.cachedBlock(name, initScope)
	if initEntry == nil || initEntry.form == nil {
		m.saveCachedBlock(name, initScope, blockFeed{Scope: initScope}, newBlockForm())
		initEntry = m.cachedBlock(name, initScope)
	}
	initFeed := initEntry.feed
	if initFeed.Scope != initScope {
		initFeed = blockFeed{Scope: initScope}
	}
	entry := ggui.State(initEntry)
	formOf := func() *blockForm { return signal.Get(entry).form }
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

	body := ggui.Component(func(build ggui.Build) ggui.Widget {
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			scopeKey := read.Get(resolved)
			locale := m.activeLocale()
			isSolo := read.Get(solo)
			params := read.Get(viewerParams)
			gen := blockTreeGen.Add(1)
			cached := m.acquireCachedBlock(name, scopeKey)
			signal.Set(entry, cached)
			if signal.Peek(feed).Scope != scopeKey {
				if cached.feed.Scope == scopeKey {
					signal.Set(feed, cached.feed)
				} else {
					signal.Set(feed, blockFeed{Scope: scopeKey})
				}
			}
			release := func() { m.releaseCachedBlock(cached) }
			if isScoped(blockScope) && scopeKey == "" {
				clearBlockTree(m, name, scopeKey, 0)
				return release // empty-scope: do not open a stream
			}
			if cur := signal.Peek(feed); cur.Scope == scopeKey && cur.Update != nil && cur.Update.GetTree() != nil {
				recordBlockTree(m, name, scopeKey, cur.Update.GetTree(), gen)
			}
			if m.post == nil && watchBlockFunc == nil && watchBlockRequestFunc == nil {
				return release // not started, as under a test without a watch hook
			}
			post := m.post
			if post == nil {
				post = func(fn func()) { fn() }
			}
			ctx, cancel := context.WithCancel(context.Background())
			go m.followBlockInstance(ctx, name, scopeKey, locale, isSolo, viewerInst, params, func(u *protocol.BlockUpdate) {
				post(func() {
					if ctx.Err() != nil {
						return
					}
					recordBlockTree(m, name, scopeKey, u.GetTree(), gen)
					var next blockFeed
					signal.Update(feed, func(f blockFeed) blockFeed {
						next = blockFeed{Update: u, Scope: scopeKey, Seq: f.Seq + 1}
						return next
					})
					if u.GetGone() {
						m.deleteCachedBlock(name, scopeKey)
					} else {
						cached.keepFeed(next)
					}
				})
			})
			return func() {
				cancel()
				clearBlockTree(m, name, scopeKey, gen)
				release()
			}
		})
		return ggui.Reactive(func() ggui.Widget {
			scopeKey := signal.Get(resolved)
			u := currentUpdate()
			st := blockScopeState{BlockScope: blockScope, Pinned: pinned, Key: scopeKey}
			return blockBodyContentIn(m, name, viewerInst, origin, st, u, formOf(), true, at.SpaceWindow)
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

	return blockView{
		Body:           body,
		Tools:          tools,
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
		form := ggui.State(newBlockForm())
		build.OnCleanup(func() { signal.Peek(form).close() })
		build.Effect(func(read ggui.Read) ggui.Cleanup {
			scopeKey := read.Get(resolved)
			locale := m.activeLocale()
			if signal.Peek(feed).Scope != scopeKey {
				signal.Set(feed, blockFeed{Scope: scopeKey})
				old := signal.Peek(form)
				signal.Set(form, newBlockForm())
				old.close()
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
	return blockFrame(m, name, blockOrigin{plugin: id}, title, blockScopeState{}, u, newBlockForm())
}

// blockFrame is a block's frame: a strip naming it and where it comes
// from over what it draws, or how its plugin stands.
func blockFrame(m *model, name string, origin blockOrigin, title string, st blockScopeState, u *protocol.BlockUpdate, form *blockForm) ggui.Widget {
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
func blockBody(m *model, name string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockForm) ggui.Widget {
	return blockBodyContent(m, name, origin, st, u, form, false)
}

// blockBodyContent renders the block's inner body; when liftTB is true, a
// leading toolbar row is stripped because the layout chrome draws it in Tools.
func blockBodyContent(m *model, name string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockForm, liftTB bool) ggui.Widget {
	return blockBodyContentInstance(m, name, "", origin, st, u, form, liftTB)
}

func blockBodyContentInstance(m *model, name, instance string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockForm, liftTB bool) ggui.Widget {
	return blockBodyContentIn(m, name, instance, origin, st, u, form, liftTB, nil)
}

func blockBodyContentIn(m *model, name, instance string, origin blockOrigin, st blockScopeState, u *protocol.BlockUpdate, form *blockForm, liftTB bool, sw *spaceWindowState) ggui.Widget {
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
		form.redraw()
		form.turn()
		renderRoot := tree
		lifted := false
		if liftTB {
			if tb, rest := liftToolbar(tree); tb != nil {
				renderRoot = rest
				lifted = true
			}
		}
		v := newTreeView(m, name, st.Key, form, tree)
		v.plugin = origin.plugin
		v.instance = instance
		v.spaceWindow = sw
		v.animate = true
		if tree.GetFill() {
			content := v.node(renderRoot, false)
			if !(lifted && u.GetChrome() == "toolbar") {
				content = widget.Padding(content, 10, 12)
			}
			rows = append(rows, widget.Expanded(content))
		} else {
			rows = append(rows, widget.Expanded(skin.Scroll(widget.Padding(v.node(renderRoot, false), 10, 2, 10, 12)).Gutter()))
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
	m  *model
	sw *spaceWindowState
}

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
	return h.m.renderBlockBrowser(block, nodeID, rawURL, tabID, variant, height)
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

type graphCtxState struct {
	open  *ggui.StateValue[bool]
	popup *widget.PopupWidget
}

type graphViewState struct {
	inner       *blockview.GraphState
	draggingID  string
	pinnedPos   map[string]ggui.Point
	panX, panY  float64
	zoom        float64
	layoutMode  string
	minimapOpen bool

	lastDraggingID  string
	lastPanX        float64
	lastPanY        float64
	lastZoom        float64
	lastLayoutMode  string
	lastMinimapOpen bool
}

func wrapGraphState(inner *blockview.GraphState) *graphViewState {
	w := &graphViewState{inner: inner}
	w.syncFromInner()
	inner.BeforeAccess = w.syncToInner
	inner.AfterMutate = w.syncFromInner
	return w
}

func (w *graphViewState) syncFromInner() {
	if w == nil || w.inner == nil {
		return
	}
	w.draggingID = w.inner.DraggingID()
	w.pinnedPos = w.inner.PinnedPos()
	w.panX = w.inner.PanX()
	w.panY = w.inner.PanY()
	w.zoom = w.inner.Zoom()
	w.layoutMode = w.inner.LayoutMode()
	w.minimapOpen = w.inner.MinimapOpen()
	w.lastDraggingID = w.draggingID
	w.lastPanX = w.panX
	w.lastPanY = w.panY
	w.lastZoom = w.zoom
	w.lastLayoutMode = w.layoutMode
	w.lastMinimapOpen = w.minimapOpen
}

func (w *graphViewState) syncToInner() {
	if w == nil || w.inner == nil {
		return
	}
	if w.draggingID != w.lastDraggingID {
		w.inner.SetDraggingID(w.draggingID)
		w.lastDraggingID = w.draggingID
	}
	if w.panX != w.lastPanX {
		w.inner.SetPanX(w.panX)
		w.lastPanX = w.panX
	}
	if w.panY != w.lastPanY {
		w.inner.SetPanY(w.panY)
		w.lastPanY = w.panY
	}
	if w.zoom != w.lastZoom {
		w.inner.SetZoom(w.zoom)
		w.lastZoom = w.zoom
	}
	if w.layoutMode != w.lastLayoutMode {
		w.inner.SetLayoutMode(w.layoutMode)
		w.lastLayoutMode = w.layoutMode
	}
	if w.minimapOpen != w.lastMinimapOpen {
		w.inner.SetMinimapOpen(w.minimapOpen)
		w.lastMinimapOpen = w.minimapOpen
	}
}

func (w *graphViewState) peekCtxState(sw *spaceWindowState) *graphCtxState {
	if w == nil || w.inner == nil {
		return nil
	}
	var key any
	if sw != nil {
		key = sw
	}
	cs := w.inner.PeekCtxState(key)
	if cs == nil {
		return nil
	}
	return &graphCtxState{open: cs.Open(), popup: cs.Popup()}
}

type canvasViewState struct {
	inner    *blockview.CanvasState
	panX     float64
	zoom     float64
	lastPanX float64
	lastZoom float64
}

func wrapCanvasState(inner *blockview.CanvasState) *canvasViewState {
	w := &canvasViewState{inner: inner}
	w.syncFromInner()
	inner.BeforeAccess = w.syncToInner
	inner.AfterMutate = w.syncFromInner
	return w
}

func (w *canvasViewState) syncFromInner() {
	if w == nil || w.inner == nil {
		return
	}
	w.panX = w.inner.PanX()
	w.zoom = w.inner.Zoom()
	w.lastPanX = w.panX
	w.lastZoom = w.zoom
}

func (w *canvasViewState) syncToInner() {
	if w == nil || w.inner == nil {
		return
	}
	if w.panX != w.lastPanX {
		w.inner.SetPanX(w.panX)
		w.lastPanX = w.panX
	}
	if w.zoom != w.lastZoom {
		w.inner.SetZoom(w.zoom)
		w.lastZoom = w.zoom
	}
}

type timelineViewState struct {
	inner       *blockview.TimelineState
	zoom        float64
	scrollX     float64
	lastZoom    float64
	lastScrollX float64
}

func wrapTimelineState(inner *blockview.TimelineState) *timelineViewState {
	w := &timelineViewState{inner: inner}
	w.syncFromInner()
	inner.BeforeAccess = w.syncToInner
	inner.AfterMutate = w.syncFromInner
	return w
}

func (w *timelineViewState) syncFromInner() {
	if w == nil || w.inner == nil {
		return
	}
	w.zoom = w.inner.Zoom()
	w.scrollX = w.inner.ScrollX()
	w.lastZoom = w.zoom
	w.lastScrollX = w.scrollX
}

func (w *timelineViewState) syncToInner() {
	if w == nil || w.inner == nil {
		return
	}
	if w.zoom != w.lastZoom {
		w.inner.SetZoom(w.zoom)
		w.lastZoom = w.zoom
	}
	if w.scrollX != w.lastScrollX {
		w.inner.SetScrollX(w.scrollX)
		w.lastScrollX = w.scrollX
	}
}

type blockForm struct {
	inner     *blockview.Form
	graphs    map[string]*graphViewState
	canvases  map[string]*canvasViewState
	timelines map[string]*timelineViewState
}

func newBlockForm() *blockForm {
	f := &blockForm{
		inner:     blockview.NewForm(),
		graphs:    map[string]*graphViewState{},
		canvases:  map[string]*canvasViewState{},
		timelines: map[string]*timelineViewState{},
	}
	f.inner.OnGraphState = func(id string, st *blockview.GraphState) {
		f.graphs[id] = wrapGraphState(st)
	}
	f.inner.OnCanvasState = func(id string, st *blockview.CanvasState) {
		f.canvases[id] = wrapCanvasState(st)
	}
	f.inner.OnTimelineState = func(id string, st *blockview.TimelineState) {
		f.timelines[id] = wrapTimelineState(st)
	}
	return f
}

func (f *blockForm) ensureInner() *blockview.Form {
	if f == nil {
		return nil
	}
	if f.inner == nil {
		*f = *newBlockForm()
	}
	return f.inner
}

func (f *blockForm) redraw() { f.ensureInner().Redraw() }
func (f *blockForm) turn()   { f.ensureInner().Turn() }

// close stops what the form runs in the background; see blockview.Form.Close.
func (f *blockForm) close() {
	if f != nil && f.inner != nil {
		f.inner.Close()
	}
}
func (f *blockForm) field(id, given string) *ggui.StateValue[string] {
	return f.ensureInner().Field(id, given)
}
func (f *blockForm) values() map[string]string { return f.ensureInner().Values() }

type treeView struct {
	m           *model
	block       string
	scope       string
	instance    string
	plugin      string
	spaceWindow *spaceWindowState
	openSession func(string)
	form        *blockForm
	animate     bool
	onEvent     func(block, node, kind, value string, values map[string]string)

	inner *blockview.TreeView
	root  *protocol.UiNode
}

func newTreeView(m *model, block, scope string, form *blockForm, root *protocol.UiNode) *treeView {
	v := &treeView{
		m:     m,
		block: block,
		scope: scope,
		form:  form,
		root:  root,
	}
	v.inner = blockview.NewTreeView(guiBlockHost{m: m}, block, scope, form.ensureInner(), root)
	return v
}

func (v *treeView) ensureInner(n *protocol.UiNode) *blockview.TreeView {
	host := guiBlockHost{m: v.m, sw: v.spaceWindow}
	if v.inner == nil {
		root := v.root
		if root == nil {
			root = n
		}
		v.inner = blockview.NewTreeView(host, v.block, v.scope, v.form.ensureInner(), root)
	} else {
		v.inner.SetHost(host)
	}
	v.inner.SetInstance(v.instance)
	v.inner.SetPlugin(v.plugin)
	v.inner.SetAnimate(v.animate)
	v.inner.SetOnEvent(v.onEvent)
	v.inner.SetOpenSession(v.openSession)
	return v.inner
}

func (v *treeView) node(n *protocol.UiNode, inLine bool) ggui.Widget {
	return v.ensureInner(n).Node(n, inLine)
}

func (v *treeView) nodeWith(n *protocol.UiNode, inLine, bare bool) ggui.Widget {
	return v.ensureInner(n).NodeWith(n, inLine, bare)
}

func renderTreeNodeInstanceIn(m *model, block, scope, instance, pluginID string, form *blockForm, root, node *protocol.UiNode, sw *spaceWindowState) ggui.Widget {
	return blockview.RenderTreeNode(guiBlockHost{m: m, sw: sw}, block, scope, instance, pluginID, form.ensureInner(), root, node)
}

type pluginGraphCanvas struct {
	m           *model
	spaceWindow *spaceWindowState
	state       *graphViewState
	nodes       []*protocol.UiGraphNode
}

func (c *pluginGraphCanvas) openNodeContextMenu(nd *protocol.UiGraphNode, at ggui.Point) bool {
	var st *blockview.GraphState
	if c.state != nil {
		st = c.state.inner
	}
	return blockview.OpenGraphNodeContextMenu(guiBlockHost{m: c.m, sw: c.spaceWindow}, st, c.nodes, nd, at)
}

func (c *pluginGraphCanvas) triggerDoubleTap(nodeID string) {
	var st *blockview.GraphState
	if c.state != nil {
		st = c.state.inner
	}
	blockview.TriggerGraphDoubleTap(guiBlockHost{m: c.m, sw: c.spaceWindow}, st, c.nodes, nodeID)
}
