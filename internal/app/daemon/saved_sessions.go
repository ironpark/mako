package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// savedRecord returns a deep copy of session id's committed Record.
func (d *Daemon) savedRecord(id string) (*sessionstore.Record, bool) {
	return d.storeSessions().Get(id)
}

func recordIsOMPRPC(rec *sessionstore.Record) bool {
	return rec != nil && rec.Def.Protocol == agentspec.ProtocolOMPRPC
}

func recordHasACPEvidence(rec *sessionstore.Record) bool {
	if rec == nil || recordIsOMPRPC(rec) {
		return false
	}
	return rec.Def.Headless || rec.Def.Protocol == agentspec.ProtocolACP ||
		rec.Def.Request.GetOmpAcp() || rec.Conv.ACPSessionID != "" || acp.IsLogPath(rec.Conv.TranscriptPath)
}

func recordIsACPFor(rec *sessionstore.Record, info *protocol.SessionInfo, configured map[string]agentspec.Agent) bool {
	if info == nil || info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(rec) {
		return false
	}
	if info.GetAgent() == "omp" {
		return info.GetHeadless() || recordHasACPEvidence(rec)
	}
	if info.GetCaps()&protocol.CapACP != 0 || info.GetHeadless() || recordHasACPEvidence(rec) {
		return true
	}
	// Do not reclassify an existing saved PTY session (Headless == false and no
	// ACP evidence) into ACP just because the user later changed the agent's
	// default protocol to ACP.
	if rec != nil {
		return false
	}
	return agentspec.IsACP(info.GetAgent(), configured)
}

func recordIsOMPACPFor(rec *sessionstore.Record, info *protocol.SessionInfo) bool {
	if info == nil || info.GetAgent() != "omp" {
		return false
	}
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(rec) {
		return false
	}
	return info.GetHeadless() || recordHasACPEvidence(rec)
}

// The configured protocol is a default for new OMP sessions, not a property
// of an existing session. Keep the current profile, environment and flags.
func recordLaunchAgents(rec *sessionstore.Record, req *protocol.OpenSession, configured map[string]agentspec.Agent) map[string]agentspec.Agent {
	if rec == nil || req.GetAgent() != "omp" || rec.Def.Agent != "omp" || req.GetOmpAcp() {
		return configured
	}
	mode := rec.Def.Protocol
	if mode == agentspec.ProtocolPTY && recordHasACPEvidence(rec) {
		mode = agentspec.ProtocolACP
	}
	return ompLaunchAgents(configured, mode)
}

func ompLaunchAgents(configured map[string]agentspec.Agent, mode string) map[string]agentspec.Agent {
	a, _ := agentspec.Lookup("omp", configured)
	configuredMode := strings.ToLower(strings.TrimSpace(a.Protocol))
	if configuredMode == mode {
		return configured
	}
	if mode == agentspec.ProtocolOMPRPC {
		a.Protocol, a.ACP = mode, nil
		if len(a.Command) == 0 {
			a.Command = slices.Clone(agentspec.Builtin["omp"])
		} else {
			a.Command = agentspec.WithOMPACPSubcommand(a.Command, false)
		}
		return map[string]agentspec.Agent{"omp": a}
	}
	if configuredMode == agentspec.ProtocolOMPRPC {
		if len(a.Command) > 0 {
			a.Command = append([]string{a.Command[0]}, stripFlagWithValue(a.Command[1:], "--mode")...)
		}
		a.Args = stripFlagWithValue(a.Args, "--mode")
		a.Profiles = slices.Clone(a.Profiles)
		for i := range a.Profiles {
			a.Profiles[i].Args = stripFlagWithValue(a.Profiles[i].Args, "--mode")
		}
	}
	if mode == agentspec.ProtocolACP {
		a.Protocol = agentspec.ProtocolACP
		a.ACP = &agentspec.ACPSettings{Version: agentspec.ACPVersion1}
		if len(a.Command) > 0 {
			a.Command = agentspec.WithOMPACPSubcommand(a.Command, true)
		}
	} else {
		a.Protocol, a.ACP = agentspec.ProtocolPTY, nil
		withoutACP := agentspec.WithOMPACPSubcommand(a.Command, false)
		switch {
		case len(withoutACP) < len(a.Command):
			a.Command = withoutACP
		case configuredMode == agentspec.ProtocolACP:
			// A manual ACP endpoint or adapter has no terminal argv to recover.
			a.Command = slices.Clone(agentspec.Builtin["omp"])
		}
	}
	return map[string]agentspec.Agent{"omp": a}
}

func recordResolveLaunch(rec *sessionstore.Record, req *protocol.OpenSession, env map[string]string, configured map[string]agentspec.Agent) (agentspec.Launch, error) {
	return resolveOpenLaunch(req, env, recordLaunchAgents(rec, req, configured))
}

// synthesizeStoppedInfo builds a stopped protocol.SessionInfo from rec with
// freshly computed static + dynamic Caps (zero persisted UI state).
func (d *Daemon) synthesizeStoppedInfo(rec *sessionstore.Record, configured map[string]agentspec.Agent) *protocol.SessionInfo {
	if rec == nil {
		return nil
	}
	info := sessionstore.SynthesizeStoppedInfo(rec, d.config().NodeID)
	if !config.IsSSHNodeID(info.GetNodeId()) {
		if recordIsOMPRPC(rec) {
			info.Headless = true
			info.Caps = agentreg.Caps(info.GetAgent()) | ompRPCCaps
		} else if recordHasACPEvidence(rec) {
			if info.GetAgent() == "omp" {
				info.Headless = true
			}
			info.Caps = acp.Caps
		} else {
			info.Caps = agentreg.Caps(info.GetAgent())
		}
		info.Caps = (info.Caps &^ session.DynamicSessionCapMask) |
			d.computeDynamicSessionCaps(info, rec, false, configured)
	} else {
		info.Caps = (agentreg.Caps(info.GetAgent()) &^ (protocol.CapChat | protocol.CapHooks | protocol.CapSubAgents | session.DynamicSessionCapMask)) | protocol.CapDirectSSH
	}
	return info
}

// selectSessionLauncher chooses the concrete Launcher for a validated local
// launchgate.CheckedLaunch. Kept in allowlisted saved_sessions.go so launcher.go remains
// free of provider string literals (TestRuntimeProviderSwitchAllowlist).
func (d *Daemon) selectSessionLauncher(cl launchgate.CheckedLaunch) sessionLauncher {
	switch {
	case cl.IsACP():
		return &acpLauncher{}
	case cl.Protocol() == agentspec.ProtocolOMPRPC:
		return &ompRPCLauncher{}
	case cl.Agent() == "codex":
		return newCodexLauncher()
	default:
		return &ptyLauncher{}
	}
}

func stripWorktreeLaunchFlags(agentName string, command []string) []string {
	if len(command) <= 1 {
		return command
	}
	switch agentName {
	case "codex":
		return append([]string{command[0]}, stripFlagWithValue(command[1:], "-C", "--cd")...)
	case "pi", "omp":
		return append([]string{command[0]}, stripFlagWithValue(command[1:], "--cwd", "-C")...)
	default:
		return command
	}
}

func isExternalRemoteCodexLaunch(cl launchgate.CheckedLaunch) bool {
	return !cl.IsACP() && cl.Agent() == "codex" && appserver.HasExternalRemoteFlag(cl.Command())
}

// pinnedGit returns the git repository root and remote pinned when session id
// started, and whether the session has a pinned scope.
func (d *Daemon) pinnedGit(id string) (repo, remote string, pinned bool) {
	if id == "" {
		return "", "", false
	}
	rec, ok := d.storeSessions().Get(id)
	if !ok || rec.Def.PinnedRemote == nil {
		return "", "", false
	}
	if rec.Def.PinnedRepo != nil {
		repo = *rec.Def.PinnedRepo
	}
	return repo, *rec.Def.PinnedRemote, true
}

