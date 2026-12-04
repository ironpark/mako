package plugin

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

type JobKind = hostapi.JobKind
type JobStatus = hostapi.JobStatus

const (
	JobKindGit        = hostapi.JobKind_JOB_KIND_GIT
	JobKindForge      = hostapi.JobKind_JOB_KIND_FORGE
	JobKindAgentAsk   = hostapi.JobKind_JOB_KIND_AGENT_ASK
	JobKindAgentStart = hostapi.JobKind_JOB_KIND_AGENT_START
	JobKindDecision   = hostapi.JobKind_JOB_KIND_DECISION
	JobKindLayout     = hostapi.JobKind_JOB_KIND_LAYOUT

	JobPendingApproval = hostapi.JobStatus_JOB_STATUS_PENDING_APPROVAL
	JobRunning         = hostapi.JobStatus_JOB_STATUS_RUNNING
	JobCompleted       = hostapi.JobStatus_JOB_STATUS_COMPLETED
	JobFailed          = hostapi.JobStatus_JOB_STATUS_FAILED
)

const maxJobTagBytes = 512

func validateJobTag(tag string) error {
	if len(tag) > maxJobTagBytes || !utf8.ValidString(tag) {
		return hostErrorf(ErrInvalidArgument, "a tag is UTF-8 of at most %d bytes", maxJobTagBytes)
	}
	return nil
}

var jobPermissions = map[JobKind]string{
	JobKindGit: hostapi.PermGitWrite, JobKindForge: hostapi.PermForgeWrite,
	JobKindAgentAsk: hostapi.PermAgentsAsk, JobKindAgentStart: hostapi.PermSessionsWrite,
	JobKindDecision: hostapi.PermDecision, JobKindLayout: hostapi.PermLayoutWrite,
}

type JobOrigin struct {
	BlockID, Scope, InstanceID string
	MountGen                   uint64
}

// selectJobRecipient runs on the actor. nil selects the plugin-level job
// handler. An old origin cannot address a new mount with the same tab ID.
func selectJobRecipient(p *plugin, origin JobOrigin) *instance {
	handlers, ok := p.rt.(interface{ hasBlockOnEvent(string) bool })
	if !ok || origin.BlockID == "" || !handlers.hasBlockOnEvent(origin.BlockID) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	in := p.inst[instanceKeyOf(origin.BlockID, origin.Scope, origin.InstanceID)]
	if in == nil || !in.loaded || in.subs == 0 || in.mountGen != origin.MountGen {
		return nil
	}
	return in
}

type JobRecord struct {
	ID                               string
	Kind                             JobKind
	Status                           JobStatus
	Tag                              string
	Origin                           JobOrigin
	InstallID, AuthEpoch             uint64
	RequiredPerm                     string
	CreatedAt, StartedAt, FinishedAt time.Time
	Result                           proto.Message // the v2 result message for Kind, only on success
	ResultBytes                      int
	Err                              *HostError
	cancel                           context.CancelFunc
	delivered                        bool
}

func (j JobRecord) snapshot() JobRecord {
	j.Result = proto.Clone(j.Result)
	if j.Err != nil {
		e := *j.Err
		j.Err = &e
	}
	j.cancel = nil
	return j
}

type jobNotice struct {
	record JobRecord // snapshot of the transition; running may already be terminal at delivery
}

type jobRegistry struct {
	p                              *plugin
	mu                             sync.Mutex
	active, undelivered            map[string]*JobRecord
	history                        []*JobRecord // least recently read first
	historyBytes                   int
	historyLimit, historyByteLimit int
	terminalTTL                    time.Duration
	installID, authEpoch           uint64 // fence shared by all three stores
	now                            func() time.Time
	notices                        []*jobNotice
	wake                           chan struct{}
	stopped                        chan struct{}
	// The v2 actor installs its dispatcher here. A nil recipient addresses
	// the plugin-level topic.
	deliver func(*instance, JobRecord)
}

