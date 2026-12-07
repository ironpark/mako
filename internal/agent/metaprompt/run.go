package metaprompt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

// scriptTimeout bounds how long a meta prompt's JavaScript CPU execution runs.
var scriptTimeout = 5 * time.Second

// scriptMemory bounds the heap a meta prompt's JavaScript has, in bytes.
const scriptMemory = 64 << 20

// maxConcurrentHostCalls bounds how many async Go host calls (qngg.Async) a
// single meta prompt may run in parallel via Promise.all.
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
// QuickJS WebAssembly module used by meta prompt runtimes.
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

// HasScripts reports whether the meta prompt runs JavaScript, which takes
// QuickJS execution to fill.
func (m *MetaPrompt) HasScripts() bool {
	nodes, err := m.read()
	return err == nil && !spec.Plain(nodes, &m.MetaPrompt)
}

// NeedsTrust reports whether a project-scoped meta prompt must pass repotrust
// verification before running. When parsed via Parse, it inspects the immutable
// parsed AST snapshot rather than re-parsing Body, and fails closed on parse
// errors or any non-plain construct.
func (m *MetaPrompt) NeedsTrust() bool {
	nodes, err := m.read()
	if err != nil {
		return true
	}
	return !spec.Plain(nodes, &m.MetaPrompt)
}

func (m *MetaPrompt) read() ([]*spec.Node, error) {
	if m.nodes != nil {
		return m.nodes, nil
	}
	nodes, _, err := m.prepare()
	return nodes, err
}

func (m *MetaPrompt) prepare() ([]*spec.Node, *spec.Compiled, error) {
	nodes, err := spec.ParseBody(m.Body)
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
	comp, err := m.MetaPrompt.Compile(nodes)
	if err != nil {
		return nil, nil, err
	}
	if !spec.Plain(nodes, &m.MetaPrompt) {
		if err := checkJS(comp); err != nil {
			return nil, nil, err
		}
	}
	if nodes == nil {
		// Keep a non-nil slice so an empty parsed body retains its immutable snapshot.
		nodes = []*spec.Node{}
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

// Fill expands the meta prompt using the provided argument values and built-in
// variables without a live Mako host.
func (m *MetaPrompt) Fill(ctx context.Context, values map[string]any, builtins map[string]string) (string, error) {
	return m.FillWith(ctx, values, builtins, nil)
}

// FillWith expands the meta prompt with normalized values and an optional host
// bridge for mako.* calls.
func (m *MetaPrompt) FillWith(ctx context.Context, values map[string]any, builtins map[string]string, host Host) (string, error) {
	ctx, err := enterUseFrame(ctx, m.Name)
	if err != nil {
		return "", err
	}
	nodes, comp := m.nodes, m.comp
	if nodes == nil {
		if nodes, comp, err = m.prepare(); err != nil {
			return "", err
		}
	}
	raw, typed, err := m.NormalizeValues(values)
	if err != nil {
		return "", err
	}
	if spec.Plain(nodes, &m.MetaPrompt) {
		return m.MetaPrompt.FillPlainNodes(nodes, raw, builtins), nil
	}
	if comp == nil {
		if _, comp, err = m.prepare(); err != nil {
			return "", err
		}
	}
	wallTimeout := scriptTimeout
	if host != nil {
		wallTimeout = hostWallTimeout
	}
	budget := newBudget(ctx, scriptTimeout, wallTimeout)
	defer budget.release()
	return evalMetaPromptJS(budget, m, comp.Program, raw, typed, builtins, host)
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

func checkJS(comp *spec.Compiled) error {
	if comp == nil || (len(comp.Checks) == 0 && comp.Program == "") {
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
	if comp.Program != "" {
		if _, err := rt.Compile("meta-prompt", comp.Program, qngg.TopLevelAwait()); err != nil {
			return fmt.Errorf("the meta prompt: %w", scriptError(err))
		}
	}
	return nil
}
