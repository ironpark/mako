package sessionstore

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

// Sentinel errors returned by Exec / ExecRef capability checks.
var (
	ErrExecInvalid    = errors.New("sessionstore: invalid or missing exec handle")
	ErrExecEnded      = errors.New("sessionstore: exec generation has ended")
	ErrExecSuperseded = errors.New("sessionstore: exec generation was superseded")
	ErrExecScope      = errors.New("sessionstore: insufficient exec scope")
	ErrRunNotActive   = errors.New("sessionstore: session run is not active")
)

// ExecScope defines the 3-stage monotonic execution authority granted to a
// process/transport generation (Invariant I8):
//
//   - ScopeProbe: negotiation probes (e.g. ACP protocol version probing). Zero
//     external daemon/MCP/catalog/spawn authority.
//   - ScopeBootstrap: selected process/transport before CommitRun. Permits
//     session-local handshake and Run* sinks (RunBindConversation, RunSetHint,
//     RunReportProvider), but rejects external Spawn/Ask/catalog refresh.
//   - ScopeLive: committed live session (or replacement PID minted during live
//     Session.Restart). Full execution authority.
type ExecScope uint8

const (
	ScopeProbe ExecScope = iota
	ScopeBootstrap
	ScopeLive
)

func (sc ExecScope) String() string {
	switch sc {
	case ScopeProbe:
		return "probe"
	case ScopeBootstrap:
		return "bootstrap"
	case ScopeLive:
		return "live"
	default:
		return fmt.Sprintf("scope(%d)", sc)
	}
}

// ExecOrigin captures the immutable authority origin bound to an *Exec at
// creation time (closing #187-3 TOCTOU on parent sandbox floor and lineage).
type ExecOrigin struct {
	SandboxFloor string
	ParentID     string
	ParentNodeID string
}

