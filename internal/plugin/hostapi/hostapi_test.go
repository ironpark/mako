package hostapi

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

type grants struct {
	live    string
	gesture GesturePolicy
}

func (grants) Has(permission string) bool { return permission != PermStorage }
func (g grants) Gesture(_ context.Context, token string) GesturePolicy {
	if token != g.live {
		return GesturePolicy_GESTURE_NONE
	}
	return g.gesture
}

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

func (testHandler) WindowCopyText(context.Context, *CopyTextRequest) (*CopyTextResponse, error) {
	return &CopyTextResponse{}, nil
}

func (testHandler) JobsListJobs(_ context.Context, req *ListJobsRequest) (*ListJobsResponse, error) {
	if req.GetKind() != JobKind_JOB_KIND_GIT || req.GetStatus() != JobStatus_JOB_STATUS_RUNNING {
		return nil, errors.New("wrong job filters")
	}
	return &ListJobsResponse{}, nil
}

func (testHandler) SessionsGetSession(context.Context, *GetSessionRequest) (*GetSessionResponse, error) {
	return &GetSessionResponse{Found: true, Session: &Session{Agent: "shell"}}, nil
}

func (testHandler) FilesReadFile(context.Context, *ReadFileRequest) (*ReadFileResponse, error) {
	return &ReadFileResponse{}, nil
}

// Run the generated SDK against the same dispatcher as the compiled component,
// including protojson's enum names and flattened oneof fields.
func TestV2QuickJSBindings(t *testing.T) {
	rt, err := qngg.New()
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx := t.Context()
	g := grants{}
	var serial int
	if err := rt.Set("beginInvocation", func(gesture bool) string {
		serial++
		g.live = fmt.Sprint(serial)
		g.gesture = GesturePolicy_GESTURE_NONE
		if gesture {
			g.gesture = GesturePolicy_GESTURE_LOCAL
		}
		return g.live
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Set("dispatch", func(method, request, token string) (string, error) {
		buf, err := DispatchJSON(ctx, g, testHandler{}, method, []byte(request), token)
		return string(buf), err
	}); err != nil {
		t.Fatal(err)
	}
	script := JS + `
const bridge = (name, req, token) => JSON.parse(dispatch(name, JSON.stringify(req), token));
const api = hostApi(bridge, beginInvocation(false));
function assert(ok, message) { if (!ok) throw new Error(message); }
for (const [run, code, reason, delay] of [
  [() => api.storage.getItem({key: "k"}), "permission-denied", "storage"],
  [() => api.log.write({level: "warn", message: "check budget"}), "rate-limited", "log_budget", 731],
  [() => api.window.copyText({text: "copy"}), "gesture-required", "gesture_required"],
  [() => api.git.draftText({}), "gesture-required", "local_gesture_required"],
]) {
  let error;
  try { await run(); } catch (e) { error = e; }
  assert(error instanceof api.Error && error.code === code && error.reason === reason &&
         error.retryAfterMs === delay, "expected " + code + ", got " + error);
}
const first = hostApi(bridge, beginInvocation(true));
await first.window.copyText({text: "first"});
let resume;
const detached = new Promise(resolve => { resume = resolve; })
    .then(() => first.window.copyText({text: "expired"}));
const current = hostApi(bridge, beginInvocation(true));
await current.window.copyText({text: "current"});
resume();
let denied;
try { await detached; } catch (e) { denied = e; }
assert(denied instanceof api.Error && denied.code === "gesture-required" &&
       denied.reason === "gesture_required", "detached promise reused the current gesture");
const {jobs} = await current.jobs.listJobs({kind: "git", status: "running"});
assert(Array.isArray(jobs) && jobs.length === 0, "missing empty job list");
const file = await current.files.readFile({});
assert(file.size === 0 && file.eof === false, "missing scalar defaults");
const {session} = await current.sessions.getSession({id: "shell"});
assert(session.agent === "shell" && !("status" in session) && !("state" in session),
       "shell session has unexpected enum values");
const runId = "9007199254740993";
const {jobId} = await current.forge.run({
  prCreate: {}, run_cancel: {}, runRerun: {runId: "raw"}, op: {kind: "run-rerun", value: {runId, failed: true}}
});
const {job} = await current.jobs.getJob({jobId});
assert(job.status === "completed" && job.result.kind === "forge" &&
       job.result.value.runId === runId, "wrong nested job result");
const event = decodePluginEvent({id:"e", jobCompleted:{
  kind:"JOB_KIND_FORGE", status:"JOB_STATUS_COMPLETED", forge:{runId}
}});
assert(event.topic === "job.completed" && event.payload.result.value.runId === runId &&
       !("jobCompleted" in event), "wrong event discriminator");
`
	v, err := rt.Eval(ctx, script, qngg.WithFilename("v2.mjs"), qngg.WithModule())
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
			_, e := Dispatch(t.Context(), grants{"live", tc.gesture}, nil, tc.name, "live", func(proto.Message) error { called = true; return errors.New("bad request") })
			if called != tc.decode || e.GetCode() != tc.code {
				t.Fatalf("decode=%t, error=%v", called, e)
			}
		})
	}
	_, e := Dispatch(t.Context(), grants{}, testHandler{}, "jobs.getJob", "", func(m proto.Message) error { m.(*GetJobRequest).JobId = "malformed"; return nil })
	if e.GetCode() != ErrorCode_ERROR_CODE_INTERNAL {
		t.Fatalf("completed job without result: %v", e)
	}
	for err, code := range map[error]ErrorCode{context.Canceled: ErrorCode_ERROR_CODE_CANCELED, context.DeadlineExceeded: ErrorCode_ERROR_CODE_TIMEOUT} {
		if Classify(fmt.Errorf("host: %w", err)).GetCode() != code {
			t.Errorf("classifying %v", err)
		}
	}
}