// loadSessions loads promotions.json and sessions.v2.json (migrating v1
// sessions.json fail-closed on first boot while leaving sessions.json intact).
// No agent process is started here.
func (d *Daemon) loadSessions(dir string) error {
	nodeID := d.config().NodeID
	if d.promotions == nil {
		d.promotions = newPromotionLedger()
	}
	if err := d.promotions.Load(filepath.Join(dir, "promotions.json"), nodeID); err != nil {
		return err
	}

	res, err := d.storeSessions().Load(dir, nodeID)
	if err != nil {
		return err
	}

	for _, rec := range d.storeSessions().AllRecords() {
		if rec.Checkpoint != nil && rec.Checkpoint.Captured {
			d.turns.restore(rec.ID, turnCheckpointRecord{
				commit:      rec.Checkpoint.Commit,
				worktreeKey: rec.Checkpoint.WorktreeKey,
				createdAt:   rec.Checkpoint.CreatedAt,
				disabled:    rec.Checkpoint.Disabled,
				captured:    true,
				seq:         rec.Checkpoint.Seq,
			})
		}
	}

	if res != nil && len(res.LegacyPromotions) > 0 {
		for _, item := range res.LegacyPromotions {
			tok := ""
			if item.WorktreePath != "" {
				if existingTok, rerr := gitops.ReadPromotionToken(context.Background(), item.WorktreePath); rerr == nil && existingTok != "" {
					tok = existingTok
				}
			}
			if tok == "" {
				var gerr error
				tok, gerr = gitops.NewPromotionToken()
				if gerr != nil {
					return gerr
				}
			}
			phase := PromoOrphaned
			reason := "migrated legacy interrupted promotion"
			if item.SessionWorktreePath != "" && item.WorktreePath != "" &&
				canonicalWorktreePath(item.SessionWorktreePath) == canonicalWorktreePath(item.WorktreePath) {
				phase = PromoMoved
				reason = ""
			}
			now := time.Now().UTC()
			if cerr := d.promotions.Commit(func(entries map[string]PromotionEntry) error {
				for _, existing := range entries {
					if existing.Token == tok ||
						(existing.SessionID == item.SessionID &&
							canonicalWorktreePath(existing.WorktreePath) == canonicalWorktreePath(item.WorktreePath)) {
						return nil
					}
				}
				entries[tok] = PromotionEntry{
					Token:          tok,
					SessionID:      item.SessionID,
					Repo:           item.Repo,
					SourceProject:  item.SourceProject,
					WorktreePath:   item.WorktreePath,
					DestProject:    item.WorktreePath,
					Branch:         item.Branch,
					SnapshotPrefix: item.SnapshotPrefix,
					Phase:          phase,
					OrphanReason:   reason,
					CreatedAt:      now,
					UpdatedAt:      now,
				}
				return nil
			}); cerr != nil {
				return fmt.Errorf("migrate legacy pending promotion for %s: %w", item.SessionID, cerr)
			}
			// If already moved, stamp PromotionToken onto the migrated Record.Place.
			if phase == PromoMoved {
				if lease, ok, _ := d.storeSessions().TryAcquireLease(item.SessionID, sessionstore.LeasePromote); ok {
					_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
						rec, exists := tx.Record(item.SessionID)
						if !exists || rec.Place.PromotionToken != "" {
							return nil
						}
						place := rec.Place.Clone()
						place.PromotionToken = tok
						_, err := tx.Move(lease, sessionstore.MoveOpts{Place: place})
						return err
					})
					lease.Release()
				}
			}
		}
	}
	return nil
}

// persistTurnCheckpoint saves session id's latest turn checkpoint outcome in
// sessions.v2.json via the monotonic-Seq Checkpoint aspect.
func (d *Daemon) persistTurnCheckpoint(id string, rec turnCheckpointRecord) {
	if id == "" {
		return
	}
	if cur, ok := d.turns.latest(id); !ok || cur.seq > rec.seq {
		return
	}
	d.storeSessions().SetCheckpoint(id, sessionstore.TurnCheckpoint{
		Commit:      rec.commit,
		WorktreeKey: rec.worktreeKey,
		CreatedAt:   rec.createdAt,
		Captured:    rec.captured,
		Disabled:    rec.disabled,
		Seq:         rec.seq,
	})
}

func (d *Daemon) listSessions() []*protocol.SessionInfo {
	configured := d.agents()
	out := d.sessions.list()
	live := make(map[string]bool, len(out))
	for _, info := range out {
		live[info.GetId()] = true
	}
	unkept := d.unkept.all() // before the records, which may have them by now
	records := d.storeSessions().AllRecords()
	byID := make(map[string]*sessionstore.Record, len(records))
	for _, rec := range records {
		byID[rec.ID] = rec
		if !live[rec.ID] {
			out = append(out, d.synthesizeStoppedInfo(rec, configured))
		}
	}
	for _, info := range out {
		if rec := byID[info.GetId()]; rec != nil {
			rec.Def.Lead(info)
			m := rec.Meta
			workAfter(&m, unkept[rec.ID])
			info.AgentWork = agentWork(m)
		} else if rp, ok := d.storeSessions().RunPersist(info.GetId()); ok {
			rp.Launch.Lead(info)
		}
	}
	sortByStart(out)
	for _, info := range out {
		d.withHead(info)
	}
	return out
}

// listSessionsForCaller returns this daemon's sessions visible to the caller,
// filtering out node-local direct-SSH sessions and masking non-peer-visible
// local parent session references whenever fromPeer is true.
func (d *Daemon) listSessionsForCaller(fromPeer bool) []*protocol.SessionInfo {
	all := d.listSessions()
	if !fromPeer {
		return all
	}
	out := make([]*protocol.SessionInfo, 0, len(all))
	for _, info := range all {
		if !d.peerVisibleSessionInfo(info) {
			continue
		}
		info.ParentSessionId, info.ParentNodeId = d.maskPeerParent(info.GetParentSessionId(), info.GetParentNodeId())
		out = append(out, info)
	}
	return out
}

// withHead fills in info's git as its project's repository has it: its
// branch, the repository, its owner and remote, and its stamp.
func (d *Daemon) withHead(info *protocol.SessionInfo) *protocol.SessionInfo {
	if config.IsSSHNodeID(info.GetNodeId()) {
		if d.ssh != nil {
			h := d.ssh.gitHead(info.GetNodeId(), info.GetProject())
			info.Branch, info.Repo, info.Owner, info.Remote, info.GitStamp = h.branch, h.repo, h.owner, h.remote, h.stamp
		}
		return info
	}
	h := d.heads.of(info.GetProject())
	stamp := h.stamp
	if cp := d.turns.stampPart(info.GetId()); cp != "" {
		if stamp != "" {
			stamp += "+cp:" + cp
		} else {
			stamp = "cp:" + cp
		}
	}
	info.Branch, info.Repo, info.Owner, info.Remote, info.GitStamp = h.branch, h.repo, h.owner, h.remote, stamp
	wtPath := info.GetWorktree().GetPath()
	if wtPath == "" {
		wtPath = h.linked
	}
	if wtPath != "" {
		info.WorktreeSetup = d.worktreeHooks.status(wtPath)
	}
	return info
}

const headsFor = 3 * time.Second

type heads struct {
	mu    sync.Mutex
	known map[string]projectHead
}

type projectHead struct {
	branch, repo, owner, remote string
	stamp                       string
	linked                      string // the top of the linked worktree it is in, "" outside one
	at                          time.Time
}

func (h *heads) of(project string) projectHead {
	h.mu.Lock()
	p, ok := h.known[project]
	h.mu.Unlock()
	if ok && time.Since(p.at) < headsFor {
		return p
	}
	p.branch, p.repo, p.owner, p.remote = gitops.Head(project)
	p.stamp = gitops.Stamp(project)
	p.linked = linkedWorktreeForPath(project).GetPath()
	p.at = time.Now()
	h.mu.Lock()
	if h.known == nil {
		h.known = map[string]projectHead{}
	}
	h.known[project] = p
	h.mu.Unlock()
	return p
}

func (h *heads) invalidate(projects ...string) {
	h.mu.Lock()
	for _, p := range projects {
		delete(h.known, p)
	}
	h.mu.Unlock()
}

type sandboxFloorKey struct{}

