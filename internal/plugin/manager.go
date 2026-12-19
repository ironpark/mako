// Package plugin runs the node's plugins in the daemon: each in a sandbox
// of its own (qngg, QuickJS on WebAssembly), started when one of its
// blocks shows or one of its commands runs and stopped once idle, reaching
// mako only through the Host API (internal/plugin/hostapi), whose every
// call is checked against what the user allowed it. A plugin draws its
// blocks as trees of a fixed vocabulary, which go to the front-ends as
// the protocol's messages, first whole and then as patches. See
// docs/plugins.md.
//
// In this version every plugin is a folder of the daemon's plugins
// folder, read again whenever it changes, as in development.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/qnggcache"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Limits bound what a plugin may use. The zero value of a field takes its
// default (DefaultLimits).
type Limits struct {
	Memory             int           // its JavaScript heap, in bytes
	Stack              int           // its JavaScript stack, in bytes
	CPU                time.Duration // a call's JavaScript time
	Wall               time.Duration // a call's time in all, host work included
	Idle               time.Duration // with nothing shown or run, until it is stopped
	Failures           int           // calls failed in a row, after which it is stopped
	Storage            int           // its store's bytes
	DBQuota            int           // its SQLite databases' bytes across all scopes
	DataFSQuota        int           // its private data files' bytes across all scopes
	Events             int           // events a second from the front-ends, beyond which they are refused
	Updates            time.Duration // between two updates of a block on a stream
	HTTPTimeout        time.Duration // an HTTP request's
	HTTPBody           int           // an HTTP response's bytes
	HTTPPerMinute      int           // HTTP requests a minute
	Logs               int           // log lines a minute
	TickInterval       time.Duration // actor ticker cadence (default 1s; tests may shorten)
	BackgroundInterval time.Duration // overrides scheduled background tick interval when > 0 (for tests)
}

// DefaultLimits are the limits a plugin runs under.
var DefaultLimits = Limits{
	Memory:        64 << 20,
	Stack:         1 << 20,
	CPU:           5 * time.Second,
	Wall:          30 * time.Second,
	Idle:          5 * time.Minute,
	Failures:      3,
	Storage:       1 << 20,
	DBQuota:       defaultDBQuota,
	DataFSQuota:   defaultDataFSQuota,
	Events:        20,
	Updates:       100 * time.Millisecond,
	HTTPTimeout:   10 * time.Second,
	HTTPBody:      1 << 20,
	HTTPPerMinute: 60,
	Logs:          120,
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits
	pick := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	pickD := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	pick(&l.Memory, d.Memory)
	pick(&l.Stack, d.Stack)
	pickD(&l.CPU, d.CPU)
	pickD(&l.Wall, d.Wall)
	pickD(&l.Idle, d.Idle)
	pick(&l.Failures, d.Failures)
	pick(&l.Storage, d.Storage)
	pick(&l.DBQuota, d.DBQuota)
	pick(&l.DataFSQuota, d.DataFSQuota)
	pick(&l.Events, d.Events)
	pickD(&l.Updates, d.Updates)
	pickD(&l.HTTPTimeout, d.HTTPTimeout)
	pick(&l.HTTPBody, d.HTTPBody)
	pick(&l.HTTPPerMinute, d.HTTPPerMinute)
	pick(&l.Logs, d.Logs)
	return l
}