func jobRegistryFor(p *plugin) *jobRegistry {
	p.jobRegOnce.Do(func() {
		r := &jobRegistry{
			p: p, active: make(map[string]*JobRecord), undelivered: make(map[string]*JobRecord),
			installID: p.currentInstallID(), authEpoch: p.currentAuthEpoch(),
			historyLimit: 64, historyByteLimit: 2 << 20, terminalTTL: 15 * time.Minute,
			deliver: p.deliverJob, now: time.Now, wake: make(chan struct{}, 1), stopped: make(chan struct{}),
		}
		p.jobReg.Store(r)
		if !p.m.startWorker(r.run) {
			close(r.stopped)
		}
	})
	return p.jobReg.Load()
}

func (r *jobRegistry) run() {
	defer func() {
		r.purgeAll("plugin stopped")
		close(r.stopped)
	}()
	ack := make(chan bool, 1)
	drain := func() { ack <- r.drain() }
	for {
		r.p.mu.Lock()
		changed := r.p.changed
		r.p.mu.Unlock()
		r.mu.Lock()
		r.syncFenceLocked()
		pending := len(r.notices) != 0
		r.mu.Unlock()
		if pending {
			r.p.enqueueControl(drain)
			select {
			case <-r.p.done:
				return
			case <-r.p.m.ctx.Done():
				return
			case unavailable := <-ack:
				if !unavailable {
					continue
				}
			}
			// Wait for a state transition, including one during the drain.
			select {
			case <-r.p.done:
				return
			case <-r.p.m.ctx.Done():
				return
			case <-changed:
			}
			continue
		}
		select {
		case <-r.p.done:
			return
		case <-r.p.m.ctx.Done():
			return
		case <-changed:
		case <-r.wake:
		}
	}
}

func (r *jobRegistry) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *jobRegistry) enqueueLocked(j JobRecord) {
	j.cancel = nil
	r.notices = append(r.notices, &jobNotice{record: j})
	if len(r.notices) == 1 {
		r.signal()
	}
}

