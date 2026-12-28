package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	metaPromptGitTimeout   = 15 * time.Second
	metaPromptGitLogCap    = 2 << 20
	metaPromptTurnMaxRunes = 4000
)

// errSpawnBeforeSession refuses the agents of a new session's first prompt:
// with no parent, the session told to wait for them would never hear of them.
var errSpawnBeforeSession = errors.New("mako.spawn needs an open session, for the agents to report to: call this meta prompt in a session's chat, or give it mode: workflow")

var metaPromptGitStatusCap = 2 << 20

var (
	_ metaprompt.Host         = (*daemonMetaPromptHost)(nil)
	_ metaprompt.UseHostAware = (*daemonMetaPromptHost)(nil)
)

type daemonMetaPromptHost struct {
	d         *Daemon
	sessionID string
	// sessionless is true ONLY when req.SessionId == "". An invalid, exited,
	// or probing non-empty sessionID is NEVER promoted to sessionless.
	sessionless bool
	// firstPrompt is whether the output will be a new session's first
	// prompt, unless mode, the meta prompt's, is workflow.
	firstPrompt bool
	mode        metaprompt.Mode
	// ref is the process-generation ExecRef captured at host creation time
	// when sessionID != "". Its immutable Origin supplies the sandbox floor
	// for Spawn/Ask/Agents, eliminating parent-record TOCTOU (#187-3).
	ref        sessionstore.ExecRef
	refErr     error
	nodeID     string
	remoteNode string
	defAgent   string
	defProfile string
	defProject string
	workDir    string
	repoRoot   string
	builtins   map[string]string
	stream     *transport.Stream
	envID      string

	mu      sync.Mutex
	spawned []*protocol.SessionInfo

	sendMu sync.Mutex
	done   bool
}

func (d *Daemon) newMetaPromptHost(req *protocol.RunMetaPrompt, projectDir, repoRoot string, stream *transport.Stream, envID string) *daemonMetaPromptHost {
	builtins := maps.Clone(req.GetBuiltins())
	if builtins == nil {
		builtins = map[string]string{}
	}
	sessionID := strings.TrimSpace(req.GetSessionId())
	nodeID := strings.TrimSpace(req.GetNodeId())
	defAgent := builtins["agent"]
	defProfile := builtins["profile"]
	defProject := builtins["project"]

	if sessionID != "" {
		if info := d.metaPromptSessionInfo(sessionID); info != nil {
			nodeID = cmp.Or(nodeID, info.GetNodeId())
			defAgent = cmp.Or(info.GetAgent(), defAgent)
			defProfile = cmp.Or(info.GetProfile(), defProfile)
			defProject = cmp.Or(info.GetProject(), defProject)
		}
	}
	if nodeID == "" {
		nodeID = d.Self().GetId()
	}
	remoteNode := ""
	if !d.local(nodeID) {
		remoteNode = nodeID
	}
	workDir := cmp.Or(strings.TrimSpace(projectDir), strings.TrimSpace(defProject))
	if workDir != "" {
		if abs, err := filepath.Abs(workDir); err == nil {
			workDir = abs
		}
	}
	sessionless := sessionID == ""
	if sessionless && workDir != "" {
		// A caller with no session yet leaves out what only the folder says.
		_, hasBranch := builtins["branch"]
		_, hasRepo := builtins["repo"]
		if !hasBranch || !hasRepo {
			// Read anew: the user may have switched branches just now.
			branch, _, _, remote := gitops.Head(workDir)
			if !hasBranch {
				builtins["branch"] = branch
			}
			if !hasRepo {
				builtins["repo"] = remote
			}
		}
	}
	var (
		ref    sessionstore.ExecRef
		refErr error
	)
	if !sessionless {
		ref, refErr = d.storeSessions().LiveExecRef(sessionID)
	}
	return &daemonMetaPromptHost{
		d:           d,
		sessionID:   sessionID,
		sessionless: sessionless,
		firstPrompt: req.GetFirstPrompt(),
		ref:         ref,
		refErr:      refErr,
		nodeID:      nodeID,
		remoteNode:  remoteNode,
		defAgent:    defAgent,
		defProfile:  defProfile,
		defProject:  cmp.Or(defProject, workDir),
		workDir:     workDir,
		repoRoot:    repoRoot,
		builtins:    builtins,
		stream:      stream,
		envID:       envID,
	}
}

