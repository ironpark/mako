package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/customactions"
	actionspec "github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var (
	errCustomActionsDirectSSH      = errors.New("custom actions require a Mako daemon and are not supported on direct-SSH hosts")
	errCustomActionsCheckLocalOnly = errors.New("check_only is only allowed on the local daemon socket")
	errCustomActionsExternalCreate = errors.New("mako.sessions.open is disabled for external AHP front-ends without ahp.allow_create")
)

var customActionLifecycleTopics = map[session.LifecycleEventKind]string{
	session.LifecycleStatus:        actionspec.EventSessionStatus,
	session.LifecycleTurnCompleted: actionspec.EventSessionDone,
}

func (d *Daemon) allowExternalCreate(ctx context.Context) bool {
	if !isExternalFrontEnd(ctx) {
		return true
	}
	return d.config().AHP.AllowCreate
}

func (d *Daemon) customActionsDir() string {
	if dir := strings.TrimSpace(d.dir); dir != "" {
		return dir
	}
	dir, _ := config.Dir()
	return dir
}

func (d *Daemon) actionsEngine() *customactions.Engine {
	d.actionsMu.Lock()
	defer d.actionsMu.Unlock()
	if d.customActions != nil {
		return d.customActions
	}
	dir := d.customActionsDir()
	var scriptPath, cacheDir string
	if dir != "" {
		scriptPath = filepath.Join(dir, "actions.js")
		cacheDir = filepath.Join(dir, "plugin-data", ".compiled", "_qngg")
	}
	d.customActions = customactions.New(customactions.Config{
		ScriptPath: scriptPath,
		CacheDir:   cacheDir,
		Host:       daemonCustomActionsHost{d: d},
		Logger:     d.log,
		OnChange: func() {
			d.changes.fireConfig()
			d.pokeStatus()
		},
	})
	return d.customActions
}

func (d *Daemon) startCustomActions(ctx context.Context) {
	d.actionsEngine().Start(ctx)
}

func (d *Daemon) closeCustomActions() {
	d.actionsMu.Lock()
	eng := d.customActions
	d.customActions = nil
	d.actionsMu.Unlock()
	if eng != nil {
		eng.Close()
	}
}

func (d *Daemon) customActionsTopicWanted(topic string) bool {
	if topic == "" {
		return false
	}
	d.actionsMu.Lock()
	eng := d.customActions
	d.actionsMu.Unlock()
	if eng == nil {
		return false
	}
	return eng.TopicWanted(topic)
}

func (d *Daemon) emitCustomActionLifecycle(topic string, info *protocol.SessionInfo, prevStatus, turnID string) {
	if topic == "" || !d.peerVisibleSessionInfo(info) {
		return
	}
	d.actionsMu.Lock()
	eng := d.customActions
	d.actionsMu.Unlock()
	if eng == nil || !eng.TopicWanted(topic) {
		return
	}
	var exitCode *int64
	if info.ExitCode != nil {
		v := info.GetExitCode()
		exitCode = &v
	}
	eng.Emit(topic, customactions.LifecycleEvent{
		Event:          topic,
		NodeID:         info.GetNodeId(),
		SessionID:      info.GetId(),
		Agent:          info.GetAgent(),
		Profile:        info.GetProfile(),
		Name:           info.GetName(),
		Title:          protocol.BareTitle(info.GetTitle()),
		Project:        info.GetProject(),
		Branch:         info.GetBranch(),
		State:          string(info.GetState()),
		Status:         string(info.GetStatus()),
		PreviousStatus: prevStatus,
		TurnID:         turnID,
		ExitCode:       exitCode,
	})
}

func (d *Daemon) publishCustomActionSession(topic string, snapshot func() *protocol.SessionInfo) {
	if !d.customActionsTopicWanted(topic) {
		return
	}
	info := snapshot()
	if !d.peerVisibleSessionInfo(info) {
		return
	}
	d.emitCustomActionLifecycle(topic, info, "", "")
}

// --- Host Implementation (mako.sessions.{list,open,send,rename}) ---

type daemonCustomActionsHost struct {
	d *Daemon
}

