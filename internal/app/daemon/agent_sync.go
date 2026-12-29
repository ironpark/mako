package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/instructions"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/crdt"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Peer-to-peer agent config CRDT sync (revision 47, meta prompts v2 at revision 79).
//
// Replicates agent definitions and profiles (excluding env), MCP context
// servers (excluding command env), built-in skill overrides (skills/<name>/SKILL.md),
// and custom user meta prompts (meta-prompts/*.md) across mutually trusted peers
// while workspace sync and agent sync are both enabled.

const maxSyncedFileBytes = 512 << 10

// configApplyTries is how often applying synced agents and servers starts
// over because config.json was saved meanwhile.
const configApplyTries = 3

// errConfigMoved says config.json is not as the last capture had it.
var errConfigMoved = errors.New("config.json changed since it was captured")

var errAgentSyncPeer = errors.New("agent config sync is only accepted from a mutually trusted peer")

// agentLocalBaseline is what this node had when it was last captured, or
// had synced state applied to it: what differs from it now is an edit made
// here since.
type agentLocalBaseline struct {
	ready bool
	agentSnapshot
}

// agentSnapshot is what this node has of all that syncs, by its key there.
// A skill override or meta prompt that is on disk but cannot be read, or is
// too large to sync, is in it as the baseline has it: neither edited nor
// deleted, as far as anyone can tell.
type agentSnapshot struct {
	configSum    [sha256.Size]byte // of the config.json agents and servers are from
	agents       map[string][]byte
	servers      map[string][]byte
	skills       map[string][]byte
	metaPrompts  map[string][]byte
	instructions map[string][]byte
}

type agentConfigSync struct {
	mu      sync.Mutex
	applyMu sync.Mutex
	writeMu sync.Mutex

	dir       string
	path      string
	state     *protocol.AgentSyncState
	digest    []byte
	clock     *crdt.Clock
	base      agentLocalBaseline
	unread    map[string]bool // the files logged as unreadable, under applyMu
	conflicts map[string]syncstate.AgentSyncConflict
}

func (a *agentConfigSync) conflictFor(name string) (syncstate.AgentSyncConflict, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.conflicts[name]
	return c, ok
}

