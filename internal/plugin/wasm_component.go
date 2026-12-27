package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ironpark/mako/internal/sys/wasmrt"
	wasmtime "github.com/ironpark/wasmtime-pure-go"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// wasmEpochTick is how often the epoch advances while a call that is over its
// time has yet to stop.
const wasmEpochTick = 10 * time.Millisecond

// sharedWasmEngine is the process's shared Wasmtime engine with component
// model and epoch interruption enabled. Its epoch advances only to stop a
// call: see armWasmBudget.
var sharedWasmEngine = sync.OnceValues(func() (*wasmtime.Engine, error) {
	if err := wasmrt.LoadError(); err != nil {
		return nil, fmt.Errorf("wasmtime unavailable: %w", err)
	}
	cfg := wasmtime.NewConfig()
	cfg.SetWasmComponentModel(true)
	cfg.SetEpochInterruption(true)
	cfg.SetMaxWasmStack(DefaultLimits.Stack)
	return wasmtime.NewEngineWithConfig(cfg), nil
})

// startWasmRuntime compiles (or loads from cache) and instantiates a .wasm
// plugin version into an isolated Wasmtime store.
func startWasmRuntime(ctx context.Context, v *version, lim Limits, cacheDir string, host runtimeHost) (_ pluginRuntime, err error) {
	defer trapped(&err)
	// Compiling/deserializing wasm is host work, not the plugin's CPU time.
	b := budgetOf(ctx)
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

	engine, err := sharedWasmEngine()
	if err != nil {
		return nil, err
	}
	return startWasmComponentRuntime(ctx, engine, v, lim, cacheDir, host, resume)
}

type wasmComponentRuntime struct {
	engine  *wasmtime.Engine
	store   *wasmtime.Store
	linker  *wasmtime.ComponentLinker
	comp    *wasmtime.Component
	inst    *wasmtime.ComponentInstance
	host    runtimeHost
	callCtx context.Context
	closed  bool
}

func startWasmComponentRuntime(ctx context.Context, engine *wasmtime.Engine, v *version, lim Limits, cacheDir string, host runtimeHost, resume func()) (*wasmComponentRuntime, error) {
	comp, err := compileWasmComponent(engine, cacheDir, v.wasm)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", v.man.Entry, err)
	}
	w := &wasmComponentRuntime{
		host:    host,
		engine:  engine,
		comp:    comp,
		callCtx: ctx,
	}
	defer func() { w.callCtx = nil }()
	ok := false
	defer func() {
		if !ok {
			w.close()
		}
	}()

	w.store = newSandboxedWasmStore(engine, lim, func() context.Context { return w.callCtx })
	w.linker = wasmtime.NewComponentLinker(engine)
	if err := w.linker.AddWasip2(); err != nil {
		return nil, fmt.Errorf("wasm wasip2: %w", err)
	}
	if err := w.defineHostInterfaces(); err != nil {
		return nil, fmt.Errorf("wasm component imports: %w", err)
	}
	resume()
	stopAfter := armWasmBudget(ctx, engine, w.store)
	inst, err := w.linker.Instantiate(w.store, comp)
	stopAfter()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", v.man.Entry, classifyWasmErr(ctx, err))
	}
	w.inst = inst

	for _, name := range []string{"activate", "load", "render", "event", "plugin-events", "command", "call-tool", "save", "restore", "evict"} {
		if w.export(name) == nil {
			return nil, fmt.Errorf("component missing mako:plugin/guest@2.0.0 export %s", name)
		}
	}
	ok = true
	return w, nil
}

func (w *wasmComponentRuntime) defineHostInterfaces() error {
	root := w.linker.Root()
	defer root.Close()
	types, err := root.AddInstance("mako:plugin/types@2.0.0")
	if err != nil {
		return err
	}
	types.Close()
	var linkErr error
	protoregistry.GlobalFiles.RangeFilesByPackage(hostapi.File_mako_plugin_v2_host_proto.Package(), func(fd protoreflect.FileDescriptor) bool {
		svcs := fd.Services()
		for i := range svcs.Len() {
			sd := svcs.Get(i)
			svcName := string(sd.Name())
			short := strings.TrimSuffix(svcName, "Service")
			if short == svcName || short == "" {
				continue
			}
			witIface := "mako:plugin/" + camelToKebab(short) + "@2.0.0"
			jsGroup := lowerFirst(short)
			inst, err := root.AddInstance(witIface)
			if err != nil {
				linkErr = err
				return false
			}
			methods := sd.Methods()
			for j := range methods.Len() {
				md := methods.Get(j)
				methodName := string(md.Name())
				witFn := camelToKebab(methodName)
				hostMethod := jsGroup + "." + lowerFirst(methodName)

				if err := inst.AddFunc(witFn, func(_ *wasmtime.ComponentCaller, args []wasmtime.ComponentVal) ([]wasmtime.ComponentVal, error) {
					return w.hostImport(hostMethod, args)
				}); err != nil {
					inst.Close()
					linkErr = err
					return false
				}
			}
			inst.Close()
		}
		return true
	})
	return linkErr
}

