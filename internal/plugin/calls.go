package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/uiblock"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// invoke calls the prelude's method in the runtime, under a budget, and
// deals with what went wrong: a limit gone over stops the plugin; its
// own errors, enough of them in a row, do too. gesture says the call
// answers the user, so that it may open a link.
func (p *plugin) invoke(method string, gesture bool, args ...any) (string, error) {
	if p.rt == nil {
		return "", errors.New("the plugin is not running")
	}
	b, finish := p.newInvocationBudget(gesture)
	out, err := p.rt.invoke(b, method, args...)
	finish()
	if !p.isInBackground() {
		p.lastUsed = time.Now()
	}
	err = classify(b, err)
	if p.m.ctx.Err() != nil {
		return out, err
	}
	var over *limitError
	switch {
	case errors.As(err, &over):
		p.kill(over.msg)
	case method == "load" || method == "event" || method == "command" || method == "sessionEvent" || method == "callTool" || method == "gitDone" || method == "forgeDone" || method == "tick":
		p.count(&p.failures, "calls", err)
	}
	return out, err
}

// count counts a call's failure in a row of them, stopping the plugin at
// Limits.Failures, or ends the row on a success. Its handlers' calls and
// its renders are counted apart, so that one kind working does not hide
// the other failing every time.
func (p *plugin) count(n *int, what string, err error) {
	if err == nil {
		*n = 0
		return
	}
	*n++
	if *n >= p.m.lim.Failures {
		p.kill(fmt.Sprintf("its %s failed %d times in a row, the last with: %v", what, *n, err))
	}
}

// evictInstances removes LRU-evicted (block, scope, instID) states from both
// saved state and the live plugin runtime.
func (p *plugin) evictInstances(keys []string) {
	p.mu.Lock()
	p.releaseEvictedWatchesLocked(keys)
	p.mu.Unlock()
	for _, key := range keys {
		delete(p.saved, key)
		if p.rt != nil {
			blockID, scopeKey, instID := splitInstanceFull(key)
			_, _ = p.invoke("evict", false, blockID, runtimeStateKey(scopeKey, instID))
		}
	}
}

// render draws each block instance again, keeping the last tree that read when
// a render fails. During background calls, stale closed instances (subs == 0)
// are skipped so background ticks never re-render unwatched panels.
func (p *plugin) renderAll() {
	bg := p.isInBackground()
	p.mu.Lock()
	keys := make([]string, 0, len(p.inst))
	for key, in := range p.inst {
		if bg && in.subs <= 0 {
			continue
		}
		keys = append(keys, key)
	}
	p.mu.Unlock()
	slices.Sort(keys)
	for _, key := range keys {
		if p.rt == nil {
			return
		}
		p.render(key)
	}
}

// renderMatching re-renders watched instances matching scopeKey (plus global
// instances and any explicit extraKeys). When scopeKey == "", every instance is
// re-rendered (preserving global command/event behavior). During background
// calls, closed cached instances (subs == 0) are strictly skipped.
func (p *plugin) renderMatching(scopeKey string, extraKeys ...string) {
	if scopeKey == "" {
		p.renderAll()
		return
	}
	bg := p.isInBackground()
	p.mu.Lock()
	keys := make([]string, 0, len(p.inst))
	for key, in := range p.inst {
		if bg && in.subs <= 0 {
			continue
		}
		if slices.Contains(extraKeys, key) || (in.subs > 0 && (in.scopeKey == scopeKey || in.scopeKey == "")) {
			keys = append(keys, key)
		}
	}
	p.mu.Unlock()
	slices.Sort(keys)
	for _, key := range keys {
		if p.rt == nil {
			return
		}
		p.render(key)
	}
}