// withSandboxFloor attaches a caller-snapshotted sandbox floor to ctx so
// session starts cannot drop the floor if the parent session is later closed
// or replaced.
func withSandboxFloor(ctx context.Context, floor string) context.Context {
	if floor == "" {
		return ctx
	}
	return context.WithValue(ctx, sandboxFloorKey{}, floor)
}

func sandboxFloorOf(ctx context.Context) string {
	v, _ := ctx.Value(sandboxFloorKey{}).(string)
	return v
}

func (d *Daemon) openSession(ctx context.Context, req *protocol.OpenSession) (*session.Session, error) {
	if d.storeSessions().IsShuttingDown() {
		return nil, sessionstore.ErrShuttingDown
	}
	parent, name, rawPrompt := req.GetParentSessionId(), req.GetName(), req.GetPrompt()
	prompt := rawPrompt
	req = proto.CloneOf(req)
	req.ParentSessionId, req.Name, req.Prompt = "", "", ""
	origin := launchgate.Merge(launchgate.OriginOf(ctx), launchgate.SandboxOrigin{ParentFloor: sandboxFloorOf(ctx)})
	if parent != "" {
		if _, ok := d.sessions.get(parent); !ok {
			return nil, fmt.Errorf("unknown session %q", parent)
		}
		pmode, pknown := d.storeSessions().Sandbox(parent)
		if !pknown {
			return nil, fmt.Errorf("unknown parent session %q: cannot determine sandbox", parent)
		}
		origin.ParentFloor = launchgate.JoinFloors(origin.ParentFloor, pmode)
		if d.supportsAgentMCP(req.GetAgent(), req.GetProfile(), d.agents()) {
			prompt = spawnTask(req.GetAgent(), parent, "", prompt)
		} else if prompt != "" {
			prompt = fmt.Sprintf("[Mako project task: parent session %s.]\n\n%s", parent, prompt)
		}
	}
	if (len(req.GetArgs()) > 0 || req.Yolo != nil || req.GetModel() != "" || req.GetEffort() != "" || req.GetOmpAcp()) && (hopsOf(ctx) > 0 || peerOf(ctx) != "") {
		ctx = withPeerLaunchArgs(ctx)
	}
	if err := d.preflightLaunchOrigin(ctx, req, origin); err != nil {
		return nil, err
	}
	if err := d.checkSessionLimit(""); err != nil {
		return nil, err
	}
	d.maybeGenerateBranchSlug(ctx, req, rawPrompt)
	id := newSessionID()
	if len(req.GetEnv()) > 0 {
		d.setSessionRequestEnv(id, req.GetEnv())
	}
	s, err := d.startSessionAs(launchgate.WithOrigin(ctx, origin), id, req, parent)
	if err != nil {
		d.deleteSessionRequestEnv(id)
		return nil, err
	}
	if name != "" {
		if _, err := d.renameSession(s.ID(), name); err != nil {
			return nil, fmt.Errorf("session %s started but could not be named: %w", s.ID(), err)
		}
	}
	d.maybeAutoNameSession(ctx, s, name, rawPrompt)
	d.maybeGenerateSessionTitle(ctx, s, name, rawPrompt)
	if prompt != "" {
		if err := d.sendInitialPrompt(s, parent, prompt); err != nil {
			return nil, fmt.Errorf("session %s started but initial prompt could not be sent: %w", s.ID(), err)
		}
	}
	return s, nil
}

func (d *Daemon) preflightLaunchForRecord(ctx context.Context, req *protocol.OpenSession, inherited string, rec *sessionstore.Record) error {
	return d.preflightLaunchOriginForRecord(ctx, req, launchgate.SandboxOrigin{ParentFloor: inherited}, rec)
}

func (d *Daemon) preflightLaunchOrigin(ctx context.Context, req *protocol.OpenSession, origin launchgate.SandboxOrigin) error {
	return d.preflightLaunchOriginForRecord(ctx, req, origin, nil)
}

func (d *Daemon) preflightLaunchOriginForRecord(ctx context.Context, req *protocol.OpenSession, origin launchgate.SandboxOrigin, rec *sessionstore.Record) error {
	launch, err := recordResolveLaunch(rec, req, req.GetEnv(), d.agents())
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(req.GetProject())
	if dir != "" {
		if abs, aerr := normalizeLocalProjectPath(dir); aerr == nil {
			dir = abs
		}
	}
	var extraDirs []string
	if dir != "" {
		extraDirs = d.sessionExtraDirs(dir, rec)
	}
	// Preflight checks launch eligibility + sandbox confinement without
	// requiring dir to exist when Project is omitted.
	launch.Sandbox = launchgate.For(origin, launch.Sandbox)
	if err := d.checkLaunch(ctx, agentspec.Target(req.GetAgent(), req.GetProfile()), launch); err != nil {
		return err
	}
	if dir != "" && launch.Sandbox != "" {
		_, err = d.checkLaunchAndSandbox(ctx, launch, checkLaunchOpts{
			AgentName: req.GetAgent(),
			Profile:   req.GetProfile(),
			Dir:       dir,
			ExtraDirs: extraDirs,
			Origin:    origin,
		})
		return err
	}
	return nil
}

func (d *Daemon) sendInitialPrompt(s *session.Session, parent, prompt string) error {
	if s.Info().GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		b, err := d.requireOMPRPCBridge(s.ID())
		if err != nil {
			return err
		}
		if err := b.prompt(d.ctx, prompt); err != nil {
			d.log.Warn("initial OMP RPC prompt: not sent", "session", s.ID(), "err", err)
		}
		return nil
	}
	if b := d.acpBridge(s.ID()); b != nil {
		var perr error
		if parent == "" {
			perr = b.SendUserPrompt(d.ctx, prompt)
		} else {
			perr = b.SendPrompt(d.ctx, prompt)
		}
		if perr != nil {
			d.log.Warn("initial acp prompt: not sent", "session", s.ID(), "err", perr)
		}
		return nil
	}
	if s.IsHeadless() {
		_, err := d.requireACPBridge(s.ID())
		return err
	}
	d.prompting.during(s, func() { d.deliverInitialPrompt(s, prompt) })
	return nil
}

var (
	initialPromptPoll       = 100 * time.Millisecond
	initialPromptIdleSettle = 400 * time.Millisecond
	initialPromptPasteQuiet = 800 * time.Millisecond
	initialPromptQuiet      = 1500 * time.Millisecond
	initialPromptShellQuiet = 400 * time.Millisecond
	initialPromptTimeout    = 2 * time.Minute
	initialPromptBegins     = 10 * time.Second // for the agent to begin a turn with a prompt typed
	initialPromptTaken      = 2 * time.Second  // for the agent to show that it is on a prompt typed
)

// prompting are the sessions with a prompt to be typed once their agent is
// ready for it, or just typed: no conversation has it yet.
type prompting struct {
	mu       sync.Mutex
	sessions map[*session.Session]int
}

// during runs deliver, which types a prompt to s, on its own, with s among them
// until initialPromptTaken after.
func (p *prompting) during(s *session.Session, deliver func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = map[*session.Session]int{}
	}
	p.sessions[s]++
	go func() {
		deliver()
		time.AfterFunc(initialPromptTaken, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.sessions[s]--; p.sessions[s] == 0 {
				delete(p.sessions, s)
			}
		})
	}()
}

func (p *prompting) has(s *session.Session) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[s] > 0
}

