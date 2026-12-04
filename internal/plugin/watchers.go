package plugin

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

type watcherPhysicalKey struct {
	Kind, Node, Path string
}

// The serial distinguishes a released handle from a later subscription to
// the same repository, including after the physical watch has been replaced.
type watcherHandleID struct {
	key    watcherPhysicalKey
	serial uint64
}

type watcherSubscription struct {
	id          watcherHandleID
	plugin      *plugin
	instanceKey string
	mountGen    uint64
	installID   uint64
	authEpoch   uint64
	target      GitTarget
	onChange    func()
	onResync    func()

	started time.Time // also read under plugin.gitWatchMu by watchedSince
	pending bool      // this owner saw a change in the current debounce window
}

type physicalWatcher struct {
	key     watcherPhysicalKey
	cancel  context.CancelFunc
	owners  map[watcherHandleID]*watcherSubscription
	started time.Time // zero while waiting to retry
	timer   *time.Timer
}

type watcherMount struct {
	pluginID, instanceKey string
}

type watcherRegistry struct {
	m     *Manager
	mu    sync.Mutex
	next  uint64
	watch map[watcherPhysicalKey]*physicalWatcher
	grace map[watcherMount]*time.Timer
}

func (m *Manager) watcherRegistry() *watcherRegistry {
	m.watchersOnce.Do(func() {
		r := &watcherRegistry{
			m:     m,
			watch: make(map[watcherPhysicalKey]*physicalWatcher),
			grace: make(map[watcherMount]*time.Timer),
		}
		m.watchers = r
		m.startWorker(func() {
			<-m.ctx.Done()
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, w := range r.watch {
				for id := range w.owners {
					r.releaseLocked(id)
				}
			}
			for mount := range r.grace {
				r.cancelGraceLocked(mount)
			}
		})
	})
	return m.watchers
}

// watchGit admits each logical owner through the target policy. A shared
// physical watch confers no authority on another plugin or block.
// Lock order for mount transitions is plugin.mu, registry.mu, gitWatchMu.
// Host policy and subscriber callbacks run outside these locks.
func (r *watcherRegistry) watchGit(ctx context.Context, sub *watcherSubscription, req *hostapi.GitTarget) (*watcherSubscription, error) {
	p, instanceKey := sub.plugin, sub.instanceKey
	runtimeGen := p.currentRuntimeGen()
	sub.installID, sub.authEpoch = p.currentInstallID(), p.currentAuthEpoch()
	p.mu.Lock()
	in := p.inst[instanceKey]
	if in != nil {
		sub.mountGen = in.mountGen
	}
	p.mu.Unlock()

	target, _, err := (&host{p: p}).resolveGitTarget(req, r.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	sub.target = target
	repo := cacheRepo(target)
	key := watcherPhysicalKey{Kind: "git", Node: repo.node, Path: repo.path}
	index := gitWatchKey{instanceKey: instanceKey, node: key.Node, path: key.Path}
	p.dataMu.RLock()
	defer p.dataMu.RUnlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.m.ctx.Err(); err != nil {
		return nil, err
	}
	if p.dataClosed || p.dataGen != runtimeGen || !p.fencedAuth(sub.installID, sub.authEpoch) {
		return nil, context.Canceled
	}
	if p.inst[instanceKey] != in || (in != nil && in.mountGen != sub.mountGen) {
		return nil, context.Canceled
	}
	// A never-mounted instance may load for a tool. After a mounted
	// instance loses its last viewer, admission ends with its grace timer.
	if in != nil && in.mountGen != 0 && in.subs == 0 && r.grace[watcherMount{p.id, instanceKey}] == nil {
		return nil, context.Canceled
	}
	if tok := tokenFromContext(ctx); tok != nil {
		if record, live := invocationFromContext(ctx); tok.p != p || !live || record.MountKey != instanceKey || record.MountGen != sub.mountGen {
			return nil, context.Canceled
		}
	}
	if existing := p.gitWatches[index]; existing != nil {
		if existing.mountGen == sub.mountGen && existing.installID == sub.installID && existing.authEpoch == sub.authEpoch {
			return existing, nil
		}
		r.releaseLocked(existing.id)
	}
	if len(p.gitWatches) >= maxGitWatches {
		return nil, fmt.Errorf("the plugin watches %d repositories, its most", maxGitWatches)
	}
	if !p.gitReadRate.take() {
		return nil, fmt.Errorf("the plugin called git reads more than %d times a minute", gitReadsPerMin)
	}
	w := r.watch[key]
	if w == nil {
		wctx, cancel := context.WithCancel(r.m.ctx)
		w = &physicalWatcher{key: key, cancel: cancel, owners: make(map[watcherHandleID]*watcherSubscription)}
		if !r.m.startWorker(func() { r.run(wctx, w, target) }) {
			cancel()
			return nil, r.m.ctx.Err()
		}
		r.watch[key] = w
	}
	r.next++
	sub.id = watcherHandleID{key: key, serial: r.next}
	if !w.started.IsZero() {
		sub.started = time.Now()
	}
	w.owners[sub.id] = sub
	p.gitWatchMu.Lock()
	p.gitWatches[index] = sub
	p.gitWatchMu.Unlock()
	return sub, nil
}

func (r *watcherRegistry) unwatchGit(ctx context.Context, p *plugin, key gitWatchKey) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sub := p.gitWatches[key]
	if tok := tokenFromContext(ctx); tok != nil {
		inv, live := invocationFromContext(ctx)
		if tok.p != p || !live || (sub != nil && sub.mountGen != inv.MountGen) {
			return context.Canceled
		}
	}
	if sub != nil {
		r.releaseLocked(sub.id)
	}
	return nil
}

