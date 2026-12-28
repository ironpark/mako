package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// synctest drives the actual debounce, reconnect and retry timers. Wait
// drains runnable work without letting the bubble's clock advance.
func mountedWatcher(m *Manager, id, scope string) (*plugin, string) {
	p := newPlugin(m, id)
	key, _, _ := p.subscribe("panel", scope, "", View{})
	p.setActiveInstance(key)
	return p, key
}

func watchRepo(t *testing.T, p *plugin, target *hostapi.GitTarget) *watcherSubscription {
	t.Helper()
	resp, err := watchTarget(t.Context(), p, target)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func pendingControls(p *plugin) int {
	p.mailbox.mu.Lock()
	defer p.mailbox.mu.Unlock()
	return len(p.mailbox.controls)
}

func TestWatcherSharedGit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := newFakeGitHost()
		m := New(Config{DataDir: t.TempDir(), Git: g})
		defer m.stop()
		target := GitTarget{Path: "/repos/demo"}
		scope := protocol.FolderScope("", target.Path)
		a, ak := mountedWatcher(m, "a", scope)
		b, bk := mountedWatcher(m, "b", scope)
		scoped := &hostapi.GitTarget{Scope: scope}
		explicit := &hostapi.GitTarget{Node: protocol.LocalScopeNode, Path: "/repos//demo/"}
		g.allowed[GitTarget{Path: explicit.Path}] = true
		var changes [2]atomic.Int32
		var owners [2]*watcherSubscription
		for i, sub := range []*watcherSubscription{{plugin: a, instanceKey: ak}, {plugin: b, instanceKey: bk}} {
			sub.onChange = func() { changes[i].Add(1) }
			var err error
			owners[i], err = m.watcherRegistry().watchGit(t.Context(), sub, []*hostapi.GitTarget{scoped, explicit}[i])
			if err != nil {
				t.Fatal(err)
			}
		}
		if owners[1].target.Path != explicit.Path {
			t.Fatal("shared watch lost the caller's path")
		}
		watchRepo(t, a, scoped)
		synctest.Wait()
		if g.activeWatch.Load() != 1 || len(g.watchStarted) != 1 {
			t.Fatalf("got %d active physical watches and %d starts", g.activeWatch.Load(), len(g.watchStarted))
		}

		key := gitStatusKey{repo: cacheRepo(target)}
		settled := time.Now().Add(-time.Minute)
		for _, p := range []*plugin{a, b} {
			p.gitCache.putStatus(key, p.gitCache.stamp(key.repo), &hostapi.GitServiceStatusResponse{Branch: "old"})
			if p.gitCache.getStatus(key, settled) == nil {
				t.Fatalf("could not prime cache for %s", p.id)
			}
		}
		for range cap(a.jobs) {
			a.jobs <- func() {}
		}
		g.fire(target)
		g.fire(target)
		for _, p := range []*plugin{a, b} {
			if p.gitCache.getStatus(key, settled) != nil || changes[0].Load() != 0 || changes[1].Load() != 0 {
				t.Fatalf("%s cache was stale or reload ran before debounce", p.id)
			}
		}
		time.Sleep(gitWatchDebounce)
		synctest.Wait()
		if changes[0].Load() != 1 || changes[1].Load() != 1 {
			t.Fatal("change burst must notify each owner once")
		}

		m.watcherRegistry().Release(owners[0].id)
		synctest.Wait()
		if g.activeWatch.Load() != 1 {
			t.Fatal("first release stopped the shared watch")
		}
		prev := a.gitCache.stamp(key.repo).gen
		g.fire(target)
		if a.gitCache.stamp(key.repo).gen != prev || b.gitCache.stamp(key.repo).gen != prev+1 {
			t.Fatal("change reached the wrong owners after unwatch")
		}
		m.watcherRegistry().Release(owners[1].id)
		synctest.Wait()
		if g.activeWatch.Load() != 0 || len(g.watchEnded) != 1 {
			t.Fatal("final release did not stop the physical watch")
		}
	})
}

func TestWatcherSharedAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := newFakeGitHost()
		m := New(Config{DataDir: t.TempDir(), Git: g})
		defer m.stop()
		scope := protocol.FolderScope("", "/private")
		a, _ := mountedWatcher(m, "a", scope)
		b, _ := mountedWatcher(m, "b", protocol.FolderScope("", "/other"))
		watchRepo(t, a, &hostapi.GitTarget{Scope: scope})
		synctest.Wait()
		for _, target := range []*hostapi.GitTarget{{Scope: scope}, {Path: "/private"}} {
			_, err := watchTarget(t.Context(), b, target)
			if err == nil {
				t.Fatalf("shared watcher bypassed authorization for %v", target)
			}
		}
		for i := range maxGitWatches {
			path := fmt.Sprintf("/permitted/%d", i)
			g.allowed[GitTarget{Path: path}] = true
			watchRepo(t, b, &hostapi.GitTarget{Path: path})
		}
		g.allowed[GitTarget{Path: "/private"}] = true
		_, err := watchTarget(t.Context(), b, &hostapi.GitTarget{Path: "/private"})
		if err == nil {
			t.Fatal("joining an existing watch exceeded the plugin cap")
		}
		m.watcherRegistry().Release(watchRepo(t, b, &hostapi.GitTarget{Path: "/permitted/0"}).id)
		watchRepo(t, b, &hostapi.GitTarget{Path: "/private"})
		synctest.Wait()
		if len(g.watchStarted) > maxGitWatches+1 || len(b.gitWatches) != maxGitWatches {
			t.Fatal("joining after a slot was freed did not reuse the physical watch")
		}
	})
}

func TestWatcherUnmountGrace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := newFakeGitHost()
		m := New(Config{DataDir: t.TempDir(), Git: g})
		defer m.stop()
		scope := protocol.FolderScope("", "/repo")
		p, key := mountedWatcher(m, "a", scope)
		gen := p.inst[key].mountGen
		target := &hostapi.GitTarget{Scope: scope}
		watchRepo(t, p, target)
		synctest.Wait()
		p.unsubscribe(key, View{})
		time.Sleep(unmountGracePeriod / 2)
		_, _, needsLoad := p.subscribe("panel", scope, "", View{})
		time.Sleep(unmountGracePeriod)
		synctest.Wait()
		watchRepo(t, p, target)
		if p.inst[key].mountGen != gen || needsLoad || len(g.watchEnded) != 0 || len(g.watchStarted) != 1 {
			t.Fatal("reconnect restarted a quiet live mount")
		}

		p.unsubscribe(key, View{})
		time.Sleep(unmountGracePeriod)
		synctest.Wait()
		if g.activeWatch.Load() != 0 || len(g.watchEnded) != 1 {
			t.Fatal("unmounted watch survived expiry")
		}
		_, _, needsLoad = p.subscribe("panel", scope, "", View{})
		if p.inst[key].mountGen <= gen || !needsLoad {
			t.Fatal("remount after expiry needs a new generation and a fresh load")
		}
	})
}

func TestWatcherReleaseOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := newFakeGitHost()
		m := New(Config{DataDir: t.TempDir(), Git: g})
		defer m.stop()
		scope := protocol.FolderScope("", "/repo")
		target := &hostapi.GitTarget{Scope: scope}
		p, key := mountedWatcher(m, "a", scope)
		r := m.watcherRegistry()
		first, err := r.watchGit(t.Context(), &watcherSubscription{plugin: p, instanceKey: key, onChange: func() {}, onResync: func() {}}, target)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		p.unsubscribe(key, View{})
		delete(p.inst, key) // LRU removes the instance before handing eviction to the actor
		p.evictInstances([]string{key})
		synctest.Wait()
		if g.activeWatch.Load() != 0 || len(r.grace) != 0 {
			t.Fatal("eviction waited for unmount grace")
		}
		p.closeRuntime()
		r.Release(first.id)
		r.ReleaseInstance(p.id, key)
		p.subscribe("panel", scope, "", View{})
		watchRepo(t, p, target)
		r.Release(first.id)
		r.ReleaseInstance(p.id, "")     // an unknown instance cannot release its siblings
		p.evictInstances([]string{key}) // delayed cleanup of the previous mount
		time.Sleep(unmountGracePeriod)
		synctest.Wait()
		if g.activeWatch.Load() != 1 {
			t.Fatal("stale handle or timer stopped a new watch")
		}
		p.unsubscribe(key, View{})
		p.closeRuntime() // sleep, reload, kill, disown all close the runtime
		p.closeRuntime()
		p.evictInstances([]string{key})
		r.ReleasePlugin(p.id)
		synctest.Wait()
		if g.activeWatch.Load() != 0 || len(r.watch) != 0 || len(r.grace) != 0 || len(p.gitWatches) != 0 {
			t.Fatal("runtime teardown left watches or grace timers")
		}

		p.subscribe("panel", scope, "", View{})
		watchRepo(t, p, target)
		p.unsubscribe(key, View{})
		m.stop()
		synctest.Wait()
		if len(r.watch) != 0 || len(r.grace) != 0 || g.activeWatch.Load() != 0 {
			t.Fatal("manager shutdown left registry state")
		}
	})
}

type retryingGitWatch struct {
	*fakeGitHost
	starts []time.Time
	fire   func()
}

func (*retryingGitWatch) WatchesWorkTree() bool { return true }

