package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// acpMgr returns the daemon's lazily initialized ACP bridge manager.
func (d *Daemon) acpMgr() *acpbridge.Manager {
	d.acpOnce.Do(func() {
		d.acp = acpbridge.NewManager(acpbridge.ManagerConfig{
			Store:     d.storeSessions(),
			Hooks:     d.bridgeHooks(),
			Runtime:   d.bridgeRuntime,
			Sandboxer: d,
			ResolveLaunchSecrets: func(ctx context.Context, agentName string, configured map[string]agentspec.Agent, launch *agentspec.Launch) error {
				return d.resolveLaunchSecretsWith(ctx, agentName, "", nil, configured, launch)
			},
			ResolveExternalServers: func(ctx context.Context, names []string) []agent.Server {
				return d.resolveExternalServers(ctx, &names)
			},
			ShouldRecordCatalog: func(agentName string) bool {
				return agentName != "omp" || agentspec.IsACP(agentName, d.followed().agents)
			},
			ShouldPublishModelCatalog: func(agentName string) bool {
				return agentName == "omp"
			},
		})
	})
	return d.acp
}

func (d *Daemon) acpBridge(id string) *acpbridge.Bridge {
	return d.acpMgr().Get(id)
}

func (d *Daemon) setACPBridge(id string, b *acpbridge.Bridge) {
	d.acpMgr().Set(id, b)
}

func (d *Daemon) removeACPBridge(id string, match *acpbridge.Bridge) {
	d.acpMgr().Remove(id, match)
}

func (d *Daemon) closeAllACPBridges() {
	d.acpMgr().CloseAll()
}

func (d *Daemon) detachAllACPBridges() {
	d.acpMgr().DetachAll()
}

func (d *Daemon) acpSessionResumable(id string) bool {
	return d.acpMgr().SessionResumable(id)
}

func (d *Daemon) startACPBridge(
	ctx context.Context,
	sess *session.Session,
	run *sessionstore.Run,
	sessionID string,
	cl launchgate.CheckedLaunch,
	mcpServers []agent.Server,
	conversationID, transcriptPath, resumeACPSessionID string,
	requireResume bool,
) (*acpbridge.Bridge, error) {
	return d.acpMgr().Start(
		ctx, sess, run, sessionID, cl,
		mcpServers, conversationID, transcriptPath, resumeACPSessionID, requireResume,
	)
}

func (d *Daemon) runACPOneShot(
	ctx context.Context,
	req *protocol.RunAgentPrompt,
	format string,
	cl launchgate.CheckedLaunch,
	runID string,
) (*protocol.AgentPromptResult, error) {
	return d.acpMgr().RunOneShot(ctx, req, format, cl, runID, defaultOneShotTimeout)
}

func (d *Daemon) rewindACPSession(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	userTurnIndex int,
	forkTip bool,
	expectedConvID string,
) (forkedConvID, forkedPath, forkedACPSessionID string, zeroTurns bool, err error) {
	return d.acpMgr().RewindSession(ctx, sessionID, info, saved, userTurnIndex, forkTip, expectedConvID)
}

func (d *Daemon) listACPModelsLocal(
	ctx context.Context,
	name string,
	configured map[string]agentspec.Agent,
	refresh bool,
) (*protocol.AgentModels, error) {
	return d.acpMgr().ListModelsLocal(ctx, name, configured, refresh)
}

func (d *Daemon) recordACPModelCatalog(agentName string, launch agentspec.Launch, models []agent.ModelInfo) {
	d.acpMgr().RecordModelCatalog(agentName, launch, models)
}

// Daemon MCP resolution & provider launch validation for ACP -----------------

func (d *Daemon) resolveACPMCPServers(ctx context.Context, launch *agentspec.Launch, sessionID, parent string) ([]agent.Server, func()) {
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	servers := d.resolveExternalServers(rctx, launch.ContextServers)
	release := func() {}
	hasAgentMCP := d.projectAgents.socket != ""
	if hasAgentMCP {
		var builtin agent.Server
		builtin, release = d.projectAgents.server(d.ctx, d.hookBinary, sessionID, parent)
		d.projectAgents.setPluginAllowFromEnv(sessionID, launch.Env)
		if d.agentMCPEnabled(launch.ContextServers) {
			if builtin.Command != "" {
				servers = append(servers, builtin)
			}
			if d.projectAgents.cliSocket != "" {
				launch.SetEnv("AGENT_MAKO_SOCKET", d.projectAgents.cliSocket)
			}
		}
	}
	servers = d.withSecretShims(servers, sessionID, true)
	if agent.HasLoopbackURL(servers) {
		agent.EnsureLocalProxyBypass(&launch.Launch)
	}
	return servers, release
}

