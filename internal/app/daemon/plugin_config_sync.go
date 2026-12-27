package daemon

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/store"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/crdt"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Peer-to-peer plugin config CRDT sync (revision 47).
//
// Replicates plugin registries, registry-installed plugin records (ID, registry,
// pinned publisher key, version), plugin disabled flags, and non-secret plugin
// settings between mutually trusted peers while Follow other nodes and Sync
// plugins are both enabled. Permissions/grants, secret settings, and local
// development plugin folders are strictly excluded and stay node-local.

var errPluginConfigSyncPeer = errors.New("plugin config sync is only accepted from a mutually trusted peer")

type pluginLocalBaseline struct {
	ready     bool
	added     map[string]bool
	noDefault bool
	installs  map[string]store.Install
	disabled  map[string]bool
	settings  map[string][]byte
}

type pluginConfigSync struct {
	mu      sync.Mutex
	applyMu sync.Mutex
	writeMu sync.Mutex

	dir    string
	path   string
	state  *protocol.PluginConfigSyncState
	digest []byte
	clock  *crdt.Clock
	base   pluginLocalBaseline
	wake   chan struct{} // the state is to be applied: see applyWanted
}

// pluginApplyRetry is how long after a first failure the state is applied
// again; each further one doubles it, to pluginApplyRetryMax. After
// pluginApplyRetries of them it waits for the state to change, or for the
// daemon to start again: about three hours, for a registry out of reach.
var pluginApplyRetry = 15 * time.Second

const (
	pluginApplyRetryMax = 30 * time.Minute
	pluginApplyRetries  = 12
)

// applyWanted has the state applied to this node: it changed, or it may
// not have been applied before the daemon last stopped.
func (p *pluginConfigSync) applyWanted() {
	select {
	case p.wake <- struct{}{}:
	default: // it is to be already
	}
}

// applyWhenWanted runs apply each time wake says so, until ctx ends. An
// apply that fails is run again after a while, and longer each time, unless
// wake comes first: what is wanted has changed then, and starts anew.
func applyWhenWanted(ctx context.Context, wake <-chan struct{}, apply func(context.Context) error) {
	retry := time.NewTimer(0)
	retry.Stop()
	defer retry.Stop()
	failed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			failed = 0
		case <-retry.C:
		}
		retry.Stop()
		if apply(ctx) == nil || failed == pluginApplyRetries {
			continue
		}
		retry.Reset(min(pluginApplyRetry<<failed, pluginApplyRetryMax))
		failed++
	}
}

// load reads the state kept in dir, for the node nodeID. Whether the clock
// times its stamps is the state's to say (syncstate.AnchoredPluginConfig). A
// file that cannot be read is an error, and a damaged one is moved aside, to
// the path returned (loadKept).
func (p *pluginConfigSync) load(dir, nodeID string) (aside string, err error) {
	path := filepath.Join(dir, "plugin-config-sync.pb")
	st := &protocol.PluginConfigSyncState{}
	aside, err = loadKept(path, func(data []byte) error {
		kept := &protocol.PluginConfigSyncState{}
		if err := proto.Unmarshal(data, kept); err != nil {
			return err
		}
		st = kept
		return nil
	})
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	p.dir, p.path = dir, path
	p.wake = make(chan struct{}, 1)
	now := physNow()
	p.state, p.clock = st, nil
	p.ensureLocked(nodeID, now)
	// Stamped while this node's clock was wrong, and since put right.
	changed := syncstate.HealPluginConfig(st, p.clock, now)
	changed = syncstate.CompactPluginConfig(st, now) || changed
	p.digest = syncstate.DigestPluginConfig(st)
	p.mu.Unlock()
	if changed {
		p.save()
	}
	return aside, nil
}

// ensureLocked makes sure there is a state, and a clock for node that
// carries on from it and is anchored as it says.
func (p *pluginConfigSync) ensureLocked(node string, now int64) {
	if p.state == nil {
		p.state = &protocol.PluginConfigSyncState{}
	}
	if p.clock == nil {
		p.clock = crdt.NewClock(node, syncstate.AnchoredPluginConfig(p.state, node))
		syncstate.ObservePluginConfig(p.state, p.clock, now)
	}
}

