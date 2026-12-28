package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const worktreeSetupStatusFile = "worktree-setup.json"

type wtHookJob struct {
	kind   string // "setup" or "session_close"
	gen    uint64
	occGen uint64
	cancel context.CancelFunc
	done   chan struct{}
}

type wtHookEntry struct {
	gen          uint64
	removing     bool
	promoting    bool
	occupancyGen uint64
	jobs         map[*wtHookJob]struct{}
}

type worktreeSetupRecord struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type worktreeSetupFile struct {
	Statuses map[string]worktreeSetupRecord `json:"statuses"`
}

// worktreeHookManager coordinates per-worktree background hooks (async
// setup_cmd and session_close_cmd), keyed by canonical worktree path, manages
// atomic removal/promotion reservations and occupancy generations, and persists
// WorktreeSetupStatus across daemon restarts.
type worktreeHookManager struct {
	mu       sync.Mutex
	path     string
	closing  bool
	entries  map[string]*wtHookEntry
	statuses map[string]*protocol.WorktreeSetupStatus
	wg       sync.WaitGroup
}

func (m *worktreeHookManager) entryLocked(key string) *wtHookEntry {
	if m.entries == nil {
		m.entries = map[string]*wtHookEntry{}
	}
	e := m.entries[key]
	if e == nil {
		e = &wtHookEntry{jobs: map[*wtHookJob]struct{}{}}
		m.entries[key] = e
	}
	return e
}

func (m *worktreeHookManager) load(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.path = ""
	if dir != "" {
		m.path = filepath.Join(dir, worktreeSetupStatusFile)
	}
	m.statuses = map[string]*protocol.WorktreeSetupStatus{}
	if m.path == "" {
		return
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		return
	}
	var f worktreeSetupFile
	if err := json.Unmarshal(data, &f); err != nil || len(f.Statuses) == 0 {
		return
	}
	swept := false
	for k, rec := range f.Statuses {
		key := canonicalWorktreePath(k)
		if key == "" {
			continue
		}
		st := &protocol.WorktreeSetupStatus{State: rec.State, Error: rec.Error}
		if st.State == protocol.WorktreeSetupQueued || st.State == protocol.WorktreeSetupRunning {
			st.State = protocol.WorktreeSetupInterrupted
			st.Error = "Setup interrupted by daemon restart"
			swept = true
		}
		m.statuses[key] = st
	}
	if swept {
		m.saveLocked()
	}
}

func (m *worktreeHookManager) saveLocked() {
	if m.path == "" {
		return
	}
	out := worktreeSetupFile{Statuses: make(map[string]worktreeSetupRecord, len(m.statuses))}
	for k, st := range m.statuses {
		if st == nil || st.GetState() == "" {
			continue
		}
		out.Statuses[k] = worktreeSetupRecord{State: st.GetState(), Error: st.GetError()}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	_ = fsutil.Write(m.path, data)
}

func (m *worktreeHookManager) status(wtPath string) *protocol.WorktreeSetupStatus {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return nil
	}
	m.mu.Lock()
	st := m.statuses[key]
	m.mu.Unlock()
	if st == nil {
		return nil
	}
	return proto.CloneOf(st)
}

func (m *worktreeHookManager) setStatusIfGen(wtPath string, gen uint64, st *protocol.WorktreeSetupStatus) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[key]; e != nil && e.gen != gen {
		return // superseded by a removal/recreation generation
	}
	if m.statuses == nil {
		m.statuses = map[string]*protocol.WorktreeSetupStatus{}
	}
	if st == nil {
		delete(m.statuses, key)
	} else {
		m.statuses[key] = proto.CloneOf(st)
	}
	m.saveLocked()
}

func (m *worktreeHookManager) forgetStatus(wtPath string) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return
	}
	m.mu.Lock()
	delete(m.statuses, key)
	m.saveLocked()
	m.mu.Unlock()
}