func (h daemonCustomActionsHost) NodeID() string {
	return h.d.config().NodeID
}

func sessionInfoToCustomSummary(info *protocol.SessionInfo) customactions.SessionSummary {
	if info == nil {
		return customactions.SessionSummary{}
	}
	return customactions.SessionSummary{
		ID:              info.GetId(),
		NodeID:          info.GetNodeId(),
		Agent:           info.GetAgent(),
		Profile:         info.GetProfile(),
		Name:            info.GetName(),
		Title:           protocol.BareTitle(info.GetTitle()),
		Project:         info.GetProject(),
		Branch:          info.GetBranch(),
		State:           string(info.GetState()),
		Status:          string(info.GetStatus()),
		ParentSessionID: info.GetParentSessionId(),
	}
}

func splitCustomActionAgentTarget(agentStr, profileStr string) (string, string) {
	a := strings.TrimSpace(agentStr)
	p := strings.TrimSpace(profileStr)
	if before, after, ok := strings.Cut(a, ":"); ok {
		a = strings.TrimSpace(before)
		if p == "" {
			p = strings.TrimSpace(after)
		}
	}
	return a, p
}

func (h daemonCustomActionsHost) ListSessions(_ context.Context) ([]customactions.SessionSummary, error) {
	// Always use peer-safe listing so direct-SSH sessions are never exposed.
	list := h.d.listSessionsForCaller(true)
	out := make([]customactions.SessionSummary, 0, len(list))
	for _, info := range list {
		if !h.d.peerVisibleSessionInfo(info) {
			continue
		}
		out = append(out, sessionInfoToCustomSummary(info))
	}
	return out, nil
}

func (h daemonCustomActionsHost) OpenSession(ctx context.Context, req customactions.OpenSessionRequest) (customactions.SessionSummary, error) {
	if !h.d.allowExternalCreate(ctx) {
		return customactions.SessionSummary{}, errCustomActionsExternalCreate
	}
	agentName, profile := splitCustomActionAgentTarget(req.Agent, req.Profile)
	if agentName == "" {
		return customactions.SessionSummary{}, errors.New("mako.sessions.open: agent is required")
	}
	project := strings.TrimSpace(req.Project)
	if project != "" {
		project = filepath.Clean(project)
	}
	openReq := &protocol.OpenSession{
		Agent:   agentName,
		Profile: profile,
		Project: project,
		Prompt:  req.Prompt,
		Name:    strings.Join(strings.Fields(req.Name), " "),
		Args:    slices.Clone(req.Args),
	}
	if req.Worktree || strings.TrimSpace(req.Branch) != "" {
		openReq.Worktree = &protocol.Worktree{
			Branch: strings.TrimSpace(req.Branch),
		}
	}
	origin := launchgate.SandboxOrigin{
		FolderTaint: h.d.folderSandbox(project),
	}
	spawnCtx := ctx
	if callerSID := customactions.CallerSessionID(ctx); callerSID != "" {
		pmode, pknown := h.d.storeSessions().Sandbox(callerSID)
		if !pknown {
			return customactions.SessionSummary{}, fmt.Errorf("mako.sessions.open: unknown invoking session %q: cannot determine sandbox", callerSID)
		}
		openReq.ParentSessionId = callerSID
		floor := pmode
		if ref, refErr := h.d.storeSessions().LiveExecRef(callerSID); refErr == nil && !ref.IsZero() {
			origin.Parent = ref
			floor = launchgate.JoinFloors(floor, ref.Origin().SandboxFloor)
		}
		origin.ParentFloor = floor
		spawnCtx = withSandboxFloor(spawnCtx, floor)
	}
	s, err := h.d.openSession(launchgate.WithOrigin(spawnCtx, origin), openReq)
	if err != nil {
		return customactions.SessionSummary{}, err
	}
	return sessionInfoToCustomSummary(h.d.withHead(s.Info())), nil
}

