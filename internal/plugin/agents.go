package plugin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

// A plugin with sessions:write sends this node's agents messages, starts
// agents and stops those it started, through the daemon's own paths: the
// agents' mailbox, its message headed as the plugin's so that the agent
// cannot take it for the user's or mako's; and the sessions an agent's
// spawn_agent starts, the plugin named as their parent.
//
// Starting an agent runs a program that costs money. The permission
// alone does not start one: the first time, the user is asked in the
// window (or `mako plugins allow-agent`), as for the permissions, and
// allows that start alone or every one of the plugin's from then on, on
// this node. The call does not wait for the answer, which may come in
// minutes, nor for the start, which may take most of one: it returns at
// once, and the outcome is told to the plugin as an event of its own.

const (
	maxAgentPrompt   = 64 << 10
	maxAgentMessage  = 32 << 10
	maxPluginAgents  = 3
	agentStartsPerHr = 10
	messagesPerMin   = 30
	// agentAskFor is how long an ask waits for the user.
	agentAskFor = 10 * time.Minute
	// agentStartFor bounds a start, which resolves the agent's servers.
	agentStartFor = 2 * time.Minute
	// maxAskPrompt is what of the prompt the user is shown.
	maxAskPrompt = 2 << 10
)

// AgentStart is an agent a plugin starts: the agent and profile, in a
// folder of a project of this node's, with a prompt and a name. NoYolo
// starts it with YOLO off, whatever its profile says. Background says the
// start was triggered by a scheduled tick or another unattended callback.
// ExpectedBranch, when non-empty, requires Root's git
// checkout to still be on that local branch immediately before launch.
// MinSandbox carries any persisted workspace sandbox floor for Root.
type AgentStart struct {
	Agent, Profile, Project, Root, Prompt, Name, ParentSessionID string
	ExpectedBranch                                               string
	MinSandbox                                                   string
	NoYolo                                                       bool
	Background                                                   bool
}

// AgentHost is the daemon's side of sessions:write.
type AgentHost interface {
	// Send leaves text, from the plugin, for the agent of a session of
	// this node's that takes messages, and returns the message's ID.
	Send(plugin, session, text string) (uint64, error)
	// Start starts an agent for the plugin and returns its session.
	Start(ctx context.Context, plugin string, req AgentStart) (string, error)
	// Stop stops a session the plugin started; refused for any other.
	Stop(plugin, session string) error
	// Running counts the plugin's sessions that run.
	Running(plugin string) int
}

// SessionNotifier is an optional extension of AgentHost that lets a background
// plugin action surface a notice and attention mark on a session so open and
// future windows show it in Needs You and toasts.
type SessionNotifier interface {
	NotifySession(sessionID, title, body string)
}

// SessionInspector is an optional extension of AgentHost that reports whether
// a local session runs in YOLO mode and under which workspace sandbox.
type SessionInspector interface {
	SessionSecurity(sessionID string) (yolo bool, sandbox string)
}

// SandboxInspector is an optional extension of AgentHost that reports the
// strictest workspace sandbox mode associated with a local folder (including
// its git worktree/repository and any closed sandboxed sessions).
type SandboxInspector interface {
	FolderSandbox(root string) string
}

// FullAgentHost is the complete daemon-side sessions:write contract combining
// AgentHost with all optional session notification and security extensions.
type FullAgentHost interface {
	AgentHost
	SessionNotifier
	SessionInspector
	SandboxInspector
}

// ParentOf is the parent a session a plugin started is saved with: no
// session's ID, so that no agent passes for it, nor it for an agent.
func ParentOf(plugin string) string { return "plugin:" + plugin }

// agentAsk is a start or one-shot ask that waits for the user.
type agentAsk struct {
	ctx     context.Context
	id      string
	kind    string // "" for start (sessions:write), "ask" for one-shot ask (agents:ask)
	req     AgentStart
	q       AgentQuestion
	title   string
	tag     string
	project string
	name    string // the project's
	// checkout is the commit an ask runs at, in a temporary checkout of
	// its root's repository; "" for the root itself.
	checkout   string
	since      time.Time
	background bool
}