func (r *watcherRegistry) Release(id watcherHandleID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releaseLocked(id)
}

func (r *watcherRegistry) releaseLocked(id watcherHandleID) {
	w := r.watch[id.key]
	if w == nil {
		return
	}
	sub := w.owners[id]
	if sub == nil {
		return
	}
	delete(w.owners, id)
	p := sub.plugin
	p.gitWatchMu.Lock()
	delete(p.gitWatches, gitWatchKey{instanceKey: sub.instanceKey, node: id.key.Node, path: id.key.Path})
	p.gitWatchMu.Unlock()
	if len(w.owners) == 0 {
		if w.timer != nil {
			w.timer.Stop()
		}
		w.cancel()
		delete(r.watch, id.key)
	}
}

func (r *watcherRegistry) ReleaseInstance(pluginID, instanceKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelGraceLocked(watcherMount{pluginID, instanceKey})
	return r.releaseOwnersLocked(pluginID, &instanceKey)
}

func (r *watcherRegistry) ReleasePlugin(pluginID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for mount := range r.grace {
		if mount.pluginID == pluginID {
			r.cancelGraceLocked(mount)
		}
	}
	r.releaseOwnersLocked(pluginID, nil)
}

func (r *watcherRegistry) releaseOwnersLocked(pluginID string, instanceKey *string) bool {
	released := false
	for _, w := range r.watch {
		for id, sub := range w.owners {
			if sub.plugin.id == pluginID && (instanceKey == nil || sub.instanceKey == *instanceKey) {
				r.releaseLocked(id)
				released = true
			}
		}
	}
	return released
}

// Stream callers release watches as soon as LRU removes an instance.
// The actor can later receive the same eviction after a new mount has
// claimed that key. Only the absent instance's watches are its to release.
func (p *plugin) releaseEvictedWatchesLocked(keys []string) {
	for _, key := range keys {
		if p.inst[key] == nil {
			p.stopGitWatchesForInstance(key)
		}
	}
}

func (r *watcherRegistry) cancelGraceLocked(mount watcherMount) bool {
	timer := r.grace[mount]
	if timer == nil {
		return false
	}
	timer.Stop()
	delete(r.grace, mount)
	return true
}

// The index may be read under either registry.mu or gitWatchMu. Writers
// hold both. Caller holds plugin.mu when consulting the mount generation.
func (p *plugin) hasInstanceGitWatchLocked(in *instance) bool {
	for key, sub := range p.gitWatches {
		if key.instanceKey == in.key && sub.mountGen == in.mountGen {
			return true
		}
	}
	return false
}

// pauseMount and mount are called under plugin.mu, so expiring an old
// timer and retaining its owners on reconnect are mutually exclusive.
func (r *watcherRegistry) pauseMount(p *plugin, in *instance) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !p.hasInstanceGitWatchLocked(in) {
		return
	}
	if unmountGracePeriod <= 0 {
		r.releaseOwnersLocked(p.id, &in.key)
		in.dirty = true
		return
	}
	mount := watcherMount{p.id, in.key}
	var timer *time.Timer
	timer = time.AfterFunc(unmountGracePeriod, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.grace[mount] != timer {
			return
		}
		delete(r.grace, mount)
		if r.releaseOwnersLocked(p.id, &in.key) && p.inst[in.key] == in {
			in.dirty = true // remount must run load to reacquire its watches
		}
	})
	r.grace[mount] = timer
}

