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
	"google.golang.org/protobuf/encoding/protojson"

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
	b, finish := p.newInvocationBudget(method, gesture)
	out, err := p.rt.invoke(b, method, args...)
	if err == nil && hasEnvelope(method) {
		out, err = p.applyEffects(b, p.activeInstance, out)
	}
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
	case p.refreshing && err != nil:
		// Tried again at its next time, an outage does not stop the plugin.
	case method == "load" || method == "event" || method == "command" || method == "callTool" || method == "tick":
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
	if p.m.ctx.Err() != nil {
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
		p.mu.Lock()
		live := p.inst[key]
		p.mu.Unlock()
		if b := p.mailbox; b != nil {
			b.mu.Lock()
			for _, s := range b.subs {
				if s.block != nil && s.block.instance.key == key && s.block.instance != live {
					b.removeBlockRouteLocked(s)
				}
			}
			b.mu.Unlock()
		}
		if live != nil {
			continue
		}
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
		if p.rt == nil || p.m.ctx.Err() != nil {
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
		if p.rt == nil || p.m.ctx.Err() != nil {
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
	if p.m.ctx.Err() != nil {
		return
	}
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
	gen := in.mountGen
	in.loaded = false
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
			p.enqueueControl(func() { p.reloadInstance(in.key) })
		}
	}()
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
	p.mu.Lock()
	in.lastLoad = time.Now()
	if err == nil {
		in.err = ""
		in.loaded = in.mountGen == gen && (in.subs > 0 || gen == 0)
	}
	p.mu.Unlock()
	if err != nil {
		p.setErr(in.key, fmt.Errorf("load: %w", err))
		return
	}
	p.syncBackground()
}

// tick stops an idle runtime, runs scheduled background ticks, and loads again
// the blocks that showing ask to be loaded every so often, whether or not
// their last load failed.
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
		if in.subs > 0 && in.refresh > 0 && time.Since(in.lastLoad) >= in.refresh {
			due = append(due, in)
		}
	}
	p.mu.Unlock()
	if len(due) == 0 || p.ensure() != nil {
		return
	}
	p.refreshing = true
	defer func() { p.refreshing = false }()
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
	p.finishCall(func(keys []string) { p.renderMatching(scopeKey, keys...) }, extraKeys)
}
func (p *plugin) afterBlockEvent(key string) {
	p.finishCall(p.renderInstances, []string{key})
}
func (p *plugin) renderInstances(keys []string) {
	for _, key := range keys {
		if p.rt == nil {
			return
		}
		p.render(key)
	}
}

func (p *plugin) finishCall(draw func([]string), extraKeys []string) {
	if p.rt == nil {
		return
	}
	p.syncBackground()
	if p.rt == nil {
		return
	}
	reloads := p.pendingReloads
	p.pendingReloads = nil
	bg := p.isInBackground()
	p.mu.Lock()
	drawNeeded := len(extraKeys) > 0 || p.watchedLocked()
	var loads []*instance
	for _, r := range reloads {
		rScope, rInst := splitRuntimeStateKey(r.Scope)
		k := instanceKeyOf(r.BlockId, rScope, cmp.Or(r.InstanceId, rInst))
		in, ok := p.inst[k]
		watched := ok && in.subs > 0
		closedMount := ok && !watched && in.mountGen > 0
		if closedMount {
			in.loaded = false
		}
		if ok && !closedMount && (!bg || watched) && !slices.Contains(loads, in) {
			loads = append(loads, in)
			if !slices.Contains(extraKeys, k) {
				extraKeys = append(extraKeys, k)
			}
		}
	}
	p.mu.Unlock()
	if !drawNeeded {
		return
	}
	draw(extraKeys)
	if len(loads) == 0 {
		return
	}
	for _, in := range loads {
		if p.rt == nil {
			return
		}
		p.load(in)
	}
	if p.rt != nil {
		draw(extraKeys)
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
	case "events":
		return true
	default:
		return false
	}
}

// bridge answers a call of the Host API from the runtime.
func (p *plugin) bridge(ctx context.Context, method string, req []byte, token string) ([]byte, error) {
	return p.bridgeForGen(0, ctx, method, req, token)
}

