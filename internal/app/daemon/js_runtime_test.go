//go:build unix

package daemon

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codemode"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestJSRuntimeDefaultsAndLiveConfigSync(t *testing.T) {
	// Verify updated built-in defaults.
	if plugin.DefaultLimits.Memory != 64<<20 || plugin.DefaultLimits.Stack != 1<<20 || plugin.DefaultLimits.CPU != 5*time.Second {
		t.Fatalf("unexpected plugin defaults: mem=%d stack=%d cpu=%v", plugin.DefaultLimits.Memory, plugin.DefaultLimits.Stack, plugin.DefaultLimits.CPU)
	}
	if codemode.DefaultMemoryLimit != 128<<20 || codemode.DefaultStackLimit != 2<<20 || codemode.DefaultCPUBudget != 10*time.Second || codemode.DefaultMaxConcurrentHostCalls != 16 {
		t.Fatalf("unexpected codemode defaults: mem=%d stack=%d cpu=%v conc=%d",
			codemode.DefaultMemoryLimit, codemode.DefaultStackLimit, codemode.DefaultCPUBudget, codemode.DefaultMaxConcurrentHostCalls)
	}
	if metaprompt.DefaultScriptMemory != 128<<20 || metaprompt.DefaultScriptStack != 2<<20 || metaprompt.DefaultScriptTimeout != 10*time.Second || metaprompt.DefaultMaxConcurrentHostCalls != 16 {
		t.Fatalf("unexpected metaprompt defaults: mem=%d stack=%d cpu=%v conc=%d",
			metaprompt.DefaultScriptMemory, metaprompt.DefaultScriptStack, metaprompt.DefaultScriptTimeout, metaprompt.DefaultMaxConcurrentHostCalls)
	}

	// Validate config bounds.
	bad := config.JSRuntimeConfig{CodeMode: config.JSRuntimeBudget{MemoryMiB: 4}}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected low memory_mib to fail validation")
	}
	badConc := config.JSRuntimeConfig{MetaPrompt: config.JSRuntimeBudget{MaxConcurrentCalls: 100}}
	if err := badConc.Validate(); err == nil {
		t.Fatal("expected huge max_concurrent_calls to fail validation")
	}

	// Verify Daemon.syncJSRuntime rebuilds Code Mode runner config on live config updates.
	d, _ := projectMCPDaemon(t)
	t.Cleanup(func() { metaprompt.SetRuntimeLimits(metaprompt.RuntimeLimits{}) })
	r1 := d.codemodeRunner()
	if err := d.updateConfigFile(func(c *config.Config) {
		c.JSRuntime = config.JSRuntimeConfig{
			Plugin:     config.JSRuntimeBudget{MemoryMiB: 96, StackKiB: 1536, CPUTimeoutSec: 8, WallTimeoutSec: 45},
			CodeMode:   config.JSRuntimeBudget{MemoryMiB: 256, StackKiB: 4096, CPUTimeoutSec: 15, WallTimeoutSec: 60, MaxConcurrentCalls: 24},
			MetaPrompt: config.JSRuntimeBudget{MemoryMiB: 192, StackKiB: 3072, CPUTimeoutSec: 12, WallTimeoutSec: 240, MaxConcurrentCalls: 20},
			CacheEpoch: 1,
		}
	}); err != nil {
		t.Fatal(err)
	}
	d.syncJSRuntime()

	cfg := d.codeModeRunnerConfig()
	if cfg.MemoryLimit != 256<<20 || cfg.StackLimit != 4096<<10 || cfg.CPUBudget != 15*time.Second || cfg.DefaultWallTimeout != 60*time.Second || cfg.MaxConcurrentHostCalls != 24 {
		t.Fatalf("unexpected updated codemode runner config: %+v", cfg)
	}
	r2 := d.codemodeRunner()
	if r2 == r1 {
		t.Fatal("expected syncJSRuntime to invalidate cached codemode runner when budget changed")
	}
}
