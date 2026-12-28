package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/qnggcache"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestJSAsyncConcurrentHostCalls(t *testing.T) {
	t.Parallel()
	v := &version{
		man: &Manifest{
			ID:      "async-test",
			Version: "0.1.0",
			API:     APIVersion,
			Entry:   "main.js",
			Blocks:  []BlockDecl{{ID: "ui", Title: "UI", Slots: []string{"tab"}}},
		},
		src: map[string]string{
			"main.js": `
export default {
  activate(mako) {
    mako.blocks.register("ui", {
      state: { results: [] },
      async load(s) {
        // Two calls that block on a Go barrier: only succeeds if qngg.Async
        // executes host calls concurrently on separate goroutines.
        const [a, b] = await Promise.all([
          mako.storage.getItem({ key: "barrier-a" }),
          mako.storage.getItem({ key: "barrier-b" }),
        ]);
        // Fire more concurrent calls than maxConcurrentHostCalls to verify
        // the concurrency semaphore bounds parallel execution cleanly.
        const batch = Array.from({ length: 24 }, (_, i) =>
          mako.storage.getItem({ key: "batch-" + i })
        );
        const batchRes = await Promise.all(batch);
        s.results = [a.value, b.value, String(batchRes.length)];
      },
      render: (s, ui) => ui.text(s.results.join("|")),
    });
  },
};`,
		},
		order: []string{"main.js"},
	}

	var (
		barrierReady atomic.Int32
		barrierCh    = make(chan struct{})
		barrierOnce  sync.Once
		inFlight     atomic.Int32
		maxInFlight  atomic.Int32
	)

	bridge := func(ctx context.Context, method string, req []byte, token string) ([]byte, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}

		var in struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal(req, &in)

		if strings.HasPrefix(in.Key, "barrier-") {
			if barrierReady.Add(1) == 2 {
				barrierOnce.Do(func() { close(barrierCh) })
			}
			select {
			case <-barrierCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return json.Marshal(map[string]any{"ok": true, "value": map[string]any{"found": true, "value": "ok:" + in.Key}})
		}

		time.Sleep(2 * time.Millisecond)
		return json.Marshal(map[string]any{"ok": true, "value": map[string]any{"found": true, "value": in.Key}})
	}

	b := newBudget(context.Background(), 5*time.Second, 10*time.Second)
	defer b.release()

	rt, err := startJSRuntime(b, v, testLimits, "", false, bridge)
	if err != nil {
		t.Fatalf("startJSRuntime: %v", err)
	}
	defer rt.close()

	if _, err := rt.invoke(b, "activate"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if _, err := rt.invoke(b, "load", "ui", "", "{}"); err != nil {
		t.Fatalf("load (concurrent barrier): %v", err)
	}
	out, err := rt.invoke(b, "render", "ui", "", "{}")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(out, "ok:barrier-a|ok:barrier-b|24") {
		t.Fatalf("unexpected render output: %s", out)
	}
	if got := maxInFlight.Load(); got > maxConcurrentHostCalls {
		t.Fatalf("max in-flight host calls = %d, want <= %d", got, maxConcurrentHostCalls)
	}
	if got := maxInFlight.Load(); got < 2 {
		t.Fatalf("max in-flight host calls = %d, want >= 2 (parallel execution)", got)
	}
}

