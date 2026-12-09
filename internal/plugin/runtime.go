package plugin

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/typescript"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// A plugin runs in a QuickJS runtime of its own (qngg, in its own
// WebAssembly instance): no files, no network, no environment, nothing
// printed, its heap and stack bounded, every call into it bounded in time.
// Its modules are its folder's .js files, read by the daemon and handed
// to the runtime by name, so an import reaches nothing else. It reaches
// the host through one function, which the generated dispatcher answers.

//go:embed prelude.js
var preludeJS string

// The modules the runtime loads before a plugin's, under names no file of
// a plugin can have (their paths start with a letter, digit or _).
const (
	hostModule    = "@mako/host.js"
	preludeModule = "@mako/prelude.js"
)

// hostDelay, set by a test, stands for a slow machine's making of a
// runtime.
var hostDelay func()

// Test hooks for QuickJS value leak checks and on-disk cache verification.
var (
	jsLeakCheck         bool
	jsDisableBuildCache bool
	onJSCloseErr        func(error)
)

// maxConcurrentHostCalls bounds how many async Go host calls (qngg.Async) a
// single plugin runtime may execute in parallel via Promise.all.
const maxConcurrentHostCalls = 16

// bridgeFunc carries out a call of the Host API: the method's name and
// its request as JSON, to the response as JSON.
type bridgeFunc func(ctx context.Context, method string, req []byte, token string) ([]byte, error)

// pluginRuntime is the execution engine for one plugin version: either
// QuickJS (*jsRuntime) for .js/.ts plugins or Wasmtime (*wasmRuntime) for
// .wasm plugins. Used from the plugin's actor goroutine alone.
type pluginRuntime interface {
	invoke(ctx context.Context, method string, args ...any) (string, error)
	close()
}

type runtimeHost struct {
	p   *plugin
	gen uint64
}

func (h runtimeHost) bridge(ctx context.Context, method string, req []byte, token string) ([]byte, error) {
	if h.p == nil || tokenFromContext(ctx) == nil {
		return nil, endedInvocation()
	}
	return h.p.bridgeForGen(h.gen, ctx, method, req, token)
}

// startPluginRuntime starts either the JS or WebAssembly runtime matching v.
func startPluginRuntime(ctx context.Context, v *version, lim Limits, cacheDir string, bundled bool, h runtimeHost) (pluginRuntime, error) {
	if v.isWasm() {
		return startWasmRuntime(ctx, v, lim, cacheDir, h)
	}
	return startJSRuntime(ctx, v, lim, cacheDir, bundled, h.bridge)
}

// sharedJSCaches caches qngg.NewDirCache handles per on-disk directory so all
// JS plugin runtimes share one qngg.Cache instance.
var (
	sharedJSCachesMu sync.Mutex
	sharedJSCaches   = map[string]qngg.Cache{}
)

// jsCacheDir returns the shared on-disk cache directory for QuickJS's compiled
// WebAssembly binary, derived from a plugin's per-ID cacheDir.
func jsCacheDir(cacheDir string) string {
	if cacheDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cacheDir), "_qngg")
}

func loadOrCreateCacheHMACKey(dir string) []byte {
	const keyLen = 32
	keyPath := filepath.Join(dir, ".hmac-key")
	if b, err := os.ReadFile(keyPath); err == nil && len(b) == keyLen {
		return b
	}
	key := make([]byte, keyLen)
	_, _ = rand.Read(key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return key
	}
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, werr := f.Write(key)
		cerr := f.Close()
		if werr == nil && cerr == nil {
			return key
		}
		_ = os.Remove(keyPath)
	}
	if b, err := os.ReadFile(keyPath); err == nil && len(b) == keyLen {
		return b
	}
	return key
}

func sharedJSCache(dir string) (qngg.Cache, error) {
	if dir == "" {
		return nil, nil
	}
	sharedJSCachesMu.Lock()
	defer sharedJSCachesMu.Unlock()
	if c, ok := sharedJSCaches[dir]; ok {
		return c, nil
	}
	c, err := qngg.NewDirCache(dir, qngg.WithHMACKey(loadOrCreateCacheHMACKey(dir)))
	if err != nil {
		return nil, err
	}
	sharedJSCaches[dir] = c
	return c, nil
}

// jsRuntime is a plugin's runtime: one version of its code, started. It
// is used from the plugin's goroutine alone.
type jsRuntime struct {
	eventBlocks []string
	rt          *qngg.Runtime
	r           *qngg.Value // the prelude's object, which the daemon calls
}

// limitError is a call that went over a limit: the runtime is not to be
// used again.
type limitError struct{ msg string }

