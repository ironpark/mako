package plugin

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	wt "github.com/ironpark/wasmtime-pure-go"
	"google.golang.org/protobuf/proto"
	pr "google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ironpark/mako/internal/plugin/apigen"
	v2 "github.com/ironpark/mako/internal/plugin/hostapiv2"
)

const v2Fixture = "testdata/component_v2/component_v2.wasm"

func TestV2WITValidatesWithWasmTools(t *testing.T) {
	tool, err := exec.LookPath("wasm-tools")
	if err != nil {
		t.Skip("wasm-tools is not on PATH")
	}
	const wit = "hostapiv2/mako.wit"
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

// The v2 bridge walks descriptor fields in generated record order. Each real
// oneof occupies a single slot, and its selected arm carries a non-null value.
// Synthetic oneofs are ordinary optional fields.
type recordSlot struct {
	name     string
	field    pr.FieldDescriptor
	group    pr.OneofDescriptor
	optional bool
}

func recordSlots(d pr.MessageDescriptor) []recordSlot {
	var slots []recordSlot
	for i := range d.Fields().Len() {
		f := d.Fields().Get(i)
		name := f.Name()
		slot := recordSlot{field: f, optional: f.HasPresence()}
		if group := f.ContainingOneof(); group != nil && !group.IsSynthetic() {
			if f != group.Fields().Get(0) {
				continue
			}
			slot.group = group
			slot.optional = proto.GetExtension(group.Options(), v2.E_AllowAbsent).(bool)
			name = group.Name()
		}
		slot.name = strings.ReplaceAll(string(name), "_", "-")
		slots = append(slots, slot)
	}
	return slots
}

func lowerRecord(m pr.Message) (wt.ComponentVal, error) {
	if !m.IsValid() {
		return wt.ComponentVal{}, fmt.Errorf("missing %s payload", m.Descriptor().Name())
	}
	rec := wt.ComponentVal{Kind: wt.ComponentValKindRecord}
	for _, slot := range recordSlots(m.Descriptor()) {
		f := slot.field
		if slot.group != nil {
			f = m.WhichOneof(slot.group)
		}
		var val wt.ComponentVal
		if f == nil || (slot.optional && !m.Has(f)) {
			if !slot.optional {
				return val, fmt.Errorf("missing %s.%s", m.Descriptor().Name(), slot.name)
			}
			val.Kind = wt.ComponentValKindOption
		} else {
			var err error
			val, err = lowerField(f, m.Get(f))
			if err != nil {
				return val, fmt.Errorf("%s: %w", f.FullName(), err)
			}
			if slot.group != nil {
				payload := val
				val = wt.ComponentVal{Kind: wt.ComponentValKindVariant, Str: strings.ReplaceAll(string(f.Name()), "_", "-"), Payload: &payload}
			}
			if slot.optional {
				payload := val
				val = wt.ComponentVal{Kind: wt.ComponentValKindOption, Payload: &payload}
			}
		}
		rec.Names = append(rec.Names, slot.name)
		rec.Elems = append(rec.Elems, val)
	}
	return rec, nil
}

func lowerField(f pr.FieldDescriptor, value pr.Value) (wt.ComponentVal, error) {
	list := wt.ComponentVal{Kind: wt.ComponentValKindList}
	switch {
	case f.IsMap():
		var err error
		value.Map().Range(func(k pr.MapKey, v pr.Value) bool {
			var val wt.ComponentVal
			val, err = lowerValue(f.MapValue(), v)
			if err != nil {
				return false
			}
			list.Elems = append(list.Elems, wt.ComponentVal{Kind: wt.ComponentValKindTuple, Elems: []wt.ComponentVal{compStr(k.String()), val}})
			return true
		})
		return list, err
	case f.IsList():
		for i := range value.List().Len() {
			v, err := lowerValue(f, value.List().Get(i))
			if err != nil {
				return v, err
			}
			list.Elems = append(list.Elems, v)
		}
		return list, nil
	default:
		return lowerValue(f, value)
	}
}

func lowerValue(f pr.FieldDescriptor, v pr.Value) (wt.ComponentVal, error) {
	switch f.Kind() {
	case pr.EnumKind:
		item := f.Enum().Values().ByNumber(v.Enum())
		if item == nil || strings.HasSuffix(string(item.Name()), "_UNSPECIFIED") {
			return wt.ComponentVal{}, fmt.Errorf("invalid %s number %d", f.Enum().Name(), v.Enum())
		}
		return wt.ComponentVal{Kind: wt.ComponentValKindEnum, Str: apigen.EnumCase(string(f.Enum().Name()), string(item.Name()))}, nil
	case pr.MessageKind:
		return lowerRecord(v.Message())
	default:
		return protoValueToCompVal(f, v), nil
	}
}

func liftRecord(rec wt.ComponentVal, m pr.Message) error {
	slots := recordSlots(m.Descriptor())
	if rec.Kind != wt.ComponentValKindRecord || len(rec.Names) != len(slots) || len(rec.Elems) != len(slots) {
		return fmt.Errorf("invalid %s record", m.Descriptor().Name())
	}
	for i, slot := range slots {
		if rec.Names[i] != slot.name {
			return fmt.Errorf("expected %s field, got %s", slot.name, rec.Names[i])
		}
		val := rec.Elems[i]
		if slot.optional {
			if val.Kind != wt.ComponentValKindOption {
				return fmt.Errorf("expected optional %s", slot.name)
			}
			if val.Payload == nil {
				continue
			}
			val = *val.Payload
		}
		f := slot.field
		if slot.group != nil {
			if val.Kind != wt.ComponentValKindVariant || val.Payload == nil {
				return fmt.Errorf("expected selected %s variant", slot.name)
			}
			f = slot.group.Fields().ByName(pr.Name(strings.ReplaceAll(val.Str, "-", "_")))
			if f == nil || val.Str != strings.ReplaceAll(string(f.Name()), "_", "-") {
				return fmt.Errorf("unknown %s tag %q", slot.name, val.Str)
			}
			val = *val.Payload
		}
		if err := liftField(m, f, val); err != nil {
			return fmt.Errorf("%s: %w", f.FullName(), err)
		}
	}
	return nil
}

func liftField(m pr.Message, f pr.FieldDescriptor, val wt.ComponentVal) error {
	if f.IsMap() || f.IsList() {
		if val.Kind != wt.ComponentValKindList {
			return fmt.Errorf("expected list")
		}
		container := m.NewField(f)
		for _, elem := range val.Elems {
			if f.IsMap() {
				if elem.Kind != wt.ComponentValKindTuple || len(elem.Elems) != 2 || elem.Elems[0].Kind != wt.ComponentValKindString {
					return fmt.Errorf("expected key/value pair")
				}
				mp := container.Map()
				k := pr.ValueOfString(elem.Elems[0].Str).MapKey()
				if mp.Has(k) {
					return fmt.Errorf("duplicate key %q", k.String())
				}
				v, err := liftValue(f.MapValue(), elem.Elems[1], mp.NewValue)
				if err != nil {
					return err
				}
				mp.Set(k, v)
			} else {
				l := container.List()
				v, err := liftValue(f, elem, l.NewElement)
				if err != nil {
					return err
				}
				l.Append(v)
			}
		}
		m.Set(f, container)
		return nil
	}
	v, err := liftValue(f, val, func() pr.Value { return m.NewField(f) })
	if err == nil {
		m.Set(f, v)
	}
	return err
}

var scalarKinds = map[pr.Kind]wt.ComponentValKind{
	pr.BoolKind: wt.ComponentValKindBool, pr.StringKind: wt.ComponentValKindString,
	pr.Int32Kind: wt.ComponentValKindS32, pr.Sint32Kind: wt.ComponentValKindS32, pr.Sfixed32Kind: wt.ComponentValKindS32,
	pr.Uint32Kind: wt.ComponentValKindU32, pr.Fixed32Kind: wt.ComponentValKindU32,
	pr.FloatKind: wt.ComponentValKindF32, pr.DoubleKind: wt.ComponentValKindF64, pr.BytesKind: wt.ComponentValKindList,
}

func liftValue(f pr.FieldDescriptor, v wt.ComponentVal, newValue func() pr.Value) (pr.Value, error) {
	switch f.Kind() {
	case pr.EnumKind:
		if v.Kind == wt.ComponentValKindEnum {
			for i := range f.Enum().Values().Len() {
				ev := f.Enum().Values().Get(i)
				if !strings.HasSuffix(string(ev.Name()), "_UNSPECIFIED") && apigen.EnumCase(string(f.Enum().Name()), string(ev.Name())) == v.Str {
					return pr.ValueOfEnum(ev.Number()), nil
				}
			}
		}
		return pr.Value{}, fmt.Errorf("unknown %s tag %q", f.Enum().Name(), v.Str)
	case pr.MessageKind:
		dest := newValue()
		return dest, liftRecord(v, dest.Message())
	default:
		if k, ok := scalarKinds[f.Kind()]; !ok || k != v.Kind {
			return pr.Value{}, fmt.Errorf("expected %s, got component kind %d", f.Kind(), v.Kind)
		}
		if f.Kind() == pr.BytesKind {
			for _, item := range v.Elems {
				if item.Kind != wt.ComponentValKindU8 {
					return pr.Value{}, fmt.Errorf("expected byte")
				}
			}
		}
		return compValToScalarOrMsg(f, v)
	}
}

type testV2Authority struct{ gesture v2.GesturePolicy }

func (testV2Authority) Has(permission string) bool                 { return permission != v2.PermStorage }
func (a testV2Authority) Gesture(context.Context) v2.GesturePolicy { return a.gesture }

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

func componentImport(ctx context.Context, h *testV2Handler, method string) wt.ComponentHostFunc {
	return func(_ *wt.ComponentCaller, args []wt.ComponentVal) ([]wt.ComponentVal, error) {
		out, hostErr := v2.Dispatch(ctx, testV2Authority{}, h, method, func(req proto.Message) error {
			if len(args) == 0 && req.ProtoReflect().Descriptor().Fields().Len() == 0 {
				return nil
			}
			if len(args) != 1 {
				return fmt.Errorf("expected one request")
			}
			return liftRecord(args[0], req.ProtoReflect())
		})
		r := wt.ComponentVal{Kind: wt.ComponentValKindResult, Ok: hostErr == nil}
		if hostErr != nil {
			out = hostErr
		}
		if out.ProtoReflect().Descriptor().Fields().Len() > 0 {
			payload, err := lowerRecord(out.ProtoReflect())
			if err != nil {
				return nil, err
			}
			r.Payload = &payload
		}
		return []wt.ComponentVal{r}, nil
	}
}

func TestV2ComponentRoundTrip(t *testing.T) {
	if err := wt.LoadError(); err != nil {
		t.Skipf("wasmtime unavailable: %v", err)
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
		{"window", "copy-text", "window.copyText"}, {"exec", "run-process", "exec.runProcess"},
	} {
		instance, err := root.AddInstance("mako:plugin/" + imp.group + "@2.0.0")
		if err != nil {
			t.Fatal(err)
		}
		if imp.fn != "" {
			err = instance.AddFunc(imp.fn, componentImport(t.Context(), h, imp.method))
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
	out, err := instance.GetFunc(store, index).Call(store, []wt.ComponentVal{batch}, 1)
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
	for i, message := range []string{"commit abc", "turn-42", "a,b", "storage", "log_budget", "GESTURE_ANY", "method"} {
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
}

func TestV2ComponentRejectsUnknownTags(t *testing.T) {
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
