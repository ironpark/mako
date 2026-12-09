package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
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

// openOMPTreeFork resumes a native fork whose sidecar has already released its lease.
func (d *Daemon) openOMPTreeFork(ctx context.Context, source *sessionstore.Record, conversationID, file string) (*session.Session, error) {
	req := proto.CloneOf(source.Def.Request)
	req.NodeId, req.Name, req.ParentSessionId, req.Prompt = "", "", "", ""
	req.Devices = nil // The source keeps its device leases.
	req.Project = source.Place.Project
	id := newSessionID()
	seed := sessionstore.Record{
		ID: id,
		Def: sessionstore.Definition{
			Request:      req,
			NodeID:       d.config().NodeID,
			Agent:        req.GetAgent(),
			Profile:      req.GetProfile(),
			Protocol:     agentspec.ProtocolOMPRPC,
			Headless:     true,
			Sandbox:      source.Def.Sandbox,
			PinnedRepo:   cloneStringPtr(source.Def.PinnedRepo),
			PinnedRemote: cloneStringPtr(source.Def.PinnedRemote),
		},
		Place: sessionstore.Place{
			Project: req.GetProject(),
		},
		Conv: sessionstore.Conversation{
			ConversationID:        conversationID,
			TranscriptPath:        file,
			OMPTranscriptExpected: true,
		},
	}
	verifyInfo := sessionstore.SynthesizeStoppedInfo(&seed, d.config().NodeID)
	if err := transcript.Verify(verifyInfo, file); err != nil {
		return nil, fmt.Errorf("verify forked OMP conversation: %w", err)
	}
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.SeedRecord(lease, seed)
		return err
	}); err != nil {
		return nil, err
	}
	s, err := d.startSessionWithLease(ctx, lease, req, "", "", "")
	if err != nil {
		_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.DeleteSession(lease)
		})
		return nil, err
	}
	return s, nil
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
			info.ParentSessionId = rec.Def.ParentID
			info.ParentNodeId = rec.Def.ParentNodeID
		} else if rp, ok := d.storeSessions().RunPersist(info.GetId()); ok {
			info.ParentSessionId = rp.Launch.ParentID
			info.ParentNodeId = rp.Launch.ParentNodeID
		}
	}
	sortByStart(out)
	for _, info := range out {
		d.withHead(info)
	}
	return out
}

