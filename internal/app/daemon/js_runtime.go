package daemon

import (
	"path/filepath"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/codemode"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/sys/qnggcache"
	"github.com/ironpark/mako/internal/wire/config"
)

type jsRuntimeState struct {
	mu             sync.Mutex
	initialized    bool
	cacheEpoch     int64
	codeModeBudget config.JSRuntimeBudget
}

func (d *Daemon) jsCacheDir() string {
	dir := d.customActionsDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "plugin-data", ".compiled", "_qngg")
}

func (d *Daemon) codeModeRunnerConfig() codemode.Config {
	b := d.config().JSRuntime.CodeMode
	cfg := codemode.Config{
		CacheDir: d.jsCacheDir(),
	}
	if b.MemoryMiB > 0 {
		cfg.MemoryLimit = b.MemoryMiB << 20
	}
	if b.StackKiB > 0 {
		cfg.StackLimit = b.StackKiB << 10
	}
	if b.CPUTimeoutSec > 0 {
		cfg.CPUBudget = time.Duration(b.CPUTimeoutSec) * time.Second
	}
	if b.WallTimeoutSec > 0 {
		cfg.DefaultWallTimeout = time.Duration(b.WallTimeoutSec) * time.Second
		if cfg.DefaultWallTimeout > codemode.DefaultMaxWallTimeout {
			cfg.MaxWallTimeout = cfg.DefaultWallTimeout
		}
	}
	if b.MaxConcurrentCalls > 0 {
		cfg.MaxConcurrentHostCalls = b.MaxConcurrentCalls
	}
	return cfg
}

// syncJSRuntime applies node-local config.JSRuntime budgets to Plugin API v2,
// Meta Prompts v2, and Code Mode, and evicts the compiled QuickJS cache handle
// when CacheEpoch advances. Safe to call at startup and on every config reload.
func (d *Daemon) syncJSRuntime() {
	j := d.config().JSRuntime

	if d.plugins != nil {
		d.plugins.SetRuntimeLimits(
			j.Plugin.MemoryMiB<<20,
			j.Plugin.StackKiB<<10,
			time.Duration(j.Plugin.CPUTimeoutSec)*time.Second,
			time.Duration(j.Plugin.WallTimeoutSec)*time.Second,
		)
	}

	metaprompt.SetRuntimeLimits(metaprompt.RuntimeLimits{
		Memory:        j.MetaPrompt.MemoryMiB << 20,
		Stack:         j.MetaPrompt.StackKiB << 10,
		CPU:           time.Duration(j.MetaPrompt.CPUTimeoutSec) * time.Second,
		Wall:          time.Duration(j.MetaPrompt.WallTimeoutSec) * time.Second,
		MaxConcurrent: j.MetaPrompt.MaxConcurrentCalls,
	})

	d.jsRuntime.mu.Lock()
	evictCache := d.jsRuntime.initialized && j.CacheEpoch > d.jsRuntime.cacheEpoch
	codeModeChanged := !d.jsRuntime.initialized || d.jsRuntime.codeModeBudget != j.CodeMode
	d.jsRuntime.initialized = true
	d.jsRuntime.cacheEpoch = j.CacheEpoch
	d.jsRuntime.codeModeBudget = j.CodeMode
	d.jsRuntime.mu.Unlock()

	if evictCache {
		qnggcache.Evict(d.jsCacheDir())
	}
	if codeModeChanged {
		d.projectAgents.codemodeMu.Lock()
		d.projectAgents.codemode = nil
		d.projectAgents.codemodeMu.Unlock()
	}
}
