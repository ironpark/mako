package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/sys/qnggcache"
	"github.com/ironpark/qngg/typescript"
)

type testListArgs struct {
	Filter string `json:"filter,omitempty" jsonschema:"Optional substring filter"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Max items to return"`
}

type testItem struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Tags  []string `json:"tags,omitempty"`
}

type testListResult struct {
	Items []testItem `json:"items"`
}

type testEchoArgs struct {
	Text  string `json:"text" jsonschema:"Text to echo"`
	Delay int    `json:"delay_ms,omitempty" jsonschema:"Artificial host delay in milliseconds"`
}

type testEchoResult struct {
	Echo string `json:"echo"`
}

type testScreenshotArgs struct {
	FullPage bool `json:"full_page,omitempty" jsonschema:"Capture full scrollable page"`
}

func sampleSpecs() []MethodSpec {
	return []MethodSpec{
		{
			Namespace:  "agents",
			Method:     "list",
			ToolName:   "list_agents",
			Summary:    "List agents in the current project",
			ReadOnly:   true,
			ArgsType:   reflect.TypeOf(testListArgs{}),
			ResultType: reflect.TypeOf(testListResult{}),
		},
		{
			Namespace:  "util",
			Method:     "echo",
			ToolName:   "util_echo",
			Summary:    "Echo text with optional host delay",
			ReadOnly:   true,
			ArgsType:   reflect.TypeOf(testEchoArgs{}),
			ResultType: reflect.TypeOf(testEchoResult{}),
		},
		{
			Namespace:  "browser",
			Method:     "screenshot",
			ToolName:   "browser_screenshot",
			Summary:    "Capture a PNG screenshot of the browser tab",
			ReadOnly:   true,
			ArgsType:   reflect.TypeOf(testScreenshotArgs{}),
			ResultType: reflect.TypeOf(ImageHandle{}),
		},
	}
}

func testSelf() SelfInfo {
	return SelfInfo{
		SessionID:  "sess-1",
		ProjectID:  "proj-1",
		ProjectDir: "/tmp/project",
		AgentID:    "claude",
		Profile:    "default",
		Sandboxed:  false,
	}
}

func newTestRunner(t *testing.T, cfg Config) *Runner {
	t.Helper()
	if cfg.CacheDir == "" {
		cfg.CacheDir = t.TempDir()
		t.Cleanup(func() { qnggcache.Evict(cfg.CacheDir) })
	}
	return NewRunner(cfg)
}

func TestRunnerTypeScriptAndPromiseAll(t *testing.T) {
	r := newTestRunner(t, Config{})
	var maxConcurrent atomic.Int32
	var inFlight atomic.Int32

	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		switch op {
		case "util.echo":
			cur := inFlight.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			var args testEchoArgs
			if err := json.Unmarshal(raw, &args); err != nil {
				return CallResult{}, err
			}
			if args.Delay > 0 {
				select {
				case <-time.After(time.Duration(args.Delay) * time.Millisecond):
				case <-ctx.Done():
					return CallResult{}, ctx.Err()
				}
			}
			return CallResult{JSON: testEchoResult{Echo: strings.ToUpper(args.Text)}}, nil
		default:
			return CallResult{}, fmt.Errorf("unexpected op %s", op)
		}
	})

	// Uses TypeScript type annotations, interface, top-level await, console.log, and Promise.all.
	code := `
		interface Summary {
			session: string;
			results: string[];
			sandboxed: boolean;
		}
		const inputs: string[] = ["alpha", "beta", "gamma", "delta"];
		console.log("starting", inputs.length);
		mako.log("self", mako.self.session_id);
		const replies = await Promise.all(
			inputs.map((t: string) => mako.util.echo({ text: t, delay_ms: 40 }))
		);
		const out: Summary = {
			session: mako.self.session_id,
			results: replies.map((r: { echo: string }) => r.echo),
			sandboxed: mako.self.sandboxed,
		};
		return out;
	`
	res := r.Run(context.Background(), RunRequest{
		SessionKey: "s1",
		Code:       code,
		Specs:      sampleSpecs(),
		Self:       testSelf(),
		Host:       host,
	})
	if !res.OK || res.Error != nil {
		t.Fatalf("unexpected failure: %+v", res.Error)
	}
	if res.HostCalls != 4 {
		t.Fatalf("HostCalls = %d, want 4", res.HostCalls)
	}
	if maxConcurrent.Load() < 2 {
		t.Fatalf("expected Promise.all parallelism (>=2), got maxConcurrent=%d", maxConcurrent.Load())
	}
	if len(res.Logs) != 2 || res.Logs[0] != "starting 4" || res.Logs[1] != "self sess-1" {
		t.Fatalf("unexpected logs: %#v", res.Logs)
	}
	var got struct {
		Session   string   `json:"session"`
		Results   []string `json:"results"`
		Sandboxed bool     `json:"sandboxed"`
	}
	if err := json.Unmarshal(res.Value, &got); err != nil {
		t.Fatalf("unmarshal result: %v (raw=%s)", err, string(res.Value))
	}
	if got.Session != "sess-1" || got.Sandboxed || strings.Join(got.Results, ",") != "ALPHA,BETA,GAMMA,DELTA" {
		t.Fatalf("unexpected value: %+v", got)
	}
}

