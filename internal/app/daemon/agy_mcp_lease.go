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
	SessionID      string            `json:"session_id"`
	Agent          string            `json:"agent"`
	ConfigPath     string            `json:"config_path"`
	CanonPath      string            `json:"canon_path"`
	Hashes         map[string]string `json:"hashes"`                    // serverID -> sha256 hex of compact JSON spec (empty map for 0-server active lease)
	OwnedHashes    map[string]string `json:"owned_hashes,omitempty"`    // serverID -> sha256 hex of Mako-owned entries (excludes pre-existing user entries)
	PendingCleanup bool              `json:"pending_cleanup,omitempty"` // true when removal failed and cleanup intent must be retried
	Gen            uint64            `json:"-"`                         // in-memory active session generation guard
}

type mcpLeaseRefreshUpdate struct {
	SessionID  string
	Agent      string
	Gen        uint64
	ConfigPath string
	Entries    map[string]json.RawMessage
}

type mcpLeaseRefreshPlan struct {
	Driver    agent.LeasedMCPConfig
	RunDir    string
	CanonPath string
	Update    mcpLeaseRefreshUpdate
}

// sharedMCPLeaseManager owns per-session leases over shared MCP configuration
// files (such as agy's global mcp_config.json). It provides:
//   - Pre-launch conflict detection when concurrent sessions sharing the same
//     config path request incompatible server definitions or server sets
//     (including 0-server sessions).
//   - Atomic group refresh across all compatible active sessions sharing a
//     config path, guarded by per-session active generation numbers so late
//     async refreshes can never resurrect a closed session's lease.
//   - Hashes-only persistence (mode 0600, never storing raw Bearer tokens or
//     env secrets) with durable write-ahead intent persisted BEFORE mutating
//     mcp_config.json, and retained cleanup intent if removal errors.
//   - Hash-checked preservation of user-authored and manually edited entries.
type sharedMCPLeaseManager struct {
	mu      sync.Mutex
	loaded  bool
	runDir  string
	nextGen uint64
	leases  map[string]mcpLeaseRecord // sessionID -> active/persisted lease
}

func leaseStorePath(runDir string) string {
	return filepath.Join(runDir, sharedMCPLeaseFile)
}