func (a *agentConfigSync) conflictsMap() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.conflicts) == 0 {
		return nil
	}
	out := make(map[string]string, len(a.conflicts))
	for name, c := range a.conflicts {
		if c.Summary != "" {
			out[name] = c.Summary
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (a *agentConfigSync) setConflictLocked(name string, c syncstate.AgentSyncConflict) bool {
	if a.conflicts == nil {
		a.conflicts = map[string]syncstate.AgentSyncConflict{}
	}
	if prev, ok := a.conflicts[name]; ok && prev == c {
		return false
	}
	a.conflicts[name] = c
	return true
}

func (a *agentConfigSync) clearConflictLocked(name string) bool {
	if _, ok := a.conflicts[name]; !ok {
		return false
	}
	delete(a.conflicts, name)
	return true
}

// load reads the state kept in dir, for the node nodeID. A file that cannot
// be read is an error, and a damaged one is moved aside, to the path
// returned (loadKept).
func (a *agentConfigSync) load(dir, nodeID string) (aside string, err error) {
	path := filepath.Join(dir, "agent-sync.pb")
	st := &protocol.AgentSyncState{}
	changed := false
	aside, err = loadKept(path, func(data []byte) error {
		kept := &protocol.AgentSyncState{}
		if err := proto.Unmarshal(data, kept); err != nil {
			return err
		}
		st = kept
		if len(st.ProtoReflect().GetUnknown()) > 0 {
			// Purge unknown fields (e.g. legacy tag-4 v1 templates from
			// revisions 47–78) so they are removed from disk and cannot skew
			// DigestAgentConfig.
			st.ProtoReflect().SetUnknown(nil)
			changed = true
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.dir, a.path = dir, path
	now := physNow()
	a.state, a.clock = st, nil
	a.ensureLocked(nodeID, now)
	// Sanitize loaded state (e.g. strip tombstone payloads, drop oversized or
	// over-budget instruction registers) before healing and compaction.
	changed = syncstate.SanitizeAgentConfig(st) || changed
	// Stamped while this node's clock was wrong, and since put right.
	changed = syncstate.HealAgentConfig(st, a.clock, now) || changed
	changed = syncstate.CompactAgentConfig(st, now) || changed
	a.digest = syncstate.DigestAgentConfig(st)
	a.mu.Unlock()
	if changed {
		err = a.save()
	}
	return aside, err
}

// ensureLocked makes sure there is a state, and a clock for node that
// carries on from it and is anchored as it says.
func (a *agentConfigSync) ensureLocked(node string, now int64) {
	if a.state == nil {
		a.state = &protocol.AgentSyncState{}
	}
	if a.clock == nil {
		a.clock = crdt.NewClock(node, syncstate.AnchoredAgentConfig(a.state, node))
		syncstate.ObserveAgentConfig(a.state, a.clock, now)
	}
}

// settleLocked compacts the state, takes its digest, and reports whether
// that changed, as pluginConfigSync.settleLocked does.
func (a *agentConfigSync) settleLocked(now int64) bool {
	syncstate.CompactAgentConfig(a.state, now)
	digest := syncstate.DigestAgentConfig(a.state)
	if bytes.Equal(digest, a.digest) {
		return false
	}
	a.digest = digest
	return true
}

// save writes the state down. One that could not be is held all the same,
// and goes with the next change.
func (a *agentConfigSync) save() error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	a.mu.Lock()
	path := a.path
	var snap *protocol.AgentSyncState
	if a.state != nil {
		snap = proto.CloneOf(a.state)
	}
	a.mu.Unlock()
	if path == "" || snap == nil {
		return nil
	}
	data, err := proto.Marshal(snap)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.Write(path, data)
}

func (a *agentConfigSync) snapshot() (*protocol.AgentSyncState, []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		return &protocol.AgentSyncState{}, nil
	}
	return proto.CloneOf(a.state), bytes.Clone(a.digest)
}

func (a *agentConfigSync) currentDigest() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return bytes.Clone(a.digest)
}

// merge merges a peer's state into this node's, for the node node, and
// reports whether it changed; the clock times its stamps from then on, as
// pluginConfigSync.merge does. An error is the merged state's not being
// written down; it is held all the same.
func (a *agentConfigSync) merge(node string, remote *protocol.AgentSyncState) (merged *protocol.AgentSyncState, changed bool, err error) {
	a.mu.Lock()
	now := physNow()
	a.ensureLocked(node, now)
	if remote != nil {
		syncstate.MergeAgentConfig(a.state, remote, a.clock, now)
		a.clock.Anchor()
	}
	changed = a.settleLocked(now)
	merged = proto.CloneOf(a.state)
	a.mu.Unlock()
	if changed {
		err = a.save()
	}
	return merged, changed, err
}

// mergeAgentConfig merges a peer's agent config into this node's, applies
// what changed, and returns the state held after.
func (d *Daemon) mergeAgentConfig(remote *protocol.AgentSyncState) *protocol.AgentSyncState {
	merged, changed, err := d.agentSync.merge(d.config().NodeID, remote)
	if err != nil {
		d.log.Warn("synced agent config not saved", "err", err)
	}
	if changed {
		d.applyAgentConfigSync()
	}
	return merged
}

func (d *Daemon) syncsAgents() bool {
	return d.followed().workspace.SyncsAgents(d.syncDir())
}

// followedSnapshot returns the current in-memory agentFile config without
// triggering disk reloads or onConfigReloaded callbacks. Safe to call while
// holding d.agentSync.applyMu.
func (d *Daemon) followedSnapshot() followedConfig {
	f := &d.agentFile
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.read {
		f.setFromConfigLocked(d.config())
	}
	return followedConfig{
		agents:      cloneAgentsMap(f.agents),
		isolateHome: f.isolateHome,
		shell:       cloneShell(f.shell),
		servers:     cloneContextServers(f.servers),
		workspace:   cloneWorkspace(f.workspace),
		decision:    cloneDecision(f.decision),
		textModel:   cloneTextModel(f.textModel),
		projectDirs: slices.Clone(f.projectDirs),
	}
}

func (d *Daemon) syncsAgentsSnapshot() bool {
	return d.followedSnapshot().workspace.SyncsAgents(d.syncDir())
}

func (d *Daemon) skillsDir() string {
	if dir := d.syncDir(); dir != "" {
		return filepath.Join(dir, "skills")
	}
	dir, _ := skills.OverridesDir()
	return dir
}

func (d *Daemon) agentSyncDigest() []byte {
	if !d.syncsAgents() {
		return nil
	}
	return d.agentSync.currentDigest()
}

// readCurrentAgentSnapshot is what this node has now, and its agents as they
// are configured. The caller holds d.agentSync.applyMu.
func (d *Daemon) readCurrentAgentSnapshot() (map[string]agentspec.Agent, agentSnapshot) {
	f := &d.agentFile
	f.mu.Lock()
	if !f.read {
		f.setFromConfigLocked(d.config())
	}
	curAgents, servers := cloneAgentsMap(f.agents), cloneContextServers(f.servers)
	snap := agentSnapshot{configSum: f.sum}
	f.mu.Unlock()
	snap.agents, snap.servers = syncedConfig(curAgents, servers)

	a := &d.agentSync
	a.mu.Lock()
	baseSkills, basePrompts, baseInstructions := maps.Clone(a.base.skills), maps.Clone(a.base.metaPrompts), maps.Clone(a.base.instructions)
	a.mu.Unlock()
	snap.skills = map[string][]byte{}
	if sdir := d.skillsDir(); sdir != "" {
		for _, sk := range skills.Builtin() {
			for _, f := range sk.Files {
				key := sk.Name
				if f.Path != "SKILL.md" {
					key = sk.Name + "/" + f.Path
				}
				d.snapshotFile(snap.skills, baseSkills, key, filepath.Join(sdir, sk.Name, filepath.FromSlash(f.Path)))
			}
		}
	}
	snap.metaPrompts = map[string][]byte{}
	if mdir := d.metaPromptsDir(); mdir != "" {
		// Those known are looked for by name too: a folder that cannot be
		// listed says nothing of what is in it.
		names := maps.Clone(basePrompts)
		if names == nil {
			names = map[string][]byte{}
		}
		entries, _ := os.ReadDir(mdir)
		for _, e := range entries {
			if !e.IsDir() && syncstate.ValidMetaPromptFilename(e.Name()) {
				names[e.Name()] = nil
			}
		}
		for name := range names {
			d.snapshotFile(snap.metaPrompts, basePrompts, name, filepath.Join(mdir, name))
		}
	}
	snap.instructions = map[string][]byte{}
	if idir := d.instructionsDir(); idir != "" {
		names := maps.Clone(baseInstructions)
		if names == nil {
			names = map[string][]byte{}
		}
		entries, _ := os.ReadDir(idir)
		for _, e := range entries {
			if !e.IsDir() && syncstate.ValidInstructionFilename(e.Name()) {
				names[e.Name()] = nil
			}
		}
		sortedNames := slices.Sorted(maps.Keys(names))
		liveCount := 0
		liveBytes := 0
		for _, name := range sortedNames {
			d.snapshotInstructionFile(snap.instructions, baseInstructions, name, filepath.Join(idir, name), &liveCount, &liveBytes)
		}
	}
	return curAgents, snap
}

// syncedConfig is what syncs of the agents and MCP servers configured.
func syncedConfig(agents map[string]agentspec.Agent, servers map[string]mcp.Server) (agentsMap, serversMap map[string][]byte) {
	agentsMap = map[string][]byte{}
	for name, ag := range agents {
		if name == "" || name == agentspec.ShellName || !agentspec.ValidName(name) {
			continue
		}
		if b, err := syncstate.MarshalAgent(ag); err == nil {
			agentsMap[name] = b
		}
	}
	serversMap = map[string][]byte{}
	for id, srv := range servers {
		if id == "" {
			continue
		}
		if b, err := syncstate.MarshalMCPServer(srv); err == nil {
			serversMap[id] = b
		}
	}
	return agentsMap, serversMap
}

// snapshotFile puts the file at path into snap under key: nothing for one
// that is not there, and what base has for one that cannot be read, which is
// logged once until it can.
func (d *Daemon) snapshotFile(snap, base map[string][]byte, key, path string) {
	d.snapshotFileBounded(snap, base, key, path, maxSyncedFileBytes)
}

func (d *Daemon) snapshotFileBounded(snap, base map[string][]byte, key, path string, maxBytes int64) {
	a := &d.agentSync
	data, err := readBoundedRegularFile(path, maxBytes)
	if err == nil {
		delete(a.unread, path)
		snap[key] = data
		return
	}
	prev, had := base[key]
	if errors.Is(err, fs.ErrNotExist) && (!had || fileGone(path)) {
		delete(a.unread, path)
		return
	}
	if !a.unread[path] {
		if a.unread == nil {
			a.unread = map[string]bool{}
		}
		a.unread[path] = true
		d.log.Warn("a file cannot be synced; it is left as it is, here and on other nodes", "path", path, "err", err)
	}
	if had {
		snap[key] = prev
	}
}

// snapshotInstructionFile snapshots one instruction file under idir with:
//   - per-file size cap (instructions.MaxFileBytes),
//   - empty-file protection (transient 0-byte truncate-before-write preserves
//     previous baseline bytes instead of stamping an empty live register),
//   - aggregate library budget (syncstate.MaxSyncedInstructions files and
//     syncstate.MaxSyncedInstructionsBytes bytes).
func (d *Daemon) snapshotInstructionFile(snap, base map[string][]byte, key, path string, liveCount, liveBytes *int) {
	a := &d.agentSync
	prev, had := base[key]
	fits := func(n int) bool {
		return *liveCount+1 <= syncstate.MaxSyncedInstructions && *liveBytes+n <= syncstate.MaxSyncedInstructionsBytes
	}
	keepPrev := func() {
		if had && len(prev) > 0 && fits(len(prev)) {
			snap[key] = prev
			*liveCount++
			*liveBytes += len(prev)
		}
	}

	data, err := readBoundedRegularFile(path, instructions.MaxFileBytes)
	if err == nil {
		if len(data) == 0 {
			// Guard against transient 0-byte reads from truncate-before-write
			// editors: preserve baseline bytes rather than stamping an empty
			// live register.
			keepPrev()
			return
		}
		if !fits(len(data)) {
			if !a.unread[path] {
				if a.unread == nil {
					a.unread = map[string]bool{}
				}
				a.unread[path] = true
				d.log.Warn("instruction library sync budget exceeded; skipping file", "path", path, "count", *liveCount, "bytes", *liveBytes)
			}
			keepPrev()
			return
		}
		delete(a.unread, path)
		snap[key] = data
		*liveCount++
		*liveBytes += len(data)
		return
	}
	if errors.Is(err, fs.ErrNotExist) && (!had || fileGone(path)) {
		delete(a.unread, path)
		return
	}
	if !a.unread[path] {
		if a.unread == nil {
			a.unread = map[string]bool{}
		}
		a.unread[path] = true
		d.log.Warn("a file cannot be synced; it is left as it is, here and on other nodes", "path", path, "err", err)
	}
	keepPrev()
}

// fileGone reports whether nothing is at path, rather than what only cannot
// be reached: a link, or a folder that is one, into a volume not mounted.
func fileGone(path string) bool {
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); err == nil || dir == path {
		return true
	}
	return fileGone(dir)
}

// captureLocalAgentConfig diffs local agent definitions, MCP servers, skill
// overrides, and user meta prompts against the CRDT state and baseline, stamping
// only real local customizations, edits, and deletions.
func (d *Daemon) captureLocalAgentConfig() bool {
	_ = d.followed()
	d.agentSync.applyMu.Lock()
	defer d.agentSync.applyMu.Unlock()
	return d.captureLocalAgentConfigLocked()
}

// captureLocalAgentConfigLocked runs captureLocalAgentConfig while the caller
// already holds d.agentSync.applyMu.
func (d *Daemon) captureLocalAgentConfigLocked() bool {
	curAgents, snap := d.readCurrentAgentSnapshot()

	a := &d.agentSync
	a.mu.Lock()
	now := physNow()
	a.ensureLocked(d.config().NodeID, now)
	st := a.state
	syncstate.HealAgentConfig(st, a.clock, now)

	// 1. Agents (skip untouched built-in defaults unless already tracked in CRDT state,
	// isolate built-in endpoint-only ACP bindings locally, protect conflicted
	// registers on cold start and during local edits, and clear conflicts once
	// resolved locally).
	conflictsChanged := false
	for name, val := range snap.agents {
		localAgent := curAgents[name]
		cur := st.GetAgents()[name]
		_, isBuiltin := agentspec.Builtin[name]

		// Rule C: built-in endpoint-only ACP is a node-local instance binding;
		// never publish a command-less non-stdio register to cluster CRDT state.
		if isBuiltin && localAgent.IsRemoteACP() {
			if cur != nil {
				if cur.GetDeleted() {
					if _, _, conflict := syncstate.ReconcileDeletedAgent(name, localAgent, true); conflict != nil {
						conflictsChanged = a.setConflictLocked(name, *conflict) || conflictsChanged
					} else {
						conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
					}
				} else {
					var curAgent agentspec.Agent
					if err := json.Unmarshal(cur.GetValue(), &curAgent); err == nil {
						if _, conflict := syncstate.ReconcileSyncedAgent(name, curAgent, localAgent, true); conflict != nil {
							conflictsChanged = a.setConflictLocked(name, *conflict) || conflictsChanged
						} else {
							conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
						}
					}
				}
			} else {
				conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
			}
			continue
		}

		// Rules A, B, and E: check compatibility with any existing CRDT register.
		if cur != nil {
			if !cur.GetDeleted() {
				var curAgent agentspec.Agent
				if err := json.Unmarshal(cur.GetValue(), &curAgent); err == nil {
					if _, conflict := syncstate.ReconcileSyncedAgent(name, curAgent, localAgent, true); conflict != nil {
						conflictsChanged = a.setConflictLocked(name, *conflict) || conflictsChanged
						continue
					}
					conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
				}
			} else {
				_, _, conflict := syncstate.ReconcileDeletedAgent(name, localAgent, true)
				if conflict != nil {
					if !a.base.ready {
						conflictsChanged = a.setConflictLocked(name, *conflict) || conflictsChanged
						continue
					}
					if _, wasConflicted := a.conflicts[name]; wasConflicted {
						conflictsChanged = a.setConflictLocked(name, *conflict) || conflictsChanged
						continue
					}
				} else {
					conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
				}
			}
		} else {
			conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
		}

		if cur == nil && syncstate.IsDefaultAgent(name, localAgent) {
			continue
		}
		if cur != nil && a.base.ready {
			if prevVal, hadPrev := a.base.agents[name]; hadPrev && bytes.Equal(prevVal, val) {
				continue
			}
		}
		// Rule D: publish sanitized agent (including custom endpoint-only ACP
		// without Endpoint) when not conflicted.
		if cur == nil || cur.GetDeleted() || !bytes.Equal(cur.GetValue(), val) {
			if st.Agents == nil {
				st.Agents = map[string]*protocol.BytesReg{}
			}
			st.Agents[name] = &protocol.BytesReg{
				Value: bytes.Clone(val),
				Clock: syncstate.FromHLC(a.clock.Now(now)),
			}
			conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
		}
	}
	if a.base.ready {
		for name := range a.base.agents {
			if _, still := snap.agents[name]; !still {
				_, wasConflicted := a.conflicts[name]
				// Rule E: local removal resolves any active conflict immediately.
				conflictsChanged = a.clearConflictLocked(name) || conflictsChanged
				if wasConflicted {
					continue
				}
				if cur := st.GetAgents()[name]; cur != nil && !cur.GetDeleted() {
					st.Agents[name] = &protocol.BytesReg{
						Deleted: true,
						Clock:   syncstate.FromHLC(a.clock.Now(now)),
					}
				}
			}
		}
	}

	// 2. MCP Context Servers, Skill Overrides, and Meta Prompts
	syncBytesMap := func(dst *map[string]*protocol.BytesReg, curSnap, prevSnap map[string][]byte) {
		for k, val := range curSnap {
			cur := (*dst)[k]
			if cur != nil && a.base.ready {
				if prevVal, hadPrev := prevSnap[k]; hadPrev && bytes.Equal(prevVal, val) {
					continue
				}
			}
			if cur == nil || cur.GetDeleted() || !bytes.Equal(cur.GetValue(), val) {
				if *dst == nil {
					*dst = map[string]*protocol.BytesReg{}
				}
				(*dst)[k] = &protocol.BytesReg{
					Value: bytes.Clone(val),
					Clock: syncstate.FromHLC(a.clock.Now(now)),
				}
			}
		}
		if a.base.ready {
			for k := range prevSnap {
				if _, still := curSnap[k]; !still {
					if cur := (*dst)[k]; cur != nil && !cur.GetDeleted() {
						(*dst)[k] = &protocol.BytesReg{
							Deleted: true,
							Clock:   syncstate.FromHLC(a.clock.Now(now)),
						}
					}
				}
			}
		}
	}
	syncBytesMap(&st.ContextServers, snap.servers, a.base.servers)
	syncBytesMap(&st.Skills, snap.skills, a.base.skills)
	syncBytesMap(&st.MetaPrompts, snap.metaPrompts, a.base.metaPrompts)
	syncBytesMap(&st.Instructions, snap.instructions, a.base.instructions)

	a.base = agentLocalBaseline{ready: true, agentSnapshot: snap}

	changed := a.settleLocked(now)
	a.mu.Unlock()
	if changed {
		if err := a.save(); err != nil {
			d.log.Warn("agent config sync state not saved", "err", err)
		}
	}
	if conflictsChanged {
		d.changes.fire(true, false)
	}
	return changed
}

// applyAgentConfigSync reconciles local config.json (agents & context_servers,
// preserving local env), skill overrides, and user meta prompts to match the
// merged CRDT state.
func (d *Daemon) applyAgentConfigSync() {
	for range configApplyTries {
		// Read before applyMu, which what a reload sets off takes.
		_ = d.followed()
		if err := d.tryApplyAgentConfigSync(); err == nil {
			return
		} else if !errors.Is(err, errConfigMoved) {
			d.log.Warn("synced agent config not applied", "err", err)
			return
		}
	}
	d.log.Warn("synced agent config not applied", "err", errConfigMoved)
}

// tryApplyAgentConfigSync is applyAgentConfigSync once. Its error is of the
// agents and servers alone: the files are applied whatever became of those.
func (d *Daemon) tryApplyAgentConfigSync() error {
	a := &d.agentSync
	a.applyMu.Lock()
	if !d.syncsAgentsSnapshot() {
		a.applyMu.Unlock()
		return nil
	}

	// What was saved here since the state was last captured, as while a peer
	// was asked for its own, is newer than what came of that: it goes into
	// the state first, not under it.
	captured := d.captureLocalAgentConfigLocked()
	st, _ := a.snapshot()
	if syncstate.EmptyAgentConfig(st) {
		a.applyMu.Unlock()
		return nil
	}

	configChanged, conflictsChanged, err := d.applySyncedAgentsAndServersDetailed(st.GetAgents(), st.GetContextServers())
	skillsChanged := d.applySyncedSkills(st.GetSkills())
	metaPromptsChanged := d.applySyncedMetaPrompts(st.GetMetaPrompts())
	instructionsChanged := d.applySyncedInstructions(st.GetInstructions())
	a.applyMu.Unlock()

	if skillsChanged && d.ctx.Err() == nil {
		d.configSyncWG.Go(func() { d.syncBuiltinSkills(d.ctx) })
	}
	if configChanged || skillsChanged || metaPromptsChanged || instructionsChanged {
		d.syncProjectAgents()
		d.changes.fireConfig()
		d.pokeStatus()
	} else {
		if conflictsChanged {
			d.changes.fire(true, false)
		}
		if captured {
			d.pokeStatus()
		}
	}
	return err
}

func (d *Daemon) applySyncedAgentsAndServers(agentRegs, serverRegs map[string]*protocol.BytesReg) (bool, error) {
	changed, _, err := d.applySyncedAgentsAndServersDetailed(agentRegs, serverRegs)
	return changed, err
}

func (d *Daemon) applySyncedAgentsAndServersDetailed(agentRegs, serverRegs map[string]*protocol.BytesReg) (bool, bool, error) {
	if len(agentRegs) == 0 && len(serverRegs) == 0 {
		return false, false, nil
	}
	f := &d.agentFile
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.read {
		f.setFromConfigLocked(d.config())
	}

	// Read current config from disk into a fresh config.Default() under the
	// cross-process lock so removed fields/sections on disk are never resurrected.
	var cfg *config.Config
	if f.path != "" {
		unlock, err := config.LockFile(f.path)
		if err != nil {
			return false, false, err
		}
		defer unlock()
		if body, err := os.ReadFile(f.path); err == nil {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(body, &raw); err != nil {
				return false, false, err
			}
			a := &d.agentSync
			a.mu.Lock()
			moved := a.base.ready && a.base.configSum != sha256.Sum256(body)
			a.mu.Unlock()
			if moved {
				f.hasStat = false // read again, whatever its time and size say
				return false, false, errConfigMoved
			}
			cur := d.config()
			cfg = config.Default()
			if cur.NodeID != "" {
				cfg.NodeID = cur.NodeID
			}
			if cur.Name != "" {
				cfg.Name = cur.Name
			}
			cfg.SSHKey = config.DefaultSSHKey()
			if _, ok := raw["agents"]; ok {
				cfg.Agents = nil
			}
			if err := json.Unmarshal(body, cfg); err != nil {
				return false, false, err
			}
			cfg.TakeShell()
		} else if os.IsNotExist(err) {
			cfg = cloneConfig(d.config())
		} else {
			return false, false, err
		}
	} else {
		cfg = cloneConfig(d.config())
	}

	// What hands each secret reference to which command before the sync,
	// to tell what the sync changes of it.
	consumersBefore := cfg.SecretConsumers()
	changed := false
	newConflicts := map[string]syncstate.AgentSyncConflict{}
	reconciledAgents := map[string]bool{}
	if len(agentRegs) > 0 {
		if cfg.Agents == nil {
			cfg.Agents = map[string]agentspec.Agent{}
		}
		for name, reg := range agentRegs {
			if name == "" || name == agentspec.ShellName || !agentspec.ValidName(name) {
				continue
			}
			reconciledAgents[name] = true
			localPrev, hadLocal := cfg.Agents[name]
			if reg.GetDeleted() {
				next, keep, conflict := syncstate.ReconcileDeletedAgent(name, localPrev, hadLocal)
				if conflict != nil {
					newConflicts[name] = *conflict
					continue
				}
				if hadLocal {
					if keep {
						if !syncstate.SameAgent(localPrev, next) {
							cfg.Agents[name] = next
							changed = true
						}
					} else {
						delete(cfg.Agents, name)
						changed = true
					}
				}
				continue
			}
			var synced agentspec.Agent
			if err := json.Unmarshal(reg.GetValue(), &synced); err != nil {
				continue
			}
			next, conflict := syncstate.ReconcileSyncedAgent(name, synced, localPrev, hadLocal)
			if conflict != nil {
				newConflicts[name] = *conflict
				if conflict.KeptLocal() {
					continue
				}
			}
			if !hadLocal || !syncstate.SameAgent(localPrev, next) {
				cfg.Agents[name] = next
				changed = true
			}
		}
	}

	if len(serverRegs) > 0 {
		if cfg.ContextServers == nil {
			cfg.ContextServers = map[string]mcp.Server{}
		}
		for id, reg := range serverRegs {
			if id == "" {
				continue
			}
			localPrev, hadLocal := cfg.ContextServers[id]
			if reg.GetDeleted() {
				if hadLocal {
					delete(cfg.ContextServers, id)
					changed = true
				}
				continue
			}
			var synced mcp.Server
			if err := json.Unmarshal(reg.GetValue(), &synced); err != nil {
				continue
			}
			next := syncstate.MergeLocalMCPEnv(synced, localPrev)
			if !hadLocal || !syncstate.SameMCPServer(localPrev, next) {
				cfg.ContextServers[id] = next
				changed = true
			}
		}
	}

	var loggedConflicts []syncstate.AgentSyncConflict
	conflictsChanged := false
	if len(reconciledAgents) > 0 {
		a := &d.agentSync
		a.mu.Lock()
		for name := range reconciledAgents {
			if c, ok := newConflicts[name]; ok {
				if a.setConflictLocked(name, c) {
					conflictsChanged = true
					loggedConflicts = append(loggedConflicts, c)
				}
			} else if a.clearConflictLocked(name) {
				conflictsChanged = true
			}
		}
		a.mu.Unlock()
		for _, c := range loggedConflicts {
			d.log.Warn("agent config sync conflict; keeping local configuration",
				"agent", c.Agent,
				"kind", c.Kind,
				"local_protocol", c.LocalProtocol,
				"synced_protocol", c.SyncedProtocol,
				"local_transport", c.LocalTransport,
				"synced_transport", c.SyncedTransport,
			)
		}
	}

	if !changed {
		return false, conflictsChanged, nil
	}
	// A peer may rewrite the command a local secret reference is handed
	// to, never the reference: what it changes is refused the secret
	// until the user approves it. Recorded before the change is written,
	// or the change is not.
	if err := d.markSyncedSecretConsumers(consumersBefore, cfg.SecretConsumers()); err != nil {
		return false, conflictsChanged, err
	}

	if f.path != "" {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return false, conflictsChanged, err
		}
		body, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return false, conflictsChanged, err
		}
		payload := append(body, '\n')
		if err := fsutil.Write(f.path, payload); err != nil {
			return false, conflictsChanged, err
		}
		var written config.Config
		if err := json.Unmarshal(payload, &written); err != nil {
			return false, conflictsChanged, err
		}
		written.TakeShell()
		f.setFromConfigLocked(&written)
		f.sum = sha256.Sum256(payload)
		f.hasSum = true
		f.hasBadSum = false
		if fi, err := os.Stat(f.path); err == nil {
			f.statMod, f.statSize, f.hasStat = fi.ModTime(), fi.Size(), true
		} else {
			f.hasStat = false
		}
	} else {
		f.setFromConfigLocked(cfg)
	}
	d.syncConfigFromAgentFileLocked(f)
	a := &d.agentSync
	a.mu.Lock()
	a.base.configSum = f.sum
	a.base.agents, a.base.servers = syncedConfig(f.agents, f.servers)
	a.mu.Unlock()
	return true, conflictsChanged, nil
}

