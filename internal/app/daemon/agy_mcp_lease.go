package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/pkg/fsutil"
)

const sharedMCPLeaseFile = "agy-mcp-leases.json"

type mcpLeaseRecord struct {
	SessionID  string            `json:"session_id"`
	Agent      string            `json:"agent"`
	ConfigPath string            `json:"config_path"`
	CanonPath  string            `json:"canon_path"`
	Servers    map[string]string `json:"servers"` // serverID -> compact JSON spec
	Hashes     map[string]string `json:"hashes"`  // serverID -> sha256 hex of compact JSON spec
}

// sharedMCPLeaseManager owns per-session leases over shared MCP configuration
// files (such as agy's global mcp_config.json). It provides:
//   - Pre-launch conflict detection when concurrent sessions sharing the same
//     config path request incompatible server definitions or server sets.
//   - Idempotent lease replacement on secret/config refresh for the same session.
//   - Persistence across daemon restarts so Stage 3 reattach preserves live
//     sessions' leases and Stage 4 GC cleans up only orphaned leases.
//   - Hash-checked cleanup so user-authored or manually edited entries are
//     never removed.
type sharedMCPLeaseManager struct {
	mu     sync.Mutex
	loaded bool
	runDir string
	leases map[string]mcpLeaseRecord // sessionID -> active/persisted lease
}

func leaseStorePath(runDir string) string {
	return filepath.Join(runDir, sharedMCPLeaseFile)
}

func canonicalConfigPath(path string) string {
	clean := filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return real
	}
	dir := filepath.Dir(clean)
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(realDir, filepath.Base(clean))
	}
	return clean
}

func compactSpecHash(raw []byte) (compactStr, hashHex string, err error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.String(), hex.EncodeToString(sum[:]), nil
}

// load restores persisted leases from runDir before Stage 3 reattach.
func (m *sharedMCPLeaseManager) load(runDir string) {
	if runDir == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)
}

func (m *sharedMCPLeaseManager) loadLocked(runDir string) {
	if runDir == "" {
		return
	}
	if m.loaded && m.runDir == runDir {
		return
	}
	m.runDir = runDir
	m.loaded = true
	if m.leases == nil {
		m.leases = map[string]mcpLeaseRecord{}
	}
	raw, err := os.ReadFile(leaseStorePath(runDir))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var records map[string]mcpLeaseRecord
	if json.Unmarshal(raw, &records) != nil {
		return
	}
	for id, rec := range records {
		if id == "" || rec.ConfigPath == "" {
			continue
		}
		if rec.SessionID == "" {
			rec.SessionID = id
		}
		if rec.CanonPath == "" {
			rec.CanonPath = canonicalConfigPath(rec.ConfigPath)
		}
		if _, exists := m.leases[id]; !exists {
			m.leases[id] = rec
		}
	}
}

func (m *sharedMCPLeaseManager) saveLocked(runDir string) error {
	if runDir == "" {
		return nil
	}
	path := leaseStorePath(runDir)
	if len(m.leases) == 0 {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	out, err := json.MarshalIndent(m.leases, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.Write(path, append(out, '\n'))
}

// acquire registers or idempotently replaces sessionID's lease on the shared
// MCP config file, rejecting incompatible server sets or definitions before
// spawning the agent process.
func (m *sharedMCPLeaseManager) acquire(driver agent.LeasedMCPConfig, runDir, sessionID, agentName string, launch *agent.Launch, servers []agent.Server) (func(), error) {
	if err := m.upsert(driver, runDir, sessionID, agentName, launch, servers); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		m.release(driver, runDir, sessionID)
	}), nil
}

// replaceOnRefresh idempotently replaces sessionID's active lease without
// registering an additional cleanup callback.
func (m *sharedMCPLeaseManager) replaceOnRefresh(driver agent.LeasedMCPConfig, runDir, sessionID, agentName string, launch *agent.Launch, servers []agent.Server) error {
	return m.upsert(driver, runDir, sessionID, agentName, launch, servers)
}

func (m *sharedMCPLeaseManager) upsert(driver agent.LeasedMCPConfig, runDir, sessionID, agentName string, launch *agent.Launch, servers []agent.Server) error {
	var env map[string]string
	if launch != nil {
		env = launch.Env
	}
	configPath, err := driver.MCPConfigPath(env)
	if err != nil {
		return err
	}
	entries, hasLoopbackHTTP, err := driver.FormatMCPServers(launch, servers)
	if err != nil {
		return err
	}
	canonPath := canonicalConfigPath(configPath)

	compactSpecs := make(map[string]string, len(entries))
	hashes := make(map[string]string, len(entries))
	for id, raw := range entries {
		spec, hash, err := compactSpecHash(raw)
		if err != nil {
			return err
		}
		compactSpecs[id] = spec
		hashes[id] = hash
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)
	if m.leases == nil {
		m.leases = map[string]mcpLeaseRecord{}
	}

	// Check every OTHER active lease sharing canonPath for incompatible server
	// definitions or inseparable server sets before mutating disk or spawning.
	for _, otherID := range slices.Sorted(maps.Keys(m.leases)) {
		if otherID == sessionID {
			continue
		}
		other := m.leases[otherID]
		if other.CanonPath != canonPath {
			continue
		}
		if err := checkLeaseCompatibility(agentName, sessionID, configPath, compactSpecs, other); err != nil {
			return err
		}
	}

	prev, hadPrev := m.leases[sessionID]
	var removeOld map[string]string
	if hadPrev {
		if prev.CanonPath == canonPath {
			removeOld = m.orphanedHashesLocked(sessionID, prev.CanonPath, prev.Hashes, compactSpecs)
		} else {
			otherRemove := m.orphanedHashesLocked(sessionID, prev.CanonPath, prev.Hashes, nil)
			if len(otherRemove) > 0 {
				_ = driver.ApplyMCPConfigDiff(prev.ConfigPath, nil, otherRemove)
			}
		}
	}

	if len(entries) == 0 {
		if len(removeOld) > 0 {
			if err := driver.ApplyMCPConfigDiff(configPath, nil, removeOld); err != nil {
				return err
			}
		}
		delete(m.leases, sessionID)
		_ = m.saveLocked(runDir)
		return nil
	}

	if err := driver.ApplyMCPConfigDiff(configPath, entries, removeOld); err != nil {
		return err
	}
	if hasLoopbackHTTP && launch != nil {
		agent.EnsureLocalProxyBypass(launch)
	}

	m.leases[sessionID] = mcpLeaseRecord{
		SessionID:  sessionID,
		Agent:      agentName,
		ConfigPath: configPath,
		CanonPath:  canonPath,
		Servers:    compactSpecs,
		Hashes:     hashes,
	}
	_ = m.saveLocked(runDir)
	return nil
}

