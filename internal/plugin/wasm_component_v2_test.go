package plugin

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	wt "github.com/ironpark/wasmtime-pure-go"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v2 "github.com/ironpark/mako/internal/plugin/hostapi"
)

const v2Fixture = "testdata/component_v2/component_v2.wasm"

func TestV2WITValidatesWithWasmTools(t *testing.T) {
	t.Parallel()
	tool, err := exec.LookPath("wasm-tools")
	if err != nil {
		t.Skip("wasm-tools is not on PATH")
	}
	const wit = "hostapi/mako.wit"
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(tool, args...).CombinedOutput(); err != nil {
			t.Fatalf("wasm-tools %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("component", "wit", wit)
	// The Rust standard library also imports WASI Preview 2. Keep those imports
	// and check the compiled guest against the current generated Mako package.
	graph := t.TempDir()
	run("component", "wit", v2Fixture, "--out-dir", graph)
	schema, err := os.ReadFile(wit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(graph, "deps", "plugin.wit"), schema, 0600); err != nil {
		t.Fatal(err)
	}
	run("component", "targets", graph, v2Fixture)
}

type testV2Authority struct{ gesture v2.GesturePolicy }

func (testV2Authority) Has(permission string) bool                         { return permission != v2.PermStorage }
func (a testV2Authority) Gesture(context.Context, string) v2.GesturePolicy { return a.gesture }

type testV2Handler struct {
	v2.Handler
	logged *v2.WriteRequest
}

func (h *testV2Handler) LogWrite(ctx context.Context, req *v2.WriteRequest) (*v2.WriteResponse, error) {
	h.logged = req
	return nil, &v2.HostError{Code: v2.ErrorCode_ERROR_CODE_RATE_LIMITED, Reason: "log_budget", Message: "retry later", RetryAfterMs: new(uint32(731))}
}

func (*testV2Handler) JobsGetJob(_ context.Context, req *v2.GetJobRequest) (*v2.GetJobResponse, error) {
	return &v2.GetJobResponse{Job: &v2.Job{JobId: req.JobId, Kind: v2.JobKind_JOB_KIND_AGENT_ASK, Status: v2.JobStatus_JOB_STATUS_PENDING_APPROVAL}}, nil
}

func TestV2ComponentRoundTrip(t *testing.T) {
	t.Parallel()
	if err := wt.LoadError(); err != nil {
		t.Fatalf("wasmtime unavailable: %v", err)
	}
	cfg := wt.NewConfig()
	cfg.SetWasmComponentModel(true)
	engine := wt.NewEngineWithConfig(cfg)
	defer engine.Close()
	bin, err := os.ReadFile(v2Fixture)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := wt.NewComponent(engine, bin)
	if err != nil {
		t.Fatal(err)
	}
	defer comp.Close()
	store := wt.NewStore(engine)
	defer store.Close()
	store.SetWasi(wt.NewWasiConfig())
	linker := wt.NewComponentLinker(engine)
	defer linker.Close()
	if err := linker.AddWasip2(); err != nil {
		t.Fatal(err)
	}
	h := new(testV2Handler)
	root := linker.Root()
	for _, imp := range []struct{ group, fn, method string }{
		{"jobs", "get-job", "jobs.getJob"}, {"types", "", ""}, {"storage", "get-item", "storage.getItem"}, {"log", "write", "log.write"},
		{"window", "copy-text", "window.copyText"},
	} {
		instance, err := root.AddInstance("mako:plugin/" + imp.group + "@2.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if imp.fn != "" {
			err = instance.AddFunc(imp.fn, func(_ *wt.ComponentCaller, args []wt.ComponentVal) ([]wt.ComponentVal, error) {
				return dispatchComponentV2(t.Context(), testV2Authority{}, h, imp.method, "component", args)
			})
		}
		instance.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	root.Close()
	instance, err := linker.Instantiate(store, comp)
	if err != nil {
		t.Fatal(err)
	}
	guest := instance.GetExportIndex(store, nil, "mako:plugin/guest@2.0.0")
	if guest == nil {
		t.Fatal("missing guest interface")
	}
	defer guest.Close()
	index := instance.GetExportIndex(store, guest, "plugin-events")
	if index == nil {
		t.Fatal("missing plugin-events")
	}
	defer index.Close()
	batch := wt.ComponentVal{Kind: wt.ComponentValKindList}
	events := []*v2.PluginEvent{
		{Id: "j", Payload: &v2.PluginEvent_JobCompleted{JobCompleted: &v2.Job{
			JobId: "git-1", Kind: v2.JobKind_JOB_KIND_GIT, Status: v2.JobStatus_JOB_STATUS_COMPLETED,
			Result: &v2.Job_Git{Git: &v2.GitResult{Output: "commit abc"}},
		}}},
		{Id: "t", Payload: &v2.PluginEvent_SessionTurnCompleted{SessionTurnCompleted: &v2.TurnCompleted{TurnId: "turn-42"}}},
		{Id: "g", Payload: &v2.PluginEvent_GitChanged{GitChanged: &v2.GitChanged{Paths: []string{"a", "b"}}}},
	}
	for _, event := range events {
		value, err := lowerRecord(event.ProtoReflect())
		if err != nil {
			t.Fatal(err)
		}
		copy := new(v2.PluginEvent)
		if err := liftRecord(value, copy.ProtoReflect()); err != nil || !proto.Equal(copy, event) {
			t.Fatalf("event round trip: %v, %v", copy, err)
		}
		batch.Elems = append(batch.Elems, value)
	}
	scope, err := lowerRecord((&v2.ScopeContext{Scope: "project:p", Locale: "ko", Standalone: true,
		TabInstance: new("tab-1"), TabParamsJson: new(`{"view":"diff"}`), Roots: []string{"/repo"}, Folders: []string{"/repo/src"},
		ProjectName: "Project", SpaceName: "Space"}).ProtoReflect())
	if err != nil {
		t.Fatal(err)
	}
	out, err := instance.GetFunc(store, index).Call(store, []wt.ComponentVal{scope, batch}, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := out[0]
	if r.Kind != wt.ComponentValKindResult || !r.Ok || r.Payload == nil {
		t.Fatalf("guest returned %+v", r.Payload)
	}
	effects := new(v2.EffectsEnvelope)
	if err := liftRecord(*r.Payload, effects.ProtoReflect()); err != nil {
		t.Fatal(err)
	}
	want := &v2.EffectsEnvelope{Output: []byte("queued"), Refresh: new(uint32(731))}
	for i, message := range []string{"commit abc", "turn-42", "a,b", "storage", "log_budget", "gesture_required"} {
		level := v2.LogLevel_LOG_LEVEL_INFO
		if i >= 3 {
			level = v2.LogLevel_LOG_LEVEL_DEBUG
		}
		want.Logs = append(want.Logs, &v2.WriteRequest{Level: level, Message: message})
	}
	if !proto.Equal(effects, want) {
		t.Fatalf("effects: got %v, want %v", effects, want)
	}
	if !proto.Equal(h.logged, &v2.WriteRequest{Level: v2.LogLevel_LOG_LEVEL_WARN, Message: "check budget"}) {
		t.Fatalf("log import decoded %v", h.logged)
	}
	// Deliver the same fixture's export as an addressed block event. A
	// plugin-events reply has no authority over the block's subscriptions.
	p := mailboxPlugin(t)
	p.m.cfg.Git = newFakeGitHost()
	const rootPath = "/repo"
	key, _, _ := p.subscribe("panel", protocol.FolderScope("", rootPath), "", View{})
	in := p.inst[key]
	in.refresh = time.Minute
	if err := p.reconcileBlockSubscriptions(t.Context(), in, []*v2.BlockSubscription{{Topic: "git.changed"}}); err != nil {
		t.Fatal(err)
	}
	defer p.stopAllGitWatches()
	w := &wasmComponentRuntime{engine: engine, store: store, inst: instance}
	scopeJSON := marshalScopeContext(ScopeContext{ScopeKey: "project:p", Locale: "ko", View: View{Standalone: true},
		Tab: tabContextFor("tab-1", `{"view":"diff"}`), Roots: []string{"/repo"}, Folders: []string{"/repo/src"}, ProjectName: "Project", SpaceName: "Space"})
	eventJSON, err := protojson.Marshal(events[1])
	if err != nil {
		t.Fatal(err)
	}
	outJSON, err := w.invoke(t.Context(), "blockEvent", "panel", in.scopeKey, scopeJSON, string(eventJSON))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.applyEffects(t.Context(), key, outJSON); err != nil {
		t.Fatal(err)
	}
	if !p.busWanted("git.changed") || len(p.gitWatches) != 1 || in.refresh != time.Minute {
		t.Fatalf("blockEvent changed subscriptions or refresh: %s", outJSON)
	}
	outJSON, err = w.invoke(t.Context(), "load", "panel", in.scopeKey, scopeJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.applyEffects(t.Context(), key, outJSON); err != nil {
		t.Fatal(err)
	}
	if p.busWanted("git.changed") || len(p.gitWatches) != 0 {
		t.Fatal("block load did not clear its own subscriptions")
	}

}

func TestV2ComponentRejectsUnknownTags(t *testing.T) {
	t.Parallel()
	req := &v2.WriteRequest{Level: v2.LogLevel_LOG_LEVEL_INFO}
	val, err := lowerRecord(req.ProtoReflect())
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"unknown", "unspecified", "LOG_LEVEL_INFO"} {
		val.Elems[0].Str = tag
		if err := liftRecord(val, new(v2.WriteRequest).ProtoReflect()); err == nil {
			t.Errorf("decoded enum %q", tag)
		}
	}
	for _, level := range []v2.LogLevel{0, 999} {
		req.Level = level
		if _, err := lowerRecord(req.ProtoReflect()); err == nil {
			t.Errorf("lowered enum %d", level)
		}
	}
	if _, err := lowerRecord(new(v2.PluginEvent).ProtoReflect()); err == nil {
		t.Error("lowered event with no payload")
	}
}

func TestComponentRuntimeEntry(t *testing.T) {
	t.Parallel()
	bin, err := os.ReadFile(v2Fixture)
	if err != nil {
		t.Fatal(err)
	}
	v := &version{man: &Manifest{Entry: "guest.wasm"}, wasm: bin}
	rt, err := startPluginRuntime(t.Context(), v, DefaultLimits, t.TempDir(), false, runtimeHost{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	if rt.(*wasmComponentRuntime).callCtx != nil {
		t.Fatal("component retained its startup context")
	}
	for _, method := range []string{"activate", "save", "restore", "load", "render", "evict"} {
		args := []any{"panel", "project:p", `{"scopeKey":"project:p"}`}
		if method == "restore" {
			args[2] = ""
		}
		if _, err := rt.invoke(t.Context(), method, args...); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	v.wasm = []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	if core, err := startPluginRuntime(t.Context(), v, DefaultLimits, "", false, runtimeHost{}); err == nil {
		core.close()
		t.Fatal("accepted a core module")
	}
}

func TestComponentImportAdmission(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	p.bundled = true
	p.v.man.Permissions = []string{v2.PermStorage}
	gen := p.openRuntimeData()
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{})
	defer revoke()
	w := &wasmComponentRuntime{host: runtimeHost{p, gen}, callCtx: ctx}
	req, err := lowerRecord((&v2.GetItemRequest{Key: "k"}).ProtoReflect())
	if err != nil {
		t.Fatal(err)
	}
	args := []wt.ComponentVal{req}
	// Stop a real import inside storage. Teardown must wait until the handler returns.
	p.stores.kv.mu.Lock()
	done := make(chan error, 1)
	go func() {
		vals, err := w.hostImport("storage.getItem", args)
		if err == nil && !vals[0].Ok {
			err = fmt.Errorf("guest received %+v", vals[0].Payload)
		}
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for p.dataMu.TryLock() {
		p.dataMu.Unlock()
		if time.Now().After(deadline) {
			p.stores.kv.mu.Unlock()
			t.Fatal("component did not hold the data fence during storage dispatch")
		}
		runtime.Gosched()
	}
	p.stores.kv.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	checkDenied := func(method string, code v2.ErrorCode, reason string) {
		t.Helper()
		vals, err := w.hostImport(method, nil)
		if err != nil || len(vals) != 1 || vals[0].Ok || vals[0].Payload == nil {
			t.Fatalf("%s: %+v %v", method, vals, err)
		}
		e := new(v2.HostError)
		if err = liftRecord(*vals[0].Payload, e.ProtoReflect()); err != nil || e.Code != code || e.Reason != reason {
			t.Fatalf("%s returned %v (%v)", method, e, err)
		}
	}
	p.openRuntimeData() // invalidate the originally linked generation
	checkDenied("storage.setItem", v2.ErrorCode_ERROR_CODE_CANCELED, "")
	w.host.gen = p.currentRuntimeGen()
	p.dataMu.Lock()
	p.dataClosed = true
	p.dataMu.Unlock()
	checkDenied("storage.setItem", v2.ErrorCode_ERROR_CODE_CANCELED, "")
	revoke()
	checkDenied("window.toast", v2.ErrorCode_ERROR_CODE_CANCELED, "")
	w.callCtx = nil
	checkDenied("log.write", v2.ErrorCode_ERROR_CODE_CANCELED, "")
	renderCtx, end := p.bindInvocation(t.Context(), invocationContext{InRender: true})
	defer end()
	w.callCtx = renderCtx
	checkDenied("window.toast", v2.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "render_host_call")
}