// applySyncedFile brings the file at path, key in base, to what reg has, and
// reports whether it changed it. One that is not as base has it was edited
// or deleted here since the capture, or cannot be read: it is left alone,
// and the next capture says which.
func (d *Daemon) applySyncedFile(base map[string][]byte, key, path string, reg *protocol.BytesReg) (bool, error) {
	a := &d.agentSync
	a.mu.Lock()
	prev, had := base[key]
	a.mu.Unlock()
	existing, err := readBoundedRegularFile(path, maxSyncedFileBytes)
	switch {
	case err == nil && (!had || !bytes.Equal(existing, prev)):
		return false, nil
	case err != nil && (had || !fileGone(path)):
		return false, nil
	}
	there := err == nil
	if reg.GetDeleted() {
		if !there {
			return false, nil
		}
		if err := os.Remove(path); err != nil {
			return false, err
		}
		a.mu.Lock()
		delete(base, key)
		a.mu.Unlock()
		return true, nil
	}
	if there && bytes.Equal(existing, reg.GetValue()) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := fsutil.Write(path, reg.GetValue()); err != nil {
		return false, err
	}
	a.mu.Lock()
	base[key] = bytes.Clone(reg.GetValue())
	a.mu.Unlock()
	return true, nil
}

func (d *Daemon) applySyncedSkills(skillRegs map[string]*protocol.BytesReg) bool {
	if len(skillRegs) == 0 {
		return false
	}
	sdir := d.skillsDir()
	if sdir == "" {
		return false
	}
	base := d.agentSync.base.skills
	changed := false
	for key, reg := range skillRegs {
		if !syncstate.ValidSkillKey(key) {
			continue
		}
		name, relPath, hasSub := strings.Cut(key, "/")
		if !hasSub {
			relPath = "SKILL.md"
		}
		if _, ok := skills.BuiltinFile(name, relPath); !ok {
			continue
		}
		dst := filepath.Join(sdir, name, filepath.FromSlash(relPath))
		if !reg.GetDeleted() && (len(reg.GetValue()) == 0 || len(reg.GetValue()) > maxSyncedFileBytes) {
			continue
		}
		did, err := d.applySyncedFile(base, key, dst, reg)
		if err != nil {
			d.log.Warn("synced skill not applied", "skill", key, "err", err)
			continue
		}
		if did && reg.GetDeleted() {
			for cur := filepath.Dir(dst); cur != sdir && strings.HasPrefix(cur, sdir+string(filepath.Separator)); cur = filepath.Dir(cur) {
				if os.Remove(cur) != nil {
					break
				}
			}
		}
		changed = changed || did
	}
	return changed
}

