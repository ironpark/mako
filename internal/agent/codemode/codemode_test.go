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
	res := r.Run(context.Background(), RunRequest{
		Code:  `while (true) {}`,
		Specs: sampleSpecs(),
		Self:  testSelf(),
	})
	if res.OK || res.Error == nil {
		t.Fatal("expected infinite loop to fail")
	}
	if res.Error.Kind != ErrCPUBudget {
		t.Fatalf("Error.Kind = %q, want %q (msg=%q)", res.Error.Kind, ErrCPUBudget, res.Error.Message)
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

	r := NewRunner(Config{
		CacheDir:           f.TempDir(),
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