func (d *Daemon) deliverInitialPrompt(s *session.Session, prompt string) {
	var ctxDone <-chan struct{}
	if d.ctx != nil {
		ctxDone = d.ctx.Done()
	}
	deadline := time.NewTimer(initialPromptTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(initialPromptPoll)
	defer tick.Stop()
	for {
		if d.initialPromptReady(s, time.Now()) {
			d.typePrompt(s, prompt)
			return
		}
		select {
		case <-s.Done():
			return
		case <-ctxDone:
			return
		case <-deadline.C:
			d.log.Warn("initial prompt: timed out waiting for prompt", "session", s.ID())
			return
		case <-tick.C:
		}
	}
}

// typePrompt types prompt to s and logs whether a turn began with it, once one
// has, as its agent's hooks say. It is never typed again: the agent may have it
// still.
func (d *Daemon) typePrompt(s *session.Session, prompt string) {
	typed := time.Now()
	if err := s.Send(prompt, []byte{'\r'}); err != nil {
		d.log.Warn("first prompt: not typed", "session", s.ID(), "err", err)
		return
	}
	d.log.Info("first prompt: typed", "session", s.ID())
	if agentreg.Caps(s.Agent())&protocol.CapHooks == 0 {
		return
	}
	var ctxDone <-chan struct{}
	if d.ctx != nil {
		ctxDone = d.ctx.Done()
	}
	tick := time.NewTicker(initialPromptPoll)
	defer tick.Stop()
	for idle := typed; time.Since(idle) < initialPromptBegins; {
		if d.turns.beganWith(s.ID(), typed.UnixNano(), prompt) {
			d.log.Info("first prompt: a turn began with it", "session", s.ID())
			return
		}
		select {
		case <-s.Done():
			return
		case <-ctxDone:
			return
		case <-tick.C:
		}
		if st := s.Info().GetStatus(); protocol.AtWork(st) || st == protocol.AgentWaiting {
			idle = time.Now() // on another, which the agent takes it after
		}
	}
	d.log.Warn("first prompt: typed, but no turn began with it", "session", s.ID())
}

func (d *Daemon) initialPromptReady(s *session.Session, now time.Time) bool {
	lastOut := s.LastOutput()
	if lastOut.IsZero() {
		return false
	}
	if s.Agent() == agentspec.ShellName {
		return now.Sub(lastOut) >= initialPromptShellQuiet
	}
	if at, since := s.AtPrompt(); at {
		return now.Sub(since) >= initialPromptIdleSettle && now.Sub(lastOut) >= initialPromptIdleSettle
	}
	if status := s.Info().GetStatus(); status == protocol.AgentWaiting || protocol.AtWork(status) {
		return false
	}
	if s.BracketedPaste() {
		return now.Sub(lastOut) >= initialPromptPasteQuiet
	}
	return now.Sub(lastOut) >= initialPromptQuiet
}

func projectTaskPromptFromNode(parent, parentNodeName, prompt string) string {
	who := parent
	if name := typable(parentNodeName); name != "" {
		who = fmt.Sprintf("%s (on %s)", parent, name)
	}
	return fmt.Sprintf("[Mako project task: parent session %s. Use the mako MCP tools to coordinate and send_message to report results to the parent.]\n\n%s", who, prompt)
}

func (d *Daemon) attachSession(ctx context.Context, id string) (*session.Session, error) {
	return d.attachScopedSession(ctx, "", id)
}

func (d *Daemon) attachScopedSession(ctx context.Context, targetNodeID, id string) (*session.Session, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseAttach)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	if s, live := d.sessions.get(id); live {
		if !d.sessionMatchesTarget(targetNodeID, s.Info().GetNodeId()) {
			return nil, fmt.Errorf("unknown session %q", id)
		}
		return s, nil
	}
	rec, ok := d.storeSessions().Get(id)
	if !ok {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	savedNodeID := cmp.Or(rec.Def.NodeID, rec.Def.Request.GetNodeId())
	if !d.sessionMatchesTarget(targetNodeID, savedNodeID) {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	req := d.withSessionRequestEnv(id, rec.Def.Request)
	if nodeID := cmp.Or(rec.Def.Request.GetNodeId(), rec.Def.NodeID); config.IsSSHNodeID(nodeID) {
		if !d.isDirectSSH(nodeID) {
			return nil, fmt.Errorf("SSH host %q is no longer available in direct SSH mode", nodeID)
		}
		return d.startDirectSSHSessionWithLease(ctx, lease, req, rec.Def.ParentID)
	}
	return d.startSessionWithLease(ctx, lease, req, rec.Def.ParentID, rec.Def.ParentNodeID, "")
}

func resolveOpenLaunch(req *protocol.OpenSession, env map[string]string, configured map[string]agentspec.Agent) (agentspec.Launch, error) {
	return agentspec.ResolveWith(req.GetAgent(), req.GetProfile(), req.GetArgs(), env, agentspec.ResolveOptions{
		Model:                req.GetModel(),
		Effort:               req.GetEffort(),
		OrchestratorPlanner:  req.GetOrchestratorPlanner(),
		OrchestratorExecutor: req.GetOrchestratorExecutor(),
		Yolo:                 req.Yolo,
		WorkDir:              req.GetProject(),
		OmpAcp:               req.GetOmpAcp(),
	}, configured)
}

func (d *Daemon) startSession(ctx context.Context, id string, req *protocol.OpenSession) (*session.Session, error) {
	return d.startSessionAs(ctx, id, req, "")
}

func (d *Daemon) startSessionAs(ctx context.Context, id string, req *protocol.OpenSession, parent string) (*session.Session, error) {
	return d.startSessionWithParent(ctx, id, req, parent, "")
}

func (d *Daemon) startSessionWithParent(ctx context.Context, id string, req *protocol.OpenSession, parent, parentNode string) (*session.Session, error) {
	return d.startSessionWithOwner(ctx, id, req, parent, parentNode, "")
}

func (d *Daemon) startSessionWithOwner(ctx context.Context, id string, req *protocol.OpenSession, parent, parentNode, owner string) (*session.Session, error) {
	var localParent *session.Session
	if parent != "" && parentNode == "" {
		localParent, _ = d.sessions.get(parent)
	}
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	child, err := d.startSessionWithLease(ctx, lease, req, parent, parentNode, owner)
	if err == nil && d.parentEndedDuringSpawn(localParent) {
		// The parent may have finished its cleanup before BeginRun published this child.
		lease.Release()
		return nil, errors.Join(errors.New("parent session exited during launch"), d.closeChildSession(child.ID()))
	}
	return child, err
}

// startSessionWithLease executes a serialized session launch under lease
// through the unified runStartAttempt pipeline.
// Lock order: Lease -> homeGate -> commitMu -> Store.mu.
func (d *Daemon) startSessionWithLease(ctx context.Context, lease *sessionstore.Lease, req *protocol.OpenSession, parent, parentNode, owner string) (*session.Session, error) {
	return d.runStartAttempt(ctx, startAttempt{
		lease:      lease,
		req:        req,
		parent:     parent,
		parentNode: parentNode,
		owner:      owner,
	})
}

func (d *Daemon) wireLiveSession(s *session.Session, rec *sessionstore.Record) chan struct{} {
	d.sessions.add(s)
	d.showLinkAsks(s)
	if peer := d.projectAgents.activate(s); peer != nil {
		go d.deliverAgentMessages(peer)
	}
	d.trackConversation(s)
	d.leads.follow(d, s)
	return d.registerSessionCleanup(s)
}

func (d *Daemon) postWireLiveSession(s *session.Session, rec *sessionstore.Record, run *sessionstore.Run, cleanup func(), cleanupDone chan struct{}) {
	d.refreshSessionDynamicCaps(s)
	d.seedDynamicModels(s)
	id := s.ID()
	var req *protocol.OpenSession
	var sbMode string
	if rec != nil {
		req = rec.Def.Request
		sbMode = rec.Def.Sandbox
	}
	if wtRoot := cmp.Or(req.GetWorktree().GetPath(), linkedWorktreeForPath(req.GetProject()).GetPath()); wtRoot != "" {
		d.worktreeHooks.noteOccupied(wtRoot)
	}
	go func() {
		defer d.finishSessionCleanup(s, cleanupDone)
		<-s.Done()
		if s.Detached() {
			return
		}
		if s.TransportLost() {
			// Whether its program ended too is not known.
			d.log.Warn("session transport lost", "id", id, "agent", s.Info().GetAgent())
			removed := d.sessions.removeIf(id, s)
			if removed {
				d.storeSessions().MarkTransportLost(id, run)
				d.publishPluginSession(plugin.TopicSessionEnded, s.Info)
			} else {
				d.storeSessions().EndRunExec(run, sessionstore.ErrExecEnded)
			}
			return
		}
		// Flush OMP RPC transcript expectation before EndRun deletes runs[id].
		if b := d.ompRPCBridge(id); b != nil {
			d.noteOMPRPCTranscript(b)
		}
		exitInfo := s.Info()
		d.log.Info("session exited", "id", id, "agent", exitInfo.GetAgent(), "code", exitInfo.GetExitCode())
		if title := exitInfo.GetTitle(); title != "" {
			d.storeSessions().SetTitles(id, func(m *sessionstore.Meta) bool {
				if m.Title == title {
					return false
				}
				m.Title = title
				return true
			})
		}
		// D3: Synchronously EndRun (ending Exec and deleting runs[id]) BEFORE
		// plugin lifecycle listeners or session end hooks observe exit.
		if run != nil {
			now := time.Now().UTC()
			_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.EndRun(id, run, nil, sessionstore.EndRunOpts{
					ExitCode:     exitInfo.ExitCode,
					EndedAt:      &now,
					ClearRestore: !d.exitingForShutdown.Load(),
				})
			})
		}
		d.closeChildrenOnExit(s)
		d.pluginSessionExited(s)
		if sbMode == "" && s.EndUntold() {
			d.sessionEndHooks(s)
		}
		d.live.resetSuggestion(id)
		cleanup()
		d.releaseSession(id)
	}()
}

