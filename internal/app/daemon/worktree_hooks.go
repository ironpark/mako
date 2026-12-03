package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

const (
	worktreeSetupStatusFile = "worktree-setup.json"
	maxWorktreeSetupErrLen  = 160
)

type wtHookJob struct {
	kind   string // "setup" or "session_close"
	cancel context.CancelFunc
	done   chan struct{}
}

type worktreeSetupRecord struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type worktreeSetupFile struct {
	Statuses map[string]worktreeSetupRecord `json:"statuses"`
}

// worktreeHookManager coordinates per-worktree background hooks (async
// setup_cmd and session_close_cmd), keyed by canonical worktree path, and
// persists WorktreeSetupStatus across daemon restarts.
type worktreeHookManager struct {
	mu       sync.Mutex
	path     string
	closing  bool
	jobs     map[string]map[*wtHookJob]struct{}
	statuses map[string]*protocol.WorktreeSetupStatus
	wg       sync.WaitGroup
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

func (m *worktreeHookManager) setStatus(wtPath string, st *protocol.WorktreeSetupStatus) {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return
	}
	m.mu.Lock()
	if m.statuses == nil {
		m.statuses = map[string]*protocol.WorktreeSetupStatus{}
	}
	if st == nil {
		delete(m.statuses, key)
	} else {
		m.statuses[key] = proto.CloneOf(st)
	}
	m.saveLocked()
	m.mu.Unlock()
}

func (m *worktreeHookManager) forgetStatus(wtPath string) {
	m.setStatus(wtPath, nil)
}