// noteOccupied marks wtPath as newly occupied by a session, bumping its
// occupancy generation and canceling any queued/running session_close_cmd job
// from an earlier empty generation.
func (m *worktreeHookManager) noteOccupied(wtPath string) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return
	}
	m.mu.Lock()
	e := m.entryLocked(key)
	e.occupancyGen++
	for job := range e.jobs {
		if job.kind == "session_close" {
			job.cancel()
		}
	}
	m.mu.Unlock()
}

// occupancyGen returns the current occupancy generation for wtPath.
func (m *worktreeHookManager) occupancyGen(wtPath string) uint64 {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[key]; e != nil {
		return e.occupancyGen
	}
	return 0
}

// reservePromotion marks wtPath as an active promotion destination so a
// concurrent RemoveWorktree cannot invalidate it during setup/restart/cleanup.
func (m *worktreeHookManager) reservePromotion(wtPath string) func() {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return func() {}
	}
	m.mu.Lock()
	e := m.entryLocked(key)
	e.promoting = true
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if cur := m.entries[key]; cur != nil {
				cur.promoting = false
			}
			m.mu.Unlock()
		})
	}
}

// reserveRemoval atomically closes new hook admission for wtPath, increments
// its generation, cancels every queued or running hook for wtPath, and waits
// for them to drain. Refuses removal if a promotion is currently in flight for
// wtPath. The caller must invoke release(removed) when RemoveWorktree ends.
func (m *worktreeHookManager) reserveRemoval(ctx context.Context, wtPath string) (release func(removed bool), err error) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return func(bool) {}, nil
	}
	m.mu.Lock()
	e := m.entryLocked(key)
	if e.promoting {
		m.mu.Unlock()
		return nil, errors.New("worktree is currently being promoted; try again shortly")
	}
	if e.removing {
		m.mu.Unlock()
		return nil, errors.New("worktree removal is already in progress")
	}
	e.removing = true
	e.gen++
	m.markActiveCanceledLocked(key)
	var waits []chan struct{}
	for job := range e.jobs {
		job.cancel()
		waits = append(waits, job.done)
	}
	m.mu.Unlock()

	for _, ch := range waits {
		select {
		case <-ch:
		case <-ctx.Done():
			m.mu.Lock()
			if cur := m.entries[key]; cur != nil {
				cur.removing = false
			}
			m.mu.Unlock()
			return nil, ctx.Err()
		}
	}

	var once sync.Once
	return func(removed bool) {
		once.Do(func() {
			m.mu.Lock()
			if cur := m.entries[key]; cur != nil {
				cur.removing = false
			}
			if removed {
				delete(m.statuses, key)
				m.saveLocked()
			}
			m.mu.Unlock()
		})
	}, nil
}

