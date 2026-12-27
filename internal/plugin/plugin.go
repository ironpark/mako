package plugin

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/uiblock"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A plugin is an actor: one goroutine owns its runtime and runs what is
// asked of it, a job at a time, so its JavaScript is never entered twice
// at once; what the front-ends read of it is kept under its lock.

// maxSavedState bounds a block's state kept while its plugin sleeps.
const maxSavedState = 256 << 10

// minRefresh is the shortest time between a block's loads while it shows.
const minRefresh = 15 * time.Second

type peerOriginKey struct{}

// WithPeerOrigin marks ctx as originating from a remote peer rather than a
// local front-end, so host capabilities restricted to local user gestures
// (such as spending this node's local lightweight text model key) refuse it.
func WithPeerOrigin(ctx context.Context) context.Context {
	return context.WithValue(ctx, peerOriginKey{}, true)
}

// IsPeerOrigin reports whether ctx was marked by WithPeerOrigin.
func IsPeerOrigin(ctx context.Context) bool {
	v, _ := ctx.Value(peerOriginKey{}).(bool)
	return v
}

var errGone = errors.New("the plugin was removed")

// pluginStores groups a plugin's persistent per-plugin storage backends so
// initialization, close, and disown reset stay in one place.
type pluginStores struct {
	settings *settingsStore
	vault    *vault
	kv       *kvStore
	db       *dbStore
	datafs   *datafsStore
}

func newPluginStores(m *Manager, id, dataDir string) pluginStores {
	v := newVault(m, id)
	return pluginStores{
		settings: newSettingsStore(filepath.Join(dataDir, "settings.json"), v),
		vault:    v,
		kv:       newKVStore(filepath.Join(dataDir, "storage.json"), m.lim.Storage),
		db:       newDBStore(id, filepath.Join(dataDir, "db"), m.lim.DBQuota, m.syncClock, func() { m.invalidateSyncDigest(true) }),
		datafs:   newDatafsStore(filepath.Join(dataDir, "files"), m.lim.DataFSQuota),
	}
}

func (s *pluginStores) closeDB() {
	s.db.closeAll()
}

func (s *pluginStores) reset() {
	s.kv.reset()
	s.settings.reset()
	s.vault.reset()
	s.datafs.reset()
}

// pluginRates groups a plugin's per-API rate limiters.
type pluginRates struct {
	log        *rateLimit
	net        *rateLimit
	events     *rateLimit
	secrets    *rateLimit
	db         *rateLimit
	datafs     *rateLimit
	transcript *rateLimit
	fsRead     *rateLimit
	fsWrite    *rateLimit
	gitRead    *rateLimit
	gitRun     *rateLimit
	forgeRead  *rateLimit
	forgeList  *rateLimit
	forgeRun   *rateLimit
	messages   *rateLimit
	start      *rateLimit
	layout     *rateLimit
	decision   *rateLimit
	ask        *rateLimit
}

func newPluginRates(lim Limits) pluginRates {
	return pluginRates{
		log:        newRateLimit(lim.Logs, time.Minute),
		net:        newRateLimit(lim.HTTPPerMinute, time.Minute),
		events:     newRateLimit(lim.Events, time.Second),
		secrets:    newRateLimit(secretsPerMinute, time.Minute),
		db:         newRateLimit(dbOpsPerMinute, time.Minute),
		datafs:     newRateLimit(datafsOpsPerMinute, time.Minute),
		transcript: newRateLimit(transcriptsPerMin, time.Minute),
		fsRead:     newRateLimit(fsReadsPerMin, time.Minute),
		fsWrite:    newRateLimit(fsWritesPerMin, time.Minute),
		gitRead:    newRateLimit(gitReadsPerMin, time.Minute),
		gitRun:     newRateLimit(gitRunsPerMin, time.Minute),
		forgeRead:  newRateLimit(forgeReadsPerMin, time.Minute),
		forgeList:  newRateLimit(forgeListsPerMin, time.Minute),
		forgeRun:   newRateLimit(forgeRunsPerMin, time.Minute),
		messages:   newRateLimit(messagesPerMin, time.Minute),
		start:      newRateLimit(agentStartsPerHr, time.Hour),
		layout:     newRateLimit(layoutPatchesPerMin, time.Minute),
		decision:   newRateLimit(decisionsPerMin, time.Minute),
		ask:        newRateLimit(asksPerHour, time.Hour),
	}
}

