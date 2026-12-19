package gui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// postQueue stands in for the window's Post: the test drains it on the
// probe's goroutine, as the window runs posted work on its UI goroutine.
type postQueue struct {
	mu     sync.Mutex
	posted []func()
}

func (q *postQueue) post(fn func()) {
	q.mu.Lock()
	q.posted = append(q.posted, fn)
	q.mu.Unlock()
}

func (q *postQueue) drain() {
	for {
		q.mu.Lock()
		batch := q.posted
		q.posted = nil
		q.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		for _, fn := range batch {
			fn()
		}
	}
}

// A scoped block switching Scope A -> B -> A draws each scope with a form of
// its own: B starts fresh, and A comes back with its fields and widget
// state as they were left, neither reset by the switch nor touched by B.
func TestPluginBlockScopeSwitchKeepsEachScopesForm(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")
	const name = "plugin:kanban/board"
	tree := &protocol.UiNode{Id: "/root", Kind: "column", Children: []*protocol.UiNode{
		{Id: "/status", Kind: "text", Text: "Board ready"},
		{Id: "/q", Kind: "textarea", Placeholder: "Query", Change: true},
		{Id: "/more", Kind: "collapsible", Text: "Details", Children: []*protocol.UiNode{
			{Id: "/more/body", Kind: "text", Text: "Hidden detail"},
		}},
	}}
	prev := watchBlockFunc
	watchBlockFunc = func(ctx context.Context, block, scope, _ string, _ bool, fn func(*protocol.BlockUpdate)) error {
		fn(&protocol.BlockUpdate{Block: block, Scope: scope, Title: "Board", State: protocol.PluginRunning, Tree: tree})
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { watchBlockFunc = prev })

	var q postQueue
	m := newModel(config.Default(), "")
	m.post = q.post
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{{ID: "sp1", Name: "Work"}},
		Projects: []project{
			{ID: "alpha", Name: "Alpha", Roots: []projectRoot{{Locations: []fileRoot{{Node: "n1", Path: "/src/alpha"}}}}},
			{ID: "beta", Name: "Beta", Roots: []projectRoot{{Locations: []fileRoot{{Node: "n1", Path: "/src/beta"}}}}},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-alpha", Agent: "claude", NodeId: "n1", Project: "/src/alpha"},
		{Id: "s-beta", Agent: "claude", NodeId: "n1", Project: "/src/beta"},
	})
	// Focusing a session follows its project: the block's scope.
	show := func(project string) { signal.Set(m.layout.Selected, "s-"+project) }
	show("alpha")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return pluginBlockView(m, name, "kanban", "Board", protocol.ScopeProject, nil, blockPlace{}).Body
	}, ggui.Sz(480, 320))
	defer p.Close()
	waitFor := func(what string, cond func(sem string) bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			q.drain()
			p.Frame()
			sem := p.Semantics().String()
			if cond(sem) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never shown:\n%s", what, sem)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	shows := func(s string) func(string) bool { return func(sem string) bool { return strings.Contains(sem, s) } }
	formOf := func(scope string) *blockview.Form {
		t.Helper()
		c := m.cachedBlock(name, scope)
		if c == nil || c.form == nil {
			t.Fatalf("no cached form for %s", scope)
		}
		return c.form
	}

	// Scope A: type a draft, open a section (a local) and move a graph's camera.
	waitFor("alpha's tree", shows("Board ready"))
	alpha := formOf("project:alpha")
	signal.Set(alpha.Field("/q", ""), "alpha draft")
	alphaGraph := alpha.GraphState("/g")
	alphaGraph.SetPanX(42)
	waitFor("alpha's draft", shows("alpha draft"))
	p.Tap("Details")
	waitFor("alpha's open section", shows("Hidden detail"))

	// Scope B starts with a fresh form of its own.
	show("beta")
	waitFor("beta's tree", func(sem string) bool {
		return strings.Contains(sem, "Board ready") && !strings.Contains(sem, "alpha draft") && !strings.Contains(sem, "Hidden detail")
	})
	beta := formOf("project:beta")
	if beta == alpha {
		t.Fatal("scopes A and B share a form")
	}
	if betaGraph := beta.GraphState("/g"); betaGraph == alphaGraph || betaGraph.PanX() != 0 {
		t.Fatalf("scope B inherited A's graph state: same=%v panX=%v", betaGraph == alphaGraph, betaGraph.PanX())
	}
	signal.Set(beta.Field("/q", ""), "beta draft")
	waitFor("beta's draft", shows("beta draft"))
	if got := signal.Peek(alpha.Field("/q", "")); got != "alpha draft" {
		t.Fatalf("switching to B changed A's draft to %q", got)
	}

	// Back to Scope A: its own form, as it was left.
	show("alpha")
	waitFor("alpha's draft and open section again", func(sem string) bool {
		return strings.Contains(sem, "alpha draft") && strings.Contains(sem, "Hidden detail") && !strings.Contains(sem, "beta draft")
	})
	if got := formOf("project:alpha"); got != alpha {
		t.Fatal("scope A came back with a different form")
	}
	if got := alpha.GraphState("/g"); got != alphaGraph || got.PanX() != 42 {
		t.Fatalf("scope A's graph state was replaced or reset: same=%v panX=%v", got == alphaGraph, got.PanX())
	}
	if got := signal.Peek(beta.Field("/q", "")); got != "beta draft" {
		t.Fatalf("returning to A changed B's draft to %q", got)
	}
	if a, b := m.cachedBlock(name, "project:alpha"), m.cachedBlock(name, "project:beta"); a.pins != 1 || b.pins != 0 {
		t.Fatalf("pins: alpha=%d beta=%d, want the shown scope alone pinned", a.pins, b.pins)
	}
}