// asks are a plugin's starts or questions waiting for the user: one at a time.
type asks struct {
	mu  sync.Mutex
	ask *agentAsk
}

func (a *asks) get() *agentAsk {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ask
}

func (a *asks) offer(ask *agentAsk) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ask.ctx.Err(); err != nil {
		return err
	}
	if a.ask != nil {
		return hostErrorf(ErrQuotaExceeded, "another agent the plugin asked waits for the user")
	}
	a.ask = ask
	return nil
}

func (p *plugin) admitAgentJob(ctx context.Context, ask *agentAsk, kind JobKind) error {
	jobCtx, cancel := context.WithCancel(p.m.ctx)
	ask.ctx = jobCtx
	if err := jobRegistryFor(p).admit(ctx, ask.id, kind, JobPendingApproval, ask.tag, cancel); err != nil {
		cancel()
		return err
	}
	return nil
}

// take takes the ask of the ID off, if it is the one waiting.
func (a *asks) take(id string) *agentAsk {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ask == nil || a.ask.id != id {
		return nil
	}
	ask := a.ask
	a.ask = nil
	return ask
}

func (h *host) MessagesSendMessage(ctx context.Context, req *hostapi.SendMessageRequest) (*hostapi.SendMessageResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := h.p.m.ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-h.p.done:
		return nil, errGone
	default:
	}
	if ok, retry := h.p.rates.messages.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin sent more than %d messages a minute", messagesPerMin))
	}
	text := req.GetText()
	if strings.TrimSpace(text) == "" || len(text) > maxAgentMessage || !utf8.ValidString(text) {
		return nil, hostErrorf(ErrInvalidArgument, "a message is text of 1 to %d KiB", maxAgentMessage>>10)
	}
	agents := h.p.m.cfg.Agents
	if agents == nil {
		return nil, hostErrorf(ErrUnavailable, "this node takes no messages from plugins")
	}
	var sessionRoot string
	if h.p.m.cfg.Sessions != nil {
		for _, s := range h.p.m.cfg.Sessions() {
			if s.GetId() == req.GetSessionId() {
				sessionRoot = s.GetProject()
				break
			}
		}
	}
	inv, err := h.p.hostInvocation(ctx)
	if err != nil {
		return nil, err
	}
	unattended := inv.Background || !h.p.rootWatched(sessionRoot)
	if inspector, ok := agents.(SessionInspector); ok {
		if yolo, _ := inspector.SessionSecurity(req.GetSessionId()); yolo {
			if req.GetNoYolo() {
				return nil, hostErrorf(ErrPermissionDenied, "refusing to send a message to a YOLO session (noYolo)")
			}
			if unattended && !req.GetAllowYolo() {
				return nil, hostErrorf(ErrPermissionDenied, "background plugin dispatch refuses YOLO sessions without explicit opt-in")
			}
			if !h.p.bundled && !h.p.m.grant.get(h.p.id).AgentsAllowed {
				return nil, hostErrorf(ErrPermissionDenied, "plugin is not allowed to message a YOLO session without agent permission")
			}
		}
	}
	if _, err := h.p.hostInvocation(ctx); err != nil {
		return nil, err
	}
	id, err := agents.Send(h.p.id, req.GetSessionId(), text)
	if err != nil {
		return nil, err
	}
	if unattended {
		h.p.addBgDispatch(bgDispatch{sessionID: req.GetSessionId()})
	}
	return &hostapi.SendMessageResponse{Id: strconv.FormatUint(id, 10)}, nil
}

