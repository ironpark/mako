package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const rewindTimeout = 30 * time.Second

func (d *Daemon) handleRewindSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.RewindSession) (*protocol.SessionInfo, error) {
		return d.rewindSession(ctx, r)
	})
}

func (d *Daemon) rewindSession(ctx context.Context, req *protocol.RewindSession) (*protocol.SessionInfo, error) {
	sessionID := strings.TrimSpace(req.GetSessionId())
	if sessionID == "" {
		return nil, errors.New("rewind: missing session_id")
	}

	target := req.GetNodeId()
	live, hasLive := d.sessions.get(sessionID)
	if hasLive && !d.sessionMatchesTarget(target, live.Info().GetNodeId()) {
		live, hasLive = nil, false
	}
	saved, hasSaved := d.scopedSavedRecord(target, sessionID)
	if !hasLive && !hasSaved {
		return nil, fmt.Errorf("unknown session %q", sessionID)
	}

	var (
		info           *protocol.SessionInfo
		transcriptPath string
		baseReq        *protocol.OpenSession
	)
	if hasLive {
		info = live.Info()
		transcriptPath = live.TranscriptPath()
	} else {
		info, _ = d.storeSessions().Info(sessionID, nil)
		transcriptPath = saved.Conv.TranscriptPath
	}
	if err := d.denyPeerSession(ctx, target, sessionID, info); err != nil {
		return nil, err
	}
	agentName := info.GetAgent()
	configured := d.agents()
	acpB := d.acpBridge(sessionID)
	hasLiveACPForkTip := acpB != nil && acpB.CanFork() && info.GetState() == protocol.StateRunning
	liveThreadID := ""
	if cb := d.codexBridge(sessionID); cb != nil {
		liveThreadID = cb.ThreadID()
	}
	elig := d.evaluateSessionRewindEligibility(info, saved, hasLiveACPForkTip, liveThreadID, configured)
	if elig.backend == rewindBackendNone {
		return nil, elig.err()
	}

	if transcriptPath == "" && hasSaved {
		transcriptPath = saved.Conv.TranscriptPath
	}
	if hasSaved && saved.Def.Request != nil {
		baseReq = proto.CloneOf(saved.Def.Request)
	} else {
		baseReq = &protocol.OpenSession{
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Project: info.GetProject(),
			Cols:    info.GetCols(),
			Rows:    info.GetRows(),
		}
	}

	expectedConvID := strings.TrimSpace(req.GetExpectedConversationId())
	forkTip := req.GetForkTip()
	if forkTip && expectedConvID == "" {
		return nil, errors.New("rewind: fork_tip requires expected_conversation_id")
	}
	if expectedConvID != "" && info.GetConversationId() != expectedConvID {
		return nil, fmt.Errorf("rewind: conversation changed (expected %q, active %q)", expectedConvID, info.GetConversationId())
	}

	if forkTip && elig.backend != rewindBackendACP {
		return nil, fmt.Errorf("conversation tip fork is not supported for %q sessions", agentName)
	}

	nextReq := d.withSessionRequestEnv(sessionID, baseReq)
	nextReq.NodeId = ""
	nextReq.Prompt = ""
	nextReq.ParentSessionId = ""
	nextReq.Name = ""
	if nextReq.Project == "" {
		nextReq.Project = info.GetProject()
	}
	if nextReq.Agent == "" {
		nextReq.Agent = agentName
	}
	sameTarget := nextReq.GetAgent() == info.GetAgent() && nextReq.GetProfile() == info.GetProfile()
	if !sameTarget {
		nextReq.Env = nil
	}
	savedSandbox := ""
	var pinnedRepo, pinnedRemote *string
	var savedExtraDirs []string
	if hasSaved {
		savedSandbox = saved.Def.Sandbox
		pinnedRepo = saved.Def.PinnedRepo
		pinnedRemote = saved.Def.PinnedRemote
		if len(saved.Place.ExtraDirs) > 0 &&
			(saved.Place.Project == "" || nextReq.GetProject() == "" || filepath.Clean(saved.Place.Project) == filepath.Clean(nextReq.GetProject())) {
			savedExtraDirs = slices.Clone(saved.Place.ExtraDirs)
		}
	}
	// The session the rewind or fork starts runs in the sandbox this one ran
	// in, at least: one its launch can't run in is refused before the agent
	// forks the conversation, or its transcript is copied.
	if err := d.preflightLaunchForRecord(ctx, nextReq, savedSandbox, saved); err != nil {
		return nil, err
	}
	if err := d.checkSessionLimit(""); err != nil {
		return nil, err
	}

	forkedName := ""
	if origName := strings.TrimSpace(info.GetName()); origName != "" {
		if forkTip {
			forkedName = origName + " (fork)"
		} else {
			forkedName = origName + " (rewind)"
		}
	}

	userTurnIdx := int(req.GetUserTurnIndex())
	hasMessageID := strings.TrimSpace(req.GetMessageId()) != ""
	if !forkTip && userTurnIdx < 0 && !(elig.backend == rewindBackendTranscript && hasMessageID) {
		return nil, fmt.Errorf("rewind: invalid user_turn_index %d", userTurnIdx)
	}

	tctx, cancel := context.WithTimeout(ctx, rewindTimeout)
	defer cancel()
	// Its new session goes on with the conversation rewound: no session's
	// start to its hooks.
	ctx = rewinding(ctx)

	var (
		forkedID           string
		forkedPath         string
		forkedACPSessionID string
		zeroTurns          bool
		err                error
	)

	switch elig.backend {
	case rewindBackendACP:
		forkedID, forkedPath, forkedACPSessionID, zeroTurns, err = d.rewindACPSession(tctx, sessionID, info, saved, userTurnIdx, forkTip, expectedConvID)
	case rewindBackendTranscript:
		forkedID, forkedPath, zeroTurns, err = d.rewindTranscriptSession(tctx, info, savedSandbox, transcriptPath, req.GetMessageId(), userTurnIdx)
	case rewindBackendThread:
		forkedID, forkedPath, zeroTurns, err = d.rewindCodexSession(tctx, sessionID, info, nextReq, saved, userTurnIdx, expectedConvID)
	}
	if err != nil {
		return nil, err
	}

	freshOMPACP := zeroTurns && recordIsOMPACPFor(saved, info)
	if zeroTurns && !freshOMPACP && len(savedExtraDirs) == 0 {
		// A conversation of its own, in the sandbox the session ran in
		// at least, which its parent may have given it and its agent's
		// settings no longer do.
		id := newSessionID()
		if sameTarget {
			d.copySessionRequestEnv(sessionID, id)
		}
		startCtx := ctx
		if savedSandbox != "" {
			startCtx = launchgate.WithOrigin(startCtx, launchgate.SandboxOrigin{Prior: savedSandbox})
		}
		s, err := d.startSessionAs(startCtx, id, nextReq, "")
		if err != nil {
			d.deleteSessionRequestEnv(id)
			return nil, err
		}
		if forkedName != "" {
			if _, err := d.renameSession(s.ID(), forkedName); err != nil {
				return nil, fmt.Errorf("session %s started but could not be named: %w", s.ID(), err)
			}
		}
		return d.withHead(s.Info()), nil
	}

	// The forked conversation is in the sandbox home of a sandboxed
	// session, where only a session in the sandbox finds it.
	copyEnvFrom := ""
	if sameTarget {
		copyEnvFrom = sessionID
	}
	s, err := d.openForkedSession(ctx, copyEnvFrom, nextReq, forkedName, forkedID, forkedPath, forkedACPSessionID, savedSandbox, pinnedRepo, pinnedRemote, savedExtraDirs, freshOMPACP, zeroTurns)
	if err != nil {
		return nil, err
	}
	return d.withHead(s.Info()), nil
}