type plugin struct {
	m           *Manager
	id          string
	bundled     bool
	bundledFS   fs.FS
	devDir      string
	jobs        chan func()
	recheck     chan struct{} // how the plugin stands as installed may have changed
	reread      chan struct{} // its folder is to be read again
	denyClose   atomic.Bool   // PluginDeny requested immediate runtime teardown
	enableReset atomic.Bool   // PluginEnable requested clearing failErr on fallback
	installID   atomic.Uint64 // owner generation, advanced on disown
	permSeq     atomic.Uint64 // authority generation, advanced on grant, deny, or manifest revocation
	mailbox     *pluginMailbox
	jobRegOnce  sync.Once
	jobReg      atomic.Pointer[jobRegistry]
	done        chan struct{}
	exited      chan struct{} // closed once the actor has stopped
	quitOnce    sync.Once
	stores      pluginStores
	rates       pluginRates
	forgeSem    chan struct{}
	gitSem      chan struct{}

	subs       *subscriptions
	bg         *backgroundSchedule
	asks       asks
	layoutBusy atomic.Bool // a change of the layout of the plugin's is under way
	pendingMu  sync.Mutex
	decJobs    map[string]context.CancelFunc
	askJobs    map[string]context.CancelFunc
	gitWatchMu sync.Mutex
	gitWatches map[gitWatchKey]*watcherSubscription
	gitCache   gitCache // what was read of repositories, while unchanged

	mu           sync.Mutex
	folder       string // the folder's fingerprint last seen
	v            *version
	read         bool   // its folder was read once, and it is listed
	loadErr      error  // why the folder's newest version is not running
	stale        bool   // v is older than the folder's newest, which failed
	failErr      string // why the plugin was stopped; until its folder changes or it is enabled
	running      bool
	nextMountGen uint64 // allocated under mu, including across instance eviction
	inst         map[string]*instance
	changed      chan struct{}
	logs         []*protocol.PluginLog

	// The actor's alone.
	pendingReloads  []*hostapi.BlockInstance
	reloadScheduled bool
	rt              pluginRuntime
	saved           map[string]string // blocks' states while the runtime is down
	failures        int               // the handlers' calls failed in a row
	refreshing      bool              // tick is loading blocks again
	// renderFailures are the renders failed in a row.
	renderFailures int
	lastUsed       time.Time
	lastBgTick     time.Time

	// dataMu fences local disk Host API calls (storage, db, datafs, secrets,
	// settings, files, event subscriptions) from detached qngg.Async goroutines
	// against closeRuntime, db.closeAll, plugin disown, and actor shutdown.
	// External/potentially stalled I/O (forge, http, git, agents) does not hold
	// dataMu so shutdown stays prompt.
	dataMu     sync.RWMutex
	dataClosed bool
	dataGen    uint64

	// effectMu guards the active call context flags and per-call effects so
	// concurrent async host calls (qngg.Async) read and update them safely.
	effectMu       sync.Mutex
	invocations    invocationTable
	inBackground   bool
	bgDispatches   []bgDispatch
	peerOrigin     bool                 // the call under way originated from a mesh peer
	activeInstance string               // block instance key during load, render, or event
	effects        *protocol.PluginDone // window effects of the invocation being collected
}

const maxPluginLogs = 40

func (p *plugin) recordLog(level, msg string) {
	if level == "" {
		level = "info"
	}
	entry := &protocol.PluginLog{
		At:      time.Now().UnixMilli(),
		Level:   level,
		Message: protocol.Printable(msg),
	}
	p.mu.Lock()
	p.logs = append(p.logs, entry)
	if len(p.logs) > maxPluginLogs {
		p.logs = p.logs[len(p.logs)-maxPluginLogs:]
	}
	p.mu.Unlock()
}

// maxScopeInstancesPerBlock bounds how many scope instances of one block stay
// cached in memory and JS heap at once; actively watched instances are never
// evicted.
const maxScopeInstancesPerBlock = 16