// listSessionsForCaller returns this daemon's sessions visible to the caller,
// filtering out node-local SSH host ("ssh:*") sessions whenever fromPeer is true.
func (d *Daemon) listSessionsForCaller(fromPeer bool) []*protocol.SessionInfo {
	all := d.listSessions()
	if !fromPeer {
		return all
	}
	out := make([]*protocol.SessionInfo, 0, len(all))
	for _, info := range all {
		if !config.IsSSHNodeID(info.GetNodeId()) {
			out = append(out, info)
		}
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
		wtPath = linkedWorktreeForPath(info.GetProject()).GetPath()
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

func (d *Daemon) setSandboxSeed(id, mode string) {
	if id == "" || mode == "" {
		return
	}
	d.auxMu.Lock()
	if d.sandboxSeeds == nil {
		d.sandboxSeeds = map[string]string{}
	}
	d.sandboxSeeds[id] = mode
	d.auxMu.Unlock()
}

func (d *Daemon) takeSandboxSeed(id string) string {
	d.auxMu.Lock()
	seed := d.sandboxSeeds[id]
	delete(d.sandboxSeeds, id)
	d.auxMu.Unlock()
	return seed
}

func (d *Daemon) clearSandboxSeed(id string) {
	d.auxMu.Lock()
	delete(d.sandboxSeeds, id)
	d.auxMu.Unlock()
}

func (d *Daemon) openSession(ctx context.Context, req *protocol.OpenSession) (*session.Session, error) {
	parent, name, rawPrompt := req.GetParentSessionId(), req.GetName(), req.GetPrompt()
	prompt := rawPrompt
	req = proto.CloneOf(req)
	req.ParentSessionId, req.Name, req.Prompt = "", "", ""
	parentSandbox := sandboxFloorOf(ctx)
	if parent != "" {
		if _, ok := d.sessions.get(parent); !ok {
			return nil, fmt.Errorf("unknown session %q", parent)
		}
		pmode, pknown := d.storeSessions().Sandbox(parent)
		if !pknown {
			return nil, fmt.Errorf("unknown parent session %q: cannot determine sandbox", parent)
		}
		parentSandbox = agentspec.InheritedSandbox(parentSandbox, pmode)
		if d.supportsAgentMCP(req.GetAgent(), req.GetProfile(), d.agents()) {
			prompt = projectTaskPrompt(parent, prompt)
		} else if prompt != "" {
			prompt = fmt.Sprintf("[Mako project task: parent session %s.]\n\n%s", parent, prompt)
		}
	}
	if (len(req.GetArgs()) > 0 || req.Yolo != nil || req.GetModel() != "" || req.GetEffort() != "" || req.GetOmpAcp()) && (hopsOf(ctx) > 0 || peerOf(ctx) != "") {
		ctx = withPeerLaunchArgs(ctx)
	}
	if err := d.preflightLaunch(ctx, req, parentSandbox); err != nil {
		return nil, err
	}
	d.maybeGenerateBranchSlug(ctx, req, rawPrompt)
	s, err := d.startSessionAs(ctx, newSessionID(), req, parent)
	if err != nil {
		return nil, err
	}
	if name != "" {
		if _, err := d.renameSession(s.ID(), name); err != nil {
			return nil, fmt.Errorf("session %s started but could not be named: %w", s.ID(), err)
		}
	}
	d.maybeGenerateSessionTitle(ctx, s, name, rawPrompt)
	if prompt != "" {
		if err := d.sendInitialPrompt(s, parent, prompt); err != nil {
			return nil, fmt.Errorf("session %s started but initial prompt could not be sent: %w", s.ID(), err)
		}
	}
	return s, nil
}

func (d *Daemon) preflightLaunch(ctx context.Context, req *protocol.OpenSession, inherited string) error {
	launch, err := recordResolveLaunch(nil, req, req.GetEnv(), d.agents())
	if err != nil {
		return err
	}
	launch.Sandbox = agentspec.InheritedSandbox(inherited, launch.Sandbox)
	return d.checkLaunch(ctx, agentspec.Target(req.GetAgent(), req.GetProfile()), launch)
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
			perr = b.sendUserPrompt(d.ctx, prompt)
		} else {
			perr = b.sendPrompt(d.ctx, prompt)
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
	go d.deliverInitialPrompt(s, prompt)
	return nil
}

const (
	initialPromptPoll       = 100 * time.Millisecond
	initialPromptIdleSettle = 400 * time.Millisecond
	initialPromptPasteQuiet = 800 * time.Millisecond
	initialPromptQuiet      = 1500 * time.Millisecond
	initialPromptShellQuiet = 400 * time.Millisecond
	initialPromptTimeout    = 2 * time.Minute
)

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
			if err := s.Send(prompt, []byte{'\r'}); err != nil {
				d.log.Warn("initial prompt: not typed", "session", s.ID(), "err", err)
			}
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

func projectTaskPrompt(parent, prompt string) string {
	return projectTaskPromptFromNode(parent, "", prompt)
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
	if nodeID := cmp.Or(rec.Def.Request.GetNodeId(), rec.Def.NodeID); config.IsSSHNodeID(nodeID) {
		if !d.isDirectSSH(nodeID) {
			return nil, fmt.Errorf("SSH host %q is no longer available in direct SSH mode", nodeID)
		}
		return d.startDirectSSHSessionWithLease(ctx, lease, rec.Def.Request, rec.Def.ParentID)
	}
	return d.startSessionWithLease(ctx, lease, rec.Def.Request, rec.Def.ParentID, rec.Def.ParentNodeID, "")
}

func resolveOpenLaunch(req *protocol.OpenSession, env map[string]string, configured map[string]agentspec.Agent) (agentspec.Launch, error) {
	return agentspec.ResolveWith(req.GetAgent(), req.GetProfile(), req.GetArgs(), env, agentspec.ResolveOptions{
		Model:   req.GetModel(),
		Effort:  req.GetEffort(),
		Yolo:    req.Yolo,
		WorkDir: req.GetProject(),
		OmpAcp:  req.GetOmpAcp(),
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
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	return d.startSessionWithLease(ctx, lease, req, parent, parentNode, owner)
}

// startSessionWithLease executes a serialized session launch under lease.
// Lock order: Lease -> homeGate -> commitMu -> Store.mu.
func (d *Daemon) startSessionWithLease(ctx context.Context, lease *sessionstore.Lease, req *protocol.OpenSession, parent, parentNode, owner string) (_ *session.Session, err error) {
	id := lease.SessionID()
	if s, err := d.waitSessionCleanupByID(ctx, id); s != nil || err != nil {
		return s, err
	}
	// If boot recovery left an unresolved core-backed Run for id, refuse
	// starting a duplicate process. Coreless Runs from a prior daemon instance
	// cannot outlive daemon exit, so clear them cleanly before starting.
	if rp, hasRun := d.storeSessions().RunPersist(id); hasRun {
		if live, ok := d.sessions.get(id); ok {
			return live, nil
		}
		if rp.Exec.RunID != "" || rp.Exec.CodexRunID != "" || rp.Exec.DialsEndpoint() {
			return nil, d.unresolvedIntentError(id, string(rp.Phase))
		}
		if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.EndRun(id, nil, lease, sessionstore.EndRunOpts{})
		}); err != nil {
			return nil, err
		}
	}

	req = proto.CloneOf(req)
	env := req.GetEnv()
	project := strings.TrimSpace(req.GetProject())
	if project == "" {
		project, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
	} else {
		project = fsutil.ExpandHome(project)
		if !filepath.IsAbs(project) {
			if home, herr := os.UserHomeDir(); herr == nil && home != "" {
				project = filepath.Join(home, project)
			}
		}
		project, err = filepath.Abs(project)
		if err != nil {
			return nil, err
		}
	}
	if real, err := filepath.EvalSymlinks(project); runtime.GOOS == "windows" && err == nil && strings.EqualFold(real, project) {
		project = real
	}
	req.Project = project
	configured := d.agents()

	prior, resumed := d.storeSessions().Get(id)
	inherited := sandboxFloorOf(ctx)
	priorParentID := ""
	priorParentNodeID := ""
	if resumed {
		priorParentID = prior.Def.ParentID
		priorParentNodeID = prior.Def.ParentNodeID
	}
	if parentID := cmp.Or(priorParentID, parent); parentID != "" {
		pluginParent := (owner != "" || resumed) && strings.HasPrefix(parentID, plugin.ParentOf(""))
		localParent := !pluginParent && parentNode == "" && (!resumed || priorParentNodeID == "")
		if localParent {
			pmode, pknown := d.storeSessions().Sandbox(parentID)
			if !pknown {
				if !resumed {
					d.clearSandboxSeed(id)
					return nil, fmt.Errorf("unknown parent session %q: cannot determine sandbox", parentID)
				}
			} else {
				inherited = agentspec.InheritedSandbox(inherited, pmode)
			}
		}
	}
	if seed := d.takeSandboxSeed(id); seed != "" {
		inherited = agentspec.InheritedSandbox(inherited, seed)
	}
	if isAutoRestoring(ctx) && !resumed {
		return nil, fmt.Errorf("session %q was removed before auto-restore", id)
	}

	launch, err := recordResolveLaunch(prior, req, env, configured)
	if err != nil {
		return nil, err
	}
	if resumed {
		if isSwitching(ctx) {
			launch.Sandbox = ratchetSwitchSandbox(prior.Def.Sandbox, launch.Sandbox)
		} else {
			launch.Sandbox = prior.Def.Sandbox
		}
	}
	launch.Sandbox = agentspec.InheritedSandbox(inherited, launch.Sandbox)

	if err := d.checkLaunch(ctx, agentspec.Target(req.GetAgent(), req.GetProfile()), launch); err != nil {
		return nil, err
	}
	if launch.Sandbox != "" {
		if err := d.checkSandbox(id, req.GetAgent(), &launch, sandboxRoots(project, d.projectDirs(project))); err != nil {
			return nil, err
		}
	}

	// Acquire per-agent homeGate.RLock from target resolution through start
	// completion (released before Lease.Release; closes #187-2).
	homeGate, err := d.storeSessions().AcquireHomeRead(ctx, req.GetAgent(), id)
	if err != nil {
		return nil, err
	}
	defer homeGate.Release()

	if len(req.GetDevices()) > 0 {
		defer func() {
			if err != nil {
				d.releaseSession(id)
			}
		}()
		lent, err := d.deviceEnv(ctx, id, req.GetDevices())
		if err != nil {
			return nil, err
		}
		env = maps.Clone(env)
		if env == nil {
			env = map[string]string{}
		}
		maps.Copy(env, lent)
		for k, v := range lent {
			launch.SetEnv(k, v)
		}
	}
	sandboxHome, err := d.withSandboxHome(req.GetAgent(), &launch)
	if err != nil {
		return nil, err
	}

	var createdWorktree *protocol.Worktree
	var pendingSetup *gitops.PendingSetup
	startedOK := false
	if w := req.GetWorktree(); w != nil && w.GetPath() == "" {
		wtCtx, cancel := context.WithTimeout(ctx, gitops.WorktreeTimeout)
		var trusted gitops.HookTrust
		if launch.Sandbox == "" && d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		made, err := gitops.AddWorktree(wtCtx, project, gitops.NewWorktree{
			Branch:     w.GetBranch(),
			Suggest:    w.GetSuggest(),
			Start:      cmp.Or(w.GetStart(), w.GetBase()),
			Base:       w.GetBase(),
			Trusted:    trusted,
			SetupAsync: w.SetupAsync,
		})
		cancel()
		if err != nil {
			var preserved *gitops.WorktreePreservedError
			if errors.As(err, &preserved) && preserved.Made.Path != "" && d.promotions != nil {
				tok := preserved.Made.Token
				if tok == "" {
					tok, _ = gitops.NewPromotionToken()
				}
				if tok != "" {
					_ = d.promotions.Put(PromotionEntry{
						Token:          tok,
						SessionID:      id,
						Repo:           preserved.Made.Repo,
						SourceProject:  project,
						WorktreePath:   preserved.Made.Path,
						DestProject:    preserved.Made.Path,
						Branch:         preserved.Made.Branch,
						BaseOID:        preserved.Made.BaseOID,
						BootstrapFiles: preserved.Made.BootstrapFiles,
						Phase:          PromoOrphaned,
						OrphanReason:   fmt.Sprintf("worktree bootstrap failed; preserved (%v)", err),
					})
				}
			}
			return nil, err
		}
		w.Repo, w.Path, w.Branch, w.SkippedHooks = made.Repo, made.Path, made.Branch, made.SkippedHooks
		w.Base = made.Base
		if w.GetStart() == "" && made.Start != w.GetBase() {
			w.Start = made.Start
		}
		req.Project = w.GetPath()
		launch.Dir = req.Project
		pendingSetup = made.PendingSetup
		createdWorktree = proto.CloneOf(w)
		createdMade := made
		defer func() {
			if !startedOK && createdWorktree != nil {
				rmCtx, rmCancel := context.WithTimeout(context.Background(), gitops.RemoveWorktreeTimeout)
				defer rmCancel()
				_ = d.worktreeHooks.cancelAndWait(rmCtx, createdWorktree.GetPath())
				_, rmErr := gitops.Retire(rmCtx, gitops.RetireTarget{
					Repo:           createdMade.Repo,
					WorktreePath:   createdMade.Path,
					Branch:         createdMade.Branch,
					BaseOID:        createdMade.BaseOID,
					Token:          createdMade.Token,
					BootstrapFiles: createdMade.BootstrapFiles,
				}, gitops.RetireAllow{})
				if rmErr != nil {
					d.log.Warn("retaining freshly created worktree as orphaned after session start error",
						"path", createdWorktree.GetPath(), "err", rmErr)
					tok := createdMade.Token
					if tok == "" {
						tok, _ = gitops.NewPromotionToken()
					}
					if tok != "" && d.promotions != nil {
						_ = d.promotions.Put(PromotionEntry{
							Token:          tok,
							SessionID:      id,
							Repo:           createdMade.Repo,
							SourceProject:  project,
							WorktreePath:   createdMade.Path,
							DestProject:    createdWorktree.GetPath(),
							Branch:         createdMade.Branch,
							BaseOID:        createdMade.BaseOID,
							BootstrapFiles: createdMade.BootstrapFiles,
							Phase:          PromoOrphaned,
							OrphanReason:   fmt.Sprintf("session start failed; worktree preserved (%v)", rmErr),
						})
					}
				} else {
					d.worktreeHooks.forgetStatus(createdWorktree.GetPath())
				}
			}
		}()
	}

	if launch.Sandbox != "" {
		if err := d.persistSandboxedCheckout(req.GetWorktree().GetPath(), req.GetProject()); err != nil {
			return nil, err
		}
		if wtRoot := cmp.Or(req.GetWorktree().GetPath(), linkedWorktreeForPath(req.GetProject()).GetPath()); wtRoot != "" {
			if err := d.worktreeHooks.cancelAndWait(ctx, wtRoot); err != nil {
				return nil, fmt.Errorf("waiting for worktree hooks before sandboxed launch: %w", err)
			}
		}
	}

	if req.GetWorktree().GetPath() != "" && len(launch.Command) > 1 {
		switch req.GetAgent() {
		case "codex":
			launch.Command = append([]string{launch.Command[0]}, stripFlagWithValue(launch.Command[1:], "-C", "--cd")...)
		case "pi", "omp":
			launch.Command = append([]string{launch.Command[0]}, stripFlagWithValue(launch.Command[1:], "--cwd", "-C")...)
		}
	}

	extraDirs := d.projectDirs(req.GetProject())
	if !launch.IsACP() {
		launch.Command = withProjectDirs(req.GetAgent(), launch.Command, extraDirs)
	}

	previous, existed := d.storeSessions().Get(id)
	pluginID, installID, _ := plugin.ParseParentInstall(owner)
	var pinnedRepo, pinnedRemote *string
	var parentProject string
	var parentPinnedRepo, parentPinnedRemote *string
	if existed {
		parent = previous.Def.ParentID
		parentNode = previous.Def.ParentNodeID
		pluginID, installID = previous.Def.PluginID, previous.Def.PluginInstallID
		pinnedRepo = cloneStringPtr(previous.Def.PinnedRepo)
		pinnedRemote = cloneStringPtr(previous.Def.PinnedRemote)
	} else if parent != "" && parentNode == "" {
		if parentRec, ok := d.storeSessions().Get(parent); ok && parentRec.Def.PinnedRemote != nil {
			parentProject = parentRec.Place.Project
			parentPinnedRepo = cloneStringPtr(parentRec.Def.PinnedRepo)
			parentPinnedRemote = cloneStringPtr(parentRec.Def.PinnedRemote)
		}
	}
	var claimed map[string]bool
	if existed && previous.Conv.ConversationID == "" {
		claimed = d.storeSessions().ClaimedConversations(id)
	}

	if pinnedRemote == nil && parentPinnedRemote != nil && parentProject != "" && cleanPath(parentProject) == cleanPath(req.GetProject()) {
		pinnedRepo = parentPinnedRepo
		pinnedRemote = parentPinnedRemote
	}
	if pinnedRepo == nil || pinnedRemote == nil {
		_, repo, _, remote := gitops.Head(req.GetProject())
		if pinnedRepo == nil {
			pinnedRepo = &repo
		}
		if pinnedRemote == nil {
			pinnedRemote = &remote
		}
	}

	launchHasSecrets := hasConfiguredSecretRefs(req.GetAgent(), req.GetProfile(), env, configured)
	if err := d.resolveLaunchSecretsWith(ctx, req.GetAgent(), req.GetProfile(), env, configured, &launch); err != nil {
		return nil, err
	}

	d.setSessionEnv(id, parent, parentNode, req, &launch)
	if d.hookCommand != "" {
		if err := d.giveHookToken(id); err != nil {
			if _, isPreTool := agentreg.As[agent.PreToolHooks](req.GetAgent()); isPreTool {
				if gateErr := d.checkPreToolGateFailure(req.GetAgent(), req.GetProject(), fmt.Sprintf("failed to write hook token (%v)", err)); gateErr != nil {
					return nil, gateErr
				}
			}
			d.log.Warn("hooks: no token for the session", "id", id, "err", err)
		}
	}

	if existed && previous.Outbox.ForceFresh {
		ctx = switching(ctx)
	}
	if err := d.filterAutoRestoreAgentLaunch(ctx, id, req, &launch, previous); err != nil {
		return nil, err
	}

	// Build Launch Definition and Place for BeginRun.
	isOMPRPC := launch.Protocol == agentspec.ProtocolOMPRPC
	launchProto := launch.Protocol
	if launch.IsACP() {
		launchProto = agentspec.ProtocolACP
	}
	externalRemote := false
	if !launch.IsACP() && req.GetAgent() == "codex" {
		externalRemote = appserver.HasExternalRemoteFlag(launch.Command)
	}
	launchDef := sessionstore.Definition{
		Request:         proto.CloneOf(req),
		NodeID:          d.config().NodeID,
		Agent:           req.GetAgent(),
		Profile:         req.GetProfile(),
		Protocol:        launchProto,
		Headless:        launch.IsACP() || isOMPRPC,
		Sandbox:         launch.Sandbox,
		ParentID:        parent,
		ParentNodeID:    parentNode,
		PluginID:        pluginID,
		PluginInstallID: installID,
		PinnedRepo:      pinnedRepo,
		PinnedRemote:    pinnedRemote,
		ExternalRemote:  externalRemote,
	}
	launchPlace := sessionstore.Place{
		Project:  req.GetProject(),
		Worktree: proto.CloneOf(req.GetWorktree()),
	}
	if existed && previous.Place.PromotionToken != "" &&
		previous.Place.Worktree.GetPath() != "" &&
		previous.Place.Worktree.GetPath() == launchPlace.Worktree.GetPath() {
		launchPlace.PromotionToken = previous.Place.PromotionToken
	}

	if launch.IsACP() {
		s, err := d.startACPSession(ctx, lease, launchDef, launchPlace, req, &launch, previous, existed, extraDirs, sandboxHome)
		if err != nil {
			return nil, err
		}
		startedOK = true
		if pendingSetup != nil && launch.Sandbox == "" {
			d.worktreeHooks.startSetup(d, *pendingSetup)
		}
		if existed && previous.Outbox.PendingHandoff != "" {
			if d.deliverSessionNotice(d.ctx, s, previous.Outbox.PendingHandoff) {
				d.clearPendingHandoff(id, previous.Outbox.PendingHandoff)
			}
		}
		return s, nil
	}

	var conversationID, transcriptPath string
	var rpcTarget ompRPCResumeTarget
	if isOMPRPC {
		fresh := isSwitching(ctx)
		rpcTarget, err = prepareOMPRPCLaunch(&launch, previous, existed && !fresh, fresh)
	} else {
		conversationID, transcriptPath, err = d.conversationFor(ctx, req, &launch, previous, existed, claimed)
	}
	if err != nil {
		return nil, err
	}

	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}

	var initialExec sessionstore.ExecState
	if launch.Sandbox != "" {
		initialExec.ExemptADBPorts = normalizeExemptADBPorts(d.sessionBorrowedADBPorts(id))
	}
	var opts codexCoreOptions
	if !isOMPRPC && d.coreBinary != "" {
		initialExec.RunID = newSessionID()
		if req.GetAgent() == "codex" {
			initialExec.CodexRunID = newSessionID()
		}
	}

	// Invariant I1: BeginRun publishes ONLY runs[id] (PhaseStarting) without
	// mutating Record. Reader.Sandbox(id) immediately sees launchDef.Sandbox.
	var run *sessionstore.Run
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, launchDef, launchPlace, initialExec)
		return berr
	}); err != nil {
		return nil, fmt.Errorf("journal launch of session %q: %w", id, err)
	}
	committed := false
	defer func() {
		if !committed && run != nil {
			_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.AbortRun(lease, run)
			})
		}
	}()

	var cleanup func()
	var rpcMCPDir string
	if isOMPRPC {
		rpcMCPDir, cleanup, err = d.withOMPRPCMCP(ctx, &launch, id, parent)
		if err != nil {
			return nil, fmt.Errorf("prepare OMP RPC MCP: %w", err)
		}
	} else {
		cleanup, err = d.withContextServers(ctx, &launch, id, parent)
		if err != nil {
			return nil, err
		}
	}
	if parentNode != "" {
		d.projectAgents.setParentNode(id, parentNode)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, err
	}
	d.withLive(ctx, &launch.Launch, req.GetAgent(), id)

	if err := skills.EnsureAgentSkills(req.GetAgent(), launch.Env); err != nil {
		d.log.Warn("failed to sync mako built-in skills", "agent", req.GetAgent(), "err", err)
	}
	d.trustLaunchDirs(req.GetAgent(), req.GetProject(), extraDirs, &launch.Launch)

	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(id, req.GetAgent(), launch.Sandbox, sandboxRoots(req.GetProject(), extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			cleanup()
			return nil, err
		}
		box = spec
		if rpcMCPDir != "" {
			box.Readable = append(box.Readable, rpcMCPDir)
		}
		prevCleanup := cleanup
		cleanup = func() {
			prevCleanup()
			removeTemp()
		}
		if req.GetAgent() == "codex" && len(launch.Command) > 0 && isNative("codex", launch.Command[0]) {
			launch.Command = appserver.WithoutOwnSandboxTopLevel(launch.Command)
			removeCodexSock, err := d.withCodexSocket(box)
			if err != nil {
				cleanup()
				return nil, err
			}
			prevCleanup := cleanup
			cleanup = func() {
				prevCleanup()
				removeCodexSock()
			}
		}
	}

	spec := session.Spec{
		ID: id, NodeID: d.config().NodeID, Agent: req.GetAgent(), Profile: req.GetProfile(),
		Project: req.GetProject(), Cols: uint16(req.GetCols()), Rows: uint16(req.GetRows()),
		Worktree: req.GetWorktree(), OnChange: d.pokeStatus,
	}
	if isOMPRPC {
		spec.AgentProtocol, spec.Caps = agentspec.ProtocolOMPRPC, ompRPCCaps
	} else if initialExec.RunID != "" {
		spec.RunID = initialExec.RunID
		if initialExec.CodexRunID != "" {
			opts = codexCoreOptions{
				CoreBinary:      d.coreBinary,
				BuildHash:       d.coreBuildHash,
				CodexRunID:      initialExec.CodexRunID,
				WriteAheadRunID: d.codexWriteAhead(run),
			}
		}
		runDir, err := d.runDir()
		if err != nil {
			cleanup()
			return nil, err
		}
		spec.Spawner = d.sessionSpawner(run, runDir)
	}

	var codexBridge *codexBridge
	if req.GetAgent() == "codex" {
		var stopCodex func()
		codexBridge, stopCodex = d.prepareCodexAppServerWithCore(ctx, id, req.GetProject(), &launch, box, &conversationID, &transcriptPath, opts)
		prevCleanup := cleanup
		cleanup = func() {
			stopCodex()
			prevCleanup()
		}
		if codexBridge != nil {
			codexBridge.run = run
		}
		if spec.RunID != "" && codexBridge == nil {
			initialExec.CodexRunID = ""
			if _, err = d.storeSessions().RunSetExec(run, func(ex *sessionstore.ExecState) {
				ex.CodexRunID = ""
			}); err != nil {
				cleanup()
				return nil, err
			}
		}
		if conversationID != "" || transcriptPath != "" {
			_, _ = d.storeSessions().RunBindConversation(run, sessionstore.ConversationUpdate{
				ConversationID: &conversationID,
				TranscriptPath: &transcriptPath,
			})
		}
	}

	resumeWorkDir, appliedHint := d.applyResumeHint(ctx, id, req, &launch, previous, existed, launchHasSecrets, box, sandboxRoots(req.GetProject(), extraDirs))
	if box != nil {
		wrapped, err := d.workspaceSandbox().Command(*box, launch.Command)
		if err != nil {
			cleanup()
			return nil, err
		}
		launch.Command = wrapped
	}

	spec.Command, spec.Shown, spec.Env = launch.Command, launch.Shown, launch.Env
	spec.WorkDir = resumeWorkDir
	spec.OnResumeHint = func(h *resume.Hint) { d.persistResumeHint(run, h) }
	spec.LifecycleEventWanted, spec.OnLifecycleEvent = d.pluginLifecycleWanted, d.pluginLifecycleEvent
	spec.UsageAccount, spec.OnUsageReport = d.sessionUsage(req.GetAgent(), launch.Env, launch.Sandbox)
	spec.InitialResumeHint = appliedHint.Clone()
	spec.Restored = appliedHint != nil
	d.bindProcessHooks(&spec, run)

	var s *session.Session
	var rpcBridge *ompRPCBridge
	var rpcPeer *agentPeer
	ompTranscriptExpected := false
	if isOMPRPC {
		if exec, berr := d.storeSessions().BeginExec(run, sessionstore.ScopeBootstrap, "", d.execOriginForRun(run)); berr == nil {
			d.bindSessionTokensToExec(id, exec.Ref())
		}
		s, rpcBridge, rpcPeer, err = d.startOMPRPCSession(ctx, spec, rpcTarget)
		if err == nil {
			rpcBridge.run = run
			conversationID, transcriptPath = rpcBridge.sessionID, rpcBridge.sessionFile
			ompTranscriptExpected = rpcTarget.file != ""
			if stat, err := os.Stat(transcriptPath); err == nil && stat.Mode().IsRegular() && stat.Size() > 0 {
				ompTranscriptExpected = true
			}
			prevCleanup := cleanup
			cleanup = func() {
				d.removeOMPRPCBridge(id, rpcBridge)
				_ = rpcBridge.Close()
				prevCleanup()
			}
		}
	} else {
		s, err = session.Start(spec)
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	s.SetConversation(conversationID, transcriptPath)

	// Re-apply latest independent Meta (e.g. a concurrent rename during start).
	if latestRec, ok := d.storeSessions().Get(id); ok {
		if latestRec.Meta.Name != "" {
			s.SetName(latestRec.Meta.Name)
		}
		if (rpcBridge == nil || s.AutoTitle() == "") && latestRec.Meta.AutoTitle != "" {
			s.SetAutoTitle(latestRec.Meta.AutoTitle)
		}
		if (rpcBridge == nil || s.Info().GetTitle() == "") && latestRec.Meta.Title != "" {
			s.SetTitle(latestRec.Meta.Title)
		}
	}

	// Capture non-bridge initial fast mode before CommitRun so Provider is durable.
	if rpcBridge == nil && codexBridge == nil {
		if fmr, ok := agentreg.As[agent.FastModeReader](req.GetAgent()); ok {
			if fast, ok := fmr.InitialFastMode(launch.Launch); ok {
				s.ReportFastMode(fast)
				s.Report(&protocol.Usage{FastMode: new(fast)})
			}
		}
	}

	liveInfo := s.Info()
	finalExec := run.Exec()
	if spec.RunID != "" {
		finalExec.AgentPID = s.PID()
	}
	providerSnap := sessionstore.ProviderState{
		Controls: proto.CloneOf(liveInfo.GetControls()),
		Goal:     proto.CloneOf(liveInfo.GetGoal()),
		FastMode: liveInfo.GetFastMode(),
		Cols:     liveInfo.GetCols(),
		Rows:     liveInfo.GetRows(),
	}

	var committedRec *sessionstore.Record
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var cerr error
		committedRec, cerr = tx.CommitRun(lease, run, sessionstore.CommitRunOpts{
			Def: launchDef,
			InitialMeta: sessionstore.Meta{
				Name:      liveInfo.GetName(),
				AutoTitle: liveInfo.GetAutoTitle(),
				Title:     liveInfo.GetTitle(),
			},
			Place: launchPlace,
			Conv: sessionstore.Conversation{
				ConversationID:        conversationID,
				TranscriptPath:        transcriptPath,
				OMPTranscriptExpected: ompTranscriptExpected,
			},
			Provider:        providerSnap,
			AppliedHint:     appliedHint,
			Restored:        appliedHint != nil,
			WorkDir:         resumeWorkDir,
			Exec:            finalExec,
			Session:         s,
			ClearForceFresh: true,
		})
		return cerr
	}); err != nil {
		_ = s.Close()
		cleanup()
		return nil, err
	}
	committed = true
	startedOK = true

	// Re-sync any concurrent rename that landed between liveInfo read and CommitRun.
	if committedRec != nil && committedRec.Meta.Name != s.Info().GetName() {
		s.SetName(committedRec.Meta.Name)
	}

	if rpcBridge != nil {
		d.auxMu.Lock()
		if d.ompRPCBridges == nil {
			d.ompRPCBridges = make(map[string]*ompRPCBridge)
		}
		d.ompRPCBridges[id] = rpcBridge
		d.auxMu.Unlock()
	} else if codexBridge != nil {
		d.attachCodexBridge(s, codexBridge)
	}

	cleanupDone := d.wireLiveSession(s, committedRec)

	d.pluginSessionStarted(s)
	d.log.Info("session started", "id", id, "agent", req.GetAgent(), "project", req.GetProject())
	d.postWireLiveSession(s, committedRec, run, cleanup, cleanupDone)
	if rpcPeer != nil {
		go d.deliverAgentMessages(rpcPeer)
	}
	if pendingSetup != nil && launch.Sandbox == "" {
		d.worktreeHooks.startSetup(d, *pendingSetup)
	}
	if committedRec != nil && committedRec.Outbox.PendingHandoff != "" {
		if d.deliverSessionNotice(d.ctx, s, committedRec.Outbox.PendingHandoff) {
			d.storeSessions().RunAckHandoff(run, committedRec.Outbox.PendingHandoff)
		}
	}
	if startsSession(ctx, existed) && launch.Sandbox == "" {
		d.sessionStartHooks(s)
	}
	return s, nil
}

