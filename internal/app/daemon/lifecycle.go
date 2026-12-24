package daemon

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/lifecycle"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/repotrust"
)

// A session's lifecycle hooks (internal/lifecycle) run in the background,
// so that one that fails, hangs or times out never holds the session, the
// hook connection its agent waits on, or the daemon. They run under the
// daemon's context, which ends them on shutdown, and Run waits for them.

// maxQueuedHookEvents is how many events of one session wait for its
// hooks to run before more are dropped: a hook that hangs until its
// timeout does not pile them up without end.
const maxQueuedHookEvents = 16

// The events, and what fires each (docs/usage.md, Lifecycle hooks):
//
//   - on_session_start: a new session's first start, in
//     startSessionWithParent; not a saved or slept session's waking, nor a
//     rewind's session, which goes on with the conversation it was rewound
//     from.
//   - on_turn_done: the end of each of its agent's turns, once however
//     many report it (session.ReportTurnEnd): the Stop hook of every agent,
//     and Codex's app server.
//   - on_session_end: its agent's session ending on its own, once for each
//     conversation: the agent's SessionEnd hook (Claude, Codex, pi), or its
//     program exiting without mako ending it (agy and opencode, which hook
//     no end, or any agent that crashed). Not a session mako closes, puts
//     to sleep or stops with the daemon: mako kills its program then.
//
// None fires for a plain shell session, which has no agent.

// sessionStartHooks runs the hooks of s's start; turnDoneHooks of its
// agent's turn ending; sessionEndHooks of its agent's session ending.
// Sandboxed sessions skip unsandboxed daemon lifecycle hooks so commands
// never execute outside the sandbox inside a sandbox-writable workspace.
func (d *Daemon) sessionStartHooks(s *session.Session) { d.fireLifecycle(lifecycle.SessionStart, s) }
func (d *Daemon) turnDoneHooks(s *session.Session) {
	if d.sandboxed(s.ID()) {
		d.log.Debug("lifecycle hooks: skipped for sandboxed session", "event", lifecycle.TurnDone, "session", s.ID())
		return
	}
	d.fireLifecycle(lifecycle.TurnDone, s)
}

// turnEnded is s's agent having ended its turn, as a hook run at seq says:
// held, but for one to follow of its own, for work it left running or messages
// the hook replied with.
func (d *Daemon) turnEnded(s *session.Session, seq int64, held bool) {
	d.refreshActivity(s)
	if held {
		d.turns.hold(s.ID(), seq)
		d.holdTurn(s, seq, func() {
			d.turns.end(s.ID(), time.Now().UnixNano())
			d.turnDoneHooks(s)
		})
		return
	}
	d.turns.end(s.ID(), seq)
	// Codex's app server may have told of this end already.
	if s.ReportTurnEnd(seq) {
		d.turnDoneHooks(s)
	}
}

// holdTurn has s at work until the turn that is to follow the one its agent
// ended at seq is over. done is called if it turns out that none does.
func (d *Daemon) holdTurn(s *session.Session, seq int64, done func()) {
	if !s.ReportTurnHeld(seq) {
		return
	}
	go func() {
		if s.AwaitBackground(seq) && s.ReportTurnEnd(time.Now().UnixNano()) {
			done()
		}
	}()
}

func (d *Daemon) sessionEndHooks(s *session.Session) {
	if d.sandboxed(s.ID()) {
		d.log.Debug("lifecycle hooks: skipped for sandboxed session", "event", lifecycle.SessionEnd, "session", s.ID())
		return
	}
	d.fireLifecycle(lifecycle.SessionEnd, s)
}

// rewindStart marks the context a rewind starts its new session under:
// that session goes on with the conversation it was rewound from, which
// started already, so it runs no on_session_start.
type rewindStart struct{}

// rewinding is ctx marked as a rewind's.
func rewinding(ctx context.Context) context.Context {
	return context.WithValue(ctx, rewindStart{}, true)
}

// startsSession says whether a session that starts, under ctx, is a new
// one to its hooks: one that did not exist before (existed) nor goes on
// with a rewound conversation.
func startsSession(ctx context.Context, existed bool) bool {
	rewound, _ := ctx.Value(rewindStart{}).(bool)
	return !existed && !rewound
}

// fireLifecycle queues the hooks of event for s, after those of its
// events before.
func (d *Daemon) fireLifecycle(event string, s *session.Session) {
	ctx := d.ctx
	if ctx.Err() != nil || os.Getenv(lifecycle.DisableEnv) == "1" {
		return
	}
	info := s.Info()
	if agent := info.GetAgent(); agent == "" || agent == agentspec.ShellName {
		return // a shell, no agent's
	}
	ev := lifecycle.Event{Name: event, SessionID: info.GetId(), Agent: info.GetAgent(), Project: info.GetProject()}
	if !d.hookRuns.start(ev.SessionID, func() { d.runLifecycle(ctx, ev) }) {
		d.log.Warn("lifecycle hooks: dropped, too many waiting or the daemon stopping", "event", event, "session", ev.SessionID)
	}
}