// Config is what a Manager runs with.
type Config struct {
	// Dir is the plugins' folder, a folder of each, named for its ID.
	Dir string
	// DataDir holds what each plugin keeps on this node, its settings and
	// store, a folder of each; and the user's grants, beside it.
	DataDir string
	Log     *slog.Logger
	// Sessions lists the node's sessions, for sessions:read.
	Sessions func() []*protocol.SessionInfo
	// Nodes lists this node and known mesh peers, for sessions:read;
	// nil synthesizes a self node from NodeID when non-empty.
	Nodes func() []*protocol.Node
	// MeshSessions lists sessions across this node and reachable trusted
	// peers, for sessions:read; nil falls back to Sessions.
	MeshSessions func() []*protocol.SessionInfo
	// Transcript reads a page of a session's conversation, for
	// sessions:read; nil reads none.
	Transcript TranscriptFunc
	// Projects lists the projects this node knows, and their folders on
	// it, for fs:project; nil knows none.
	Projects func() []ProjectRoots
	// ResolveScope enriches a canonical scope key ("space:<id>", "project:<id>",
	// "session:<id>") with human-readable names and project roots; when nil,
	// ScopeContext is populated from scopeKey alone.
	ResolveScope func(scopeKey string) ScopeContext
	// Agents carries out sessions:write; nil for none.
	Agents AgentHost
	// Decisions carries out decision; nil for none (Status: unavailable).
	Decisions DecisionHost
	// Asks carries out agents:ask; nil for none.
	Asks AskHost
	// Layout carries out layout:write; nil for none.
	Layout LayoutHost
	// Git carries out git:read and git:write; nil for unavailable.
	Git GitHost
	// Forge carries out forge:read; nil for unavailable.
	Forge ForgeHost
	// Bundled holds first-party plugins embedded in the binary, one folder per
	// plugin ID at its root; nil for none.
	Bundled fs.FS
	// BundledDev is an optional on-disk folder overriding Bundled during
	// development so edits hot-reload on the poll interval.
	BundledDev string
	// Changed is told when the list of plugins, or how one stands, changes.
	Changed func()
	// NodeID identifies this node in CRDT HLC stamps for db:sync replication.
	NodeID string
	// SyncChanged is called whenever a plugin's P2P-synced SQLite tables change.
	SyncChanged func()
	// ConfigSyncChanged is called whenever a plugin's synced configuration
	// (disabled flag or non-secret setting) changes locally.
	ConfigSyncChanged func()
	// Poll is how often the folder is read for changes; 0 for a second.
	Poll   time.Duration
	Limits Limits
	// Installs says which plugins were installed from a registry, and
	// which a registry blocks; nil for none.
	Installs Installs
	// Keychain is the system's store the plugins' secrets are kept in;
	// nil keeps them in a file of each plugin's, KeychainNote saying why.
	Keychain     keychain.Keychain
	KeychainNote string
	// NetTest sends the requests for a host to another base URL, a test's
	// server on loopback (internal/testhooks). The host must still be
	// granted. It is for tests alone.
	NetTest map[string]string
	// Embedded reports that this manager runs inside the desktop app's
	// embedded daemon (which stops when the app quits), rather than a
	// standalone makod process.
	Embedded bool
}

// Manager runs the plugins of a folder.
type Manager struct {
	cfg     Config
	lim     Limits
	liveLim atomic.Pointer[Limits]
	net     *fetcher
	ctx     context.Context
	stop    context.CancelFunc
	grant   *grantStore
	// installs is Config.Installs, or none.
	installs Installs
	// scanMu keeps the folder's readings, and its changes by Replace and
	// Remove, one at a time.
	scanMu    sync.Mutex
	installMu sync.Mutex // serializes install identity changes and private directory removal

	mu            sync.Mutex
	plugins       map[string]*plugin
	workerMu      sync.Mutex // orders worker registration against shutdown
	wg            sync.WaitGroup
	lifecycleSink atomic.Pointer[lifecycleSink]
	watchersOnce  sync.Once
	watchers      *watcherRegistry

	syncClock         *syncClock
	syncDigestMu      sync.Mutex
	syncDigest        []byte
	syncDigestValid   bool
	syncDigestGen     uint64                  // bumped on every invalidation, so a fill racing a write is dropped
	syncDigestExpires int64                   // unix ms the oldest synced tombstone expires at; 0 if none
	syncPeers         map[string]syncPeerMemo // peer -> last exchange that changed neither side
}

// New makes a Manager; Run starts it.
func New(cfg Config) *Manager {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Poll <= 0 {
		cfg.Poll = time.Second
	}
	if cfg.Sessions == nil {
		cfg.Sessions = func() []*protocol.SessionInfo { return nil }
	}
	if cfg.Nodes == nil {
		nodeID := cfg.NodeID
		cfg.Nodes = func() []*protocol.Node {
			if nodeID == "" {
				return nil
			}
			return []*protocol.Node{{Id: nodeID, Name: nodeID, Source: "self"}}
		}
	}
	if cfg.MeshSessions == nil {
		cfg.MeshSessions = cfg.Sessions
	}
	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}
	if cfg.Installs == nil {
		cfg.Installs = noInstalls{}
	}
	lim := cfg.Limits.withDefaults()
	ctx, stop := context.WithCancel(context.Background())
	var grant *grantStore
	if cfg.DataDir != "" {
		grant = loadGrants(filepath.Join(cfg.DataDir, "grants.json"), cfg.Log)
	} else {
		grant = &grantStore{data: map[string]grantEntry{}}
	}
	return &Manager{
		cfg: cfg, lim: lim, ctx: ctx, stop: stop, installs: cfg.Installs,
		net:       newFetcher(lim, cfg.Log, cfg.NetTest),
		grant:     grant,
		plugins:   map[string]*plugin{},
		syncClock: newSyncClock(cfg.NodeID),
	}
}

// runtimeLimits returns the current effective Limits (falling back to m.lim).
func (m *Manager) runtimeLimits() Limits {
	if p := m.liveLim.Load(); p != nil {
		return *p
	}
	return m.lim
}