func TestRunnerFrozenSandboxAndNoTimers(t *testing.T) {
	r := newTestRunner(t, Config{})
	code := `
		const checks = {
			hasSetTimeout: typeof setTimeout !== "undefined",
			hasSetInterval: typeof setInterval !== "undefined",
			hasOS: typeof os !== "undefined",
			hasStd: typeof std !== "undefined",
			hasRawBridge: typeof globalThis.__makoCall !== "undefined",
			makoFrozen: Object.isFrozen(mako),
			selfFrozen: Object.isFrozen(mako.self),
			nsFrozen: Object.isFrozen(mako.agents),
			mutateMakoFailed: false,
			mutateSelfFailed: false,
		};
		try {
			(mako as any).hacked = 1;
		} catch {
			checks.mutateMakoFailed = true;
		}
		try {
			(mako.self as any).sandboxed = true;
		} catch {
			checks.mutateSelfFailed = true;
		}
		return checks;
	`
	res := r.Run(context.Background(), RunRequest{
		Code:  code,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  HostFunc(func(context.Context, string, json.RawMessage) (CallResult, error) { return CallResult{}, nil }),
	})
	if !res.OK {
		t.Fatalf("script failed: %+v", res.Error)
	}
	var got map[string]bool
	if err := json.Unmarshal(res.Value, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, k := range []string{"hasSetTimeout", "hasSetInterval", "hasOS", "hasStd", "hasRawBridge"} {
		if got[k] {
			t.Fatalf("sandbox leak: %s = true", k)
		}
	}
	for _, k := range []string{"makoFrozen", "selfFrozen", "nsFrozen", "mutateMakoFailed", "mutateSelfFailed"} {
		if !got[k] {
			t.Fatalf("freeze invariant failed: %s = false", k)
		}
	}
}

func TestRunnerCPUBudgetInfiniteLoop(t *testing.T) {
	r := newTestRunner(t, Config{
		CPUBudget:          150 * time.Millisecond,
		DefaultWallTimeout: 5 * time.Second,
	})
	for _, code := range []string{
		`while (true) {}`,
		`Array.prototype.join.call({length: 2 ** 53 - 1}, "")`, // within one built-in
	} {
		res := r.Run(context.Background(), RunRequest{
			Code:  code,
			Specs: sampleSpecs(),
			Self:  testSelf(),
		})
		if res.OK || res.Error == nil {
			t.Fatalf("%s: expected it to fail", code)
		}
		if res.Error.Kind != ErrCPUBudget {
			t.Fatalf("%s: Error.Kind = %q, want %q (msg=%q)", code, res.Error.Kind, ErrCPUBudget, res.Error.Message)
		}
	}
}

func TestRunnerWallTimeoutWithIdleHostCallDoesNotTripCPU(t *testing.T) {
	// CPU budget is 150ms, but host call sleeps 350ms while wall timeout is 2s:
	// must SUCCEED because idle wait pauses CPU accounting.
	r := newTestRunner(t, Config{
		CPUBudget:          150 * time.Millisecond,
		DefaultWallTimeout: 2 * time.Second,
	})
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		select {
		case <-time.After(350 * time.Millisecond):
			return CallResult{JSON: testEchoResult{Echo: "DONE"}}, nil
		case <-ctx.Done():
			return CallResult{}, ctx.Err()
		}
	})
	res := r.Run(context.Background(), RunRequest{
		Code:  `return await mako.util.echo({ text: "ok" });`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  host,
	})
	if !res.OK {
		t.Fatalf("expected slow host call to succeed within wall budget, got: %+v", res.Error)
	}

	// Now with a wall timeout shorter than the host call: must fail with wall_timeout.
	r2 := newTestRunner(t, Config{
		CPUBudget:          2 * time.Second,
		DefaultWallTimeout: 120 * time.Millisecond,
	})
	res2 := r2.Run(context.Background(), RunRequest{
		Code:  `return await mako.util.echo({ text: "slow" });`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  host,
	})
	if res2.OK || res2.Error == nil || res2.Error.Kind != ErrWallTimeout {
		t.Fatalf("expected wall_timeout, got ok=%v err=%+v", res2.OK, res2.Error)
	}
}