// settleLocked compacts the state, takes its digest, and reports whether
// that changed: what a merge or a capture brought in may be only what
// compacting drops again, a tombstone this node let go of already.
func (p *pluginConfigSync) settleLocked(now int64) bool {
	syncstate.CompactPluginConfig(p.state, now)
	digest := syncstate.DigestPluginConfig(p.state)
	if bytes.Equal(digest, p.digest) {
		return false
	}
	p.digest = digest
	return true
}

func (p *pluginConfigSync) save() {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.mu.Lock()
	path := p.path
	var snap *protocol.PluginConfigSyncState
	if path != "" && p.state != nil {
		snap = proto.CloneOf(p.state)
	}
	p.mu.Unlock()
	if path == "" || snap == nil {
		return
	}
	data, err := proto.Marshal(snap)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = fsutil.Write(path, data)
}

func (p *pluginConfigSync) snapshot() (*protocol.PluginConfigSyncState, []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == nil {
		return &protocol.PluginConfigSyncState{}, nil
	}
	return proto.CloneOf(p.state), bytes.Clone(p.digest)
}

func (p *pluginConfigSync) currentDigest() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return bytes.Clone(p.digest)
}

// merge merges a peer's state into this node's, for the node node, and
// reports whether it changed; the clock times its stamps from then on, so
// that a node that only counted, never having joined another, yields to
// the settings the mesh had before it.
func (p *pluginConfigSync) merge(node string, remote *protocol.PluginConfigSyncState) (merged *protocol.PluginConfigSyncState, changed bool) {
	p.mu.Lock()
	now := physNow()
	p.ensureLocked(node, now)
	if remote != nil {
		syncstate.MergePluginConfig(p.state, remote, p.clock, now)
		p.clock.Anchor()
	}
	changed = p.settleLocked(now)
	merged = proto.CloneOf(p.state)
	p.mu.Unlock()
	if changed {
		p.save()
	}
	return merged, changed
}

func (d *Daemon) syncsPlugins() bool {
	return d.followed().workspace.SyncsPlugins(d.syncDir())
}

func (d *Daemon) syncDir() string {
	if d.dir != "" {
		return d.dir
	}
	return d.workspace.dir
}

func (d *Daemon) pluginConfigSyncDigest() []byte {
	if d.plugins == nil || d.store == nil || !d.syncsPlugins() {
		return nil
	}
	return d.pluginConfigSync.currentDigest()
}

func (d *Daemon) onPluginConfigLocalChange() {
	if d.captureLocalPluginConfig() {
		d.pokeStatus()
	}
}