// instance is one (block, scope, instID) instance of a plugin: its state lives
// in the runtime; its tree, last error, watchers, and LRU timestamp here.
type instance struct {
	key      string        // instanceKeyOf(id, scopeKey, instID)
	id       string        // block ID from manifest
	scopeKey string        // canonical scope key: "", "space:<id>", "project:<id>", "session:<id>", "folder:<node>/<b64>"
	instID   string        // optional custom tab instance key (revision 49)
	params   string        // optional validated JSON object string for tab params (revision 49)
	locale   string        // active BCP-47 locale for this instance; guarded by plugin.mu
	tree     *uiblock.Tree // the last render that read; guarded by plugin.mu
	err      string        // the last call's error; guarded by plugin.mu
	mountGen uint64        // last mount lifetime, guarded by plugin.mu
	subs     int           // the streams watching it; guarded by plugin.mu
	solo     int           // the streams watching it with View.Standalone; guarded by plugin.mu
	loading  bool          // true while load() is running; guarded by plugin.mu
	dirty    bool          // watch notified while loading or pending reload; guarded by plugin.mu
	lastUsed time.Time     // LRU timestamp; guarded by plugin.mu

	loaded   bool      // the actor's: load ran since the runtime started
	lastLoad time.Time // when it last ran, or failed; guarded by plugin.mu
	refresh  time.Duration
}

// standaloneLocked reports whether all current watchers present this block solo.
// Caller must hold p.mu.
func (in *instance) standaloneLocked() bool {
	return in.subs > 0 && in.solo == in.subs
}

// getOrCreateInstanceLocked returns the instance for (blockID, scopeKey, instID),
// creating it if absent and evicting LRU unwatched instances beyond
// maxScopeInstancesPerBlock, along with whether params changed on an existing
// instance (the caller must clear in.loaded on the plugin actor goroutine).
// Caller must hold p.mu.
func (p *plugin) getOrCreateInstanceLocked(blockID, scopeKey, instID, params string) (*instance, []string, bool) {
	key := instanceKeyOf(blockID, scopeKey, instID)
	now := time.Now()
	if in, ok := p.inst[key]; ok {
		in.lastUsed = now
		paramsChanged := false
		if params != "" && params != in.params {
			in.params = params
			paramsChanged = true
		}
		return in, nil, paramsChanged
	}
	in := &instance{key: key, id: blockID, scopeKey: scopeKey, instID: instID, params: params, lastUsed: now}
	p.inst[key] = in
	evicted := p.trimBlockInstancesLocked(blockID, key)
	return in, evicted, false
}

// trimBlockInstancesLocked evicts the least-recently-used unwatched instances
// for blockID (excluding keepKey) while total instances for blockID exceed
// maxScopeInstancesPerBlock. Caller must hold p.mu.
func (p *plugin) trimBlockInstancesLocked(blockID, keepKey string) []string {
	var evicted []string
	for {
		count := 0
		var victim *instance
		for _, in := range p.inst {
			if in.id != blockID {
				continue
			}
			count++
			if in.subs > 0 || in.key == keepKey {
				continue
			}
			if victim == nil || in.lastUsed.Before(victim.lastUsed) || (in.lastUsed.Equal(victim.lastUsed) && in.key < victim.key) {
				victim = in
			}
		}
		if count <= maxScopeInstancesPerBlock || victim == nil {
			break
		}
		delete(p.inst, victim.key)
		evicted = append(evicted, victim.key)
	}
	return evicted
}

func newPlugin(m *Manager, id string) *plugin {
	data := filepath.Join(m.cfg.DataDir, id)
	p := &plugin{
		m: m, id: id,
		jobs:       make(chan func(), 32),
		recheck:    make(chan struct{}, 1),
		reread:     make(chan struct{}, 1),
		mailbox:    newPluginMailbox(),
		done:       make(chan struct{}),
		exited:     make(chan struct{}),
		stores:     newPluginStores(m, id, data),
		rates:      newPluginRates(m.lim),
		forgeSem:   make(chan struct{}, maxConcurrentForgeCalls),
		gitSem:     make(chan struct{}, maxConcurrentGitReadCalls),
		decJobs:    map[string]context.CancelFunc{},
		askJobs:    map[string]context.CancelFunc{},
		gitWatches: map[gitWatchKey]*watcherSubscription{},
		subs:       &subscriptions{path: filepath.Join(data, "event-subscriptions.json")},
		bg:         &backgroundSchedule{path: filepath.Join(data, "background.json")},
		inst:       map[string]*instance{},
		changed:    make(chan struct{}),
		saved:      map[string]string{},
	}
	m.installMu.Lock()
	p.installID.Store(loadInstallID(m.cfg.DataDir, id))
	m.installMu.Unlock()
	return p
}