func (p *plugin) render(key string) {
	p.mu.Lock()
	in, ok := p.inst[key]
	if !ok {
		p.mu.Unlock()
		return
	}
	blockID, scopeKey, instID, params, locale, standalone := in.id, in.scopeKey, in.instID, in.params, in.locale, in.standaloneLocked()
	p.mu.Unlock()
	sc := p.resolveScopeForPlugin(scopeKey)
	sc.Locale = normalizeLocale(locale)
	sc.View = View{Standalone: standalone}
	sc.Tab = tabContextFor(instID, params)
	ctxJSON := marshalScopeContext(sc)
	stateKey := runtimeStateKey(scopeKey, instID)
	prevInst := p.setActiveInstance(key)
	out, err := p.invoke("render", false, blockID, stateKey, ctxJSON)
	p.setActiveInstance(prevInst)
	var t *uiblock.Tree
	var over *limitError
	if err == nil {
		t, err = uiblock.Read([]byte(out))
	}
	if !errors.As(err, &over) && p.rt != nil {
		p.count(&p.renderFailures, "renders", err)
	}
	p.mu.Lock()
	if in, ok := p.inst[key]; ok {
		if err != nil {
			in.err = "render: " + err.Error()
		} else {
			in.tree, in.err = t, ""
		}
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
}

// setErr notes the last call's error on a block instance.
func (p *plugin) setErr(key string, err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if in, ok := p.inst[key]; ok {
		in.err = err.Error()
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
}

// show readies a block instance a stream watches: the runtime up, the block
// loaded and drawn.
func (p *plugin) show(key string) {
	if err := p.ensure(); err != nil {
		p.bump()
		return
	}
	p.mu.Lock()
	in, ok := p.inst[key]
	p.mu.Unlock()
	if !ok {
		return
	}
	if !in.loaded {
		p.load(in)
	}
	p.renderMatching(in.scopeKey, key)
}

// showAll readies every block instance a stream watches.
func (p *plugin) showAll() {
	p.mu.Lock()
	var keys []string
	for key, in := range p.inst {
		if in.subs > 0 {
			keys = append(keys, key)
		}
	}
	p.mu.Unlock()
	slices.Sort(keys)
	for _, key := range keys {
		p.show(key)
	}
	if len(keys) == 0 && p.rt != nil && p.ensure() == nil {
		p.renderAll()
	}
}

// parseRefreshDuration converts a block's refresh getter output (seconds) into
// a clamped host refresh duration (0 when periodic refresh is disabled).
func parseRefreshDuration(raw string) time.Duration {
	secs, _ := strconv.ParseFloat(raw, 64)
	if secs > 0 && !math.IsInf(secs, 0) {
		return max(time.Duration(min(secs, 86400)*float64(time.Second)), minRefresh)
	}
	return 0
}

// updateRefresh re-reads a block's refresh getter and updates in.refresh.
func (p *plugin) updateRefresh(in *instance) {
	if p.rt == nil {
		return
	}
	r, err := p.invoke("refresh", false, in.id)
	if err != nil {
		return
	}
	refresh := parseRefreshDuration(r)
	p.mu.Lock()
	in.refresh = refresh
	p.mu.Unlock()
}

// syncWatchedRefresh refreshes in.refresh for every watched, loaded block
// instance so transitions triggered by handlers or loads take effect
// immediately on the host timer.
func (p *plugin) syncWatchedRefresh() {
	if p.rt == nil {
		return
	}
	p.mu.Lock()
	var watched []*instance
	for _, in := range p.inst {
		if in.subs > 0 && in.loaded {
			watched = append(watched, in)
		}
	}
	p.mu.Unlock()
	if len(watched) == 0 {
		return
	}
	byBlock := make(map[string]time.Duration)
	for _, in := range watched {
		if p.rt == nil {
			return
		}
		d, ok := byBlock[in.id]
		if !ok {
			r, err := p.invoke("refresh", false, in.id)
			if err != nil {
				continue
			}
			d = parseRefreshDuration(r)
			byBlock[in.id] = d
		}
		p.mu.Lock()
		in.refresh = d
		p.mu.Unlock()
	}
}

// BlockRefresh returns the periodic refresh interval currently scheduled by the
// host for a block instance (0 when inactive or not yet loaded).
func (m *Manager) BlockRefresh(name, scope string) time.Duration {
	id, block, ok := splitBlock(name)
	if !ok {
		return 0
	}
	p, ok := m.plugin(id)
	if !ok {
		return 0
	}
	key := instanceKeyOf(block, scope, "")
	p.mu.Lock()
	defer p.mu.Unlock()
	if in, ok := p.inst[key]; ok {
		return in.refresh
	}
	return 0
}

// load runs a block instance's load hook with its ScopeContext.
func (p *plugin) load(in *instance) {
	p.mu.Lock()
	in.loading = true
	in.dirty = false
	locale, standalone, instID, params := in.locale, in.standaloneLocked(), in.instID, in.params
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		in.loading = false
		requeue := in.dirty && in.subs > 0
		p.mu.Unlock()
		if requeue {
			p.post(func() { p.reloadInstance(in.key) })
		}
	}()
	p.mu.Lock()
	in.loaded, in.lastLoad = true, time.Now()
	p.mu.Unlock()
	p.updateRefresh(in)
	if p.rt == nil {
		return
	}
	sc := p.resolveScopeForPlugin(in.scopeKey)
	sc.Locale = normalizeLocale(locale)
	sc.View = View{Standalone: standalone}
	sc.Tab = tabContextFor(instID, params)
	ctxJSON := marshalScopeContext(sc)
	stateKey := runtimeStateKey(in.scopeKey, instID)
	prevInst := p.setActiveInstance(in.key)
	_, err := p.invoke("load", false, in.id, stateKey, ctxJSON)
	p.setActiveInstance(prevInst)
	p.updateRefresh(in)
	if err != nil {
		p.setErr(in.key, fmt.Errorf("load: %w", err))
		return
	}
	p.mu.Lock()
	in.err = ""
	in.lastLoad = time.Now()
	p.mu.Unlock()
	p.syncBackground()
}

// tick stops an idle runtime, runs scheduled background ticks, and loads again
// the blocks that showing ask to be loaded every so often.
func (p *plugin) tick() {
	p.expireAsk(time.Now())
	if p.m.ctx.Err() != nil {
		return
	}
	if bgInt := p.bgInterval(); bgInt > 0 && p.hasUnwatchedBackgroundScope() && (p.lastBgTick.IsZero() || time.Since(p.lastBgTick) >= bgInt) {
		p.runBackgroundTick(bgInt)
	}
	if p.rt == nil {
		return
	}
	if !p.watched() {
		if p.installStatus().Blocked != "" {
			_ = p.ensure() // closes it
			return
		}
		if time.Since(p.lastUsed) > p.m.lim.Idle {
			p.sleep("idle")
		}
		return
	}
	p.mu.Lock()
	var due []*instance
	for _, in := range p.inst {
		if in.subs > 0 && in.loaded && in.refresh > 0 && time.Since(in.lastLoad) >= in.refresh {
			due = append(due, in)
		}
	}
	p.mu.Unlock()
	if len(due) == 0 || p.ensure() != nil {
		return
	}
	for _, in := range due {
		p.load(in)
		if p.rt != nil {
			p.render(in.key)
		}
	}
}

// afterCall shows what a call did, then loads the blocks it asked to be
// loaded again and shows them as loaded: re-rendering watched instances
// matching scopeKey (plus global blocks and extraKeys) before and after. A
// load waits on git or a forge, and what the call changed (a tab picked, a
// spinner shown) should not wait with it.
func (p *plugin) afterCall(scopeKey string, extraKeys ...string) {
	if p.rt == nil {
		return
	}
	p.syncBackground()
	if p.rt == nil {
		return
	}
	if !p.watched() && len(extraKeys) == 0 {
		return
	}
	var loads []*instance
	if out, err := p.invoke("takeReloads", false); err == nil {
		var reloads []struct {
			ID    string `json:"id"`
			Scope string `json:"scope"`
		}
		_ = json.Unmarshal([]byte(out), &reloads)
		for _, r := range reloads {
			rScope, rInst := splitRuntimeStateKey(r.Scope)
			k := instanceKeyOf(r.ID, rScope, rInst)
			p.mu.Lock()
			in, ok := p.inst[k]
			watched := ok && in.subs > 0
			p.mu.Unlock()
			if ok && (!p.isInBackground() || watched) && !slices.Contains(loads, in) {
				loads = append(loads, in)
				extraKeys = append(extraKeys, k)
			}
		}
	}
	p.renderMatching(scopeKey, extraKeys...)
	if len(loads) == 0 {
		p.syncWatchedRefresh()
		return
	}
	for _, in := range loads {
		if p.rt == nil {
			return
		}
		p.load(in)
	}
	if p.rt != nil {
		p.renderMatching(scopeKey, extraKeys...)
		p.syncWatchedRefresh()
	}
}

// isLocalDiskHostMethod reports whether a Host API method reads or writes
// local plugin/project files or SQLite state. Such calls are fast, bounded
// local I/O that must be fenced against runtime teardown, DB close, and
// plugin disown, whereas external calls (forge, http, git, agents, decision)
// are not gated so shutdown never blocks on stalled remote hosts.
func isLocalDiskHostMethod(method string) bool {
	prefix, _, ok := strings.Cut(method, ".")
	if !ok {
		return false
	}
	switch prefix {
	case "storage", "db", "datafs", "secrets", "settings", "files":
		return true
	case "sessions":
		return method == "sessions.subscribe" || method == "sessions.unsubscribe"
	default:
		return false
	}
}

// bridge answers a call of the Host API from the runtime.
func (p *plugin) bridge(ctx context.Context, method string, req []byte) ([]byte, error) {
	return p.bridgeForGen(0, ctx, method, req)
}

func (p *plugin) bridgeForGen(gen uint64, ctx context.Context, method string, req []byte) ([]byte, error) {
	// The v1 watch handlers read the mount inside their synchronous registry
	// operation. Keep that mount stable from token validation through dispatch.
	if method == "git.watch" || method == "git.unwatch" {
		p.mountMu.RLock()
		defer p.mountMu.RUnlock()
	}
	if t := tokenFromContext(ctx); t != nil {
		if _, live := invocationFromContext(ctx); t.p != p || !live {
			return nil, &HostError{Code: ErrCanceled, Message: "the host invocation has ended", Cause: context.Canceled}
		}
	}
	// These v1 handlers still check the current gesture internally. Admission
	// against the caller's own token prevents a delayed call borrowing one.
	switch method {
	case "git.draftText":
		if err := checkGesture(ctx, GestureLocal); err != nil {
			return nil, fmt.Errorf("%s %w", method, err)
		}
	case "git.run", "forge.run":
		if err := checkGesture(ctx, GestureAny); err != nil {
			return nil, fmt.Errorf("%s %w", method, err)
		}
	}
	if isLocalDiskHostMethod(method) {
		p.dataMu.RLock()
		if p.dataClosed || (gen != 0 && p.dataGen != gen) || ctx.Err() != nil {
			p.dataMu.RUnlock()
			return nil, cmp.Or(ctx.Err(), context.Canceled)
		}
		defer p.dataMu.RUnlock()
	}
	return hostapi.Dispatch(ctx, pluginGrants{p: p}, &host{p: p}, method, req)
}