func checkLeaseCompatibility(agentName, sessionID, configPath string, want map[string]string, other mcpLeaseRecord) error {
	for id, spec := range want {
		otherSpec, ok := other.Servers[id]
		if !ok {
			return fmt.Errorf("cannot start %s session %s: shared MCP config %s conflicts with active session %s (server %q is not enabled in session %s); isolate profiles with distinct HOME environment variables",
				agentName, sessionID, configPath, other.SessionID, id, other.SessionID)
		}
		if otherSpec != spec {
			return fmt.Errorf("cannot start %s session %s: shared MCP config %s conflicts with active session %s (server %q has a different configuration); isolate profiles with distinct HOME environment variables",
				agentName, sessionID, configPath, other.SessionID, id)
		}
	}
	for id := range other.Servers {
		if _, ok := want[id]; !ok {
			return fmt.Errorf("cannot start %s session %s: shared MCP config %s conflicts with active session %s (active session %s exposes server %q which this session does not enable); isolate profiles with distinct HOME environment variables",
				agentName, sessionID, configPath, other.SessionID, other.SessionID, id)
		}
	}
	return nil
}

func (m *sharedMCPLeaseManager) orphanedHashesLocked(excludingSession, canonPath string, oldHashes map[string]string, keeping map[string]string) map[string]string {
	if len(oldHashes) == 0 {
		return nil
	}
	var out map[string]string
	for id, hash := range oldHashes {
		if _, keep := keeping[id]; keep {
			continue
		}
		if m.serverReferencedByOtherLocked(excludingSession, canonPath, id) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[id] = hash
	}
	return out
}

func (m *sharedMCPLeaseManager) serverReferencedByOtherLocked(excludingSession, canonPath, serverID string) bool {
	for sid, rec := range m.leases {
		if sid == excludingSession || rec.CanonPath != canonPath {
			continue
		}
		if _, ok := rec.Servers[serverID]; ok {
			return true
		}
	}
	return false
}

// release drops sessionID's lease and removes any entries in mcp_config.json
// that are no longer referenced by any other active session AND whose on-disk
// hash still matches Mako's recorded hash.
func (m *sharedMCPLeaseManager) release(driver agent.LeasedMCPConfig, runDir, sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)
	lease, ok := m.leases[sessionID]
	if !ok {
		return
	}
	delete(m.leases, sessionID)
	remove := m.orphanedHashesLocked(sessionID, lease.CanonPath, lease.Hashes, nil)
	if len(remove) > 0 && driver != nil {
		_ = driver.ApplyMCPConfigDiff(lease.ConfigPath, nil, remove)
	}
	_ = m.saveLocked(runDir)
}

// restoreSession re-arms release cleanup for a surviving reattached session
// whose lease was loaded before Stage 3 reattach.
func (m *sharedMCPLeaseManager) restoreSession(runDir, sessionID string, cmd []string) func() {
	if len(cmd) == 0 || sessionID == "" {
		return func() {}
	}
	entry, _ := agentreg.ByProgram(cmd[0])
	leased, ok := entry.Driver.(agent.LeasedMCPConfig)
	if !ok {
		return func() {}
	}
	m.mu.Lock()
	m.loadLocked(runDir)
	m.mu.Unlock()
	return sync.OnceFunc(func() {
		m.release(leased, runDir, sessionID)
	})
}

// gc runs in Stage 4 after reattach to release leases whose sessions are not
// in keepSessionIDs while preserving entries held by surviving sessions and
// any user-authored or manually edited entries.
func (m *sharedMCPLeaseManager) gc(runDir string, keepSessionIDs map[string]bool) {
	if runDir == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)
	if len(m.leases) == 0 {
		return
	}
	var stale []mcpLeaseRecord
	for sid, rec := range m.leases {
		if keepSessionIDs[sid] {
			continue
		}
		stale = append(stale, rec)
		delete(m.leases, sid)
	}
	if len(stale) == 0 {
		return
	}
	for _, rec := range stale {
		remove := m.orphanedHashesLocked(rec.SessionID, rec.CanonPath, rec.Hashes, nil)
		if len(remove) == 0 {
			continue
		}
		entry, ok := agentreg.Lookup(rec.Agent)
		if !ok {
			continue
		}
		leased, ok := entry.Driver.(agent.LeasedMCPConfig)
		if !ok {
			continue
		}
		_ = leased.ApplyMCPConfigDiff(rec.ConfigPath, nil, remove)
	}
	_ = m.saveLocked(runDir)
}
