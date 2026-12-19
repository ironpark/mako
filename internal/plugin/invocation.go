package plugin

import (
	"context"
	"crypto/rand"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// GesturePolicy is the user interaction required to invoke a host operation.
type GesturePolicy uint8

const (
	GestureNone GesturePolicy = iota
	GestureAny
	GestureLocal
)

// invocationContext is a snapshot taken on actor entry. Host calls receive a
// copy and can never obtain another invocation through an old Go context.
type invocationContext struct {
	ID         uint64
	Gesture    bool
	PeerOrigin bool
	MountKey   string
	MountGen   uint64
	InstallID  uint64
	AuthEpoch  uint64
	InRender   bool
	Background bool
	ExpiresAt  time.Time
}

type invocationKey struct{}

type invocationToken struct {
	secret string
	p      *plugin
	record invocationContext
}

// The actor enters the guest serially, so the live-token table needs one slot.
// effectMu protects the slot, the per-call count and the window effect sink.
type invocationTable struct {
	nextID  uint64
	active  *invocationToken
	intents int
}

func (p *plugin) currentInstallID() uint64 { return p.installID.Load() }
func (p *plugin) currentAuthEpoch() uint64 { return p.permSeq.Load() }
func (p *plugin) currentRuntimeGen() uint64 {
	p.dataMu.RLock()
	defer p.dataMu.RUnlock()
	return p.dataGen
}

// fencedAuth reports whether authority captured at admission is still current.
func (p *plugin) fencedAuth(installID, authEpoch uint64) bool {
	return p.currentInstallID() == installID && p.currentAuthEpoch() == authEpoch
}

func (p *plugin) bindInvocation(ctx context.Context, record invocationContext) (context.Context, func()) {
	p.effectMu.Lock()
	defer p.effectMu.Unlock()
	return p.bindInvocationLocked(ctx, record)
}

func (p *plugin) bindInvocationLocked(ctx context.Context, record invocationContext) (context.Context, func()) {
	p.invocations.nextID++
	record.ID = p.invocations.nextID
	record.InstallID, record.AuthEpoch = p.currentInstallID(), p.currentAuthEpoch()
	record.PeerOrigin = record.PeerOrigin || IsPeerOrigin(ctx)
	if record.PeerOrigin {
		ctx = WithPeerOrigin(ctx)
	}
	token := &invocationToken{p: p, record: record, secret: rand.Text()}
	p.invocations.active, p.invocations.intents = token, 0
	return context.WithValue(ctx, invocationKey{}, token), func() {
		p.effectMu.Lock()
		if p.invocations.active == token {
			p.invocations.active = nil
		}
		p.effectMu.Unlock()
	}
}

func endedInvocation() *HostError {
	return &HostError{Code: ErrCanceled, Message: "the host invocation has ended", Cause: context.Canceled}
}

func tokenFromContext(ctx context.Context) *invocationToken {
	t, _ := ctx.Value(invocationKey{}).(*invocationToken)
	return t
}

func (t *invocationToken) liveLocked(ctx context.Context) bool {
	return t.p.invocations.active == t && ctx.Err() == nil &&
		(t.record.ExpiresAt.IsZero() || time.Now().Before(t.record.ExpiresAt)) &&
		t.p.fencedAuth(t.record.InstallID, t.record.AuthEpoch)
}

func invocationFromContext(ctx context.Context) (invocationContext, bool) {
	t := tokenFromContext(ctx)
	if t == nil {
		return invocationContext{}, false
	}
	t.p.effectMu.Lock()
	defer t.p.effectMu.Unlock()
	if !t.liveLocked(ctx) {
		return invocationContext{}, false
	}
	return t.record, true
}

// hostInvocation validates the caller's snapshot. Trusted direct Go callers
// have no token and use the current host settings.
func (p *plugin) hostInvocation(ctx context.Context) (invocationContext, error) {
	if err := ctx.Err(); err != nil {
		return invocationContext{}, err
	}
	if t := tokenFromContext(ctx); t != nil {
		if record, live := invocationFromContext(ctx); live && t.p == p {
			return record, nil
		}
		return invocationContext{}, context.Canceled
	}
	p.effectMu.Lock()
	defer p.effectMu.Unlock()
	return invocationContext{Background: p.inBackground, MountKey: p.activeInstance}, nil
}

func checkGesture(ctx context.Context, policy GesturePolicy) error {
	if policy == GestureNone {
		return nil
	}
	in, live := invocationFromContext(ctx)
	switch policy {
	case GestureAny:
		if !live || !in.Gesture {
			return &HostError{Code: ErrGestureRequired, Message: "runs only in answer to a user gesture"}
		}
	case GestureLocal:
		if !live || !in.Gesture {
			return &HostError{Code: ErrGestureRequired, Message: "runs only in answer to a local user gesture"}
		}
		if in.PeerOrigin {
			return &HostError{Code: ErrGestureRequired, Reason: "local_gesture_required", Message: "runs only in answer to a local user gesture"}
		}
	default:
		return &HostError{Code: ErrPermissionDenied, Message: "unknown gesture policy"}
	}
	return nil
}

// newInvocationBudget keeps *budget as the concrete context passed to both
// runtimes. Their bridges pause its CPU clock while the host is doing work.
func (p *plugin) newInvocationBudget(method string, gesture bool) (*budget, func()) {
	p.effectMu.Lock()
	p.effects = nil // a callback may have had no response to drain (e.g. load)
	record := invocationContext{InRender: method == "render", Gesture: gesture, PeerOrigin: p.peerOrigin, Background: p.inBackground, MountKey: p.activeInstance}
	p.effectMu.Unlock()
	p.mu.Lock()
	if in := p.inst[record.MountKey]; in != nil {
		record.MountGen = in.mountGen
	}
	p.mu.Unlock()
	lim := p.m.runtimeLimits()
	record.ExpiresAt = time.Now().Add(lim.Wall)
	ctx, revoke := p.bindInvocation(p.m.ctx, record)
	b := newBudget(ctx, lim.CPU, lim.Wall)
	return b, func() {
		revoke()
		b.release()
	}
}

func guestToken(ctx context.Context) string {
	if t := tokenFromContext(ctx); t != nil {
		return t.secret
	}
	return ""
}

func (g pluginGrants) Gesture(ctx context.Context, token string) hostapi.GesturePolicy {
	t := tokenFromContext(ctx)
	if t == nil || t.p != g.p || token != t.secret {
		return hostapi.GesturePolicy_GESTURE_NONE
	}
	in, ok := invocationFromContext(ctx)
	if !ok || !in.Gesture {
		return hostapi.GesturePolicy_GESTURE_NONE
	}
	if in.PeerOrigin {
		return hostapi.GesturePolicy_GESTURE_ANY
	}
	return hostapi.GesturePolicy_GESTURE_LOCAL
}