func TestRunnerMemoryLimit(t *testing.T) {
	r := newTestRunner(t, Config{
		MemoryLimit: 8 << 20, // 8 MiB
		CPUBudget:   3 * time.Second,
	})
	res := r.Run(context.Background(), RunRequest{
		Code: `
			const chunks: string[] = [];
			for (let i = 0; i < 10000; i++) {
				chunks.push("x".repeat(65536));
			}
			return chunks.length;
		`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
	})
	if res.OK || res.Error == nil {
		t.Fatal("expected OOM allocation to fail")
	}
	if res.Error.Kind != ErrMemoryLimit {
		t.Fatalf("Error.Kind = %q, want %q (msg=%q)", res.Error.Kind, ErrMemoryLimit, res.Error.Message)
	}
}

func TestRunnerHostCallLimit(t *testing.T) {
	r := newTestRunner(t, Config{
		MaxHostCalls: 3,
	})
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		return CallResult{JSON: testEchoResult{Echo: "ok"}}, nil
	})
	res := r.Run(context.Background(), RunRequest{
		Code: `
			for (let i = 0; i < 5; i++) {
				await mako.util.echo({ text: String(i) });
			}
			return true;
		`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  host,
	})
	if res.OK || res.Error == nil {
		t.Fatal("expected host call cap failure")
	}
	if res.Error.Kind != ErrHostCallLimit {
		t.Fatalf("Error.Kind = %q, want %q (msg=%q)", res.Error.Kind, ErrHostCallLimit, res.Error.Message)
	}
	if res.HostCalls != 3 {
		t.Fatalf("HostCalls = %d, want 3", res.HostCalls)
	}
}