func (d *Daemon) applySyncedMetaPrompts(mpRegs map[string]*protocol.BytesReg) bool {
	if len(mpRegs) == 0 {
		return false
	}
	mdir := d.metaPromptsDir()
	if mdir == "" {
		return false
	}
	base := d.agentSync.base.metaPrompts
	changed := false
	for file, reg := range mpRegs {
		if !syncstate.ValidMetaPromptFilename(file) {
			continue
		}
		dst := filepath.Join(mdir, file)
		if !reg.GetDeleted() {
			val := reg.GetValue()
			if len(val) > maxSyncedFileBytes || len(val) > maxMetaPromptBytes {
				continue
			}
			name := strings.TrimSuffix(file, ".md")
			if !metaprompt.ValidName(name) {
				continue
			}
			if err := metaprompt.Validate(name, val); err != nil {
				d.log.Warn("synced meta prompt rejected: invalid meta prompt content", "file", file, "err", err)
				continue
			}
		}
		did, err := d.applySyncedFile(base, file, dst, reg)
		if err != nil {
			d.log.Warn("synced meta prompt not applied", "file", file, "err", err)
			continue
		}
		changed = changed || did
	}
	return changed
}

func (d *Daemon) applySyncedInstructions(instRegs map[string]*protocol.BytesReg) bool {
	if len(instRegs) == 0 {
		return false
	}
	idir := d.instructionsDir()
	if idir == "" {
		return false
	}
	a := &d.agentSync
	base := a.base.instructions
	changed := false

	// Process deletions first so removed files free aggregate budget before
	// live creations/updates are evaluated.
	var deleteKeys, liveKeys []string
	for file, reg := range instRegs {
		if !syncstate.ValidInstructionFilename(file) || !instructions.ValidFilename(file) {
			continue
		}
		if reg.GetDeleted() {
			deleteKeys = append(deleteKeys, file)
		} else {
			liveKeys = append(liveKeys, file)
		}
	}
	slices.Sort(deleteKeys)
	slices.Sort(liveKeys)

	for _, file := range deleteKeys {
		dst := filepath.Join(idir, file)
		did, err := d.applySyncedFile(base, file, dst, instRegs[file])
		if err != nil {
			d.log.Warn("synced instruction not applied", "file", file, "err", err)
			continue
		}
		changed = changed || did
	}

	// Measure current on-disk library usage so synced writes respect the
	// aggregate instruction budget.
	diskSizes := map[string]int64{}
	var liveCount int
	var liveBytes int64
	if entries, err := os.ReadDir(idir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !syncstate.ValidInstructionFilename(e.Name()) {
				continue
			}
			fi, err := os.Lstat(filepath.Join(idir, e.Name()))
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			diskSizes[e.Name()] = fi.Size()
			liveCount++
			liveBytes += fi.Size()
		}
	}

	for _, file := range liveKeys {
		reg := instRegs[file]
		val := reg.GetValue()
		if len(val) > instructions.MaxFileBytes {
			continue
		}
		a.mu.Lock()
		prev, had := base[file]
		unchanged := had && bytes.Equal(val, prev)
		a.mu.Unlock()
		if !unchanged {
			if _, err := instructions.Parse(file, val); err != nil {
				d.log.Warn("synced instruction rejected: invalid instruction content", "file", file, "err", err)
				continue
			}
		}
		oldSize, existed := diskSizes[file]
		nextCount := liveCount
		if !existed {
			nextCount++
		}
		nextBytes := liveBytes - oldSize + int64(len(val))
		if nextCount > syncstate.MaxSyncedInstructions || nextBytes > syncstate.MaxSyncedInstructionsBytes {
			d.log.Warn("synced instruction skipped: aggregate library budget exceeded", "file", file, "count", nextCount, "bytes", nextBytes)
			continue
		}
		dst := filepath.Join(idir, file)
		did, err := d.applySyncedFile(base, file, dst, reg)
		if err != nil {
			d.log.Warn("synced instruction not applied", "file", file, "err", err)
			continue
		}
		if did {
			diskSizes[file] = int64(len(val))
			liveCount = nextCount
			liveBytes = nextBytes
			changed = true
		}
	}
	return changed
}