func (p *plugin) bridgeForGen(gen uint64, ctx context.Context, method string, req []byte, token string) ([]byte, error) {
	release, err := p.admitHostCall(gen, ctx, method, token)
	if err != nil {
		return nil, err
	}
	defer release()
	return hostapi.DispatchJSON(ctx, pluginGrants{p: p}, &host{p: p}, method, req, token)
}

// admitHostCall fences local data for the entire dispatch. Check the invocation
// after acquiring the fence because a teardown can revoke it while we wait.
func (p *plugin) admitHostCall(gen uint64, ctx context.Context, method, token string) (func(), error) {
	t := tokenFromContext(ctx)
	if token != "" && (t == nil || token != t.secret) {
		return nil, endedInvocation()
	}
	release := func() {}
	disk := isLocalDiskHostMethod(method)
	if disk {
		p.dataMu.RLock()
		release = p.dataMu.RUnlock
	}
	if t != nil {
		in, live := invocationFromContext(ctx)
		if !live || t.p != p {
			release()
			return nil, endedInvocation()
		}
		if in.InRender {
			release()
			return nil, &HostError{Code: ErrInvalidArgument, Reason: "render_host_call", Message: "render may not call the Host API"}
		}
	}
	if disk && (p.dataClosed || (gen != 0 && p.dataGen != gen) || ctx.Err() != nil) {
		release()
		return nil, cmp.Or(ctx.Err(), context.Canceled)
	}
	return release, nil
}

func hasEnvelope(method string) bool {
	switch method {
	case "activate", "load", "render", "event", "blockEvent", "pluginEvents", "callTool", "command", "tick":
		return true
	}
	return false
}

// The actor applies a guest's effects before revoking its invocation.
func (p *plugin) applyEffects(ctx context.Context, key, raw string) (string, error) {
	var effects struct {
		Output     json.RawMessage
		Refresh    *float64
		Reloads    []json.RawMessage
		Subscribes []json.RawMessage
		Logs       []struct{ Level, Message string }
	}
	if err := json.Unmarshal([]byte(raw), &effects); err != nil {
		return "", fmt.Errorf("plugin effects: %w", err)
	}
	const maxReloads, maxSubscribes, maxLogs = 64, 32, 64
	if len(effects.Reloads) > maxReloads || len(effects.Subscribes) > maxSubscribes || len(effects.Logs) > maxLogs {
		return "", hostErrorf(ErrQuotaExceeded, "plugin effects exceed the per-call limits (%d reloads, %d subscriptions, %d logs)", maxReloads, maxSubscribes, maxLogs)
	}
	for _, log := range effects.Logs {
		level := hostapi.LogLevel(hostapi.LogLevel_value["LOG_LEVEL_"+strings.ToUpper(log.Level)])
		if _, err := (&host{p: p}).LogWrite(ctx, &hostapi.WriteRequest{Level: level, Message: log.Message}); err != nil {
			return "", err
		}
	}
	for _, r := range effects.Reloads {
		v := new(hostapi.BlockInstance)
		if err := protojson.Unmarshal(r, v); err != nil {
			return "", err
		}
		p.pendingReloads = append(p.pendingReloads, v)
	}
	p.mu.Lock()
	in := p.inst[key]
	reconcileSubs := false
	if in != nil {
		if effects.Refresh != nil {
			in.refresh = parseRefreshDuration(strconv.FormatFloat(*effects.Refresh, 'g', -1, 64))
		}
		reconcileSubs = effects.Subscribes != nil && (in.subs > 0 || in.mountGen == 0)
	}
	p.mu.Unlock()
	if reconcileSubs {
		subs := make([]*hostapi.BlockSubscription, 0, len(effects.Subscribes))
		for _, r := range effects.Subscribes {
			v := new(hostapi.BlockSubscription)
			if err := protojson.Unmarshal(r, v); err != nil {
				return "", err
			}
			subs = append(subs, v)
		}
		if err := p.reconcileBlockSubscriptions(ctx, in, subs); err != nil {
			return "", err
		}
	}
	// User actions drain their reloads before returning. Lifecycle callbacks
	// can request a reload as well, including a block's first render.
	if len(p.pendingReloads) > 0 && !p.reloadScheduled {
		p.reloadScheduled = true
		p.enqueueControl(func() {
			p.reloadScheduled = false
			if len(p.pendingReloads) > 0 && p.rt != nil && p.ensure() == nil {
				p.finishCall(p.renderInstances, nil)
			}
		})
	}
	return string(effects.Output), nil
}
