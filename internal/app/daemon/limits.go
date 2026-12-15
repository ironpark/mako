package daemon

import (
	"fmt"
	"sync"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// SetLimitsOverride pins positive resource limits from CLI flags (-max-sessions,
// -max-detached-log-bytes) so hot-reloading config.json never clobbers explicit
// command-line overrides.
func (d *Daemon) SetLimitsOverride(limits config.Limits) {
	d.limitsMu.Lock()
	d.limitsOverride = limits
	d.limitsMu.Unlock()
}

func (d *Daemon) effectiveLimits() config.Limits {
	out := d.followed().limits
	cfgLimits := d.config().Limits
	if out.MaxSessions <= 0 {
		out.MaxSessions = cfgLimits.MaxSessions
	}
	if out.MaxDetachedLogBytes <= 0 {
		out.MaxDetachedLogBytes = cfgLimits.MaxDetachedLogBytes
	}
	d.limitsMu.Lock()
	ov := d.limitsOverride
	d.limitsMu.Unlock()
	if ov.MaxSessions > 0 {
		out.MaxSessions = ov.MaxSessions
	}
	if ov.MaxDetachedLogBytes > 0 {
		out.MaxDetachedLogBytes = ov.MaxDetachedLogBytes
	}
	return out
}

func (d *Daemon) maxSessions() int {
	return max(d.effectiveLimits().MaxSessions, 0)
}

func (d *Daemon) maxDetachedLogBytes() int64 {
	return max(d.effectiveLimits().MaxDetachedLogBytes, 0)
}

func sessionLimitError(maxSessions int) error {
	return fmt.Errorf("maximum active sessions limit reached (%d)", maxSessions)
}

// checkSessionLimit performs a fast non-reserving check before expensive
// pre-launch work (such as branch slug generation).
func (d *Daemon) checkSessionLimit(sessionID string) error {
	if d.storeSessions().IsShuttingDown() {
		return sessionstore.ErrShuttingDown
	}
	limit := d.maxSessions()
	if limit <= 0 {
		return nil
	}
	d.sessionSlotMu.Lock()
	active := d.activeLocalSessionIDsLocked(false)
	d.sessionSlotMu.Unlock()
	if sessionID != "" && active[sessionID] {
		return nil
	}
	if len(active) >= limit {
		return sessionLimitError(limit)
	}
	return nil
}

// reserveSessionSlot atomically checks shutdown state and MaxSessions and
// reserves a starting slot for sessionID until the returned release function runs.
func (d *Daemon) reserveSessionSlot(sessionID string) (func(), error) {
	limit := d.maxSessions()
	d.sessionSlotMu.Lock()
	if d.storeSessions().IsShuttingDown() {
		d.sessionSlotMu.Unlock()
		return nil, sessionstore.ErrShuttingDown
	}
	if limit > 0 {
		active := d.activeLocalSessionIDsLocked(false)
		if !active[sessionID] && len(active) >= limit {
			d.sessionSlotMu.Unlock()
			return nil, sessionLimitError(limit)
		}
	}
	if d.startingSlots == nil {
		d.startingSlots = map[string]int{}
	}
	d.startingSlots[sessionID]++
	d.sessionSlotMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			d.sessionSlotMu.Lock()
			if n := d.startingSlots[sessionID]; n <= 1 {
				delete(d.startingSlots, sessionID)
			} else {
				d.startingSlots[sessionID] = n - 1
			}
			d.sessionSlotMu.Unlock()
		})
	}, nil
}

// activeLocalSessionIDsLocked collects all live or starting local session IDs.
// Caller must hold d.sessionSlotMu.
func (d *Daemon) activeLocalSessionIDsLocked(includeLeases bool) map[string]bool {
	active := map[string]bool{}
	exited := map[string]bool{}

	for id, count := range d.startingSlots {
		if count > 0 && id != "" {
			active[id] = true
		}
	}
	if d.sessions != nil {
		for _, s := range d.sessions.all() {
			info := s.Info()
			id := info.GetId()
			if id == "" {
				continue
			}
			switch info.GetState() {
			case protocol.StateRunning:
				active[id] = true
			case protocol.StateExited:
				exited[id] = true
			}
		}
	}
	for _, rp := range d.storeSessions().AllRuns() {
		if rp.SessionID != "" && !exited[rp.SessionID] {
			active[rp.SessionID] = true
		}
	}
	if includeLeases {
		for _, id := range d.storeSessions().ActiveNonCloseLeaseIDs() {
			if id != "" && !exited[id] {
				active[id] = true
			}
		}
	}
	for _, id := range d.codexMgr().SessionIDs() {
		if id != "" && !exited[id] {
			active[id] = true
		}
	}
	for _, id := range d.acpMgr().SessionIDs() {
		if id != "" && !exited[id] {
			active[id] = true
		}
	}
	d.auxMu.Lock()
	for id := range d.ompRPCBridges {
		if id != "" && !exited[id] {
			active[id] = true
		}
	}
	d.auxMu.Unlock()

	return active
}

func (d *Daemon) terminalSubscriberCount() int {
	if d.sessions == nil {
		return 0
	}
	total := 0
	for _, s := range d.sessions.all() {
		total += s.SubscriberCount()
	}
	return total
}

// tryBeginIdleShutdown atomically checks whether any local sessions or other
// client streams are active. When idle, it seals request dispatch and session
// starts before returning busy=false; when busy, it leaves the daemon running
// and reports the active counts.
func (d *Daemon) tryBeginIdleShutdown(exclude *transport.Stream) (busy bool, activeSessions, activeClients int) {
	d.requests.mu.Lock()
	defer d.requests.mu.Unlock()

	d.sessionSlotMu.Lock()
	defer d.sessionSlotMu.Unlock()

	activeSessions = len(d.activeLocalSessionIDsLocked(true))

	dispatched := d.requests.dispatchedClientsLocked(exclude)
	direct := d.changes.clientWatcherCount() + d.hosts.activeSubscriberStreams() + d.terminalSubscriberCount()
	ahp := max(int(d.ahpClients.Load()), 0)
	activeClients = max(dispatched, direct) + ahp

	if activeSessions > 0 || activeClients > 0 {
		return true, activeSessions, activeClients
	}

	d.requests.stopping = true
	d.storeSessions().BeginShutdown()
	return false, 0, 0
}