// actsFor validates that this host is authorized to execute operations on
// behalf of its session (Invariants I7, I8). Explicit sessionless hosts
// (sessionID == "") are permitted without an ExecRef; any host constructed for
// a non-empty sessionID must hold an active ScopeLive ExecRef.
func (h *daemonMetaPromptHost) actsFor() error {
	if h.sessionless && h.sessionID == "" {
		return nil
	}
	if h.sessionID == "" {
		return sessionstore.ErrExecInvalid
	}
	if h.refErr != nil {
		return fmt.Errorf("session %q is not active: %w", h.sessionID, h.refErr)
	}
	if err := h.ref.Check(sessionstore.ScopeLive); err != nil {
		return fmt.Errorf("session %q is no longer active: %w", h.sessionID, err)
	}
	return nil
}

// sandboxFloor returns the immutable sandbox floor bound to this host's *Exec
// Origin (closing #187-3 TOCTOU). Unbacked non-empty sessions fail closed.
func (h *daemonMetaPromptHost) sandboxFloor() string {
	if h.sessionless && h.sessionID == "" {
		return ""
	}
	if h.ref.IsZero() {
		return agentspec.SandboxWorkspace
	}
	return h.ref.Origin().SandboxFloor
}

// execContext binds parent to h.ref.Context so EndExec cancels in-flight
// Spawn, Ask, and Agents operations immediately.
func (h *daemonMetaPromptHost) execContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if h.sessionless && h.sessionID == "" {
		return parent, func() {}
	}
	return h.ref.Context(parent)
}

func (h *daemonMetaPromptHost) catalogLimit() catalogLimit {
	if h.sessionless && h.sessionID == "" {
		return catalogLimit{}
	}
	return h.d.catalogLimitForRef(h.ref)
}

func (d *Daemon) metaPromptSessionModel(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	if d.sessions != nil {
		if s, ok := d.sessions.get(sessionID); ok {
			if u := s.Reported(); u != nil && u.GetModel() != "" {
				return u.GetModel()
			}
		}
	}
	if saved, ok := d.savedRecord(sessionID); ok && saved.Def.Request != nil {
		return saved.Def.Request.GetModel()
	}
	return ""
}

func (d *Daemon) metaPromptSessionInfo(sessionID string) *protocol.SessionInfo {
	if sessionID == "" {
		return nil
	}
	if d.sessions != nil {
		if s, ok := d.sessions.get(sessionID); ok {
			return d.withHead(s.Info())
		}
	}
	if info, ok := d.storeSessions().Info(sessionID, nil); ok && info != nil {
		return d.withHead(info)
	}
	return nil
}

func (h *daemonMetaPromptHost) recordSpawned(info *protocol.SessionInfo) {
	if info == nil {
		return
	}
	h.mu.Lock()
	h.spawned = append(h.spawned, info)
	h.mu.Unlock()
}

func (h *daemonMetaPromptHost) spawnedSessions() []*protocol.SessionInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.spawned)
}

func (h *daemonMetaPromptHost) finishStream() {
	h.sendMu.Lock()
	h.done = true
	h.sendMu.Unlock()
}

func (h *daemonMetaPromptHost) targetAgentInfos() []*protocol.AgentInfo {
	if h.remoteNode == "" {
		return h.d.Self().GetAgents()
	}
	for _, n := range h.d.nodes() {
		if n.GetId() == h.nodeID {
			return n.GetAgents()
		}
	}
	return nil
}

