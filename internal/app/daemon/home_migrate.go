package daemon

import (
	"context"

	"github.com/ironpark/mako/internal/app/daemon/migrate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) handleInspectAgentHome(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAgentHomeInfo, func(r *protocol.InspectAgentHome) (*protocol.AgentHomeInfo, error) {
		return migrate.Inspect(homeMigrateHost{d}, r.GetAgent(), r.GetIsolate())
	})
}

func (d *Daemon) handleMigrateAgentHome(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAgentHomeMigrated, func(r *protocol.MigrateAgentHome) (*protocol.AgentHomeMigrated, error) {
		return migrate.Run(homeMigrateHost{d}, migrate.Options{
			Agent:        r.GetAgent(),
			Isolate:      r.GetIsolate(),
			CopyConfig:   r.GetCopyConfig(),
			MoveSessions: r.GetMoveSessions(),
		})
	})
}

type homeMigrateHost struct{ d *Daemon }

// WithHomeLock enforces per-agent homeGate exclusion during migration without
// holding Store.mu across filesystem I/O (closing #187-2 and Invariant I3/I4).
func (h homeMigrateHost) WithHomeLock(agents []string, exclusive bool, fn func(migrate.SessionStore) error) error {
	if !exclusive {
		return fn(&homeMigrateStore{d: h.d})
	}
	gate, busy := h.d.storeSessions().TryAcquireHomeExclusive(agents...)
	if gate != nil {
		defer gate.Release()
	}
	st := &homeMigrateStore{
		d:      h.d,
		gate:   gate,
		busy:   busy,
		agents: agents,
	}
	return fn(st)
}

type homeMigrateStore struct {
	d       *Daemon
	gate    *sessionstore.HomeExclusiveGate
	busy    int
	agents  []string
	pending map[string]string
}

func (s *homeMigrateStore) RunningCount(agent string) int {
	if s.gate != nil {
		// Exclusive homeGate is held: check if any manually-registered live
		// session without a store Run exists (e.g. direct test fixtures).
		n := 0
		for _, info := range s.d.sessions.list() {
			if info.GetAgent() == agent && info.GetState() == protocol.StateRunning {
				n++
			}
		}
		return n
	}
	// Either inspect mode (no exclusive gate requested) or exclusive TryLock
	// failed because at least one start/run/migration is active.
	n := s.d.storeSessions().ActiveAgentCount(agent)
	liveOnly := 0
	for _, info := range s.d.sessions.list() {
		if info.GetAgent() == agent && info.GetState() == protocol.StateRunning && !s.d.storeSessions().HasRun(info.GetId()) {
			liveOnly++
		}
	}
	n += liveOnly
	if n == 0 && s.busy > 0 && len(s.agents) == 1 && s.agents[0] == agent {
		return s.busy
	}
	return n
}

func (s *homeMigrateStore) SavedSessions(agent string) []migrate.SessionRecord {
	var out []migrate.SessionRecord
	for _, rec := range s.d.storeSessions().AllRecords() {
		if rec.Def.Agent == agent {
			out = append(out, migrate.SessionRecord{
				ID:             rec.ID,
				Agent:          agent,
				ConversationID: rec.Conv.ConversationID,
				TranscriptPath: rec.Conv.TranscriptPath,
			})
		}
	}
	return out
}

func (s *homeMigrateStore) SetTranscriptPath(id, path string) {
	if path == "" {
		return
	}
	if s.pending == nil {
		s.pending = map[string]string{}
	}
	s.pending[id] = path
}

// Save commits all buffered transcript path updates atomically via COW
// Store.Commit under the exclusive homeGate (Invariant I4: disk failure leaves
// in-memory state untouched with zero manual rollback).
func (s *homeMigrateStore) Save() error {
	if len(s.pending) == 0 {
		return nil
	}
	if err := s.d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.RelocateHome(s.gate, s.pending)
	}); err != nil {
		return err
	}
	s.pending = nil
	return nil
}
