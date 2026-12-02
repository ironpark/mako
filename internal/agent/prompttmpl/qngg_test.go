package prompttmpl

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type barrierHost struct {
	ready       atomic.Int32
	barrier     chan struct{}
	once        sync.Once
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (h *barrierHost) Agents(context.Context, string, bool) (AgentCatalog, error) {
	return AgentCatalog{NodeID: "node-1"}, nil
}

func (h *barrierHost) Spawn(context.Context, SpawnRequest) (SpawnResult, error) {
	return SpawnResult{SessionID: "sess-1", Agent: "claude"}, nil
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

func (h *barrierHost) Decide(context.Context, []byte) ([]byte, error) {
	return []byte(`{"yes":true}`), nil
}

func TestPromptAsyncConcurrentHostCalls(t *testing.T) {
	src := "```js\nconst [a, b] = await Promise.all([mako.ask('one'), mako.ask('two')]);\nreturn a + '|' + b;\n```\n"
	tmpl, err := Parse("parallel", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := &barrierHost{barrier: make(chan struct{})}
	got, err := tmpl.FillWith(context.Background(), nil, nil, h)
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

func TestPromptNoValueLeaks(t *testing.T) {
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
Literal {{.NotJS}} and computed {{n * 2}}.
` + "```js\nconst res = await mako.agents();\nreturn res.nodeId + ':' + n;\n```\n"
	tmpl, err := Parse("leakcheck", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := &barrierHost{barrier: make(chan struct{})}
	got, err := tmpl.FillWith(context.Background(), map[string]string{"n": "7"}, nil, h)
	if err != nil {
		t.Fatalf("FillWith: %v", err)
	}
	if !strings.Contains(got, "Literal {{.NotJS}} and computed 14.") || !strings.Contains(got, "node-1:7") {
		t.Fatalf("unexpected output: %q", got)
	}

	// Also verify error paths don't leak JS values.
	errTmpl, err := Parse("leakerr", []byte("```js\nthrow new Error('boom');\n```\n"))
	if err != nil {
		t.Fatalf("Parse errTmpl: %v", err)
	}
	if _, err := errTmpl.Fill(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error from errTmpl")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(closeErrs) > 0 {
		t.Fatalf("prompttmpl runtime close reported value leaks/errors: %v", closeErrs)
	}
}

func TestPromptCacheDir(t *testing.T) {
	prevDisable := jsDisableBuildCache
	jsDisableBuildCache = true
	t.Cleanup(func() { jsDisableBuildCache = prevDisable })

	dir := t.TempDir()
	prev := getCacheDir()
	SetCacheDir(dir)
	t.Cleanup(func() { SetCacheDir(prev) })

	tmpl, err := Parse("cached", []byte("```js\n1 + 2\n```\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := tmpl.Fill(context.Background(), nil, nil)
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

func TestPromptTypeScriptBlocks(t *testing.T) {
	t.Run("expression and run blocks", func(t *testing.T) {
		src := `---
args:
  - name: count
    type: integer
---
` + "```ts run\ninterface Config { factor: number }\nvar base: number = 10;\nfunction scale(n: number, cfg: Config): number { return n * cfg.factor; }\n```\n" +
			"Scaled={{scale(count, { factor: base })}}\n" +
			"```ts\nconst items: string[] = ['a', 'b'];\nitems.join('-')\n```\n" +
			"```typescript\ntype Pair = [string, string];\nconst [x, y]: Pair = await Promise.all([mako.ask('p1'), mako.ask('p2')]) as Pair;\nreturn x + '+' + y;\n```\n"
		tmpl, err := Parse("ts-full", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if !tmpl.HasScripts() {
			t.Fatal("expected HasScripts() == true")
		}
		locals := Locals(tmpl.Body)
		if !slices.Contains(locals, "base") || !slices.Contains(locals, "scale") {
			t.Fatalf("Locals = %v, want base and scale", locals)
		}

		h := &barrierHost{barrier: make(chan struct{})}
		got, err := tmpl.FillWith(context.Background(), map[string]string{"count": "3"}, nil, h)
		if err != nil {
			t.Fatalf("FillWith: %v", err)
		}
		want := "Scaled=30\na-b\nans:p1+ans:p2"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("ts run with await and globalThis", func(t *testing.T) {
		src := "```ts run\nconst [a, b]: string[] = await Promise.all([mako.ask('x'), mako.ask('y')]);\nglobalThis.combined = `${a}/${b}`;\n```\nResult: {{combined}}\n"
		tmpl, err := Parse("ts-run-await", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		h := &barrierHost{barrier: make(chan struct{})}
		got, err := tmpl.FillWith(context.Background(), nil, nil, h)
		if err != nil {
			t.Fatalf("FillWith: %v", err)
		}
		if got != "Result: ans:x/ans:y" {
			t.Fatalf("got %q, want %q", got, "Result: ans:x/ans:y")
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
