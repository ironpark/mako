package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/sandbox"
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
	d.sessionMu.Lock()
	live, hasLive := d.sessions.get(sessionID)
	if hasLive && !d.sessionMatchesTarget(target, live.Info().GetNodeId()) {
		live, hasLive = nil, false
	}
	saved, hasSaved := d.saved[sessionID]
	if hasSaved && (saved.Info == nil || !d.sessionMatchesTarget(target, saved.Info.GetNodeId())) {
		saved, hasSaved = savedSession{}, false
	}
	d.sessionMu.Unlock()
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
		info = proto.CloneOf(saved.Info)
		transcriptPath = saved.TranscriptPath
	}
	if err := d.denyPeerSession(ctx, target, sessionID, info); err != nil {
		return nil, err
	}
	agentName := info.GetAgent()
	configured := d.agents()
	acpB := d.acpBridge(sessionID)
	hasLiveACPForkTip := acpB != nil && acpB.canFork() && info.GetState() == protocol.StateRunning
	liveThreadID := ""
	if cb := d.codexBridge(sessionID); cb != nil {
		liveThreadID = cb.threadID()
	}
	elig := d.evaluateSessionRewindEligibility(info, saved, hasLiveACPForkTip, liveThreadID, configured)
	if elig.backend == rewindBackendNone {
		return nil, elig.err()
	}

	if transcriptPath == "" && hasSaved {
		transcriptPath = saved.TranscriptPath
	}
	if hasSaved && saved.Request != nil {
		baseReq = proto.CloneOf(saved.Request)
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

	nextReq := proto.CloneOf(baseReq)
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
	// The session the rewind or fork starts runs in the sandbox this one ran
	// in, at least: one its launch can't run in is refused before the agent
	// forks the conversation, or its transcript is copied.
	if err := d.preflightLaunch(ctx, nextReq, saved.Sandbox); err != nil {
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
		forkedID, forkedPath, zeroTurns, err = d.rewindTranscriptSession(tctx, info, saved.Sandbox, transcriptPath, req.GetMessageId(), userTurnIdx)
	case rewindBackendThread:
		forkedID, forkedPath, zeroTurns, err = d.rewindCodexSession(tctx, sessionID, info, nextReq, saved, userTurnIdx, expectedConvID)
	}
	if err != nil {
		return nil, err
	}

	freshOMPACP := zeroTurns && saved.isOMPACPFor(info)
	if zeroTurns && !freshOMPACP {
		// A conversation of its own, in the sandbox the session ran in
		// at least, which its parent may have given it and its agent's
		// settings no longer do.
		id := newSessionID()
		if saved.Sandbox != "" {
			d.sessionMu.Lock()
			if d.sandboxSeeds == nil {
				d.sandboxSeeds = map[string]string{}
			}
			d.sandboxSeeds[id] = saved.Sandbox
			d.sessionMu.Unlock()
		}
		s, err := d.startSessionAs(ctx, id, nextReq, "")
		if err != nil {
			d.sessionMu.Lock()
			delete(d.sandboxSeeds, id)
			d.sessionMu.Unlock()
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
	s, err := d.openForkedSession(ctx, nextReq, forkedName, forkedID, forkedPath, forkedACPSessionID, saved.Sandbox, saved.PinnedRepo, saved.PinnedRemote, freshOMPACP)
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
	saved savedSession,
	userTurnIndex int,
	expectedConvID string,
) (forkedID, forkedPath string, zeroTurns bool, err error) {
	agentName := info.GetAgent()
	if saved.ExternalRemote || (saved.Request != nil && appserver.HasExternalRemoteFlag(saved.Request.GetArgs())) {
		return "", "", false, fmt.Errorf("%s rewind: external --remote sessions are not supported", agentName)
	}
	if userTurnIndex == 0 {
		return "", "", true, nil
	}

	launch, err := agentspec.ResolveWith(nextReq.GetAgent(), nextReq.GetProfile(), nextReq.GetArgs(), nextReq.GetEnv(), agentspec.ResolveOptions{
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
	launch.Sandbox = saved.Sandbox
	roots := sandboxRoots(info.GetProject(), d.projectDirs(info.GetProject()))
	runID := "rewind-" + newSessionID()
	if launch.Sandbox != "" {
		if err := d.checkSandbox(runID, agentName, &launch, roots); err != nil {
			return "", "", false, fmt.Errorf("%s rewind: %w", agentName, err)
		}
	}
	sandboxHome, err := d.withSandboxHome(agentName, &launch)
	if err != nil {
		return "", "", false, fmt.Errorf("%s rewind: agent home: %w", agentName, err)
	}
	if len(launch.Command) == 0 {
		return "", "", false, fmt.Errorf("%s rewind: missing command", agentName)
	}
	if _, native := agentreg.Native(agentName, launch.Command[0]); !native {
		return "", "", false, fmt.Errorf("%s rewind: requires native CLI", agentName)
	}
	// The app-server a rewind starts reads the session's configuration,
	// which a sandboxed session wrote: it runs in the sandbox too.
	var wrap func([]string) ([]string, error)
	if launch.Sandbox != "" {
		box, removeTemp, err := d.newSandbox(runID, agentName, launch.Sandbox, roots, sandboxHome, &launch.Launch)
		if err != nil {
			return "", "", false, fmt.Errorf("%s rewind: %w", agentName, err)
		}
		defer removeTemp()
		launch.Command = appserver.WithoutOwnSandbox(launch.Command)
		wrap = func(argv []string) ([]string, error) {
			return sandbox.Command(*box, appserver.WithoutOwnSandbox(argv))
		}
	}
	split := appserver.SplitRemoteLaunch(launch.Command)
	if split.ExternalRemote {
		return "", "", false, fmt.Errorf("%s rewind: external --remote sessions are not supported", agentName)
	}

	b := d.codexBridge(sessionID)
	threadID := info.GetConversationId()
	if b != nil && b.threadID() != "" {
		if expectedConvID != "" && b.threadID() != expectedConvID {
			return "", "", false, fmt.Errorf("%s rewind: conversation changed (expected %q, active %q)", agentName, expectedConvID, b.threadID())
		}
		threadID = b.threadID()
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
	}

	var res appserver.RewindThreadResult
	if client := b.currentClient(); client != nil {
		opts.ServerUserAgent = b.userAgent()
		res, err = appserver.RewindThread(ctx, client, opts)
	} else {
		// The app-server is a process of this node's the agent's
		// configuration starts: it reads its secret references.
		if err := d.resolveLaunchSecrets(ctx, nextReq.GetAgent(), nextReq.GetProfile(), nextReq.GetEnv(), &launch); err != nil {
			return "", "", false, fmt.Errorf("codex rewind: %w", err)
		}
		res, err = appserver.RewindThreadStdio(ctx, split.Program, launch.Env, opts, wrap)
	}
	if err != nil {
		return "", "", false, err
	}
	return res.ThreadID, res.Path, res.ZeroTurns, nil
}

// openForkedSession starts a brand-new Mako session bound to a freshly forked
// conversation ID and transcript path.
// A zero-turn OMP ACP rewind uses the same seed to keep the source protocol.
func (d *Daemon) openForkedSession(
	ctx context.Context,
	req *protocol.OpenSession,
	name, conversationID, transcriptPath, acpSessionID, sandboxOf string,
	pinnedRepo, pinnedRemote *string,
	freshOMPACP bool,
) (*session.Session, error) {
	if conversationID == "" && !freshOMPACP {
		return nil, errors.New("rewind: forked conversation ID is empty")
	}
	id := newSessionID()
	nodeID := d.config().NodeID
	caps := agentreg.Caps(req.GetAgent())
	if freshOMPACP || acpSessionID != "" || req.GetOmpAcp() || agentspec.IsACP(req.GetAgent(), d.agents()) {
		caps |= acp.Caps
	}
	seed := savedSession{
		Info: &protocol.SessionInfo{
			Id:             id,
			NodeId:         nodeID,
			Agent:          req.GetAgent(),
			Profile:        req.GetProfile(),
			Project:        req.GetProject(),
			ConversationId: conversationID,
			Name:           name,
			State:          protocol.StateStopped,
			Caps:           caps,
			Headless:       freshOMPACP,
		},
		Request:        proto.CloneOf(req),
		TranscriptPath: transcriptPath,
		ACPSessionID:   acpSessionID,
		ForceFresh:     freshOMPACP,
		Sandbox:        sandboxOf,
		PinnedRepo:     cloneStringPtr(pinnedRepo),
		PinnedRemote:   cloneStringPtr(pinnedRemote),
	}

	d.sessionMu.Lock()
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved[id] = seed
	d.sessionMu.Unlock()

	s, err := d.startSession(ctx, id, req)
	if err != nil {
		d.sessionMu.Lock()
		delete(d.saved, id)
		d.sessionMu.Unlock()
		return nil, err
	}
	return s, nil
}
