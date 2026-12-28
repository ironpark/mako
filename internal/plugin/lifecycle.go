package plugin

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A plugin's runtime comes and goes: read from its folder, checked,
// started when one of its blocks shows or a command runs, stopped once
// idle, or for going over a limit, or when its folder changes.

// reload reads the folder again. A version that does not read, or does
// not start, leaves the last that did running, the error shown beside it;
// with none, the plugin has failed.
func (p *plugin) reload() {
	if !p.bundled && p.m.installs.Settle(p.id) {
		_ = p.disown()
	}
	next, err := p.readVersion()
	if err == nil {
		err = p.check(next)
	}
	p.mu.Lock()
	prev := p.v
	p.mu.Unlock()
	if err != nil {
		p.m.cfg.Log.Warn("plugin did not load", "plugin", p.id, "err", err)
		p.status(func() {
			p.loadErr, p.read = err, true
			p.stale = prev != nil
		})
		return
	}
	if prev != nil && next.sum == prev.sum {
		// The files were touched, or put back as they are running: there
		// is nothing to start again.
		p.status(func() { p.loadErr, p.stale = nil, false })
		return
	}
	if err := p.configureSubscriptions(next.man); err != nil {
		p.status(func() { p.loadErr, p.read, p.stale = err, true, prev != nil })
		return
	}
	wasRunning := p.rt != nil
	p.cancelPending(cancelReload)
	p.sleep("its folder changed")
	p.status(func() {
		p.v, p.loadErr, p.stale, p.failErr, p.read = next, nil, false, "", true
		p.syncInstancesLocked()
	})
	for _, err := range next.iconProblems {
		p.recordLog("warn", err.Error()+"; a bundled icon is drawn in its place")
	}
	p.failures, p.renderFailures = 0, 0
	if err := p.stores.settings.migrateAll(next.man); err != nil {
		p.m.cfg.Log.Warn("plugin's secrets were not all moved out of its files", "plugin", p.id, "err", err)
	}
	p.m.cfg.Log.Info("plugin loaded", "plugin", p.id, "version", next.man.Version)
	if !wasRunning && !p.watched() {
		return
	}
	if state, _ := p.state(); state != protocol.PluginReady {
		// The newer version waits for the user to allow what it asks for
		// anew, or is refused, disabled or blocked: it does not start, and
		// the last does not run on in its place, which would run a version
		// the user did not allow as if it were this one.
		p.showAll()
		return
	}
	if err := p.ensure(); err != nil && prev != nil {
		// The newer version does not start: the last that did runs on.
		p.m.cfg.Log.Warn("plugin's new version did not start; the last runs on", "plugin", p.id, "err", err)
		p.status(func() {
			p.v, p.loadErr, p.stale, p.failErr = prev, err, true, ""
			p.syncInstancesLocked()
		})
		_ = p.configureSubscriptions(prev.man)
		_ = p.ensure()
	}
	p.showAll()
}

func (p *plugin) wasmCacheDir() string {
	if p.m.cfg.DataDir == "" {
		return ""
	}
	return filepath.Join(p.m.cfg.DataDir, ".compiled", p.id)
}

// check compiles a version's modules (or WebAssembly binary) in a runtime of
// their own, so that one that does not parse is refused before it replaces the
// one running.
func (p *plugin) check(v *version) error {
	lim := p.m.runtimeLimits()
	b := newBudget(p.m.ctx, lim.CPU, lim.Wall)
	defer b.release()
	rt, err := startPluginRuntime(b, v, lim, p.wasmCacheDir(), p.bundled, runtimeHost{})
	if err != nil {
		return classify(b, err)
	}
	rt.close()
	return nil
}

// syncInstancesLocked keeps a default global instance for each global block
// the version declares, and drops unwatched instances of removed blocks.
func (p *plugin) syncInstancesLocked() {
	for _, b := range p.v.man.Blocks {
		if b.Scope == "" || b.Scope == protocol.ScopeGlobal {
			key := instanceKey(b.ID, "")
			if _, ok := p.inst[key]; !ok {
				p.inst[key] = &instance{key: key, id: b.ID, scopeKey: "", lastUsed: time.Now()}
			}
		}
	}
	for key, in := range p.inst {
		if !slices.ContainsFunc(p.v.man.Blocks, func(b BlockDecl) bool { return b.ID == in.id }) && in.subs == 0 {
			delete(p.inst, key)
		}
	}
}

// watched says a stream watches one of its blocks.
func (p *plugin) watched() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.watchedLocked()
}

func (p *plugin) watchedLocked() bool {
	for _, in := range p.inst {
		if in.subs > 0 {
			return true
		}
	}
	return false
}