func (h *daemonMetaPromptHost) Agents(ctx context.Context, agentName string, refresh bool) (metaprompt.AgentCatalog, error) {
	// A catalog that asks its agent runs it (an ACP probe makes a session
	// of it), here or on another node, outside the sandbox of a sandboxed
	// caller: one is given the catalogs only as cached here, and none of
	// another node's, which a request cannot keep from running its agents.
	if err := h.actsFor(); err != nil {
		return metaprompt.AgentCatalog{}, err
	}
	limit := h.catalogLimit()
	mode := limit.mode(agent.CatalogModeOf(refresh))
	opCtx, cancel := h.execContext(ctx)
	defer cancel()
	infos := h.targetAgentInfos()
	configured := h.d.agents()

	out := metaprompt.AgentCatalog{NodeID: h.nodeID}
	for _, ai := range infos {
		if err := opCtx.Err(); err != nil {
			return metaprompt.AgentCatalog{}, err
		}
		name := ai.GetName()
		if agentName != "" && name != agentName {
			continue
		}
		ae := metaprompt.AgentEntry{
			Name:            name,
			Yolo:            ai.GetYolo(),
			AllowAgent:      ai.AllowAgent == nil || ai.GetAllowAgent(),
			AllowMetaPrompt: ai.AllowMetaPrompt == nil || ai.GetAllowMetaPrompt(),
		}
		if h.remoteNode == "" {
			if a, ok := agentspec.Lookup(name, configured); ok {
				if len(a.Command) > 0 {
					ae.Command = a.Command[0]
				}
				if a.IsACP() {
					ae.SupportsYolo = true
					ae.SupportsModel = true
					ae.SupportsEffort = true
					ae.SupportsOneShot = true
					ae.SupportsSpawn = true
				}
			}
		}
		if lc, ok := agentreg.As[agent.LaunchConfigurer](name); ok && lc.LaunchCapabilities().Yolo {
			ae.SupportsYolo = true
		}
		if mf, ok := agentreg.As[agent.ModelFlag](name); ok && mf.ModelArgs("x") != nil {
			ae.SupportsModel = true
		}
		if ef, ok := agentreg.As[agent.EffortFlag](name); ok && ef.EffortArgs("high") != nil {
			ae.SupportsEffort = true
		}
		if _, ok := agentreg.As[agent.OneShot](name); ok {
			ae.SupportsOneShot = true
		}
		if _, ok := agentreg.As[agent.Prompter](name); ok {
			ae.SupportsSpawn = true
		}

		if details := ai.GetProfileDetails(); len(details) > 0 {
			for _, p := range details {
				allowAgent := p.AllowAgent == nil || p.GetAllowAgent()
				allowMetaPrompt := p.AllowMetaPrompt == nil || p.GetAllowMetaPrompt()
				ae.Profiles = append(ae.Profiles, metaprompt.ProfileEntry{
					Name:            p.GetName(),
					Description:     p.GetDescription(),
					Model:           p.GetModel(),
					Effort:          p.GetEffort(),
					Yolo:            p.GetYolo(),
					Spawnable:       p.GetSpawnable(),
					AllowAgent:      allowAgent,
					AllowMetaPrompt: allowMetaPrompt,
				})
			}
		} else {
			for _, pName := range ai.GetProfiles() {
				ae.Profiles = append(ae.Profiles, metaprompt.ProfileEntry{
					Name:            pName,
					AllowAgent:      true,
					AllowMetaPrompt: true,
				})
			}
		}

		var models []*protocol.AgentModel
		if h.remoteNode == "" {
			if res, err := h.d.agentModels(opCtx, &protocol.ListAgentModels{Agent: name}, mode); err == nil {
				models = res.GetModels()
			} else if opCtx.Err() != nil {
				return metaprompt.AgentCatalog{}, opCtx.Err()
			}
		} else if !limit.cacheOnly {
			if res, err := forward[*protocol.AgentModels](opCtx, h.d, protocol.TypeListAgentModels, &protocol.ListAgentModels{
				NodeId:  h.remoteNode,
				Agent:   name,
				Refresh: refresh,
			}); err == nil {
				models = res.GetModels()
			} else if opCtx.Err() != nil {
				return metaprompt.AgentCatalog{}, opCtx.Err()
			}
		}
		for _, m := range models {
			ae.Models = append(ae.Models, metaprompt.ModelEntry{
				ID:      m.GetId(),
				Name:    m.GetName(),
				Efforts: slices.Clone(m.GetEfforts()),
			})
		}
		out.Agents = append(out.Agents, ae)
	}
	return out, nil
}

func (h *daemonMetaPromptHost) checkMetaPromptProfileAllowed(agentName, profile string) error {
	for _, ai := range h.targetAgentInfos() {
		if ai.GetName() != agentName {
			continue
		}
		if profile == "" {
			if ai.AllowMetaPrompt != nil && !ai.GetAllowMetaPrompt() {
				return errors.New("agent " + agentName + " default configuration is not enabled for meta prompts")
			}
			return nil
		}
		for _, p := range ai.GetProfileDetails() {
			if p.GetName() == profile && p.AllowMetaPrompt != nil && !p.GetAllowMetaPrompt() {
				return errors.New("profile " + agentspec.Target(agentName, profile) + " is not enabled for meta prompts")
			}
		}
	}
	return nil
}

