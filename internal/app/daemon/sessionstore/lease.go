package sessionstore

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// ErrShuttingDown is returned when acquiring a non-close Lease after daemon
// shutdown with --kill-sessions has begun.
var ErrShuttingDown = errors.New("daemon is shutting down")

// LeaseKind identifies the lifecycle operation holding a per-session Lease.
type LeaseKind string

const (
	LeaseStart    LeaseKind = "start"
	LeaseRestore  LeaseKind = "restore"
	LeaseAttach   LeaseKind = "attach"
	LeaseSwitch   LeaseKind = "switch"
	LeasePromote  LeaseKind = "promote"
	LeaseClose    LeaseKind = "close"
	LeaseSleep    LeaseKind = "sleep"
	LeaseResume   LeaseKind = "resume"
	LeaseRewind   LeaseKind = "rewind"
	LeaseReattach LeaseKind = "reattach"
)

type leaseSlot struct {
	id   string
	kind LeaseKind
	done chan struct{}
}

// Lease is the single unified per-session exclusion token replacing both
// lifecycle transitions for a session (Invariant I3).
//
// Strict lock order: Lease -> homeGate -> (PromotionLedger.mu OR commitMu) -> Store.mu.
type Lease struct {
	store *Store
	id    string
	kind  LeaseKind
	slot  *leaseSlot
	once  sync.Once
}

// SessionID returns the session ID protected by this Lease.
func (l *Lease) SessionID() string {
	if l == nil {
		return ""
	}
	return l.id
}

// Kind returns the operation kind that acquired this Lease.
func (l *Lease) Kind() LeaseKind {
	if l == nil {
		return ""
	}
	return l.kind
}

// Release releases the per-session Lease, waking any waiters. Safe to call
// multiple times. It waits for a Commit under way, which may have checked the
// Lease already and would publish by it once another holds the session. So it
// is not to be called within a Commit.
func (l *Lease) Release() {
	if l == nil || l.store == nil {
		return
	}
	l.once.Do(func() {
		s := l.store
		s.commitMu.Lock()
		defer s.commitMu.Unlock()
		s.mu.Lock()
		if s.leases[l.id] == l.slot {
			delete(s.leases, l.id)
		}
		s.mu.Unlock()
		close(l.slot.done)
	})
}

func (s *Store) isLeaseActiveLocked(l *Lease) bool {
	if l == nil || l.store != s || l.slot == nil {
		return false
	}
	return s.leases[l.id] == l.slot
}

func allowsDuringShutdown(kind LeaseKind) bool {
	return kind == LeaseClose
}

// AcquireLease waits until no other Lease is held for sessionID, then acquires
// one of the given kind (or returns ctx.Err() / ErrShuttingDown).
func (s *Store) AcquireLease(ctx context.Context, sessionID string, kind LeaseKind) (*Lease, error) {
	if sessionID == "" {
		return nil, errors.New("sessionstore: empty session id for lease")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		if s.shuttingDown && !allowsDuringShutdown(kind) {
			s.mu.Unlock()
			return nil, ErrShuttingDown
		}
		if slot := s.leases[sessionID]; slot != nil {
			wait := slot.done
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		slot := &leaseSlot{id: sessionID, kind: kind, done: make(chan struct{})}
		if s.leases == nil {
			s.leases = map[string]*leaseSlot{}
		}
		s.leases[sessionID] = slot
		s.mu.Unlock()
		return &Lease{store: s, id: sessionID, kind: kind, slot: slot}, nil
	}
}

// TryAcquireLease attempts to acquire a per-session Lease without blocking.
// Returns (nil, false, nil) if another Lease is currently held, or
// (nil, false, ErrShuttingDown) if shutdown is in progress for a non-close kind.
func (s *Store) TryAcquireLease(sessionID string, kind LeaseKind) (*Lease, bool, error) {
	if sessionID == "" {
		return nil, false, errors.New("sessionstore: empty session id for lease")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown && !allowsDuringShutdown(kind) {
		return nil, false, ErrShuttingDown
	}
	if s.leases[sessionID] != nil {
		return nil, false, nil
	}
	slot := &leaseSlot{id: sessionID, kind: kind, done: make(chan struct{})}
	if s.leases == nil {
		s.leases = map[string]*leaseSlot{}
	}
	s.leases[sessionID] = slot
	return &Lease{store: s, id: sessionID, kind: kind, slot: slot}, true, nil
}

// HasLease reports whether any Lease is currently held for sessionID.
func (s *Store) HasLease(sessionID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.leases[sessionID] != nil
}

// ActiveNonCloseLeaseIDs returns session IDs currently holding a non-close Lease.
func (s *Store) ActiveNonCloseLeaseIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.leases) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.leases))
	for id, slot := range s.leases {
		if slot != nil && !allowsDuringShutdown(slot.kind) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// BeginShutdown marks the store as shutting down (rejecting new non-close Leases)
// and returns the completion channels of all currently active non-close Leases
// so the caller can wait for in-flight starts/transitions to finish.
func (s *Store) BeginShutdown() []<-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shuttingDown = true
	out := make([]<-chan struct{}, 0, len(s.leases))
	for _, slot := range s.leases {
		if !allowsDuringShutdown(slot.kind) {
			out = append(out, slot.done)
		}
	}
	return out
}

// IsShuttingDown reports whether BeginShutdown has been called.
func (s *Store) IsShuttingDown() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.shuttingDown
}

// homeGate serializes shared agent starts/reads against exclusive agent-home
// migration (closing #187-2). Guarded by Store.mu (never held across I/O).
type homeGate struct {
	agent       string
	readers     map[string]int // sessionID -> refcount ("" for anonymous readers)
	totalReads  int
	writer      bool
	writerToken uint64
	changed     chan struct{} // closed and replaced whenever writer or readers hit 0
}