// run is the actor: it runs jobs until the plugin is removed or the
// manager stops, and stops an idle runtime and reloads blocks on time.
func (p *plugin) run(ctx context.Context) {
	tickEvery := cmp.Or(p.m.lim.TickInterval, time.Second)
	tick := time.NewTicker(tickEvery)
	defer func() {
		p.closeRuntime()
		p.dataMu.Lock()
		p.dataClosed = true
		p.stores.closeDB()
		p.dataMu.Unlock()
		tick.Stop()
		p.mailbox.mu.Lock()
		p.mailbox.controls = nil
		p.mailbox.mu.Unlock()
		close(p.exited)
	}()
	for {
		select {
		case <-p.recheck:
			p.restand()
			continue
		case <-p.reread:
			p.reload()
			continue
		default:
		}
		select {
		case job := <-p.jobs:
			job()
		case <-p.recheck:
			p.restand()
		case <-p.reread:
			p.reload()
		case <-p.mailbox.wakeCh:
			p.drainMailbox()
		case <-tick.C:
			p.tick()
		case <-p.done:
			return
		case <-ctx.Done():
			return
		}
	}
}

// signalRecheck nudges the actor via its non-droppable cap-1 recheck channel.
func (p *plugin) signalRecheck() {
	// Deny commits its epoch before signaling, even if the actor is busy.
	p.mailbox.mu.Lock()
	p.syncMailboxFenceLocked()
	p.mailbox.mu.Unlock()
	select {
	case <-p.done:
		return
	default:
	}
	select {
	case p.recheck <- struct{}{}:
	default:
	}
}

// signalReread has the actor read the plugin's folder again, before the jobs
// it has yet to run. However full their queue, a change is not lost.
func (p *plugin) signalReread() {
	select {
	case p.reread <- struct{}{}:
	default:
	}
}

// post queues a job, unless the queue is full or the plugin gone.
func (p *plugin) post(job func()) bool {
	select {
	case <-p.done:
		return false
	default:
	}
	select {
	case p.jobs <- job:
		return true
	default:
		return false
	}
}

// do runs job on the actor and waits for it, as long as ctx lets it.
func (p *plugin) do(ctx context.Context, job func() error) error {
	_, err := p.doValue(ctx, func() (struct{}, error) { return struct{}{}, job() })
	return err
}

// doValue is do for a job with a result. A job whose caller gave up before
// it began is not run: the caller was told it failed, and may ask again. One
// under way runs to its end, its result dropped.
func (p *plugin) doValue[T any](ctx context.Context, job func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	var none T
	res := make(chan result, 1)
	select {
	case p.jobs <- func() {
		if ctx.Err() != nil {
			return
		}
		previous := p.setPeerOrigin(IsPeerOrigin(ctx))
		defer p.setPeerOrigin(previous)
		v, err := job()
		res <- result{v, err}
	}:
	case <-p.done:
		return none, errGone
	case <-ctx.Done():
		return none, ctx.Err()
	}
	select {
	case r := <-res:
		return r.v, r.err
	case <-p.done:
		return none, errGone
	case <-ctx.Done():
		return none, ctx.Err()
	}
}

func (p *plugin) quit() {
	p.quitOnce.Do(func() {
		p.rotateInstallID()
		p.cancelPending(cancelRemove)
		close(p.done)
		p.purgeMailbox()
		p.bump()
	})
}

// noteFolder records the folder's fingerprint, reporting a change.
func (p *plugin) noteFolder(print string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if print == p.folder {
		return false
	}
	p.folder = print
	return true
}

// bump tells the streams watching the plugin's blocks to look again.
func (p *plugin) bump() {
	p.mu.Lock()
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
}