// validateACPLaunchResume enforces provider-specific ACP resume requirements
// (kept in allowlisted acp_bridge.go for TestRuntimeProviderSwitchAllowlist).
func validateACPLaunchResume(agentName string, existed, prevForceFresh bool, resumeACPID string, rewound bool) (bool, error) {
	omp := agentName == "omp"
	if omp && existed && !prevForceFresh && resumeACPID == "" {
		return false, errors.New("cannot resume OMP ACP: missing saved ACP session ID")
	}
	return resumeACPID != "" && (omp || rewound), nil
}

// validateACPStartupModel resolves and validates the startup model to apply
// after ACP bridge initialization (kept in allowlisted acp_bridge.go).
func validateACPStartupModel(ctx context.Context, req *protocol.OpenSession, startupModel string, existed bool, resumeACPID string, bridge *acpbridge.Bridge) (string, error) {
	if req.GetAgent() == "omp" && resumeACPID != "" {
		return "", nil
	}
	if !existed && req.GetAgent() == "omp" && req.GetModel() != "" {
		if err := bridge.RequireStartupModel(ctx, startupModel); err != nil {
			return "", err
		}
		return "", nil
	}
	return startupModel, nil
}

// External ACP session discovery (session/list) & import ----------------------

func (d *Daemon) handleListExternalACPSessions(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeExternalACPSessions, func(r *protocol.ListExternalACPSessions) (*protocol.ExternalACPSessions, error) {
		return d.listExternalACPSessionsLocal(ctx, r)
	})
}

func (d *Daemon) handleImportExternalACPSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeImportedExternalACPSession, func(r *protocol.ImportExternalACPSession) (*protocol.ImportedExternalACPSession, error) {
		return d.importExternalACPSessionLocal(ctx, r)
	})
}

func (d *Daemon) listExternalACPSessionsLocal(ctx context.Context, req *protocol.ListExternalACPSessions) (*protocol.ExternalACPSessions, error) {
	if config.IsSSHNodeID(strings.TrimSpace(req.GetNodeId())) {
		return nil, errors.New("external ACP session discovery is not supported on direct SSH hosts")
	}
	agentName := strings.TrimSpace(req.GetAgent())
	if agentName == "" {
		return nil, errors.New("acp session/list: agent name is required")
	}

	homeGate, err := d.storeSessions().AcquireHomeRead(ctx, agentName, "acp-list-"+conversationUUID())
	if err != nil {
		return nil, err
	}
	defer homeGate.Release()

	configured := d.agents()
	extSessions, protoVer, err := d.acpMgr().ListExternalSessions(ctx, agentName, req.GetCwd(), configured)
	if err != nil {
		return nil, err
	}

	fromPeer := isFromPeer(ctx)
	tracked := d.trackedACPSessionIDs(agentName, fromPeer)
	out := make([]*protocol.ExternalACPSession, 0, len(extSessions))
	for _, s := range extSessions {
		makoID, imported := tracked[s.SessionID]
		if req.GetExcludeImported() && imported {
			continue
		}
		var updatedAt *timestamppb.Timestamp
		if !s.UpdatedAt.IsZero() {
			updatedAt = timestamppb.New(s.UpdatedAt)
		}
		out = append(out, &protocol.ExternalACPSession{
			AcpSessionId:          s.SessionID,
			Cwd:                   s.Cwd,
			AdditionalDirectories: slices.Clone(s.AdditionalDirectories),
			Title:                 s.Title,
			UpdatedAt:             updatedAt,
			RawUpdatedAt:          s.RawUpdatedAt,
			Archived:              s.Archived,
			AlreadyImported:       imported,
			MakoSessionId:         makoID,
		})
	}
	return &protocol.ExternalACPSessions{
		Agent:           agentName,
		ProtocolVersion: protoVer,
		Sessions:        out,
	}, nil
}

