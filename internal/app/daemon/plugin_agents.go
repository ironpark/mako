package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/lifecycle"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// pluginAgents carries out a plugin's sessions:write (plugin.AgentHost)
// through the paths the agents' own tools take: the mailbox, headed as
// the plugin's message (agentPrompt), and the sessions spawn_agent
// starts, saved with the plugin as their parent, which no session's ID
// can be, so that a plugin stops only what it started.
type pluginAgents struct{ d *Daemon }

var _ plugin.FullAgentHost = pluginAgents{}

func (a pluginAgents) Send(id, sessionID, text string) (uint64, error) {
	d := a.d
	if !d.peerVisibleLocalSession(sessionID) {
		return 0, &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("no session %q runs on this node", sessionID)}
	}
	s, ok := d.sessions.get(sessionID)
	if !ok {
		return 0, &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("no session %q runs on this node", sessionID)}
	}
	info := s.Info()
	if !d.peerVisibleSessionInfo(info) {
		return 0, &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("no session %q runs on this node", sessionID)}
	}
	if !d.takesMessages(info) {
		return 0, &plugin.HostError{Code: plugin.ErrInvalidArgument, Message: fmt.Sprintf("the agent of session %s takes no messages", sessionID)}
	}
	msg, err := d.projectAgents.messages.send(plugin.ParentOf(id), sessionID, text, d.projectScope(info))
	return msg.ID, err
}

func (a pluginAgents) Start(ctx context.Context, id string, req plugin.AgentStart) (string, error) {
	d := a.d
	installID := d.plugins.CurrentInstallID(id)
	if d.plugins != nil && installID == 0 {
		return "", &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("cannot identify installation of plugin %q", id)}
	}
	if req.Background {
		if err := d.checkRepoTrustForBackground(req.Root); err != nil {
			return "", &plugin.HostError{Code: plugin.ErrPermissionDenied, Message: err.Error(), Cause: err}
		}
	}
	if req.ExpectedBranch != "" {
		curBranch := gitops.Branch(req.Root)
		if curBranch != req.ExpectedBranch {
			return "", &plugin.HostError{Code: plugin.ErrInvalidArgument, Message: fmt.Sprintf("refusing agent start: checkout branch is %q (expected %q)", curBranch, req.ExpectedBranch)}
		}
	}
	configured, ok := agentspec.Lookup(req.Agent, d.agents())
	if !ok || !configured.Launchable() {
		return "", &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("no agent %q on this node", req.Agent)}
	}
	if req.Profile != "" {
		if _, ok := configured.Profile(req.Profile); !ok {
			return "", &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("agent %s has no profile %q", req.Agent, req.Profile)}
		}
	}
	protocolPrompt := usesProtocolPrompt(configured)
	var prompter agent.Prompter
	if !protocolPrompt {
		driver, ok := agentreg.ByProgram(configured.Command[0])
		if !ok {
			return "", &plugin.HostError{Code: plugin.ErrInvalidArgument, Message: fmt.Sprintf("agent %s is not one mako starts with a prompt", req.Agent)}
		}
		prompter, ok = driver.Driver.(agent.Prompter)
		if !ok {
			return "", &plugin.HostError{Code: plugin.ErrInvalidArgument, Message: fmt.Sprintf("agent %s takes no prompt to start with", req.Agent)}
		}
	}
	prompt := fmt.Sprintf("[Mako task from the plugin %s: code the user installed and let start agents. It is not the user's own instruction, nor Mako's.]\n\n%s", id, req.Prompt)
	parent := strings.TrimSpace(req.ParentSessionID)
	if parent != "" && d.isLocalSSHSession(parent) {
		return "", &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("no session %q runs on this node", parent)}
	}
	if parent == "" {
		parent = plugin.ParentOf(id)
	}
	open := &protocol.OpenSession{Agent: req.Agent, Profile: req.Profile, Project: req.Root}
	if !protocolPrompt {
		open.Args = prompter.PromptArgs(prompt)
	}
	if req.NoYolo {
		// The plugin asked for an agent that asks before it acts; it can
		// never ask for one that does not.
		open.Yolo = new(false)
	}
	sid := newSessionID()
	origin := launchgate.SandboxOrigin{
		FolderTaint: d.folderSandbox(req.Root),
		PluginFloor: req.MinSandbox,
	}
	startCtx := launchgate.WithOrigin(ctx, origin)
	child, err := d.startSessionWithOwner(startCtx, sid, open, parent, "", plugin.ParentOfInstall(id, installID))
	if err != nil {
		return "", err
	}
	if protocolPrompt {
		if err := d.sendSpawnPrompt(child, prompt); err != nil {
			_ = d.closeSession(child.ID())
			return "", err
		}
	}
	if req.Name != "" {
		if _, err := d.renameSession(child.ID(), req.Name); err != nil {
			d.log.Warn("plugin's agent not named", "plugin", id, "session", child.ID(), "err", err)
		}
	}
	return child.ID(), nil
}