func (e *limitError) Error() string { return e.msg }

// startRuntime makes a runtime for a version of a non-bundled plugin and loads
// its modules, without running activate.
func startRuntime(ctx context.Context, v *version, lim Limits, bridge bridgeFunc) (*jsRuntime, error) {
	return startJSRuntime(ctx, v, lim, "", false, bridge)
}

// startJSRuntime makes a runtime for a version of a plugin and loads its
// modules, without running activate.
func startJSRuntime(ctx context.Context, v *version, lim Limits, cacheDir string, bundled bool, bridge bridgeFunc) (_ *jsRuntime, err error) {
	defer trapped(&err)
	// Making the runtime and loading mako's own modules is the host's
	// work, not the plugin's: the first runtime of a process compiles
	// QuickJS, which on a slow machine takes longer than a call may.
	b, _ := ctx.(*budget)
	if b != nil {
		b.pause()
	}
	resumed := false
	resume := func() {
		if b != nil && !resumed {
			resumed = true
			b.resume()
		}
	}
	defer resume()
	if hostDelay != nil {
		hostDelay()
	}
	opts := []qngg.Option{
		qngg.WithMemoryLimit(lim.Memory),
		qngg.WithMaxStackSize(lim.Stack),
		qngg.WithTransform(typescript.Transform),
		qngg.WithModuleLoader(func(_ context.Context, name string) (string, error) {
			actualName, code, ok := resolvePluginModule(v.src, name)
			if !ok {
				return "", fmt.Errorf("could not load module %q: %w", name, fs.ErrNotExist)
			}
			// qngg passes the imported specifier (name) to WithTransform, so
			// when "./helper.js" or "./helper" resolves to "helper.ts", transpile
			// it here before returning it to QuickJS.
			if typescript.IsTypeScript(actualName) && !typescript.IsTypeScript(name) {
				return typescript.Transform(actualName, code)
			}
			return code, nil
		}),
	}
	if sharedDir := jsCacheDir(cacheDir); sharedDir != "" {
		cache, cerr := sharedJSCache(sharedDir)
		if cerr != nil {
			return nil, fmt.Errorf("JavaScript: %w", cerr)
		}
		opts = append(opts, qngg.WithCache(cache))
	}
	if jsDisableBuildCache {
		opts = append(opts, qngg.WithDisableBuildCache())
	}
	if jsLeakCheck {
		opts = append(opts, qngg.WithLeakCheck())
	}
	opts = append(opts, aot.WithAOT())
	rt, err := qngg.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("JavaScript: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			closeQuietly(rt)
		}
	}()
	blocks := make([]string, 0, len(v.man.Blocks))
	for _, b := range v.man.Blocks {
		blocks = append(blocks, b.ID)
	}
	commands := make([]string, 0, len(v.man.Commands))
	for _, c := range v.man.Commands {
		commands = append(commands, c.ID)
	}
	tools := make([]string, 0, len(v.man.Tools))
	for _, tl := range v.man.Tools {
		tools = append(tools, tl.ID)
	}
	declared := map[string]any{
		"blocks":   blocks,
		"commands": commands,
		"tools":    tools,
		"bundled":  bundled,
	}
	decl, _ := json.Marshal(declared)
	if err := rt.Set("__makoDeclared", string(decl)); err != nil {
		return nil, err
	}
	sem := make(chan struct{}, maxConcurrentHostCalls)
	if err := rt.Set("__makoCall", qngg.Async(func(ctx context.Context, method, req, token string) (string, error) {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		defer func() { <-sem }()
		// The host's time is not the plugin's.
		if b, ok := ctx.(*budget); ok {
			b.pause()
			defer b.resume()
		}
		resp, err := bridge(ctx, method, []byte(req), token)
		if _, ok := errors.AsType[*HostError](err); ok {
			// Transport admission errors use the same SDK envelope as RPC errors.
			payload, err := protojson.Marshal(hostapi.Classify(err))
			if err != nil {
				return "", err
			}
			return `{"ok":false,"error":` + string(payload) + "}", nil
		}
		if err != nil {
			return "", err
		}
		return string(resp), nil
	})); err != nil {
		return nil, err
	}
	if err := rt.LoadModule(ctx, hostModule, hostapi.JS); err != nil {
		return nil, fmt.Errorf("the Host API's bindings: %w", err)
	}
	if err := rt.LoadModule(ctx, preludeModule, preludeJS); err != nil {
		return nil, fmt.Errorf("the prelude: %w", err)
	}
	resume() // the plugin's own modules are its
	for _, name := range v.order {
		if err := rt.LoadModule(ctx, name, v.src[name]); err != nil {
			return nil, fmt.Errorf("%s: %w", name, jsError(err))
		}
	}
	entry, _ := json.Marshal(v.man.Entry)
	r, err := rt.Eval(ctx,
		fmt.Sprintf("import R from %q;\nimport plugin from %s;\nexport default R.boot(plugin);\n", preludeModule, entry),
		qngg.WithFilename("@mako/boot.js"),
		qngg.WithModule())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", v.man.Entry, jsError(err))
	}
	ok = true
	return &jsRuntime{rt: rt, r: r}, nil
}