func (d *Daemon) trackedACPSessionIDs(agentName string, fromPeer bool) map[string]string {
	tracked := map[string]string{}
	for _, rec := range d.storeSessions().AllRecords() {
		if fromPeer && !d.peerVisibleLocalSession(rec.ID) {
			continue
		}
		if rec.Def.Agent == agentName {
			if sid := strings.TrimSpace(rec.Conv.ACPSessionID); sid != "" {
				tracked[sid] = rec.ID
			}
			if b := d.acpBridge(rec.ID); b != nil {
				if sid := strings.TrimSpace(b.ACPSessionID()); sid != "" {
					tracked[sid] = rec.ID
				}
			}
		}
		for _, seg := range rec.Conv.Segments {
			if seg.Agent == agentName {
				if sid := strings.TrimSpace(seg.ACPSessionID); sid != "" && tracked[sid] == "" {
					tracked[sid] = rec.ID
				}
			}
		}
	}
	return tracked
}

func (d *Daemon) findExistingACPSessionInfo(agentName, acpSessionID string, fromPeer bool, configured map[string]agentspec.Agent) (*protocol.SessionInfo, bool, error) {
	for _, rec := range d.storeSessions().AllRecords() {
		matched := rec.Def.Agent == agentName && strings.TrimSpace(rec.Conv.ACPSessionID) == acpSessionID
		if !matched && rec.Def.Agent == agentName {
			if b := d.acpBridge(rec.ID); b != nil && strings.TrimSpace(b.ACPSessionID()) == acpSessionID {
				matched = true
			}
		}
		if !matched {
			continue
		}
		if fromPeer && !d.peerVisibleLocalSession(rec.ID) {
			return nil, false, errPeerSSHHostDenied
		}
		if live, ok := d.sessions.get(rec.ID); ok {
			info := d.withHead(live.Info())
			info.ParentSessionId = rec.Def.ParentID
			info.ParentNodeId = rec.Def.ParentNodeID
			if fromPeer && info.GetParentSessionId() != "" && info.GetParentNodeId() == "" && !d.peerVisibleLocalSession(info.GetParentSessionId()) {
				info.ParentSessionId = ""
			}
			return info, true, nil
		}
		return d.withHead(d.synthesizeStoppedInfo(rec, configured)), true, nil
	}
	return nil, false, nil
}