func TestRunnerCancelMidPromiseAllNoGoroutineLeak(t *testing.T) {
	r := newTestRunner(t, Config{})
	started := make(chan struct{}, 8)
	var hostDone atomic.Int32

	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		hostDone.Add(1)
		return CallResult{}, ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan RunResult, 1)
	go func() {
		done <- r.Run(ctx, RunRequest{
			SessionKey: "cancel-test",
			Code: `
				await Promise.all([
					mako.util.echo({ text: "a" }),
					mako.util.echo({ text: "b" }),
					mako.util.echo({ text: "c" }),
				]);
			`,
			Specs: sampleSpecs(),
			Self:  testSelf(),
			Host:  host,
		})
	}()

	for range 3 {
		<-started
	}
	cancel()

	res := <-done
	if res.OK || res.Error == nil || res.Error.Kind != ErrCancelled {
		t.Fatalf("expected cancelled error, got ok=%v err=%+v", res.OK, res.Error)
	}
	// Because Run awaits hostWG.Wait() before returning, all 3 host goroutines MUST be done.
	if got := hostDone.Load(); got != 3 {
		t.Fatalf("host goroutines completed = %d, want 3 (Run returned before host goroutines exited!)", got)
	}
	runtime.GC()
}

func TestRunnerPerSessionConcurrencyCap(t *testing.T) {
	r := newTestRunner(t, Config{
		MaxConcurrentScriptsPerSession: 1,
	})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return CallResult{JSON: testEchoResult{Echo: "ok"}}, nil
		case <-ctx.Done():
			return CallResult{}, ctx.Err()
		}
	})

	var wg sync.WaitGroup
	wg.Add(1)
	var res1 RunResult
	go func() {
		defer wg.Done()
		res1 = r.Run(context.Background(), RunRequest{
			SessionKey: "sess-cap",
			Code:       `return await mako.util.echo({ text: "first" });`,
			Specs:      sampleSpecs(),
			Self:       testSelf(),
			Host:       host,
		})
	}()

	<-entered
	res2 := r.Run(context.Background(), RunRequest{
		SessionKey: "sess-cap",
		Code:       `return 1;`,
		Specs:      sampleSpecs(),
		Self:       testSelf(),
		Host:       host,
	})
	close(release)
	wg.Wait()

	if !res1.OK {
		t.Fatalf("first run should succeed, got: %+v", res1.Error)
	}
	if res2.OK || res2.Error == nil || res2.Error.Kind != ErrRateLimitedKind {
		t.Fatalf("second concurrent run should be rate_limited, got ok=%v err=%+v", res2.OK, res2.Error)
	}
}

func TestRunnerImageHandlePromotionAndCaps(t *testing.T) {
	r := newTestRunner(t, Config{
		MaxImages:     2,
		MaxImageBytes: 1024,
	})
	png1 := []byte("\x89PNG\r\n\x1a\nfirst-image")
	png2 := []byte("\x89PNG\r\n\x1a\nsecond-image")
	png3 := []byte("\x89PNG\r\n\x1a\nthird-dropped")
	callN := 0

	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		callN++
		switch callN {
		case 1:
			return CallResult{JSON: map[string]any{"url": "https://a.test"}, Images: []ImageAttachment{{MIMEType: "image/png", Data: png1}}}, nil
		case 2:
			return CallResult{Images: []ImageAttachment{{MIMEType: "image/png", Data: png2}}}, nil
		default:
			return CallResult{Images: []ImageAttachment{{MIMEType: "image/png", Data: png3}}}, nil
		}
	})

	res := r.Run(context.Background(), RunRequest{
		Code: `
			const a = await mako.browser.screenshot({});
			const b = await mako.browser.screenshot({});
			const c = await mako.browser.screenshot({});
			mako.attachImage(b);
			return { first: a, dup: b, third: c };
		`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  host,
	})
	if !res.OK {
		t.Fatalf("unexpected error: %+v", res.Error)
	}
	if len(res.Images) != 2 {
		t.Fatalf("len(Images) = %d, want 2 (deduplicated)", len(res.Images))
	}
	if res.ImagesDropped != 1 {
		t.Fatalf("ImagesDropped = %d, want 1", res.ImagesDropped)
	}
	// b was explicitly attached first, a was discovered in the return value.
	if string(res.Images[0].Data) != string(png2) || string(res.Images[1].Data) != string(png1) {
		t.Fatalf("unexpected promoted image bytes: %q, %q", string(res.Images[0].Data), string(res.Images[1].Data))
	}
}

