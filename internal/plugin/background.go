package plugin

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agentspec"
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
	Interval   int               `json:"interval,omitempty"`
	Scopes     []string          `json:"scopes,omitempty"`
	MinSandbox map[string]string `json:"min_sandbox,omitempty"`
}

func normalizeSandboxFloor(mode string) string {
	switch mode {
	case "":
		return ""
	case agentspec.SandboxWorkspaceSSH:
		return agentspec.SandboxWorkspaceSSH
	default:
		return agentspec.SandboxWorkspace
	}
}

func combineSandboxFloor(existing, current string) string {
	a := normalizeSandboxFloor(existing)
	b := normalizeSandboxFloor(current)
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return agentspec.InheritedSandbox(a, b)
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
	if spec.Interval <= 0 || len(spec.Scopes) == 0 {
		return
	}
	var scopes []string
	for _, sc := range spec.Scopes {
		if len(scopes) >= maxBackgroundScopes {
			break
		}
		if kind, _, err := parseScopeKey(sc); err == nil && kind == protocol.ScopeFolder {
			if node, _, ok := protocol.ParseFolderScope(sc); ok && sameGitNode(node, protocol.LocalScopeNode) && !slices.Contains(scopes, sc) {
				scopes = append(scopes, sc)
			}
		}
	}
	if len(scopes) == 0 {
		return
	}
	slices.Sort(scopes)
	var floors map[string]string
	for _, sc := range scopes {
		if f := normalizeSandboxFloor(spec.MinSandbox[sc]); f != "" {
			if floors == nil {
				floors = make(map[string]string)
			}
			floors[sc] = f
		}
	}
	b.spec.Interval = spec.Interval
	b.spec.Scopes = scopes
	b.spec.MinSandbox = floors
}

func (b *backgroundSchedule) get() backgroundSpec {
	b.mu.RLock()
	if b.loaded {
		cp := backgroundSpec{
			Interval:   b.spec.Interval,
			Scopes:     slices.Clone(b.spec.Scopes),
			MinSandbox: maps.Clone(b.spec.MinSandbox),
		}
		b.mu.RUnlock()
		return cp
	}
	b.mu.RUnlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loadLocked()
	return backgroundSpec{
		Interval:   b.spec.Interval,
		Scopes:     slices.Clone(b.spec.Scopes),
		MinSandbox: maps.Clone(b.spec.MinSandbox),
	}
}

func (b *backgroundSchedule) active() bool {
	s := b.get()
	return s.Interval > 0 && len(s.Scopes) > 0
}

