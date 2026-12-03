package plugin

import (
	"sync"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// gitCacheMaxAge is how long a read of a repository's status or history
// is given again at most, whatever its watch says.
const gitCacheMaxAge = 15 * time.Second

// gitCacheSettle is how long a watch runs before the reads it guards are
// given again: until then, a change it has not yet begun to see may be
// missed.
const gitCacheSettle = 2 * time.Second

// gitCache keeps what a plugin last read of a repository's status, scoped
// changes, and history, keyed by (repo, diffScope, base, checkpoint, sessionID)
// so different scopes never collide and HEAD/ref/checkpoint changes invalidate
// latest_turn and branch entries alongside uncommitted status.
type gitCache struct {
	mu      sync.Mutex
	epoch   uint64                  // bumped by every job's end
	gen     map[gitCacheRepo]uint64 // bumped by the repository's watch
	status  map[gitStatusKey]gitCachedStatus
	scoped  map[gitScopedKey]gitCachedScoped
	history map[gitHistoryKey]gitCachedHistory
}

type gitCacheRepo struct{ node, path string }

type gitStatusKey struct {
	repo gitCacheRepo
	base string
}

// gitScopedKey uniquely keys a read-only scoped changes response.
type gitScopedKey struct {
	repo       gitCacheRepo
	diffScope  string
	base       string
	checkpoint string
	sessionID  string
}

type gitHistoryKey struct {
	repo gitCacheRepo
	base string
}

// gitCacheStamp is when a read was made, and what had changed by then.
type gitCacheStamp struct {
	epoch, gen uint64
	at         time.Time
}

type gitCachedStatus struct {
	stamp gitCacheStamp
	resp  *hostapi.GitServiceStatusResponse
}

type gitCachedScoped struct {
	stamp gitCacheStamp
	resp  *hostapi.GitServiceScopedChangesResponse
}

type gitCachedHistory struct {
	stamp            gitCacheStamp
	fingerprint, cur string
	resolvedBase     string
	onBaseBranch     bool
	disabledReason   string
}

func cacheRepo(t GitTarget) gitCacheRepo {
	return gitCacheRepo{node: canonicalNode(t.Node), path: cleanSlashPath(t.Path)}
}

// changed notes that the repository's watch saw it change (worktree files,
// HEAD/refs, or session turn checkpoint gitStamp).
func (c *gitCache) changed(repo gitCacheRepo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen == nil {
		c.gen = map[gitCacheRepo]uint64{}
	}
	c.gen[repo]++
	for k := range c.history {
		if k.repo == repo {
			delete(c.history, k)
		}
	}
	for k := range c.status {
		if k.repo == repo {
			delete(c.status, k)
		}
	}
	for k := range c.scoped {
		if k.repo == repo {
			delete(c.scoped, k)
		}
	}
}

// jobEnded notes that a job of the plugin's ended, which may have changed
// any repository before its watch says so.
func (c *gitCache) jobEnded() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	c.status, c.scoped, c.history = nil, nil, nil
}

// stamp is the repository's state as a read now begins.
func (c *gitCache) stamp(repo gitCacheRepo) gitCacheStamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return gitCacheStamp{epoch: c.epoch, gen: c.gen[repo], at: time.Now()}
}

// freshLocked says whether a read stamped s may be given again, its repository
// watched since watchedSince.
func (c *gitCache) freshLocked(repo gitCacheRepo, s gitCacheStamp, watchedSince time.Time) bool {
	return !watchedSince.IsZero() && s.at.Sub(watchedSince) >= gitCacheSettle &&
		time.Since(s.at) < gitCacheMaxAge && s.epoch == c.epoch && s.gen == c.gen[repo]
}

func (c *gitCache) getStatus(key gitStatusKey, watchedSince time.Time) *hostapi.GitServiceStatusResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.status[key]
	if !ok || !c.freshLocked(key.repo, e.stamp, watchedSince) {
		return nil
	}
	return e.resp
}

// putStatus keeps a read begun at s, unless something changed meanwhile.
func (c *gitCache) putStatus(key gitStatusKey, s gitCacheStamp, resp *hostapi.GitServiceStatusResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.epoch != c.epoch || s.gen != c.gen[key.repo] {
		return
	}
	if c.status == nil {
		c.status = map[gitStatusKey]gitCachedStatus{}
	}
	c.status[key] = gitCachedStatus{stamp: s, resp: resp}
}

func (c *gitCache) getScoped(key gitScopedKey, watchedSince time.Time) *hostapi.GitServiceScopedChangesResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.scoped[key]
	if !ok || !c.freshLocked(key.repo, e.stamp, watchedSince) {
		return nil
	}
	return e.resp
}

func (c *gitCache) putScoped(key gitScopedKey, s gitCacheStamp, resp *hostapi.GitServiceScopedChangesResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.epoch != c.epoch || s.gen != c.gen[key.repo] {
		return
	}
	if c.scoped == nil {
		c.scoped = map[gitScopedKey]gitCachedScoped{}
	}
	c.scoped[key] = gitCachedScoped{stamp: s, resp: resp}
}

// unchangedHistory is the answer to a history read that knows the
// fingerprint kept, when the history is known not to have moved since.
func (c *gitCache) unchangedHistory(repo gitCacheRepo, base, known string, watchedSince time.Time) *hostapi.GitServiceHistoryResponse {
	if known == "" {
		return nil
	}
	key := gitHistoryKey{repo: repo, base: base}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.history[key]
	if !ok || e.fingerprint != known || !c.freshLocked(repo, e.stamp, watchedSince) {
		return nil
	}
	return &hostapi.GitServiceHistoryResponse{
		Current:        e.cur,
		Fingerprint:    e.fingerprint,
		Unchanged:      true,
		ResolvedBase:   e.resolvedBase,
		OnBaseBranch:   e.onBaseBranch,
		DisabledReason: e.disabledReason,
	}
}

func (c *gitCache) putHistory(repo gitCacheRepo, base string, s gitCacheStamp, fingerprint, cur, resolvedBase string, onBase bool, disabledReason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fingerprint == "" || s.epoch != c.epoch || s.gen != c.gen[repo] {
		return
	}
	if c.history == nil {
		c.history = map[gitHistoryKey]gitCachedHistory{}
	}
	c.history[gitHistoryKey{repo: repo, base: base}] = gitCachedHistory{
		stamp:          s,
		fingerprint:    fingerprint,
		cur:            cur,
		resolvedBase:   resolvedBase,
		onBaseBranch:   onBase,
		disabledReason: disabledReason,
	}
}

// watchedSince is since when a watch of the plugin's has watched repo:
// the zero time when none does, or when the host's watches see only the
// repository's refs, not its work tree's files.
func (p *plugin) watchedSince(repo gitCacheRepo) time.Time {
	if w, ok := p.m.cfg.Git.(WorkTreeWatcher); !ok || !w.WatchesWorkTree() {
		return time.Time{}
	}
	p.gitWatchMu.Lock()
	defer p.gitWatchMu.Unlock()
	var since time.Time
	for k, w := range p.gitWatches {
		if k.node == repo.node && k.path == repo.path && (since.IsZero() || w.started.Before(since)) {
			since = w.started
		}
	}
	return since
}
