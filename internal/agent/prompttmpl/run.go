package prompttmpl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript"

	"github.com/ironpark/mako/internal/agent/prompttmpl/spec"
)

// scriptTimeout bounds how long a prompt's JavaScript runs, together.
const scriptTimeout = 5 * time.Second

// scriptMemory bounds the heap a prompt's JavaScript has, in bytes.
const scriptMemory = 64 << 20

// maxConcurrentHostCalls bounds how many async Go host calls (qngg.Async) a
// single prompt template may run in parallel via Promise.all.
const maxConcurrentHostCalls = 16

var (
	cacheDirMu sync.RWMutex
	jsCacheDir string

	// Test hooks for QuickJS value leak checks and on-disk cache verification.
	jsLeakCheck         bool
	jsDisableBuildCache bool
	onJSCloseErr        func(error)
)

// SetCacheDir configures the shared on-disk cache directory for the compiled
// QuickJS WebAssembly module used by prompt template runtimes.
func SetCacheDir(dir string) {
	cacheDirMu.Lock()
	jsCacheDir = dir
	cacheDirMu.Unlock()
}

func getCacheDir() string {
	cacheDirMu.RLock()
	dir := jsCacheDir
	cacheDirMu.RUnlock()
	return dir
}

func newJSRuntime() (*qngg.Runtime, error) {
	return qngg.New(qngg.Config{
		MemoryLimit:       scriptMemory,
		CacheDir:          getCacheDir(),
		DisableBuildCache: jsDisableBuildCache,
		LeakCheck:         jsLeakCheck,
	})
}

func transpileTSBlock(code string) (string, error) {
	js, err := typescript.Transform("block.ts", code)
	if err == nil {
		return stripInjectedUseStrict(code, js), nil
	}
	wrapped := "async function __mako_block__() {\n" + code + "\n}"
	wjs, werr := typescript.Transform("block.ts", wrapped)
	if werr != nil {
		return "", err
	}
	start := strings.IndexByte(wjs, '{')
	end := strings.LastIndexByte(wjs, '}')
	if start < 0 || end <= start {
		return "", err
	}
	return wjs[start+1 : end], nil
}

func stripInjectedUseStrict(src, js string) string {
	trimmedSrc := strings.TrimSpace(src)
	if strings.HasPrefix(trimmedSrc, `"use strict"`) || strings.HasPrefix(trimmedSrc, `'use strict'`) {
		return js
	}
	if after, ok := strings.CutPrefix(js, "\"use strict\";\r\n"); ok {
		return after
	}
	if after, ok := strings.CutPrefix(js, "\"use strict\";\n"); ok {
		return after
	}
	if after, ok := strings.CutPrefix(js, "\"use strict\";"); ok {
		return after
	}
	return js
}

func transpileTSScripts(nodes []*spec.Node) error {
	blockNum := 0
	var transpileErr error
	spec.WalkNodes(nodes, func(n *spec.Node) {
		if transpileErr != nil || n.Kind != "script" {
			return
		}
		blockNum++
		if !n.TS {
			return
		}
		js, err := transpileTSBlock(n.Text)
		if err != nil {
			transpileErr = fmt.Errorf("block %d: %w", blockNum, scriptError(err))
			return
		}
		n.Text = js
		n.TS = false
	})
	return transpileErr
}

// HasScripts reports whether the template's prompt runs JavaScript, which
// takes a while to fill.
func (t *Template) HasScripts() bool {
	nodes, err := t.read()
	return err == nil && !spec.Plain(nodes, &t.Template)
}

func (t *Template) read() ([]*spec.Node, error) {
	if t.nodes != nil {
		return t.nodes, nil
	}
	nodes, _, err := t.prepare()
	return nodes, err
}