func (d *Daemon) setSessionEnv(id, parent, parentNode string, req *protocol.OpenSession, launch *agentspec.Launch) {
	mode := "main"
	if parent != "" {
		mode = "subagent"
	}
	launch.SetEnv("AGENT_MAKO_SESSION", id)
	launch.SetEnv("AGENT_MAKO_PROJECT", req.GetProject())
	launch.SetEnv("AGENT_MAKO_MODE", mode)
	if nodeID := d.config().NodeID; nodeID != "" {
		launch.SetEnv("AGENT_MAKO_NODE", nodeID)
	}
	if req.GetProfile() != "" {
		launch.SetEnv("AGENT_MAKO_PROFILE", req.GetProfile())
	}
	if parent != "" {
		launch.SetEnv("AGENT_MAKO_PARENT", parent)
	}
	if parentNode != "" {
		launch.SetEnv("AGENT_MAKO_PARENT_NODE", parentNode)
	}
	if !launch.IsACP() && d.clipTools != "" {
		launch.SetEnv("PATH", d.clipTools+string(os.PathListSeparator)+cmp.Or(launch.Env["PATH"], os.Getenv("PATH")))
	}
	if d.socket != "" && d.dir != "" && !hasLaunchEnvKey(launch.Env, "MAKO_HOME") {
		if curDir, err := config.Dir(); err != nil || filepath.Clean(curDir) != filepath.Clean(d.dir) {
			launch.SetEnv("MAKO_HOME", d.dir)
		}
	}
	if !hasLaunchEnvKey(launch.Env, "BROWSER") && strings.TrimSpace(os.Getenv("BROWSER")) == "" {
		effectivePath := cmp.Or(agent.LookupChildEnv(launch.Env, "PATH"), os.Getenv("PATH"))
		if hasExecutableInPath("mako-open", effectivePath) {
			launch.SetEnv("BROWSER", "mako-open")
		}
	}
}

func hasLaunchEnvKey(env map[string]string, key string) bool {
	if len(env) == 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		want := strings.ToUpper(key)
		for k := range env {
			if strings.ToUpper(k) == want {
				return true
			}
		}
		return false
	}
	_, ok := env[key]
	return ok
}