func (h *host) MessagesStartAgent(ctx context.Context, req *hostapi.StartAgentRequest) (*hostapi.StartAgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := h.p
	if err := p.m.ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-p.done:
		return nil, errGone
	default:
	}
	agents := p.m.cfg.Agents
	if agents == nil {
		return nil, hostErrorf(ErrUnavailable, "this node starts no agents for plugins")
	}
	prompt := req.GetPrompt()
	if strings.TrimSpace(prompt) == "" || len(prompt) > maxAgentPrompt || !utf8.ValidString(prompt) {
		return nil, hostErrorf(ErrInvalidArgument, "a prompt is text of 1 to %d KiB", maxAgentPrompt>>10)
	}
	name := strings.Join(strings.Fields(req.GetName()), " ")
	if len(name) > 200 || strings.ContainsFunc(name, uiblock.Spoofing) {
		return nil, hostErrorf(ErrInvalidArgument, "a name is at most 200 bytes, without control or reordering characters")
	}
	if req.GetAgent() == "" || len(req.GetAgent()) > 64 || len(req.GetProfile()) > 64 {
		return nil, hostErrorf(ErrInvalidArgument, "name the agent to start, and its profile if any")
	}
	project, ok := p.m.project(req.GetProject(), req.GetRoot())
	if !ok && p.bundled && p.m.cfg.Git != nil &&
		(p.showsLocalFolderHolding(req.GetRoot()) || p.hasBackgroundLocalFolderHolding(req.GetRoot())) &&
		p.m.cfg.Git.Allowed(GitTarget{Path: req.GetRoot()}) {
		// A bundled plugin (mako-git) may start an agent in a folder of a
		// project's that it shows or watches in the background, such as an
		// agent's worktree, which is not a root of the project's itself.
		project = ProjectRoots{ID: req.GetProject(), Name: req.GetProject(), Roots: []string{req.GetRoot()}}
		ok = true
	}
	if !ok {
		return nil, hostErrorf(ErrNotFound, "this node knows no project %q with the folder %q: see files.listProjects", req.GetProject(), req.GetRoot())
	}
	tag := req.GetTag()
	if err := validateJobTag(tag); err != nil {
		return nil, err
	}
	if n := agents.Running(p.id); n >= maxPluginAgents {
		return nil, hostErrorf(ErrQuotaExceeded, "%d agents the plugin started run: stop one first", n)
	}
	if p.asks.get() != nil {
		return nil, hostErrorf(ErrQuotaExceeded, "another agent the plugin asked to start waits for the user")
	}
	if ok, retry := p.rates.start.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin started %d agents in the last hour, its most", agentStartsPerHr))
	}
	parentID := strings.TrimSpace(req.GetParentSessionId())
	if parentID != "" {
		if len(parentID) > 128 || !utf8.ValidString(parentID) || strings.HasPrefix(parentID, "plugin:") || strings.ContainsFunc(parentID, uiblock.Spoofing) {
			return nil, hostErrorf(ErrInvalidArgument, "parentSessionId is invalid")
		}
		found := false
		for _, s := range p.m.cfg.Sessions() {
			if s.GetId() == parentID {
				found = true
				break
			}
		}
		if !found && p.m.cfg.MeshSessions != nil {
			for _, s := range p.m.cfg.MeshSessions() {
				if s.GetId() == parentID {
					found = true
					break
				}
			}
		}
		if !found {
			return nil, hostErrorf(ErrNotFound, "parentSessionId %q matches no known session", parentID)
		}
	}
	expectedBranch := strings.TrimSpace(req.GetExpectedBranch())
	if len(expectedBranch) > 256 || !utf8.ValidString(expectedBranch) || strings.ContainsFunc(expectedBranch, uiblock.Spoofing) {
		return nil, hostErrorf(ErrInvalidArgument, "expectedBranch is invalid")
	}
	inv, err := h.p.hostInvocation(ctx)
	if err != nil {
		return nil, err
	}
	unattended := inv.Background || !p.rootWatched(req.GetRoot())
	var minSandbox string
	if p.bg != nil {
		minSandbox = combineSandboxFloor(minSandbox, p.bg.minSandboxFor(req.GetRoot()))
	}
	if inspector, ok := agents.(SandboxInspector); ok {
		minSandbox = combineSandboxFloor(minSandbox, inspector.FolderSandbox(req.GetRoot()))
	}
	ask := &agentAsk{id: "a" + nonce(), tag: tag, name: project.Name, since: time.Now(), background: unattended,
		req: AgentStart{Agent: req.GetAgent(), Profile: req.GetProfile(), Project: req.GetProject(), Root: req.GetRoot(), Prompt: prompt, Name: name,
			ParentSessionID: parentID, ExpectedBranch: expectedBranch, MinSandbox: minSandbox, NoYolo: req.GetNoYolo(), Background: unattended}}
	if err := p.admitAgentJob(ctx, ask, JobKindAgentStart); err != nil {
		return nil, err
	}
	if p.m.grant.get(p.id).AgentsAllowed {
		p.startApprovedAgent(ask)
		return &hostapi.StartAgentResponse{JobId: ask.id}, nil
	}
	if err := p.asks.offer(ask); err != nil {
		jobRegistryFor(p).abandon(ask.id)
		return nil, err
	}
	p.m.cfg.Log.Info("plugin asks to start an agent", "plugin", p.id, "agent", ask.req.Agent, "root", ask.req.Root)
	p.status(func() {})
	return &hostapi.StartAgentResponse{JobId: ask.id}, nil
}