func (j *jsRuntime) close() {
	if j == nil {
		return
	}
	if j.r != nil {
		freeQuietly(j.r)
		j.r = nil
	}
	if j.rt != nil {
		closeQuietly(j.rt)
		j.rt = nil
	}
}

// qngg fits QuickJS's stack limit to the wasm stack, so JavaScript recursing
// too deep throws a RangeError, and what still exhausts the wasm stack comes
// back as qngg.ErrWasmTrap; classify takes both as the plugin going over a
// limit. A panic of qngg's is the last resort: the runtime is closed, and the
// daemon goes on.

// errStack is the limit a plugin's calls nesting too deep goes over.
var errStack = errors.New("the plugin's calls went deeper than they may")

// trapped turns a panic of the runtime into a limitError.
func trapped(err *error) {
	if r := recover(); r != nil {
		*err = &limitError{msg: fmt.Sprintf("the plugin's runtime failed, its calls nested too deep or worse: %v", firstLine(r))}
	}
}

// closeScopeQuietly closes a scope on a runtime that may have trapped.
func closeScopeQuietly(s *qngg.Scope) {
	defer func() { _ = recover() }()
	s.Close()
}

// freeQuietly frees a value on a runtime that may have trapped.
func freeQuietly(v *qngg.Value) {
	defer func() { _ = recover() }()
	v.Free()
}

// closeQuietly closes a runtime that may have trapped, whose freeing may
// trap again.
func closeQuietly(rt *qngg.Runtime) {
	defer func() { _ = recover() }()
	if err := rt.Close(); err != nil && onJSCloseErr != nil {
		onJSCloseErr(err)
	}
}

func firstLine(v any) string {
	s := fmt.Sprint(v)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// invoke calls the prelude's method with args, awaiting a promise it
// returns, and gives back what it came to as text: a JSON string the
// prelude made, or "".
func (j *jsRuntime) invoke(ctx context.Context, method string, args ...any) (_ string, err error) {
	defer trapped(&err)
	if hasEnvelope(method) {
		args = append([]any{guestToken(ctx)}, args...)
	}
	scope := j.rt.Scope()
	defer closeScopeQuietly(scope)
	v, err := j.r.Invoke(ctx, method, args...)
	if err != nil {
		return "", err
	}
	if v.IsPromise() {
		done, err := v.Await(ctx)
		if err != nil {
			return "", err
		}
		v = done
	}
	if v.IsString() {
		return v.String(), nil
	}
	return "", nil
}

// classify says what a call's error was: a limit gone over, which ends
// the runtime, or the plugin's own error.
func classify(b *budget, err error) error {
	if err == nil {
		return nil
	}
	if b != nil && b.parent != nil && b.parent.Err() != nil {
		return b.parent.Err()
	}
	if over := b.exceeded(); over != nil || errors.Is(err, qngg.ErrInterrupted) {
		if over == nil {
			over = errCPU
		}
		return &limitError{msg: over.Error()}
	}
	if errors.Is(err, qngg.ErrWasmTrap) {
		return &limitError{msg: errStack.Error()}
	}
	if jsErr, ok := errors.AsType[*qngg.Error](err); ok {
		msg := jsErr.Message
		if jsErr.Name == "InternalError" && strings.Contains(msg, "out of memory") {
			return &limitError{msg: "the plugin used more memory than it may"}
		}
		if (jsErr.Name == "InternalError" || jsErr.Name == "RangeError") &&
			(strings.Contains(msg, "stack overflow") || strings.Contains(msg, "Maximum call stack size exceeded")) {
			return &limitError{msg: errStack.Error()}
		}
	}
	return jsError(err)
}

// jsError is a JavaScript exception as a line: its name and message,
// without the stack.
func jsError(err error) error {
	if jsErr, ok := errors.AsType[*qngg.Error](err); ok {
		if jsErr.Name == "" {
			return errors.New(jsErr.Message)
		}
		return fmt.Errorf("%s: %s", jsErr.Name, jsErr.Message)
	}
	return err
}

func (j *jsRuntime) hasBlockOnEvent(id string) bool { return slices.Contains(j.eventBlocks, id) }
