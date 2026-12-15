// Package acpbridge hosts Mako's embedded ACP (Agent Client Protocol) v1/v2
// bridge runtime: per-session bridge lifecycle, prompt/turn controls,
// permission and workspace-confinement enforcement, opt-in v1 FS/terminal
// callbacks, multimodal prompt attachments, core stdio/exec/HTTP transports,
// checkpoint capture/restore, one-shot execution, conversation fork/rewind,
// and model catalog caching/probing.
//
// The package depends only on internal/agent/acp/proto, launchgate, bridgehost,
// sessionstore, and internal/agent/* — never on package daemon.
package acpbridge

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/corewire"
)

// ManagerConfig wires an acpbridge.Manager to the daemon's thread-safe domain
// objects, minimal side-effect hooks, and launch/catalog policy helpers.
type ManagerConfig struct {
	Store         *sessionstore.Store
	Hooks         bridgehost.Hooks
	Runtime       func() bridgehost.RuntimeConfig
	StaticRuntime bridgehost.RuntimeConfig
	Sandboxer     launchgate.Sandboxer

	// ResolveLaunchSecrets resolves secret references in launch during read-only
	// catalog and session/list probes.
	ResolveLaunchSecrets func(ctx context.Context, agentName, profile string, configured map[string]agentspec.Agent, launch *agentspec.Launch) error

	// ResolveExternalServers resolves external context servers during endpoint
	// reattach.
	ResolveExternalServers func(ctx context.Context, names []string) []agent.Server

	// ShouldRecordCatalog reports whether a base live session of agentName
	// should persist discovered models into the ACP catalog cache.
	// Defaults to true when nil.
	ShouldRecordCatalog func(agentName string) bool

	// ShouldPublishModelCatalog reports whether syncSessionControls should
	// publish the structured dynamic model catalog proto onto Session.
	// Defaults to false when nil.
	ShouldPublishModelCatalog func(agentName string) bool
}

// Manager owns the active ACP bridge registry and model catalog cache for one
// daemon instance.
type Manager struct {
	mu      sync.Mutex
	bridges map[string]*Bridge
	catalog acpCatalogCache

	discoverMu       sync.Mutex
	discoverFlights  map[string]*acpListSessionsFlight
	discoverSem      chan struct{}
	listProbeTimeout time.Duration

	store                     *sessionstore.Store
	hooks                     bridgehost.Hooks
	runtimeFn                 func() bridgehost.RuntimeConfig
	staticRuntime             bridgehost.RuntimeConfig
	sandboxer                 launchgate.Sandboxer
	resolveLaunchSecretsFn    func(ctx context.Context, agentName, profile string, configured map[string]agentspec.Agent, launch *agentspec.Launch) error
	resolveExternalServersFn  func(ctx context.Context, names []string) []agent.Server
	shouldRecordCatalogFn     func(agentName string) bool
	shouldPublishModelCatalog func(agentName string) bool
}

// NewManager constructs an ACP bridge Manager from cfg.
func NewManager(cfg ManagerConfig) *Manager {
	return &Manager{
		bridges:                   map[string]*Bridge{},
		store:                     cfg.Store,
		hooks:                     cfg.Hooks,
		runtimeFn:                 cfg.Runtime,
		staticRuntime:             cfg.StaticRuntime,
		sandboxer:                 cfg.Sandboxer,
		resolveLaunchSecretsFn:    cfg.ResolveLaunchSecrets,
		resolveExternalServersFn:  cfg.ResolveExternalServers,
		shouldRecordCatalogFn:     cfg.ShouldRecordCatalog,
		shouldPublishModelCatalog: cfg.ShouldPublishModelCatalog,
	}
}

func (m *Manager) runtime() bridgehost.RuntimeConfig {
	if m != nil && m.runtimeFn != nil {
		return m.runtimeFn()
	}
	if m != nil {
		return m.staticRuntime
	}
	return bridgehost.RuntimeConfig{}
}

func (m *Manager) hooksVal() bridgehost.Hooks {
	if m == nil {
		return bridgehost.Hooks{}
	}
	return m.hooks
}

func (m *Manager) storeVal() *sessionstore.Store {
	if m == nil {
		return nil
	}
	return m.store
}

func (m *Manager) shouldRecordCatalog(agentName string) bool {
	if m == nil {
		return false
	}
	if m.shouldRecordCatalogFn == nil {
		return true
	}
	return m.shouldRecordCatalogFn(agentName)
}

func (m *Manager) shouldPublishCatalog(agentName string) bool {
	if m == nil || m.shouldPublishModelCatalog == nil {
		return false
	}
	return m.shouldPublishModelCatalog(agentName)
}

// Get returns the active ACP bridge for sessionID, or nil.
func (m *Manager) Get(sessionID string) *Bridge {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bridges[sessionID]
}

// Set binds b as the active ACP bridge for sessionID.
func (m *Manager) Set(sessionID string, b *Bridge) {
	if m == nil || sessionID == "" {
		return
	}
	m.mu.Lock()
	if m.bridges == nil {
		m.bridges = map[string]*Bridge{}
	}
	if b == nil {
		delete(m.bridges, sessionID)
	} else {
		m.bridges[sessionID] = b
	}
	m.mu.Unlock()
}