// captureLocalPluginConfig diffs local store/manager state against both the
// CRDT state and the last observed local baseline, stamping CRDT updates only
// for genuine local additions, edits, or removals.
func (d *Daemon) captureLocalPluginConfig() bool {
	if d.plugins == nil || d.store == nil {
		return false
	}
	storeSnap := d.store.SyncSnapshot()
	disabledSnap := d.plugins.DisabledSnapshot()
	settingsSnap := d.plugins.NonSecretSettingsSnapshot()
	loaded := d.plugins.LoadedPluginIDs()

	p := &d.pluginConfigSync
	p.mu.Lock()
	now := physNow()
	p.ensureLocked(d.config().NodeID, now)
	st := p.state
	syncstate.HealPluginConfig(st, p.clock, now)

	curAdded := map[string]bool{}
	for _, u := range storeSnap.Added {
		curAdded[u] = true
	}

	// 1. Custom registries
	for u := range curAdded {
		if st.GetRegistries()[u] != nil && p.base.ready && p.base.added[u] {
			continue
		}
		if !syncstate.ElementLive(st.GetRegistries()[u], "plugin:reg:"+u) {
			if st.Registries == nil {
				st.Registries = map[string]*protocol.ElementMeta{}
			}
			m := st.Registries[u]
			if m == nil {
				m = &protocol.ElementMeta{}
				st.Registries[u] = m
			}
			m.AddedAt = syncstate.FromHLC(p.clock.Now(now))
		}
	}
	if p.base.ready {
		for u := range p.base.added {
			if !curAdded[u] && syncstate.ElementLive(st.GetRegistries()[u], "plugin:reg:"+u) {
				if st.Registries == nil {
					st.Registries = map[string]*protocol.ElementMeta{}
				}
				m := st.Registries[u]
				if m == nil {
					m = &protocol.ElementMeta{}
					st.Registries[u] = m
				}
				m.RemovedAt = syncstate.FromHLC(p.clock.Now(now))
			}
		}
	}

	// 2. Built-in default registry removal flag (unset by default on fresh nodes)
	if storeSnap.NoDefault {
		if (st.NoDefaultRegistry == nil || !p.base.ready || !p.base.noDefault) && (st.NoDefaultRegistry == nil || !st.NoDefaultRegistry.GetValue()) {
			st.NoDefaultRegistry = &protocol.BoolReg{Value: true, Clock: syncstate.FromHLC(p.clock.Now(now))}
		}
	} else if p.base.ready && p.base.noDefault {
		if st.NoDefaultRegistry == nil || st.NoDefaultRegistry.GetValue() {
			st.NoDefaultRegistry = &protocol.BoolReg{Value: false, Clock: syncstate.FromHLC(p.clock.Now(now))}
		}
	}

	// 3. Store-installed plugins
	for id, in := range storeSnap.Installs {
		cur := st.GetInstalls()[id]
		if !p.base.ready && cur.GetInstalled() && cur.GetKey() == in.Key && plugin.CompareVersions(in.Version, cur.GetVersion()) < 0 {
			// No one takes a plugin back to an older version: a newer one
			// was wanted here, and the daemon stopped before it had it.
			continue
		}
		if cur != nil && p.base.ready {
			if prev, hadPrev := p.base.installs[id]; hadPrev && prev.Registry == in.Registry && prev.Key == in.Key && prev.Version == in.Version {
				continue
			}
		}
		if cur == nil || !cur.GetInstalled() || cur.GetRegistry() != in.Registry || cur.GetKey() != in.Key || cur.GetVersion() != in.Version {
			if st.Installs == nil {
				st.Installs = map[string]*protocol.PluginInstallSyncEntry{}
			}
			st.Installs[id] = &protocol.PluginInstallSyncEntry{
				Installed: true,
				Registry:  in.Registry,
				Key:       in.Key,
				Version:   in.Version,
				Clock:     syncstate.FromHLC(p.clock.Now(now)),
			}
		}
	}
	if p.base.ready {
		for id := range p.base.installs {
			if _, still := storeSnap.Installs[id]; !still {
				if cur := st.GetInstalls()[id]; cur == nil || cur.GetInstalled() {
					if st.Installs == nil {
						st.Installs = map[string]*protocol.PluginInstallSyncEntry{}
					}
					st.Installs[id] = &protocol.PluginInstallSyncEntry{
						Installed: false,
						Clock:     syncstate.FromHLC(p.clock.Now(now)),
					}
				}
			}
		}
	}

	// 4. Disabled states (only stamp true on initial scan, or changes relative to baseline)
	for id, off := range disabledSnap {
		cur := st.GetDisabled()[id]
		wasOff, hadBase := p.base.disabled[id]
		if off {
			if (cur == nil || !p.base.ready || !hadBase || !wasOff) && (cur == nil || !cur.GetValue()) {
				if st.Disabled == nil {
					st.Disabled = map[string]*protocol.BoolReg{}
				}
				st.Disabled[id] = &protocol.BoolReg{Value: true, Clock: syncstate.FromHLC(p.clock.Now(now))}
			}
		} else if p.base.ready && hadBase && wasOff {
			if cur == nil || cur.GetValue() {
				if st.Disabled == nil {
					st.Disabled = map[string]*protocol.BoolReg{}
				}
				st.Disabled[id] = &protocol.BoolReg{Value: false, Clock: syncstate.FromHLC(p.clock.Now(now))}
			}
		}
	}

	// 5. Non-secret settings for loaded plugins
	for k, val := range settingsSnap {
		cur := st.GetSettings()[k]
		if cur != nil && p.base.ready {
			if prev, hadPrev := p.base.settings[k]; hadPrev && bytes.Equal(prev, val) {
				continue
			}
		}
		if cur == nil || cur.GetDeleted() || !bytes.Equal(cur.GetValue(), val) {
			if st.Settings == nil {
				st.Settings = map[string]*protocol.BytesReg{}
			}
			st.Settings[k] = &protocol.BytesReg{
				Value: bytes.Clone(val),
				Clock: syncstate.FromHLC(p.clock.Now(now)),
			}
		}
	}
	if p.base.ready {
		for k := range p.base.settings {
			if _, still := settingsSnap[k]; !still {
				pluginID, _, _, ok := syncstate.ParseSettingSyncKey(k)
				// Only emit an unset tombstone if the plugin is still loaded here
				// (not simply uninstalled or mid-reload).
				if ok && loaded[pluginID] {
					if cur := st.GetSettings()[k]; cur == nil || !cur.GetDeleted() {
						if st.Settings == nil {
							st.Settings = map[string]*protocol.BytesReg{}
						}
						st.Settings[k] = &protocol.BytesReg{
							Deleted: true,
							Clock:   syncstate.FromHLC(p.clock.Now(now)),
						}
					}
				}
			}
		}
	}

	// Update local baseline.
	p.base.ready = true
	p.base.added = curAdded
	p.base.noDefault = storeSnap.NoDefault
	p.base.installs = store.CloneInstalls(storeSnap.Installs)
	p.base.disabled = maps.Clone(disabledSnap)
	p.base.settings = cloneBytesMap(settingsSnap)

	changed := p.settleLocked(now)
	p.mu.Unlock()
	if changed {
		p.save()
	}
	return changed
}