// rewindTranscriptSession forks the conversation transcript of a TranscriptForker
// session that ran in sandboxMode at transcriptPath, or where its home keeps it.
func (d *Daemon) rewindTranscriptSession(
	ctx context.Context,
	info *protocol.SessionInfo,
	sandboxMode, transcriptPath, messageID string,
	userTurnIndex int,
) (forkedID, forkedPath string, zeroTurns bool, err error) {
	if userTurnIndex == 0 && strings.TrimSpace(messageID) == "" {
		return "", "", true, nil
	}
	agentName := info.GetAgent()
	callEnv := agentspec.IsolatedHomeEnvForAgent(agentName, d.isolateHome(), d.agents())
	if sandboxMode != "" {
		// A sandboxed session's conversation is in its sandbox home,
		// and nowhere else: the path its agent reported is the agent's
		// to choose, and the fork is written beside it.
		env, home, err := agentspec.SandboxHomeEnv(agentName)
		if err != nil {
			return "", "", false, fmt.Errorf("%s rewind: sandbox home: %w", agentName, err)
		}
		if transcriptPath != "" && !homefs.Within(transcriptPath, home) {
			return "", "", false, fmt.Errorf("%s rewind: the transcript %s of a sandboxed session is outside its sandbox home", agentName, transcriptPath)
		}
		callEnv = env
	}
	if transcriptPath == "" {
		if info.GetConversationId() == "" {
			return "", "", false, fmt.Errorf("%s rewind: session has no conversation to rewind", agentName)
		}
		env := transcript.Env(os.Environ(), callEnv)
		transcriptPath, err = transcript.Locate(ctx, info, env)
		if err != nil {
			return "", "", false, fmt.Errorf("%s rewind: locate transcript: %w", agentName, err)
		}
		if transcriptPath == "" {
			return "", "", false, fmt.Errorf("%s rewind: conversation transcript not found", agentName)
		}
	}
	forker, ok := agentreg.As[agent.TranscriptForker](agentName)
	if !ok {
		return "", "", false, fmt.Errorf("%s rewind: driver does not support transcript forking", agentName)
	}
	return forker.ForkTranscriptBefore(transcriptPath, messageID, userTurnIndex)
}