// The block cache keeps at most blockCacheCap idle entries, evicting the
// least recently used and closing their forms; entries on screen are never
// evicted, and a form another entry still owns is not closed.
func TestPluginBlockCacheEvictsLeastRecentlyUsed(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")
	m := newModel(config.Default(), "")

	// A form whose graph has been drawn holds a context-menu state per
	// window; closing the form tears it down.
	graphTree := &protocol.UiNode{Id: "/root", Kind: "column", Children: []*protocol.UiNode{{
		Id: "/g", Kind: "graph",
		GraphNodes: []*protocol.UiGraphNode{{Id: "a"}, {Id: "b"}},
		GraphEdges: []*protocol.UiGraphEdge{{From: "a", To: "b"}},
	}}}
	drawnForm := func() *blockview.Form {
		f := blockview.NewForm()
		u := &protocol.BlockUpdate{Block: "plugin:x/y", State: protocol.PluginRunning, Tree: graphTree}
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return blockBody(m, "plugin:x/y", blockOrigin{plugin: "x"}, blockScopeState{}, u, f)
		}, ggui.Sz(400, 300))
		p.Frame()
		p.Close()
		if f.GraphState("/g").PeekCtxState(nil) == nil {
			t.Fatal("drawing the graph left no state to tear down")
		}
		return f
	}
	closed := func(f *blockview.Form) bool { return f.GraphState("/g").PeekCtxState(nil) == nil }

	scope := func(i int) string { return fmt.Sprintf("project:p%d", i) }
	pinned := m.acquireCachedBlock("plugin:demo/live", "project:live")
	pinnedForm := pinned.form
	oldest := drawnForm()
	m.saveCachedBlock("plugin:demo/b", scope(0), blockFeed{Scope: scope(0)}, oldest)
	shared := drawnForm()
	m.saveCachedBlock("plugin:demo/b", scope(1), blockFeed{Scope: scope(1)}, shared)
	m.saveCachedBlock("plugin:demo/b", scope(2), blockFeed{Scope: scope(2)}, shared)
	touched := drawnForm()
	m.saveCachedBlock("plugin:demo/b", scope(3), blockFeed{Scope: scope(3)}, touched)
	for i := 4; len(m.plugins.blockCache) < blockCacheCap; i++ {
		m.saveCachedBlock("plugin:demo/b", scope(i), blockFeed{Scope: scope(i)}, blockview.NewForm())
	}
	if len(m.plugins.blockCache) != blockCacheCap {
		t.Fatalf("cache holds %d before reaching the cap", len(m.plugins.blockCache))
	}
	m.cachedBlock("plugin:demo/b", scope(3)) // a use: no longer among the oldest

	// Three more entries evict the three least recently used idle ones:
	// scope 0 and both entries sharing one form; scope 3 was just used and
	// the pinned entry is on screen, so the next oldest go after them.
	for i := range 3 {
		m.saveCachedBlock("plugin:demo/more", scope(i), blockFeed{Scope: scope(i)}, blockview.NewForm())
	}
	if n := len(m.plugins.blockCache); n != blockCacheCap {
		t.Fatalf("cache holds %d entries, want the cap %d", n, blockCacheCap)
	}
	for i := range 3 {
		if m.plugins.blockCache[blockCacheKey{block: "plugin:demo/b", scope: scope(i)}] != nil {
			t.Fatalf("least recently used entry %s survived", scope(i))
		}
	}
	if !closed(oldest) || !closed(shared) {
		t.Fatalf("evicted forms not closed: oldest=%v shared=%v", closed(oldest), closed(shared))
	}
	if m.plugins.blockCache[blockCacheKey{block: "plugin:demo/b", scope: scope(3)}] == nil || closed(touched) {
		t.Fatal("recently used entry was evicted")
	}
	if m.cachedBlock("plugin:demo/live", "project:live") != pinned || pinned.form != pinnedForm {
		t.Fatal("pinned entry was evicted")
	}

	// A form shared by two entries is closed only when the last goes.
	both := drawnForm()
	m.saveCachedBlock("plugin:demo/shared", "a", blockFeed{Scope: "a"}, both)
	m.saveCachedBlock("plugin:demo/shared", "b", blockFeed{Scope: "b"}, both)
	m.deleteCachedBlock("plugin:demo/shared", "a")
	if closed(both) {
		t.Fatal("form closed while another entry still owns it")
	}
	m.deleteCachedBlock("plugin:demo/shared", "b")
	if !closed(both) {
		t.Fatal("form not closed when its last entry went")
	}

	// A pinned entry deleted (its block gone) forgets its feed but keeps the
	// form the live view draws; released, it is evictable again.
	pinned.feed = blockFeed{Scope: "project:live", Seq: 7}
	m.deleteCachedBlock("plugin:demo/live", "project:live")
	if c := m.cachedBlock("plugin:demo/live", "project:live"); c != pinned || c.form != pinnedForm || c.feed.Seq != 0 {
		t.Fatalf("deleting a pinned entry dropped it or kept its feed: %+v", c)
	}
	m.releaseCachedBlock(pinned)
	m.evictCachedBlock("plugin:demo/live")
	if m.cachedBlock("plugin:demo/live", "project:live") != nil {
		t.Fatal("released entry survived eviction of its block")
	}
}