// Exec represents a single live process or transport generation owned by a Run
// (Invariant I7). Execution authority is bound to *Exec pointer identity and a
// one-way atomic ended flag—never a numeric counter.
type Exec struct {
	store  *Store
	run    *Run
	coreID string
	origin ExecOrigin
	scope  atomic.Uint32
	ended  atomic.Bool
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// Run returns the owning *Run for this Exec.
func (e *Exec) Run() *Run {
	if e == nil {
		return nil
	}
	return e.run
}

// SessionID returns the session ID this Exec belongs to.
func (e *Exec) SessionID() string {
	if e == nil || e.run == nil {
		return ""
	}
	return e.run.sessionID
}

// CoreID returns the mako-core write-ahead RunID / CodexRunID bound to this Exec.
func (e *Exec) CoreID() string {
	if e == nil {
		return ""
	}
	return e.coreID
}

// Origin returns the immutable ExecOrigin captured when this Exec was minted.
func (e *Exec) Origin() ExecOrigin {
	if e == nil {
		return ExecOrigin{}
	}
	return e.origin
}

// Scope returns the Exec's current monotonic ExecScope.
func (e *Exec) Scope() ExecScope {
	if e == nil {
		return ScopeProbe
	}
	return ExecScope(e.scope.Load())
}

// Ended reports whether this Exec has been retired via EndExec.
func (e *Exec) Ended() bool {
	if e == nil {
		return true
	}
	return e.ended.Load()
}

// Active reports whether e is still the current, non-ended Exec of its
// session's active Run.
func (e *Exec) Active() bool {
	return e.Ref().Active()
}

// Ref returns an unforgeable ExecRef capability referencing e.
func (e *Exec) Ref() ExecRef {
	return ExecRef{e: e}
}

// PromoteScope monotonically promotes e's scope (e.g. ScopeProbe -> ScopeBootstrap
// or ScopeBootstrap -> ScopeLive). It never demotes, and returns false if e has
// ended or is no longer the current Exec of its active Run.
func (e *Exec) PromoteScope(target ExecScope) bool {
	if e == nil || e.store == nil || e.run == nil || e.ended.Load() {
		return false
	}
	s := e.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.ended.Load() || s.runs[e.run.sessionID] != e.run || e.run.exec != e {
		return false
	}
	cur := ExecScope(e.scope.Load())
	if target > cur {
		e.scope.Store(uint32(target))
	}
	return true
}

// ExecRef is an unforgeable capability handle held by meta prompt hosts,
// catalog limiters, and session callbacks/tokens (Invariants I7, I8).
type ExecRef struct {
	e *Exec
}

// IsZero reports whether r holds no *Exec handle.
func (r ExecRef) IsZero() bool { return r.e == nil }

// Equal reports whether r and other reference the exact same *Exec generation.
func (r ExecRef) Equal(other ExecRef) bool {
	return r.e != nil && r.e == other.e
}

// Check enforces the necessary and sufficient authority condition:
//
//	runs[id] == e.run && e.run.exec == e && !e.ended && e.scope >= minScope
func (r ExecRef) Check(minScope ExecScope) error {
	e := r.e
	if e == nil || e.store == nil || e.run == nil {
		return ErrExecInvalid
	}
	if e.ended.Load() {
		return ErrExecEnded
	}
	s := e.store
	s.mu.RLock()
	curRun := s.runs[e.run.sessionID]
	current := curRun == e.run && curRun.exec == e && !e.ended.Load()
	sc := ExecScope(e.scope.Load())
	s.mu.RUnlock()
	if !current {
		return ErrExecEnded
	}
	if sc < minScope {
		return fmt.Errorf("%w: scope %s < required %s", ErrExecScope, sc, minScope)
	}
	return nil
}

// Active reports whether r references the current, non-ended Exec of its
// session's active Run (at any scope).
func (r ExecRef) Active() bool {
	return r.Check(ScopeProbe) == nil
}

// mergeExecFloor combines an existing sandbox mode with a session/record floor
// without falsely tightening "workspace-ssh" when one side is unset ("").
func mergeExecFloor(base, extra string) string {
	switch {
	case base == "":
		return extra
	case extra == "":
		return base
	default:
		return MonotonicSandbox(base, extra)
	}
}

type execValueContext struct {
	context.Context
	values context.Context
}

func (c *execValueContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.values.Value(key)
}

type execJoinedContext struct {
	context.Context
	execCtx context.Context
}

func (c *execJoinedContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	return c.execCtx.Err()
}

// Context derives a context from parent that is cancelled immediately when
// EndExec retires r's *Exec (or immediately if r is already inactive/zero).
func (r ExecRef) Context(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	e := r.e
	if e == nil || e.ctx == nil {
		ctx, cancel := context.WithCancelCause(parent)
		cancel(ErrExecInvalid)
		return ctx, func() { cancel(nil) }
	}
	if parent.Done() == nil {
		// Parent has no cancellation/deadline: derive directly from e.ctx so
		// e.cancel(cause) closes Done() synchronously without spawning a goroutine.
		ctx, cancel := context.WithCancelCause(e.ctx)
		if !r.Active() {
			cause := context.Cause(e.ctx)
			if cause == nil {
				cause = ErrExecEnded
			}
			cancel(cause)
		}
		if parent != context.Background() && parent != context.TODO() {
			return &execValueContext{Context: ctx, values: parent}, func() { cancel(nil) }
		}
		return ctx, func() { cancel(nil) }
	}
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(e.ctx, func() {
		cause := context.Cause(e.ctx)
		if cause == nil {
			cause = ErrExecEnded
		}
		cancel(cause)
	})
	if !r.Active() {
		stop()
		cause := context.Cause(e.ctx)
		if cause == nil {
			cause = ErrExecEnded
		}
		cancel(cause)
		return ctx, func() { cancel(nil) }
	}
	return &execJoinedContext{Context: ctx, execCtx: e.ctx}, func() {
		stop()
		cancel(nil)
	}
}

// Origin returns the immutable ExecOrigin snapshotted when this Exec was minted.
// Origin remains readable even after EndExec, EndRun, or parent deletion so
// in-flight or already-checked callers never lose their sandbox floor.
func (r ExecRef) Origin() ExecOrigin {
	if r.e == nil {
		return ExecOrigin{}
	}
	return r.e.origin
}

// Run returns the owning *Run, or nil for a zero ExecRef.
func (r ExecRef) Run() *Run {
	if r.e == nil {
		return nil
	}
	return r.e.run
}

// SessionID returns the session ID bound to this ExecRef, or "" if zero.
func (r ExecRef) SessionID() string {
	if r.e == nil {
		return ""
	}
	return r.e.SessionID()
}

// CoreID returns the core RunID bound to this ExecRef, or "" if zero.
func (r ExecRef) CoreID() string {
	if r.e == nil {
		return ""
	}
	return r.e.coreID
}

// Scope returns the current ExecScope of the referenced *Exec.
func (r ExecRef) Scope() ExecScope {
	if r.e == nil {
		return ScopeProbe
	}
	return r.e.Scope()
}

// BeginExec atomically retires any prior r.exec (cancelling its context BEFORE
// installing the replacement) and mints a fresh *Exec handle on r with the
// given scope, coreID, and monotonically ratcheted immutable ExecOrigin.
//
// Fails if r is nil, no longer the active Run for its session, or is in
// PhaseStopping/PhaseClosing.
func (s *Store) BeginExec(r *Run, scope ExecScope, coreID string, origin ExecOrigin) (*Exec, error) {
	if r == nil {
		return nil, ErrExecInvalid
	}
	for {
		s.mu.Lock()
		if s.runs[r.sessionID] != r {
			s.mu.Unlock()
			return nil, ErrRunNotActive
		}
		if r.persist.Phase == PhaseStopping || r.persist.Phase == PhaseClosing {
			s.mu.Unlock()
			return nil, ErrRunNotActive
		}
		// Atomically detach and mark any prior Exec ended BEFORE cancelling
		// it outside s.mu, ensuring prior cancellation completes before the
		// replacement *Exec is installed and returned (Invariant I7).
		if prev := r.exec; prev != nil {
			prev.ended.Store(true)
			r.exec = nil
			prevCancel := prev.cancel
			s.mu.Unlock()
			if prevCancel != nil {
				prevCancel(ErrExecSuperseded)
			}
			continue
		}

		effOrigin := origin
		effOrigin.SandboxFloor = mergeExecFloor(r.persist.Launch.Sandbox, effOrigin.SandboxFloor)
		if rec := s.records[r.sessionID]; rec != nil {
			effOrigin.SandboxFloor = mergeExecFloor(rec.Def.Sandbox, effOrigin.SandboxFloor)
			if effOrigin.ParentID == "" {
				effOrigin.ParentID = rec.Def.ParentID
			}
			if effOrigin.ParentNodeID == "" {
				effOrigin.ParentNodeID = rec.Def.ParentNodeID
			}
		}
		if effOrigin.ParentID == "" {
			effOrigin.ParentID = r.persist.Launch.ParentID
		}
		if effOrigin.ParentNodeID == "" {
			effOrigin.ParentNodeID = r.persist.Launch.ParentNodeID
		}

		ectx, cancel := context.WithCancelCause(context.Background())
		next := &Exec{
			store:  s,
			run:    r,
			coreID: coreID,
			origin: effOrigin,
			ctx:    ectx,
			cancel: cancel,
		}
		next.scope.Store(uint32(scope))
		r.exec = next
		s.mu.Unlock()
		return next, nil
	}
}

// BeginExecWithCommit retires any prior Exec on r, durably persists any
// write-ahead ExecState update (e.g. a new mako-core RunID) via COW Commit
// BEFORE minting and installing the new *Exec (Invariants I4, I7).
func (s *Store) BeginExecWithCommit(r *Run, scope ExecScope, coreID string, origin ExecOrigin, persistFn func(*ExecState)) (*Exec, error) {
	if r == nil {
		return nil, ErrExecInvalid
	}
	// Retire any prior Exec before attempting the write-ahead commit.
	s.EndRunExec(r, ErrExecSuperseded)
	if persistFn != nil {
		accepted, err := s.RunSetExec(r, persistFn)
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, ErrRunNotActive
		}
	}
	return s.BeginExec(r, scope, coreID, origin)
}