// status changes something a listing shows: the streams look again and
// the front-ends are told.
func (p *plugin) status(fn func()) {
	p.mu.Lock()
	wasRunning, previousVersion := p.running, p.v
	fn()
	started := !wasRunning && p.running
	reloaded := previousVersion != p.v
	// Dropping a manifest permission revokes work captured by that version,
	// even if a subsequent reload declares the permission again.
	revoked := reloaded && previousVersion != nil && slices.ContainsFunc(previousVersion.man.Permissions, func(perm string) bool {
		return p.v == nil || !slices.Contains(p.v.man.Permissions, perm)
	})
	if revoked {
		p.permSeq.Add(1)
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
	if revoked {
		p.mailbox.mu.Lock()
		p.syncMailboxFenceLocked()
		p.mailbox.mu.Unlock()
	}
	if reloaded {
		p.resetMailboxHandlers()
	} else if started {
		p.mailbox.signal()
	}
	p.m.cfg.Changed()
}

// listed says the plugin's folder was read once, so that a listing shows
// how it stands rather than that it has not been read.
func (p *plugin) listed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.read
}

func (p *plugin) current() *version {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.v
}

func (p *plugin) setPeerOrigin(v bool) bool {
	p.effectMu.Lock()
	prev := p.peerOrigin
	p.peerOrigin = v
	p.effectMu.Unlock()
	return prev
}

func (p *plugin) isInBackground() bool {
	p.effectMu.Lock()
	defer p.effectMu.Unlock()
	return p.inBackground
}

func (p *plugin) setInBackground(v bool) bool {
	p.effectMu.Lock()
	prev := p.inBackground
	p.inBackground = v
	p.effectMu.Unlock()
	return prev
}

func (p *plugin) setActiveInstance(key string) string {
	p.effectMu.Lock()
	prev := p.activeInstance
	p.activeInstance = key
	p.effectMu.Unlock()
	return prev
}

func (p *plugin) addBgDispatch(d bgDispatch) {
	p.effectMu.Lock()
	p.bgDispatches = append(p.bgDispatches, d)
	p.effectMu.Unlock()
}

func (p *plugin) takeBgDispatches() []bgDispatch {
	p.effectMu.Lock()
	dispatches := p.bgDispatches
	p.bgDispatches = nil
	p.effectMu.Unlock()
	return dispatches
}

func (p *plugin) resetBgDispatches() {
	p.effectMu.Lock()
	p.bgDispatches = nil
	p.effectMu.Unlock()
}

// drainEffects returns and clears the gesture effects queued during a call.
func (p *plugin) drainEffects() *protocol.PluginDone {
	p.effectMu.Lock()
	done := p.effects
	p.effects = nil
	p.effectMu.Unlock()
	if done == nil {
		return &protocol.PluginDone{}
	}
	return done
}

// stateLocked is how the plugin stands, and why: a plugin blocked stands
// so before anything else it might, and whatever the user said.
func (p *plugin) stateLocked(g grantEntry, st InstallStatus) (string, string) {
	g = p.grantForLocked(g)
	switch {
	case p.v == nil:
		if p.loadErr != nil {
			return protocol.PluginFailed, p.loadErr.Error()
		}
		return protocol.PluginFailed, "its folder has not been read"
	case st.Blocked != "":
		return protocol.PluginBlocked, st.Blocked
	case g.Disabled:
		return protocol.PluginDisabled, ""
	}
	if ask := asked(p.v.man, g.Granted); len(ask) > 0 {
		for _, a := range ask {
			if !slices.Contains(g.Denied, a) {
				return protocol.PluginWaiting, ""
			}
		}
		return protocol.PluginDenied, ""
	}
	switch {
	case p.failErr != "":
		return protocol.PluginFailed, p.failErr
	case p.running:
		return protocol.PluginRunning, ""
	}
	return protocol.PluginReady, ""
}

func (p *plugin) state() (string, string) {
	g, st := p.m.grant.get(p.id), p.installStatus()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stateLocked(g, st)
}

// info is the plugin as a listing shows it. What it keeps is asked of its
// stores without p.mu, which its events need.
func (p *plugin) info() *protocol.PluginInfo {
	out, man := p.standing()
	if man == nil {
		return out
	}
	for _, s := range man.Settings {
		set, err := p.stores.settings.forFront(s)
		if err != nil && out.Error == "" {
			out.Error = protocol.Printable("its settings were not read: " + err.Error())
		}
		out.Settings = append(out.Settings, set)
	}
	out.StorageUsed = int64(p.stores.kv.used())
	out.StorageQuota = int64(p.m.lim.Storage)
	out.DbUsed = p.stores.db.used()
	out.DbQuota = int64(p.m.lim.DBQuota)
	return out
}