type runtimeError struct{ delay uint32 }

func (runtimeError) Error() string                   { return "diagnostic" }
func (runtimeError) HostErrorCode() string           { return "rate_limited" }
func (runtimeError) HostErrorReason() string         { return "log_budget" }
func (runtimeError) HostErrorMessage() string        { return "retry later" }
func (e runtimeError) HostErrorRetryAfterMs() uint32 { return e.delay }

func TestV2ClassifyStructuredError(t *testing.T) {
	for _, delay := range []uint32{0, 731} {
		got := Classify(fmt.Errorf("wrapped: %w", runtimeError{delay}))
		if got.Code != ErrorCode_ERROR_CODE_RATE_LIMITED || got.Reason != "log_budget" ||
			got.Message != "retry later" || got.GetRetryAfterMs() != delay || (got.RetryAfterMs == nil) != (delay == 0) {
			t.Errorf("delay %d: %v", delay, got)
		}
	}
}

func TestV2OptionalResponseEnums(t *testing.T) {
	sessions := []*Session{
		{Agent: "shell"}, {State: SessionState_SESSION_STATE_STOPPED.Enum()}, {State: SessionState_SESSION_STATE_EXITED.Enum()},
		{Status: SessionStatus_SESSION_STATUS_COMPACTING.Enum()}, {Status: SessionStatus_SESSION_STATUS_ERROR.Enum()},
	}
	for _, m := range []proto.Message{
		&ListSessionsResponse{Sessions: sessions}, &MeshServiceListSessionsResponse{Sessions: sessions},
		&GetSessionResponse{Found: true, Session: sessions[0]}, &ForgeBranchPullRequest{},
		&PluginEvent{Payload: &PluginEvent_SessionStatus{SessionStatus: &SessionStatusChange{}}},
	} {
		if err := validate(m.ProtoReflect()); err != nil {
			t.Errorf("%T: %v", m, err)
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
api.forge.run({op: {kind: "issue-create", value: {title: "Bug", body: "desc", labels: ["bug"], assignees: ["alice"]}}});
api.forge.run({op: {kind: "pr-draft", value: {number: 7, draft: true}}});
api.forge.run({op: {kind: "pr-edit", value: {number: 7, title: "New", body: "Body", labels: ["ux"], updateLabels: true}}});
api.git.run({op: "reset", commit: "HEAD~1", resetMode: "soft"});
api.git.run({op: "resolve-conflict", paths: ["a.txt"], conflictSide: "ours"});
// @ts-expect-error: hard reset is never permitted
api.git.run({op: "reset", commit: "HEAD~1", resetMode: "hard"});
async function checkMeta() {
  const st = await api.git.status({});
  const wtDirty: boolean | undefined = st.worktrees?.[0]?.dirty;
  const list = await api.forge.list({kind: "pr"});
  const item = list.items?.[0];
  const color: string | undefined = item?.labelColors?.["bug"];
  const count: number | undefined = item?.commentsCount;
  const assignees: string[] | undefined = item?.assignees;
  const review = item?.review;
  void [wtDirty, color, count, assignees, review];
}
void checkMeta;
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