func (d *Daemon) importExternalACPSessionLocal(ctx context.Context, req *protocol.ImportExternalACPSession) (*protocol.ImportedExternalACPSession, error) {
	if config.IsSSHNodeID(strings.TrimSpace(req.GetNodeId())) {
		return nil, errors.New("external ACP session import is not supported on direct SSH hosts")
	}
	agentName := strings.TrimSpace(req.GetAgent())
	if agentName == "" {
		return nil, errors.New("import external ACP session: agent name is required")
	}
	profile := strings.TrimSpace(req.GetProfile())
	acpSessionID := strings.TrimSpace(req.GetAcpSessionId())
	if acpSessionID == "" {
		return nil, errors.New("import external ACP session: acp_session_id is required")
	}

	fromPeer := isFromPeer(ctx)
	configured := d.agents()
	launch, err := agentspec.ResolveWith(agentName, profile, nil, nil, agentspec.ResolveOptions{}, configured)
	if err != nil {
		return nil, err
	}
	if !launch.IsACP() {
		return nil, fmt.Errorf("agent %q is not configured as an ACP agent", agentspec.Target(agentName, profile))
	}

	if existing, found, ferr := d.findExistingACPSessionInfo(agentName, acpSessionID, fromPeer, configured); ferr != nil {
		return nil, ferr
	} else if found {
		return &protocol.ImportedExternalACPSession{
			Session:        existing,
			AlreadyExisted: true,
		}, nil
	}

	rawCwd := strings.TrimSpace(req.GetCwd())
	explicitTitle := strings.TrimSpace(req.GetTitle())
	var discovered *acpproto.ExternalSession
	if rawCwd == "" {
		probeGate, gerr := d.storeSessions().AcquireHomeRead(ctx, agentName, "acp-import-probe-"+conversationUUID())
		if gerr != nil {
			return nil, gerr
		}
		extSessions, _, lerr := d.acpMgr().ListExternalSessions(ctx, agentName, "", configured)
		probeGate.Release()
		if lerr != nil {
			return nil, fmt.Errorf("resolve external ACP session %q via session/list: %w", acpSessionID, lerr)
		}
		for i := range extSessions {
			if extSessions[i].SessionID == acpSessionID {
				discovered = &extSessions[i]
				break
			}
		}
		if discovered == nil {
			return nil, fmt.Errorf("external ACP session %q was not returned by %s session/list; specify --cwd explicitly", acpSessionID, agentName)
		}
		rawCwd = strings.TrimSpace(discovered.Cwd)
	}
	if rawCwd == "" {
		return nil, fmt.Errorf("external ACP session %q has an empty workspace directory; specify --cwd explicitly", acpSessionID)
	}
	project, err := normalizeLocalProjectPath(rawCwd)
	if err != nil {
		return nil, fmt.Errorf("import external ACP session cwd: %w", err)
	}
	if fi, serr := os.Stat(project); serr != nil || !fi.IsDir() {
		return nil, fmt.Errorf("import external ACP session: workspace directory %q does not exist", project)
	}

	makoDir, err := d.configDir()
	if err != nil {
		return nil, err
	}

	d.acpImportMu.Lock()
	defer d.acpImportMu.Unlock()

	configured = d.agents()
	if existing, found, ferr := d.findExistingACPSessionInfo(agentName, acpSessionID, fromPeer, configured); ferr != nil {
		return nil, ferr
	} else if found {
		return &protocol.ImportedExternalACPSession{
			Session:        existing,
			AlreadyExisted: true,
		}, nil
	}

	id := newSessionID()
	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	homeGate, err := d.storeSessions().AcquireHomeRead(ctx, agentName, id)
	if err != nil {
		return nil, err
	}
	defer homeGate.Release()

	nodeID := d.config().NodeID
	convID := conversationUUID()
	transcriptPath := acp.LogPath(makoDir, convID)
	_, repo, _, remote := gitops.Head(project)
	wt := linkedWorktreeForPath(project)

	var meta sessionstore.Meta
	if explicitTitle != "" {
		meta.Name = bridgehost.TruncateUTF8(strings.Join(strings.Fields(explicitTitle), " "), maxSessionName)
	} else if discovered != nil && strings.TrimSpace(discovered.Title) != "" {
		meta.AutoTitle = bridgehost.TruncateUTF8(strings.Join(strings.Fields(discovered.Title), " "), maxSessionName)
	}

	now := time.Now().UTC()
	startedAt := now
	var lastMsg *time.Time
	if discovered != nil && !discovered.UpdatedAt.IsZero() {
		ts := discovered.UpdatedAt.UTC()
		startedAt = ts
		lastMsg = &ts
	}

	openReq := &protocol.OpenSession{
		NodeId:   nodeID,
		Agent:    agentName,
		Profile:  profile,
		Project:  project,
		Worktree: wt,
	}
	seed := sessionstore.Record{
		ID: id,
		Def: sessionstore.Definition{
			Request:      openReq,
			NodeID:       nodeID,
			Agent:        agentName,
			Profile:      profile,
			Protocol:     agentspec.ProtocolACP,
			Headless:     true,
			Sandbox:      launch.Sandbox,
			PinnedRepo:   &repo,
			PinnedRemote: &remote,
		},
		Meta: meta,
		Place: sessionstore.Place{
			Project:  project,
			Worktree: wt,
		},
		Conv: sessionstore.Conversation{
			ConversationID: convID,
			TranscriptPath: transcriptPath,
			ACPSessionID:   acpSessionID,
			LastMessage:    lastMsg,
		},
		Last: sessionstore.LastRun{
			StartedAt: &startedAt,
		},
	}

	var committed *sessionstore.Record
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var serr error
		committed, serr = tx.SeedRecord(lease, seed)
		return serr
	}); err != nil {
		return nil, err
	}

	d.pokeStatus()
	return &protocol.ImportedExternalACPSession{
		Session:        d.withHead(d.synthesizeStoppedInfo(committed, configured)),
		AlreadyExisted: false,
	}, nil
}