func (h *daemonMetaPromptHost) Spawn(ctx context.Context, req metaprompt.SpawnRequest) (metaprompt.SpawnResult, error) {
	if err := h.d.denyPeerSSHTarget(ctx, h.nodeID, h.sessionID); err != nil {
		return metaprompt.SpawnResult{}, err
	}
	if err := h.actsFor(); err != nil {
		return metaprompt.SpawnResult{}, err
	}
	opCtx, cancel := h.execContext(ctx)
	defer cancel()
	floor := h.sandboxFloor()
	agentName, profile := metaprompt.SplitTarget(req.Target, req.Agent, req.Profile)
	if agentName == "" {
		agentName = h.defAgent
		if profile == "" {
			profile = h.defProfile
		}
	}
	if agentName == "" {
		return metaprompt.SpawnResult{}, errors.New("spawn requires an agent")
	}
	if h.remoteNode != "" {
		if floor != "" {
			return metaprompt.SpawnResult{}, errSandboxRemote
		}
		if err := h.d.refuseRemoteFromSandbox(h.sessionID); err != nil {
			return metaprompt.SpawnResult{}, err
		}
	}
	if err := h.checkMetaPromptProfileAllowed(agentName, profile); err != nil {
		return metaprompt.SpawnResult{}, err
	}
	if h.firstPrompt && h.mode != metaprompt.ModeWorkflow {
		return metaprompt.SpawnResult{}, errSpawnBeforeSession
	}
	project := cmp.Or(strings.TrimSpace(req.Project), h.defProject)
	openReq := &protocol.OpenSession{
		NodeId:          h.remoteNode,
		Agent:           agentName,
		Profile:         profile,
		Model:           strings.TrimSpace(req.Model),
		Effort:          strings.TrimSpace(req.Effort),
		Yolo:            req.Yolo,
		Name:            strings.TrimSpace(req.Name),
		Project:         project,
		Prompt:          req.Prompt,
		ParentSessionId: h.sessionID,
		Cols:            120,
		Rows:            36,
	}

	var (
		info *protocol.SessionInfo
		err  error
	)
	spawnCtx := launchgate.WithOrigin(withSandboxFloor(opCtx, floor), launchgate.SandboxOrigin{Parent: h.ref, ParentFloor: floor})
	switch {
	case h.remoteNode == "":
		var s *session.Session
		s, err = h.d.openSession(spawnCtx, openReq)
		if err == nil {
			info = h.d.withHead(s.Info())
		}
	case h.d.isDirectSSH(h.remoteNode):
		var s *session.Session
		s, err = h.d.openDirectSSHSession(spawnCtx, openReq)
		if errors.Is(err, errSSHDirectModeEnded) {
			if floor != "" {
				err = errSandboxRemote
			} else if err = h.d.refuseRemoteFromSandbox(h.sessionID); err == nil {
				info, err = forward[*protocol.SessionInfo](opCtx, h.d, protocol.TypeOpenSession, openReq)
			}
		} else if err == nil {
			info = h.d.withHead(s.Info())
		}
	default:
		info, err = forward[*protocol.SessionInfo](opCtx, h.d, protocol.TypeOpenSession, openReq)
	}
	if err != nil {
		return metaprompt.SpawnResult{}, err
	}
	h.recordSpawned(info)
	return metaprompt.SpawnResult{
		SessionID: info.GetId(),
		Agent:     info.GetAgent(),
		Profile:   info.GetProfile(),
		Name:      info.GetName(),
		Project:   info.GetProject(),
	}, nil
}