func (w *wasmComponentRuntime) hostImport(method string, args []wasmtime.ComponentVal) ([]wasmtime.ComponentVal, error) {
	ctx := w.callCtx
	if ctx == nil || w.host.p == nil || tokenFromContext(ctx) == nil {
		return componentResult(hostapi.Classify(endedInvocation()), false)
	}
	if b := budgetOf(ctx); b != nil {
		b.pause()
		defer b.resume()
	}
	token := guestToken(ctx)
	release, err := w.host.p.admitHostCall(w.host.gen, ctx, method, token)
	if err != nil {
		return componentResult(hostapi.Classify(err), false)
	}
	defer release()
	return dispatchComponentV2(ctx, pluginGrants{w.host.p}, &host{w.host.p}, method, token, args)
}

func (w *wasmComponentRuntime) export(name string) *wasmtime.ComponentFunc {
	iface := w.inst.GetExportIndex(w.store, nil, "mako:plugin/guest@2.0.0")
	if iface == nil {
		return nil
	}
	defer iface.Close()
	fn := w.inst.GetExportIndex(w.store, iface, name)
	if fn == nil {
		return nil
	}
	defer fn.Close()
	return w.inst.GetFunc(w.store, fn)
}

// componentBytes is b as a list<u8>, an element of which takes a whole
// ComponentVal: wasmtime has no value for bytes.
func componentBytes(b []byte) wasmtime.ComponentVal {
	elems := make([]wasmtime.ComponentVal, len(b))
	for i, x := range b {
		elems[i] = wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindU8, Int: int64(x)}
	}
	return wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindList, Elems: elems}
}

// bytesOfComponent is the list<u8> v as bytes.
func bytesOfComponent(v wasmtime.ComponentVal) ([]byte, error) {
	b := make([]byte, len(v.Elems))
	for i, e := range v.Elems {
		if e.Kind != wasmtime.ComponentValKindU8 {
			return nil, errors.New("expected byte")
		}
		b[i] = byte(e.Int)
	}
	return b, nil
}