func (d *Daemon) takeAgentSyncDigest(fromNodeID string, remoteDigest []byte) {
	if !d.syncsAgents() {
		return
	}
	localDigest := d.agentSync.currentDigest()
	if len(remoteDigest) == 0 && len(localDigest) == 0 {
		return
	}
	if bytes.Equal(remoteDigest, localDigest) {
		return
	}
	d.syncAgentConfigWithPeer(fromNodeID, remoteDigest)
}

func (d *Daemon) syncAgentConfigWithPeer(nodeID string, remoteDigest []byte) {
	d.mu.Lock()
	if d.syncingAgentConfig == nil {
		d.syncingAgentConfig = map[string]*peerSyncState{}
	}
	st := d.syncingAgentConfig[nodeID]
	if st == nil {
		st = &peerSyncState{}
		d.syncingAgentConfig[nodeID] = st
	}
	st.digest = bytes.Clone(remoteDigest)
	if st.busy {
		d.mu.Unlock()
		return
	}
	st.busy = true
	d.mu.Unlock()

	d.configSyncWG.Go(func() {
		for {
			if d.ctx.Err() != nil {
				d.mu.Lock()
				st.busy = false
				delete(d.syncingAgentConfig, nodeID)
				d.mu.Unlock()
				return
			}
			d.mu.Lock()
			attempted := bytes.Clone(st.digest)
			d.mu.Unlock()

			ok := d.syncAgentConfigOnce(nodeID)

			d.mu.Lock()
			if ok && d.ctx.Err() == nil && !bytes.Equal(st.digest, attempted) && !bytes.Equal(st.digest, d.agentSync.currentDigest()) {
				d.mu.Unlock()
				continue
			}
			st.busy = false
			delete(d.syncingAgentConfig, nodeID)
			d.mu.Unlock()
			return
		}
	})
}