// applyPluginConfigSync reconciles local registries, store installs, disabled
// flags, and non-secret settings to match the merged CRDT state. What fails
// is left for the next time, the rest applied, and the errors returned.
func (d *Daemon) applyPluginConfigSync(ctx context.Context) error {
	if d.plugins == nil || d.store == nil || !d.syncsPlugins() {
		return nil
	}
	// What the user changed here since is wanted too, and not to be undone.
	d.captureLocalPluginConfig()
	p := &d.pluginConfigSync
	p.applyMu.Lock()
	defer p.applyMu.Unlock()

	st, _ := p.snapshot()
	if syncstate.EmptyPluginConfig(st) {
		return nil
	}

	anyChanged := false
	var failed []error
	step := func(changed bool, err error, what, id string) {
		anyChanged = anyChanged || changed
		if err != nil && ctx.Err() == nil {
			d.log.Warn(what, "plugin", id, "err", err)
			failed = append(failed, err)
		}
	}

	// 1. Reconcile registries first so installs can resolve custom registries.
	desiredRegs := syncstate.LiveRegistries(st)
	noDefault := st.GetNoDefaultRegistry().GetValue()
	regCtx, cancel := context.WithTimeout(ctx, searchWithin)
	if d.store.ApplySyncedRegistries(regCtx, desiredRegs, noDefault) {
		anyChanged = true
	}
	cancel()

	// 2. Reconcile store-installed plugins (sorted for determinism), each in
	// a time of its own, so that one that stalls keeps no other out.
	for _, id := range slices.Sorted(maps.Keys(st.GetInstalls())) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		entry := st.Installs[id]
		if !entry.GetInstalled() {
			changed, err := d.store.RemoveSyncedInstall(id)
			step(changed, err, "synced plugin removal failed", id)
			continue
		}
		installCtx, cancel := context.WithTimeout(ctx, installWithin)
		changed, err := d.store.EnsureSyncedInstall(installCtx, id, entry.GetRegistry(), entry.GetKey(), entry.GetVersion())
		cancel()
		step(changed, err, "synced plugin install failed", id)
	}

	// 3. Reconcile disabled states (never touches grants/permissions).
	for _, id := range slices.Sorted(maps.Keys(st.GetDisabled())) {
		changed, err := d.plugins.ApplySyncedDisabled(id, st.Disabled[id].GetValue())
		step(changed, err, "synced plugin disabled state failed", id)
	}

	// 4. Reconcile non-secret settings for loaded plugins.
	changed, err := d.applySyncedPluginSettings(st)
	anyChanged = anyChanged || changed
	failed = append(failed, err)

	// Refresh local baseline only for keys reconciled from st so concurrent
	// unrelated local edits are never swallowed.
	d.refreshPluginLocalBaseline(st)

	if anyChanged {
		d.changes.firePlugins()
		d.pokeStatus()
	}
	return errors.Join(failed...)
}