func (h *host) MessagesStopAgent(ctx context.Context, req *hostapi.StopAgentRequest) (*hostapi.StopAgentResponse, error) {
	agents := h.p.m.cfg.Agents
	if agents == nil {
		return nil, hostErrorf(ErrUnavailable, "this node starts no agents for plugins")
	}
	if _, err := h.p.hostInvocation(ctx); err != nil {
		return nil, err
	}
	if err := agents.Stop(h.p.id, req.GetSessionId()); err != nil {
		return nil, err
	}
	return &hostapi.StopAgentResponse{}, nil
}

// rootWatched reports whether any live subscribed block instance of p watches
// root. Folder-scoped instances match local folders holding root; non-folder
// watched instances (global, project, session) count as watched.
func (p *plugin) rootWatched(root string) bool {
	var folders []string
	hasNonFolderWatched := false
	p.mu.Lock()
	for _, in := range p.inst {
		if in.subs <= 0 {
			continue
		}
		if n, f, ok := protocol.ParseFolderScope(in.scopeKey); ok {
			if sameGitNode(n, protocol.LocalScopeNode) {
				folders = append(folders, f)
			}
			continue
		}
		hasNonFolderWatched = true
	}
	p.mu.Unlock()
	if len(folders) > 0 {
		if localDirWithinAny(root, folders) {
			return true
		}
		if root != "" {
			want := cleanSlashPath(root)
			for _, f := range folders {
				if cleanSlashPath(f) == want {
					return true
				}
			}
		}
	}
	return hasNonFolderWatched
}

// showsLocalFolderHolding says root is a folder of this node's within a
// folder one of the plugin's shown blocks is of, both read through their
// symbolic links, so that a link inside a shown repository that points out
// of it does not pass.
func (p *plugin) showsLocalFolderHolding(root string) bool {
	var folders []string
	p.mu.Lock()
	for _, in := range p.inst {
		if in.subs <= 0 {
			continue
		}
		if n, f, ok := protocol.ParseFolderScope(in.scopeKey); ok && sameGitNode(n, protocol.LocalScopeNode) {
			folders = append(folders, f)
		}
	}
	p.mu.Unlock()
	return localDirWithinAny(root, folders)
}

// hasBackgroundLocalFolderHolding says root is an existing local directory
// within one of the plugin's persisted background folder scopes.
func (p *plugin) hasBackgroundLocalFolderHolding(root string) bool {
	if p.bg == nil {
		return false
	}
	return localDirWithinAny(root, p.bg.localFolders())
}

