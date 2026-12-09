package daemon

import (
	"context"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// maxPendingCodexRateLimitWindows bounds buffered pre-resolution rate-limit
	// windows per session (at most 8 distinct Minutes windows, keeping the latest
	// observation per window).
	maxPendingCodexRateLimitWindows = 8

	// codexAsyncAuthTimeout bounds asynchronous auth re-reads triggered by
	// account/updated notifications or direct-PTY probes.
	codexAsyncAuthTimeout = 8 * time.Second
)

// codexUsageReporter serializes effective-auth attribution for a single Codex
// session across boot reads, live account/updated transitions, force-restarts,
// and direct-PTY probes.
//
// Invariants:
//   - Ordering: observations carry (epoch, seq). Stale epochs (epoch < curEpoch)
//     and stale sequences (epoch == curEpoch && seq < curSeq) are ignored.
//   - Bounded state: pending retains at most maxPendingCodexRateLimitWindows
//     windows (latest per Minutes) while unresolved; pre-transition pending
//     windows are cleared on account/updated or epoch advance.
//   - Non-blocking: Report never waits on RPCs or subprocess probes, and
//     external callbacks (RecordSessionLimits, onAccount) always run outside mu.
type codexUsageReporter struct {
	mu sync.Mutex

	collector *usage.Collector
	baseAcct  usage.Account

	closed bool
	epoch  uint64
	seq    uint64

	resolved bool
	acct     *usage.Account // non-nil only when resolved && CodexAuthChatGPT && !baseAcct.Custom

	pending      map[int64]*protocol.RateLimit
	pendingOrder []int64

	probeCancel context.CancelFunc
	onAccount   func(encoded string)
}

func newCodexUsageReporter(collector *usage.Collector, baseAcct usage.Account) *codexUsageReporter {
	return &codexUsageReporter{
		collector: collector,
		baseAcct:  baseAcct,
		epoch:     1,
	}
}

// SetAccountSink registers a callback (typically (*session.Session).SetUsageAccount)
// invoked whenever effective auth resolves or changes. If already resolved, fn
// is called immediately with the current encoded account.
func (r *codexUsageReporter) SetAccountSink(fn func(encoded string)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.onAccount = fn
	shouldNotify := fn != nil && r.resolved
	encoded := ""
	if shouldNotify {
		encoded = r.encodedLocked()
	}
	r.mu.Unlock()
	if shouldNotify {
		fn(encoded)
	}
}

// EncodedAccount returns the persisted usage.Account representation reflecting
// the reporter's current state (ChatGPT, NoAccount, or Pending).
func (r *codexUsageReporter) EncodedAccount() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.encodedLocked()
}

func (r *codexUsageReporter) encodedLocked() string {
	if !r.resolved {
		return r.baseAcct.WithPending().Encode()
	}
	if r.acct != nil {
		return r.acct.Encode()
	}
	return r.baseAcct.WithNoAccount().Encode()
}