func (d *Daemon) wireLiveSession(s *session.Session, rec *sessionstore.Record) chan struct{} {
	d.sessions.add(s)
	if peer := d.projectAgents.activate(s); peer != nil {
		go d.deliverAgentMessages(peer)
	}
	d.trackConversation(s)
	if rec != nil && rec.Def.ParentID != "" && rec.Def.ParentNodeID == "" {
		d.reportProjectAgent(s, rec.Def.ParentID)
		go d.followProjectAgent(s, rec.Def.ParentID)
	}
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
}

func (d *Daemon) clearPendingHandoff(id, expected string) {
	if run, ok := d.storeSessions().Run(id); ok {
		d.storeSessions().RunAckHandoff(run, expected)
	}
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
// session should resume, returning the ID and log path to persist.
func (d *Daemon) conversationFor(ctx context.Context, req *protocol.OpenSession, launch *agentspec.Launch, previous *sessionstore.Record, existed bool, claimed map[string]bool) (string, string, error) {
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
		return "", "", fmt.Errorf("cannot resume %s through a custom wrapper; configure the native %s command", conversationID, req.GetAgent())
	}
	if !ok {
		if _, isPreTool := agentreg.As[agent.PreToolHooks](req.GetAgent()); isPreTool {
			if err := d.checkPreToolGateFailure(req.GetAgent(), req.GetProject(), "custom wrapper bypasses native hook installation"); err != nil {
				return "", "", err
			}
		}
		if isSwitching(ctx) {
			return "", "", nil
		}
		return conversationID, transcriptPath, nil
	}
	env := transcript.Env(os.Environ(), launch.Env)
	if isSwitching(ctx) {
		if fl, hasFresh := driver.(agent.FreshLauncher); hasFresh {
			launch.Command = fl.Fresh(launch.Command)
		}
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
			return "", "", err
		}
	}
	if existed && conversationID != "" && !isSwitching(ctx) {
		lookup := proto.CloneOf(prevInfo)
		lookup.ConversationId = conversationID
		if transcriptPath == "" {
			var err error
			transcriptPath, err = transcript.Locate(ctx, lookup, env)
			if err != nil {
				return "", "", err
			}
		}
		if transcriptPath != "" {
			if err := transcript.Verify(lookup, transcriptPath); err != nil {
				return "", "", fmt.Errorf("cannot resume saved conversation: %w", err)
			}
			launch.Command = native.Resume(launch.Command, conversationID)
		} else if command, ok := native.Pin(launch.Command, conversationID); ok {
			launch.Command = command
		} else {
			return "", "", fmt.Errorf("saved conversation %s is unavailable; refusing to start a new conversation", conversationID)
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
	if err := d.attachHooksWithPreToolGate(ctx, req.GetAgent(), req.GetProject(), &launch.Launch, driver, true); err != nil {
		return "", "", err
	}
	return conversationID, transcriptPath, nil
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
		s.SetName(name)
		return s.Info(), nil
	}
	return d.synthesizeStoppedInfo(updated, d.agents()), nil
}