func (g *retryingGitWatch) Watch(ctx context.Context, _ GitTarget, changed func()) error {
	g.starts = append(g.starts, time.Now())
	switch len(g.starts) {
	case 1:
		return errors.New("watch unavailable")
	case 2, 3, 4, 5, 6, 7:
		return nil // unexpected clean exit
	}
	g.fire = changed
	<-ctx.Done()
	return ctx.Err()
}

func TestWatcherRetriesAndResyncs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := &retryingGitWatch{fakeGitHost: newFakeGitHost()}
		m := New(Config{DataDir: t.TempDir(), Git: g})
		defer m.stop()
		scope := protocol.FolderScope("", "/repo")
		target := &hostapi.GitTarget{Scope: scope}
		a, ak := mountedWatcher(m, "a", scope)
		b, bk := mountedWatcher(m, "b", scope)
		repo := cacheRepo(GitTarget{Path: "/repo"})
		var resyncs, changes [2]atomic.Int32
		r := m.watcherRegistry()
		for i, p := range []*plugin{a, b} {
			key := []string{ak, bk}[i]
			sub := &watcherSubscription{plugin: p, instanceKey: key,
				onChange: func() { changes[i].Add(1) }, onResync: func() { resyncs[i].Add(1) }}
			_, err := r.watchGit(t.Context(), sub, target)
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				synctest.Wait() // second subscriber joins during the outage
			}
		}
		delays := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
		for i, delay := range delays {
			if !a.watchedSince(repo).IsZero() || !b.watchedSince(repo).IsZero() {
				t.Fatal("a disconnected watcher supplied cache coverage")
			}
			time.Sleep(delay)
			synctest.Wait()
			if len(g.starts) != i+2 || g.starts[i+1].Sub(g.starts[i]) != delay {
				t.Fatalf("attempt %d did not follow the expected %s delay: %v", i+2, delay, g.starts)
			}
		}
		counts := func(v *[2]atomic.Int32) [2]int32 { return [2]int32{v[0].Load(), v[1].Load()} }
		if counts(&resyncs) != [2]int32{1, 0} || counts(&changes) != [2]int32{} {
			t.Fatalf("failure notifications: resync %v, change %v", counts(&resyncs), counts(&changes))
		}
		for _, p := range []*plugin{a, b} {
			if !p.watchedSince(repo).Equal(g.starts[7]) {
				t.Fatal("recovered watch retained pre-outage cache coverage")
			}
		}
		time.Sleep(gitCacheSettle)
		synctest.Wait()
		if counts(&resyncs) != [2]int32{2, 1} {
			t.Fatalf("recovery notifications %v", counts(&resyncs))
		}
		g.fire()
		time.Sleep(gitWatchDebounce)
		synctest.Wait()
		if counts(&changes) != [2]int32{1, 1} {
			t.Fatalf("recovered watcher delivered %v changes", counts(&changes))
		}
	})
}

type delayedWatchPolicy struct {
	*fakeGitHost
	checking chan struct{}
	proceed  chan struct{}
}

func (g *delayedWatchPolicy) Allowed(GitTarget) bool {
	close(g.checking)
	<-g.proceed
	return true
}

func TestWatcherAdmissionDuringTeardown(t *testing.T) {
	t.Parallel()
	for _, teardown := range []string{"unmount", "remount", "close", "disown"} {
		t.Run(teardown, func(t *testing.T) {
			g := &delayedWatchPolicy{newFakeGitHost(), make(chan struct{}), make(chan struct{})}
			m := New(Config{DataDir: t.TempDir(), Git: g})
			defer m.stop()
			p, key := mountedWatcher(m, "a", "")
			done := make(chan error, 1)
			go func() {
				_, err := watchTarget(t.Context(), p, &hostapi.GitTarget{Path: "/repo"})
				done <- err
			}()
			<-g.checking
			switch teardown {
			case "unmount":
				p.unsubscribe(key, View{})
			case "remount":
				p.unsubscribe(key, View{})
				p.subscribe("panel", "", "", View{})
			case "close":
				p.closeRuntime()
			case "disown":
				if err := p.disown(); err != nil {
					t.Fatal(err)
				}
			}
			close(g.proceed)
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("late admission returned %v", err)
			}
			if len(m.watcherRegistry().watch) != 0 || len(p.gitWatches) != 0 {
				t.Fatal("late authorization attached an owner after teardown")
			}
		})
	}
}

type workTreeGitWatch struct{ *fakeGitHost }

func (workTreeGitWatch) WatchesWorkTree() bool { return true }

