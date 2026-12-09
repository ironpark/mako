package daemon

import (
	"context"
	"maps"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/migrate"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"google.golang.org/protobuf/proto"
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

func (h homeMigrateHost) WithSessionLock(fn func(migrate.SessionStore) error) error {
	h.d.sessionMu.Lock()
	defer h.d.sessionMu.Unlock()
	store := &homeMigrateStore{d: h.d}
	if err := fn(store); err != nil {
		if store.prev != nil {
			h.d.saved = store.prev
		}
		for live, oldPath := range store.liveOld {
			live.SetConversation(live.Info().GetConversationId(), oldPath)
		}
		return err
	}
	return nil
}

type homeMigrateStore struct {
	d       *Daemon
	prev    map[string]savedSession
	liveOld map[*session.Session]string
}

// RunningCount counts the sessions of agent running, and those of it a
// start is under way of: a start resumes its conversation from where it
// read it, in the home it read it in, and saves where it is (its own
// field, publishStartLocked), so its home is not to move under it.
func (s *homeMigrateStore) RunningCount(agent string) int {
	n := 0
	for _, info := range s.d.sessions.list() {
		if info.GetAgent() == agent && info.GetState() == protocol.StateRunning {
			n++
		}
	}
	for id := range s.d.starting {
		if s.d.saved[id].Info.GetAgent() != agent {
			continue
		}
		// Counted already, as the run of it registered, if of agent too:
		// a start of another agent than its session's last run's is not.
		if l, live := s.d.sessions.get(id); live && l.Info().GetState() == protocol.StateRunning && l.Info().GetAgent() == agent {
			continue
		}
		n++
	}
	return n
}

func (s *homeMigrateStore) SavedSessions(agent string) []migrate.SessionRecord {
	var out []migrate.SessionRecord
	for id, e := range s.d.saved {
		if e.Info.GetAgent() == agent {
			out = append(out, migrate.SessionRecord{
				ID: id, Agent: agent, ConversationID: e.Info.GetConversationId(), TranscriptPath: e.TranscriptPath,
			})
		}
	}
	return out
}

func (s *homeMigrateStore) SetTranscriptPath(id, path string) {
	entry, ok := s.d.saved[id]
	if !ok || path == "" || path == entry.TranscriptPath {
		return
	}
	if s.prev == nil {
		s.prev = maps.Clone(s.d.saved)
	}
	next := entry
	next.Info = proto.CloneOf(entry.Info)
	next.TranscriptPath = path
	s.d.saved[id] = next
	if live, ok := s.d.sessions.get(id); ok {
		if s.liveOld == nil {
			s.liveOld = map[*session.Session]string{}
		}
		if _, seen := s.liveOld[live]; !seen {
			s.liveOld[live] = entry.TranscriptPath
		}
		live.SetConversation(next.Info.GetConversationId(), path)
	}
}

func (s *homeMigrateStore) Save() error { return s.d.saveSessionsLocked() }
