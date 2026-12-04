package hostapiv2

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ironpark/exits"
	"github.com/ironpark/exits/ts/core"
	"github.com/ironpark/qngg"
	"google.golang.org/protobuf/proto"
)

type grants GesturePolicy

func (grants) Has(permission string) bool              { return permission != PermStorage }
func (g grants) Gesture(context.Context) GesturePolicy { return GesturePolicy(g) }

type testHandler struct{ Handler }

func (testHandler) LogWrite(_ context.Context, req *WriteRequest) (*WriteResponse, error) {
	if req.Level != LogLevel_LOG_LEVEL_WARN {
		return nil, errors.New("incorrect log level")
	}
	return nil, &HostError{Code: ErrorCode_ERROR_CODE_RATE_LIMITED, Reason: "log_budget", Message: "retry later", RetryAfterMs: new(uint32(731))}
}
func (testHandler) ForgeRun(_ context.Context, req *ForgeServiceRunRequest) (*ForgeServiceRunResponse, error) {
	rerun := req.GetRunRerun()
	if rerun.GetRunId() != "9007199254740993" || !rerun.GetFailed() {
		return nil, errors.New("incorrect rerun variant")
	}
	return &ForgeServiceRunResponse{JobId: "j"}, nil
}
func (testHandler) JobsGetJob(_ context.Context, req *GetJobRequest) (*GetJobResponse, error) {
	j := &Job{JobId: req.JobId, Kind: JobKind_JOB_KIND_FORGE, Status: JobStatus_JOB_STATUS_COMPLETED}
	if req.JobId == "j" {
		j.Result = &Job_Forge{Forge: &ForgeResult{RunId: "9007199254740993"}}
	}
	return &GetJobResponse{Job: j}, nil
}

// Run the generated SDK against the same dispatcher as the compiled component,
// including protojson's enum names and flattened oneof fields.
func TestV2QuickJSBindings(t *testing.T) {
	rt, err := qngg.New(qngg.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx := t.Context()
	if err := rt.Set("dispatch", func(method, request string) (string, error) {
		g := grants(GesturePolicy_GESTURE_NONE)
		if method == "forge.run" {
			g = grants(GesturePolicy_GESTURE_ANY)
		}
		buf, err := DispatchJSON(ctx, g, testHandler{}, method, []byte(request))
		return string(buf), err
	}); err != nil {
		t.Fatal(err)
	}
	script := JS + `
const api = hostApi((name, req) => JSON.parse(dispatch(name, JSON.stringify(req))));
function assert(ok, message) { if (!ok) throw new Error(message); }
for (const [run, code, reason, delay] of [
  [() => api.storage.getItem({key: "k"}), "permission-denied", "storage"],
  [() => api.log.write({level: "warn", message: "check budget"}), "rate-limited", "log_budget", 731],
  [() => api.window.copyText({text: "copy"}), "gesture-required", "GESTURE_ANY"],
  [() => api.exec.runProcess({argv: []}), "unavailable", "method"],
]) {
  let error;
  try { await run(); } catch (e) { error = e; }
  assert(error instanceof api.Error && error.code === code && error.reason === reason &&
         error.retryAfterMs === delay, "expected " + code + ", got " + error);
}
const runId = "9007199254740993";
const {jobId} = await api.forge.run({op: {kind: "run-rerun", value: {runId, failed: true}}});
const {job} = await api.jobs.getJob({jobId});
assert(job.status === "completed" && job.result.kind === "forge" &&
       job.result.value.runId === runId, "wrong nested job result");
const event = decodePluginEvent({id:"e", jobCompleted:{
  kind:"JOB_KIND_FORGE", status:"JOB_STATUS_COMPLETED", forge:{runId}
}});
assert(event.topic === "job.completed" && event.payload.result.value.runId === runId &&
       !("jobCompleted" in event), "wrong event discriminator");
`
	v, err := rt.Eval(ctx, "v2.mjs", script, qngg.AsModule())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Free()
	if v.IsPromise() {
		done, err := v.Await(ctx)
		if err != nil {
			t.Fatal(err)
		}
		done.Free()
	}
}

func TestV2DispatchAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gesture GesturePolicy
		code    ErrorCode
		decode  bool
	}{
		{"window.toast", GesturePolicy_GESTURE_NONE, ErrorCode_ERROR_CODE_INVALID_ARGUMENT, true},
		{"git.draftText", GesturePolicy_GESTURE_ANY, ErrorCode_ERROR_CODE_GESTURE_REQUIRED, false},
		{"git.draftText", GesturePolicy_GESTURE_LOCAL, ErrorCode_ERROR_CODE_INVALID_ARGUMENT, true},
		{"storage.getItem", GesturePolicy_GESTURE_LOCAL, ErrorCode_ERROR_CODE_PERMISSION_DENIED, false},
	} {
		t.Run(tc.name+"/"+tc.gesture.String(), func(t *testing.T) {
			called := false
			_, e := Dispatch(t.Context(), grants(tc.gesture), nil, tc.name, func(proto.Message) error { called = true; return errors.New("bad request") })
			if called != tc.decode || e.GetCode() != tc.code {
				t.Fatalf("decode=%t, error=%v", called, e)
			}
		})
	}
	_, e := Dispatch(t.Context(), grants(0), testHandler{}, "jobs.getJob", func(m proto.Message) error { m.(*GetJobRequest).JobId = "malformed"; return nil })
	if e.GetCode() != ErrorCode_ERROR_CODE_INTERNAL {
		t.Fatalf("completed job without result: %v", e)
	}
	for err, code := range map[error]ErrorCode{context.Canceled: ErrorCode_ERROR_CODE_CANCELED, context.DeadlineExceeded: ErrorCode_ERROR_CODE_TIMEOUT} {
		if Classify(fmt.Errorf("host: %w", err)).GetCode() != code {
			t.Errorf("classifying %v", err)
		}
	}
}