// runLifecycle runs the hooks of ev, the user's then the repository's,
// one after another, and logs what failed. A repository's run only while
// the user trusts its file as it reads.
func (d *Daemon) runLifecycle(ctx context.Context, ev lifecycle.Event) {
	if ctx.Err() != nil {
		return
	}
	if d.sandboxed(ev.SessionID) {
		d.log.Debug("lifecycle hooks: skipped for sandboxed session", "event", ev.Name, "session", ev.SessionID)
		return
	}
	// As the session's folder is checked out now, worktree or not: the
	// session's own record has no branch.
	ev.Branch = gitops.Branch(ev.Project)
	hooks, err := lifecycle.LoadGlobal(d.dir)
	if err != nil {
		// A file that does not read cleanly runs none of its hooks.
		hooks = nil
		d.log.Warn("lifecycle hooks: not read, so none of the file's run", "file", filepath.Join(d.dir, lifecycle.GlobalFile), "err", err)
	}
	// The repository's file is read from its main work tree, for a session
	// in a folder of it or in another worktree of it too, and trusted there.
	// gitops.Repo takes a linked worktree for its repository's only while
	// the repository lists it, both ways: a folder whose .git names a
	// trusted repository it is no worktree of is a repository of its own,
	// and runs none of that one's hooks in it.
	if repo := gitops.Repo(ev.Project); repo != "" {
		p, err := lifecycle.LoadProject(repo, d.repoTrust.Trusted)
		switch {
		case err != nil:
			d.log.Warn("lifecycle hooks: not read", "file", p.File, "err", err)
		case p.File != "" && !p.Trusted:
			d.log.Warn("lifecycle hooks: the repository's did not run, as the user has not trusted the file as it reads",
				"file", p.File, "event", ev.Name, "session", ev.SessionID, "trust", repotrust.AllowCommand("", p.File))
		default:
			hooks = append(hooks, p.Hooks...)
		}
	}
	for _, h := range lifecycle.For(hooks, ev) {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		out, err := lifecycle.Run(ctx, h, ev)
		if ctx.Err() != nil {
			return // the daemon stopped it
		}
		if err != nil {
			d.log.Warn("lifecycle hook failed", "hook", h.Label(), "event", ev.Name, "session", ev.SessionID, "err", err, "output", out)
			continue
		}
		d.log.Debug("lifecycle hook ran", "hook", h.Label(), "event", ev.Name, "session", ev.SessionID, "took", time.Since(start))
	}
}

// hookRuns are the lifecycle hooks waiting and running: a lane for each
// session, run in the order its events came, one at a time, so that two of
// its hooks never work on its folder at once.
type hookRuns struct {
	mu     sync.Mutex
	closed bool
	lanes  map[string]*hookLane
	wg     sync.WaitGroup
}

// hookLane is what of one session's hooks waits to run.
type hookLane struct {
	queue []func()
	done  chan struct{}
}

// start runs fn in the lane of session id after what is in it, false when
// the lane is full or the runs are closed.
func (r *hookRuns) start(id string, fn func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	if lane, ok := r.lanes[id]; ok {
		if len(lane.queue) >= maxQueuedHookEvents {
			return false
		}
		lane.queue = append(lane.queue, fn)
		return true
	}
	if r.lanes == nil {
		r.lanes = map[string]*hookLane{}
	}
	lane := &hookLane{queue: []func(){fn}, done: make(chan struct{})}
	r.lanes[id] = lane
	r.wg.Go(func() { r.drain(id, lane) })
	return true
}

// drain runs lane's functions until it is empty, then lets it go.
func (r *hookRuns) drain(id string, lane *hookLane) {
	defer close(lane.done)
	for {
		r.mu.Lock()
		if len(lane.queue) == 0 {
			delete(r.lanes, id)
			r.mu.Unlock()
			return
		}
		fn := lane.queue[0]
		lane.queue = lane.queue[1:]
		r.mu.Unlock()
		fn()
	}
}

// waitSession waits until any currently queued or running lifecycle hooks for
// session id finish, or ctx expires.
func (r *hookRuns) waitSession(ctx context.Context, id string) error {
	for {
		r.mu.Lock()
		lane := r.lanes[id]
		r.mu.Unlock()
		if lane == nil {
			return nil
		}
		select {
		case <-lane.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// closeAndWait takes no more and waits for what was taken: the daemon's
// context, ended first, ends the hooks running and skips those waiting.
func (r *hookRuns) closeAndWait() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.wg.Wait()
}