func TestRunnerReturnAndLogTruncation(t *testing.T) {
	r := newTestRunner(t, Config{
		MaxReturnBytes: 256,
		MaxLogLines:    3,
		MaxLogBytes:    64,
	})
	res := r.Run(context.Background(), RunRequest{
		Code: `
			for (let i = 0; i < 10; i++) {
				console.log("line-" + i);
			}
			return { big: "a".repeat(2000) };
		`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
	})
	if !res.OK {
		t.Fatalf("unexpected error: %+v", res.Error)
	}
	if !res.LogsTruncated || len(res.Logs) != 3 {
		t.Fatalf("expected 3 truncated logs, got len=%d trunc=%v", len(res.Logs), res.LogsTruncated)
	}
	if !res.ValueTruncated {
		t.Fatal("expected ValueTruncated=true")
	}
	if !json.Valid(res.Value) {
		t.Fatalf("truncated Value must still be valid JSON, got %q", string(res.Value))
	}
}

func TestRenderAPIParsesAsTypeScriptAndFilters(t *testing.T) {
	specs := sampleSpecs()
	self := testSelf()

	for _, detail := range []string{"overview", "full"} {
		res := RenderAPI(specs, self, SearchOptions{Detail: detail})
		if res.MethodCount != 3 || res.TotalMethods != 3 {
			t.Fatalf("detail=%s counts=%d/%d, want 3/3", detail, res.MethodCount, res.TotalMethods)
		}
		if _, err := typescript.Transpile("mako.ts", res.Declarations); err != nil {
			t.Fatalf("detail=%s generated invalid TypeScript: %v\n%s", detail, err, res.Declarations)
		}
	}

	// Namespace filter
	nsRes := RenderAPI(specs, self, SearchOptions{Namespace: "browser", Detail: "full"})
	if nsRes.MethodCount != 1 {
		t.Fatalf("browser filter MethodCount = %d, want 1", nsRes.MethodCount)
	}
	if strings.Contains(nsRes.Declarations, "namespace agents") {
		t.Fatalf("browser filter leaked agents namespace:\n%s", nsRes.Declarations)
	}
	if !strings.Contains(nsRes.Declarations, "function screenshot") {
		t.Fatalf("browser filter missing screenshot:\n%s", nsRes.Declarations)
	}

	// Query filter
	qRes := RenderAPI(specs, self, SearchOptions{Query: "screenshot", Detail: "overview"})
	if qRes.MethodCount != 1 || !strings.Contains(qRes.Declarations, "screenshot") {
		t.Fatalf("query filter failed: %+v", qRes)
	}
}