func (h daemonCustomActionsHost) SendSession(ctx context.Context, req customactions.SendSessionRequest) (customactions.SessionSummary, error) {
	id := strings.TrimSpace(req.SessionID)
	if id == "" {
		return customactions.SessionSummary{}, errors.New("mako.sessions.send: sessionId is required")
	}
	if !h.d.peerVisibleLocalSession(id) {
		return customactions.SessionSummary{}, fmt.Errorf("unknown session %q", id)
	}
	s, ok := h.d.sessions.get(id)
	if !ok || !h.d.peerVisibleSessionInfo(s.Info()) {
		return customactions.SessionSummary{}, fmt.Errorf("session %q is not running on this node", id)
	}
	sendReq := &protocol.Send{
		SessionId: id,
		Text:      req.Text,
		Raw:       req.Raw,
	}
	if req.Enter {
		if req.Raw {
			sendReq.KeyNames = []string{"Enter"}
		} else {
			sendReq.Keys = []byte("\r")
		}
	}
	if err := h.d.sendRequestToSession(ctx, s, sendReq); err != nil {
		return customactions.SessionSummary{}, err
	}
	return sessionInfoToCustomSummary(h.d.withHead(s.Info())), nil
}

func (h daemonCustomActionsHost) RenameSession(_ context.Context, sessionID, name string) (customactions.SessionSummary, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return customactions.SessionSummary{}, errors.New("mako.sessions.rename: sessionId is required")
	}
	if !h.d.peerVisibleLocalSession(id) {
		return customactions.SessionSummary{}, fmt.Errorf("unknown session %q", id)
	}
	cleanName := strings.Join(strings.Fields(name), " ")
	if len(cleanName) > maxSessionName {
		return customactions.SessionSummary{}, fmt.Errorf("a session name is at most %d bytes", maxSessionName)
	}
	info, err := h.d.renameSession(id, cleanName)
	if err != nil {
		return customactions.SessionSummary{}, err
	}
	return sessionInfoToCustomSummary(h.d.withHead(info)), nil
}

// --- RPC Handlers (tags 284..291) ---

