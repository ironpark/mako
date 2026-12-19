package metaprompt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/typescript"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/sys/qnggcache"
)

// Default JS runtime budgets for Meta Prompts v2.
const (
	DefaultScriptTimeout          = 10 * time.Second
	DefaultScriptMemory           = 128 << 20 // 128 MiB
	DefaultScriptStack            = 2 << 20   // 2 MiB
	DefaultHostWallTimeout        = 5 * time.Minute
	DefaultMaxConcurrentHostCalls = 16
)

// RuntimeLimits configures Meta Prompt QuickJS execution budgets. Zero values
// fall back to the Default* constants.
type RuntimeLimits struct {
	Memory        int
	Stack         int
	CPU           time.Duration
	Wall          time.Duration
	MaxConcurrent int
}

// scriptTimeout is a package-level default (also overridden directly by tests).
var scriptTimeout = DefaultScriptTimeout

var (
	runtimeLimitsMu sync.RWMutex
	runtimeLimits   RuntimeLimits
)

// SetRuntimeLimits overrides the effective JS runtime budgets for subsequent
// meta prompt runs. Zero fields revert to their defaults.
func SetRuntimeLimits(l RuntimeLimits) {
	runtimeLimitsMu.Lock()
	runtimeLimits = l
	runtimeLimitsMu.Unlock()
}

func effectiveRuntimeLimits() RuntimeLimits {
	runtimeLimitsMu.RLock()
	l := runtimeLimits
	runtimeLimitsMu.RUnlock()
	if l.Memory <= 0 {
		l.Memory = DefaultScriptMemory
	}
	if l.Stack <= 0 {
		l.Stack = DefaultScriptStack
	}
	if l.CPU <= 0 {
		l.CPU = scriptTimeout
	}
	if l.Wall <= 0 {
		l.Wall = DefaultHostWallTimeout
	}
	if l.MaxConcurrent <= 0 {
		l.MaxConcurrent = DefaultMaxConcurrentHostCalls
	}
	return l
}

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

func getJSCache() (qngg.Cache, error) {
	return qnggcache.Get(getCacheDir())
}

func newJSRuntime(withAOT bool) (*qngg.Runtime, error) {
	lim := effectiveRuntimeLimits()
	opts := []qngg.Option{
		qngg.WithMemoryLimit(lim.Memory),
		qngg.WithMaxStackSize(lim.Stack),
	}
	if cache, err := getJSCache(); err != nil {
		return nil, err
	} else if cache != nil {
		opts = append(opts, qngg.WithCache(cache))
	}
	if jsDisableBuildCache {
		opts = append(opts, qngg.WithDisableBuildCache())
	}
	if jsLeakCheck {
		opts = append(opts, qngg.WithLeakCheck())
	}
	if withAOT {
		opts = append(opts, aot.WithAOT())
	}
	return qngg.New(opts...)
}

func wrapMetaPromptProgram(program string) string {
	return "try {\n" + program + "\n} catch (__makoUncaught) {\n__makoReportErr(__makoUncaught);\nthrow __makoUncaught;\n} finally {\n__makoFinish();\n}\n"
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
	nodes, _, _, err := m.prepare()
	return nodes, err
}

func (m *MetaPrompt) prepare() ([]*spec.Node, *spec.Compiled, *qngg.Program, error) {
	nodes, err := spec.ParseBody(m.Body)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := transpileTSScripts(nodes); err != nil {
		return nil, nil, nil, err
	}
	var rt *qngg.Runtime
	ensureRT := func() (*qngg.Runtime, error) {
		if rt != nil {
			return rt, nil
		}
		var rerr error
		rt, rerr = newJSRuntime(false)
		if rerr != nil {
			return nil, fmt.Errorf("JavaScript: %w", rerr)
		}
		return rt, nil
	}
	defer func() {
		if rt != nil {
			closeQuietly(rt)
		}
	}()
	if exprHoles(nodes) {
		r, err := ensureRT()
		if err != nil {
			return nil, nil, nil, err
		}
		demote(r, nodes)
	}
	comp, err := m.MetaPrompt.Compile(nodes)
	if err != nil {
		return nil, nil, nil, err
	}
	var prog *qngg.Program
	if !spec.Plain(nodes, &m.MetaPrompt) {
		prog, err = checkJS(ensureRT, m.Name, comp)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if nodes == nil {
		// Keep a non-nil slice so an empty parsed body retains its immutable snapshot.
		nodes = []*spec.Node{}
	}
	return nodes, comp, prog, nil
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
			if _, err := rt.Compile("("+n.Text+")", qngg.WithFilename("hole"), qngg.WithTopLevelAwait()); err != nil {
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
	nodes, comp, prog := m.nodes, m.comp, m.prog
	if nodes == nil {
		if nodes, comp, prog, err = m.prepare(); err != nil {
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
		if _, comp, prog, err = m.prepare(); err != nil {
			return "", err
		}
	}
	lim := effectiveRuntimeLimits()
	wallTimeout := lim.CPU
	if host != nil {
		wallTimeout = lim.Wall
	}
	budget := newBudget(ctx, lim.CPU, wallTimeout)
	defer budget.release()
	return evalMetaPromptJS(budget, m, comp.Program, prog, raw, typed, builtins, host)
}

func scriptError(err error) error {
	var jsErr *qngg.Error
	switch {
	case errors.Is(err, qngg.ErrInterrupted):
		return fmt.Errorf("its JavaScript ran too long")
	case errors.Is(err, qngg.ErrWasmTrap):
		return fmt.Errorf("its JavaScript calls went deeper than they may")
	case errors.As(err, &jsErr):
		return fmt.Errorf("%s: %s", jsErr.Name, jsErr.Message)
	}
	return err
}

func checkJS(ensureRT func() (*qngg.Runtime, error), name string, comp *spec.Compiled) (*qngg.Program, error) {
	if comp == nil || (len(comp.Checks) == 0 && comp.Program == "") {
		return nil, nil
	}
	rt, err := ensureRT()
	if err != nil {
		return nil, err
	}
	for _, ch := range comp.Checks {
		opts := []qngg.EvalOption{qngg.WithFilename(ch.What)}
		if ch.Await {
			opts = append(opts, qngg.WithTopLevelAwait())
		}
		if _, err := rt.Compile(ch.Code, opts...); err != nil {
			return nil, fmt.Errorf("%s: %w", ch.What, scriptError(err))
		}
	}
	if comp.Program != "" {
		if _, err := rt.Compile(comp.Program, qngg.WithFilename("meta-prompt"), qngg.WithTopLevelAwait()); err != nil {
			return nil, fmt.Errorf("the meta prompt: %w", scriptError(err))
		}
		prog, err := rt.Compile(wrapMetaPromptProgram(comp.Program), qngg.WithFilename(name+".md"), qngg.WithTopLevelAwait())
		if err != nil {
			return nil, fmt.Errorf("the meta prompt: %w", scriptError(err))
		}
		return prog, nil
	}
	return nil, nil
}