func (m *worktreeHookManager) registerJob(wtPath, kind string, baseCtx context.Context) (context.Context, *wtHookJob, bool) {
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
	jobCtx, cancel := context.WithCancel(baseCtx)
	job := &wtHookJob{
		kind:   kind,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	if m.jobs == nil {
		m.jobs = map[string]map[*wtHookJob]struct{}{}
	}
	if m.jobs[key] == nil {
		m.jobs[key] = map[*wtHookJob]struct{}{}
	}
	m.jobs[key][job] = struct{}{}
	m.wg.Add(1)
	return jobCtx, job, true
}

func (m *worktreeHookManager) finishJob(wtPath string, job *wtHookJob) {
	key := canonicalWorktreePath(wtPath)
	m.mu.Lock()
	if set := m.jobs[key]; set != nil {
		delete(set, job)
		if len(set) == 0 {
			delete(m.jobs, key)
		}
	}
	m.mu.Unlock()
	job.cancel()
	close(job.done)
	m.wg.Done()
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
	for job := range m.jobs[key] {
		job.cancel()
		waits = append(waits, job.done)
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

// closeAndWait cancels all queued and running worktree hooks on daemon
// shutdown and waits for every goroutine to finish.
func (m *worktreeHookManager) closeAndWait() {
	m.mu.Lock()
	m.closing = true
	for _, set := range m.jobs {
		for job := range set {
			job.cancel()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// startSetup enqueues an asynchronous setup_cmd for ps, updating
// WorktreeSetupStatus as it transitions from queued -> running -> terminal
// state and notifying live agents in that worktree.
func (m *worktreeHookManager) startSetup(d *Daemon, ps gitops.PendingSetup) {
	wtPath := ps.Path
	jobCtx, job, ok := m.registerJob(wtPath, "setup", d.ctx)
	if !ok {
		return
	}
	m.setStatus(wtPath, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupQueued})
	d.pokeStatus()

	go func() {
		defer m.finishJob(wtPath, job)

		var trusted gitops.HookTrust
		if d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		out, err := gitops.RunPendingSetup(jobCtx, ps, trusted, func() {
			m.setStatus(wtPath, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupRunning})
			d.pokeStatus()
			d.notifyWorktreeAgents(wtPath, fmt.Sprintf("[Mako worktree setup] Running repository setup_cmd in %s (branch %s). Dependencies or generated files may still be installing until setup completes.", ps.Path, ps.Branch))
		})

		switch {
		case err == nil:
			m.setStatus(wtPath, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupDone})
			d.pokeStatus()
			d.notifyWorktreeAgents(wtPath, fmt.Sprintf("[Mako worktree setup] Repository setup_cmd completed successfully in %s.", ps.Path))
		case errors.Is(err, gitops.ErrHookUntrusted) || errors.Is(err, gitops.ErrHookDisabled):
			m.setStatus(wtPath, &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupSkipped})
			d.pokeStatus()
		case errors.Is(jobCtx.Err(), context.Canceled):
			state := protocol.WorktreeSetupCanceled
			errMsg := ""
			if d.ctx != nil && d.ctx.Err() != nil {
				state = protocol.WorktreeSetupInterrupted
				errMsg = "Setup interrupted by daemon shutdown"
			}
			m.setStatus(wtPath, &protocol.WorktreeSetupStatus{State: state, Error: errMsg})
			d.pokeStatus()
		default:
			concise := conciseWorktreeHookError(err, out)
			m.setStatus(wtPath, &protocol.WorktreeSetupStatus{
				State: protocol.WorktreeSetupFailed,
				Error: concise,
			})
			d.log.Warn("worktree async setup_cmd failed",
				"path", ps.Path,
				"repo", ps.Repo,
				"branch", ps.Branch,
				"err", err,
				"output", tailLines(out, 20),
			)
			d.pokeStatus()
			d.notifyWorktreeAgents(wtPath, fmt.Sprintf("[Mako worktree setup] Repository setup_cmd failed in %s: %s", ps.Path, concise))
		}
	}()
}

// startSessionClose enqueues session_close_cmd for worktree w after the last
// session in that worktree closes permanently. At-most-once: dropped on daemon
// shutdown or worktree removal, never retried.
func (m *worktreeHookManager) startSessionClose(d *Daemon, w *protocol.Worktree, sessionID string) {
	if w == nil || w.GetPath() == "" || w.GetRepo() == "" {
		return
	}
	wtCopy := proto.CloneOf(w)
	wtPath := wtCopy.GetPath()
	jobCtx, job, ok := m.registerJob(wtPath, "session_close", d.ctx)
	if !ok {
		return
	}
	go func() {
		defer m.finishJob(wtPath, job)
		var trusted gitops.HookTrust
		if d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		onBeforeRun := func() bool {
			d.sessionMu.Lock()
			defer d.sessionMu.Unlock()
			return !d.hasSessionInWorktreeLocked(wtPath) && !d.worktreeSandboxedLocked(wtPath)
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

// notifyWorktreeAgents delivers a concise system notice to live non-shell
// agent sessions running inside wtPath.
func (d *Daemon) notifyWorktreeAgents(wtPath, notice string) {
	key := canonicalWorktreePath(wtPath)
	if key == "" || strings.TrimSpace(notice) == "" {
		return
	}
	var targets []*session.Session
	d.sessionMu.Lock()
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
	d.sessionMu.Unlock()
	for _, s := range targets {
		d.deliverSessionNotice(s, notice)
	}
}

// deliverSessionNotice delivers a concise system notice to a live agent
// session using its native channel when available (ACP bridge, Codex bridge,
// MCP inbox delivery) or PTY prompt delivery otherwise.
func (d *Daemon) deliverSessionNotice(s *session.Session, notice string) {
	if s == nil || strings.TrimSpace(notice) == "" {
		return
	}
	info := s.Info()
	if ag := info.GetAgent(); ag == "" || ag == agentspec.ShellName {
		return
	}
	id := s.ID()
	if b := d.acpBridge(id); b != nil {
		if err := b.sendPrompt(d.ctx, notice); err != nil {
			d.log.Warn("session notice: acp delivery failed", "session", id, "err", err)
		}
		return
	}
	if b := d.codexBridge(id); b != nil {
		if b.threadID() == "" || !d.deliverViaCodexBridge(d.ctx, id, notice) {
			go d.deliverCodexOrInitialPrompt(s, b, notice)
		}
		return
	}
	if d.projectAgents.peer(id) != nil {
		if _, err := d.projectAgents.messages.note(id, id, notice, info.GetProject()); err == nil {
			return
		}
	}
	go d.deliverInitialPrompt(s, notice)
}

func pathMatchesWorktree(p, canonicalWT string) bool {
	c := canonicalWorktreePath(p)
	return c != "" && (c == canonicalWT || homefs.Within(c, canonicalWT))
}

// hasSessionInWorktreeLocked reports whether any saved or live session currently
// occupies wtPath (either via Worktree.Path or via Project inside wtPath).
// Caller holds sessionMu.
func (d *Daemon) hasSessionInWorktreeLocked(wtPath string) bool {
	key := canonicalWorktreePath(wtPath)
	if key == "" {
		return false
	}
	for _, entry := range d.saved {
		if pathMatchesWorktree(entry.Info.GetWorktree().GetPath(), key) ||
			pathMatchesWorktree(entry.Request.GetWorktree().GetPath(), key) ||
			pathMatchesWorktree(entry.Info.GetProject(), key) {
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

func conciseWorktreeHookError(err error, out string) string {
	line := ""
	for l := range strings.Lines(out) {
		if t := strings.TrimSpace(l); t != "" {
			line = t
		}
	}
	msg := cmp.Or(line, err.Error())
	msg = strings.Join(strings.Fields(protocol.Printable(msg)), " ")
	if len(msg) > maxWorktreeSetupErrLen {
		msg = truncateUTF8(msg, maxWorktreeSetupErrLen-1) + "…"
	}
	return msg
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
