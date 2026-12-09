// Package codexbridge hosts Mako's managed Codex app-server bridge runtime:
// per-session JSON-RPC bridge lifecycle, controls, notifications, auth error
// tracking, ephemeral side-question forks, and effective-auth usage reporting.
//
// The package depends only on launchgate, bridgehost, sessionstore, and
// internal/agent/* — never on package daemon.
package codexbridge

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

// ManagerConfig wires a codexbridge.Manager to the daemon's thread-safe domain
// objects and minimal side-effect hooks.
type ManagerConfig struct {
	Store         *sessionstore.Store
	Probes        *agent.ProbeCache
	Hooks         bridgehost.Hooks
	Runtime       func() bridgehost.RuntimeConfig
	StaticRuntime bridgehost.RuntimeConfig
}

// Manager owns the active Codex app-server bridge registry and startup
// serialization lanes for one daemon instance.
type Manager struct {
	mu      sync.Mutex
	bridges map[string]*Bridge
	startup StartupCoordinator

	store         *sessionstore.Store
	probes        *agent.ProbeCache
	hooks         bridgehost.Hooks
	runtimeFn     func() bridgehost.RuntimeConfig
	staticRuntime bridgehost.RuntimeConfig
}

// NewManager constructs a Codex bridge Manager from cfg.
func NewManager(cfg ManagerConfig) *Manager {
	probes := cfg.Probes
	if probes == nil {
		probes = &agent.ProbeCache{}
	}
	return &Manager{
		bridges:       map[string]*Bridge{},
		store:         cfg.Store,
		probes:        probes,
		hooks:         cfg.Hooks,
		runtimeFn:     cfg.Runtime,
		staticRuntime: cfg.StaticRuntime,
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

// Get returns the active Codex bridge for sessionID, or nil.
func (m *Manager) Get(sessionID string) *Bridge {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bridges[sessionID]
}

// Register binds b as the active Codex bridge for sessionID without starting a
// notification loop (primarily for tests wiring standalone bridges).
func (m *Manager) Register(sessionID string, b *Bridge) {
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

// Remove unregisters b for sessionID if it is still the active entry,
// reporting whether it was removed.
func (m *Manager) Remove(sessionID string, b *Bridge) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	removed := m.bridges[sessionID] == b
	if removed {
		delete(m.bridges, sessionID)
	}
	m.mu.Unlock()
	return removed
}

// SessionIDs returns a snapshot of all session IDs currently registered with
// an active Codex bridge.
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

// RunIfCurrent executes fn while holding the registry lock if and only if b is
// still the active bridge registered for sessionID (nil matches absent). Used
// to keep dynamic-capability updates atomic across concurrent bridge teardown.
func (m *Manager) RunIfCurrent(sessionID string, b *Bridge, fn func()) bool {
	if m == nil {
		if b == nil && fn != nil {
			fn()
			return true
		}
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bridges[sessionID] != b {
		return false
	}
	if fn != nil {
		fn()
	}
	return true
}

// CloseAll unregisters and closes every active Codex bridge.
func (m *Manager) CloseAll() {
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
	for _, b := range bridges {
		b.Close()
	}
}

// DetachAll unregisters and detaches every active Codex bridge without killing
// standalone core-hosted servers.
func (m *Manager) DetachAll() {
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
	for _, b := range bridges {
		b.Detach()
	}
}

// SandboxSockForSpec returns the socket path reserved for a sandboxed Codex
// session in box, or "" for unsandboxed sessions.
func SandboxSockForSpec(box *sandbox.Spec) string {
	if box == nil {
		return ""
	}
	for _, w := range box.Writable {
		if strings.HasSuffix(w, ".sock") {
			return w
		}
	}
	if box.Temp != "" {
		return filepath.Join(box.Temp, "codex.sock")
	}
	return ""
}