func TestRunnerSleepAndWaitForPipeline(t *testing.T) {
	r := newTestRunner(t, Config{
		CPUBudget:          500 * time.Millisecond,
		DefaultWallTimeout: 5 * time.Second,
	})
	var calls atomic.Int32
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		n := calls.Add(1)
		return CallResult{JSON: map[string]any{
			"attempt": n,
			"ready":   n >= 3,
		}}, nil
	})
	res := r.Run(context.Background(), RunRequest{
		Code: `
			await mako.sleep(20);
			const ready = await mako.waitFor(async () => {
				const st = await mako.util.echo({ text: "poll" });
				return st.ready ? st : null;
			}, { timeoutMs: 2000, intervalMs: 50 });
			return { ready, hasSetTimeout: typeof setTimeout !== "undefined" };
		`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  host,
	})
	if !res.OK {
		t.Fatalf("expected waitFor pipeline to succeed, got err=%+v", res.Error)
	}
	var out struct {
		Ready struct {
			Attempt int  `json:"attempt"`
			Ready   bool `json:"ready"`
		} `json:"ready"`
		HasSetTimeout bool `json:"hasSetTimeout"`
	}
	if err := json.Unmarshal(res.Value, &out); err != nil {
		t.Fatalf("unmarshal result: %v (%s)", err, string(res.Value))
	}
	if !out.Ready.Ready || out.Ready.Attempt != 3 {
		t.Fatalf("unexpected waitFor output: %+v", out)
	}
	if out.HasSetTimeout {
		t.Fatal("globalThis.setTimeout must remain stripped")
	}

	// Verify waitFor times out cleanly when predicate never becomes truthy.
	timeoutRes := r.Run(context.Background(), RunRequest{
		Code: `
			return await mako.waitFor(() => false, { timeoutMs: 120, intervalMs: 50 });
		`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
	})
	if timeoutRes.OK || timeoutRes.Error == nil || !strings.Contains(timeoutRes.Error.Message, "timed out") {
		t.Fatalf("expected waitFor timeout error, got ok=%v err=%+v", timeoutRes.OK, timeoutRes.Error)
	}

	// Verify sleep obeys script wall-clock timeout and cancellation cleanly.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	sleepCancel := r.Run(cancelCtx, RunRequest{
		Code:  `await mako.sleep(5000); return "never";`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
	})
	if sleepCancel.OK || sleepCancel.Error == nil {
		t.Fatalf("expected canceled sleep to fail, got ok=%v err=%+v", sleepCancel.OK, sleepCancel.Error)
	}

	// Verify RenderAPI surfaces sleep, waitFor, retry, map, and args in both overview and full DTS.
	for _, detail := range []string{"overview", "full"} {
		api := RenderAPI(sampleSpecs(), testSelf(), SearchOptions{Detail: detail})
		for _, want := range []string{"const args:", "function sleep(", "function waitFor<T>(", "function retry<T>(", "function map<T, R>("} {
			if !strings.Contains(api.Declarations, want) {
				t.Fatalf("detail=%s missing %q in declarations:\n%s", detail, want, api.Declarations)
			}
		}
	}

	// Multi-namespace comma-separated filter returns exact union of requested namespaces.
	multi := RenderAPI(sampleSpecs(), testSelf(), SearchOptions{Namespace: "browser, agents", Detail: "full"})
	if multi.MethodCount != 2 {
		t.Fatalf("multi-namespace MethodCount = %d, want 2", multi.MethodCount)
	}
	if !strings.Contains(multi.Declarations, "namespace browser") || !strings.Contains(multi.Declarations, "namespace agents") {
		t.Fatalf("multi-namespace missing expected namespaces:\n%s", multi.Declarations)
	}
	if strings.Contains(multi.Declarations, "namespace util") {
		t.Fatalf("multi-namespace leaked unrequested util namespace:\n%s", multi.Declarations)
	}
}

