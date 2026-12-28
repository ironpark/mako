package metaprompt

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/sys/qnggcache"
	"github.com/ironpark/qngg/aot"
)

type barrierHost struct {
	fakeHost
	ready       atomic.Int32
	barrier     chan struct{}
	once        sync.Once
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (h *barrierHost) Agents(context.Context, string, bool) (AgentCatalog, error) {
	return AgentCatalog{NodeID: "node-1"}, nil
}

func (h *barrierHost) Ask(ctx context.Context, req AskRequest) (AskResult, error) {
	cur := h.inFlight.Add(1)
	defer h.inFlight.Add(-1)
	for {
		prev := h.maxInFlight.Load()
		if cur <= prev || h.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if h.ready.Add(1) == 2 {
		h.once.Do(func() { close(h.barrier) })
	}
	select {
	case <-h.barrier:
	case <-ctx.Done():
		return AskResult{}, ctx.Err()
	}
	return AskResult{Output: "ans:" + req.Prompt, Format: "text"}, nil
}

func TestMetaPromptAsyncConcurrentHostCalls(t *testing.T) {
	t.Parallel()
	src := "```js\nconst [a, b] = await Promise.all([mako.ask('one'), mako.ask('two')]);\nreturn a + '|' + b;\n```\n"
	m, err := Parse("parallel", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := &barrierHost{barrier: make(chan struct{})}
	got, err := m.FillWith(context.Background(), nil, nil, h)
	if err != nil {
		t.Fatalf("FillWith: %v", err)
	}
	if got != "ans:one|ans:two" {
		t.Fatalf("got %q, want %q", got, "ans:one|ans:two")
	}
	if maxIn := h.maxInFlight.Load(); maxIn < 2 {
		t.Fatalf("max in-flight Ask calls = %d, want >= 2", maxIn)
	}
}

func TestMetaPromptNoValueLeaks(t *testing.T) {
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

	src := `---
args:
  - name: n
    type: integer
---
` + "```js run\n" +
		"mako.status('start');\n" +
		"await mako.status('next');\n" +
		"const res = await mako.agents();\n" +
		"const st = await mako.git.status();\n" +
		"```\n" +
		"Literal {{.NotJS}} and computed {{n * 2}}.\n" +
		"```js\nreturn res.nodeId + ':' + st.branch + ':' + n;\n```\n"
	m, err := Parse("leakcheck", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := &barrierHost{
		gitStatus: GitStatus{Branch: "main", Clean: true},
		barrier:   make(chan struct{}),
	}
	got, err := m.FillWith(context.Background(), map[string]any{"n": 7}, nil, h)
	if err != nil {
		t.Fatalf("FillWith: %v", err)
	}
	if !strings.Contains(got, "Literal {{.NotJS}} and computed 14.") || !strings.Contains(got, "node-1:main:7") {
		t.Fatalf("unexpected output: %q", got)
	}

	// Error paths must not leak JS values either.
	errMP, err := Parse("leakerr", []byte("```js\nthrow new Error('boom');\n```\n"))
	if err != nil {
		t.Fatalf("Parse errMP: %v", err)
	}
	if _, err := errMP.Fill(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error from errMP")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(closeErrs) > 0 {
		t.Fatalf("metaprompt runtime close reported value leaks/errors: %v", closeErrs)
	}
}

func TestMetaPromptCacheDir(t *testing.T) {
	prevDisable := jsDisableBuildCache
	jsDisableBuildCache = true
	t.Cleanup(func() { jsDisableBuildCache = prevDisable })

	dir := t.TempDir()
	prev := getCacheDir()
	SetCacheDir(dir)
	t.Cleanup(func() {
		SetCacheDir(prev)
		qnggcache.Evict(dir)
	})

	m, err := Parse("cached", []byte("```js\n1 + 2\n```\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := m.Fill(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("Fill: %v", err)
	}
	if got != "3" {
		t.Fatalf("got %q, want 3", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected cached QuickJS module files in %s", dir)
	}
}

func TestMetaPromptPrecompiledProgramConcurrentReuse(t *testing.T) {
	t.Parallel()
	src := `---
args:
  - name: n
    type: integer
---
Literal {{.NotJS}} and val={{n * 3}}`
	m, err := Parse("precompiled", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if m.prog == nil {
		t.Fatal("expected Parse to retain precompiled *qngg.Program")
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			got, err := m.Fill(context.Background(), map[string]any{"n": i + 1}, nil)
			if err != nil {
				errs <- err
				return
			}
			want := fmt.Sprintf("Literal {{.NotJS}} and val=%d", (i+1)*3)
			if got != want {
				errs <- fmt.Errorf("n=%d: got %q, want %q", i+1, got, want)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Fill with precompiled Program: %v", err)
	}
}

func TestMetaPromptTypeScriptBlocks(t *testing.T) {
	t.Parallel()
	t.Run("shared ts run const and async without globalThis", func(t *testing.T) {
		src := `---
args:
  - name: count
    type: integer
---
` + "```ts run\ninterface Config { factor: number }\nconst base: number = 10;\nfunction scale(n: number, cfg: Config): number { return n * cfg.factor; }\nconst [x, y]: [string, string] = await Promise.all([mako.ask('p1'), mako.ask('p2')]) as [string, string];\n```\n" +
			"Scaled={{scale(count, { factor: base })}}\n" +
			"Pair={{x}}+{{y}}\n" +
			"```ts\nconst items: string[] = ['a', 'b'];\nitems.join('-')\n```\n"
		m, err := Parse("ts-full", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if !m.HasScripts() {
			t.Fatal("expected HasScripts() == true")
		}
		locals := Locals(m.Body)
		if !slices.Contains(locals, "base") || !slices.Contains(locals, "scale") {
			t.Fatalf("Locals = %v, want base and scale", locals)
		}

		h := &barrierHost{barrier: make(chan struct{})}
		got, err := m.FillWith(context.Background(), map[string]any{"count": 3}, nil, h)
		if err != nil {
			t.Fatalf("FillWith: %v", err)
		}
		want := "Scaled=30\nPair=ans:p1+ans:p2\na-b"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("ts syntax error rejected at parse", func(t *testing.T) {
		src := "```ts\nconst x: = 1;\n```\n"
		_, err := Parse("ts-bad", []byte(src))
		if err == nil {
			t.Fatal("expected syntax error")
		}
		if !strings.Contains(err.Error(), "block 1:") {
			t.Fatalf("expected block 1 error, got: %v", err)
		}
	})
}

func TestMetaPromptAOTHotLoopAndRegex(t *testing.T) {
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

	dir := t.TempDir()
	prevDir := getCacheDir()
	SetCacheDir(dir)
	t.Cleanup(func() {
		SetCacheDir(prevDir)
		qnggcache.Evict(dir)
	})
	// RegExp compilation can write to the cache after the runtime closes.
	defer func() {
		if err := aot.FlushRegExpJIT(t.Context()); err != nil {
			t.Errorf("flush RegExp JIT cache: %v", err)
		}
	}()

	src := "```js\n" +
		"function calc(x) { let s = 0; for (let i = 0; i < 8; i++) s += x + i; return s; }\n" +
		"let sum = 0;\n" +
		"for (let i = 0; i < 350; i++) sum += calc(i);\n" +
		"const re = /^k-[0-9]+$/;\n" +
		"let matched = 0;\n" +
		"for (let i = 0; i < 20; i++) if (re.test('k-' + i)) matched++;\n" +
		"return sum + ':' + matched;\n" +
		"```\n"
	m, err := Parse("aot-hot", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := m.Fill(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("Fill: %v", err)
	}
	// sum_{i=0..349} (8*i + 28) = 8*(349*350/2) + 350*28 = 488600 + 9800 = 498400
	if got != "498400:20" {
		t.Fatalf("got %q, want %q", got, "498400:20")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(closeErrs) > 0 {
		t.Fatalf("metaprompt AOT runtime close reported value leaks/errors: %v", closeErrs)
	}
}