func hasExecutableInPath(name, pathEnv string) bool {
	if name == "" || pathEnv == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		rawExt := os.Getenv("PATHEXT")
		if rawExt == "" {
			rawExt = ".COM;.EXE;.BAT;.CMD"
		}
		exts := strings.Split(strings.ToLower(rawExt), ";")
		for _, dir := range filepath.SplitList(pathEnv) {
			if dir == "" {
				continue
			}
			for _, ext := range exts {
				if ext == "" {
					continue
				}
				if info, err := os.Stat(filepath.Join(dir, name+ext)); err == nil && !info.IsDir() {
					return true
				}
			}
		}
		return false
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

// waitSessionCleanupByID waits for an exited or slept session with the same ID
// to finish its exit cleanup goroutine. If a live session is already registered
// for id, it is returned as-is.
func (d *Daemon) waitSessionCleanupByID(ctx context.Context, id string) (*session.Session, error) {
	for {
		if s, ok := d.sessions.get(id); ok {
			return s, nil
		}
		done := d.pendingSessionCleanup(id)
		if done == nil {
			return nil, nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// conversationFor binds a native agent's command to the conversation the
// session should resume, returning the ID, log path, and whether native hooks
// were actually attached.
func (d *Daemon) conversationFor(ctx context.Context, req *protocol.OpenSession, launch *agentspec.Launch, previous *sessionstore.Record, existed bool, claimed map[string]bool) (string, string, bool, error) {
	var conversationID, transcriptPath string
	if previous != nil {
		conversationID, transcriptPath = previous.Conv.ConversationID, previous.Conv.TranscriptPath
	}
	var entry agentreg.Entry
	ok := len(launch.Command) > 0
	if ok {
		entry, ok = agentreg.Native(req.GetAgent(), launch.Command[0])
	}
	driver := entry.Driver
	native, launches := driver.(agent.Launcher)
	_, logs := driver.(agent.Logs)
	ok = ok && launches && logs
	if existed && conversationID != "" && !ok {
		return "", "", false, fmt.Errorf("cannot resume %s through a custom wrapper; configure the native %s command", conversationID, req.GetAgent())
	}
	if !ok {
		if _, isPreTool := agentreg.As[agent.PreToolHooks](req.GetAgent()); isPreTool {
			if err := d.checkPreToolGateFailure(req.GetAgent(), req.GetProject(), "custom wrapper bypasses native hook installation"); err != nil {
				return "", "", false, err
			}
		}
		if isSwitching(ctx) {
			return "", "", false, nil
		}
		return conversationID, transcriptPath, false, nil
	}
	env := transcript.Env(os.Environ(), launch.Env)
	if isSwitching(ctx) {
		launch.Command = native.Fresh(launch.Command)
		conversationID, transcriptPath = "", ""
	}
	if conversationID == "" {
		conversationID = native.ArgumentID(launch.Command)
	}
	prevInfo := sessionstore.SynthesizeStoppedInfo(previous, d.config().NodeID)
	if existed && conversationID == "" && !isSwitching(ctx) {
		var err error
		conversationID, transcriptPath, err = transcript.Recover(ctx, prevInfo, env, claimed)
		if err != nil {
			return "", "", false, err
		}
	}
	if existed && conversationID != "" && !isSwitching(ctx) {
		lookup := proto.CloneOf(prevInfo)
		lookup.ConversationId = conversationID
		if transcriptPath == "" {
			var err error
			transcriptPath, err = transcript.Locate(ctx, lookup, env)
			if err != nil {
				return "", "", false, err
			}
		}
		if transcriptPath != "" {
			if err := transcript.Verify(lookup, transcriptPath); err != nil {
				return "", "", false, fmt.Errorf("cannot resume saved conversation: %w", err)
			}
			launch.Command = native.Resume(launch.Command, conversationID)
		} else if command, ok := native.Pin(launch.Command, conversationID); ok {
			launch.Command = command
		} else {
			return "", "", false, fmt.Errorf("saved conversation %s is unavailable; refusing to start a new conversation", conversationID)
		}
	} else if conversationID == "" && !native.Picks(launch.Command) {
		id := conversationUUID()
		if command, ok := native.Pin(launch.Command, id); ok {
			conversationID, launch.Command = id, command
		}
	}
	if flag := native.Isolate(); flag != "" {
		launch.Command = d.withOptionalFlag(ctx, launch.Command, launch.Env, flag)
	}
	launch.Shown = slices.Clone(launch.Command)
	hooksAttached, err := d.attachHooksWithPreToolGate(ctx, req.GetAgent(), req.GetProject(), &launch.Launch, driver, true)
	if err != nil {
		return "", "", false, err
	}
	return conversationID, transcriptPath, hooksAttached, nil
}

func (d *Daemon) renameSession(id, name string) (*protocol.SessionInfo, error) {
	s, live := d.sessions.get(id)
	hasRec := d.storeSessions().HasRecord(id)
	if !hasRec && !live {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	var updated *sessionstore.Record
	if hasRec {
		var err error
		updated, err = d.storeSessions().SetName(id, name)
		if err != nil {
			return nil, err
		}
	}
	if live {
		var rev uint64
		if updated != nil {
			rev = updated.Meta.Rev
		}
		s.SetNameRev(name, rev, true)
		return s.Info(), nil
	}
	return d.synthesizeStoppedInfo(updated, d.agents()), nil
}

func (d *Daemon) parentEndedDuringSpawn(parent *session.Session) bool {
	if parent == nil || parent.Detached() || parent.TransportLost() || d.ctx.Err() != nil || d.exitingForShutdown.Load() {
		return false
	}
	select {
	case <-parent.Done():
		return !parent.CloseRequested() || d.storeSessions().ClosingOrGone(parent.ID())
	default:
		return false
	}
}

func (d *Daemon) closeChildrenOnExit(s *session.Session) {
	// Managed transitions (sleep, handoff, shutdown) also end a run. An
	// explicit close handles its children itself, including for a saved parent.
	if s.CloseRequested() || d.exitingForShutdown.Load() || d.ctx.Err() != nil {
		return
	}
	if err := d.closeSessionChildren(s.ID(), s.Info()); err != nil {
		d.log.Warn("could not close all subagents", "parent", s.ID(), "err", err)
	}
}

var errUnknownSession = errors.New("unknown session")

func (d *Daemon) closeChildSession(id string) error {
	return ignoreUnknown(d.closeSession(id))
}

// ignoreUnknown is err, or nil where a concurrent close or a failed launch
// removed the session.
func ignoreUnknown(err error) error {
	if errors.Is(err, errUnknownSession) {
		return nil
	}
	return err
}

func (d *Daemon) closeSessionChildren(id string, info *protocol.SessionInfo) error {
	var errs []error
	for _, child := range d.storeSessions().LocalChildren(id) {
		err := ignoreUnknown(d.closeSessionOf(child, id, ""))
		if err != nil && !errors.Is(err, errNotLed) { // the user took it out of the team meanwhile
			errs = append(errs, fmt.Errorf("close subagent %s: %w", child, err))
		}
	}
	if d.p2p != nil && info != nil {
		scope := d.projectScope(info)
		for _, child := range d.remoteAgents(scope) {
			if child.GetParentSessionId() == id && child.GetParentNodeId() == d.config().NodeID && !d.projectAgents.wasRemoteStopped(child.GetId()) {
				if err := d.stopRemoteChild(d.ctx, id, child, scope); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func (d *Daemon) closeSession(id string) error { return d.closeSessionKeeping(id, false) }

// closeReopenable is closeSession for a close the user asked for, which
// reopenSession can undo.
func (d *Daemon) closeReopenable(id string) error { return d.closeSessionKeeping(id, true) }

func (d *Daemon) closeSessionKeeping(id string, reopenable bool) error {
	return d.closeSessionIf(id, reopenable, nil)
}

// closeSessionOf is closeSession for the lead of session id, parent of
// node, "" for this one. It is errNotLed once the session has left its team.
func (d *Daemon) closeSessionOf(id, parent, node string) error {
	return d.closeSessionIf(id, false, func(def sessionstore.Definition) error {
		if def.ParentID != parent || def.ParentNodeID != node {
			return errNotLed
		}
		return nil
	})
}

// closeSessionIf closes session id unless allow, asked as the close begins,
// refuses it.
func (d *Daemon) closeSessionIf(id string, reopenable bool, allow func(sessionstore.Definition) error) error {
	lease, err := d.storeSessions().AcquireLease(d.ctx, id, sessionstore.LeaseClose)
	if err != nil {
		return err
	}
	defer lease.Release()

	rec, ok := d.storeSessions().Get(id)
	run, hasRun := d.storeSessions().Run(id)
	var rp sessionstore.RunPersist
	if hasRun {
		rp = run.Persist()
	}
	s, live := d.sessions.get(id)
	if !ok && !hasRun && !live {
		return fmt.Errorf("%w %q", errUnknownSession, id)
	}

	var root string
	var closeWT *protocol.Worktree
	var sbMode string
	if ok {
		root = rec.Place.Project
		closeWT = proto.CloneOf(rec.Place.Worktree)
		if closeWT == nil || closeWT.GetPath() == "" {
			closeWT = proto.CloneOf(rec.Def.Request.GetWorktree())
		}
		sbMode = rec.Def.Sandbox
	}
	if hasRun {
		if root == "" {
			root = rp.Place.Project
		}
		if closeWT == nil || closeWT.GetPath() == "" {
			closeWT = proto.CloneOf(rp.Place.Worktree)
		}
		if sbMode == "" {
			sbMode = rp.Launch.Sandbox
		}
	}
	if live {
		info := s.Info()
		root = info.GetProject()
		if w := info.GetWorktree(); w != nil && w.GetPath() != "" {
			closeWT = proto.CloneOf(w)
		}
	}
	if closeWT == nil || closeWT.GetPath() == "" {
		closeWT = linkedWorktreeForPath(root)
	}
	wtRepo := closeWT.GetRepo()
	wtPath := closeWT.GetPath()

	// Fail closed: persist sandbox taint BEFORE deleting the durable record.
	if sbMode != "" {
		if err := d.persistSandboxedCheckout(wtPath, root); err != nil {
			return fmt.Errorf("close session: persist sandbox taint: %w", err)
		}
	}

	if ok || hasRun {
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			if allow != nil {
				def := rp.Launch
				if rec, ok := tx.Record(id); ok {
					def = rec.Def
				}
				if err := allow(def); err != nil {
					return err
				}
			}
			return tx.MarkClosing(lease)
		}); err != nil {
			return err
		}
	}
	if live {
		endClose := d.beginSwitchClose(id, protocol.TimeOf(s.Info().GetStartedAt()).UnixNano())
		defer endClose()
	}

	endedOnTransportLoss := hasRun && run.EndedOnTransportLoss()
	running := live && s.Info().GetState() != protocol.StateExited // before the close ends it
	if live {
		_ = s.Close()
		d.waitSessionCleanup(s)
		if s.TransportLost() && hasRun && (rp.Exec.RunID != "" || rp.Exec.CodexRunID != "") {
			if err := d.closeUnattachedCores(id, rp); err != nil {
				return err
			}
		}
	} else if hasRun && (rp.Exec.RunID != "" || rp.Exec.CodexRunID != "") {
		if err := d.closeUnattachedCores(id, rp); err != nil {
			return err
		}
	}

	parentInfo, _ := d.storeSessions().Info(id, s)
	if err := d.closeSessionChildren(id, parentInfo); err != nil {
		return err
	}
	if d.agentUI != nil {
		d.agentUI.CloseSession(id)
	}
	var closed closedSession
	if reopenable {
		closed, reopenable = d.closedCopy(id, s)
	}
	var led []string
	deleted := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		led = tx.LedBy(id)
		return tx.DeleteSession(lease)
	})
	if err := deleted; err != nil {
		d.log.Warn("closed session not deleted from the store", "session", id, "err", err)
	} else {
		d.log.Info("session closed", "id", id, "running", running, "undoable", reopenable)
		if reopenable {
			d.closed.add(closed)
		}
	}
	d.deleteSessionRequestEnv(id)
	if live {
		d.sessions.remove(id)
	}
	if deleted == nil {
		d.leadDeleted(id, led)
		d.unarchiveDeleted(id) // once it is listed no more, or it would show again
	}

	runSessionClose := false
	var occGen uint64
	if closeWT != nil && closeWT.GetPath() != "" && closeWT.GetRepo() != "" {
		if !d.hasSessionInWorktree(closeWT.GetPath()) && !d.worktreeSandboxed(closeWT.GetPath()) {
			runSessionClose = true
			occGen = d.worktreeHooks.occupancyGen(closeWT.GetPath())
		}
	}

	if !live && ok && !endedOnTransportLoss {
		d.publishPluginSession(plugin.TopicSessionEnded, func() *protocol.SessionInfo {
			info := d.synthesizeStoppedInfo(rec, d.agents())
			if info == nil {
				info = &protocol.SessionInfo{}
			}
			info.Id, info.State, info.Status = id, protocol.StateExited, ""
			info.Busy, info.Idle, info.StatusAt, info.Approval = false, false, nil, nil
			return info
		})
	}
	if sbMode != "" && d.plugins != nil {
		d.plugins.RefreshBackgroundSandboxFloors()
	}

	d.dropCheckpoints(id, root, wtRepo)
	d.invalidatePriorSegments(id)
	d.forgetSwitchClose(id)
	d.live.forget(id)
	d.mods.forget(id)
	d.removeLiveToken(id)
	d.removeHookToken(id)
	d.sessionInst.delete(id)
	d.removeSessionInstructionsDir(id)
	d.releaseMCPLease(id)
	d.projectAgents.removeTokenFile(id)
	d.loggedCommands.forget(id)
	d.forgetHost(id)
	d.links.forget(id)
	if err := d.projectAgents.messages.remove(id); err != nil {
		d.log.Warn("agent inbox could not be removed", "session", id, "err", err)
	}
	if runSessionClose {
		closedSess := s
		waitSessionEnd := func(ctx context.Context) error {
			if closedSess != nil {
				done := d.pendingSessionCleanup(id)
				if done != nil {
					select {
					case <-done:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			return d.hookRuns.waitSession(ctx, id)
		}
		d.worktreeHooks.startSessionClose(d, closeWT, id, occGen, waitSessionEnd)
	}
	return nil
}

// sleepSession stops the program of session id while its agent rests, keeping
// the session stopped to resume its conversation when next attached.
func (d *Daemon) sleepSession(id string) (*protocol.SessionInfo, error) {
	lease, err := d.storeSessions().AcquireLease(d.ctx, id, sessionstore.LeaseSleep)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	s, live := d.sessions.get(id)
	if live {
		if info := s.Info(); info.GetState() == protocol.StateRunning && info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
			ctx := d.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			if err := d.checkOMPRPCSettled(ctx, id); err != nil {
				return nil, fmt.Errorf("session %q is not resting: %w", id, err)
			}
		}
	}
	if !live || !d.storeSessions().HasRecord(id) {
		return nil, fmt.Errorf("session %q is not running", id)
	}
	info := s.Info()
	if why := restless(s, info, d.childAtWork(id), resumable(info) || d.acpSessionResumable(id)); why != "" {
		return nil, fmt.Errorf("session %q is not resting: %s", id, why)
	}

	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.MarkStopping(lease, true)
	}); err != nil {
		return nil, err
	}
	stopped, err := d.endStopping(lease, s)
	if err != nil {
		return nil, err
	}
	d.log.Info("session asleep", "id", id, "agent", info.GetAgent())
	return stopped, nil
}

// stopTeamChat stops session id, which the user put in the team of session
// parent, for that lead. The chat is the user's: it leaves the team and stays,
// stopped, with those it leads, to go on when next attached. It is errNotLed
// once it has left the team.
func (d *Daemon) stopTeamChat(id, parent string) error {
	lease, err := d.storeSessions().AcquireLease(d.ctx, id, sessionstore.LeaseSleep)
	if err != nil {
		return err
	}
	defer lease.Release()

	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		if rec, ok := tx.Record(id); !ok || rec.Def.ParentID != parent || rec.Def.ParentNodeID != "" {
			return errNotLed
		}
		if _, _, err := tx.SetParent(id, ""); err != nil {
			return err
		}
		return tx.MarkStopping(lease, true)
	}); err != nil {
		return err
	}
	d.leadChanged(id) // before it ends, which its lead asked for
	s, _ := d.sessions.get(id)
	if _, err := d.endStopping(lease, s); err != nil {
		return err
	}
	d.log.Info("chat stopped by its lead", "id", id, "lead", parent)
	return nil
}

// endStopping ends the program of the session of lease, marked as stopping,
// and keeps its record. s is its instance, nil for none.
func (d *Daemon) endStopping(lease *sessionstore.Lease, s *session.Session) (*protocol.SessionInfo, error) {
	id := lease.SessionID()
	if s != nil {
		info := s.Info()
		if title, autoTitle := info.GetTitle(), info.GetAutoTitle(); title != "" || autoTitle != "" {
			d.storeSessions().SetTitles(id, func(m *sessionstore.Meta) bool {
				changed := false
				if title != "" && m.Title != title {
					m.Title = title
					changed = true
				}
				if autoTitle != "" && m.AutoTitle != autoTitle {
					m.AutoTitle = autoTitle
					changed = true
				}
				return changed
			})
		}
	}
	run, hasRun := d.storeSessions().Run(id)
	if d.agentUI != nil {
		d.agentUI.CloseSession(id)
	}
	d.sessions.remove(id)

	if s != nil {
		_ = s.Close()
		d.waitSessionCleanup(s)
	}
	if hasRun && (s == nil || s.TransportLost()) {
		if rp := run.Persist(); rp.Exec.RunID != "" || rp.Exec.CodexRunID != "" {
			if err := d.closeUnattachedCores(id, rp); err != nil {
				return nil, err
			}
		}
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.EndRun(id, nil, lease, sessionstore.EndRunOpts{ClearRestore: true})
	}); err != nil {
		return nil, err
	}
	d.endSessionSecrets(id)
	d.live.forget(id)

	rec, ok := d.storeSessions().Get(id)
	if !ok {
		return nil, fmt.Errorf("%w %q", errUnknownSession, id)
	}
	stoppedInfo := d.synthesizeStoppedInfo(rec, d.agents())
	d.publishPluginSession(plugin.TopicSessionSlept, func() *protocol.SessionInfo { return proto.CloneOf(stoppedInfo) })
	return proto.CloneOf(stoppedInfo), nil
}

// resumeSession restarts an exited or stopped session in place under
// LeaseResume. One that closed meanwhile stays closed; see reopenSession.
func (d *Daemon) resumeSession(ctx context.Context, id string) (*session.Session, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseResume)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	return d.resumeSessionWithLease(ctx, lease)
}

func (d *Daemon) resumeSessionWithLease(ctx context.Context, lease *sessionstore.Lease) (*session.Session, error) {
	id := lease.SessionID()
	s, live := d.sessions.get(id)
	var info *protocol.SessionInfo
	if live {
		info = s.Info()
		if info.GetState() != protocol.StateExited {
			return s, nil
		}
		d.waitSessionCleanup(s)
	}
	rec, kept := d.storeSessions().Get(id)
	transitionedToStopped := false
	if live {
		if !kept {
			return nil, fmt.Errorf("session %q has no saved launch to resume", id)
		}
		if title, autoTitle := info.GetTitle(), info.GetAutoTitle(); title != "" || autoTitle != "" {
			d.storeSessions().SetTitles(id, func(m *sessionstore.Meta) bool {
				changed := false
				if title != "" && m.Title != title {
					m.Title = title
					changed = true
				}
				if autoTitle != "" && m.AutoTitle != autoTitle {
					m.AutoTitle = autoTitle
					changed = true
				}
				return changed
			})
		}
		if tp := s.TranscriptPath(); tp != "" && tp != rec.Conv.TranscriptPath {
			if run, ok := d.storeSessions().Run(id); ok {
				convID := cmp.Or(info.GetConversationId(), rec.Conv.ConversationID)
				_, _ = d.storeSessions().RunBindConversation(run, sessionstore.ConversationUpdate{
					ConversationID: &convID,
					TranscriptPath: &tp,
				})
			}
		}
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.EndRun(id, nil, lease, sessionstore.EndRunOpts{})
		}); err != nil {
			return nil, err
		}
		d.sessions.remove(id)
		_ = s.Close()
		d.endSessionSecrets(id)
		d.live.forget(id)
		if updated, ok := d.storeSessions().Get(id); ok {
			rec = updated
		}
		transitionedToStopped = true
	} else if !kept {
		return nil, fmt.Errorf("unknown session %q", id)
	}

	var resumed *session.Session
	var err error
	req := d.withSessionRequestEnv(id, rec.Def.Request)
	if nodeID := cmp.Or(rec.Def.Request.GetNodeId(), rec.Def.NodeID); config.IsSSHNodeID(nodeID) {
		if !d.isDirectSSH(nodeID) {
			err = fmt.Errorf("SSH host %q is no longer available in direct SSH mode", nodeID)
		} else {
			resumed, err = d.startDirectSSHSessionWithLease(ctx, lease, req, rec.Def.ParentID)
		}
	} else {
		resumed, err = d.startSessionWithLease(ctx, lease, req, rec.Def.ParentID, rec.Def.ParentNodeID, "")
	}
	if err != nil {
		if transitionedToStopped {
			d.pokeStatus()
		}
		return nil, err
	}
	d.pokeStatus()
	return resumed, nil
}