// cancelAndWait cancels every queued or running worktree hook (setup_cmd and
// session_close_cmd) for wtPath and waits until they exit or ctx expires.
func (m *worktreeHookManager) cancelAndWait(ctx context.Context, wtPath string) error {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return nil
	}
	m.mu.Lock()
	var waits []chan struct{}
	if e := m.entries[key]; e != nil {
		e.gen++
		m.markActiveCanceledLocked(key)
		for job := range e.jobs {
			job.cancel()
			waits = append(waits, job.done)
		}
	}
	m.mu.Unlock()
	for _, ch := range waits {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (m *worktreeHookManager) registerJob(wtPath, kind string, baseCtx context.Context, wantOccGen *uint64) (context.Context, *wtHookJob, bool) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return nil, nil, false
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing || baseCtx.Err() != nil {
		return nil, nil, false
	}
	e := m.entryLocked(key)
	if e.removing {
		return nil, nil, false
	}
	if wantOccGen != nil && e.occupancyGen != *wantOccGen {
		return nil, nil, false
	}
	jobCtx, cancel := context.WithCancel(baseCtx)
	job := &wtHookJob{
		kind:   kind,
		gen:    e.gen,
		occGen: e.occupancyGen,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	e.jobs[job] = struct{}{}
	m.wg.Add(1)
	return jobCtx, job, true
}

func (m *worktreeHookManager) isCloseJobValid(wtPath string, occGen, gen uint64) bool {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[key]
	if e == nil {
		return false
	}
	return !m.closing && !e.removing && e.gen == gen && e.occupancyGen == occGen
}

func (m *worktreeHookManager) finishJob(wtPath string, job *wtHookJob) {
	key := canonicalWorktreePath(wtPath)
	m.mu.Lock()
	if e := m.entries[key]; e != nil {
		delete(e.jobs, job)
	}
	m.mu.Unlock()
	job.cancel()
	close(job.done)
	m.wg.Done()
}

// closeAndWait cancels all queued and running worktree hooks on daemon
// shutdown and waits for every goroutine to finish.
func (m *worktreeHookManager) closeAndWait() {
	m.mu.Lock()
	m.closing = true
	for _, e := range m.entries {
		for job := range e.jobs {
			job.cancel()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// startSetup enqueues an asynchronous setup_cmd for ps, updating
// WorktreeSetupStatus as it transitions from queued -> running -> terminal
// state and notifying live agents in that worktree without holding repoHookLock
// and without broadcasting raw hook output.
// markActiveCanceledLocked transitions a queued or running status for key to
// canceled when cancelAndWait/reserveRemoval bumps the entry generation before
// the canceled job goroutine exits. Caller holds m.mu.
func (m *worktreeHookManager) markActiveCanceledLocked(key string) {
	if cur, ok := m.statuses[key]; ok && (cur.GetState() == protocol.WorktreeSetupQueued || cur.GetState() == protocol.WorktreeSetupRunning) {
		m.statuses[key] = &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupCanceled}
		m.saveLocked()
	}
}

func (m *worktreeHookManager) startSetup(d *Daemon, ps gitops.PendingSetup) {
	wtPath := ps.Path
	if d.worktreeSandboxed(wtPath) {
		return
	}
	jobCtx, job, ok := m.registerJob(wtPath, "setup", d.ctx, nil)
	if !ok {
		return
	}
	gen := job.gen
	m.setStatusIfGen(wtPath, gen, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupQueued})
	d.pokeStatus()

	go func() {
		defer m.finishJob(wtPath, job)

		var trusted gitops.HookTrust
		if d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		out, err := gitops.RunPendingSetup(jobCtx, ps, trusted, func() {
			m.setStatusIfGen(wtPath, gen, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupRunning})
			d.pokeStatus()
			// Dispatch agent notification asynchronously outside repoHookLock
			// and bound to jobCtx so a slow peer never blocks hook execution
			// or cancellation.
			go d.notifyWorktreeAgents(jobCtx, wtPath, fmt.Sprintf("[Mako worktree setup] Running repository setup_cmd in %s (branch %s). Dependencies or generated files may still be installing until setup completes.", ps.Path, ps.Branch))
		})

		switch {
		case err == nil:
			m.setStatusIfGen(wtPath, gen, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupDone})
			d.pokeStatus()
			go d.notifyWorktreeAgents(jobCtx, wtPath, fmt.Sprintf("[Mako worktree setup] Repository setup_cmd completed successfully in %s.", ps.Path))
		case errors.Is(err, gitops.ErrHookUntrusted) || errors.Is(err, gitops.ErrHookDisabled):
			m.setStatusIfGen(wtPath, gen, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupSkipped})
			d.pokeStatus()
		case errors.Is(jobCtx.Err(), context.Canceled):
			state := protocol.WorktreeSetupCanceled
			errMsg := ""
			if d.ctx != nil && d.ctx.Err() != nil {
				state = protocol.WorktreeSetupInterrupted
				errMsg = "Setup interrupted by daemon shutdown"
			}
			m.setStatusIfGen(wtPath, gen, &protocol.WorktreeSetupStatus{State: state, Error: errMsg})
			d.pokeStatus()
		default:
			safeErr := safeWorktreeSetupError(err)
			m.setStatusIfGen(wtPath, gen, &protocol.WorktreeSetupStatus{
				State: protocol.WorktreeSetupFailed,
				Error: safeErr,
			})
			d.log.Warn("worktree async setup_cmd failed",
				"path", ps.Path,
				"repo", ps.Repo,
				"branch", ps.Branch,
				"err", err,
				"output", tailLines(out, 20),
			)
			d.pokeStatus()
			go d.notifyWorktreeAgents(jobCtx, wtPath, fmt.Sprintf("[Mako worktree setup] Repository setup_cmd failed in %s (%s). See daemon logs for details.", ps.Path, safeErr))
		}
	}()
}

