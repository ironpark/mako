package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The test owns the actor loop. Workers run normally, while the test can
// stop the actor exactly before (or during) a guest callback.
type jobTestRuntime struct {
	onEvent bool
	calls   []string
}

func (rt *jobTestRuntime) close()                      {}
func (rt *jobTestRuntime) hasBlockOnEvent(string) bool { return rt.onEvent }
func (rt *jobTestRuntime) invoke(_ context.Context, method string, args ...any) (string, error) {
	if method == "pluginEvents" {
		var events []json.RawMessage
		if err := json.Unmarshal([]byte(args[1].(string)), &events); err != nil {
			return "", err
		}
		for _, raw := range events {
			var ev hostapi.PluginEvent
			if err := protojson.Unmarshal(raw, &ev); err != nil {
				return "", err
			}
			for topic, meta := range hostapi.Topics {
				fd := ev.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(meta.Field))
				if ev.ProtoReflect().Has(fd) {
					rt.calls = append(rt.calls, topic)
				}
			}
		}
	}
	return "{}", nil
}

func newJobTestPlugin(t *testing.T, cfg Config) (*plugin, *jobRegistry) {
	t.Helper()
	cfg.DataDir = t.TempDir()
	m := New(cfg)
	t.Cleanup(m.shutdown)
	p := newPlugin(m, "jobs-test")
	m.plugins[p.id] = p
	var perms []string
	for _, perm := range jobPermissions {
		perms = append(perms, perm)
	}
	p.v = &version{man: &Manifest{Permissions: perms}}
	p.rt = &jobTestRuntime{}
	if err := m.grant.update(p.id, func(e *grantEntry) { e.Granted = perms }); err != nil {
		t.Fatal(err)
	}
	return p, jobRegistryFor(p)
}

func grantJobGesture(t *testing.T, p *plugin, perm string) context.Context {
	t.Helper()
	perms := []string{perm}
	p.v = &version{man: &Manifest{Permissions: perms}}
	if err := p.m.grant.update(p.id, func(e *grantEntry) { e.Granted = perms }); err != nil {
		t.Fatal(err)
	}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	t.Cleanup(revoke)
	return ctx
}

func runJobActorUntil(t *testing.T, p *plugin, done func() bool) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for !done() {
		select {
		case f := <-p.jobs:
			f()
		case <-p.mailbox.wakeCh:
			p.drainMailbox()
		case <-timeout:
			t.Fatal("timed out waiting for a job callback")
		}
	}
}

func requireMissingJob(t *testing.T, r *jobRegistry, id string) {
	t.Helper()
	_, err := r.GetJob(t.Context(), id)
	if e, ok := errors.AsType[*HostError](err); !ok || e.Code != ErrNotFound {
		t.Fatalf("GetJob(%q): %v", id, err)
	}
}

func admitGit(t *testing.T, r *jobRegistry, id string, status JobStatus) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	if err := r.admit(t.Context(), id, JobKindGit, status, "", cancel); err != nil {
		cancel()
		t.Fatal(err)
	}
	return ctx
}

func TestJobDeliveryBackpressure(t *testing.T) {
	t.Parallel()
	p, r := newJobTestPlugin(t, Config{})
	for range 32 {
		p.jobs <- func() {}
	}
	now := time.Unix(12345, 0)
	r.now = func() time.Time { return now }
	const count = 75
	var received []string
	r.deliver = func(_ *instance, ev JobRecord) {
		if ev.Status != JobCompleted {
			return
		}
		id := ev.ID
		j, err := r.GetJob(t.Context(), id)
		if err != nil || j.delivered {
			t.Errorf("job %s evicted or acknowledged during callback: %v", id, err)
		}
		received = append(received, id)
	}
	for i := range count {
		id := fmt.Sprint(i)
		admitGit(t, r, id, JobRunning)
		if !r.commitTerminal(id, JobCompleted, &hostapi.GitResult{Output: id}, nil) {
			t.Fatal("commit rejected", id)
		}
	}
	now = now.Add(16 * time.Minute)
	for i := range count {
		id := fmt.Sprint(i)
		j, err := r.GetJob(t.Context(), id)
		if err != nil || j.delivered || j.Result.(*hostapi.GitResult).Output != id {
			t.Fatalf("undelivered job %s: %+v, %v", id, j, err)
		}
	}
	jobs, err := r.ListJobs(t.Context(), JobFilter{Kind: JobKindGit, Status: JobCompleted})
	if err != nil || len(jobs) != count {
		t.Fatalf("before delivery: %d jobs, %v", len(jobs), err)
	}
	runJobActorUntil(t, p, func() bool { return len(received) == count })
	for i, id := range received {
		if id != fmt.Sprint(i) {
			t.Fatalf("delivery %d = %s", i, id)
		}
	}
	requireMissingJob(t, r, "0") // expired only after acknowledgement
}