func (h *daemonMetaPromptHost) Ask(ctx context.Context, req metaprompt.AskRequest) (metaprompt.AskResult, error) {
	if err := h.d.denyPeerSSHTarget(ctx, h.nodeID, h.sessionID); err != nil {
		return metaprompt.AskResult{}, err
	}
	if err := h.actsFor(); err != nil {
		return metaprompt.AskResult{}, err
	}
	opCtx, cancel := h.execContext(ctx)
	defer cancel()
	floor := h.sandboxFloor()
	agentName, profile := metaprompt.SplitTarget(req.Target, req.Agent, req.Profile)
	if req.Target == "" && req.Agent == "" {
		agentName = h.defAgent
		if profile == "" {
			profile = h.defProfile
		}
	}
	if agentName == "" {
		return metaprompt.AskResult{}, errors.New("ask requires an agent")
	}
	if err := h.checkMetaPromptProfileAllowed(agentName, profile); err != nil {
		return metaprompt.AskResult{}, err
	}
	schemaJSON, err := metaprompt.SchemaJSON(req.Schema)
	if err != nil {
		return metaprompt.AskResult{}, err
	}
	format := strings.TrimSpace(req.Format)
	if format == "" && schemaJSON != "" {
		format = "json"
	}
	project := cmp.Or(strings.TrimSpace(req.Project), h.defProject)
	askReq := &protocol.RunAgentPrompt{
		NodeId:          h.remoteNode,
		Agent:           agentName,
		Profile:         profile,
		Model:           strings.TrimSpace(req.Model),
		Effort:          strings.TrimSpace(req.Effort),
		Yolo:            req.Yolo,
		Project:         project,
		Prompt:          req.Prompt,
		Format:          format,
		JsonSchema:      schemaJSON,
		ParentSessionId: h.sessionID,
	}

	var res *protocol.AgentPromptResult
	if h.remoteNode == "" {
		res, err = h.d.runAgentPromptWith(opCtx, askReq, oneShotOptions{parentRef: h.ref, minSandbox: floor})
	} else if floor != "" {
		err = errSandboxRemote
	} else if err = h.d.refuseRemoteFromSandbox(h.sessionID); err == nil {
		res, err = forward[*protocol.AgentPromptResult](opCtx, h.d, protocol.TypeRunAgentPrompt, askReq)
	}
	if err != nil {
		return metaprompt.AskResult{}, err
	}
	return metaprompt.AskResult{Output: res.GetOutput(), Format: res.GetFormat()}, nil
}

func (h *daemonMetaPromptHost) Decide(ctx context.Context, rawJSON []byte) ([]byte, error) {
	return h.d.decisionStore().Evaluate(ctx, rawJSON, h.d.decisionConfig())
}

// --- Read-only Git host methods ---

func runGitReadOnly(ctx context.Context, dir string, maxOut int, args ...string) ([]byte, string, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, "", false, errors.New("git requires a project directory")
	}
	runCtx, cancel := context.WithTimeout(ctx, metaPromptGitTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	stdout := &limitedBuffer{limit: maxOut}
	stderr := &limitedBuffer{limit: 16 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := safeexec.Run(cmd)
	if err != nil {
		if runCtx.Err() != nil {
			return nil, stderr.buf.String(), stdout.truncated, runCtx.Err()
		}
		return stdout.buf.Bytes(), strings.TrimSpace(stderr.buf.String()), stdout.truncated, err
	}
	return stdout.buf.Bytes(), strings.TrimSpace(stderr.buf.String()), stdout.truncated, nil
}

func validateHostGitRef(op, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("%s: base %q must not start with \"-\"", op, ref)
	}
	for _, r := range ref {
		if r == 0 || r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%s: base contains invalid control character", op)
		}
	}
	return ref, nil
}

func validateHostGitPath(op, p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("%s: path must not be empty", op)
	}
	if strings.IndexByte(p, 0) >= 0 {
		return fmt.Errorf("%s: path contains NUL byte", op)
	}
	if strings.HasPrefix(p, "-") || strings.HasPrefix(strings.TrimSpace(p), "-") {
		return fmt.Errorf("%s: path %q must not start with \"-\"", op, p)
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return fmt.Errorf("%s: path %q must be relative to project root", op, p)
	}
	if slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return fmt.Errorf("%s: path %q must not traverse parent directories", op, p)
	}
	clean := filepath.Clean(filepath.FromSlash(p))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s: path %q must not traverse parent directories", op, p)
	}
	return nil
}

