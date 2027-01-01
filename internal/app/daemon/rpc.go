package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/meshreach"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// routed is a request addressed to a node.
type routed interface {
	proto.Message
	GetNodeId() string
}

func (d *Daemon) isDirectSSH(nodeID string) bool {
	return d.ssh != nil && d.ssh.isDirect(strings.TrimSpace(nodeID))
}

type sessionTargeted interface {
	GetSessionId() string
}

type sourceSessionTargeted interface {
	GetSourceSessionId() string
}

func localSessionID(req any) string {
	if st, ok := req.(sessionTargeted); ok {
		return st.GetSessionId()
	}
	if st, ok := req.(sourceSessionTargeted); ok {
		return st.GetSourceSessionId()
	}
	return ""
}

// ownsLocalSSHSession reports whether this daemon holds a direct-SSH session id
// belonging to SSH host nodeID (for example an exited direct session kept
// locally after nodeID switched to daemon mode).
func (d *Daemon) ownsLocalSSHSession(nodeID, id string) bool {
	nodeID = strings.TrimSpace(nodeID)
	id = strings.TrimSpace(id)
	if d == nil || id == "" || !isSSHNodeID(nodeID) {
		return false
	}
	if d.sessions != nil {
		if s, ok := d.sessions.get(id); ok && s.Info().GetNodeId() == nodeID {
			return true
		}
	}
	if rec, kept := d.storeSessions().Get(id); kept && rec.Def.NodeID == nodeID {
		return true
	}
	return false
}

// sessionMatchesTarget reports whether a local session belonging to
// sessionNodeID is in scope for a request addressed to targetNodeID.
// Empty targetNodeID preserves the legacy local default; explicit non-local
// targets must match sessionNodeID exactly so a direct-SSH request cannot
// address another SSH host's or the local machine's session by bare ID.
func (d *Daemon) sessionMatchesTarget(targetNodeID, sessionNodeID string) bool {
	targetNodeID = strings.TrimSpace(targetNodeID)
	sessionNodeID = strings.TrimSpace(sessionNodeID)
	if targetNodeID == "" {
		return true
	}
	if d.local(targetNodeID) {
		return !isSSHNodeID(sessionNodeID)
	}
	return sessionNodeID == targetNodeID
}

// scopedSession looks up a live session by id and verifies it matches
// targetNodeID.
func (d *Daemon) scopedSession(targetNodeID, id string) (*session.Session, bool) {
	s, ok := d.sessions.get(id)
	if !ok {
		return nil, false
	}
	if !d.sessionMatchesTarget(targetNodeID, s.Info().GetNodeId()) {
		return nil, false
	}
	return s, true
}

// scopedSavedRecord looks up a committed session record by id and verifies it
// matches targetNodeID.
func (d *Daemon) scopedSavedRecord(targetNodeID, id string) (*sessionstore.Record, bool) {
	rec, ok := d.storeSessions().Get(id)
	if !ok || rec == nil {
		return nil, false
	}
	nodeID := rec.Def.NodeID
	if nodeID == "" {
		nodeID = d.config().NodeID
	}
	if !d.sessionMatchesTarget(targetNodeID, nodeID) {
		return nil, false
	}
	return rec, true
}

// onDirectSSH runs work with the connection of nodeID, a host reached over
// plain SSH: its configuration, control socket, and home folder. Such a host
// has no daemon to forward a request to, so a caller inside this daemon
// must take this way rather than forward, which only reaches daemons.
func onDirectSSH[R any](ctx context.Context, d *Daemon, nodeID string, work func(host config.SSHHost, ctrl, home string) (R, error)) (R, error) {
	if isFromPeer(ctx) {
		var zero R
		return zero, errPeerSSHHostDenied
	}
	nodeID = strings.TrimSpace(nodeID)
	if d == nil || d.ssh == nil {
		var zero R
		return zero, errors.New("SSH hosts are not active")
	}
	host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, nodeID)
	if err != nil {
		var zero R
		return zero, err
	}
	return work(host, ctrl, home)
}