// CurrentAccount returns the currently attributable account, if resolved as ChatGPT.
func (r *codexUsageReporter) CurrentAccount() (usage.Account, bool) {
	if r == nil {
		return usage.Account{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.resolved || r.acct == nil {
		return usage.Account{}, false
	}
	return *r.acct, true
}

// BeginResolve opens a new monotonic sequence for an asynchronous auth check on
// epoch, canceling any prior in-flight probe. When clearPending is true (or
// when transitioning away from an already-resolved account or advancing epoch),
// buffered pre-transition limits are cleared so they can never flush into a
// different account.
func (r *codexUsageReporter) BeginResolve(epoch uint64, clearPending bool) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	r.mu.Lock()
	if r.closed || epoch == 0 || epoch < r.epoch {
		r.mu.Unlock()
		return 0, false
	}
	wasResolved := r.resolved
	epochAdvanced := epoch > r.epoch
	r.cancelProbeLocked()
	if epochAdvanced {
		r.epoch = epoch
		r.clearPendingLocked()
	} else if clearPending || wasResolved {
		r.clearPendingLocked()
	}
	r.seq++
	seq := r.seq
	r.resolved = false
	r.acct = nil
	var (
		onAcct  func(string)
		encoded string
	)
	if (wasResolved || epochAdvanced) && r.onAccount != nil {
		onAcct = r.onAccount
		encoded = r.encodedLocked()
	}
	r.mu.Unlock()
	if onAcct != nil {
		onAcct(encoded)
	}
	return seq, true
}

// StartAsyncResolve begins an asynchronous auth check bound to (epoch, seq) and
// parentCtx, canceling any superseded probe immediately.
func (r *codexUsageReporter) StartAsyncResolve(
	parentCtx context.Context,
	epoch uint64,
	clearPending bool,
	fn func(ctx context.Context) appserver.EffectiveAuth,
) {
	if r == nil || fn == nil {
		return
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	r.mu.Lock()
	if r.closed || epoch == 0 || epoch < r.epoch {
		r.mu.Unlock()
		return
	}
	wasResolved := r.resolved
	epochAdvanced := epoch > r.epoch
	r.cancelProbeLocked()
	if epochAdvanced {
		r.epoch = epoch
		r.clearPendingLocked()
	} else if clearPending || wasResolved {
		r.clearPendingLocked()
	}
	r.seq++
	seq := r.seq
	r.resolved = false
	r.acct = nil
	pctx, pcancel := context.WithTimeout(parentCtx, codexAsyncAuthTimeout)
	r.probeCancel = pcancel
	var (
		onAcct  func(string)
		encoded string
	)
	if (wasResolved || epochAdvanced) && r.onAccount != nil {
		onAcct = r.onAccount
		encoded = r.encodedLocked()
	}
	r.mu.Unlock()

	if onAcct != nil {
		onAcct(encoded)
	}

	go func() {
		defer pcancel()
		auth := fn(pctx)
		r.Resolve(epoch, seq, auth)
	}()
}

// Resolve applies an asynchronous auth observation for (epoch, seq) if it has
// not been superseded by a newer epoch or sequence.
func (r *codexUsageReporter) Resolve(epoch, seq uint64, auth appserver.EffectiveAuth) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.closed || epoch == 0 || epoch < r.epoch {
		r.mu.Unlock()
		return false
	}
	if epoch == r.epoch && seq < r.seq {
		r.mu.Unlock()
		return false
	}
	if epoch > r.epoch {
		r.epoch = epoch
		r.clearPendingLocked()
	}
	r.seq = seq
	return r.applyAuthUnlock(auth)
}

// ResolveImmediate synchronously advances seq on epoch, cancels any in-flight
// probe, and applies auth immediately.
func (r *codexUsageReporter) ResolveImmediate(epoch uint64, auth appserver.EffectiveAuth) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.closed || epoch == 0 || epoch < r.epoch {
		r.mu.Unlock()
		return false
	}
	r.cancelProbeLocked()
	if epoch > r.epoch {
		r.epoch = epoch
		r.clearPendingLocked()
	}
	r.seq++
	return r.applyAuthUnlock(auth)
}

// EnsureBootResolved binds boot auth on epoch if the reporter has not yet
// resolved on epoch (no-op if already resolved on epoch or later).
func (r *codexUsageReporter) EnsureBootResolved(epoch uint64, auth appserver.EffectiveAuth) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.closed || epoch == 0 || epoch < r.epoch || (epoch == r.epoch && r.resolved) {
		r.mu.Unlock()
		return false
	}
	r.cancelProbeLocked()
	if epoch > r.epoch {
		r.epoch = epoch
		r.clearPendingLocked()
	}
	r.seq++
	return r.applyAuthUnlock(auth)
}