func (d *Daemon) rewindCodexSession(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	nextReq *protocol.OpenSession,
	saved *sessionstore.Record,
	userTurnIndex int,
	expectedConvID string,
) (forkedID, forkedPath string, zeroTurns bool, err error) {
	agentName := info.GetAgent()
	if saved != nil && (saved.Def.ExternalRemote || (saved.Def.Request != nil && appserver.HasExternalRemoteFlag(saved.Def.Request.GetArgs()))) {
		return "", "", false, fmt.Errorf("%s rewind: external --remote sessions are not supported", agentName)
	}
	if userTurnIndex == 0 {
		return "", "", true, nil
	}

	rawLaunch, err := agentspec.ResolveWith(nextReq.GetAgent(), nextReq.GetProfile(), nextReq.GetArgs(), nextReq.GetEnv(), agentspec.ResolveOptions{
		Model:   nextReq.GetModel(),
		Effort:  nextReq.GetEffort(),
		Yolo:    nextReq.Yolo,
		WorkDir: info.GetProject(),
	}, d.agents())
	if err != nil {
		return "", "", false, fmt.Errorf("%s rewind: resolve launch: %w", agentName, err)
	}
	// The thread is in the home of the sandbox the session ran in, or of
	// none, whatever its agent's settings say now.
	origin := launchgate.SandboxOrigin{}
	if saved != nil {
		origin.Prior = saved.Def.Sandbox
		origin.PriorPreserved = true
	}
	runID := "rewind-" + newSessionID()
	cl, err := d.checkLaunchAndSandbox(ctx, rawLaunch, checkLaunchOpts{
		RunID:     runID,
		AgentName: agentName,
		Profile:   nextReq.GetProfile(),
		Dir:       info.GetProject(),
		ExtraDirs: d.sessionExtraDirs(info.GetProject(), saved),
		Origin:    origin,
		OneShot:   true,
	})
	if err != nil {
		return "", "", false, fmt.Errorf("%s rewind: %w", agentName, err)
	}
	cl, err = cl.MaterializeHome(d)
	if err != nil {
		return "", "", false, fmt.Errorf("%s rewind: agent home: %w", agentName, err)
	}
	cmdLine := cl.Command()
	if len(cmdLine) == 0 {
		return "", "", false, fmt.Errorf("%s rewind: missing command", agentName)
	}
	if _, native := agentreg.Native(agentName, cmdLine[0]); !native {
		return "", "", false, fmt.Errorf("%s rewind: requires native CLI", agentName)
	}
	// The app-server a rewind starts reads the session's configuration,
	// which a sandboxed session wrote: it runs in the sandbox too.
	if cl.Sandbox() != "" {
		var removeTemp func()
		cl, removeTemp, err = cl.MaterializeSandbox(d, runID)
		if err != nil {
			return "", "", false, fmt.Errorf("%s rewind: %w", agentName, err)
		}
		defer removeTemp()
		cl = cl.MutateLaunch(func(dst *agentspec.Launch) {
			dst.Command = appserver.WithoutOwnSandbox(dst.Command)
		})
	}
	split := appserver.SplitRemoteLaunch(cl.Command())
	if split.ExternalRemote {
		return "", "", false, fmt.Errorf("%s rewind: external --remote sessions are not supported", agentName)
	}

	b := d.codexBridge(sessionID)
	threadID := info.GetConversationId()
	if b != nil && b.ThreadID() != "" {
		if expectedConvID != "" && b.ThreadID() != expectedConvID {
			return "", "", false, fmt.Errorf("%s rewind: conversation changed (expected %q, active %q)", agentName, expectedConvID, b.ThreadID())
		}
		threadID = b.ThreadID()
	}
	if threadID == "" {
		return "", "", false, fmt.Errorf("%s rewind: session has no conversation to rewind", agentName)
	}

	opts := appserver.RewindThreadOptions{
		ThreadID:       threadID,
		UserTurnIndex:  userTurnIndex,
		Cwd:            cmp.Or(split.Cwd, info.GetProject()),
		Model:          split.Model,
		ApprovalPolicy: split.ApprovalPolicy,
		Sandbox:        split.Sandbox,
		ServerArgs:     split.ServerArgs,
	}

	var res appserver.RewindThreadResult
	if client := b.CurrentClient(); client != nil {
		opts.ServerUserAgent = b.UserAgent()
		res, err = client.RewindThread(ctx, opts)
	} else {
		// The app-server is a process of this node's the agent's
		// configuration starts: it reads its secret references.
		launch := cl.Launch()
		if err := d.resolveLaunchSecrets(ctx, nextReq.GetAgent(), nextReq.GetProfile(), nextReq.GetEnv(), &launch); err != nil {
			return "", "", false, fmt.Errorf("%s rewind: %w", agentName, err)
		}
		cl = cl.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })
		argv, serverEnv, berr := codexbridge.BuildServerCommand(cl, split, "", nil, nil)
		if berr != nil {
			return "", "", false, fmt.Errorf("%s rewind: %w", agentName, berr)
		}
		res, err = appserver.RewindThreadCommand(ctx, argv, serverEnv, opts)
	}
	if err != nil {
		return "", "", false, err
	}
	return res.ThreadID, res.Path, res.ZeroTurns, nil
}