func TestLateWatcherCannotReusePreSubscriptionRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := New(Config{DataDir: t.TempDir(), Git: workTreeGitWatch{newFakeGitHost()}})
		defer m.shutdown()
		scope := protocol.FolderScope("", "/repo")
		a, _ := mountedWatcher(m, "early", scope)
		b, _ := mountedWatcher(m, "late", scope)
		target := &hostapi.GitTarget{Scope: scope}
		watchRepo(t, a, target)
		time.Sleep(gitCacheSettle + time.Millisecond)
		key := gitStatusKey{repo: cacheRepo(GitTarget{Path: "/repo"})}
		b.gitCache.putStatus(key, b.gitCache.stamp(key.repo), &hostapi.GitServiceStatusResponse{Branch: "before"})
		time.Sleep(time.Millisecond)
		watchRepo(t, b, target)
		if b.gitCache.getStatus(key, b.watchedSince(key.repo)) != nil {
			t.Fatal("late subscriber reused a read from before it watched")
		}
		time.Sleep(gitCacheSettle)
		b.gitCache.putStatus(key, b.gitCache.stamp(key.repo), &hostapi.GitServiceStatusResponse{Branch: "after"})
		if b.gitCache.getStatus(key, b.watchedSince(key.repo)).GetBranch() != "after" {
			t.Fatal("settled subscriber did not cache its own read")
		}
	})
}

func TestWatchPolicyUsesInvocationMountWithoutHoldingActor(t *testing.T) {
	t.Parallel()
	g := &delayedWatchPolicy{newFakeGitHost(), make(chan struct{}), make(chan struct{})}
	m := New(Config{DataDir: t.TempDir(), Git: g})
	defer m.shutdown()
	p, key := mountedWatcher(m, "watcher", "")
	p.bundled = true
	p.v = &version{man: &Manifest{Permissions: []string{hostapi.PermGitRead}}}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{MountKey: key, MountGen: p.inst[key].mountGen})
	defer revoke()
	p.setActiveInstance("other")
	result := make(chan error, 1)
	go func() { _, err := watchTarget(ctx, p, &hostapi.GitTarget{Path: "/repo"}); result <- err }()
	<-g.checking
	moved := make(chan struct{})
	go func() { p.setActiveInstance("next"); close(moved) }()
	select {
	case <-moved:
	case <-time.After(time.Second):
		close(g.proceed)
		t.Fatal("policy I/O blocked the actor's mount change")
	}
	close(g.proceed)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	for watch := range p.gitWatches {
		if watch.instanceKey != key {
			t.Fatalf("owned by mount %s", watch.instanceKey)
		}
	}

}

func TestWatcherMissingCallback(t *testing.T) {
	t.Parallel()
	p := &plugin{}
	sub := &watcherSubscription{plugin: p, pending: true}
	w := &physicalWatcher{owners: map[watcherHandleID]*watcherSubscription{{}: sub}}
	for _, resync := range []bool{false, true} {
		sub.pending = true
		if callbacks := w.callbacksLocked(resync); len(callbacks) != 0 || sub.pending {
			t.Fatalf("unexpected callbacks for resync %v", resync)
		}
	}
}

func watchTarget(ctx context.Context, p *plugin, target *hostapi.GitTarget) (*watcherSubscription, error) {
	in, err := p.hostInvocation(ctx)
	if err != nil {
		return nil, err
	}
	sub := &watcherSubscription{plugin: p, instanceKey: in.MountKey}
	return p.m.watcherRegistry().watchGit(ctx, sub, target)
}

func TestBlockRoutesExpireWithMount(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := mailboxPlugin(t)
		key, _, _ := p.subscribe("panel", "", "", View{})
		in := p.inst[key]
		in.loaded = true
		if err := p.reconcileBlockSubscriptions(t.Context(), in, []*hostapi.BlockSubscription{{Topic: "session.status"}}); err != nil {
			t.Fatal(err)
		}
		p.unsubscribe(key, View{})
		p.publishBusEvent(statusChange("session", 0, hostapi.SessionStatus_SESSION_STATUS_IDLE))
		p.drainMailbox() // unsubscribe control
		p.drainMailbox() // dropped non-reloading event
		if !in.dirty {
			t.Fatal("missed event left unmounted block clean")
		}
		_, _, reload := p.subscribe("panel", "", "", View{})
		if !reload || !p.busWanted("session.status") {
			t.Fatal("reconnect missed the event during grace")
		}
		in.dirty = false
		p.unsubscribe(key, View{})
		p.publishBusEvent(statusChange("session", 0, hostapi.SessionStatus_SESSION_STATUS_IDLE))
		time.Sleep(unmountGracePeriod)
		synctest.Wait()
		if !in.dirty || p.busWanted("session.status") || p.mailbox.snapshotStats().QueuedCount != 0 {
			t.Fatal("grace expiry retained an unmounted route or its queued events")
		}
	})
}