// ResolveBoot clears any pre-swap pending observations, cancels any prior
// probe, advances seq, and binds boot auth for (epoch, seq) when not
// superseded by a newer epoch or sequence. Used by forceRestartCodexBridge
// after BeginResolve(targetEpoch, true) and BEFORE exposing the new app-server
// client to runCodexBridge.
func (r *codexUsageReporter) ResolveBoot(epoch, seq uint64, auth appserver.EffectiveAuth) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.closed || epoch == 0 || epoch < r.epoch {
		r.mu.Unlock()
		return false
	}
	if epoch == r.epoch && seq < r.seq {
		r.mu.Unlock()
		return false
	}
	r.cancelProbeLocked()
	r.epoch = epoch
	r.seq = max(r.seq, seq) + 1
	r.clearPendingLocked()
	return r.applyAuthUnlock(auth)
}

// applyAuthUnlock updates resolved/acct, drains pending, unlocks r.mu, and
// invokes external callbacks outside mu. Caller must hold r.mu.
func (r *codexUsageReporter) applyAuthUnlock(auth appserver.EffectiveAuth) bool {
	resolvedAcct := r.baseAcct.WithCodexAuth(auth)
	if resolvedAcct.Attributable() {
		r.acct = &resolvedAcct
	} else {
		r.acct = nil
	}
	r.resolved = true

	var toFlush []*protocol.RateLimit
	var acctCopy usage.Account
	hasAcct := r.acct != nil
	if hasAcct {
		acctCopy = *r.acct
		toFlush = r.drainPendingLocked()
	} else {
		r.clearPendingLocked()
	}
	encoded := r.encodedLocked()
	onAcct := r.onAccount
	col := r.collector
	r.mu.Unlock()

	if onAcct != nil {
		onAcct(encoded)
	}
	if hasAcct && len(toFlush) > 0 && col != nil {
		col.RecordSessionLimits(acctCopy, toFlush)
	}
	return true
}

// Report ingests live rate-limit windows from Session.Report without blocking.
func (r *codexUsageReporter) Report(u *protocol.Usage) {
	if r == nil || u == nil || len(u.GetLimits()) == 0 {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if r.resolved {
		if r.acct == nil || r.collector == nil {
			r.mu.Unlock()
			return
		}
		acct := *r.acct
		col := r.collector
		r.mu.Unlock()
		col.RecordSessionLimits(acct, u.GetLimits())
		return
	}

	for _, lim := range u.GetLimits() {
		if lim == nil || lim.GetMinutes() <= 0 {
			continue
		}
		mins := lim.GetMinutes()
		if r.pending == nil {
			r.pending = make(map[int64]*protocol.RateLimit, maxPendingCodexRateLimitWindows)
		}
		if _, exists := r.pending[mins]; !exists {
			if len(r.pending) >= maxPendingCodexRateLimitWindows && len(r.pendingOrder) > 0 {
				evict := r.pendingOrder[0]
				r.pendingOrder = r.pendingOrder[1:]
				delete(r.pending, evict)
			}
			r.pendingOrder = append(r.pendingOrder, mins)
		}
		r.pending[mins] = proto.CloneOf(lim)
	}
	r.mu.Unlock()
}

// Close tears down the reporter on session exit, canceling any in-flight probe
// and releasing all pending state.
func (r *codexUsageReporter) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.cancelProbeLocked()
	r.clearPendingLocked()
	r.acct = nil
	r.onAccount = nil
	r.mu.Unlock()
}

func (r *codexUsageReporter) cancelProbeLocked() {
	if r.probeCancel != nil {
		r.probeCancel()
		r.probeCancel = nil
	}
}

func (r *codexUsageReporter) clearPendingLocked() {
	r.pending = nil
	r.pendingOrder = nil
}

func (r *codexUsageReporter) drainPendingLocked() []*protocol.RateLimit {
	if len(r.pending) == 0 {
		return nil
	}
	mins := make([]int64, 0, len(r.pending))
	for m := range r.pending {
		mins = append(mins, m)
	}
	slices.Sort(mins)
	out := make([]*protocol.RateLimit, 0, len(mins))
	for _, m := range mins {
		if lim := r.pending[m]; lim != nil {
			out = append(out, lim)
		}
	}
	r.pending = nil
	r.pendingOrder = nil
	return out
}