func TestJSRuntimeNoValueLeaks(t *testing.T) {
	prevLeak := jsLeakCheck
	prevHook := onJSCloseErr
	var closeErrs []error
	var mu sync.Mutex
	jsLeakCheck = true
	onJSCloseErr = func(err error) {
		mu.Lock()
		closeErrs = append(closeErrs, err)
		mu.Unlock()
	}
	t.Cleanup(func() {
		jsLeakCheck = prevLeak
		onJSCloseErr = prevHook
	})

	v := &version{
		man: &Manifest{
			ID:      "leak-test",
			Version: "0.1.0",
			API:     APIVersion,
			Entry:   "main.js",
			Blocks:  []BlockDecl{{ID: "ui", Title: "UI", Slots: []string{"tab"}}},
		},
		src: map[string]string{
			"main.js": `
export default {
  activate(mako) {
    mako.blocks.register("ui", {
      state: { count: 0 },
      async load(s) {
        const res = await mako.storage.getItem({ key: "k" });
        s.count = res.found ? 1 : 0;
      },
      on: {
        inc(s) { s.count++; },
        fail() { throw new Error("boom"); },
      },
      render: (s, ui) => ui.text("count=" + s.count),
    });
  },
};`,
		},
		order: []string{"main.js"},
	}

	b := newBudget(context.Background(), 5*time.Second, 10*time.Second)
	defer b.release()

	rt, err := startJSRuntime(b, v, testLimits, "", false, func(context.Context, string, []byte, string) ([]byte, error) {
		return []byte(`{"ok":true,"value":{"found":true,"value":"ok"}}`), nil
	})
	if err != nil {
		t.Fatalf("startJSRuntime: %v", err)
	}
	if _, err := rt.invoke(b, "activate"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if _, err := rt.invoke(b, "load", "ui", "", "{}"); err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := rt.invoke(b, "render", "ui", "", "{}"); err != nil {
		t.Fatalf("render: %v", err)
	}
	if _, err := rt.invoke(b, "event", "ui", "", "{}", "inc", "[]", "{}"); err != nil {
		t.Fatalf("event inc: %v", err)
	}
	if _, err := rt.invoke(b, "event", "ui", "", "{}", "fail", "[]", "{}"); err == nil {
		t.Fatal("expected error from fail event")
	}
	rt.close()

	mu.Lock()
	defer mu.Unlock()
	if len(closeErrs) > 0 {
		t.Fatalf("runtime close reported value leaks/errors: %v", closeErrs)
	}
}

func TestJSRuntimeCacheDir(t *testing.T) {
	prevDisable := jsDisableBuildCache
	jsDisableBuildCache = true
	t.Cleanup(func() { jsDisableBuildCache = prevDisable })

	base := t.TempDir()
	pluginCacheDir := filepath.Join(base, ".compiled", "cache-plugin")
	sharedCacheDir := jsCacheDir(pluginCacheDir)
	t.Cleanup(func() { qnggcache.Evict(sharedCacheDir) })

	v := &version{
		man: &Manifest{
			ID:      "cache-plugin",
			Version: "0.1.0",
			API:     APIVersion,
			Entry:   "main.js",
			Blocks:  []BlockDecl{{ID: "ui", Title: "UI", Slots: []string{"tab"}}},
		},
		src: map[string]string{
			"main.js": `export default { activate(m) { m.blocks.register("ui", { state: {}, render: (_, ui) => ui.text("cached") }); } };`,
		},
		order: []string{"main.js"},
	}

	b := newBudget(context.Background(), 5*time.Second, 10*time.Second)
	defer b.release()

	for i := range 2 {
		rt, err := startJSRuntime(b, v, testLimits, pluginCacheDir, false, func(context.Context, string, []byte, string) ([]byte, error) {
			return []byte(`{}`), nil
		})
		if err != nil {
			t.Fatalf("run %d startJSRuntime: %v", i, err)
		}
		if _, err := rt.invoke(b, "activate"); err != nil {
			rt.close()
			t.Fatalf("run %d activate: %v", i, err)
		}
		rt.close()
	}

	entries, err := os.ReadDir(sharedCacheDir)
	if err != nil {
		t.Fatalf("expected shared qngg cache dir %s: %v", sharedCacheDir, err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected cached compiled artifacts in %s", sharedCacheDir)
	}
}

func TestTypeScriptPlugin(t *testing.T) {
	t.Parallel()
	// Manifest accepts .ts entries and refuses .d.ts entries.
	if _, err := ParseManifest([]byte("id = \"ts-ok\"\nversion = \"0.1.0\"\npublisher = \"tester\"\napi = 2\nentry = \"main.ts\"\n")); err != nil {
		t.Fatalf("ParseManifest(.ts): %v", err)
	}
	if _, err := ParseManifest([]byte("id = \"ts-bad\"\nversion = \"0.1.0\"\npublisher = \"tester\"\napi = 2\nentry = \"types.d.ts\"\n")); err == nil {
		t.Fatal("ParseManifest(.d.ts) should fail")
	}

	r := newRig(t, testLimits, nil)
	tsManifest := `id = "ts-demo"
version = "0.1.0"
publisher = "tester"
api = 2
entry = "main.ts"

[[contributes.block]]
id = "ui"
title = "TS Demo"
slots = ["tab"]
`
	r.write("ts-demo", map[string]string{
		ManifestName: tsManifest,
		// Ambient declaration file must be ignored by the module loader.
		"types.d.ts": `declare interface AmbientOnly { secret: string; }`,
		"lib/math.ts": `
export enum Op { Add = "add" }
export interface Pair { a: number; b: number; }
export function sum(p: Pair): number { return p.a + p.b; }
`,
		"lib/greet.ts": `
export function greet(who: string): string { return "hello " + who; }
`,
		"lib/tag.ts": `
export const TAG: string = "ts-v7";
`,
		"main.ts": `
import { sum, Op } from "./lib/math.ts";
import type { Pair } from "./lib/math.ts";
import { greet } from "./lib/greet.js";
import { TAG } from "./lib/tag";

interface State {
  count: number;
  label: string;
}

export default {
  activate(mako: any): void {
    mako.blocks.register("ui", {
      state: { count: 0, label: "" } as State,
      load(s: State): void {
        const pair: Pair = { a: 2, b: 3 };
        s.count = sum(pair);
        s.label = greet(TAG) + ":" + Op.Add;
      },
      on: {
        bump(s: State): void {
          s.count += 10;
        },
      },
      render(s: State, ui: any) {
        return ui.column([
          ui.text(s.label + "=" + s.count),
          ui.button("Bump", { onTap: ["bump"] }),
        ]);
      },
    });
  },
};`,
	})

	w := r.watch("plugin:ts-demo/ui")
	tree := w.until("ts plugin rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "hello ts-v7:add=5")
	})
	btn := find(tree, "Bump")
	if btn == nil {
		t.Fatalf("Bump button not found in %v", texts(tree))
	}
	if _, err := r.m.Event(context.Background(), &protocol.BlockEvent{
		Block: "plugin:ts-demo/ui",
		Node:  btn.GetId(),
		Kind:  "tap",
	}); err != nil {
		t.Fatalf("Event(bump): %v", err)
	}
	w.until("ts plugin updated", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "hello ts-v7:add=15")
	})

	// Invalid TypeScript syntax is rejected cleanly.
	r.write("ts-syntax-err", map[string]string{
		ManifestName: `id = "ts-syntax-err"
version = "0.1.0"
publisher = "tester"
api = 2
entry = "main.ts"
`,
		"main.ts": `export default { activate(: broken) {} }`,
	})
	r.fails("ts-syntax-err", "SyntaxError")
}