func parseGitPorcelainBranch(header string) string {
	h := strings.TrimPrefix(header, "## ")
	if strings.HasPrefix(h, "HEAD (no branch)") {
		return ""
	}
	for _, prefix := range []string{"No commits yet on ", "Initial commit on "} {
		if after, ok := strings.CutPrefix(h, prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	if before, _, ok := strings.Cut(h, "..."); ok {
		return strings.TrimSpace(before)
	}
	return strings.TrimSpace(h)
}

func (h *daemonMetaPromptHost) GitStatus(ctx context.Context) (metaprompt.GitStatus, error) {
	if h.workDir == "" {
		return metaprompt.GitStatus{}, errors.New("mako.git.status requires a project directory")
	}
	out, stderr, truncated, err := runGitReadOnly(ctx, h.workDir, metaPromptGitStatusCap, "status", "--porcelain=v1", "--branch", "-z")
	if err != nil {
		if stderr != "" {
			return metaprompt.GitStatus{}, fmt.Errorf("mako.git.status: %s", stderr)
		}
		return metaprompt.GitStatus{}, fmt.Errorf("mako.git.status: %w", err)
	}
	if truncated {
		return metaprompt.GitStatus{}, fmt.Errorf("mako.git.status: output exceeded %d byte limit", metaPromptGitStatusCap)
	}

	var branch string
	files := []metaprompt.GitFileStatus{}
	records := bytes.Split(out, []byte{0})
	for i := 0; i < len(records); i++ {
		rec := string(records[i])
		if rec == "" {
			continue
		}
		if i == 0 && strings.HasPrefix(rec, "## ") {
			branch = parseGitPorcelainBranch(rec)
			continue
		}
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		x, y := rec[0], rec[1]
		p := rec[3:]
		files = append(files, metaprompt.GitFileStatus{
			Path:     p,
			Index:    strings.TrimSpace(string(x)),
			Worktree: strings.TrimSpace(string(y)),
		})
		// In porcelain -z format, rename/copy entries are followed by the
		// NUL-terminated original path.
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
		}
	}

	head := ""
	if hOut, _, _, hErr := runGitReadOnly(ctx, h.workDir, 128, "rev-parse", "--short", "HEAD"); hErr == nil {
		head = strings.TrimSpace(string(hOut))
	}

	return metaprompt.GitStatus{
		Branch: branch,
		Head:   head,
		Clean:  len(files) == 0,
		Files:  files,
	}, nil
}

func (h *daemonMetaPromptHost) GitDiff(ctx context.Context, req metaprompt.GitDiffRequest) (string, error) {
	if h.workDir == "" {
		return "", errors.New("mako.git.diff requires a project directory")
	}
	base, err := validateHostGitRef("mako.git.diff", req.Base)
	if err != nil {
		return "", err
	}
	for _, p := range req.Paths {
		if err := validateHostGitPath("mako.git.diff", p); err != nil {
			return "", err
		}
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = metaprompt.DefaultGitDiffMaxBytes
	} else if maxBytes > metaprompt.MaxFSReadBytes {
		maxBytes = metaprompt.MaxFSReadBytes
	}

	args := []string{"diff", "--no-ext-diff", "--no-color"}
	if req.Staged {
		args = append(args, "--cached")
	}
	if base != "" {
		args = append(args, "--end-of-options", base)
	}
	if len(req.Paths) > 0 {
		args = append(args, "--")
		args = append(args, req.Paths...)
	}

	out, stderr, truncated, err := runGitReadOnly(ctx, h.workDir, maxBytes, args...)
	if err != nil {
		if stderr != "" {
			return "", fmt.Errorf("mako.git.diff: %s", stderr)
		}
		return "", fmt.Errorf("mako.git.diff: %w", err)
	}
	if truncated {
		return string(out) + "\n... [diff truncated]", nil
	}
	return string(out), nil
}

func (h *daemonMetaPromptHost) GitLog(ctx context.Context, req metaprompt.GitLogRequest) ([]metaprompt.GitCommit, error) {
	if h.workDir == "" {
		return nil, errors.New("mako.git.log requires a project directory")
	}
	base, err := validateHostGitRef("mako.git.log", req.Base)
	if err != nil {
		return nil, err
	}
	if req.Path != "" {
		if err := validateHostGitPath("mako.git.log", req.Path); err != nil {
			return nil, err
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = metaprompt.DefaultGitLogLimit
	} else if limit > metaprompt.MaxGitLogLimit {
		limit = metaprompt.MaxGitLogLimit
	}

	args := []string{
		"log",
		"--no-color",
		fmt.Sprintf("-n%d", limit),
		"--format=%H%x00%h%x00%an%x00%aI%x00%s%x1e",
	}
	if base != "" {
		args = append(args, "--end-of-options", base)
	}
	if req.Path != "" {
		args = append(args, "--", req.Path)
	}

	out, stderr, truncated, err := runGitReadOnly(ctx, h.workDir, metaPromptGitLogCap, args...)
	if err != nil {
		if base == "" && strings.Contains(stderr, "does not have any commits yet") {
			return []metaprompt.GitCommit{}, nil
		}
		if stderr != "" {
			return nil, fmt.Errorf("mako.git.log: %s", stderr)
		}
		return nil, fmt.Errorf("mako.git.log: %w", err)
	}
	if truncated {
		if idx := bytes.LastIndexByte(out, 0x1e); idx >= 0 {
			out = out[:idx+1]
		} else {
			out = nil
		}
	}

	commits := []metaprompt.GitCommit{}
	for rec := range bytes.SplitSeq(out, []byte{0x1e}) {
		rec = bytes.TrimLeft(rec, "\r\n")
		if len(rec) == 0 {
			continue
		}
		parts := bytes.Split(rec, []byte{0})
		if len(parts) < 5 {
			continue
		}
		commits = append(commits, metaprompt.GitCommit{
			Hash:      string(parts[0]),
			ShortHash: string(parts[1]),
			Author:    string(parts[2]),
			Date:      string(parts[3]),
			Subject:   string(parts[4]),
		})
	}
	return commits, nil
}

// --- Sandboxed FS host methods ---

func (h *daemonMetaPromptHost) FSRead(_ context.Context, path string, maxBytes int) (string, error) {
	if h.workDir == "" {
		return "", errors.New("mako.fs.read requires a project directory")
	}
	return metaprompt.ReadSandboxedFile(h.workDir, path, maxBytes)
}

func (h *daemonMetaPromptHost) FSGlob(ctx context.Context, pattern string) ([]string, error) {
	if h.workDir == "" {
		return nil, errors.New("mako.fs.glob requires a project directory")
	}
	return metaprompt.GlobSandboxed(ctx, h.workDir, pattern)
}

func (h *daemonMetaPromptHost) FSGrep(ctx context.Context, req metaprompt.FSGrepRequest) (metaprompt.FSGrepResult, error) {
	if h.workDir == "" {
		return metaprompt.FSGrepResult{}, errors.New("mako.fs.grep requires a project directory")
	}
	return metaprompt.GrepSandboxed(ctx, h.workDir, req, h.d.codeSearchPool())
}

// --- Session host methods ---

func (h *daemonMetaPromptHost) SessionInfo(_ context.Context) (metaprompt.SessionContext, error) {
	sc := metaprompt.SessionContext{
		SessionID: h.sessionID,
		NodeID:    h.nodeID,
		Agent:     h.defAgent,
		Profile:   h.defProfile,
		Model:     h.builtins["model"],
		Project:   cmp.Or(h.workDir, h.defProject),
		Branch:    h.builtins["branch"],
	}
	if h.sessionID != "" && h.remoteNode == "" {
		if info := h.d.metaPromptSessionInfo(h.sessionID); info != nil {
			sc.SessionID = cmp.Or(info.GetId(), sc.SessionID)
			sc.NodeID = cmp.Or(info.GetNodeId(), sc.NodeID)
			sc.Agent = cmp.Or(info.GetAgent(), sc.Agent)
			sc.Profile = cmp.Or(info.GetProfile(), sc.Profile)
			if m := h.d.metaPromptSessionModel(h.sessionID); m != "" {
				sc.Model = m
			}
			sc.Project = cmp.Or(info.GetProject(), sc.Project)
			sc.Branch = cmp.Or(info.GetBranch(), sc.Branch)
		}
	}
	return sc, nil
}

func (h *daemonMetaPromptHost) SessionRecent(ctx context.Context, limit int) ([]metaprompt.SessionTurn, error) {
	if limit <= 0 {
		limit = metaprompt.DefaultSessionRecentLimit
	} else if limit > metaprompt.MaxSessionRecentLimit {
		limit = metaprompt.MaxSessionRecentLimit
	}
	if h.sessionID == "" || h.remoteNode != "" {
		return []metaprompt.SessionTurn{}, nil
	}
	chat, err := h.d.readChatLocal(ctx, &protocol.ReadChat{SessionId: h.sessionID})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return []metaprompt.SessionTurn{}, nil
	}
	var turns []metaprompt.SessionTurn
	for _, m := range chat.GetMessages() {
		role := strings.ToLower(strings.TrimSpace(m.GetRole()))
		if role != "user" && role != "assistant" {
			continue
		}
		text := strings.TrimSpace(m.GetText())
		if text == "" {
			continue
		}
		turns = append(turns, metaprompt.SessionTurn{
			Role: role,
			Text: clipRunes(text, metaPromptTurnMaxRunes),
		})
	}
	if len(turns) > limit {
		turns = turns[len(turns)-limit:]
	}
	if turns == nil {
		turns = []metaprompt.SessionTurn{}
	}
	return turns, nil
}

// --- Composition, status streaming, and plugin tools ---

func (h *daemonMetaPromptHost) Use(ctx context.Context, name string, args map[string]any) (string, error) {
	return h.UseWithHost(ctx, name, args, h)
}

func (h *daemonMetaPromptHost) UseWithHost(ctx context.Context, name string, args map[string]any, activeHost metaprompt.Host) (string, error) {
	name = strings.TrimSpace(name)
	if !metaprompt.ValidName(name) {
		return "", fmt.Errorf("mako.use: invalid meta prompt name %q", name)
	}
	resolved, err := h.d.resolveMetaPrompt(h.repoRoot, name)
	if err != nil {
		return "", err
	}
	// Enforce repotrust gate on nested project meta prompts — even in dry-run!
	if tf := h.d.checkProjectTrust(resolved); tf != nil {
		return "", &untrustedMetaPromptError{file: tf}
	}
	useCtx, err := metaprompt.WithUseFrame(ctx, name)
	if err != nil {
		return "", err
	}
	if activeHost == nil {
		activeHost = h
	}
	return resolved.mp.FillWith(useCtx, args, h.builtins, activeHost)
}

func (h *daemonMetaPromptHost) Status(ctx context.Context, message string) {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if h.done || h.stream == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}
	_ = h.stream.Send(protocol.TypeMetaPromptEvent, h.envID, &protocol.MetaPromptEvent{
		Done:    false,
		Message: message,
	})
}