// openForkedSession starts a brand-new Mako session bound to a freshly forked
// conversation ID and transcript path.
// A zero-turn OMP ACP rewind (or a zero-turn rewind of a multi-root session
// carrying Place.ExtraDirs) uses the same seed to preserve protocol and extra
// workspace directories.
func (d *Daemon) openForkedSession(
	ctx context.Context,
	sourceID string,
	req *protocol.OpenSession,
	name, conversationID, transcriptPath, acpSessionID, sandboxOf string,
	pinnedRepo, pinnedRemote *string,
	extraDirs []string,
	freshOMPACP, forceFresh bool,
) (*session.Session, error) {
	if conversationID == "" && !freshOMPACP && !forceFresh {
		return nil, errors.New("rewind: forked conversation ID is empty")
	}
	id := newSessionID()
	nodeID := d.config().NodeID
	seed := sessionstore.Record{
		ID: id,
		Def: sessionstore.Definition{
			NodeID:       nodeID,
			Agent:        req.GetAgent(),
			Profile:      req.GetProfile(),
			Request:      proto.CloneOf(req),
			Sandbox:      sandboxOf,
			Headless:     freshOMPACP,
			PinnedRepo:   cloneStringPtr(pinnedRepo),
			PinnedRemote: cloneStringPtr(pinnedRemote),
		},
		Meta: sessionstore.Meta{
			Name: name,
		},
		Place: sessionstore.Place{
			Project:   req.GetProject(),
			ExtraDirs: slices.Clone(extraDirs),
			Worktree:  proto.CloneOf(req.GetWorktree()),
		},
		Conv: sessionstore.Conversation{
			ConversationID: conversationID,
			TranscriptPath: transcriptPath,
			ACPSessionID:   acpSessionID,
		},
		Outbox: sessionstore.Outbox{
			ForceFresh: freshOMPACP || forceFresh,
		},
	}

	lease, err := d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, serr := tx.SeedRecord(lease, seed)
		return serr
	}); err != nil {
		return nil, err
	}

	if sourceID != "" {
		d.copySessionRequestEnv(sourceID, id)
	}
	s, err := d.startSessionWithLease(ctx, lease, req, "", "", "")
	if err != nil {
		_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.DeleteSession(lease)
		})
		d.deleteSessionRequestEnv(id)
		return nil, err
	}
	return s, nil
}