// Remove unregisters sessionID if match is nil or equals the active bridge.
func (m *Manager) Remove(sessionID string, match *Bridge) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if cur, ok := m.bridges[sessionID]; ok && (match == nil || cur == match) {
		delete(m.bridges, sessionID)
	}
	m.mu.Unlock()
}

// SessionIDs returns a snapshot of all session IDs currently registered with
// an active ACP bridge.
func (m *Manager) SessionIDs() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	ids := make([]string, 0, len(m.bridges))
	for id := range m.bridges {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	return ids
}

// SessionResumable reports whether sessionID has a live ACP bridge advertising
// session resume/load capability.
func (m *Manager) SessionResumable(sessionID string) bool {
	b := m.Get(sessionID)
	return b != nil && b.CanResume()
}

// CloseAll unregisters and closes every active ACP bridge concurrently.
func (m *Manager) CloseAll() {
	m.stopBridges(false)
}

// DetachAll unregisters and detaches every active ACP bridge concurrently
// without killing core-hosted or remote ACP agents.
func (m *Manager) DetachAll() {
	m.stopBridges(true)
}

func (m *Manager) stopBridges(detach bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	bridges := make([]*Bridge, 0, len(m.bridges))
	for id, b := range m.bridges {
		bridges = append(bridges, b)
		delete(m.bridges, id)
	}
	m.mu.Unlock()
	log := m.runtime().Logger()
	var wg sync.WaitGroup
	for _, b := range bridges {
		wg.Add(1)
		go func(br *Bridge) {
			defer wg.Done()
			if detach {
				if err := br.Detach(); err != nil {
					log.Warn("detach ACP bridge", "session", br.sessionID, "err", err)
				}
			} else {
				_ = br.Close()
			}
		}(b)
	}
	wg.Wait()
}

// CloseCatalog stops admitting new catalog writes and waits for any in-flight
// catalog disk writes to finish.
func (m *Manager) CloseCatalog() {
	if m == nil {
		return
	}
	m.catalog.closeAndWait()
}

// ClearCatalogCache clears in-memory catalog cache entries (for tests).
func (m *Manager) ClearCatalogCache() {
	if m == nil {
		return
	}
	m.catalog.mu.Lock()
	m.catalog.entries = nil
	m.catalog.mu.Unlock()
}

// BridgeOptions configures a standalone or reattaching Bridge constructed via
// Manager.NewBridge.
type BridgeOptions struct {
	Session         *session.Session
	Run             *sessionstore.Run
	SessionID       string
	AgentName       string
	Profile         string
	Project         string
	ExtraDirs       []string
	Launch          agentspec.Launch
	Box             *sandbox.Spec
	ConversationID  string
	TranscriptPath  string
	HydrateExternal bool

	// Optional overrides used by reattach and unit tests.
	RunID        string
	AgentPID     int
	CoreMeta     corewire.ACPMeta
	ProtoVersion string
	ACPSessionID string
	QueueSize    int
	Cancel       context.CancelFunc
}

// NewBridge constructs a Bridge bound to m without spawning a subprocess or
// starting background goroutines.
func (m *Manager) NewBridge(opts BridgeOptions) *Bridge {
	rt := m.runtime()
	parentCtx := rt.LifetimeOr(context.Background())
	if rt.CoreBinary != "" {
		parentCtx = context.WithoutCancel(parentCtx)
	}
	bridgeCtx, bridgeCancel := context.WithCancel(parentCtx)
	if opts.Cancel != nil {
		origCancel := bridgeCancel
		customCancel := opts.Cancel
		bridgeCancel = func() {
			origCancel()
			customCancel()
		}
	}

	roots := launchgate.Roots(opts.Project, opts.ExtraDirs)
	var hooksPaths []string
	if opts.Launch.ACP != nil && opts.Launch.ACP.AllowFS {
		hooksPaths = discoverGitHooksPaths(roots)
	}
	qSize := opts.QueueSize
	if qSize <= 0 {
		qSize = 32
	}

	b := &Bridge{
		mgr:             m,
		run:             opts.Run,
		checkpointWake:  make(chan struct{}, 1),
		sessionID:       opts.SessionID,
		agentName:       opts.AgentName,
		profile:         opts.Profile,
		project:         opts.Project,
		extraDirs:       slices.Clone(opts.ExtraDirs),
		roots:           roots,
		hooksPaths:      hooksPaths,
		launch:          opts.Launch,
		box:             opts.Box,
		conversationID:  opts.ConversationID,
		transcriptPath:  opts.TranscriptPath,
		hydrateExternal: opts.HydrateExternal,
		protoVersion:    opts.ProtoVersion,
		coreMeta:        opts.CoreMeta,
		runID:           opts.RunID,
		agentPID:        opts.AgentPID,
		stderr:          newACPStderrTail(acpMaxStderrTailSize, nil),
		ctx:             bridgeCtx,
		cancel:          bridgeCancel,
		procExited:      make(chan struct{}),
		sess:            opts.Session,
		userMode:        strings.TrimSpace(opts.Launch.Permission),
		tools:           map[string]*acpToolState{},
		v2Terms:         map[string]*strings.Builder{},
		v2TermCodes:     map[string]*int32{},
		v1Queue:         make(chan acpQueuedPrompt, qSize),
	}
	if opts.ACPSessionID != "" {
		b.acpSessionID.Store(opts.ACPSessionID)
	}
	return b
}