func TestJobHistoryBounds(t *testing.T) {
	t.Parallel()
	p, r := newJobTestPlugin(t, Config{})
	now := time.Unix(12345, 0)
	r.now = func() time.Time { return now }
	add := func(id, output string) {
		admitGit(t, r, id, JobRunning)
		if !r.commitTerminal(id, JobCompleted, &hostapi.GitResult{Output: output}, nil) {
			t.Fatal("commit rejected", id)
		}
		runJobActorUntil(t, p, func() bool { j, err := r.GetJob(t.Context(), id); return err == nil && j.delivered })
	}
	for i := range 64 {
		add(fmt.Sprint(i), "ok")
	}
	if _, err := r.GetJob(t.Context(), "0"); err != nil {
		t.Fatal(err)
	}
	add("64", "ok")
	requireMissingJob(t, r, "1") // Get refreshed 0's LRU position
	if _, err := r.GetJob(t.Context(), "0"); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("B", 1<<20)
	add("large", big)
	add("large2", big)
	requireMissingJob(t, r, "large")
	jobs, err := r.ListJobs(t.Context(), JobFilter{})
	if err != nil || len(jobs) != 1 || jobs[0].ID != "large2" {
		t.Fatalf("byte cap retained %d jobs: %v", len(jobs), err)
	}
	jobs[0].Result.(*hostapi.GitResult).Output = "changed by reader"
	j, err := r.GetJob(t.Context(), "large2")
	if err != nil || j.Result.(*hostapi.GitResult).Output != big {
		t.Fatal("mutable result escaped registry", err)
	}
	now = now.Add(15 * time.Minute)
	requireMissingJob(t, r, "large2")
}

func TestJobAuthorityChanges(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"deny-regrant", "disown"} {
		t.Run(action, func(t *testing.T) {
			p, r := newJobTestPlugin(t, Config{})
			admitGit(t, r, "history", JobRunning)
			r.commitTerminal("history", JobCompleted, &hostapi.GitResult{}, nil)
			runJobActorUntil(t, p, func() bool { j, _ := r.GetJob(t.Context(), "history"); return j.delivered })
			admitGit(t, r, "undelivered", JobRunning)
			delivered := false
			r.deliver = func(_ *instance, ev JobRecord) {
				if ev.ID == "undelivered" && ev.Status == JobCompleted {
					delivered = true
				}
			}
			r.commitTerminal("undelivered", JobCompleted, &hostapi.GitResult{}, nil)
			pending := admitGit(t, r, "pending", JobPendingApproval)
			running := admitGit(t, r, "running", JobRunning)
			before := p.currentInstallID()
			act := func(op string) {
				if _, err := p.m.Act(t.Context(), &protocol.PluginAction{PluginId: p.id, Op: op}); err != nil {
					t.Fatal(err)
				}
			}
			switch action {
			case "deny-regrant":
				act(protocol.PluginDeny)
				act(protocol.PluginGrant)
				if p.currentInstallID() != before {
					t.Fatal("test changed installation")
				}
			case "disown":
				if err := p.disown(); err != nil {
					t.Fatal(err)
				}
				act(protocol.PluginGrant)
				if p.currentInstallID() == before {
					t.Fatal("install ID survived disown")
				}
			}
			if pending.Err() == nil || running.Err() == nil {
				t.Fatal("workers survived purge")
			}
			if r.markRunning("pending") || r.commitTerminal("running", JobCompleted, &hostapi.GitResult{Output: "late"}, nil) {
				t.Fatal("stale job transition succeeded")
			}
			for _, id := range []string{"pending", "running", "history", "undelivered"} {
				requireMissingJob(t, r, id)
			}
			jobs, err := r.ListJobs(t.Context(), JobFilter{})
			if err != nil || len(jobs) != 0 {
				t.Fatalf("purged jobs: %v, %v", jobs, err)
			}
			r.drain()
			if delivered {
				t.Fatal("pre-revocation result reached new authority")
			}
			admitGit(t, r, "fresh", JobRunning)
			if !r.commitTerminal("fresh", JobCompleted, &hostapi.GitResult{}, nil) {
				t.Fatal("fresh authority could not commit")
			}
		})
	}
}