// drain runs one callback per actor turn, so competing host work can make
// progress. A terminal stays outside the LRU until its handler returns.
// The handler may itself query, cancel or submit jobs.
func (r *jobRegistry) drain() (retry bool) {
	r.mu.Lock()
	r.syncFenceLocked()
	if len(r.notices) == 0 {
		r.mu.Unlock()
		return false
	}
	n := r.notices[0]
	r.mu.Unlock()

	if r.authorized(&n.record) {
		if err := r.p.ensure(); err != nil {
			return true
		}
		// Starting a runtime may take time. Recheck before entering a handler.
		if r.authorized(&n.record) {
			r.deliver(selectJobRecipient(r.p, n.record.Origin), n.record.snapshot())
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncFenceLocked()
	// A purge can remove even the notice currently on the actor stack.
	if len(r.notices) == 0 || r.notices[0] != n {
		return false
	}
	r.notices[0] = nil
	r.notices = r.notices[1:]
	if len(r.notices) == 0 {
		r.notices = nil
	}
	if j := r.undelivered[n.record.ID]; j != nil && n.record.Status != JobRunning {
		delete(r.undelivered, j.ID)
		if r.authorized(j) {
			j.delivered = true
			r.history = append(r.history, j)
			r.historyBytes += j.ResultBytes
			r.trimLocked()
		}
	}
	return false
}

func (r *jobRegistry) authorized(j *JobRecord) bool {
	return r.p.hasGrant(j.RequiredPerm) && r.p.fencedAuth(j.InstallID, j.AuthEpoch)
}

// admit takes the guest invocation's fence even if unrelated authority has
// changed since dispatch. Direct host calls have already supplied authority
// at the caller and have no invocation token or block origin.
func (r *jobRegistry) admit(ctx context.Context, id string, kind JobKind, status JobStatus, tag string, cancel context.CancelFunc) error {
	p := r.p
	j := &JobRecord{ID: id, Kind: kind, Status: status, Tag: tag, RequiredPerm: jobPermissions[kind],
		InstallID: p.currentInstallID(), AuthEpoch: p.currentAuthEpoch(), cancel: cancel}
	token := tokenFromContext(ctx)
	if token != nil {
		inv, live := invocationFromContext(ctx)
		if !live || token.p != p {
			return context.Canceled
		}
		j.InstallID, j.AuthEpoch = inv.InstallID, inv.AuthEpoch
		j.Origin.BlockID, j.Origin.Scope, j.Origin.InstanceID = splitInstanceFull(inv.MountKey)
		j.Origin.MountGen = inv.MountGen
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-p.done:
		return errGone
	default:
	}
	if j.RequiredPerm == "" || id == "" || (status != JobRunning && status != JobPendingApproval) {
		return &HostError{Code: ErrInvalidArgument, Message: "invalid job admission"}
	}
	if r.lookupLocked(id) != nil {
		return &HostError{Code: ErrInvalidArgument, Message: "job ID already exists"}
	}
	if ctx.Err() != nil || p.m.ctx.Err() != nil || !p.fencedAuth(j.InstallID, j.AuthEpoch) {
		return context.Canceled
	}
	if token != nil && !r.authorized(j) {
		return &HostError{Code: ErrPermissionDenied}
	}
	j.CreatedAt = r.now()
	if status == JobRunning {
		j.StartedAt = j.CreatedAt
	}
	r.active[id] = j
	if status == JobRunning {
		r.enqueueLocked(*j)
	}
	return nil
}

func (r *jobRegistry) markRunning(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncFenceLocked()
	j := r.active[id]
	if j == nil || j.Status != JobPendingApproval || !r.authorized(j) {
		return false
	}
	j.Status, j.StartedAt = JobRunning, r.now()
	r.enqueueLocked(*j)
	return true
}

func (r *jobRegistry) commitTerminal(id string, status JobStatus, result proto.Message, hostErr *HostError) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncFenceLocked()
	j := r.active[id]
	if j == nil {
		return false
	}
	if !r.authorized(j) {
		r.discardActiveLocked(j)
		return false
	}
	switch status {
	case JobCompleted:
		if resultKind(result) != j.Kind || !result.ProtoReflect().IsValid() || hostErr != nil {
			return false
		}
	case JobFailed:
		if hostErr == nil || result != nil {
			return false
		}
	default:
		return false
	}
	r.finishLocked(j, status, result, hostErr)
	return true
}

func resultKind(result proto.Message) JobKind {
	switch result.(type) {
	case *hostapi.GitResult:
		return JobKindGit
	case *hostapi.ForgeResult:
		return JobKindForge
	case *hostapi.AgentAskResult:
		return JobKindAgentAsk
	case *hostapi.AgentStartResult:
		return JobKindAgentStart
	case *hostapi.DecisionResult:
		return JobKindDecision
	case *hostapi.LayoutResult:
		return JobKindLayout
	default:
		return 0
	}
}

func (r *jobRegistry) finishLocked(j *JobRecord, status JobStatus, result proto.Message, hostErr *HostError) {
	delete(r.active, j.ID)
	j.Status, j.FinishedAt, j.Result, j.Err = status, r.now(), proto.Clone(result), hostErr
	j.ResultBytes = proto.Size(result)
	if hostErr != nil {
		e := *hostErr
		e.Cause = nil // retain the bounded diagnostic, not the worker's object graph
		j.Err = &e
		j.ResultBytes += len(hostErr.Message) + len(hostErr.Reason) + len(hostErr.Code)
	}
	if j.cancel != nil {
		j.cancel()
	}
	j.cancel = nil
	r.undelivered[j.ID] = j
	r.enqueueLocked(*j)
}

func (p *plugin) finishJob(id string, result proto.Message, err *HostError) bool {
	r := jobRegistryFor(p)
	if err != nil {
		return r.commitTerminal(id, JobFailed, nil, err)
	}
	return r.commitTerminal(id, JobCompleted, result, nil)
}

func (j JobRecord) message() *hostapi.Job {
	job := &hostapi.Job{JobId: j.ID, Kind: j.Kind, Status: j.Status, Tag: j.Tag}
	if j.Origin.BlockID != "" {
		job.Origin = &hostapi.EventOrigin{BlockId: j.Origin.BlockID, InstanceId: j.Origin.InstanceID, Scope: j.Origin.Scope, MountGen: uint32(j.Origin.MountGen)}
	}
	if j.Err != nil {
		job.Error = hostapi.Classify(j.Err)
	}
	switch v := j.Result.(type) {
	case *hostapi.GitResult:
		job.Result = &hostapi.Job_Git{Git: v}
	case *hostapi.ForgeResult:
		job.Result = &hostapi.Job_Forge{Forge: v}
	case *hostapi.AgentAskResult:
		job.Result = &hostapi.Job_AgentAsk{AgentAsk: v}
	case *hostapi.AgentStartResult:
		job.Result = &hostapi.Job_AgentStart{AgentStart: v}
	case *hostapi.DecisionResult:
		job.Result = &hostapi.Job_Decision{Decision: v}
	case *hostapi.LayoutResult:
		job.Result = &hostapi.Job_Layout{Layout: v}
	}
	return job
}
func (p *plugin) deliverJob(in *instance, j JobRecord) {
	topic := "job.started"
	if j.Status == JobCompleted {
		topic = "job.completed"
	} else if j.Status == JobFailed {
		topic = "job.failed"
	}
	job := j.message()
	err := p.deliverEvent(in, BusEvent{ID: nonce(), Topic: topic, Scope: j.Origin.Scope, Origin: job.Origin, Payload: job}, false)
	if err != nil {
		p.m.cfg.Log.Warn("plugin job event failed", "plugin", p.id, "job", j.ID, "err", err)
	}
}
func (h *host) JobsListJobs(ctx context.Context, q *hostapi.ListJobsRequest) (*hostapi.ListJobsResponse, error) {
	records, err := jobRegistryFor(h.p).ListJobs(ctx, JobFilter{Kind: q.GetKind(), Status: q.GetStatus()})
	if err != nil {
		return nil, err
	}
	out := new(hostapi.ListJobsResponse)
	for _, j := range records {
		out.Jobs = append(out.Jobs, j.message())
	}
	return out, nil
}
func (h *host) JobsGetJob(ctx context.Context, q *hostapi.GetJobRequest) (*hostapi.GetJobResponse, error) {
	j, err := jobRegistryFor(h.p).GetJob(ctx, q.JobId)
	if err != nil {
		return nil, err
	}
	return &hostapi.GetJobResponse{Job: j.message()}, nil
}
func (h *host) JobsCancelJob(ctx context.Context, q *hostapi.CancelJobRequest) (*hostapi.CancelJobResponse, error) {
	j, err := jobRegistryFor(h.p).CancelJob(ctx, q.JobId)
	if err != nil {
		return nil, err
	}
	return &hostapi.CancelJobResponse{Job: j.message()}, nil
}

func (r *jobRegistry) trimLocked() {
	cutoff := r.now().Add(-r.terminalTTL)
	r.history = slices.DeleteFunc(r.history, func(j *JobRecord) bool {
		if j.FinishedAt.After(cutoff) {
			return false
		}
		r.historyBytes -= j.ResultBytes
		return true
	})
	for len(r.history) > r.historyLimit || r.historyBytes > r.historyByteLimit {
		r.historyBytes -= r.history[0].ResultBytes
		r.history[0] = nil
		r.history = r.history[1:]
	}
}

func (r *jobRegistry) lookupLocked(id string) *JobRecord {
	r.syncFenceLocked()
	r.trimLocked()
	if j := r.active[id]; j != nil {
		return j
	}
	if j := r.undelivered[id]; j != nil {
		return j
	}
	for i, j := range r.history {
		if j.ID == id {
			copy(r.history[i:], r.history[i+1:])
			r.history[len(r.history)-1] = j
			return j
		}
	}
	return nil
}

func (r *jobRegistry) GetJob(ctx context.Context, id string) (JobRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkCaller(ctx); err != nil {
		return JobRecord{}, err
	}
	j := r.lookupLocked(id)
	if j == nil || !r.authorized(j) {
		return JobRecord{}, &HostError{Code: ErrNotFound}
	}
	return j.snapshot(), nil
}

type JobFilter struct {
	Kind   JobKind
	Status JobStatus
}

func (r *jobRegistry) ListJobs(ctx context.Context, filter JobFilter) ([]JobRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkCaller(ctx); err != nil {
		return nil, err
	}
	r.syncFenceLocked()
	r.trimLocked()
	var out []JobRecord
	add := func(j *JobRecord) {
		if (filter.Kind == 0 || j.Kind == filter.Kind) && (filter.Status == 0 || j.Status == filter.Status) && r.authorized(j) {
			out = append(out, j.snapshot())
		}
	}
	for _, j := range r.active {
		add(j)
	}
	for _, j := range r.undelivered {
		add(j)
	}
	for _, j := range r.history {
		add(j)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (r *jobRegistry) checkCaller(ctx context.Context) error {
	select {
	case <-r.p.done:
		return &HostError{Code: ErrNotFound}
	default:
	}
	if r.p.m.ctx.Err() != nil {
		return &HostError{Code: ErrNotFound}
	}
	if t := tokenFromContext(ctx); t != nil {
		if _, live := invocationFromContext(ctx); !live || t.p != r.p {
			return &HostError{Code: ErrNotFound}
		}
	}
	return ctx.Err()
}

func (r *jobRegistry) CancelJob(ctx context.Context, id string) (JobRecord, error) {
	r.mu.Lock()
	if err := r.checkCaller(ctx); err != nil {
		r.mu.Unlock()
		return JobRecord{}, err
	}
	j := r.lookupLocked(id)
	if j == nil || !r.authorized(j) {
		r.mu.Unlock()
		return JobRecord{}, &HostError{Code: ErrNotFound}
	}
	waiting := false
	if r.active[id] != nil {
		waiting = r.cancelLocked(j, "the job was canceled")
	}
	out := j.snapshot()
	r.mu.Unlock()
	if waiting {
		r.p.status(func() {})
	}
	return out, nil
}

func (r *jobRegistry) cancelLocked(j *JobRecord, why string) bool {
	waiting := r.p.asks.take(j.ID) != nil
	r.finishLocked(j, JobFailed, nil, &HostError{Code: ErrCanceled, Message: why})
	return waiting
}

func (r *jobRegistry) abandon(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j := r.active[id]; j != nil {
		r.discardActiveLocked(j)
	}
}

func (r *jobRegistry) discardActiveLocked(j *JobRecord) {
	delete(r.active, j.ID)
	if j.cancel != nil {
		j.cancel()
	}
	r.p.asks.take(j.ID)
}

// purgeForRevocation keeps only jobs of the current authority. Taking both
// generations avoids canceling jobs admitted after a concurrent regrant.
func (r *jobRegistry) purgeForRevocation(installID, authEpoch uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.p.fencedAuth(installID, authEpoch) {
		r.advanceFenceLocked(installID, authEpoch)
	} else {
		r.syncFenceLocked()
	}
}

func (r *jobRegistry) syncFenceLocked() {
	r.advanceFenceLocked(r.p.currentInstallID(), r.p.currentAuthEpoch())
}

func (r *jobRegistry) advanceFenceLocked(installID, authEpoch uint64) {
	if installID == r.installID && authEpoch == r.authEpoch {
		return
	}
	r.clearLocked()
	r.installID, r.authEpoch = installID, authEpoch
}

func (r *jobRegistry) purgeAll(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
	r.p.m.cfg.Log.Debug("plugin job registry purged", "plugin", r.p.id, "reason", reason)
}

func (r *jobRegistry) clearLocked() {
	for _, j := range r.active {
		r.discardActiveLocked(j)
	}
	clear(r.undelivered)
	r.history, r.notices = nil, nil
	r.historyBytes = 0
}

func jobError(code, message string) *HostError {
	category := ErrInternal
	switch code {
	case "refused":
		category = ErrPermissionDenied
	case "timeout":
		category = ErrTimeout
	case "unavailable":
		category = ErrUnavailable
	case "canceled":
		category = ErrCanceled
	}
	return &HostError{Code: category, Reason: code, Message: message}
}