func (w *wasmComponentRuntime) invoke(ctx context.Context, method string, args ...any) (_ string, err error) {
	defer trapped(&err)
	w.callCtx = ctx
	defer func() { w.callCtx = nil }()
	str := func(i int) string { return args[i].(string) }
	var params []wasmtime.ComponentVal
	addScope := func(i int) error {
		var sc ScopeContext
		if err := json.Unmarshal([]byte(str(i)), &sc); err != nil {
			return err
		}
		scope := &hostapi.ScopeContext{Scope: sc.ScopeKey, Locale: sc.Locale, Standalone: sc.View.Standalone, Roots: sc.Roots, Folders: sc.Folders, ProjectName: sc.ProjectName, SpaceName: sc.SpaceName}
		if sc.Tab != nil {
			scope.TabInstance = &sc.Tab.Key
			scope.TabParamsJson = new(string(sc.Tab.Params))
		}
		v, err := lowerRecord(scope.ProtoReflect())
		params = append(params, v)
		return err
	}
	addBlock := func() error {
		scope, tab := splitRuntimeStateKey(str(1))
		v, err := lowerRecord((&hostapi.BlockInstance{BlockId: str(0), Scope: scope, InstanceId: tab}).ProtoReflect())
		params = append(params, v)
		return err
	}
	addEvents := func(raw []json.RawMessage) error {
		batch := wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindList}
		for _, b := range raw {
			e := new(hostapi.PluginEvent)
			if err := protojson.Unmarshal(b, e); err != nil {
				return err
			}
			v, err := lowerRecord(e.ProtoReflect())
			if err != nil {
				return err
			}
			batch.Elems = append(batch.Elems, v)
		}
		params = append(params, batch)
		return nil
	}
	switch method {
	case "activate", "save":
	case "evict":
		err = addBlock()
	case "restore":
		bytes, e := base64.StdEncoding.DecodeString(str(2))
		if e != nil {
			return "", e
		}
		params = append(params, componentBytes(bytes))
	case "load", "render", "event":
		if err = addScope(2); err == nil {
			err = addBlock()
		}
		if method == "event" && err == nil {
			params = append(params, compStr(str(3)))
			var args []json.RawMessage
			if err = json.Unmarshal([]byte(str(4)), &args); err != nil {
				return "", err
			}
			list := wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindList}
			for _, arg := range args {
				text := string(arg)
				if len(arg) > 0 && arg[0] == '"' {
					if err := json.Unmarshal(arg, &text); err != nil {
						return "", err
					}
				}
				list.Elems = append(list.Elems, compStr(text))
			}
			params = append(params, list)
			var values map[string]string
			if err = json.Unmarshal([]byte(str(5)), &values); err != nil {
				return "", err
			}
			list = wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindList}
			for _, key := range slices.Sorted(maps.Keys(values)) {
				list.Elems = append(list.Elems, wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindTuple, Elems: []wasmtime.ComponentVal{compStr(key), compStr(values[key])}})
			}
			params = append(params, list)
		}
	case "pluginEvents":
		if err = addScope(0); err == nil {
			var raw []json.RawMessage
			if err = json.Unmarshal([]byte(str(1)), &raw); err == nil {
				err = addEvents(raw)
			}
		}
	case "blockEvent":
		if err = addScope(2); err == nil {
			err = addEvents([]json.RawMessage{json.RawMessage(str(3))})
		}
		method = "pluginEvents"
	case "command":
		err = addScope(1)
		params = append(params, compStr(str(0)), compStr(str(2)))
	case "callTool":
		err = addScope(2)
		params = append(params, compStr(str(0)), componentBytes([]byte(str(1))))
	case "takeBackground":
		return "", nil
	default:
		return "", fmt.Errorf("unknown component callback %q", method)
	}
	if err != nil {
		return "", err
	}
	fn := w.export(camelToKebab(method))
	if fn == nil {
		return "", fmt.Errorf("missing component export %s", method)
	}
	stop := armWasmBudget(ctx, w.engine, w.store)
	defer stop()
	out, err := fn.Call(w.store, params, 1)
	if err != nil {
		return "", classifyWasmErr(ctx, err)
	}
	if len(out) != 1 || out[0].Kind != wasmtime.ComponentValKindResult {
		return "", errors.New("invalid component result")
	}
	r := out[0]
	if !r.Ok {
		if r.Payload == nil {
			return "", errors.New("component returned an empty error")
		}
		return "", errors.New(r.Payload.Str)
	}
	if method == "restore" || method == "evict" {
		return "", nil
	}
	if r.Payload == nil {
		return "", errors.New("missing component result payload")
	}
	if method == "save" {
		b, err := bytesOfComponent(*r.Payload)
		if err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(b), nil
	}
	var e hostapi.EffectsEnvelope
	if err := liftRecord(*r.Payload, e.ProtoReflect()); err != nil {
		return "", err
	}
	return marshalComponentEffects(method, &e)
}

func marshalComponentEffects(method string, e *hostapi.EffectsEnvelope) (string, error) {
	var logs []map[string]string
	for _, l := range e.Logs {
		logs = append(logs, map[string]string{"level": strings.ToLower(strings.TrimPrefix(l.Level.String(), "LOG_LEVEL_")), "message": l.Message})
	}
	envelope := map[string]any{"reloads": e.Reloads, "logs": logs}
	switch method {
	case "load", "render", "event":
		envelope["refresh"] = e.Refresh
		subs := e.Subscribes
		if subs == nil {
			subs = []*hostapi.BlockSubscription{}
		}
		envelope["subscribes"] = subs
	}
	if (method == "render" || method == "callTool") && len(e.Output) > 0 {
		envelope["output"] = json.RawMessage(e.Output)
	}
	b, err := json.Marshal(envelope)
	return string(b), err
}

// Components consume addressed block and plugin events through the same typed export.
func (*wasmComponentRuntime) hasBlockOnEvent(string) bool { return true }

func (w *wasmComponentRuntime) close() {
	if w == nil || w.closed {
		return
	}
	w.closed = true
	if w.linker != nil {
		w.linker.Close()
		w.linker = nil
	}
	if w.store != nil {
		w.store.Close()
		w.store = nil
	}
	if w.comp != nil {
		w.comp.Close()
		w.comp = nil
	}
}

// ComponentVal <-> protobuf reflection conversion (for mako.wit Host API).