// stripAgentSyncForRevision returns a deep copy of st with fields introduced
// after rev (and any unknown fields) cleared so older peers never receive or
// inject newer sync maps.
func stripAgentSyncForRevision(st *protocol.AgentSyncState, rev int64) *protocol.AgentSyncState {
	if st == nil {
		return nil
	}
	if rev >= protocol.RevisionInstructions {
		return st
	}
	cp := proto.CloneOf(st)
	if rev < protocol.RevisionMetaPrompts {
		cp.MetaPrompts = nil
	}
	cp.Instructions = nil
	cp.ProtoReflect().SetUnknown(nil)
	return cp
}

// peerRevision returns the advertised protocol revision for the peer calling
// ctx, or 0 if unknown.
func (d *Daemon) peerRevision(ctx context.Context) int64 {
	pid := peerOf(ctx)
	if pid == "" || d.peers == nil {
		return 0
	}
	for _, n := range d.peers.list() {
		if n.GetPeerId() == pid {
			return n.GetRevision()
		}
	}
	return 0
}

func (d *Daemon) syncAgentConfigOnce(nodeID string) bool {
	node, err := d.node(nodeID)
	if err != nil {
		return false
	}
	if node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionConfigSync {
		return false
	}
	ctx, cancel := context.WithTimeout(d.ctx, 20*time.Second)
	defer cancel()
	stream, err := d.peerStream(ctx, node)
	if err != nil {
		return false
	}
	defer stream.Close()

	d.captureLocalAgentConfig()
	localState, _ := d.agentSync.snapshot()
	peerRev := node.GetRevision()
	localState = stripAgentSyncForRevision(localState, peerRev)
	remoteState, err := transport.Ask[*protocol.AgentSyncState](ctx, stream, protocol.TypeSyncAgentConfig, &protocol.SyncAgentConfig{State: localState})
	if err != nil {
		return false
	}
	remoteState = stripAgentSyncForRevision(remoteState, peerRev)
	d.mergeAgentConfig(remoteState)
	return true
}