// startSessionClose enqueues session_close_cmd for worktree w after the last
// session in that worktree closes permanently. At-most-once: dropped on daemon
// shutdown, reoccupation (occupancyGen change), or worktree removal; never
// retried.
func (m *worktreeHookManager) startSessionClose(
	d *Daemon,
	w *protocol.Worktree,
	sessionID string,
	occGen uint64,
	waitSessionEnd func(context.Context) error,
) {
	if w == nil || w.GetPath() == "" || w.GetRepo() == "" {
		return
	}
	wtCopy := proto.CloneOf(w)
	wtPath := wtCopy.GetPath()
	jobCtx, job, ok := m.registerJob(wtPath, "session_close", d.ctx, &occGen)
	if !ok {
		return
	}
	gen := job.gen
	go func() {
		defer m.finishJob(wtPath, job)
		if waitSessionEnd != nil {
			if err := waitSessionEnd(jobCtx); err != nil {
				return
			}
		}
		if !m.isCloseJobValid(wtPath, occGen, gen) {
			return
		}
		var trusted gitops.HookTrust
		if d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		onBeforeRun := func() bool {
			if !m.isCloseJobValid(wtPath, occGen, gen) {
				return false
			}
			return !d.hasSessionInWorktree(wtPath) && !d.worktreeSandboxed(wtPath)
		}
		out, err := gitops.RunSessionCloseHook(jobCtx, wtCopy, sessionID, trusted, onBeforeRun)
		if err != nil && !errors.Is(jobCtx.Err(), context.Canceled) {
			d.log.Warn("worktree session_close_cmd failed",
				"path", wtPath,
				"repo", wtCopy.GetRepo(),
				"branch", wtCopy.GetBranch(),
				"session", sessionID,
				"err", err,
				"output", tailLines(out, 20),
			)
		}
	}()
}

// safeWorktreeSetupError converts a hook error into a fixed safe diagnostic
// (timeout / exit status / failure class) that never includes raw stdout/stderr
// lines or credentials.
func safeWorktreeSetupError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Worktree setup timed out"
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return fmt.Sprintf("Worktree setup exited with status %d", exitErr.ExitCode())
	}
	return "Worktree setup failed"
}

// linkedWorktreeForPath returns a Worktree descriptor if dir lies inside a
// linked git worktree (i.e. WorkTree(dir) reports top != repo), or nil
// otherwise. Used for project-only sessions whose SessionInfo.Worktree is nil.
func linkedWorktreeForPath(dir string) *protocol.Worktree {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	top, repo := gitops.WorkTree(dir)
	if top == "" || repo == "" {
		return nil
	}
	if canonicalWorktreePath(top) == canonicalWorktreePath(repo) {
		return nil
	}
	return &protocol.Worktree{
		Repo:   repo,
		Path:   top,
		Branch: gitops.Branch(top),
	}
}

// notifyWorktreeAgents delivers a concise system notice to live non-shell
// agent sessions running inside wtPath, bound to ctx.
func (d *Daemon) notifyWorktreeAgents(ctx context.Context, wtPath, notice string) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	key := canonicalWorktreePath(wtPath)
	if key == "" || strings.TrimSpace(notice) == "" {
		return
	}
	var targets []*session.Session
	for _, info := range d.sessions.list() {
		if info.GetState() != protocol.StateRunning {
			continue
		}
		if ag := info.GetAgent(); ag == "" || ag == agentspec.ShellName {
			continue
		}
		if pathMatchesWorktree(info.GetWorktree().GetPath(), key) || pathMatchesWorktree(info.GetProject(), key) {
			if s, ok := d.sessions.get(info.GetId()); ok {
				targets = append(targets, s)
			}
		}
	}
	for _, s := range targets {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		d.deliverSessionNotice(ctx, s, notice)
	}
}