func (r *watcherRegistry) mount(p *plugin, in *instance) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancelGraceLocked(watcherMount{p.id, in.key}) {
		if in.mountGen != 0 {
			return // still the same instance and mount
		}
		// LRU replaced the instance before its grace timer expired.
		r.releaseOwnersLocked(p.id, &in.key)
	}
	p.nextMountGen++
	in.mountGen = p.nextMountGen
	// A tool may already have loaded this instance before its first stream.
	for key, sub := range p.gitWatches {
		if key.instanceKey == in.key && sub.mountGen == 0 {
			sub.mountGen = in.mountGen
		}
	}
}

// A retry begins a new interval of coverage. Reads made before it settles
// cannot be served from cache, even if changes went unseen during backoff.
func (w *physicalWatcher) setStartedLocked(at time.Time) {
	w.started = at
	for _, sub := range w.owners {
		sub.plugin.gitWatchMu.Lock()
		sub.started = at
		sub.plugin.gitWatchMu.Unlock()
	}
}

func (r *watcherRegistry) run(ctx context.Context, w *physicalWatcher, target GitTarget) {
	const first, maximum = 250 * time.Millisecond, 5 * time.Second
	delay := first
	outage := false
	for {
		r.mu.Lock()
		if ctx.Err() != nil {
			r.mu.Unlock()
			return
		}
		start := time.Now()
		w.setStartedLocked(start)
		r.mu.Unlock()
		attempt, cancel := context.WithCancel(ctx)
		watch := func() error { return r.m.cfg.Git.Watch(attempt, target, func() { r.changed(attempt, w) }) }
		var err error
		if outage {
			// Watch reports failure on return and has no readiness callback. A
			// retry that survives the cache settling interval restores coverage.
			result := make(chan error, 1)
			go func() { result <- watch() }()
			settled := time.NewTimer(gitCacheSettle)
			select {
			case err = <-result:
			case <-settled.C:
				if ctx.Err() == nil {
					r.mu.Lock()
					w.invalidateLocked()
					callbacks := w.callbacksLocked(true)
					r.mu.Unlock()
					for _, callback := range callbacks {
						callback()
					}
					r.m.cfg.Log.Info("git watch recovered", "node", w.key.Node, "path", w.key.Path)
					outage, delay = false, first
				}
				err = <-result
			}
			settled.Stop()
		} else {
			err = watch()
		}
		cancel()
		r.mu.Lock()
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		if ctx.Err() != nil {
			r.mu.Unlock()
			return
		}
		w.setStartedLocked(time.Time{})
		w.invalidateLocked()
		var callbacks []func()
		if !outage {
			callbacks = w.callbacksLocked(true)
		}
		r.mu.Unlock()
		for _, callback := range callbacks {
			callback()
		}
		if !outage {
			r.m.cfg.Log.Warn("git watch stopped, retrying", "node", w.key.Node, "path", w.key.Path, "err", err)
			outage = true
		}
		if time.Since(start) >= maximum {
			delay = first
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, maximum)
		}
	}
}

func (w *physicalWatcher) invalidateLocked() {
	repo := gitCacheRepo{node: w.key.Node, path: w.key.Path}
	seen := make(map[*plugin]bool)
	for _, sub := range w.owners {
		if !seen[sub.plugin] {
			sub.plugin.gitCache.changed(repo)
			seen[sub.plugin] = true
		}
		sub.pending = true
	}
}

func (r *watcherRegistry) changed(ctx context.Context, w *physicalWatcher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	w.invalidateLocked()
	if w.timer != nil {
		w.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(gitWatchDebounce, func() {
		r.mu.Lock()
		if ctx.Err() != nil || w.timer != timer {
			r.mu.Unlock()
			return
		}
		w.timer = nil
		callbacks := w.callbacksLocked(false)
		r.mu.Unlock()
		for _, callback := range callbacks {
			callback()
		}
	})
	w.timer = timer
}

func (w *physicalWatcher) callbacksLocked(resync bool) []func() {
	var callbacks []func()
	for _, sub := range w.owners {
		if sub.pending && sub.plugin.fencedAuth(sub.installID, sub.authEpoch) {
			callback := sub.onChange
			if resync {
				callback = sub.onResync
			}
			if callback != nil {
				callbacks = append(callbacks, callback)
			}
		}
		sub.pending = false
	}
	return callbacks
}