func (d *Daemon) applySyncedPluginSettings(st *protocol.PluginConfigSyncState) (changed bool, err error) {
	if d.plugins == nil || st == nil || len(st.GetSettings()) == 0 {
		return false, nil
	}
	byPlugin := map[string][]plugin.SyncedSettingUpdate{}
	for k, reg := range st.GetSettings() {
		pid, scopeKey, skey, ok := syncstate.ParseSettingSyncKey(k)
		if !ok {
			continue
		}
		byPlugin[pid] = append(byPlugin[pid], plugin.SyncedSettingUpdate{
			ScopeKey: scopeKey,
			Key:      skey,
			Value:    reg.GetValue(),
			Deleted:  reg.GetDeleted(),
		})
	}
	var failed []error
	for _, pid := range slices.Sorted(maps.Keys(byPlugin)) {
		did, err := d.plugins.ApplySyncedSettings(pid, byPlugin[pid])
		if err != nil {
			d.log.Warn("synced plugin settings failed", "plugin", pid, "err", err)
			failed = append(failed, err)
		}
		changed = changed || did
	}
	return changed, errors.Join(failed...)
}

// applyPendingPluginSettings applies any synced non-secret settings to plugins
// that just finished loading their manifest after a store install.
func (d *Daemon) applyPendingPluginSettings() {
	if d.ctx == nil || d.ctx.Err() != nil || d.plugins == nil || d.store == nil || !d.syncsPlugins() {
		return
	}
	d.pluginConfigSync.applyMu.Lock()
	defer d.pluginConfigSync.applyMu.Unlock()
	if d.ctx.Err() != nil {
		return
	}
	st, _ := d.pluginConfigSync.snapshot()
	if syncstate.EmptyPluginConfig(st) {
		return
	}
	if changed, _ := d.applySyncedPluginSettings(st); changed {
		d.refreshPluginLocalBaseline(st)
		d.changes.firePlugins()
	}
}

func (d *Daemon) refreshPluginLocalBaseline(st *protocol.PluginConfigSyncState) {
	if d.plugins == nil || d.store == nil {
		return
	}
	storeSnap := d.store.SyncSnapshot()
	disabledSnap := d.plugins.DisabledSnapshot()
	settingsSnap := d.plugins.NonSecretSettingsSnapshot()

	curAdded := map[string]bool{}
	for _, u := range storeSnap.Added {
		curAdded[u] = true
	}
	p := &d.pluginConfigSync
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.base.ready {
		p.base.ready = true
		p.base.added = curAdded
		p.base.noDefault = storeSnap.NoDefault
		p.base.installs = store.CloneInstalls(storeSnap.Installs)
		p.base.disabled = maps.Clone(disabledSnap)
		p.base.settings = cloneBytesMap(settingsSnap)
		return
	}
	if p.base.added == nil {
		p.base.added = map[string]bool{}
	}
	for u := range st.GetRegistries() {
		if curAdded[u] {
			p.base.added[u] = true
		} else {
			delete(p.base.added, u)
		}
	}
	if st.GetNoDefaultRegistry() != nil {
		p.base.noDefault = storeSnap.NoDefault
	}
	if p.base.installs == nil {
		p.base.installs = map[string]store.Install{}
	}
	for id := range st.GetInstalls() {
		if in, ok := storeSnap.Installs[id]; ok {
			p.base.installs[id] = in
		} else {
			delete(p.base.installs, id)
		}
	}
	if p.base.disabled == nil {
		p.base.disabled = map[string]bool{}
	}
	for id := range st.GetDisabled() {
		if off, ok := disabledSnap[id]; ok {
			p.base.disabled[id] = off
		} else {
			delete(p.base.disabled, id)
		}
	}
	if p.base.settings == nil {
		p.base.settings = map[string][]byte{}
	}
	for k := range st.GetSettings() {
		if v, ok := settingsSnap[k]; ok {
			p.base.settings[k] = bytes.Clone(v)
		} else {
			delete(p.base.settings, k)
		}
	}
}