func localDirWithinAny(root string, folders []string) bool {
	if root == "" || len(folders) == 0 || !utf8.ValidString(root) || strings.ContainsRune(root, 0) || !filepath.IsAbs(root) {
		return false
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
		return false
	}
	for _, f := range folders {
		if rf, err := filepath.EvalSymlinks(f); err == nil && pathscope.Within(real, rf) {
			return true
		}
	}
	return false
}

// project is the project of the ID if it has the folder root.
func (m *Manager) project(id, root string) (ProjectRoots, bool) {
	if m.cfg.Projects == nil {
		return ProjectRoots{}, false
	}
	for _, pr := range m.cfg.Projects() {
		if pr.ID == id {
			if slices.Contains(pr.Roots, root) {
				return pr, true
			}
		}
	}
	return ProjectRoots{}, false
}

// Record approval before returning the job ID or acknowledging the user's answer.
func (p *plugin) startApprovedAgent(ask *agentAsk) {
	if jobRegistryFor(p).markRunning(ask.id) {
		go p.startAgent(ask)
	}
}

// startAgent starts what ask asks for, off the plugin's actor, and tells
// the plugin how it went.
func (p *plugin) startAgent(ask *agentAsk) {
	// Whatever was allowed, a plugin refused, disabled, blocked or removed
	// since it asked starts nothing.
	if state, _ := p.state(); (state != protocol.PluginReady && state != protocol.PluginRunning) || !p.hasGrant(hostapi.PermSessionsWrite) {
		p.tellAsk(ask, "", jobError("canceled", "the plugin may not run now"))
		return
	}
	select {
	case <-p.done:
		return
	case <-ask.ctx.Done():
		return
	default:
	}
	ctx, cancel := context.WithTimeout(ask.ctx, agentStartFor)
	defer cancel()
	sid, err := p.m.cfg.Agents.Start(ctx, p.id, ask.req)
	if err != nil {
		p.m.cfg.Log.Warn("plugin's agent did not start", "plugin", p.id, "err", err)
		p.tellAsk(ask, "", ClassifyHostError(err))
		return
	}
	if !p.tellAsk(ask, sid, nil) {
		// Rollback uses the child ID just returned by Start. A host that
		// fences guest Stop by installation can still reclaim the child
		// after its installation was disowned.
		if rollback, ok := p.m.cfg.Agents.(interface{ RollbackStart(string) error }); ok {
			err = rollback.RollbackStart(sid)
		} else {
			err = p.m.cfg.Agents.Stop(p.id, sid)
		}
		if err != nil {
			p.m.cfg.Log.Warn("stop canceled plugin child", "plugin", p.id, "session", sid, "err", err)
		}
		return
	}
	p.m.cfg.Log.Info("plugin started an agent", "plugin", p.id, "session", sid)
	if ask.background && !p.rootWatched(ask.req.Root) && p.m.ctx.Err() == nil {
		if notifier, ok := p.m.cfg.Agents.(SessionNotifier); ok {
			title := cmp.Or(ask.req.Name, p.id)
			notifier.NotifySession(sid, title, fmt.Sprintf("%s started a session in the background.", p.id))
		}
	}
}

// tellAsk tells the plugin its start's outcome: the session it started,
// or why none did.
func (p *plugin) tellAsk(ask *agentAsk, session string, hostErr *HostError) bool {
	id := ask.id
	return p.finishJob(id, &hostapi.AgentStartResult{SessionId: session}, hostErr)
}

// rememberAgentApproval serializes a durable "always" decision with deny and
// regrant in the same grant-store transaction. An already taken prompt may
// have been canceled while the actor was waiting for the store.
func (p *plugin) rememberAgentApproval(ask *agentAsk, update func(*grantEntry)) error {
	j, err := jobRegistryFor(p).GetJob(ask.ctx, ask.id)
	if err != nil {
		return err
	}
	accepted := false
	err = p.m.grant.update(p.id, func(e *grantEntry) {
		if ask.ctx.Err() == nil && p.fencedAuth(j.InstallID, j.AuthEpoch) {
			update(e)
			accepted = true
		}
	})
	if err == nil && !accepted {
		return context.Canceled
	}
	return err
}