func (t *Template) prepare() ([]*spec.Node, *spec.Compiled, error) {
	nodes, err := spec.ParseBody(t.Body)
	if err != nil {
		return nil, nil, err
	}
	if err := transpileTSScripts(nodes); err != nil {
		return nil, nil, err
	}
	if exprHoles(nodes) {
		rt, err := newJSRuntime()
		if err != nil {
			return nil, nil, fmt.Errorf("JavaScript: %w", err)
		}
		demote(rt, nodes)
		closeQuietly(rt)
	}
	comp, err := t.Template.Compile(nodes)
	if err != nil {
		return nil, nil, err
	}
	if !spec.Plain(nodes, &t.Template) {
		if err := checkJS(comp); err != nil {
			return nil, nil, err
		}
	}
	return nodes, comp, nil
}

func exprHoles(nodes []*spec.Node) bool {
	found := false
	spec.WalkNodes(nodes, func(n *spec.Node) {
		found = found || (n.Kind == "hole" && !n.Name)
	})
	return found
}

func demote(rt *qngg.Runtime, nodes []*spec.Node) {
	spec.WalkNodes(nodes, func(n *spec.Node) {
		if n.Kind == "hole" && !n.Name {
			if _, err := rt.Compile("hole", "("+n.Text+")", qngg.TopLevelAwait()); err != nil {
				n.Kind, n.Text = "text", n.Raw
			}
		}
	})
}

// Fill is the template's prompt filled in, an argument's value from
// values and a built-in variable's from builtins; its JavaScript runs for
// as long as ctx and scriptTimeout allow.
func (t *Template) Fill(ctx context.Context, values, builtins map[string]string) (string, error) {
	return t.FillWith(ctx, values, builtins, nil)
}

// FillWith fills the template with an optional host bridge for mako.* calls.
func (t *Template) FillWith(ctx context.Context, values, builtins map[string]string, host Host) (string, error) {
	nodes, comp := t.nodes, t.comp
	if nodes == nil {
		var err error
		if nodes, comp, err = t.prepare(); err != nil {
			return "", err
		}
	}
	if spec.Plain(nodes, &t.Template) {
		var b strings.Builder
		for _, n := range nodes {
			if n.Kind == "text" {
				b.WriteString(n.Text)
			} else if v, ok := values[n.Text]; ok && t.ArgByName(n.Text) != nil {
				b.WriteString(v)
			} else {
				b.WriteString(builtins[n.Text])
			}
		}
		return strings.TrimRight(b.String(), "\n"), nil
	}
	if comp == nil {
		var err error
		if _, comp, err = t.prepare(); err != nil {
			return "", err
		}
	}
	wallTimeout := scriptTimeout
	if host != nil {
		wallTimeout = hostWallTimeout
	}
	budget := newBudget(ctx, scriptTimeout, wallTimeout)
	defer budget.release()
	return evalPromptJS(budget, t, comp.Program, values, builtins, host)
}

func scriptError(err error) error {
	var jsErr *qngg.Error
	switch {
	case errors.Is(err, qngg.ErrInterrupted):
		return fmt.Errorf("its JavaScript ran too long")
	case errors.As(err, &jsErr):
		return fmt.Errorf("%s: %s", jsErr.Name, jsErr.Message)
	}
	return err
}

func (t *Template) typedArgs(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for name, v := range values {
		out[name] = v
		a := t.ArgByName(name)
		if a == nil || v == "" {
			continue
		}
		switch a.Type {
		case Integer, Number:
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				out[name] = n
			}
		case Boolean:
			out[name] = v == "true"
		}
	}
	return out
}

func checkJS(comp *spec.Compiled) error {
	if len(comp.Checks) == 0 {
		return nil
	}
	rt, err := newJSRuntime()
	if err != nil {
		return fmt.Errorf("JavaScript: %w", err)
	}
	defer closeQuietly(rt)
	for _, ch := range comp.Checks {
		var opts []qngg.EvalOption
		if ch.Await {
			opts = append(opts, qngg.TopLevelAwait())
		}
		if _, err := rt.Compile(ch.What, ch.Code, opts...); err != nil {
			return fmt.Errorf("%s: %w", ch.What, scriptError(err))
		}
	}
	if _, err := rt.Compile("prompt", comp.Program, qngg.TopLevelAwait()); err != nil {
		return fmt.Errorf("the prompt: %w", scriptError(err))
	}
	return nil
}