type peerSyncState struct {
	busy   bool
	digest []byte
}

func (d *Daemon) takePluginConfigSyncDigest(fromNodeID string, remoteDigest []byte) {
	if d.plugins == nil || d.store == nil || !d.syncsPlugins() {
		return
	}
	localDigest := d.pluginConfigSync.currentDigest()
	if len(remoteDigest) == 0 && len(localDigest) == 0 {
		return
	}
	if bytes.Equal(remoteDigest, localDigest) {
		return
	}
	d.syncPluginConfigWithPeer(fromNodeID, remoteDigest)
}

func (d *Daemon) syncPluginConfigWithPeer(nodeID string, remoteDigest []byte) {
	d.mu.Lock()
	if d.syncingPluginConfig == nil {
		d.syncingPluginConfig = map[string]*peerSyncState{}
	}
	st := d.syncingPluginConfig[nodeID]
	if st == nil {
		st = &peerSyncState{}
		d.syncingPluginConfig[nodeID] = st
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
				delete(d.syncingPluginConfig, nodeID)
				d.mu.Unlock()
				return
			}
			d.mu.Lock()
			attempted := bytes.Clone(st.digest)
			d.mu.Unlock()

			ok := d.syncPluginConfigOnce(nodeID)

			d.mu.Lock()
			if ok && d.ctx.Err() == nil && !bytes.Equal(st.digest, attempted) && !bytes.Equal(st.digest, d.pluginConfigSync.currentDigest()) {
				d.mu.Unlock()
				continue
			}
			st.busy = false
			delete(d.syncingPluginConfig, nodeID)
			d.mu.Unlock()
			return
		}
	})
}

func (d *Daemon) syncPluginConfigOnce(nodeID string) bool {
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

	d.captureLocalPluginConfig()
	localState, _ := d.pluginConfigSync.snapshot()
	remoteState, err := transport.Ask[*protocol.PluginConfigSyncState](ctx, stream, protocol.TypeSyncPluginConfig, &protocol.SyncPluginConfig{State: localState})
	if err != nil {
		return false
	}
	if _, changed := d.pluginConfigSync.merge(d.config().NodeID, remoteState); changed {
		d.pluginConfigSync.applyWanted()
	}
	return true
}

func (d *Daemon) handleSyncPluginConfig(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if !fromPeer || d.plugins == nil || d.store == nil || !d.syncsPlugins() || !d.isMutuallyTrustedPeer(ctx) {
		return errPluginConfigSyncPeer
	}
	req, err := protocol.Body[*protocol.SyncPluginConfig](env)
	if err != nil {
		return err
	}
	d.captureLocalPluginConfig()
	merged, changed := d.pluginConfigSync.merge(d.config().NodeID, req.GetState())
	if changed {
		d.pluginConfigSync.applyWanted()
	}
	return stream.Send(protocol.TypePluginConfigSyncState, env.GetId(), merged)
}

func cloneBytesMap(m map[string][]byte) map[string][]byte {
	if len(m) == 0 {
		return map[string][]byte{}
	}
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = bytes.Clone(v)
	}
	return out
}