// ensure starts the runtime, if the plugin may run and it is not up. It
// is the gate every entry into the plugin's code passes, a runtime up or
// not: how the plugin stands is asked anew each time, so that a plugin
// blocked, refused or disabled since it started runs nothing more, and
// its runtime is closed (without the save that would run its code).
func (p *plugin) ensure() error {
	p.closeDenied()
	state, why := p.state()
	if state == protocol.PluginBlocked {
		p.cancelPending(cancelBlock)
	}
	if p.rt != nil {
		if state == protocol.PluginReady || state == protocol.PluginRunning {
			return nil
		}
		p.closeRuntime()
		if state == protocol.PluginBlocked {
			p.m.cfg.Log.Warn("plugin stopped: blocked", "plugin", p.id, "why", why)
		} else {
			p.m.cfg.Log.Warn("plugin stopped", "plugin", p.id, "state", state, "why", why)
		}
		p.status(func() { p.running = false })
	}
	switch state {
	case protocol.PluginReady:
	case protocol.PluginWaiting:
		return errors.New("the plugin waits for you to allow what it asks for")
	case protocol.PluginDenied:
		return errors.New("you refused what the plugin asks for")
	case protocol.PluginDisabled:
		return errors.New("the plugin is disabled")
	case protocol.PluginBlocked:
		return errors.New(why)
	default:
		return errors.New(cmp.Or(why, "the plugin cannot run"))
	}
	v := p.current()
	b, finish := p.newInvocationBudget("activate", false)
	gen := p.openRuntimeData()
	rt, err := startPluginRuntime(b, v, p.m.runtimeLimits(), p.wasmCacheDir(), p.bundled, runtimeHost{p: p, gen: gen})
	if err == nil {
		p.rt = rt
		var out string
		out, err = rt.invoke(b, "activate")
		if err == nil {
			out, err = p.applyEffects(b, "", out)
			if j, ok := rt.(*jsRuntime); ok && err == nil {
				err = json.Unmarshal([]byte(out), &j.eventBlocks)
			}
		}
	}
	finish()
	if err = classify(b, err); err != nil {
		p.kill("activate: " + err.Error())
		return err
	}
	p.lastUsed = time.Now()
	p.mu.Lock()
	for _, in := range p.inst {
		in.loaded = false
	}
	p.mu.Unlock()
	var restoreErr error
	for _, key := range slices.Sorted(maps.Keys(p.saved)) {
		blockID, scopeKey, instID := splitInstanceFull(key)
		if _, err := p.invoke("restore", false, blockID, runtimeStateKey(scopeKey, instID), p.saved[key]); err != nil {
			restoreErr = err
			break
		}
	}
	if restoreErr != nil || p.rt == nil {
		if p.rt != nil {
			p.kill("restore: " + restoreErr.Error())
		} else {
			p.status(func() { p.running = false })
		}
		if restoreErr == nil {
			restoreErr = errors.New("the plugin stopped during restore")
		}
		return restoreErr
	}
	p.saved = map[string]string{}
	p.syncBackground()
	p.status(func() { p.running = true })
	p.m.cfg.Log.Info("plugin started", "plugin", p.id)
	return nil
}

// kill stops the runtime for a reason, which stands until the folder
// changes or the user enables the plugin again.
func (p *plugin) kill(why string) {
	p.closeRuntime()
	p.cancelPending(cancelKill)
	p.m.cfg.Log.Warn("plugin stopped", "plugin", p.id, "why", why)
	p.status(func() { p.failErr, p.running = why, false })
}

func (p *plugin) openRuntimeData() uint64 {
	p.dataMu.Lock()
	p.dataGen++
	gen := p.dataGen
	p.dataMu.Unlock()
	return gen
}

func (p *plugin) closeRuntime() {
	if p.rt != nil {
		p.rt.close()
		p.rt = nil
	}
	// Drain any in-flight local disk Host API calls from the closed runtime
	// and invalidate its generation so late async arrivals abort cleanly.
	p.dataMu.Lock()
	p.dataGen++
	p.stopAllGitWatches()
	if b := p.mailbox; b != nil {
		b.mu.Lock()
		for _, sub := range b.subs {
			if sub.block != nil {
				b.removeBlockRouteLocked(sub)
			}
		}
		b.mu.Unlock()
	}
	p.pendingReloads = nil
	p.dataMu.Unlock()
}

// sleep stops a runtime that is up, for why, keeping its blocks' states
// for the next. A plugin blocked meanwhile is stopped without saving,
// which would run its code.
func (p *plugin) sleep(why string) {
	if p.rt == nil {
		return
	}
	if p.installStatus().Blocked != "" {
		p.cancelPending(cancelBlock)
		p.closeRuntime()
		p.status(func() { p.running = false })
		p.m.cfg.Log.Warn("plugin stopped: blocked", "plugin", p.id, "why", why)
		return
	}
	p.mu.Lock()
	type saveTarget struct {
		key, id, stateKey string
	}
	targets := make([]saveTarget, 0, len(p.inst))
	for key, in := range p.inst {
		targets = append(targets, saveTarget{key: key, id: in.id, stateKey: runtimeStateKey(in.scopeKey, in.instID)})
	}
	p.mu.Unlock()
	_, component := p.rt.(*wasmComponentRuntime)
	if component {
		targets = []saveTarget{{}}
	}
	for _, t := range targets {
		if s, err := p.invoke("save", false, t.id, t.stateKey); err == nil && s != "null" {
			size := len(s)
			if component {
				size = base64.StdEncoding.DecodedLen(len(s)) - strings.Count(s, "=")
			}
			if size > maxSavedState {
				p.m.cfg.Log.Warn("plugin block state exceeds sleep limit", "plugin", p.id, "block", t.id, "bytes", size, "limit", maxSavedState)
			} else {
				p.saved[t.key] = s
			}
		}
		if p.rt == nil {
			return // saving went over a limit
		}
	}
	p.closeRuntime()
	p.status(func() { p.running = false })
	p.m.cfg.Log.Info("plugin stopped", "plugin", p.id, "why", why)
}