func (s *Store) homeGateLocked(agent string) *homeGate {
	if s.homes == nil {
		s.homes = map[string]*homeGate{}
	}
	g := s.homes[agent]
	if g == nil {
		g = &homeGate{
			agent:   agent,
			readers: map[string]int{},
			changed: make(chan struct{}),
		}
		s.homes[agent] = g
	}
	return g
}

func (g *homeGate) notifyLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// HomeReadGate is a shared per-agent gate held from agent target resolution
// through start Lease release, preventing concurrent agent-home migration.
type HomeReadGate struct {
	store     *Store
	agent     string
	sessionID string
	once      sync.Once
}

// Agent returns the agent name protected by this shared gate.
func (g *HomeReadGate) Agent() string {
	if g == nil {
		return ""
	}
	return g.agent
}

// Release releases the shared homeGate lock. Safe to call multiple times.
func (g *HomeReadGate) Release() {
	if g == nil || g.store == nil {
		return
	}
	g.once.Do(func() {
		s := g.store
		s.mu.Lock()
		if hg := s.homes[g.agent]; hg != nil {
			if n := hg.readers[g.sessionID]; n > 1 {
				hg.readers[g.sessionID] = n - 1
			} else {
				delete(hg.readers, g.sessionID)
			}
			if hg.totalReads > 0 {
				hg.totalReads--
			}
			if hg.totalReads == 0 {
				hg.notifyLocked()
			}
		}
		s.mu.Unlock()
	})
}

// AcquireHomeRead acquires a shared read lock on agent's homeGate (waiting if
// an exclusive home migration is currently in progress, respecting ctx.Done).
// Lock order: must be acquired AFTER per-session Lease and BEFORE commitMu/Store.mu.
func (s *Store) AcquireHomeRead(ctx context.Context, agent, sessionID string) (*HomeReadGate, error) {
	if agent == "" {
		return &HomeReadGate{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		hg := s.homeGateLocked(agent)
		if hg.writer {
			wait := hg.changed
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		hg.readers[sessionID]++
		hg.totalReads++
		s.mu.Unlock()
		return &HomeReadGate{store: s, agent: agent, sessionID: sessionID}, nil
	}
}

// HomeExclusiveGate is an exclusive per-agent (or multi-agent) gate held by
// agent-home migration. It guarantees zero starting or live sessions exist for
// its covered agents for the entire duration of the migration.
type HomeExclusiveGate struct {
	store  *Store
	agents []string
	token  uint64
	once   sync.Once
}

// Agents returns the sorted agent names locked exclusively by this gate.
func (g *HomeExclusiveGate) Agents() []string {
	if g == nil {
		return nil
	}
	return slices.Clone(g.agents)
}

// Covers reports whether agent is locked by this gate.
func (g *HomeExclusiveGate) Covers(agent string) bool {
	if g == nil {
		return false
	}
	return slices.Contains(g.agents, agent)
}

// Release releases all exclusive homeGate locks held by this gate.
func (g *HomeExclusiveGate) Release() {
	if g == nil || g.store == nil {
		return
	}
	g.once.Do(func() {
		s := g.store
		s.mu.Lock()
		for _, a := range g.agents {
			if hg := s.homes[a]; hg != nil && hg.writer && hg.writerToken == g.token {
				hg.writer = false
				hg.writerToken = 0
				hg.notifyLocked()
			}
		}
		s.mu.Unlock()
	})
}

func (s *Store) isHomeExclusiveActiveLocked(g *HomeExclusiveGate) bool {
	if g == nil || g.store != s || len(g.agents) == 0 {
		return false
	}
	for _, a := range g.agents {
		hg := s.homes[a]
		if hg == nil || !hg.writer || hg.writerToken != g.token {
			return false
		}
	}
	return true
}

// TryAcquireHomeExclusive attempts to acquire exclusive homeGate locks across
// all specified agents atomically without blocking. It fails and returns the
// count of active (starting or live) sessions if any covered agent has an
// active HomeReadGate, another exclusive migration, or an active Run.
func (s *Store) TryAcquireHomeExclusive(agents ...string) (*HomeExclusiveGate, int) {
	sorted := make([]string, 0, len(agents))
	for _, a := range agents {
		if a != "" {
			sorted = append(sorted, a)
		}
	}
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	if len(sorted) == 0 {
		return &HomeExclusiveGate{store: s}, 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	busy := 0
	for _, a := range sorted {
		hg := s.homeGateLocked(a)
		if hg.writer {
			busy++
			continue
		}
		busy += s.activeAgentCountLocked(a)
	}
	if busy > 0 {
		return nil, busy
	}

	s.homeTokenSeq++
	tok := s.homeTokenSeq
	for _, a := range sorted {
		hg := s.homeGateLocked(a)
		hg.writer = true
		hg.writerToken = tok
	}
	return &HomeExclusiveGate{store: s, agents: sorted, token: tok}, 0
}

// ActiveAgentCount returns the deduplicated count of starting or live sessions
// for agent (union of active HomeReadGate holders and active Runs for agent).
func (s *Store) ActiveAgentCount(agent string) int {
	if agent == "" {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeAgentCountLocked(agent)
}

func (s *Store) activeAgentCountLocked(agent string) int {
	seen := map[string]struct{}{}
	anon := 0
	if hg := s.homes[agent]; hg != nil {
		for sid, n := range hg.readers {
			if sid == "" {
				anon += n
			} else if n > 0 {
				seen[sid] = struct{}{}
			}
		}
	}
	for sid, r := range s.runs {
		if r.persist.Launch.Agent == agent && r.persist.Phase != PhaseClosing {
			seen[sid] = struct{}{}
		}
	}
	return len(seen) + anon
}