// canonicalConfigPath resolves EvalSymlinks on the deepest existing ancestor
// directory and joins any remaining non-existent segments so equivalent paths
// (such as /var/... and /private/var/... on macOS) match BEFORE .gemini/config
// is created on disk.
func canonicalConfigPath(path string) string {
	clean := filepath.Clean(path)
	var tail []string
	cur := clean
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			if len(tail) == 0 {
				return real
			}
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, real)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func compactSpecHash(raw []byte) (string, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func entriesHashes(entries map[string]json.RawMessage) (map[string]string, error) {
	hashes := make(map[string]string, len(entries))
	for id, raw := range entries {
		h, err := compactSpecHash(raw)
		if err != nil {
			return nil, err
		}
		hashes[id] = h
	}
	return hashes, nil
}

func lookupLeasedDriver(agentName string) agent.LeasedMCPConfig {
	if agentName == "" {
		return nil
	}
	entry, ok := agentreg.Lookup(agentName)
	if !ok {
		return nil
	}
	leased, _ := entry.Driver.(agent.LeasedMCPConfig)
	return leased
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
		rec.CanonPath = canonicalConfigPath(rec.ConfigPath)
		if !rec.PendingCleanup && rec.Hashes == nil {
			rec.Hashes = map[string]string{}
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
// MCP config file, rejecting incompatible server sets or definitions (including
// empty-set leases and user-authored entry conflicts) before spawning.
func (m *sharedMCPLeaseManager) acquire(driver agent.LeasedMCPConfig, runDir, sessionID, agentName string, launch *agent.Launch, servers []agent.Server) (uint64, func(), error) {
	gen, err := m.upsert(driver, runDir, sessionID, agentName, launch, servers)
	if err != nil {
		return 0, nil, err
	}
	return gen, sync.OnceFunc(func() {
		m.releaseGen(driver, runDir, sessionID, gen)
	}), nil
}

// replaceOnRefresh idempotently refreshes sessionID's active lease when its
// generation matches expectedGen (0 accepts any active lease).
func (m *sharedMCPLeaseManager) replaceOnRefresh(driver agent.LeasedMCPConfig, runDir, sessionID, agentName string, expectedGen uint64, launch *agent.Launch, servers []agent.Server) error {
	var env map[string]string
	if launch != nil {
		env = launch.Env
	}
	configPath, err := driver.MCPConfigPath(env)
	if err != nil {
		return err
	}
	entries, _, err := driver.FormatMCPServers(launch, servers)
	if err != nil {
		return err
	}
	canonPath := canonicalConfigPath(configPath)
	return m.refreshGroup(driver, runDir, canonPath, []mcpLeaseRefreshUpdate{{
		SessionID:  sessionID,
		Agent:      agentName,
		Gen:        expectedGen,
		ConfigPath: configPath,
		Entries:    entries,
	}})
}

func (m *sharedMCPLeaseManager) upsert(driver agent.LeasedMCPConfig, runDir, sessionID, agentName string, launch *agent.Launch, servers []agent.Server) (uint64, error) {
	var env map[string]string
	if launch != nil {
		env = launch.Env
	}
	configPath, err := driver.MCPConfigPath(env)
	if err != nil {
		return 0, err
	}
	entries, hasLoopbackHTTP, err := driver.FormatMCPServers(launch, servers)
	if err != nil {
		return 0, err
	}
	canonPath := canonicalConfigPath(configPath)
	hashes, err := entriesHashes(entries)
	if err != nil {
		return 0, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)
	if m.leases == nil {
		m.leases = map[string]mcpLeaseRecord{}
	}

	// Check every OTHER active lease sharing canonPath for incompatible server
	// definitions or inseparable server sets (including empty-set leases).
	for _, otherID := range slices.Sorted(maps.Keys(m.leases)) {
		if otherID == sessionID {
			continue
		}
		other := m.leases[otherID]
		if other.PendingCleanup || other.CanonPath != canonPath {
			continue
		}
		if err := checkLeaseCompatibility(agentName, sessionID, configPath, hashes, other); err != nil {
			return 0, err
		}
	}

	prev, hadPrev := m.leases[sessionID]
	existingOwned := m.ownedHashesLocked(canonPath)
	var removeOld map[string]string
	if hadPrev {
		if prev.CanonPath == canonPath {
			removeOld = m.orphanedOwnedHashesLocked(map[string]bool{sessionID: true}, prev.CanonPath, prev.OwnedHashes, hashes)
		} else {
			otherRemove := m.orphanedOwnedHashesLocked(map[string]bool{sessionID: true}, prev.CanonPath, prev.OwnedHashes, nil)
			if len(otherRemove) > 0 {
				if _, rmErr := driver.ApplyMCPConfigDiff(prev.ConfigPath, nil, nil, otherRemove); rmErr != nil {
					return 0, rmErr
				}
			}
		}
	}
	if pendingRemove := m.pendingCleanupHashesLocked(map[string]bool{sessionID: true}, canonPath, hashes); len(pendingRemove) > 0 {
		if removeOld == nil {
			removeOld = pendingRemove
		} else {
			for id, h := range pendingRemove {
				if _, exists := removeOld[id]; !exists {
					removeOld[id] = h
				}
			}
		}
	}

	m.nextGen++
	gen := m.nextGen

	// Persist durable intent BEFORE mutating mcp_config.json so a crash after
	// writing mcp_config.json can still be cleaned up on Stage 4 GC.
	tentativeOwned := maps.Clone(hashes)
	if len(tentativeOwned) == 0 {
		tentativeOwned = nil
	}
	nextRec := mcpLeaseRecord{
		SessionID:   sessionID,
		Agent:       agentName,
		ConfigPath:  configPath,
		CanonPath:   canonPath,
		Hashes:      hashes,
		OwnedHashes: tentativeOwned,
		Gen:         gen,
	}
	m.leases[sessionID] = nextRec
	rollback := func() {
		if hadPrev {
			m.leases[sessionID] = prev
		} else {
			delete(m.leases, sessionID)
		}
		_ = m.saveLocked(runDir)
	}
	if err := m.saveLocked(runDir); err != nil {
		rollback()
		return 0, fmt.Errorf("persist MCP lease intent: %w", err)
	}

	var owned map[string]string
	if len(entries) > 0 || len(removeOld) > 0 {
		owned, err = driver.ApplyMCPConfigDiff(configPath, entries, existingOwned, removeOld)
		if err != nil {
			rollback()
			return 0, err
		}
	}
	if len(owned) == 0 {
		owned = nil
	}
	if hasLoopbackHTTP && launch != nil {
		agent.EnsureLocalProxyBypass(launch)
	}

	nextRec.OwnedHashes = owned
	m.leases[sessionID] = nextRec
	prunedPending := m.prunePendingCleanupLocked(canonPath, owned, removeOld)
	if prunedPending || !maps.Equal(tentativeOwned, owned) {
		if err := m.saveLocked(runDir); err != nil {
			// Best-effort rollback of newly added entries if finalizing lease fails.
			if len(owned) > 0 {
				revert := m.orphanedOwnedHashesLocked(map[string]bool{sessionID: true}, canonPath, owned, nil)
				if len(revert) > 0 {
					_, _ = driver.ApplyMCPConfigDiff(configPath, nil, nil, revert)
				}
			}
			rollback()
			return 0, fmt.Errorf("finalize MCP lease state: %w", err)
		}
	}
	return gen, nil
}

// refreshGroup atomically updates all compatible active leases sharing
// canonPath together (so rotating a shared server token updates every session
// on that HOME in one transaction instead of rejecting session 1 against
// session 2's pre-refresh hash). Stale/closed sessions are filtered out by
// generation guard so late async refreshes can never resurrect a closed lease.
func (m *sharedMCPLeaseManager) refreshGroup(driver agent.LeasedMCPConfig, runDir, canonPath string, updates []mcpLeaseRefreshUpdate) error {
	if len(updates) == 0 || driver == nil {
		return nil
	}

	type liveUpdate struct {
		u      mcpLeaseRefreshUpdate
		cur    mcpLeaseRecord
		hashes map[string]string
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)

	var live []liveUpdate
	inBatch := make(map[string]bool, len(updates))
	for _, u := range updates {
		cur, ok := m.leases[u.SessionID]
		if !ok || cur.PendingCleanup {
			continue
		}
		if u.Gen != 0 && cur.Gen != u.Gen {
			continue
		}
		if cur.CanonPath != canonPath {
			continue
		}
		hashes, err := entriesHashes(u.Entries)
		if err != nil {
			return err
		}
		live = append(live, liveUpdate{u: u, cur: cur, hashes: hashes})
		inBatch[u.SessionID] = true
	}
	if len(live) == 0 {
		return nil
	}

	// Verify all updated leases in this batch are mutually compatible.
	first := live[0]
	for _, item := range live[1:] {
		ref := mcpLeaseRecord{SessionID: first.u.SessionID, Hashes: first.hashes}
		if err := checkLeaseCompatibility(item.u.Agent, item.u.SessionID, item.u.ConfigPath, item.hashes, ref); err != nil {
			return err
		}
	}
	// Also verify compatibility with any OTHER active lease on canonPath not
	// included in this refresh batch.
	for _, otherID := range slices.Sorted(maps.Keys(m.leases)) {
		if inBatch[otherID] {
			continue
		}
		other := m.leases[otherID]
		if other.PendingCleanup || other.CanonPath != canonPath {
			continue
		}
		if err := checkLeaseCompatibility(first.u.Agent, first.u.SessionID, first.u.ConfigPath, first.hashes, other); err != nil {
			return err
		}
	}

	existingOwned := m.ownedHashesLocked(canonPath)
	combinedPrevOwned := map[string]string{}
	for _, item := range live {
		maps.Copy(combinedPrevOwned, item.cur.OwnedHashes)
	}
	removeOld := m.orphanedOwnedHashesLocked(inBatch, canonPath, combinedPrevOwned, first.hashes)
	if pendingRemove := m.pendingCleanupHashesLocked(inBatch, canonPath, first.hashes); len(pendingRemove) > 0 {
		if removeOld == nil {
			removeOld = pendingRemove
		} else {
			for id, h := range pendingRemove {
				if _, exists := removeOld[id]; !exists {
					removeOld[id] = h
				}
			}
		}
	}

	// Persist durable intent BEFORE mutating mcp_config.json.
	prevSnap := make(map[string]mcpLeaseRecord, len(live))
	tentativeOwned := maps.Clone(first.hashes)
	if len(tentativeOwned) == 0 {
		tentativeOwned = nil
	}
	for _, item := range live {
		prevSnap[item.u.SessionID] = item.cur
		next := item.cur
		next.ConfigPath = item.u.ConfigPath
		next.CanonPath = canonPath
		next.Hashes = maps.Clone(item.hashes)
		next.OwnedHashes = maps.Clone(tentativeOwned)
		m.leases[item.u.SessionID] = next
	}
	rollback := func() {
		for sid, prev := range prevSnap {
			m.leases[sid] = prev
		}
		_ = m.saveLocked(runDir)
	}
	if err := m.saveLocked(runDir); err != nil {
		rollback()
		return fmt.Errorf("persist MCP lease refresh intent: %w", err)
	}

	var owned map[string]string
	var err error
	if len(first.u.Entries) > 0 || len(removeOld) > 0 {
		owned, err = driver.ApplyMCPConfigDiff(first.u.ConfigPath, first.u.Entries, existingOwned, removeOld)
		if err != nil {
			rollback()
			return err
		}
	}
	if len(owned) == 0 {
		owned = nil
	}

	for _, item := range live {
		rec := m.leases[item.u.SessionID]
		rec.OwnedHashes = maps.Clone(owned)
		m.leases[item.u.SessionID] = rec
	}
	prunedPending := m.prunePendingCleanupLocked(canonPath, owned, removeOld)
	if prunedPending || !maps.Equal(tentativeOwned, owned) {
		if err := m.saveLocked(runDir); err != nil {
			return fmt.Errorf("finalize MCP lease refresh state: %w", err)
		}
	}
	return nil
}

func checkLeaseCompatibility(agentName, sessionID, configPath string, want map[string]string, other mcpLeaseRecord) error {
	for _, id := range slices.Sorted(maps.Keys(want)) {
		hash := want[id]
		otherHash, ok := other.Hashes[id]
		if !ok {
			return fmt.Errorf("cannot start %s session %s: shared MCP config %s conflicts with active session %s (server %q is not enabled in session %s); isolate profiles with distinct HOME environment variables",
				agentName, sessionID, configPath, other.SessionID, id, other.SessionID)
		}
		if otherHash != hash {
			return fmt.Errorf("cannot start %s session %s: shared MCP config %s conflicts with active session %s (server %q has a different configuration); isolate profiles with distinct HOME environment variables",
				agentName, sessionID, configPath, other.SessionID, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(other.Hashes)) {
		if _, ok := want[id]; !ok {
			return fmt.Errorf("cannot start %s session %s: shared MCP config %s conflicts with active session %s (active session %s exposes server %q which this session does not enable); isolate profiles with distinct HOME environment variables",
				agentName, sessionID, configPath, other.SessionID, other.SessionID, id)
		}
	}
	return nil
}

func (m *sharedMCPLeaseManager) ownedHashesLocked(canonPath string) map[string]string {
	out := map[string]string{}
	for _, rec := range m.leases {
		if rec.CanonPath != canonPath {
			continue
		}
		maps.Copy(out, rec.OwnedHashes)
	}
	return out
}

// pendingCleanupHashesLocked collects orphaned OwnedHashes from all
// PendingCleanup records sharing canonPath that are neither in keeping nor
// owned by another active non-pending lease on canonPath.
func (m *sharedMCPLeaseManager) pendingCleanupHashesLocked(excluding map[string]bool, canonPath string, keeping map[string]string) map[string]string {
	var out map[string]string
	for _, sid := range slices.Sorted(maps.Keys(m.leases)) {
		rec := m.leases[sid]
		if !rec.PendingCleanup || rec.CanonPath != canonPath {
			continue
		}
		for id, hash := range rec.OwnedHashes {
			if _, keep := keeping[id]; keep {
				continue
			}
			if m.serverOwnedByOtherLocked(excluding, canonPath, id) {
				continue
			}
			if out == nil {
				out = map[string]string{}
			}
			out[id] = hash
		}
	}
	return out
}

func (m *sharedMCPLeaseManager) prunePendingCleanupLocked(canonPath string, adopted, removed map[string]string) bool {
	if len(adopted) == 0 && len(removed) == 0 {
		return false
	}
	changed := false
	for sid, rec := range m.leases {
		if !rec.PendingCleanup || rec.CanonPath != canonPath {
			continue
		}
		for id := range adopted {
			if _, ok := rec.OwnedHashes[id]; ok {
				delete(rec.OwnedHashes, id)
				changed = true
			}
		}
		for id := range removed {
			if _, ok := rec.OwnedHashes[id]; ok {
				delete(rec.OwnedHashes, id)
				changed = true
			}
		}
		if len(rec.OwnedHashes) == 0 {
			delete(m.leases, sid)
			changed = true
		} else {
			m.leases[sid] = rec
		}
	}
	return changed
}

func (m *sharedMCPLeaseManager) orphanedOwnedHashesLocked(excluding map[string]bool, canonPath string, oldOwned map[string]string, keeping map[string]string) map[string]string {
	if len(oldOwned) == 0 {
		return nil
	}
	var out map[string]string
	for id, hash := range oldOwned {
		if _, keep := keeping[id]; keep {
			continue
		}
		if m.serverOwnedByOtherLocked(excluding, canonPath, id) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[id] = hash
	}
	return out
}

func (m *sharedMCPLeaseManager) serverOwnedByOtherLocked(excluding map[string]bool, canonPath, serverID string) bool {
	for sid, rec := range m.leases {
		if excluding[sid] || rec.PendingCleanup || rec.CanonPath != canonPath {
			continue
		}
		if _, ok := rec.OwnedHashes[serverID]; ok {
			return true
		}
	}
	return false
}

// releaseGen drops sessionID's lease (when gen == 0 or matches the stored
// generation) and removes any Mako-owned entries in mcp_config.json no longer
// referenced by any other active session AND whose on-disk hash still matches.
// If removal errors, cleanup intent is retained on disk so a later GC retries.
func (m *sharedMCPLeaseManager) releaseGen(driver agent.LeasedMCPConfig, runDir, sessionID string, gen uint64) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked(runDir)
	lease, ok := m.leases[sessionID]
	if !ok {
		return
	}
	if gen != 0 && lease.Gen != gen {
		return
	}
	if driver == nil {
		driver = lookupLeasedDriver(lease.Agent)
	}
	remove := m.orphanedOwnedHashesLocked(map[string]bool{sessionID: true}, lease.CanonPath, lease.OwnedHashes, nil)
	if len(remove) > 0 && driver != nil {
		if _, err := driver.ApplyMCPConfigDiff(lease.ConfigPath, nil, nil, remove); err != nil {
			lease.PendingCleanup = true
			lease.Hashes = nil
			lease.OwnedHashes = remove
			m.leases[sessionID] = lease
			_ = m.saveLocked(runDir)
			return
		}
	}
	delete(m.leases, sessionID)
	_ = m.saveLocked(runDir)
}

// releaseSession unconditionally releases sessionID's stored lease record
// using the agent and config path saved in the lease (not re-deriving from
// current config).
func (m *sharedMCPLeaseManager) releaseSession(runDir, sessionID string) {
	m.releaseGen(nil, runDir, sessionID, 0)
}

// restoreSession re-arms release cleanup and assigns a fresh generation for a
// surviving reattached session using its stored lease record (without
// re-deriving from current launch config).
func (m *sharedMCPLeaseManager) restoreSession(runDir, sessionID string) (uint64, func()) {
	if sessionID == "" {
		return 0, func() {}
	}
	m.mu.Lock()
	m.loadLocked(runDir)
	var gen uint64
	if lease, ok := m.leases[sessionID]; ok && !lease.PendingCleanup {
		m.nextGen++
		gen = m.nextGen
		lease.Gen = gen
		m.leases[sessionID] = lease
	}
	m.mu.Unlock()
	if gen == 0 {
		return 0, func() {}
	}
	return gen, sync.OnceFunc(func() {
		m.releaseGen(nil, runDir, sessionID, gen)
	})
}

// gc runs in Stage 4 after reattach to release leases whose sessions are not
// in keepSessionIDs (and retry any PendingCleanup records) while preserving
// entries held by surviving sessions and any user-authored/edited entries.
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
	staleSet := map[string]bool{}
	for _, sid := range slices.Sorted(maps.Keys(m.leases)) {
		rec := m.leases[sid]
		if !rec.PendingCleanup && keepSessionIDs[sid] {
			continue
		}
		stale = append(stale, rec)
		staleSet[sid] = true
	}
	if len(stale) == 0 {
		return
	}
	for _, rec := range stale {
		remove := m.orphanedOwnedHashesLocked(staleSet, rec.CanonPath, rec.OwnedHashes, nil)
		if len(remove) > 0 {
			if leased := lookupLeasedDriver(rec.Agent); leased != nil {
				if _, err := leased.ApplyMCPConfigDiff(rec.ConfigPath, nil, nil, remove); err != nil {
					rec.PendingCleanup = true
					rec.Hashes = nil
					rec.OwnedHashes = remove
					m.leases[rec.SessionID] = rec
					continue
				}
			}
		}
		delete(m.leases, rec.SessionID)
	}
	_ = m.saveLocked(runDir)
}

func (d *Daemon) releaseMCPLease(sessionID string) {
	if sessionID == "" {
		return
	}
	run, err := d.runDir()
	if err != nil || run == "" {
		run = d.hookRun
	}
	if run == "" {
		return
	}
	d.mcpLeases.releaseSession(run, sessionID)
}