func compStr(s string) wasmtime.ComponentVal {
	return wasmtime.ComponentVal{Kind: wasmtime.ComponentValKindString, Str: s}
}

// camelToKebab converts UpperCamelCase / lowerCamelCase to WIT kebab-case,
// matching internal/plugin/apigen's naming.
func camelToKebab(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
		} else if r == '_' {
			b.WriteByte('-')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func lowerFirst(s string) string {
	if s == "" {
		return ""
	}
	rs := []rune(s)
	rs[0] = unicode.ToLower(rs[0])
	return string(rs)
}
func newSandboxedWasmStore(engine *wasmtime.Engine, lim Limits, getCtx func() context.Context) *wasmtime.Store {
	store := wasmtime.NewStore(engine)
	// Memory cap + conservative table/instance bounds.
	store.Limiter(int64(lim.Memory), 10000, 16, 16, 4)
	// Empty WASI config: no preopened dirs, no inherited env/argv/stdio.
	wasi := wasmtime.NewWasiConfig()
	_ = wasi.SetStdoutWriter(io.Discard)
	_ = wasi.SetStderrWriter(io.Discard)
	store.SetWasi(wasi)
	store.SetEpochDeadline(1)
	store.SetEpochDeadlineCallback(func() (uint64, error) {
		if ctx := getCtx(); ctx != nil {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		return 1, nil
	})
	return store
}

// armWasmBudget stops the call about to enter store once ctx is done, until
// disarmed as the call returns. The epoch is the engine's, so that a store
// looks at its context for another's call too; one that looked just before
// its own was done sets its deadline past the epoch that told it so, and
// needs the next.
func armWasmBudget(ctx context.Context, engine *wasmtime.Engine, store *wasmtime.Store) (disarm func()) {
	store.SetEpochDeadline(1)
	returned := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTicker(wasmEpochTick)
		defer t.Stop()
		for {
			engine.IncrementEpoch()
			select {
			case <-returned:
				return
			case <-t.C:
			}
		}
	})
	return func() {
		stop()
		close(returned)
	}
}

func classifyWasmErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if b := budgetOf(ctx); b != nil {
		if over := b.exceeded(); over != nil {
			return &limitError{msg: over.Error()}
		}
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "epoch") || strings.Contains(low, "interrupt"):
		return &limitError{msg: errCPU.Error()}
	case strings.Contains(low, "call stack exhausted") || strings.Contains(low, "stack overflow"):
		return &limitError{msg: errStack.Error()}
	case strings.Contains(low, "out of memory") || strings.Contains(low, "memory minimum") || strings.Contains(low, "exceeds memory limit") || strings.Contains(low, "failed to grow memory"):
		return &limitError{msg: "the plugin used more memory than it may"}
	}
	return err
}

func compileWasmComponent(engine *wasmtime.Engine, cacheDir string, bin []byte) (*wasmtime.Component, error) {
	if cacheDir != "" {
		if err := os.MkdirAll(cacheDir, 0o755); err == nil {
			sum := sha256.Sum256(bin)
			cache := filepath.Join(cacheDir, ".mako-comp-"+hex.EncodeToString(sum[:8])+".cwasm")
			if code, ok := readWasmCache(cache); ok {
				if comp, err := wasmtime.NewComponentDeserialize(engine, code); err == nil {
					return comp, nil
				}
			}
			comp, err := wasmtime.NewComponent(engine, bin)
			if err != nil {
				return nil, err
			}
			if code, err := comp.Serialize(); err == nil {
				cleanOldWasmCache(cacheDir, ".mako-comp-*.cwasm", cache)
				_ = writeWasmCache(cache, code)
			}
			return comp, nil
		}
	}
	return wasmtime.NewComponent(engine, bin)
}

func readWasmCache(path string) ([]byte, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) <= sha256.Size {
		return nil, false
	}
	code, sum := data[:len(data)-sha256.Size], data[len(data)-sha256.Size:]
	if got := sha256.Sum256(code); !bytes.Equal(got[:], sum) {
		return nil, false
	}
	return code, true
}

func writeWasmCache(path string, code []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".compiling-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	sum := sha256.Sum256(code)
	if _, err := tmp.Write(append(slices.Clip(code), sum[:]...)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func cleanOldWasmCache(dir, glob, keep string) {
	old, _ := filepath.Glob(filepath.Join(dir, glob))
	for _, o := range old {
		if o != keep {
			_ = os.Remove(o)
		}
	}
}