// EndExec idempotently retires e: marks ended=true, clears r.exec iff
// r.exec == e, and cancels e.ctx with cause outside Store.mu.
func (s *Store) EndExec(e *Exec, cause error) {
	if e == nil {
		return
	}
	if cause == nil {
		cause = ErrExecEnded
	}
	s.mu.Lock()
	e.ended.Store(true)
	if e.run != nil && e.run.exec == e {
		e.run.exec = nil
	}
	cancel := e.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

// EndRunExec idempotently retires whichever *Exec is currently installed on r.
func (s *Store) EndRunExec(r *Run, cause error) {
	if r == nil {
		return
	}
	if cause == nil {
		cause = ErrExecEnded
	}
	s.mu.Lock()
	e := r.exec
	var cancel context.CancelCauseFunc
	if e != nil {
		e.ended.Store(true)
		r.exec = nil
		cancel = e.cancel
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

// LiveExecRef returns an ExecRef for sessionID only if sessionID has an active
// Run with a current, non-ended *Exec at ScopeLive.
func (s *Store) LiveExecRef(sessionID string) (ExecRef, error) {
	return s.ExecRefAt(sessionID, ScopeLive)
}

// ExecRefAt returns an ExecRef for sessionID only if sessionID has an active
// Run with a current, non-ended *Exec whose scope is >= minScope.
func (s *Store) ExecRefAt(sessionID string, minScope ExecScope) (ExecRef, error) {
	return s.Reader().ExecRefAt(sessionID, minScope)
}

// LiveExecRef returns an ExecRef at ScopeLive via Reader.
func (r Reader) LiveExecRef(sessionID string) (ExecRef, error) {
	return r.ExecRefAt(sessionID, ScopeLive)
}

// ExecRefAt returns an ExecRef at >= minScope via Reader.
func (r Reader) ExecRefAt(sessionID string, minScope ExecScope) (ExecRef, error) {
	if sessionID == "" {
		return ExecRef{}, ErrExecInvalid
	}
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	run := r.s.runs[sessionID]
	if run == nil {
		return ExecRef{}, ErrRunNotActive
	}
	e := run.exec
	if e == nil || e.ended.Load() {
		return ExecRef{}, ErrExecEnded
	}
	sc := ExecScope(e.scope.Load())
	if sc < minScope {
		return ExecRef{}, fmt.Errorf("%w: scope %s < required %s", ErrExecScope, sc, minScope)
	}
	return ExecRef{e: e}, nil
}

// CurrentExec returns the *Exec currently bound to r, or nil if none.
func (r *Run) CurrentExec() *Exec {
	if r == nil {
		return nil
	}
	if r.store == nil {
		return r.exec
	}
	r.store.mu.RLock()
	defer r.store.mu.RUnlock()
	return r.exec
}