func TestRunnerRetryMapArgsComplexScriptAndSafeSerialization(t *testing.T) {
	r := newTestRunner(t, Config{
		CPUBudget:          500 * time.Millisecond,
		DefaultWallTimeout: 5 * time.Second,
	})
	var (
		flakyCalls atomic.Int32
		inFlight   atomic.Int32
		maxConc    atomic.Int32
	)
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		var args testEchoArgs
		_ = json.Unmarshal(raw, &args)
		if args.Text == "flaky" {
			n := flakyCalls.Add(1)
			if n < 3 {
				return CallResult{}, fmt.Errorf("transient failure %d", n)
			}
			return CallResult{JSON: testEchoResult{Echo: "recovered"}}, nil
		}
		cur := inFlight.Add(1)
		for {
			prev := maxConc.Load()
			if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		time.Sleep(15 * time.Millisecond)
		return CallResult{JSON: testEchoResult{Echo: strings.ToUpper(args.Text)}}, nil
	})

	code := `
		class Pipeline {
			private prefix: string;
			constructor(prefix: string) { this.prefix = prefix; }
			async run(items: string[]): Promise<string[]> {
				return await mako.map(items, async (item, i) => {
					const r = await mako.util.echo({ text: this.prefix + ":" + item + ":" + i });
					return r.echo;
				}, { concurrency: 2 });
			}
		}
		async function withRetry(): Promise<string> {
			const res = await mako.retry(async () => {
				return await mako.util.echo({ text: "flaky" });
			}, { attempts: 3, delayMs: 10, backoff: 1 });
			return res.echo;
		}
		const pipe = new Pipeline(String(mako.args.prefix));
		const mapped = await pipe.run(["a", "b", "c", "d", "e"]);
		const retried = await withRetry();
		const shared = { tag: "ok" };
		const cyc: Record<string, unknown> = { name: "root" };
		cyc.self = cyc;
		return {
			mapped,
			retried,
			setVal: new Set(["x", "y"]),
			mapVal: new Map([["k1", 1], ["k2", 2]]),
			errVal: new Error("soft"),
			bigVal: 9007199254740993n,
			diamond: [shared, shared],
			cyc,
		};
	`
	res := r.Run(context.Background(), RunRequest{
		Code:     code,
		Filename: "pipeline.ts",
		Args:     map[string]any{"prefix": "p"},
		Specs:    sampleSpecs(),
		Self:     testSelf(),
		Host:     host,
	})
	if !res.OK {
		t.Fatalf("complex pipeline failed: %+v", res.Error)
	}
	if got := maxConc.Load(); got > 2 {
		t.Fatalf("mako.map concurrency exceeded limit 2: max=%d", got)
	}
	var out struct {
		Mapped  []string               `json:"mapped"`
		Retried string                 `json:"retried"`
		SetVal  []string               `json:"setVal"`
		MapVal  map[string]int         `json:"mapVal"`
		ErrVal  map[string]string      `json:"errVal"`
		BigVal  string                 `json:"bigVal"`
		Diamond []map[string]string    `json:"diamond"`
		Cyc     map[string]interface{} `json:"cyc"`
	}
	if err := json.Unmarshal(res.Value, &out); err != nil {
		t.Fatalf("unmarshal safe serialized value: %v (%s)", err, string(res.Value))
	}
	if len(out.Mapped) != 5 || out.Mapped[0] != "P:A:0" || out.Mapped[4] != "P:E:4" {
		t.Fatalf("unexpected mapped order/values: %v", out.Mapped)
	}
	if out.Retried != "recovered" {
		t.Fatalf("retried = %q, want recovered", out.Retried)
	}
	if len(out.SetVal) != 2 || out.SetVal[0] != "x" || out.MapVal["k2"] != 2 {
		t.Fatalf("Set/Map serialization mismatch: set=%v map=%v", out.SetVal, out.MapVal)
	}
	if out.ErrVal["name"] != "Error" || out.ErrVal["message"] != "soft" {
		t.Fatalf("Error serialization mismatch: %v", out.ErrVal)
	}
	if out.BigVal != "9007199254740993" {
		t.Fatalf("BigInt serialization mismatch: %q", out.BigVal)
	}
	if len(out.Diamond) != 2 || out.Diamond[0]["tag"] != "ok" || out.Diamond[1]["tag"] != "ok" {
		t.Fatalf("diamond shared ref must not be marked circular: %v", out.Diamond)
	}
	if out.Cyc["self"] != "[Circular]" {
		t.Fatalf("circular ref = %v, want [Circular]", out.Cyc["self"])
	}

	// Verify 1:1 line number preservation on syntax errors and custom filename in runtime stack traces.
	synRes := r.Run(context.Background(), RunRequest{
		Code:     "const a = 1;\nconst b = 2;\nconst c = (;",
		Filename: "custom/check.ts",
		Specs:    sampleSpecs(),
		Self:     testSelf(),
	})
	if synRes.OK || synRes.Error == nil || synRes.Error.Kind != ErrSyntax {
		t.Fatalf("expected syntax error, got %+v", synRes)
	}
	if !strings.Contains(synRes.Error.Message, "custom/check.ts:3:") {
		t.Fatalf("expected syntax error to cite custom/check.ts:3:, got:\n%s", synRes.Error.Message)
	}

	errRes := r.Run(context.Background(), RunRequest{
		Code:     "const a = 1;\nconst b = 2;\nthrow new Error(\"line3\");",
		Filename: "custom/check.ts",
		Specs:    sampleSpecs(),
		Self:     testSelf(),
	})
	if errRes.OK || errRes.Error == nil || !strings.Contains(errRes.Error.Stack, "custom/check.ts:") {
		t.Fatalf("expected runtime stack trace to cite custom/check.ts, got %+v", errRes)
	}
}