// deliverSessionNotice delivers a concise system notice to a live agent
// session using its native channel (OMP RPC, ACP, Codex or the MCP inbox)
// or typing into the terminal otherwise. Must NEVER be called
// while holding store locks (MCP inbox notes synchronously notify plugins which
// call d.listSessions).
func (d *Daemon) deliverSessionNotice(ctx context.Context, s *session.Session, notice string) bool {
	if s == nil || strings.TrimSpace(notice) == "" {
		return false
	}
	if ctx == nil {
		ctx = d.ctx
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	info := s.Info()
	if ag := info.GetAgent(); ag == "" || ag == agentspec.ShellName {
		return false
	}
	id := s.ID()
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		b, err := d.requireOMPRPCBridge(id)
		if err == nil {
			var st DeliveryStatus
			st, err = b.promptStatus(ctx, notice)
			if st == DeliveryAccepted || st == DeliveryUncertain {
				if st == DeliveryUncertain {
					d.log.Warn("session notice: OMP RPC delivery uncertain; settling to avoid replay", "session", id, "err", err)
				}
				return true
			}
		}
		if err != nil {
			d.log.Warn("session notice: OMP RPC delivery failed", "session", id, "err", err)
			return false
		}
		return true
	}
	if b := d.acpBridge(id); b != nil {
		st, err := b.DeliverPrompt(ctx, notice)
		if st == DeliveryAccepted || st == DeliveryUncertain {
			if st == DeliveryUncertain {
				d.log.Warn("session notice: acp delivery uncertain; settling to avoid replay", "session", id, "err", err)
			}
			return true
		}
		d.log.Warn("session notice: acp delivery failed", "session", id, "err", err)
		return false
	}
	if b := d.codexBridge(id); b != nil {
		if b.ThreadID() != "" {
			if st, _ := d.deliverViaCodexBridgeStatus(ctx, id, notice); st == DeliveryAccepted || st == DeliveryUncertain {
				return true
			}
		}
		d.prompting.during(s, func() { d.deliverCodexOrInitialPrompt(s, b, notice) })
		return true
	}
	if d.projectAgents.peer(id) != nil {
		if _, err := d.projectAgents.messages.note(id, id, notice, info.GetProject()); err == nil {
			return true
		}
	}
	d.prompting.during(s, func() { d.deliverInitialPrompt(s, notice) })
	return true
}

func pathMatchesWorktree(p, canonicalWT string) bool {
	c := canonicalWorktreePath(p)
	return c != "" && (c == canonicalWT || homefs.Within(c, canonicalWT))
}

// hasSessionInWorktree reports whether any saved, starting, or live session
// currently occupies wtPath (either via Worktree.Path or via Project inside wtPath).
func (d *Daemon) hasSessionInWorktree(wtPath string) bool {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return false
	}
	for _, rec := range d.storeSessions().AllRecords() {
		if pathMatchesWorktree(rec.Place.Worktree.GetPath(), key) ||
			pathMatchesWorktree(rec.Def.Request.GetWorktree().GetPath(), key) ||
			pathMatchesWorktree(rec.Place.Project, key) {
			return true
		}
	}
	for _, rp := range d.storeSessions().AllRuns() {
		if pathMatchesWorktree(rp.Place.Worktree.GetPath(), key) ||
			pathMatchesWorktree(rp.Launch.Request.GetWorktree().GetPath(), key) ||
			pathMatchesWorktree(rp.Place.Project, key) {
			return true
		}
	}
	for _, info := range d.sessions.list() {
		if pathMatchesWorktree(info.GetWorktree().GetPath(), key) ||
			pathMatchesWorktree(info.GetProject(), key) {
			return true
		}
	}
	return false
}

func tailLines(out string, maxLines int) string {
	if out == "" || maxLines <= 0 {
		return ""
	}
	lines := strings.Split(out, "\n")
	if len(lines) <= maxLines {
		return out
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}