func (d *Daemon) handleSyncAgentConfig(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if !fromPeer || !d.syncsAgents() || !d.isMutuallyTrustedPeer(ctx) {
		return errAgentSyncPeer
	}
	req, err := protocol.Body[*protocol.SyncAgentConfig](env)
	if err != nil {
		return err
	}
	d.captureLocalAgentConfig()
	peerRev := d.peerRevision(ctx)
	incoming := stripAgentSyncForRevision(req.GetState(), peerRev)
	merged := d.mergeAgentConfig(incoming)
	merged = stripAgentSyncForRevision(merged, peerRev)
	return stream.Send(protocol.TypeAgentSyncState, env.GetId(), merged)
}

// markSyncedSecretConsumers records each consumer of secret references a
// sync changed from before to after, which then reads no secret until the
// user approves it (secretref.Grants).
func (d *Daemon) markSyncedSecretConsumers(before, after map[string]secretref.Consumer) error {
	var grants *secretref.Grants
	for _, key := range slices.Sorted(maps.Keys(after)) {
		c := after[key]
		if b, ok := before[key]; ok && b.Digest() == c.Digest() {
			continue
		}
		if grants == nil {
			var err error
			if grants, err = d.secretGrants(); err != nil {
				return err
			}
		}
		if err := grants.MarkSynced(key, c); err != nil {
			return fmt.Errorf("secret grants: %w", err)
		}
		d.log.Warn("synced config changed a command that reads secret references; it reads none until approved", "consumer", key)
	}
	return nil
}