func (d *Daemon) handleListCustomActions(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, err := protocol.Body[*protocol.ListCustomActions](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	isCheck := req.GetCheckOnly() || len(req.GetCheckSource()) > 0
	if isCheck {
		if fromPeer || isFromPeer(ctx) || isExternalFrontEnd(ctx) || !d.local(req.GetNodeId()) {
			return errCustomActionsCheckLocalOnly
		}
		if len(req.GetCheckSource()) > 0 && !req.GetCheckOnly() {
			return errors.New("check_source requires check_only")
		}
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errCustomActionsDirectSSH
	}
	if !d.local(req.GetNodeId()) && isLocalOnlyAHP(ctx) {
		return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply *protocol.CustomActions
	if d.local(req.GetNodeId()) {
		if req.GetCheckOnly() {
			var src []byte
			if len(req.GetCheckSource()) > 0 {
				src = req.GetCheckSource()
			}
			reply, err = d.actionsEngine().Check(reqCtx, src)
		} else {
			reply, err = d.actionsEngine().List(reqCtx, req.GetReload())
		}
	} else {
		reply, err = forward[*protocol.CustomActions](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeCustomActions, env.GetId(), reply)
}

func (d *Daemon) handleRunCustomAction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, err := protocol.Body[*protocol.RunCustomAction](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errCustomActionsDirectSSH
	}
	if !d.local(req.GetNodeId()) {
		if isLocalOnlyAHP(ctx) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
		if !d.allowExternalCreate(ctx) {
			return errCustomActionsExternalCreate
		}
	}
	if (fromPeer || isFromPeer(ctx)) && d.local(req.GetNodeId()) {
		if sid := strings.TrimSpace(req.GetSessionId()); sid != "" && !d.peerVisibleLocalSession(sid) {
			return errPeerSSHHostDenied
		}
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply *protocol.CustomActionResult
	if d.local(req.GetNodeId()) {
		reply, err = d.actionsEngine().Run(reqCtx, req)
	} else {
		if sid := strings.TrimSpace(req.GetSessionId()); sid != "" && !d.remoteOwnsSession(req.GetNodeId(), sid) {
			if rerr := d.refuseRemoteFromSandbox(sid); rerr != nil {
				return rerr
			}
		}
		reply, err = forward[*protocol.CustomActionResult](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeCustomActionResult, env.GetId(), reply)
}

func (d *Daemon) handleAnswerActionPrompt(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.AnswerActionPrompt](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errCustomActionsDirectSSH
	}
	if !d.local(req.GetNodeId()) && isLocalOnlyAHP(ctx) {
		return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply *protocol.AnswerActionPromptResult
	if d.local(req.GetNodeId()) {
		reply, err = d.actionsEngine().AnswerPrompt(req.GetPromptId(), req.GetValue(), req.GetCancelled())
	} else {
		reply, err = forward[*protocol.AnswerActionPromptResult](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeAnswerActionPromptResult, env.GetId(), reply)
}

func (d *Daemon) handleWatchActionPrompts(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) (err error) {
	req, err := protocol.Body[*protocol.WatchActionPrompts](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	targetNode := strings.TrimSpace(req.GetNodeId())
	if d.isDirectSSH(targetNode) {
		return errCustomActionsDirectSSH
	}
	if targetNode != "" && !d.local(targetNode) {
		if isLocalOnlyAHP(ctx) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", targetNode)
		}
		node, nerr := d.node(targetNode)
		if nerr != nil {
			return nerr
		}
		if rev := node.GetRevision(); rev > 0 && rev < protocol.RevisionCustomActions {
			return &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "custom actions require an updated daemon on the target node",
			}
		}
		relayed := proto.CloneOf(req)
		relayed.LocalOnly = true
		return d.relayToPeer(ctx, protocol.TypeWatchActionPrompts, relayed, stream)
	}

	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()

	h := watchStreamHangup(stream, wcancel)
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()

	eventsCh := make(chan *protocol.ActionPromptEvent, 64)
	pushEvent := func(ev *protocol.ActionPromptEvent) error {
		select {
		case eventsCh <- ev:
			return nil
		case <-wctx.Done():
			return wctx.Err()
		}
	}

	var bgWG sync.WaitGroup
	defer func() {
		wcancel()
		bgWG.Wait()
	}()

	selfID := d.config().NodeID
	bgWG.Go(func() {
		_ = d.actionsEngine().WatchPrompts(wctx, func(ev *protocol.ActionPromptEvent) error {
			cp := proto.CloneOf(ev)
			if cp.NodeId == "" {
				cp.NodeId = selfID
			}
			if cp.Prompt != nil && cp.Prompt.NodeId == "" {
				cp.Prompt.NodeId = selfID
			}
			return pushEvent(cp)
		})
	})

	// Local front-ends subscribing with an empty node_id and local_only == false
	// also receive live prompts from reachable mesh peers (never re-fanned out
	// on peer streams, local_only streams, or SSH daemon-tunnel peer watches).
	if !req.GetLocalOnly() && !fromPeer && !isFromPeer(ctx) && targetNode == "" && !isLocalOnlyAHP(ctx) {
		bgWG.Go(func() {
			d.watchMeshPeerActionPrompts(wctx, pushEvent)
		})
	}

	for {
		select {
		case ev := <-eventsCh:
			if err := stream.Send(protocol.TypeActionPromptEvent, env.GetId(), ev); err != nil {
				return err
			}
		case gerr := <-h.gone:
			return gerr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (d *Daemon) watchMeshPeerActionPrompts(ctx context.Context, push func(*protocol.ActionPromptEvent) error) {
	feed, stopFeed := d.changes.watch()
	defer stopFeed()

	var mu sync.Mutex
	watching := map[string]context.CancelFunc{}
	var peerWG sync.WaitGroup
	defer func() {
		mu.Lock()
		for _, cancel := range watching {
			cancel()
		}
		mu.Unlock()
		peerWG.Wait()
	}()

	syncPeers := func() {
		wanted := map[string]bool{}
		for peerID := range d.routing() {
			if peerID != "" && !d.local(peerID) && d.peerVisibleNode(peerID) {
				wanted[peerID] = true
			}
		}
		if d.ssh != nil {
			for _, n := range d.ssh.nodes() {
				nid := n.GetId()
				if d.ssh.isDaemonTunnel(nid) {
					wanted[nid] = true
				}
			}
		}

		mu.Lock()
		for peerID, cancel := range watching {
			if !wanted[peerID] {
				cancel()
				delete(watching, peerID)
			}
		}
		for peerID := range wanted {
			if _, ok := watching[peerID]; ok {
				continue
			}
			pctx, pcancel := context.WithCancel(ctx)
			watching[peerID] = pcancel
			targetID := peerID
			peerWG.Go(func() {
				d.followOnePeerActionPrompts(pctx, targetID, push)
			})
		}
		mu.Unlock()
	}

	syncPeers()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ch := <-feed:
			if ch.GetNodes() {
				syncPeers()
			}
		case <-ticker.C:
			syncPeers()
		}
	}
}

func isUnsupportedPeerActionWatchErr(err error) bool {
	if err == nil {
		return false
	}
	if protocol.HasCode(err, protocol.CodeUnsupported) {
		return true
	}
	// Pre-revision-88 daemons reject unknown peer message types before switch
	// dispatch with "<empty> is only allowed on the local daemon socket".
	return strings.Contains(err.Error(), "only allowed on the local daemon socket")
}

func (d *Daemon) followOnePeerActionPrompts(ctx context.Context, peerID string, push func(*protocol.ActionPromptEvent) error) {
	openPrompts := map[string]*protocol.ActionPrompt{}
	flushOpen := func() {
		for pid, p := range openPrompts {
			delete(openPrompts, pid)
			_ = push(&protocol.ActionPromptEvent{
				PromptId:  pid,
				NodeId:    peerID,
				Closed:    true,
				Cancelled: true,
				Prompt:    p,
			})
		}
	}
	defer flushOpen()

	for ctx.Err() == nil {
		node, err := d.node(peerID)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}
		if rev := node.GetRevision(); rev > 0 && rev < protocol.RevisionCustomActions {
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
				continue
			}
		}
		openCtx, openCancel := context.WithTimeout(ctx, 10*time.Second)
		peerStream, err := d.peerStream(openCtx, node)
		openCancel()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}

		stop := context.AfterFunc(ctx, func() { _ = peerStream.Hangup() })
		// Always set LocalOnly: true so remote daemons never cascade WatchActionPrompts
		// fan-out. Keep NodeId: peerID on IVNP mesh streams so intermediate `via`
		// hops relay the watch to multi-hop targets instead of serving their own
		// prompts; prepareDaemonRequest clears NodeId only for SSH daemon tunnels.
		var wireReq routed = &protocol.WatchActionPrompts{
			NodeId:    peerID,
			LocalOnly: true,
		}
		if d.ssh != nil && d.ssh.isDaemonTunnel(peerID) {
			wireReq = d.ssh.prepareDaemonRequest(peerID, wireReq)
		}

		sendErr := peerStream.Send(protocol.TypeWatchActionPrompts, "", wireReq)
		var recvErr error
		if sendErr == nil {
			for {
				env, rerr := peerStream.Recv()
				if rerr != nil {
					recvErr = rerr
					break
				}
				ev, rerr := transport.Reply[*protocol.ActionPromptEvent](env)
				if rerr != nil {
					recvErr = rerr
					break
				}
				cp := proto.CloneOf(ev)
				cp.NodeId = peerID
				if cp.Prompt != nil {
					cp.Prompt.NodeId = peerID
				}
				if cp.GetOpened() && cp.GetPromptId() != "" {
					openPrompts[cp.GetPromptId()] = proto.CloneOf(cp.GetPrompt())
				} else if cp.GetClosed() && cp.GetPromptId() != "" {
					delete(openPrompts, cp.GetPromptId())
				}
				if perr := push(cp); perr != nil {
					recvErr = perr
					break
				}
			}
		} else {
			recvErr = sendErr
		}
		stop()
		_ = peerStream.Close()
		flushOpen()

		if ctx.Err() != nil {
			return
		}
		if isUnsupportedPeerActionWatchErr(recvErr) {
			// Older peer daemon without custom actions support; back off.
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}