func (h *daemonMetaPromptHost) pluginScopeContext() plugin.ScopeContext {
	if h.sessionID != "" && h.remoteNode == "" {
		if info := h.d.metaPromptSessionInfo(h.sessionID); info != nil {
			return h.d.sessionScopeContext(h.sessionID, info)
		}
	}
	if h.workDir != "" {
		return h.d.resolvePluginScope(protocol.FolderScope(protocol.LocalScopeNode, h.workDir))
	}
	return plugin.ScopeContext{Scope: protocol.ScopeGlobal, Roots: []string{}}
}

func (h *daemonMetaPromptHost) Tool(ctx context.Context, name string, args map[string]any) (any, error) {
	if h.d.plugins == nil {
		return nil, errors.New("plugins are not enabled on this node")
	}
	name = strings.TrimSpace(name)
	var match *plugin.ContributedTool
	for _, tl := range h.d.plugins.Tools() {
		if tl.MCPName == name || tl.PluginID+":"+tl.ID == name || tl.PluginID+"/"+tl.ID == name {
			cp := tl
			match = &cp
			break
		}
	}
	if match == nil {
		return nil, fmt.Errorf("unknown plugin tool %q", name)
	}
	if h.sessionID != "" {
		if allow := h.d.sessionPluginAllowByID(h.sessionID); !allow(match.PluginID, match.ID) {
			return nil, fmt.Errorf("plugin tool %s:%s is not enabled for session %s", match.PluginID, match.ID, h.sessionID)
		}
	}
	rawArgs := []byte("{}")
	if len(args) > 0 {
		var err error
		rawArgs, err = json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("mako.tool %q args: %w", name, err)
		}
	}
	scopeCtx := h.pluginScopeContext()
	out, err := h.d.plugins.CallToolScoped(ctx, match.PluginID, match.ID, rawArgs, scopeCtx)
	if err != nil {
		return nil, err
	}
	var parsed any
	if json.Valid([]byte(out)) {
		if err := json.Unmarshal([]byte(out), &parsed); err == nil {
			return parsed, nil
		}
	}
	return out, nil
}