// serveWithDirect is serve, also routing direct-SSH nodes and locally-owned
// direct-SSH sessions to local work (while daemon-tunneled SSH nodes forward
// through peerStream).
func serveWithDirect[Req routed, Reply proto.Message](d *Daemon, ctx context.Context, stream *transport.Stream, env *protocol.Envelope,
	replyType protocol.Type, work func(Req) (Reply, error)) error {
	req, err := protocol.Body[Req](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	var reply Reply
	if d.local(req.GetNodeId()) || d.isDirectSSH(req.GetNodeId()) || d.ownsLocalSSHSession(req.GetNodeId(), localSessionID(req)) {
		reply, err = work(req)
	} else {
		if within := transport.Within(env); within > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, within)
			defer cancel()
		}
		reply, err = forward[Reply](ctx, d, env.Type(), req)
	}
	if err != nil {
		return err
	}
	return stream.Send(replyType, env.GetId(), reply)
}

// serveWithDirectCtx is serveWithDirect passing a request-scoped context to
// work that honors the envelope's within_ms deadline on local requests and
// cancels promptly if the caller disconnects or resets stream while work is
// running. It cleans up its disconnect watcher before sending the reply so
// callers that reuse a stream across sequential requests remain unaffected.
func serveWithDirectCtx[Req routed, Reply proto.Message](d *Daemon, ctx context.Context, stream *transport.Stream, env *protocol.Envelope,
	replyType protocol.Type, work func(context.Context, Req) (Reply, error)) error {
	req, err := protocol.Body[Req](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply Reply
	if d.local(req.GetNodeId()) || d.isDirectSSH(req.GetNodeId()) || d.ownsLocalSSHSession(req.GetNodeId(), localSessionID(req)) {
		reply, err = work(reqCtx, req)
	} else {
		reply, err = forward[Reply](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(replyType, env.GetId(), reply)
}

// requestContext derives a context from ctx bounded by transport.Within(env)
// (when positive) and cancelled promptly if stream reaches EOF or errors while
// the request is in flight. Call stop before writing the reply or returning to
// serveStream's read loop so the watcher exits and clears any read deadline.
func requestContext(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) (context.Context, func()) {
	reqCtx, cancel := context.WithCancel(ctx)
	var timeoutCancel context.CancelFunc
	if within := transport.Within(env); within > 0 {
		reqCtx, timeoutCancel = context.WithTimeout(reqCtx, within)
	}
	cleanupCtx := func() {
		if timeoutCancel != nil {
			timeoutCancel()
		}
		cancel()
	}
	if stream == nil || stream.SetReadDeadline(time.Time{}) != nil {
		return reqCtx, cleanupCtx
	}

	var stopping atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [1]byte
		for {
			if stopping.Load() {
				return
			}
			n, err := stream.Read(buf[:])
			if n > 0 {
				_ = stream.PushBackByte(buf[0])
				return
			}
			if stopping.Load() {
				return
			}
			if err != nil {
				if isReadTimeout(err) {
					return
				}
				cancel()
				return
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			stopping.Store(true)
			_ = stream.SetReadDeadline(time.Unix(1, 0))
			<-done
			_ = stream.SetReadDeadline(time.Time{})
			cleanupCtx()
		})
	}
	return reqCtx, stop
}

func isReadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// serve answers a request this node's own work answers, or a peer does for
// another node: the decode, forward and reply every routed request shares.
func serve[Req routed, Reply proto.Message](d *Daemon, ctx context.Context, stream *transport.Stream, env *protocol.Envelope,
	replyType protocol.Type, work func(Req) (Reply, error)) error {
	req, err := protocol.Body[Req](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	var reply Reply
	if d.local(req.GetNodeId()) {
		reply, err = work(req)
	} else {
		// The asker's bound goes on with it.
		if within := transport.Within(env); within > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, within)
			defer cancel()
		}
		reply, err = forward[Reply](ctx, d, env.Type(), req)
	}
	if err != nil {
		return err
	}
	return stream.Send(replyType, env.GetId(), reply)
}

// forwardWithin bounds the wait for a peer's reply to a request passed on
// for an asker that set no bound, as an older front-end: a peer that takes
// the request and never answers would otherwise hold the request, and the
// stream to it, for as long as the daemon runs.
const forwardWithin = 2 * time.Minute

// forward makes a request of a peer for the node it is addressed to,
// telling the peer how long it is waited for: the asker's bound less this
// daemon's margin of it (meshreach.Bound). A request that fails on the way,
// or is not answered, is a protocol.NodeUnreachable; what the node itself
// answers, an error too, is passed on as it is.
func forward[R proto.Message](ctx context.Context, d *Daemon, typ protocol.Type, req routed) (R, error) {
	ctx, cancel := meshreach.Bound(ctx, forwardWithin)
	defer cancel()
	var zero R
	stream, to, err := d.streamForHopLane(ctx, req, laneForType(typ))
	if err != nil {
		return zero, err
	}
	defer stream.Close()
	wireReq := req
	tunneled := d.ssh != nil && d.ssh.isDaemonTunnel(req.GetNodeId())
	if tunneled {
		wireReq = d.ssh.prepareDaemonRequest(req.GetNodeId(), req)
	}
	reply, err := transport.Ask[R](ctx, stream, typ, wireReq)
	if err != nil {
		if meshreach.Answered(err) {
			return zero, err
		}
		// The one that did not answer is the one asked: a node past it
		// that did not is said so by it, within its own margin.
		if to == nil {
			return zero, err
		}
		return zero, d.unreached(to, protocol.ReachReply, err)
	}
	if tunneled {
		reply = stampTunnelReply(d, req.GetNodeId(), reply)
	}
	return reply, nil
}

// open sends req to the node it names, as forward does, and keeps the
// stream for what follows the reply on it, as a claim or a device's
// connection. ctx bounds the wait for the reply.
func open[R proto.Message](ctx context.Context, d *Daemon, typ protocol.Type, req routed) (R, *transport.Stream, error) {
	var zero R
	stream, err := d.streamForLane(ctx, req, laneForType(typ))
	if err != nil {
		return zero, nil, err
	}
	wireReq := req
	tunneled := d.ssh != nil && d.ssh.isDaemonTunnel(req.GetNodeId())
	if tunneled {
		wireReq = d.ssh.prepareDaemonRequest(req.GetNodeId(), req)
	}
	reply, err := transport.CallContext[R](ctx, stream, typ, wireReq)
	if err != nil {
		stream.Close()
		return zero, nil, err
	}
	if tunneled {
		reply = stampTunnelReply(d, req.GetNodeId(), reply)
	}
	return reply, stream, nil
}

func restampNodeID(si *protocol.SessionInfo, remoteID, nodeID string) (*protocol.SessionInfo, bool) {
	if si == nil {
		return nil, false
	}
	if on := si.GetNodeId(); on != "" && remoteID != "" && on != remoteID {
		return si, false
	}
	cp := proto.CloneOf(si)
	cp.NodeId = nodeID
	if remoteID != "" && cp.GetParentNodeId() == remoteID {
		cp.ParentNodeId = nodeID
	}
	return cp, true
}

// stampTunnelReply rewrites a tunneled remote makod's internal NodeId on
// SessionInfo replies (and result envelopes embedding SessionInfo) to the SSH
// host's nodeID ("ssh:<id>"), matching ownSessions so callers that immediately
// attach or address follow-up RPCs route back through the SSH tunnel rather
// than an unreachable mesh NodeId.
func stampTunnelReply[R proto.Message](d *Daemon, nodeID string, reply R) R {
	remoteID := d.ssh.remoteNodeID(nodeID)
	switch v := any(reply).(type) {
	case *protocol.SessionInfo:
		if cp, ok := restampNodeID(v, remoteID, nodeID); ok {
			return any(cp).(R)
		}
	case *protocol.BranchSessionResult:
		if v != nil {
			if cpSI, ok := restampNodeID(v.GetSession(), remoteID, nodeID); ok {
				cp := proto.CloneOf(v)
				cp.Session = cpSI
				return any(cp).(R)
			}
		}
	case *protocol.SwitchSessionAgentResult:
		if v != nil {
			if cpSI, ok := restampNodeID(v.GetSession(), remoteID, nodeID); ok {
				cp := proto.CloneOf(v)
				cp.Session = cpSI
				return any(cp).(R)
			}
		}
	case *protocol.PromoteToWorktreeResult:
		if v != nil {
			if cpSI, ok := restampNodeID(v.GetSession(), remoteID, nodeID); ok {
				cp := proto.CloneOf(v)
				cp.Session = cpSI
				return any(cp).(R)
			}
		}
	case *protocol.ImportedExternalACPSession:
		if v != nil {
			if cpSI, ok := restampNodeID(v.GetSession(), remoteID, nodeID); ok {
				cp := proto.CloneOf(v)
				cp.Session = cpSI
				return any(cp).(R)
			}
		}
	}
	return reply
}

// streamFor opens a stream to a peer for the node req is addressed to on LaneControl.
func (d *Daemon) streamFor(ctx context.Context, req routed) (*transport.Stream, error) {
	return d.streamForLane(ctx, req, p2p.LaneControl)
}

func (d *Daemon) streamForLane(ctx context.Context, req routed, lane p2p.Lane) (*transport.Stream, error) {
	stream, _, err := d.streamForHopLane(ctx, req, lane)
	return stream, err
}

func (d *Daemon) streamForHop(ctx context.Context, req routed) (*transport.Stream, *protocol.Node, error) {
	return d.streamForHopLane(ctx, req, p2p.LaneControl)
}

func (d *Daemon) streamForHopLane(ctx context.Context, req routed, lane p2p.Lane) (*transport.Stream, *protocol.Node, error) {
	node, err := d.nodeFor(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	return d.peerStreamHopLane(ctx, node, lane)
}

func (d *Daemon) nodeFor(ctx context.Context, req routed) (*protocol.Node, error) {
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return nil, err
	}
	node, err := d.node(req.GetNodeId())
	if err != nil {
		return nil, err
	}
	if open, ok := req.(*protocol.OpenSession); ok && open.GetOmpAcp() && node.GetRevision() < protocol.RevisionOMPACP {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "OMP ACP requires an updated daemon on the target node",
		}
	}
	if _, ok := req.(*protocol.OMPAction); ok && node.GetRevision() < protocol.RevisionOMPRPCControls {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "OMP RPC controls require an updated daemon on the target node",
		}
	}
	if _, ok := req.(*protocol.BranchSessionFromTurn); ok && node.GetRevision() < protocol.RevisionBranchSession {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "branching from a turn requires an updated daemon on the target node",
		}
	}
	switch req.(type) {
	case *protocol.ListMetaPrompts, *protocol.SaveMetaPrompt, *protocol.DeleteMetaPrompt,
		*protocol.RunMetaPrompt:
		if node.GetRevision() < protocol.RevisionMetaPrompts {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "meta prompts require an updated daemon on the target node",
			}
		}
	case *protocol.ListInstructions, *protocol.SaveInstruction, *protocol.DeleteInstruction,
		*protocol.PreviewInstructions:
		if node.GetRevision() < protocol.RevisionInstructions {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "agent instructions require an updated daemon on the target node",
			}
		}
	case *protocol.ListExternalACPSessions, *protocol.ImportExternalACPSession:
		if node.GetRevision() < protocol.RevisionACPSessionDiscovery {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "external ACP session discovery requires an updated daemon on the target node",
			}
		}
	case *protocol.ListConnectedClients, *protocol.TriggerClientAction:
		if node.GetRevision() < protocol.RevisionClientActions {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "connected client actions require an updated daemon on the target node",
			}
		}
	case *protocol.ListCustomActions, *protocol.RunCustomAction,
		*protocol.WatchActionPrompts, *protocol.AnswerActionPrompt:
		if isLocalOnlyAHP(ctx) {
			return nil, errors.New("ahp scope is local; remote nodes are not allowed")
		}
		if rev := node.GetRevision(); rev > 0 && rev < protocol.RevisionCustomActions {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "custom actions require an updated daemon on the target node",
			}
		}
	case *protocol.OpenTarget, *protocol.WatchOpenTargets:
		if node.GetRevision() < protocol.RevisionOpenAndAtomicCopy {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "remote open targets require an updated daemon on the target node",
			}
		}
	case *protocol.DetectSessionPorts:
		if node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionForward {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "session port detection requires an updated daemon on the target node",
			}
		}
	}
	if fo, ok := req.(*protocol.FileOp); ok && (fo.GetReplace() || fo.GetMtimeUnixNano() != 0 || fo.GetMode() != 0) && node.GetRevision() < protocol.RevisionOpenAndAtomicCopy {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "atomic file replace requires an updated daemon on the target node",
		}
	}
	return node, nil
}