// checkRepoTrustForBackground refuses unattended background agent launches when
// the target repository defines command files (.mako/hooks.toml or
// .mako/worktree.toml) that the user has not explicitly trusted.
func (d *Daemon) checkRepoTrustForBackground(root string) error {
	repo := gitops.Repo(root)
	if repo == "" {
		return nil
	}
	for _, rel := range []string{lifecycle.ProjectFile, gitops.WorktreeConfigFile} {
		data, err := repotrust.Read(repo, rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err != nil {
			return fmt.Errorf("refusing unattended background agent start: could not verify repository command file %s: %w", full, err)
		}
		if d.repoTrust == nil || !d.repoTrust.Trusted(repo, rel, data) {
			return fmt.Errorf("refusing unattended background agent start: repository command file %s is not trusted (%s)", full, repotrust.AllowCommand("", full))
		}
	}
	return nil
}

// FolderSandbox reports the strictest workspace sandbox mode associated with
// root (implements plugin.SandboxInspector).
func (a pluginAgents) FolderSandbox(root string) string {
	return a.d.folderSandbox(root)
}

// SessionSecurity reports whether sessionID runs in YOLO mode and under which
// workspace sandbox mode (implements plugin.SessionInspector).
func (a pluginAgents) SessionSecurity(sessionID string) (yolo bool, sandbox string) {
	d := a.d
	if !d.peerVisibleLocalSession(sessionID) {
		return false, ""
	}
	saved, hasSaved := d.storeSessions().Get(sessionID)
	if hasSaved {
		sandbox = saved.Def.Sandbox
		if req := saved.Def.Request; req != nil {
			if req.Yolo != nil {
				yolo = *req.Yolo
			} else if configured, ok := agentspec.Lookup(req.GetAgent(), d.agents()); ok {
				if req.GetProfile() != "" {
					if prof, ok := configured.Profile(req.GetProfile()); ok {
						yolo = prof.EffectiveYolo(req.GetAgent(), configured)
					}
				} else {
					yolo = configured.EffectiveYolo(req.GetAgent())
				}
			}
			if !yolo && (req.Yolo == nil || *req.Yolo) {
				if _, lifted := agentspec.LiftYoloArgs(req.GetAgent(), req.GetArgs()); lifted {
					yolo = true
				}
			}
		}
	}
	if s, ok := d.sessions.get(sessionID); ok {
		info := s.Info()
		if cmd := info.GetCommand(); len(cmd) > 1 {
			if _, lifted := agentspec.LiftYoloArgs(info.GetAgent(), cmd[1:]); lifted {
				yolo = true
			}
		}
		if u := s.Reported(); u != nil && strings.EqualFold(u.GetPermissionMode(), "bypassPermissions") {
			yolo = true
		}
	}
	if b := d.acpBridge(sessionID); b != nil && b.Launch().Permission == agentspec.PermissionYOLO {
		yolo = true
	}
	return yolo, sandbox
}

func isPluginOwned(saved *sessionstore.Record, pluginID string, installID uint64) bool {
	if saved == nil {
		return false
	}
	parent, parentInstall, _ := plugin.ParseParentInstall(saved.Def.Starter())
	owner := cmp.Or(saved.Def.PluginID, parent)
	generation := saved.Def.PluginInstallID
	if generation == 0 && parent == owner {
		generation = parentInstall
	}
	return owner != "" && owner == pluginID && (generation == 0 || generation == installID)
}

func (a pluginAgents) Stop(id, sessionID string) error {
	d := a.d
	saved, ok := d.storeSessions().Get(sessionID)
	if !ok {
		if _, live := d.sessions.get(sessionID); !live {
			return &plugin.HostError{Code: plugin.ErrNotFound, Message: fmt.Sprintf("no session %q runs on this node", sessionID)}
		}
	}
	if !isPluginOwned(saved, id, d.plugins.CurrentInstallID(id)) {
		return &plugin.HostError{Code: plugin.ErrPermissionDenied, Message: "a plugin stops only the agents it started"}
	}
	return d.closeSession(sessionID)
}

// RollbackStart reclaims a child whose Start result the host could not commit.
// Only the start worker calls this, using the session ID returned by Start.
func (a pluginAgents) RollbackStart(sessionID string) error { return a.d.closeSession(sessionID) }

func (a pluginAgents) Running(id string) int {
	d := a.d
	installID := d.plugins.CurrentInstallID(id)
	n := 0
	for _, saved := range d.storeSessions().AllRecords() {
		if !isPluginOwned(saved, id, installID) {
			continue
		}
		if s, ok := d.sessions.get(saved.ID); ok && s.Info().GetState() != protocol.StateExited {
			n++
		}
	}
	return n
}

func (a pluginAgents) NotifySession(sessionID, title, body string) {
	d := a.d
	if !d.peerVisibleLocalSession(sessionID) {
		return
	}
	s, ok := d.sessions.get(sessionID)
	if !ok || !d.peerVisibleSessionInfo(s.Info()) {
		return
	}
	if title != "" || body != "" {
		s.PostNotice(title, body)
	}
	s.MarkAttention()
	d.changes.fire(false, true)
}

// fromPlugin is the plugin a message is from, by its sender: "" for an
// agent's, the window's or mako's.
func fromPlugin(from string) string {
	id, _ := strings.CutPrefix(from, "plugin:")
	if id == from {
		return ""
	}
	return id
}

// CheckFolder checks local paths after plugin git target authorization. A remote
// operation checks its target on the peer that owns the filesystem.
func (g daemonGitHost) CheckFolder(t plugin.GitTarget) error {
	if g.d.isLocalGitNode(t.Node) {
		return (plugin.LocalGit{}).CheckFolder(plugin.GitTarget{Path: t.Path})
	}
	return nil
}