func TestV2TopicRegistry(t *testing.T) {
	event := new(PluginEvent)
	m := event.ProtoReflect()
	group := m.Descriptor().Oneofs().ByName("payload")
	if len(Topics) != group.Fields().Len() {
		t.Fatalf("%d topics for %d event arms", len(Topics), group.Fields().Len())
	}
	if event.Topic() != "" {
		t.Fatal("unselected event has a topic")
	}
	for i := range group.Fields().Len() {
		f := group.Fields().Get(i)
		m.Set(f, m.NewField(f))
		meta, ok := Topics[event.Topic()]
		if !ok || meta.Field != string(f.Name()) || meta.Payload != string(f.Message().Name()) {
			t.Errorf("wrong topic metadata for %s: %+v", f.Name(), meta)
		}
	}
	for _, tc := range []struct {
		topic, perm string
		delivery    DeliveryClass
	}{
		{"job.completed", "none", DeliveryClass_DELIVERY_GUARANTEED},
		{"session.turnCompleted", PermSessionsRead, DeliveryClass_DELIVERY_ORDERED},
		{"git.changed", PermGitRead, DeliveryClass_DELIVERY_MERGED},
	} {
		meta := Topics[tc.topic]
		if meta.Permission != tc.perm || meta.DeliveryClass != tc.delivery || !meta.WakeAllowed {
			t.Errorf("%s: %+v", tc.topic, meta)
		}
	}
}

func TestV2TypeScriptBindings(t *testing.T) {
	const example = `
import type {HostApi, PluginEvent, HostErrorCode} from "./mako";
declare const api: HostApi;
declare const event: PluginEvent;
if (event.topic === "job.completed" && event.payload.result?.kind === "agent-start") {
  const id: string | undefined = event.payload.result.value.sessionId;
}
if (event.topic === "session.turnCompleted") {
  const turn: string | undefined = event.payload.turnId;
  // @ts-expect-error: paths only belong to git.changed
  event.payload.paths;
}
// @ts-expect-error: unspecified is a wire sentinel
const bad: HostErrorCode = "unspecified";
api.forge.run({op: {kind: "review", value: {review: "request-changes", number: 7}}});
`
	opts := exits.DefaultVirtualCompilerOptions()
	opts.Strict = core.TSTrue
	opts.SkipLibCheck = core.TSFalse
	project, err := exits.NewVirtual(t.Context(), map[string]string{"main.ts": example, "mako.d.ts": DTS}, exits.WithRootFiles("main.ts"), exits.WithCompilerOptions(opts))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range project.Diagnostics(t.Context()) {
		t.Error(d.String())
	}
}
