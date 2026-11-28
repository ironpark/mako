package plugin

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A plugin may schedule periodic background ticks (`on.tick`) that run in the
// daemon even when no front-end watches any of its blocks. What it scheduled
// is kept on this node (`background.json` in its data folder) so that it
// resumes after the runtime sleeps or the daemon restarts, and stops as soon
// as the plugin clears its schedule.

const (
	// minBackgroundInterval is the shortest time between background ticks.
	minBackgroundInterval = minRefresh
	// maxBackgroundInterval bounds a plugin's background tick interval.
	maxBackgroundInterval = 24 * time.Hour
	// maxBackgroundScopes bounds the number of folder scopes a plugin may
	// authorize for background ticks.
	maxBackgroundScopes = 32
)

type backgroundSpec struct {
	Interval int      `json:"interval,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
}

// backgroundSchedule keeps a plugin's persisted background tick schedule.
type backgroundSchedule struct {
	mu     sync.RWMutex
	path   string
	spec   backgroundSpec
	loaded bool
}

func (b *backgroundSchedule) loadLocked() {
	if b.loaded {
		return
	}
	b.loaded = true
	b.spec = backgroundSpec{}
	if b.path == "" {
		return
	}
	raw, err := os.ReadFile(b.path)
	if err != nil {
		return
	}
	var spec backgroundSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return
	}
	if spec.Interval <= 0 {
		return
	}
	b.spec.Interval = spec.Interval
	for _, sc := range spec.Scopes {
		if len(b.spec.Scopes) >= maxBackgroundScopes {
			break
		}
		if kind, _, err := parseScopeKey(sc); err == nil && kind == protocol.ScopeFolder {
			if node, _, ok := protocol.ParseFolderScope(sc); ok && sameGitNode(node, protocol.LocalScopeNode) && !slices.Contains(b.spec.Scopes, sc) {
				b.spec.Scopes = append(b.spec.Scopes, sc)
			}
		}
	}
	slices.Sort(b.spec.Scopes)
}

func (b *backgroundSchedule) get() backgroundSpec {
	b.mu.RLock()
	if b.loaded {
		cp := backgroundSpec{Interval: b.spec.Interval, Scopes: slices.Clone(b.spec.Scopes)}
		b.mu.RUnlock()
		return cp
	}
	b.mu.RUnlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loadLocked()
	return backgroundSpec{Interval: b.spec.Interval, Scopes: slices.Clone(b.spec.Scopes)}
}

func (b *backgroundSchedule) active() bool {
	return b.get().Interval > 0
}

func (b *backgroundSchedule) interval(override time.Duration) time.Duration {
	sec := b.get().Interval
	if sec <= 0 {
		return 0
	}
	if override > 0 {
		return override
	}
	d := min(time.Duration(sec)*time.Second, maxBackgroundInterval)
	return max(d, minBackgroundInterval)
}

func (b *backgroundSchedule) hasFolder(node, folder string) bool {
	wantFolder := cleanSlashPath(folder)
	for _, sc := range b.get().Scopes {
		n, f, ok := protocol.ParseFolderScope(sc)
		if ok && sameGitNode(n, node) && cleanSlashPath(f) == wantFolder {
			return true
		}
	}
	return false
}

func (b *backgroundSchedule) localFolders() []string {
	var out []string
	for _, sc := range b.get().Scopes {
		n, f, ok := protocol.ParseFolderScope(sc)
		if ok && sameGitNode(n, protocol.LocalScopeNode) && f != "" {
			out = append(out, f)
		}
	}
	return out
}

func (b *backgroundSchedule) update(interval int, scopes []string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loadLocked()
	var next backgroundSpec
	if interval > 0 {
		next.Interval = interval
		for _, sc := range scopes {
			if len(next.Scopes) >= maxBackgroundScopes {
				break
			}
			if !slices.Contains(next.Scopes, sc) {
				next.Scopes = append(next.Scopes, sc)
			}
		}
		slices.Sort(next.Scopes)
	}
	if next.Interval == b.spec.Interval && slices.Equal(next.Scopes, b.spec.Scopes) {
		return false, nil
	}
	if b.path != "" {
		if next.Interval <= 0 {
			if err := os.Remove(b.path); err != nil && !os.IsNotExist(err) {
				return false, err
			}
		} else {
			data, _ := json.Marshal(next)
			if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
				return false, err
			}
			if err := fsutil.Write(b.path, data); err != nil {
				return false, err
			}
		}
	}
	b.spec = next
	return true, nil
}

func (b *backgroundSchedule) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loaded = false
	b.spec = backgroundSpec{}
}

// bgInterval returns the effective background tick interval for p, or 0 when
// no background polling is scheduled.
func (p *plugin) bgInterval() time.Duration {
	if p.bg == nil {
		return 0
	}
	return p.bg.interval(p.m.lim.BackgroundInterval)
}

// syncBackground pulls any pending background schedule update from a JS
// plugin runtime, validates authorized folder scopes, and persists it.
func (p *plugin) syncBackground() {
	if p.rt == nil || p.bg == nil {
		return
	}
	if _, isJS := p.rt.(*jsRuntime); !isJS {
		return
	}
	out, err := p.invoke("takeBackground", false)
	if err != nil || out == "" {
		return
	}
	var raw backgroundSpec
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return
	}
	wasActive := p.bg.active()
	if raw.Interval <= 0 {
		if _, err := p.bg.update(0, nil); err != nil {
			p.m.cfg.Log.Warn("plugin background schedule clear failed", "plugin", p.id, "err", err)
		}
		p.lastBgTick = time.Time{}
		return
	}
	var allowed []string
	gh := p.m.cfg.Git
	for _, sc := range raw.Scopes {
		if len(allowed) >= maxBackgroundScopes {
			break
		}
		kind, _, err := parseScopeKey(sc)
		if err != nil || kind != protocol.ScopeFolder {
			continue
		}
		node, folder, ok := protocol.ParseFolderScope(sc)
		if !ok || hasDotDotSegment(folder) || !sameGitNode(node, protocol.LocalScopeNode) {
			continue
		}
		if p.hasWatchedFolder(node, folder) || p.bg.hasFolder(node, folder) ||
			(gh != nil && gh.Allowed(GitTarget{Node: gitHostNode(node), Path: folder})) {
			allowed = append(allowed, sc)
		}
	}
	changed, err := p.bg.update(raw.Interval, allowed)
	if err != nil {
		p.m.cfg.Log.Warn("plugin background schedule save failed", "plugin", p.id, "err", err)
		return
	}
	// When a schedule is first turned on (for example from an open panel),
	// wait one interval before the first background tick so we do not
	// immediately duplicate the evaluation that just ran.
	if changed && !wasActive && p.lastBgTick.IsZero() {
		p.lastBgTick = time.Now()
	}
}

type bgDispatch struct {
	sessionID string
	body      string
}

// runBackgroundTick wakes the plugin if needed and runs its on.tick handler.
func (p *plugin) runBackgroundTick(interval time.Duration) {
	if p.m.ctx.Err() != nil {
		return
	}
	if p.installStatus().Blocked != "" {
		if p.rt != nil {
			_ = p.ensure()
		}
		return
	}
	if state, _ := p.state(); state != protocol.PluginReady && state != protocol.PluginRunning {
		return
	}
	p.lastBgTick = time.Now()
	if err := p.ensure(); err != nil {
		return
	}
	if p.m.ctx.Err() != nil {
		return
	}
	payload, _ := json.Marshal(struct {
		IntervalMs int64 `json:"intervalMs"`
		Watched    bool  `json:"watched"`
		Embedded   bool  `json:"embedded"`
	}{
		IntervalMs: interval.Milliseconds(),
		Watched:    p.watched(),
		Embedded:   p.m.cfg.Embedded,
	})
	p.inBackground = true
	p.bgDispatches = nil
	_, err := p.invoke("tick", false, string(payload))
	p.inBackground = false
	dispatches := p.bgDispatches
	p.bgDispatches = nil
	done := p.drainEffects()
	if err != nil && p.m.ctx.Err() == nil {
		p.m.cfg.Log.Debug("plugin's tick handler failed", "plugin", p.id, "err", err)
	}
	if p.m.ctx.Err() != nil {
		return
	}
	if len(dispatches) > 0 && !p.watched() {
		if notifier, ok := p.m.cfg.Agents.(SessionNotifier); ok {
			for _, d := range dispatches {
				body := cmp.Or(d.body, done.GetToast(), "Auto-fix started a fix in the background.")
				notifier.NotifySession(d.sessionID, "Auto-fix", body)
			}
		}
	}
	p.afterCall("")
}