// SetRuntimeLimits updates the JS runtime execution budgets (memory, stack,
// CPU timeout, wall timeout) applied to subsequent plugin invocations and
// runtime startups. Zero values fall back to DefaultLimits.
func (m *Manager) SetRuntimeLimits(memory, stack int, cpu, wall time.Duration) {
	if m == nil {
		return
	}
	next := m.lim
	if memory > 0 {
		next.Memory = memory
	} else {
		next.Memory = DefaultLimits.Memory
	}
	if stack > 0 {
		next.Stack = stack
	} else {
		next.Stack = DefaultLimits.Stack
	}
	if cpu > 0 {
		next.CPU = cpu
	} else {
		next.CPU = DefaultLimits.CPU
	}
	if wall > 0 {
		next.Wall = wall
	} else {
		next.Wall = DefaultLimits.Wall
	}
	m.liveLim.Store(&next)
}

// Run reads the folder for plugins, and again every Poll, until ctx ends;
// then it stops them all.
func (m *Manager) Run(ctx context.Context) {
	defer m.shutdown()
	if len(m.cfg.NetTest) > 0 {
		m.cfg.Log.Warn("plugins' HTTP is sent to test servers", "hosts", m.cfg.NetTest)
	}
	m.loadBundled()
	m.scan()
	t := time.NewTicker(m.cfg.Poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.scan()
		}
	}
}

func (m *Manager) startWorker(run func()) bool {
	m.workerMu.Lock()
	defer m.workerMu.Unlock()
	if m.ctx.Err() != nil {
		return false
	}
	m.wg.Go(run)
	return true
}

func (m *Manager) shutdown() {
	m.workerMu.Lock()
	m.stop()
	m.workerMu.Unlock()
	m.wg.Wait()
	if m.cfg.DataDir != "" {
		// Fence any background qngg/aot RegExp JIT writes targeting this
		// manager's compiled cache directory before Run returns.
		qnggcache.Evict(qnggcache.Dir(filepath.Join(m.cfg.DataDir, ".compiled")))
	}
}

// scan reads the folder: a plugin new to it is started, one whose files
// changed is read again, and one gone is stopped.
func (m *Manager) scan() {
	m.scanMu.Lock()
	defer m.scanMu.Unlock()
	m.scanBundledDev()
	var entries []os.DirEntry
	if m.cfg.Dir != "" {
		entries, _ = os.ReadDir(m.cfg.Dir)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !pluginmanifest.ValidIDFormat(name) {
			continue
		}
		if m.isBundled(name) {
			continue
		}
		seen[name] = true
		print := fingerprint(m.cfg.Dir, name)
		m.mu.Lock()
		p, ok := m.plugins[name]
		if !ok {
			p = newPlugin(m, name)
			if !m.startPluginLocked(p) {
				m.mu.Unlock()
				return
			}
		}
		m.mu.Unlock()
		if p.noteFolder(print) {
			p.post(func() { p.reload() })
		}
	}
	m.mu.Lock()
	var gone []*plugin
	for id, p := range m.plugins {
		if p.bundled {
			continue
		}
		if !seen[id] {
			gone = append(gone, p)
			delete(m.plugins, id)
		}
	}
	m.mu.Unlock()
	for _, p := range gone {
		p.quit()
	}
	if len(gone) > 0 {
		m.invalidateSyncDigest(true)
		m.cfg.Changed()
	}
}

func (m *Manager) startPluginLocked(p *plugin) bool {
	if !m.startWorker(func() { p.run(m.ctx) }) {
		return false
	}
	m.plugins[p.id] = p
	return true
}

func (m *Manager) plugin(id string) (*plugin, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.plugins[id]
	return p, ok
}

func (m *Manager) all() []*plugin {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*plugin, 0, len(m.plugins))
	for _, p := range m.plugins {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *plugin) int { return strings.Compare(a.id, b.id) })
	return out
}

// List is the plugins as they stand, by ID.
func (m *Manager) List() []*protocol.PluginInfo {
	var out []*protocol.PluginInfo
	for _, p := range m.all() {
		if p.listed() {
			out = append(out, p.info())
		}
	}
	return out
}

// blockPropsForScope returns the layoutdoc JSON schema for a plugin block's
// props: global blocks take no props, while scoped blocks ("space", "project",
// "session", "folder") accept an optional pinned "scope" string property.
func blockPropsForScope(scope string) map[string]any {
	switch scope {
	case protocol.ScopeSpace, protocol.ScopeProject, protocol.ScopeSession, protocol.ScopeFolder:
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"scope": map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		}
	default:
		return layoutdoc.NoProps()
	}
}

// Blocks are the blocks the plugins contribute, for the catalog agents
// read.
func (m *Manager) Blocks() []layoutdoc.Block {
	var out []layoutdoc.Block
	for _, p := range m.all() {
		v := p.current()
		if v == nil {
			continue
		}
		for _, b := range v.man.Blocks {
			if b.Hidden {
				continue
			}
			out = append(out, layoutdoc.Block{Name: blockName(p.id, b.ID), Title: b.Title, Props: blockPropsForScope(b.Scope)})
		}
	}
	return out
}