func (b *backgroundSchedule) interval(override time.Duration) time.Duration {
	s := b.get()
	if s.Interval <= 0 || len(s.Scopes) == 0 {
		return 0
	}
	if override > 0 {
		return override
	}
	d := min(time.Duration(s.Interval)*time.Second, maxBackgroundInterval)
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

func (b *backgroundSchedule) minSandboxFor(root string) string {
	spec := b.get()
	if len(spec.MinSandbox) == 0 || root == "" {
		return ""
	}
	wantClean := cleanSlashPath(root)
	var floor string
	for sc, mode := range spec.MinSandbox {
		if mode == "" {
			continue
		}
		n, f, ok := protocol.ParseFolderScope(sc)
		if !ok || !sameGitNode(n, protocol.LocalScopeNode) || f == "" {
			continue
		}
		if localDirWithinAny(root, []string{f}) || localDirWithinAny(f, []string{root}) || cleanSlashPath(f) == wantClean {
			floor = combineSandboxFloor(floor, mode)
		}
	}
	return floor
}

func (b *backgroundSchedule) update(interval int, scopes []string, floors ...map[string]string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loadLocked()
	var incoming map[string]string
	if len(floors) > 0 {
		incoming = floors[0]
	}
	var next backgroundSpec
	if interval > 0 && len(scopes) > 0 {
		for _, sc := range scopes {
			if len(next.Scopes) >= maxBackgroundScopes {
				break
			}
			if !slices.Contains(next.Scopes, sc) {
				next.Scopes = append(next.Scopes, sc)
			}
		}
		if len(next.Scopes) > 0 {
			next.Interval = interval
			slices.Sort(next.Scopes)
			for _, sc := range next.Scopes {
				// Floor can only tighten while the scope remains scheduled.
				if f := combineSandboxFloor(b.spec.MinSandbox[sc], incoming[sc]); f != "" {
					if next.MinSandbox == nil {
						next.MinSandbox = make(map[string]string)
					}
					next.MinSandbox[sc] = f
				}
			}
		}
	}
	if next.Interval == b.spec.Interval && slices.Equal(next.Scopes, b.spec.Scopes) && maps.Equal(next.MinSandbox, b.spec.MinSandbox) {
		return false, nil
	}
	if b.path != "" {
		if next.Interval <= 0 || len(next.Scopes) == 0 {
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

// clearBackground removes any persisted background schedule for p.
func (p *plugin) clearBackground() {
	if p.bg == nil {
		return
	}
	if _, err := p.bg.update(0, nil); err != nil {
		p.m.cfg.Log.Warn("plugin background schedule clear failed", "plugin", p.id, "err", err)
	}
}

// bgInterval returns the effective background tick interval for p, or 0 when
// no background polling is scheduled. Only bundled first-party plugins may
// schedule background ticks.
func (p *plugin) bgInterval() time.Duration {
	if !p.bundled || p.bg == nil {
		return 0
	}
	return p.bg.interval(p.m.lim.BackgroundInterval)
}

// watchedFolderScopes returns the sorted canonical folder scopes currently
// watched by open block instances of p.
func (p *plugin) watchedFolderScopes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, in := range p.inst {
		if in.subs <= 0 {
			continue
		}
		if kind, _, err := parseScopeKey(in.scopeKey); err == nil && kind == protocol.ScopeFolder {
			if !slices.Contains(out, in.scopeKey) {
				out = append(out, in.scopeKey)
			}
		}
	}
	slices.Sort(out)
	return out
}

// hasUnwatchedBackgroundScope reports whether p has at least one persisted
// background folder scope not currently watched by an open block panel.
func (p *plugin) hasUnwatchedBackgroundScope() bool {
	if !p.bundled || p.bg == nil {
		return false
	}
	spec := p.bg.get()
	if spec.Interval <= 0 || len(spec.Scopes) == 0 {
		return false
	}
	for _, sc := range spec.Scopes {
		node, folder, ok := protocol.ParseFolderScope(sc)
		if !ok || !p.hasWatchedFolder(node, folder) {
			return true
		}
	}
	return false
}

func (p *plugin) collectSandboxFloors(scopes []string) map[string]string {
	inspector, ok := p.m.cfg.Agents.(SandboxInspector)
	if !ok || len(scopes) == 0 {
		return nil
	}
	var floors map[string]string
	for _, sc := range scopes {
		node, folder, ok := protocol.ParseFolderScope(sc)
		if !ok || !sameGitNode(node, protocol.LocalScopeNode) || folder == "" {
			continue
		}
		if mode := normalizeSandboxFloor(inspector.FolderSandbox(folder)); mode != "" {
			if floors == nil {
				floors = make(map[string]string)
			}
			floors[sc] = mode
		}
	}
	return floors
}

func (p *plugin) refreshBackgroundSandboxFloors() {
	if !p.bundled || p.bg == nil {
		return
	}
	spec := p.bg.get()
	if spec.Interval <= 0 || len(spec.Scopes) == 0 {
		return
	}
	floors := p.collectSandboxFloors(spec.Scopes)
	if len(floors) == 0 {
		return
	}
	if _, err := p.bg.update(spec.Interval, spec.Scopes, floors); err != nil {
		p.m.cfg.Log.Warn("plugin background sandbox floor save failed", "plugin", p.id, "err", err)
	}
}

// RefreshBackgroundSandboxFloors updates any persisted background schedules
// whose local folders now have a stricter workspace sandbox floor (for example
// when a sandboxed session opens or closes in a scheduled folder).
func (m *Manager) RefreshBackgroundSandboxFloors() {
	if m == nil {
		return
	}
	for _, p := range m.all() {
		p.refreshBackgroundSandboxFloors()
	}
}

// BackgroundMinSandbox returns the persisted minimum workspace sandbox floor
// recorded in pluginID's background schedule for root, or "" if none.
func (m *Manager) BackgroundMinSandbox(pluginID, root string) string {
	if m == nil {
		return ""
	}
	p, ok := m.plugin(pluginID)
	if !ok || p.bg == nil {
		return ""
	}
	return p.bg.minSandboxFor(root)
}

// pruneBackground drops any persisted scopes that are no longer allowed by
// GitHost (for example removed projects or deleted workspaces), updating or
// removing background.json when the set shrinks.
func (p *plugin) pruneBackground() []string {
	if !p.bundled || p.bg == nil {
		return nil
	}
	spec := p.bg.get()
	if spec.Interval <= 0 || len(spec.Scopes) == 0 {
		return nil
	}
	gh := p.m.cfg.Git
	var kept []string
	for _, sc := range spec.Scopes {
		node, folder, ok := protocol.ParseFolderScope(sc)
		if !ok || hasDotDotSegment(folder) || !sameGitNode(node, protocol.LocalScopeNode) {
			continue
		}
		if gh != nil && gh.Allowed(GitTarget{Node: gitHostNode(node), Path: folder}) {
			kept = append(kept, sc)
		}
	}
	if len(kept) != len(spec.Scopes) {
		if len(kept) == 0 {
			p.clearBackground()
			p.lastBgTick = time.Time{}
		} else if _, err := p.bg.update(spec.Interval, kept, p.collectSandboxFloors(kept)); err != nil {
			p.m.cfg.Log.Warn("plugin background schedule prune failed", "plugin", p.id, "err", err)
		}
	} else {
		p.refreshBackgroundSandboxFloors()
	}
	return kept
}

// syncBackground pulls any pending background schedule update from a bundled JS
// plugin runtime, validates authorized folder scopes, and persists it.
func (p *plugin) syncBackground() {
	if !p.bundled || p.rt == nil || p.bg == nil {
		return
	}
	if _, isJS := p.rt.(*jsRuntime); !isJS {
		return
	}
	if state, _ := p.state(); state != protocol.PluginReady && state != protocol.PluginRunning {
		p.clearBackground()
		p.lastBgTick = time.Time{}
		return
	}
	out, err := p.invoke("takeBackground", false)
	if err != nil {
		return
	}
	if out == "" {
		p.refreshBackgroundSandboxFloors()
		return
	}
	var raw backgroundSpec
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return
	}
	wasActive := p.bg.active()
	if raw.Interval <= 0 || len(raw.Scopes) == 0 {
		p.clearBackground()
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
		gt := GitTarget{Node: gitHostNode(node), Path: folder}
		if gh == nil || !gh.Allowed(gt) {
			continue
		}
		if p.hasWatchedFolder(node, folder) || p.bg.hasFolder(node, folder) {
			allowed = append(allowed, sc)
		}
	}
	if len(allowed) == 0 {
		p.clearBackground()
		p.lastBgTick = time.Time{}
		return
	}
	changed, err := p.bg.update(raw.Interval, allowed, p.collectSandboxFloors(allowed))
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

// notifyBackgroundDispatches surfaces notices for messages sent to sessions
// while a bundled plugin ran in the background, using generic plugin metadata
// rather than hardcoding any plugin-specific label.
func (p *plugin) notifyBackgroundDispatches(dispatches []bgDispatch, toast string) {
	if len(dispatches) == 0 || p.m.ctx.Err() != nil {
		return
	}
	notifier, ok := p.m.cfg.Agents.(SessionNotifier)
	if !ok {
		return
	}
	title := p.id
	fallback := fmt.Sprintf("%s sent a message in the background.", title)
	for _, d := range dispatches {
		body := cmp.Or(d.body, toast, fallback)
		notifier.NotifySession(d.sessionID, title, body)
	}
}

const (
	// maxBackgroundTickItems caps how many records one tick evaluates so a
	// multi-PR schedule round-robins across ticks without approaching Limits.Wall.
	maxBackgroundTickItems = 3
	// maxBackgroundTickBudget caps the per-tick soft wall budget passed to JS.
	maxBackgroundTickBudget = 12 * time.Second
)

// runBackgroundTick wakes the plugin if needed and runs its on.tick handler.
func (p *plugin) runBackgroundTick(interval time.Duration) {
	if !p.bundled || p.m.ctx.Err() != nil {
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
	scopes := p.pruneBackground()
	if len(scopes) == 0 {
		return
	}
	watchedScopes := p.watchedFolderScopes()
	hasUnwatched := false
	for _, sc := range scopes {
		node, folder, ok := protocol.ParseFolderScope(sc)
		if !ok || !p.hasWatchedFolder(node, folder) {
			hasUnwatched = true
			break
		}
	}
	if !hasUnwatched {
		return
	}
	p.lastBgTick = time.Now()
	if err := p.ensure(); err != nil {
		return
	}
	if p.m.ctx.Err() != nil {
		return
	}
	budgetDur := min(max(p.m.lim.Wall/2, time.Second), maxBackgroundTickBudget)
	if p.m.lim.Wall > 0 && budgetDur >= p.m.lim.Wall {
		budgetDur = p.m.lim.Wall / 2
	}
	payload, _ := json.Marshal(struct {
		IntervalMs    int64    `json:"intervalMs"`
		Watched       bool     `json:"watched"`
		Embedded      bool     `json:"embedded"`
		BudgetMs      int64    `json:"budgetMs"`
		MaxPerTick    int      `json:"maxPerTick"`
		WatchedScopes []string `json:"watchedScopes,omitempty"`
	}{
		IntervalMs:    interval.Milliseconds(),
		Watched:       p.watched(),
		Embedded:      p.m.cfg.Embedded,
		BudgetMs:      budgetDur.Milliseconds(),
		MaxPerTick:    maxBackgroundTickItems,
		WatchedScopes: watchedScopes,
	})
	prevBg := p.inBackground
	p.inBackground = true
	defer func() { p.inBackground = prevBg }()
	p.bgDispatches = nil
	_, err := p.invoke("tick", false, string(payload))
	dispatches := p.bgDispatches
	p.bgDispatches = nil
	done := p.drainEffects()
	if err != nil && p.m.ctx.Err() == nil {
		p.m.cfg.Log.Debug("plugin's tick handler failed", "plugin", p.id, "err", err)
	}
	if p.m.ctx.Err() != nil {
		return
	}
	p.notifyBackgroundDispatches(dispatches, done.GetToast())
	if !p.watched() {
		p.syncBackground()
		return
	}
	p.afterCall("")
}