// answerAgent is the user's answer to the plugin's ask of the ID.
func (p *plugin) answerAgent(id, op, value string) error {
	ask := p.asks.get()
	if ask == nil || ask.id != id {
		return errors.New("the plugin asks to start no such agent now")
	}
	if op == protocol.PluginAllowAgent && value != protocol.AgentOnce && value != protocol.AgentAlways {
		return fmt.Errorf("allow_agent takes %q or %q", protocol.AgentOnce, protocol.AgentAlways)
	}
	if p.asks.take(id) == nil {
		return errors.New("the ask was answered already")
	}
	defer p.status(func() {})
	if ask.kind == "ask" {
		if op != protocol.PluginAllowAgent {
			p.m.cfg.Log.Info("plugin's agent ask refused by the user", "plugin", p.id)
			p.tellAskFailed(ask, "refused", "the user refused the ask", 0)
			return nil
		}
		if value == protocol.AgentAlways {
			key := askKey(ask.q.Agent, ask.q.Profile)
			if err := p.rememberAgentApproval(ask, func(e *grantEntry) {
				if !slices.Contains(e.AsksAllowed, key) {
					e.AsksAllowed = append(e.AsksAllowed, key)
				}
			}); err != nil {
				p.tellAskFailed(ask, "failed", err.Error(), 0)
				return err
			}
		}
		if err := p.startAskJob(ask, true); err != nil {
			p.tellAskFailed(ask, "failed", err.Error(), 0)
		}
		return nil
	}
	if op != protocol.PluginAllowAgent {
		p.m.cfg.Log.Info("plugin's agent refused by the user", "plugin", p.id)
		p.tellAsk(ask, "", jobError("refused", "the user refused to start the agent"))
		return nil
	}
	if value == protocol.AgentAlways {
		if err := p.rememberAgentApproval(ask, func(e *grantEntry) { e.AgentsAllowed = true }); err != nil {
			p.tellAsk(ask, "", ClassifyHostError(err))
			return err
		}
	}
	p.startApprovedAgent(ask)
	return nil
}

// expireAsk refuses an ask the user left too long, as the actor ticks.
func (p *plugin) expireAsk(now time.Time) {
	ask := p.asks.get()
	if ask == nil || now.Sub(ask.since) < agentAskFor {
		return
	}
	if p.asks.take(ask.id) != nil {
		why := fmt.Sprintf("the user did not answer within %v", agentAskFor)
		if ask.kind == "ask" {
			p.tellAskFailed(ask, "refused", why, 0)
		} else {
			p.tellAsk(ask, "", jobError("timeout", why))
		}
		p.status(func() {})
	}
}

// askInfo is the ask as a front-end shows it.
func (a *agentAsk) info() *protocol.PluginAgentAsk {
	if a == nil {
		return nil
	}
	if a.kind == "ask" {
		promptSrc := a.title
		if promptSrc == "" {
			promptSrc = a.q.Prompt
		}
		prompt, _ := cut(promptSrc, maxAskPrompt)
		return &protocol.PluginAgentAsk{
			Id: a.id, Kind: a.kind, Agent: a.q.Agent, Profile: a.q.Profile,
			Project: a.name, Root: a.q.Root, Name: a.title,
			Prompt: protocol.Printable(prompt), Since: a.since.UnixMilli(),
		}
	}
	prompt, _ := cut(a.req.Prompt, maxAskPrompt)
	return &protocol.PluginAgentAsk{Id: a.id, Agent: a.req.Agent, Profile: a.req.Profile, Project: a.name,
		Root: a.req.Root, Name: a.req.Name, Prompt: protocol.Printable(prompt), Since: a.since.UnixMilli()}
}