// A block evicted from the cache while its view is still on screen (its
// plugin removed, its stack closed) keeps drawing its form, and goes with
// its view: reopened, the block starts fresh.
func TestPluginBlockEvictedWhileMountedGoesWithItsView(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")
	const name = "plugin:demo/panel"
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return pluginBlockView(m, name, "demo", "Panel", "", nil, blockPlace{}).Body
	}, ggui.Sz(320, 200))
	for range 3 {
		p.Frame()
	}
	c := m.cachedBlock(name, "")
	if c == nil || c.pins != 1 {
		t.Fatalf("mounted view did not pin its entry: %+v", c)
	}
	form := c.form
	signal.Set(form.Field("/q", ""), "draft")

	m.evictCachedBlock(name)
	if got := m.cachedBlock(name, ""); got != c || got.form != form || signal.Peek(form.Field("/q", "")) != "draft" {
		t.Fatal("evicting a block on screen took the form from under its view")
	}

	p.Close() // the view goes, and with it the evicted entry
	if got := m.cachedBlock(name, ""); got != nil {
		t.Fatalf("evicted entry outlived its view: %+v", got)
	}

	p2 := ggui.ProbeBuilder(func() ggui.Widget {
		return pluginBlockView(m, name, "demo", "Panel", "", nil, blockPlace{}).Body
	}, ggui.Sz(320, 200))
	defer p2.Close()
	p2.Frame()
	fresh := m.cachedBlock(name, "")
	if fresh == nil || fresh.form == form || signal.Peek(fresh.form.Field("/q", "")) != "" {
		t.Fatal("reopened block came back with the evicted form")
	}
}

func TestPluginTabPinsCachedBlockWhileMounted(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")
	const block = "plugin:demo/tab"
	m := newModel(config.Default(), "")
	tabID := pluginTabID(block, "k1")
	signal.Set(m.layout.PluginTabs, map[string]pluginTab{
		tabID: {Block: block, PluginID: "demo", Key: "k1", Scope: "project:p1", Title: "Demo"},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return pluginTabView(m, tabID)
	}, ggui.Sz(320, 200))
	for range 3 {
		p.Frame()
	}
	c := m.cachedBlockInstance(block, "project:p1", "k1")
	if c == nil || c.pins != 1 {
		t.Fatalf("mounted plugin tab did not pin its cache entry: %+v", c)
	}
	form := c.form
	signal.Set(form.Field("/note", ""), "keep-me")

	// Flooding the cache past blockCacheCap must never evict an open plugin tab.
	for i := range blockCacheCap + 10 {
		m.saveCachedBlock("plugin:other/idle", fmt.Sprintf("project:%d", i), blockFeed{}, blockview.NewForm())
	}
	if got := m.cachedBlockInstance(block, "project:p1", "k1"); got != c || got.form != form || signal.Peek(form.Field("/note", "")) != "keep-me" {
		t.Fatal("open plugin tab cache entry was evicted under LRU pressure")
	}

	p.Close()
	if c.pins != 0 {
		t.Fatalf("closed plugin tab left %d pins", c.pins)
	}
}