// standing is info but for what the plugin keeps, and the manifest it is
// of, nil for a plugin that has none.
func (p *plugin) standing() (*protocol.PluginInfo, *Manifest) {
	g, st := p.m.grant.get(p.id), p.installStatus()
	p.mu.Lock()
	defer p.mu.Unlock()
	g = p.grantForLocked(g)
	state, err := p.stateLocked(g, st)
	out := &protocol.PluginInfo{Id: p.id, State: state, Error: err, Stale: p.stale,
		Installed: st.Installed, Source: st.Source, Key: st.Key, Update: st.Update, Blocked: st.Blocked,
		Bundled: p.bundled, InstallId: p.currentInstallID(), AuthEpoch: p.currentAuthEpoch()}
	if legacy, ok := errors.AsType[*LegacyAPIError](p.loadErr); ok {
		out.LegacyApi = &protocol.PluginLegacyApi{
			Got: uint32(legacy.Got), Want: uint32(legacy.Want),
			MigrationHint: "See docs/plugins.md#migrating-from-api-v1-to-api-v2",
		}
	}
	if p.stale && err == "" && p.loadErr != nil {
		out.Error = p.loadErr.Error()
	}
	// Both may quote what the plugin's package or its code wrote.
	out.Error, out.Blocked = protocol.Printable(out.Error), protocol.Printable(out.Blocked)
	if p.v == nil {
		return out, nil
	}
	man := p.v.man
	out.Version, out.Publisher = man.Version, man.Publisher
	out.Permissions = man.Permissions
	switch state {
	case protocol.PluginWaiting, protocol.PluginDenied, protocol.PluginBlocked, protocol.PluginDisabled:
		// Nothing of a plugin the user has not let run is drawn.
	default:
		out.Icons = p.v.icons
	}
	out.Granted = grantsOf(man, g.Granted).list(man)
	out.AgentAsk, out.AgentsAllowed = p.asks.get().info(), g.AgentsAllowed || len(g.AsksAllowed) > 0
	out.Asked = asked(man, g.Granted)
	for _, b := range man.Blocks {
		if b.Hidden {
			continue
		}
		info := &protocol.PluginBlock{Name: blockName(p.id, b.ID), Title: b.Title, Icon: b.Icon, Slots: b.Slots, Scope: b.Scope}
		if b.Aside != "" {
			info.Aside = blockName(p.id, b.Aside)
		}
		out.Blocks = append(out.Blocks, info)
	}
	for _, c := range man.Commands {
		if c.Hidden {
			continue
		}
		out.Commands = append(out.Commands, &protocol.PluginCommand{Id: c.ID, Title: c.Title})
	}
	for _, tl := range man.Tools {
		out.Tools = append(out.Tools, &protocol.PluginTool{Id: tl.ID, Description: tl.Description, Scope: tl.Scope})
	}
	if len(p.logs) > 0 {
		out.Logs = append([]*protocol.PluginLog(nil), p.logs...)
	}
	return out, man
}

// list is the grants in the manifest's order.
func (g grants) list(m *Manifest) []string {
	var out []string
	for _, p := range m.Permissions {
		if g[p] {
			out = append(out, p)
		}
	}
	return out
}

// hasGrant reports whether the plugin currently holds perm without allocating.
func (p *plugin) hasGrant(perm string) bool {
	if perm == hostapi.PermNone {
		return true
	}
	v := p.current()
	if v == nil {
		return false
	}
	if p.bundled {
		if perm == hostapi.PermNet {
			for _, mp := range v.man.Permissions {
				if strings.HasPrefix(mp, hostapi.PermNet+":") {
					return true
				}
			}
			return false
		}
		return slices.Contains(v.man.Permissions, perm)
	}
	return p.m.grant.hasPermission(p.id, perm, v.man.Permissions)
}

type pluginGrants struct{ p *plugin }

func (g pluginGrants) Has(perm string) bool { return g.p.hasGrant(perm) }

// LoadErr returns the diagnostic from reading the plugin's latest version.
// A legacy manifest can be inspected with errors.As before a guest is created.
func (m *Manager) LoadErr(id string) error {
	p, ok := m.plugin(id)
	if !ok {
		return errGone
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loadErr
}