func (d *Daemon) closeSession(id string) error {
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
		return fmt.Errorf("unknown session %q", id)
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

	_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.DeleteSession(lease)
	})
	if live {
		d.sessions.remove(id)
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
	d.sideForks.forget(id)
	d.removeLiveToken(id)
	d.removeHookToken(id)
	d.releaseMCPLease(id)
	d.projectAgents.removeTokenFile(id)
	d.loggedCommands.forget(id)
	d.forgetHost(id)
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
	configured := d.agents()
	rec, kept := d.storeSessions().Get(id)
	if !live || !kept {
		return nil, fmt.Errorf("session %q is not running", id)
	}
	info := s.Info()
	if why := restless(s, info, d.childAtWork(id), resumable(info) || d.acpSessionResumable(id)); why != "" {
		return nil, fmt.Errorf("session %q is not resting: %s", id, why)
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
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.MarkStopping(lease, true)
	}); err != nil {
		return nil, err
	}
	d.sessions.remove(id)

	_ = s.Close()
	d.waitSessionCleanup(s)
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.EndRun(id, nil, lease, sessionstore.EndRunOpts{ClearRestore: true})
	}); err != nil {
		return nil, err
	}
	d.endSessionSecrets(id)
	d.live.forget(id)

	if updated, ok := d.storeSessions().Get(id); ok {
		rec = updated
	}
	stoppedInfo := d.synthesizeStoppedInfo(rec, configured)
	d.publishPluginSession(plugin.TopicSessionSlept, func() *protocol.SessionInfo { return proto.CloneOf(stoppedInfo) })
	d.log.Info("session asleep", "id", id, "agent", info.GetAgent())
	return proto.CloneOf(stoppedInfo), nil
}

// resumeSession restarts an exited or stopped session in place under LeaseResume.
func (d *Daemon) resumeSession(ctx context.Context, id string) (*session.Session, error) {
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseResume)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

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
	if nodeID := cmp.Or(rec.Def.Request.GetNodeId(), rec.Def.NodeID); config.IsSSHNodeID(nodeID) {
		if !d.isDirectSSH(nodeID) {
			err = fmt.Errorf("SSH host %q is no longer available in direct SSH mode", nodeID)
		} else {
			resumed, err = d.startDirectSSHSessionWithLease(ctx, lease, rec.Def.Request, rec.Def.ParentID)
		}
	} else {
		resumed, err = d.startSessionWithLease(ctx, lease, rec.Def.Request, rec.Def.ParentID, rec.Def.ParentNodeID, "")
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

// childAtWork reports whether a session that session id started runs and is at work.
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
func (d *Daemon) bindProcessHooks(spec *session.Spec, run *sessionstore.Run) {
	if spec == nil || run == nil {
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