func restless(s *session.Session, info *protocol.SessionInfo, child, canResume bool) string {
	switch {
	case info.GetState() != protocol.StateRunning:
		return "not running"
	case info.GetConversationId() == "" || !canResume:
		return "no conversation to resume"
	case protocol.AtWork(info.GetStatus()) || info.GetBusy():
		return "at work"
	case info.GetApproval() != nil || info.GetDialog() != nil || info.GetStatus() == protocol.AgentWaiting:
		return "waiting on the user"
	case slices.ContainsFunc(info.GetTasks(), (*protocol.BackgroundTask).GetRunning):
		return "a background task runs"
	case s.SubagentsWorking():
		return "a subagent works"
	case child:
		return "a session it started works"
	case s.Watched():
		return "attached"
	}
	return ""
}

// childAtWork reports whether an agent in the team of session id runs and is
// at work.
func (d *Daemon) childAtWork(id string) bool {
	for _, rec := range d.storeSessions().AllRecords() {
		if rec.Def.ParentID != id {
			continue
		}
		if s, ok := d.sessions.get(rec.ID); ok {
			if info := s.Info(); info.GetState() == protocol.StateRunning && (protocol.AtWork(info.GetStatus()) || info.GetBusy()) {
				return true
			}
		}
	}
	return false
}