func TestRunnerPermissionDeniedFromHost(t *testing.T) {
	r := newTestRunner(t, Config{})
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		return CallResult{}, fmt.Errorf("%w: sandboxed session cannot call %s", ErrPermissionDenied, op)
	})
	res := r.Run(context.Background(), RunRequest{
		Code:  `return await mako.browser.screenshot({});`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
		Host:  host,
	})
	if res.OK || res.Error == nil || res.Error.Kind != ErrPermissionDeniedKind {
		t.Fatalf("expected permission_denied, got ok=%v err=%+v", res.OK, res.Error)
	}
}

func TestRenderAPIPropertyValidTypeScript(t *testing.T) {
	specs := sampleSpecs()
	self := testSelf()

	homun.Check(t, func(t *homun.T) {
		nsChoices := []string{"", "agents", "util", "browser", "nonexistent"}
		detailChoices := []string{"", "overview", "full", "invalid"}
		ns := nsChoices[t.Draw("ns_idx", gen.IntRange(0, len(nsChoices)-1))]
		query := t.Draw("query", gen.StringAlphaNum(0, 16))
		detail := detailChoices[t.Draw("detail_idx", gen.IntRange(0, len(detailChoices)-1))]

		res := RenderAPI(specs, self, SearchOptions{
			Namespace: ns,
			Query:     query,
			Detail:    detail,
		})
		if res.MethodCount > res.TotalMethods {
			t.Fatalf("MethodCount %d > TotalMethods %d", res.MethodCount, res.TotalMethods)
		}
		if _, err := typescript.Transpile("mako.ts", res.Declarations); err != nil {
			t.Fatalf("invalid TS for ns=%q query=%q detail=%q: %v\n%s", ns, query, detail, err, res.Declarations)
		}
	})
}

func FuzzCodeModeRunner(f *testing.F) {
	f.Add(`return 1 + 2;`)
	f.Add(`const x: number = 42; return { x };`)
	f.Add(`throw new Error("boom");`)
	f.Add(`const a = (;`)
	f.Add(`return mako.self.session_id;`)
	f.Add(`return await mako.util.echo({ text: "hi" });`)

	cacheDir := f.TempDir()
	f.Cleanup(func() { qnggcache.Evict(cacheDir) })
	r := NewRunner(Config{
		CacheDir:           cacheDir,
		MemoryLimit:        16 << 20,
		CPUBudget:          100 * time.Millisecond,
		DefaultWallTimeout: 300 * time.Millisecond,
		MaxHostCalls:       4,
	})
	specs := sampleSpecs()
	self := testSelf()
	host := HostFunc(func(ctx context.Context, op string, raw json.RawMessage) (CallResult, error) {
		return CallResult{JSON: map[string]any{"op": op}}, nil
	})

	f.Fuzz(func(t *testing.T, code string) {
		res := r.Run(context.Background(), RunRequest{
			Code:  code,
			Specs: specs,
			Self:  self,
			Host:  host,
		})
		if res.OK && res.Error != nil {
			t.Fatalf("contradictory result: OK=true with Error=%+v", res.Error)
		}
		if !res.OK && res.Error == nil {
			t.Fatal("contradictory result: OK=false with Error=nil")
		}
		if len(res.Value) > 0 && !json.Valid(res.Value) {
			t.Fatalf("invalid JSON returned in Value: %q", string(res.Value))
		}
	})
}