func TestCloseRuntimeFencesDetachedLocalDiskWrites(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	m := New(Config{DataDir: dataDir, Limits: testLimits})
	p := newPlugin(m, "fence-demo")
	p.v = &version{
		man: &Manifest{
			ID:          "fence-demo",
			Version:     "0.1.0",
			API:         APIVersion,
			Entry:       "main.js",
			Permissions: []string{"storage"},
		},
	}
	if err := m.grant.update("fence-demo", func(e *grantEntry) {
		e.Granted = []string{"storage"}
	}); err != nil {
		t.Fatal(err)
	}

	gen := p.openRuntimeData()
	req := []byte(`{"key":"k","value":"v1"}`)
	if _, err := p.bridgeForGen(gen, context.Background(), "storage.setItem", req, ""); err != nil {
		t.Fatalf("storage.setItem while active: %v", err)
	}

	// Simulate an in-flight local disk call holding dataMu.RLock: closeRuntime
	// must wait for it to finish before invalidating the generation and returning.
	p.dataMu.RLock()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		p.closeRuntime()
	}()
	select {
	case <-closed:
		t.Fatal("closeRuntime returned while local disk host call was still in flight")
	case <-time.After(30 * time.Millisecond):
	}
	p.dataMu.RUnlock()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("closeRuntime did not return after in-flight local disk call finished")
	}

	// Remove the plugin data dir as TempDir/disown cleanup does, then deliver a
	// late async storage.setItem from the closed generation: it must abort
	// without recreating any files under dataDir/fence-demo.
	pluginData := filepath.Join(dataDir, "fence-demo")
	if err := os.RemoveAll(pluginData); err != nil {
		t.Fatalf("RemoveAll(%s): %v", pluginData, err)
	}
	_, err := p.bridgeForGen(gen, context.Background(), "storage.setItem", []byte(`{"key":"k","value":"stale"}`), "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("late bridgeForGen err = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(pluginData); !os.IsNotExist(statErr) {
		t.Fatalf("late async write recreated %s (stat err=%v)", pluginData, statErr)
	}
}