func resumable(info *protocol.SessionInfo) bool {
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		return true
	}
	if info.GetHeadless() || len(info.GetCommand()) == 0 {
		return false
	}
	entry, ok := agentreg.Native(info.GetAgent(), info.GetCommand()[0])
	_, launches := entry.Driver.(agent.Launcher)
	_, logs := entry.Driver.(agent.Logs)
	return ok && launches && logs
}

func (d *Daemon) execOriginForRun(run *sessionstore.Run) sessionstore.ExecOrigin {
	if run == nil {
		return sessionstore.ExecOrigin{}
	}
	rp := run.Persist()
	return sessionstore.ExecOrigin{
		SandboxFloor: rp.Launch.Sandbox,
		ParentID:     rp.Launch.ParentID,
		ParentNodeID: rp.Launch.ParentNodeID,
	}
}

// bindProcessHooks wires pure stdlib OnProcessDown / OnProcessUp callbacks on
// spec so *Exec generations track the exact OS process lifetime across start,
// in-place Session.Restart (D1), and exit (D3).
func (d *Daemon) onSessionReportedChanged(sessionID string, controlsChanged bool) {
	d.live.notifyChanged(sessionID)
	if controlsChanged {
		d.pokeStatus()
	}
}

func (d *Daemon) bindProcessHooks(spec *session.Spec, run *sessionstore.Run) {
	if spec == nil {
		return
	}
	if spec.OnReportedChanged == nil && spec.ID != "" {
		id := spec.ID
		spec.OnReportedChanged = func(controlsChanged bool) {
			d.onSessionReportedChanged(id, controlsChanged)
		}
	}
	if spec.MaxDetachedLogBytes <= 0 {
		spec.MaxDetachedLogBytes = d.maxDetachedLogBytes()
	}
	if run == nil {
		return
	}
	spec.OnProcessDown = func() {
		d.storeSessions().EndRunExec(run, sessionstore.ErrExecEnded)
	}
	spec.OnProcessUp = func(_ int) {
		rp := run.Persist()
		scope := sessionstore.ScopeBootstrap
		rotateTokens := false
		if rp.Phase == sessionstore.PhaseLive {
			scope = sessionstore.ScopeLive
			rotateTokens = true
		}
		exec, err := d.storeSessions().BeginExec(run, scope, rp.Exec.RunID, d.execOriginForRun(run))
		if err != nil || exec == nil {
			return
		}
		if rotateTokens {
			d.rotateSessionTokensForExec(run.SessionID(), exec.Ref())
		} else {
			d.bindSessionTokensToExec(run.SessionID(), exec.Ref())
		}
	}
}

func (d *Daemon) codexWriteAhead(run *sessionstore.Run) func(string) error {
	return func(runID string) error {
		accepted, err := d.storeSessions().RunSetExec(run, func(ex *sessionstore.ExecState) {
			ex.CodexRunID = runID
		})
		if err != nil {
			return err
		}
		if !accepted {
			return fmt.Errorf("session %q no longer starting or live", run.SessionID())
		}
		return nil
	}
}

type journaledSpawn[P interface{ Close() error }] struct {
	d     *Daemon
	run   *sessionstore.Run
	spawn func(context.Context, session.SpawnRequest) (P, error)
	pid   *int
}

func journalSpawn[P interface{ Close() error }](d *Daemon, run *sessionstore.Run, spawn func(context.Context, session.SpawnRequest) (P, error)) journaledSpawn[P] {
	return journaledSpawn[P]{d: d, run: run, spawn: spawn}
}

func (d *Daemon) sessionSpawner(run *sessionstore.Run, runDir string) session.Spawner {
	var meta corewire.Metadata
	spawner := session.NewCoreSpawner(d.coreBinary, runDir, "session", func(m corewire.Metadata) { meta = m })
	j := journalSpawn(d, run, spawner.Spawn)
	j.pid = &meta.AgentPID
	return j
}

func (j journaledSpawn[P]) Spawn(ctx context.Context, req session.SpawnRequest) (P, error) {
	var zero P
	d := j.d
	run := j.run
	if run == nil {
		var ok bool
		run, ok = d.storeSessions().Run(req.SessionID)
		if !ok {
			return zero, fmt.Errorf("session %q no longer starting or live", req.SessionID)
		}
	}
	rp := run.Persist()
	restart := rp.Exec.RunID != req.RunID
	if rp.Phase != sessionstore.PhaseStarting && rp.Phase != sessionstore.PhaseLive {
		return zero, fmt.Errorf("session %q no longer starting or live", req.SessionID)
	}
	if restart {
		// Retire any previous Exec before write-ahead persisting the replacement RunID.
		d.storeSessions().EndRunExec(run, sessionstore.ErrExecSuperseded)
		// COW write-ahead: transition Run to PhaseStarting with next RunID
		// before spawning; disk succeeds before memory updates (zero manual unjournal).
		accepted, err := d.storeSessions().RunSetPhaseAndExec(run, sessionstore.PhaseStarting, func(ex *sessionstore.ExecState) {
			ex.RunID = req.RunID
		})
		if err != nil {
			return zero, err
		}
		if !accepted {
			return zero, fmt.Errorf("session %q no longer starting or live", req.SessionID)
		}
	}
	proc, err := j.spawn(ctx, req)
	if err != nil || !restart {
		return proc, err
	}
	var pid int
	if j.pid != nil {
		pid = *j.pid
	}
	accepted, err := d.storeSessions().RunSetPhaseAndExec(run, sessionstore.PhaseLive, func(ex *sessionstore.ExecState) {
		if pid != 0 {
			ex.AgentPID = pid
		}
	})
	if err != nil {
		_ = proc.Close()
		return zero, err
	}
	if !accepted {
		_ = proc.Close()
		return zero, fmt.Errorf("session %q changed during restart", req.SessionID)
	}
	return proc, nil
}