// BlockProps makes the plugins' blocks a layoutdoc.Catalog. Global blocks take
// no props; scoped blocks accept an optional pinned "scope" string property.
func (m *Manager) BlockProps(name string) (map[string]any, bool) {
	id, block, ok := splitBlock(name)
	if !ok {
		return nil, false
	}
	p, ok := m.plugin(id)
	if !ok {
		return nil, false
	}
	v := p.current()
	if v == nil {
		return nil, false
	}
	for _, b := range v.man.Blocks {
		if b.ID == block {
			if b.Hidden {
				return nil, false
			}
			return blockPropsForScope(b.Scope), true
		}
	}
	return nil, false
}

// blockName is a plugin's block's registered name: plugin:<id>/<block>.
// Both parts are the daemon's to join, from the plugin's own ID and a
// block its manifest declares, so no plugin names another's block.
func blockName(id, block string) string { return "plugin:" + id + "/" + block }

// splitBlock takes a block's name apart into the plugin's ID and the
// block's.
func splitBlock(name string) (id, block string, ok bool) {
	rest, ok := strings.CutPrefix(name, "plugin:")
	if !ok {
		return "", "", false
	}
	id, block, ok = strings.Cut(rest, "/")
	if !ok || !pluginmanifest.ValidIDFormat(id) || !pluginmanifest.ValidPartID(block) {
		return "", "", false
	}
	return id, block, true
}

// grantStore is what the user allowed each plugin, and refused, kept on
// this node alone.
type grantStore struct {
	mu      sync.RWMutex
	path    string
	data    map[string]grantEntry
	loadErr error
}

type grantEntry struct {
	// Granted are the permissions the user allowed.
	Granted []string `json:"granted,omitempty"`
	// Denied are the permissions the plugin asked for when the user
	// refused them; asked for again as they stand, the plugin stays
	// refused, and asking for others, it asks again.
	Denied []string `json:"denied,omitempty"`
	// Disabled says the user turned the plugin off.
	Disabled bool `json:"disabled,omitempty"`
	// AgentsAllowed says the user let the plugin start agents without
	// asking each time.
	AgentsAllowed bool `json:"agents_allowed,omitempty"`
	// AsksAllowed lists "agent/profile" pairs the user let the plugin ask
	// without asking each time.
	AsksAllowed []string `json:"asks_allowed,omitempty"`
}

func loadGrants(path string, log *slog.Logger) *grantStore {
	g := &grantStore{path: path, data: map[string]grantEntry{}}
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			g.loadErr = fmt.Errorf("read grants: %w", err)
			if log != nil {
				log.Error("plugin grants store could not be read", "path", path, "err", err)
			}
		}
		return g
	}
	var data map[string]grantEntry
	if err := json.Unmarshal(b, &data); err != nil {
		g.loadErr = fmt.Errorf("parse grants: %w", err)
		if log != nil {
			log.Error("plugin grants store is corrupt", "path", path, "err", err)
		}
		return g
	}
	if data == nil {
		g.loadErr = errors.New("parse grants: null JSON object")
		if log != nil {
			log.Error("plugin grants store is null", "path", path)
		}
		return g
	}
	g.data = data
	return g
}

func (g *grantStore) get(id string) grantEntry {
	g.mu.RLock()
	defer g.mu.RUnlock()
	e := g.data[id]
	e.Granted, e.Denied, e.AsksAllowed = slices.Clone(e.Granted), slices.Clone(e.Denied), slices.Clone(e.AsksAllowed)
	return e
}

func (g *grantStore) hasPermission(id, perm string, manifestPerms []string) bool {
	if perm == hostapi.PermNone {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	e := g.data[id]
	if perm == hostapi.PermNet {
		for _, mp := range manifestPerms {
			if strings.HasPrefix(mp, hostapi.PermNet+":") && slices.Contains(e.Granted, mp) {
				return true
			}
		}
		return false
	}
	return slices.Contains(manifestPerms, perm) && slices.Contains(e.Granted, perm)
}

func (g *grantStore) update(id string, fn func(*grantEntry)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.loadErr != nil {
		return fmt.Errorf("grants store could not be loaded: %w", g.loadErr)
	}
	e := g.data[id]
	fn(&e)
	if len(e.Granted) == 0 && len(e.Denied) == 0 && !e.Disabled && !e.AgentsAllowed && len(e.AsksAllowed) == 0 {
		delete(g.data, id)
	} else {
		g.data[id] = e
	}
	if g.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(g.data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.path), 0o700); err != nil {
		return err
	}
	return fsutil.Write(g.path, b)
}