func TestCancelJobLinearizesWithWorker(t *testing.T) {
	t.Parallel()
	_, r := newJobTestPlugin(t, Config{})
	for i := range 100 {
		id := fmt.Sprint(i)
		admitGit(t, r, id, JobRunning)
		committed := make(chan bool, 1)
		done := func() { committed <- r.commitTerminal(id, JobCompleted, &hostapi.GitResult{Output: "ok"}, nil) }
		switch i % 3 {
		case 0:
			done() // completion wins
		case 1:
			go done() // contenders race for the same job
		}
		first, err := r.CancelJob(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if i%3 == 2 {
			done()
		} // cancellation wins
		won := <-committed
		again, err := r.CancelJob(t.Context(), id)
		if err != nil || first.Status != again.Status || first.FinishedAt != again.FinishedAt {
			t.Fatal("cancel changed committed state", err)
		}
		if won {
			if again.Status != JobCompleted || again.Result.(*hostapi.GitResult).Output != "ok" {
				t.Fatal("lost committed result")
			}
		} else if again.Status != JobFailed || again.Err.Code != ErrCanceled || again.Result != nil {
			t.Fatal("lost cancellation")
		}
	}
}

func TestJobOriginRecipient(t *testing.T) {
	t.Parallel()
	p, r := newJobTestPlugin(t, Config{})
	origin := JobOrigin{BlockID: "ui", Scope: "project:sample", InstanceID: "tab2", MountGen: 5}
	key := instanceKeyOf(origin.BlockID, origin.Scope, origin.InstanceID)
	in := &instance{key: key, id: "ui", scopeKey: origin.Scope, instID: "tab2", mountGen: 5, loaded: true, subs: 1}
	p.inst[key] = in
	ctx, finish := p.bindInvocation(t.Context(), invocationContext{MountKey: key, MountGen: 5})
	if err := r.admit(ctx, "request", JobKindAgentAsk, JobPendingApproval, "review", nil); err != nil {
		t.Fatal(err)
	}
	finish()
	j, err := r.GetJob(t.Context(), "request")
	if err != nil || j.Origin != origin || j.Tag != "review" {
		t.Fatalf("record lost invocation origin: %+v, %v", j, err)
	}
	rt := p.rt.(*jobTestRuntime)
	rt.onEvent = true
	var recipients []*instance
	var states []JobStatus
	r.deliver = func(to *instance, ev JobRecord) {
		recipients = append(recipients, to)
		states = append(states, ev.Status)
		if ev.Status == JobRunning && ev.Result != nil {
			t.Fatal("started event carried a terminal result")
		}
	}

	if !r.markRunning(j.ID) || !r.commitTerminal(j.ID, JobCompleted, &hostapi.AgentAskResult{Output: "ok"}, nil) {
		t.Fatal("transitions failed")
	}
	runJobActorUntil(t, p, func() bool { return len(recipients) >= 2 })
	if !slices.Equal(recipients, []*instance{in, in}) || !slices.Equal(states, []JobStatus{JobRunning, JobCompleted}) {
		t.Fatalf("live origin received %v, states %v", recipients, states)
	}
	for i, change := range []func(){func() { in.subs = 0 }, func() { in.mountGen++ }, func() { in.loaded = false }, func() { rt.onEvent = false }} {
		in.subs, in.mountGen, in.loaded, rt.onEvent = 1, 5, true, true
		id := fmt.Sprintf("fallback-%d", i)
		ctx, finish := p.bindInvocation(t.Context(), invocationContext{MountKey: key, MountGen: 5})
		err := r.admit(ctx, id, JobKindAgentAsk, JobRunning, "", nil)
		finish()
		if err != nil {
			t.Fatal(err)
		}
		r.commitTerminal(id, JobCompleted, &hostapi.AgentAskResult{}, nil)
		change() // closes or replaces the origin after commit, before delivery
		before := len(recipients)
		runJobActorUntil(t, p, func() bool { return len(recipients) == before+2 })
		if len(recipients) != before+2 || recipients[before] != nil || recipients[before+1] != nil {
			t.Fatal("expected one plugin-level delivery", recipients)
		}
	}
}

func TestJobServicesUnderBackpressure(t *testing.T) {
	t.Parallel()
	git := newFakeGitHost()
	git.allowed[GitTarget{Path: "/repo"}] = true
	layout := &fakeLayout{answer: make(chan error, 1)}
	p, r := newJobTestPlugin(t, Config{Git: git, Forge: &fakeForgeActions{}, Asks: &fakeAsks{choices: []AgentChoice{{Agent: "a", Askable: true}}},
		Agents: &fakeAgents{}, Decisions: &fakeDecisions{status: DecisionStatus{Available: true}}, Layout: layout,
		Projects: func() []ProjectRoots { return []ProjectRoots{{ID: "p", Roots: []string{"/repo"}}} }})
	p.read = true
	h := &host{p: p}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	defer revoke()
	for range cap(p.jobs) {
		p.jobs <- func() {}
	}
	target := &hostapi.GitTarget{Path: "/repo"}
	g, err := h.GitRun(ctx, &hostapi.GitServiceRunRequest{Target: target, Tag: "git", Op: hostapi.GitOperation_GIT_OPERATION_FETCH})
	if err != nil {
		t.Fatal(err)
	}
	f, err := h.ForgeRun(ctx, &hostapi.ForgeServiceRunRequest{Target: target, Tag: "forge", Op: &hostapi.ForgeServiceRunRequest_RunRerun{RunRerun: &hostapi.ForgeRunRerun{RunId: "46100334498"}}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.AgentsAskAgent(ctx, &hostapi.AskAgentRequest{Agent: "a", Project: "p", Prompt: "ask", Tag: "agent-ask"})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.answerAgent(a.JobId, protocol.PluginAllowAgent, protocol.AgentOnce); err != nil {
		t.Fatal(err)
	}
	s, err := h.MessagesStartAgent(ctx, &hostapi.StartAgentRequest{Agent: "a", Project: "p", Root: "/repo", Prompt: "start", Tag: "agent-start"})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.answerAgent(s.JobId, protocol.PluginAllowAgent, protocol.AgentOnce); err != nil {
		t.Fatal(err)
	}
	d, err := h.DecisionSubmit(ctx, &hostapi.SubmitRequest{RequestJson: "{}", Tag: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := h.LayoutPatchLayout(ctx, &hostapi.PatchLayoutRequest{Ops: "[]", Tag: "layout"})
	if err != nil {
		t.Fatal(err)
	}
	lj, err := r.GetJob(ctx, l.JobId)
	if err != nil || lj.Status != JobPendingApproval {
		t.Fatal("layout marked running before approval", lj, err)
	}
	jobs := inspectForTest(t, p).GetJobs()
	if len(jobs) != 6 {
		t.Fatalf("inspected %d jobs, want 6", len(jobs))
	}
	for _, j := range jobs {
		if j.Tag != j.Kind {
			t.Errorf("inspected %s job with tag %q, want %q", j.Kind, j.Tag, j.Kind)
		}
	}
	layout.answer <- nil

	ids := []string{g.JobId, f.JobId, a.JobId, s.JobId, d.JobId, l.JobId}
	for deadline := time.Now().Add(5 * time.Second); ; {
		records, err := r.ListJobs(ctx, JobFilter{Status: JobCompleted})
		if err != nil {
			t.Fatal(err)
		}
		if len(records) == len(ids) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d jobs committed with actor paused", len(records))
		}
		time.Sleep(time.Millisecond)
	}
	check := func(id string) JobRecord {
		j, err := r.GetJob(ctx, id)
		if err != nil || j.delivered {
			t.Fatalf("job %s: %+v, %v", id, j, err)
		}
		return j
	}
	if check(g.JobId).Result.(*hostapi.GitResult).Output != "ran fetch" || check(f.JobId).Result.(*hostapi.ForgeResult).RunId != "46100334498" ||
		check(s.JobId).Result.(*hostapi.AgentStartResult).SessionId != "child1" || check(a.JobId).Result.(*hostapi.AgentAskResult).Output != "ok" ||
		check(d.JobId).Result.(*hostapi.DecisionResult).ResponseJson != "{\"answers\":{}}" || check(l.JobId).Result.(*hostapi.LayoutResult).Revision != "7.0.n" ||
		!check(l.JobId).StartedAt.IsZero() {
		t.Fatal("wrong typed result or invented layout start")
	}
	rt := p.rt.(*jobTestRuntime)
	want := []string{}
	for _, id := range ids {
		want = append(want, "job.completed")
		if !check(id).StartedAt.IsZero() {
			want = append(want, "job.started")
		}
	}
	runJobActorUntil(t, p, func() bool { return len(rt.calls) >= len(want) })
	slices.Sort(rt.calls)
	slices.Sort(want)
	if !slices.Equal(rt.calls, want) {
		t.Fatalf("job callbacks %v, want %v", rt.calls, want)
	}
}

func TestJobWorkerReleasesSaturatedQueueOnStop(t *testing.T) {
	t.Parallel()
	p, r := newJobTestPlugin(t, Config{})
	for range cap(p.jobs) {
		p.jobs <- func() {}
	}
	running := admitGit(t, r, "active", JobRunning)
	admitGit(t, r, "done", JobRunning)
	r.commitTerminal("done", JobCompleted, &hostapi.GitResult{Output: "old"}, nil)
	close(p.done)
	select {
	case <-running.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("worker waited for an actor slot after stop")
	}
	select {
	case <-r.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped plugin did not shut down its job registry")
	}
	requireMissingJob(t, r, "done")
}

func FuzzJobTransitions(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4})
	f.Add([]byte{2, 0, 1, 3})
	f.Add([]byte{1, 3, 2})
	f.Fuzz(func(t *testing.T, steps []byte) {
		_, r := newJobTestPlugin(t, Config{})
		admitGit(t, r, "job", JobPendingApproval)
		want := JobPendingApproval
		for _, step := range steps[:min(len(steps), 64)] {
			active := want == JobPendingApproval || want == JobRunning
			switch step % 5 {
			case 0:
				if ok := r.markRunning("job"); ok != (want == JobPendingApproval) {
					t.Fatal("invalid approval transition")
				} else if ok {
					want = JobRunning
				}
			case 1:
				if ok := r.commitTerminal("job", JobCompleted, &hostapi.GitResult{}, nil); ok != active {
					t.Fatal("invalid completion transition")
				} else if ok {
					want = JobCompleted
				}
			case 2:
				if _, err := r.CancelJob(t.Context(), "job"); err != nil {
					t.Fatal(err)
				}
				if active {
					want = JobFailed
				}
			case 3:
				if ok := r.commitTerminal("job", JobFailed, nil, &HostError{Code: ErrInternal}); ok != active {
					t.Fatal("invalid failure transition")
				} else if ok {
					want = JobFailed
				}
			case 4:
				if r.commitTerminal("job", JobCompleted, &hostapi.LayoutResult{}, nil) {
					t.Fatal("git accepted a layout result")
				}
			}
			j, err := r.GetJob(t.Context(), "job")
			if err != nil || j.Status != want || (j.Result != nil) != (want == JobCompleted) || (j.Err != nil) != (want == JobFailed) {
				t.Fatalf("steps %v: %+v, %v", steps, j, err)
			}
		}
	})
}

func TestJobDeliveryAfterDisownWithOutstandingControl(t *testing.T) {
	t.Parallel()
	p, r := newJobTestPlugin(t, Config{})
	admitGit(t, r, "old", JobRunning)
	if !r.commitTerminal("old", JobCompleted, &hostapi.GitResult{}, nil) {
		t.Fatal("initial completion refused")
	}
	select {
	case <-p.mailbox.wakeCh: // the worker now expects an acknowledgement
		p.mailbox.signal() // leave the queued control runnable
	case <-time.After(5 * time.Second):
		t.Fatal("worker never scheduled a drain")
	}
	if err := p.disown(); err != nil {
		t.Fatal(err)
	}
	requireMissingJob(t, r, "old")
	if err := p.m.grant.update(p.id, func(e *grantEntry) { e.Granted = p.v.man.Permissions }); err != nil {
		t.Fatal(err)
	}
	p.rt = &jobTestRuntime{}
	delivered := false
	admitGit(t, r, "new", JobRunning)
	r.deliver = func(_ *instance, ev JobRecord) {
		if ev.ID == "new" && ev.Status == JobCompleted {
			delivered = true
		}
	}
	if !r.commitTerminal("new", JobCompleted, &hostapi.GitResult{}, nil) {
		t.Fatal("replacement completion refused")
	}
	runJobActorUntil(t, p, func() bool { return delivered })
}

func TestBlockedPluginPurgesJobsAndMailbox(t *testing.T) {
	t.Parallel()
	inst := &quietInstalls{}
	p, r := newJobTestPlugin(t, Config{Installs: inst})
	ctx := admitGit(t, r, "active", JobRunning)
	admitGit(t, r, "finished", JobRunning)
	r.commitTerminal("finished", JobCompleted, &hostapi.GitResult{}, nil)
	if !p.enqueueMailboxEvent(BusEvent{Topic: "job.completed", Payload: &hostapi.Job{JobId: "finished"}}, true, func(BusEvent) error { return nil }) {
		t.Fatal("mailbox admission failed")
	}
	inst.block("withdrawn")
	p.restand()
	if ctx.Err() != context.Canceled || p.mailbox.snapshotStats().QueuedCount != 0 {
		t.Fatal("blocked plugin retained work")
	}
	requireMissingJob(t, r, "active")
	requireMissingJob(t, r, "finished")
}

type canceledStartHost struct {
	fakeAgents
	starting chan struct{}
}

func (a *canceledStartHost) Start(ctx context.Context, _ string, _ AgentStart) (string, error) {
	close(a.starting)
	<-ctx.Done()
	return "child-late", nil
}
func TestCanceledStartStopsChild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		agents := &canceledStartHost{starting: make(chan struct{})}
		p, r := newJobTestPlugin(t, Config{Agents: agents})
		ask := &agentAsk{id: "start"}
		if err := p.admitAgentJob(t.Context(), ask, JobKindAgentStart); err != nil {
			t.Fatal(err)
		}
		p.startApprovedAgent(ask)
		<-agents.starting
		if _, err := r.CancelJob(t.Context(), ask.id); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !slices.Equal(agents.stopped, []string{p.id + ":child-late"}) {
			t.Fatalf("stopped children %v", agents.stopped)
		}
	})
}

func TestJobWorkerParksUntilPluginAvailable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p, r := newJobTestPlugin(t, Config{})
		p.rt = nil
		if err := p.m.grant.update(p.id, func(g *grantEntry) { g.Disabled = true }); err != nil {
			t.Fatal(err)
		}
		admitGit(t, r, "parked", JobRunning)
		var delivered bool
		r.deliver = func(_ *instance, ev JobRecord) {
			if ev.ID == "parked" && ev.Status == JobCompleted {
				delivered = true
			}
		}
		r.commitTerminal("parked", JobCompleted, &hostapi.GitResult{}, nil)
		synctest.Wait()
		p.drainMailbox()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if pendingControls(p) != 0 || delivered {
			t.Fatal("disabled plugin retried without a state change")
		}
		if err := p.m.grant.update(p.id, func(g *grantEntry) { g.Disabled = false }); err != nil {
			t.Fatal(err)
		}
		p.rt = &jobTestRuntime{}
		p.status(func() { p.running = true })
		synctest.Wait()
		p.drainMailbox()
		synctest.Wait()
		p.drainMailbox()
		if !delivered {
			t.Fatal("status change did not resume job delivery")
		}
	})
}
