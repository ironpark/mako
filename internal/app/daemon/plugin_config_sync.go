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
}

func (p *pluginConfigSync) load(dir, nodeID string) {
	p.mu.Lock()
	p.dir = dir
	p.path = filepath.Join(dir, "plugin-config-sync.pb")
	st := &protocol.PluginConfigSyncState{}
	if data, err := os.ReadFile(p.path); err == nil {
		if proto.Unmarshal(data, st) != nil {
			st = &protocol.PluginConfigSyncState{}
		}
	}
	now := physNow()
	p.clock = crdt.NewClock(nodeID, syncstate.AnchoredPluginConfig(st, nodeID))
	syncstate.ObservePluginConfig(st, p.clock, now)
	healed := syncstate.HealPluginConfig(st, p.clock, now)
	p.state = st
	p.digest = syncstate.DigestPluginConfig(st)
	p.mu.Unlock()
	if healed {
		p.save()
	}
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

func (p *pluginConfigSync) anchor() {
	p.mu.Lock()
	if p.clock != nil {
		p.clock.Anchor()
	}
	p.mu.Unlock()
}

func (p *pluginConfigSync) merge(remote *protocol.PluginConfigSyncState) (merged *protocol.PluginConfigSyncState, changed bool) {
	p.mu.Lock()
	if p.state == nil {
		p.state = &protocol.PluginConfigSyncState{}
	}
	now := physNow()
	if p.clock == nil {
		p.clock = crdt.NewClock("", syncstate.AnchoredPluginConfig(p.state, ""))
		syncstate.ObservePluginConfig(p.state, p.clock, now)
	}
	changed = syncstate.MergePluginConfig(p.state, remote, p.clock, now)
	p.clock.Anchor()
	if changed {
		p.digest = syncstate.DigestPluginConfig(p.state)
	}
	merged = proto.CloneOf(p.state)
	p.mu.Unlock()
	if changed {
		p.save()
	}
	return merged, changed
}

func (d *Daemon) joinedMesh() bool {
	h := d.p2pPtr.Load()
	if h == nil {
		return false
	}
	if len(h.Keys().List()) > 0 {
		return true
	}
	for _, p := range h.Peers() {
		if p.Trusts && p.TrustedBy {
			return true
		}
	}
	return false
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

	joined := d.joinedMesh()
	p := &d.pluginConfigSync
	p.mu.Lock()
	if p.state == nil {
		p.state = &protocol.PluginConfigSyncState{}
	}
	now := physNow()
	if p.clock == nil {
		nodeID := d.config().NodeID
		p.clock = crdt.NewClock(nodeID, syncstate.AnchoredPluginConfig(p.state, nodeID))
		syncstate.ObservePluginConfig(p.state, p.clock, now)
	}
	if joined {
		p.clock.Anchor()
	}
	st := p.state
	changed := syncstate.HealPluginConfig(st, p.clock, now)

	curAdded := map[string]bool{}
	for _, u := range storeSnap.Added {
		curAdded[u] = true
	}

	// 1. Custom registries
	for _, u := range slices.Sorted(maps.Keys(curAdded)) {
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
			changed = true
		}
	}
	if p.base.ready {
		for _, u := range slices.Sorted(maps.Keys(p.base.added)) {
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
				changed = true
			}
		}
	}

	// 2. Built-in default registry removal flag (unset by default on fresh nodes)
	if storeSnap.NoDefault {
		if (st.NoDefaultRegistry == nil || !p.base.ready || !p.base.noDefault) && (st.NoDefaultRegistry == nil || !st.NoDefaultRegistry.GetValue()) {
			st.NoDefaultRegistry = &protocol.BoolReg{Value: true, Clock: syncstate.FromHLC(p.clock.Now(now))}
			changed = true
		}
	} else if p.base.ready && p.base.noDefault {
		if st.NoDefaultRegistry == nil || st.NoDefaultRegistry.GetValue() {
			st.NoDefaultRegistry = &protocol.BoolReg{Value: false, Clock: syncstate.FromHLC(p.clock.Now(now))}
			changed = true
		}
	}

	// 3. Store-installed plugins
	for _, id := range slices.Sorted(maps.Keys(storeSnap.Installs)) {
		in := storeSnap.Installs[id]
		cur := st.GetInstalls()[id]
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
			changed = true
		}
	}
	if p.base.ready {
		for _, id := range slices.Sorted(maps.Keys(p.base.installs)) {
			if _, still := storeSnap.Installs[id]; !still {
				if cur := st.GetInstalls()[id]; cur == nil || cur.GetInstalled() {
					if st.Installs == nil {
						st.Installs = map[string]*protocol.PluginInstallSyncEntry{}
					}
					st.Installs[id] = &protocol.PluginInstallSyncEntry{
						Installed: false,
						Clock:     syncstate.FromHLC(p.clock.Now(now)),
					}
					changed = true
				}
			}
		}
	}

	// 4. Disabled states (only stamp true on initial scan, or changes relative to baseline)
	for _, id := range slices.Sorted(maps.Keys(disabledSnap)) {
		off := disabledSnap[id]
		cur := st.GetDisabled()[id]
		wasOff, hadBase := p.base.disabled[id]
		if off {
			if (cur == nil || !p.base.ready || !hadBase || !wasOff) && (cur == nil || !cur.GetValue()) {
				if st.Disabled == nil {
					st.Disabled = map[string]*protocol.BoolReg{}
				}
				st.Disabled[id] = &protocol.BoolReg{Value: true, Clock: syncstate.FromHLC(p.clock.Now(now))}
				changed = true
			}
		} else if p.base.ready && hadBase && wasOff {
			if cur == nil || cur.GetValue() {
				if st.Disabled == nil {
					st.Disabled = map[string]*protocol.BoolReg{}
				}
				st.Disabled[id] = &protocol.BoolReg{Value: false, Clock: syncstate.FromHLC(p.clock.Now(now))}
				changed = true
			}
		}
	}

	// 5. Non-secret settings for loaded plugins
	for _, k := range slices.Sorted(maps.Keys(settingsSnap)) {
		val := settingsSnap[k]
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
			changed = true
		}
	}
	if p.base.ready {
		for _, k := range slices.Sorted(maps.Keys(p.base.settings)) {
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
						changed = true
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

	if changed {
		p.digest = syncstate.DigestPluginConfig(st)
	}
	p.mu.Unlock()
	if changed {
		p.save()
	}
	return changed
}

// applyPluginConfigSync reconciles local registries, store installs, disabled
// flags, and non-secret settings to match the merged CRDT state.
func (d *Daemon) applyPluginConfigSync(ctx context.Context) {
	if d.plugins == nil || d.store == nil || !d.syncsPlugins() {
		return
	}
	p := &d.pluginConfigSync
	p.applyMu.Lock()
	defer p.applyMu.Unlock()

	st, _ := p.snapshot()
	if syncstate.EmptyPluginConfig(st) {
		return
	}

	anyChanged := false

	// 1. Reconcile registries first so installs can resolve custom registries.
	desiredRegs := syncstate.LiveRegistries(st)
	noDefault := st.GetNoDefaultRegistry().GetValue()
	if d.store.ApplySyncedRegistries(ctx, desiredRegs, noDefault) {
		anyChanged = true
	}

	// 2. Reconcile store-installed plugins (sorted for determinism).
	installIDs := slices.Sorted(maps.Keys(st.GetInstalls()))
	for _, id := range installIDs {
		if ctx.Err() != nil {
			return
		}
		entry := st.Installs[id]
		if entry.GetInstalled() {
			changed, err := d.store.EnsureSyncedInstall(ctx, id, entry.GetRegistry(), entry.GetKey(), entry.GetVersion())
			if err != nil {
				d.log.Warn("synced plugin install failed", "plugin", id, "registry", entry.GetRegistry(), "err", err)
			} else if changed {
				anyChanged = true
			}
		} else {
			changed, err := d.store.RemoveSyncedInstall(id)
			if err != nil {
				d.log.Warn("synced plugin removal failed", "plugin", id, "err", err)
			} else if changed {
				anyChanged = true
			}
		}
	}

	// 3. Reconcile disabled states (never touches grants/permissions).
	if ctx.Err() != nil {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(st.GetDisabled())) {
		if ctx.Err() != nil {
			return
		}
		off := st.Disabled[id].GetValue()
		changed, err := d.plugins.ApplySyncedDisabled(id, off)
		if err != nil {
			d.log.Warn("synced plugin disabled state failed", "plugin", id, "err", err)
		} else if changed {
			anyChanged = true
		}
	}

	// 4. Reconcile non-secret settings for loaded plugins.
	if ctx.Err() != nil {
		return
	}
	if d.applySyncedPluginSettings(st) {
		anyChanged = true
	}

	// Refresh local baseline only for keys reconciled from st so concurrent
	// unrelated local edits are never swallowed.
	d.refreshPluginLocalBaseline(st)

	if anyChanged {
		d.changes.firePlugins()
		d.pokeStatus()
	}
}

func (d *Daemon) applySyncedPluginSettings(st *protocol.PluginConfigSyncState) bool {
	if d.plugins == nil || st == nil || len(st.GetSettings()) == 0 {
		return false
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
	changed := false
	for _, pid := range slices.Sorted(maps.Keys(byPlugin)) {
		if d.plugins.ApplySyncedSettings(pid, byPlugin[pid]) {
			changed = true
		}
	}
	return changed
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
	if d.applySyncedPluginSettings(st) {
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
	d.pluginConfigSync.anchor()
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
	if _, changed := d.pluginConfigSync.merge(remoteState); changed {
		applyCtx, applyCancel := context.WithTimeout(d.ctx, 2*time.Minute)
		defer applyCancel()
		d.applyPluginConfigSync(applyCtx)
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
	merged, changed := d.pluginConfigSync.merge(req.GetState())
	if changed && d.ctx.Err() == nil {
		d.configSyncWG.Go(func() {
			ctx, cancel := context.WithTimeout(d.ctx, 2*time.Minute)
			defer cancel()
			d.applyPluginConfigSync(ctx)
		})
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