func TestJSRuntimeAOTTierUpAndLimits(t *testing.T) {
	prevLeak := jsLeakCheck
	prevHook := onJSCloseErr
	var closeErrs []error
	var mu sync.Mutex
	jsLeakCheck = true
	onJSCloseErr = func(err error) {
		mu.Lock()
		closeErrs = append(closeErrs, err)
		mu.Unlock()
	}
	t.Cleanup(func() {
		jsLeakCheck = prevLeak
		onJSCloseErr = prevHook
	})

	base := t.TempDir()
	pluginCacheDir := filepath.Join(base, ".compiled", "aot-plugin")
	sharedCacheDir := jsCacheDir(pluginCacheDir)
	t.Cleanup(func() { qnggcache.Evict(sharedCacheDir) })

	// Hot numeric function (>300 calls triggers Tier 1 + Tier 1.5 speculation)
	// and hot RegExp (>10 matches triggers RegExp Wasm JIT), plus a hot
	// runaway loop and hot runaway recursion to confirm interrupt & stack
	// limits stay enforced inside AOT-compiled code.
	v := &version{
		man: &Manifest{
			ID:      "aot-plugin",
			Version: "0.1.0",
			API:     APIVersion,
			Entry:   "main.js",
			Blocks:  []BlockDecl{{ID: "ui", Title: "UI", Slots: []string{"tab"}}},
		},
		src: map[string]string{
			"main.js": `
function step(x) {
  let acc = 0;
  for (let i = 0; i < 16; i++) acc += (x + i) * 3;
  return acc;
}
function matchCount(n) {
  const re = /^[a-z]+-[0-9]+$/;
  let hits = 0;
  for (let i = 0; i < n; i++) {
    if (re.test("item-" + i)) hits++;
  }
  return hits;
}
function hotSpin(limit) {
  let s = 0;
  for (let i = 0; i < limit; i++) s += i;
  return s;
}
function hotRecurse(n) {
  if (n === 0) return 0;
  return hotRecurse(n - 1) + 1;
}
export default {
  activate(mako) {
    mako.blocks.register("ui", {
      state: { text: "" },
      load(s) {
        let total = 0;
        for (let i = 0; i < 400; i++) total += step(i);
        const hits = matchCount(32);
        s.text = total + ":" + hits;
      },
      on: {
        spin() {
          for (let i = 0; i < 80; i++) hotSpin(10);
          hotSpin(1e12);
        },
        recurse() {
          for (let i = 0; i < 80; i++) hotRecurse(4);
          hotRecurse(1e9);
        },
      },
      render: (s, ui) => ui.text(s.text),
    });
  },
};`,
		},
		order: []string{"main.js"},
	}

	b := newBudget(context.Background(), 5*time.Second, 10*time.Second)
	defer b.release()

	rt, err := startJSRuntime(b, v, testLimits, pluginCacheDir, false, func(context.Context, string, []byte, string) ([]byte, error) {
		return []byte(`{}`), nil
	})
	if err != nil {
		t.Fatalf("startJSRuntime: %v", err)
	}
	if _, err := rt.invoke(b, "activate"); err != nil {
		rt.close()
		t.Fatalf("activate: %v", err)
	}
	if _, err := rt.invoke(b, "load", "ui", "", "{}"); err != nil {
		rt.close()
		t.Fatalf("load: %v", err)
	}
	out, err := rt.invoke(b, "render", "ui", "", "{}")
	if err != nil {
		rt.close()
		t.Fatalf("render: %v", err)
	}
	// sum_{i=0..399} sum_{j=0..15} 3*(i+j) = 3 * (16*399*400/2 + 400*15*16/2) = 3 * (1276800 + 48000) = 3974400
	if !strings.Contains(out, "3974400:32") {
		rt.close()
		t.Fatalf("unexpected AOT render output: %s", out)
	}
	rt.close()

	// Verify HMAC key and authenticated .qcache artifacts were persisted.
	if _, err := os.Stat(filepath.Join(sharedCacheDir, ".hmac-key")); err != nil {
		t.Fatalf("expected persisted HMAC key in %s: %v", sharedCacheDir, err)
	}
	entries, err := os.ReadDir(sharedCacheDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", sharedCacheDir, err)
	}
	hasQCache := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".qcache") {
			hasQCache = true
			break
		}
	}
	if !hasQCache {
		t.Fatalf("expected .qcache artifacts in %s", sharedCacheDir)
	}

	// Confirm AOT-compiled infinite loop still respects CPU budget interruption.
	spinBudget := newBudget(context.Background(), 150*time.Millisecond, 2*time.Second)
	defer spinBudget.release()
	spinRT, err := startJSRuntime(spinBudget, v, testLimits, pluginCacheDir, false, func(context.Context, string, []byte, string) ([]byte, error) {
		return []byte(`{}`), nil
	})
	if err != nil {
		t.Fatalf("startJSRuntime(spin): %v", err)
	}
	if _, err := spinRT.invoke(spinBudget, "activate"); err != nil {
		spinRT.close()
		t.Fatalf("activate(spin): %v", err)
	}
	_, spinErr := spinRT.invoke(spinBudget, "event", "ui", "", "{}", "spin", "[]", "{}")
	spinRT.close()
	if classified := classify(spinBudget, spinErr); classified == nil || !strings.Contains(classified.Error(), "ran longer") {
		t.Fatalf("AOT spin error = %v (classified=%v), want CPU limit", spinErr, classified)
	}

	// Confirm AOT-compiled deep recursion still trips stack limit.
	recBudget := newBudget(context.Background(), 5*time.Second, 10*time.Second)
	defer recBudget.release()
	recRT, err := startJSRuntime(recBudget, v, testLimits, pluginCacheDir, false, func(context.Context, string, []byte, string) ([]byte, error) {
		return []byte(`{}`), nil
	})
	if err != nil {
		t.Fatalf("startJSRuntime(recurse): %v", err)
	}
	if _, err := recRT.invoke(recBudget, "activate"); err != nil {
		recRT.close()
		t.Fatalf("activate(recurse): %v", err)
	}
	_, recErr := recRT.invoke(recBudget, "event", "ui", "", "{}", "recurse", "[]", "{}")
	recRT.close()
	if classified := classify(recBudget, recErr); classified == nil || !strings.Contains(classified.Error(), "went deeper") {
		t.Fatalf("AOT recurse error = %v (classified=%v), want stack limit", recErr, classified)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(closeErrs) > 0 {
		t.Fatalf("AOT runtime close reported value leaks/errors: %v", closeErrs)
	}
}
