// Package mobiled implements the lightweight mobile relay daemon used by
// app/mobile (Android AAR). It joins the IVNP mesh, manages peer trust and
// discovery, holds and syncs CRDT workspace state, watches approvals/secrets,
// and forwards all remote node RPCs and streams (terminal attach, chat,
// plugin blocks, git, files, tunnels) without linking local desktop/server
// hosting runtimes (PTY/gostty, ACP, Wasm/qngg, SQLite, go-git).
package mobiled

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/daemonlock"
	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/meshreach"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	peerTTL         = 2 * time.Minute
	forwardWithin   = 2 * time.Minute
	relayOpenWithin = 30 * time.Second
)

// routed is a protocol request addressed to a target node.
type routed interface {
	proto.Message
	GetNodeId() string
}

// Daemon is a lightweight IVNP mesh peer and front-end relay node.
type Daemon struct {
	cfgMu   sync.Mutex
	cfgSnap atomic.Pointer[config.Config]
	log     *slog.Logger
	dir     string
	socket  string
	ln      net.Listener

	p2p          *p2p.Host
	p2pPtr       atomic.Pointer[p2p.Host]
	p2pErr       atomic.Pointer[string]
	keyPrint     string
	ownerPrint   string
	peers        *peerTable
	known        *knownnodes.Book // which peer is which node
	remote       peerReports
	held         meshroute.Held
	router       meshroute.Router // how it reaches the nodes; see routing
	changes      notifier
	stateSenders stateSenders
	stateEncoder *meshstate.Encoder
	approvals    approvalTracker
	access       accessRequests
	pairing      pairing
	workspace    workspaces

	mu                sync.Mutex
	linking           map[string]*linkTry
	fetching          map[string]bool
	staticPeers       map[string]*staticSpec
	staticWG          sync.WaitGroup
	ctx               context.Context
	ready             chan struct{}
	statusPoke        chan struct{}
	mdnsAdvRefresh    chan struct{}
	mdnsBrowseRefresh chan struct{}
	tailscaleRefresh  chan struct{}
	rescan            chan struct{}
	staticWake        chan struct{}

	socketControl func(network, address string, c syscall.RawConn) error
	testHooks     *hostTestHooks
	mobile        bool
	lanOnly       bool
}

// New builds a lightweight mobile relay daemon from configuration.
func New(cfg *config.Config, log *slog.Logger) *Daemon {
	if log == nil {
		log = slog.Default()
	}
	snap := cloneConfig(cfg)
	known := knownnodes.New(log)
	d := &Daemon{
		known:             known,
		log:               log,
		peers:             newPeerTable(known),
		stateEncoder:      meshstate.NewEncoder(log),
		linking:           map[string]*linkTry{},
		staticPeers:       map[string]*staticSpec{},
		ctx:               context.Background(),
		ready:             make(chan struct{}),
		statusPoke:        make(chan struct{}, 1),
		mdnsAdvRefresh:    make(chan struct{}, 1),
		mdnsBrowseRefresh: make(chan struct{}, 1),
		tailscaleRefresh:  make(chan struct{}, 1),
		rescan:            make(chan struct{}, 1),
		staticWake:        make(chan struct{}),
		mobile:            true,
	}
	d.cfgSnap.Store(snap)
	return d
}

// SetMobile marks this daemon as running inside the mobile app so IVNP uses
// ParticipationClient + WithOutboundOnly() with zero listening sockets.
func (d *Daemon) SetMobile(v bool) { d.mobile = v }

// SetSocketControl installs an optional OS socket control hook (such as
// Android Network.bindSocket) on the embedded IVNP router and local probes.
// Must be called before Run.
func (d *Daemon) SetSocketControl(fn func(network, address string, c syscall.RawConn) error) {
	d.socketControl = fn
}

// SetLANOnly restricts IVNP to a single loopback/direct LAN network with no
// internet overlay or reseed traffic, used by in-process test harnesses.
func (d *Daemon) SetLANOnly(v bool) { d.lanOnly = v }

// Ready is closed once Run is listening on its Unix socket.
func (d *Daemon) Ready() <-chan struct{} { return d.ready }

// Socket is the Unix socket path the daemon listens on. Valid after Ready.
func (d *Daemon) Socket() string { return d.socket }

func cloneConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return config.Default()
	}
	cp := *cfg
	cp.Peers = append([]string(nil), cfg.Peers...)
	cp.P2P.Relays = append([]string(nil), cfg.P2P.Relays...)
	cp.Discovery.TailnetHosts = append([]string(nil), cfg.Discovery.TailnetHosts...)
	return &cp
}

func (d *Daemon) config() *config.Config {
	if cfg := d.cfgSnap.Load(); cfg != nil {
		return cfg
	}
	return config.Default()
}

func (d *Daemon) updateConfig(fn func(*config.Config)) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	next := cloneConfig(d.cfgSnap.Load())
	fn(next)
	d.cfgSnap.Store(next)
}

func (d *Daemon) local(nodeID string) bool {
	return nodeID == "" || nodeID == d.config().NodeID
}

// Self describes this mobile daemon as a node record.
func (d *Daemon) Self() *protocol.Node {
	cfg := d.config()
	return &protocol.Node{
		Id:              cfg.NodeID,
		Name:            cfg.Name,
		Addr:            d.addr(),
		Os:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Version:         config.Version,
		Source:          "self",
		LastSeen:        timestamppb.Now(),
		Revision:        protocol.Revision,
		PeerId:          d.peerID(),
		Multiaddrs:      d.multiaddrs(),
		Key:             d.keyPrint,
		Owner:           d.ownerPrint,
		WorkspaceDigest: d.workspace.currentDigest(),
		P2PError:        d.p2pError(),
	}
}

func (d *Daemon) p2pError() string {
	if p := d.p2pErr.Load(); p != nil {
		return *p
	}
	return ""
}

func (d *Daemon) publicSelf() *protocol.Node {
	self := d.Self()
	self.Addr = ""
	self.Multiaddrs = nil
	self.Agents = nil
	self.Projects = nil
	self.WorkspaceDigest = nil
	self.P2PError = ""
	return self
}

// Run serves the local Unix socket and IVNP mesh until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	dir := d.dir
	if dir == "" {
		var err error
		if dir, err = config.Dir(); err != nil {
			return err
		}
		d.dir = dir
	}
	lock, err := daemonlock.LockDir(dir)
	if err != nil {
		return err
	}
	defer lock.Release()

	run, err := config.RunDir(dir)
	if err != nil {
		return err
	}
	socket := filepath.Join(run, "daemon.sock")
	d.ln, err = transport.Listen(socket)
	if err != nil {
		return err
	}
	d.socket = socket
	d.ctx = ctx

	cfg := d.config()
	d.workspace.load(dir, cfg.NodeID)

	if !cfg.P2P.Disabled {
		if err := d.startP2P(ctx, dir); err != nil {
			msg := err.Error()
			d.p2pErr.Store(&msg)
			d.log.Warn("IVNP did not start; this daemon has no peers", "err", err)
		} else {
			defer func() {
				d.p2pPtr.Store(nil)
				_ = d.p2p.Close()
			}()
		}
	}
	if !d.lanOnly && meshRecordStale(cfg.P2P, dir) {
		if err := config.RemoveMeshRouterFile(dir); err != nil {
			d.log.Warn("could not remove stale mesh router info", "err", err)
		}
	}

	d.log.Info("mobile daemon listening", "socket", socket, "node", cfg.NodeID, "name", cfg.Name)
	close(d.ready)

	var wg sync.WaitGroup
	wg.Go(func() { d.serve(ctx) })
	wg.Go(func() { d.discover(ctx) })
	wg.Go(func() { d.maintain(ctx) })
	wg.Go(func() { d.watchState(ctx) })

	<-ctx.Done()
	_ = d.ln.Close()
	wg.Wait()
	return nil
}

func (d *Daemon) serve(ctx context.Context) {
	var streamWG sync.WaitGroup
	defer streamWG.Wait()
	accept.Loop(ctx, d.ln, d.log, func(conn net.Conn) {
		streamWG.Go(func() {
			stream := transport.NewStream(conn)
			transport.CloseWith(stream, ctx)
			defer stream.Close()
			if err := d.serveStream(ctx, stream, false); err != nil && !isClosed(err) {
				d.log.Debug("stream ended", "err", err)
			}
		})
	})
}

func (d *Daemon) serveStream(ctx context.Context, stream *transport.Stream, fromPeer bool) error {
	env, err := stream.Recv()
	if err != nil {
		return err
	}
	if env.Type() != protocol.TypeHello {
		return protocol.WriteError(stream, env.GetId(), errors.New("expected hello"))
	}
	hello, err := protocol.Body[*protocol.Hello](env)
	if err != nil {
		return protocol.WriteError(stream, env.GetId(), err)
	}
	if fromPeer {
		if hello.GetHops() >= maxHops {
			return protocol.WriteError(stream, env.GetId(), fmt.Errorf("request exceeded maximum mesh hops (%d)", maxHops))
		}
		ctx = withHops(ctx, hello.GetHops()+1)
	}
	if err := stream.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{Node: d.Self()}); err != nil {
		return err
	}

	for {
		env, err := stream.Recv()
		if err != nil {
			return err
		}
		if err := d.dispatch(ctx, stream, env, fromPeer); err != nil {
			if isClosed(err) {
				return err
			}
			if writeErr := protocol.WriteError(stream, env.GetId(), err); writeErr != nil {
				return writeErr
			}
		}
	}
}

func (d *Daemon) dispatch(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	switch env.Type() {
	case protocol.TypeListNodes:
		return stream.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: d.nodes()})

	case protocol.TypeListSess:
		return d.handleListSessions(stream, env, fromPeer)

	case protocol.TypeAccess:
		return d.handleAccess(ctx, stream, env, fromPeer)

	case protocol.TypeWatch:
		return d.handleWatch(ctx, stream, env, fromPeer)

	case protocol.TypeGetWorkspace, protocol.TypeWorkspace:
		return d.handleWorkspace(ctx, stream, env, fromPeer)

	case protocol.TypeAttach:
		req, err := protocol.Body[*protocol.Attach](env)
		if err != nil {
			return err
		}
		if d.local(req.GetNodeId()) {
			return d.unsupportedLocal(env.Type())
		}
		return d.relayToPeer(ctx, protocol.TypeAttach, req, stream)

	case protocol.TypeTunnel:
		req, err := protocol.Body[*protocol.Tunnel](env)
		if err != nil {
			return err
		}
		if p := req.GetPort(); p <= 0 || p > 65535 {
			return fmt.Errorf("%d is not a TCP port", p)
		}
		if d.local(req.GetNodeId()) {
			return d.unsupportedLocal(env.Type())
		}
		return d.relayToPeer(ctx, protocol.TypeTunnel, req, stream)

	case protocol.TypeForwardDial, protocol.TypeRemoteForwardListen, protocol.TypeRemoteForwardAccept, protocol.TypeForwardSSHAgent:
		req, err := protocol.Body[routed](env)
		if err != nil {
			return err
		}
		if d.local(req.GetNodeId()) {
			return d.unsupportedLocal(env.Type())
		}
		if err := d.checkForwardRevision(req.GetNodeId()); err != nil {
			return err
		}
		return d.relayToPeer(ctx, env.Type(), req, stream)

	case protocol.TypeWatchBlock, protocol.TypeWatchChat, protocol.TypeWatchMessages, protocol.TypeSubscribeSession, protocol.TypeWatchFiles:
		req, err := protocol.Body[routed](env)
		if err != nil {
			return err
		}
		if d.local(req.GetNodeId()) {
			return d.unsupportedLocal(env.Type())
		}
		return d.relayToPeer(ctx, env.Type(), req, stream)

	case protocol.TypeRunMetaPrompt:
		req, err := protocol.Body[*protocol.RunMetaPrompt](env)
		if err != nil {
			return err
		}
		if d.local(req.GetNodeId()) {
			return d.unsupportedLocal(env.Type())
		}
		return d.forwardRunMetaPrompt(ctx, stream, env, req)

	default:
		req, err := protocol.Body[routed](env)
		if err != nil {
			return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: fmt.Sprintf("unsupported message %q", env.Type())}
		}
		if d.local(req.GetNodeId()) {
			return d.unsupportedLocal(env.Type())
		}
		if env.Type() == protocol.TypeDetectSessionPorts {
			if err := d.checkForwardRevision(req.GetNodeId()); err != nil {
				return err
			}
		}
		return d.forwardUnary(ctx, stream, env, req)
	}
}

func (d *Daemon) checkForwardRevision(nodeID string) error {
	node, err := d.node(nodeID)
	if err != nil || node == nil {
		return nil
	}
	if rev := node.GetRevision(); rev > 0 && rev < protocol.RevisionForward {
		name := node.GetName()
		if name == "" {
			name = nodeID
		}
		return &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("node %s runs protocol revision %d (need >= %d for forwarding); upgrade and restart makod on that node", name, rev, protocol.RevisionForward),
		}
	}
	return nil
}

func (d *Daemon) unsupportedLocal(typ protocol.Type) error {
	return &protocol.CodedError{
		Code:    protocol.CodeUnsupported,
		Message: fmt.Sprintf("%s is not hosted locally on this mobile device", typ),
	}
}

func (d *Daemon) handleListSessions(stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, _ := protocol.Body[*protocol.ListSessions](env)
	if req.GetApprovals() {
		d.approvals.watch(!fromPeer)
		if req.GetSecrets() {
			d.approvals.watchSecrets(!fromPeer)
		}
	}
	if fromPeer {
		return stream.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{})
	}
	sessions := d.meshSessions(d.routing())
	return stream.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: sessions})
}

func (d *Daemon) hello() *protocol.Hello {
	return &protocol.Hello{
		Name:    d.config().Name,
		Version: config.Version,
	}
}

func (d *Daemon) node(nodeID string) (*protocol.Node, error) {
	if node, ok := d.peers.get(nodeID); ok {
		return node, nil
	}
	return nil, fmt.Errorf("unknown node %q", nodeID)
}

func laneForType(typ protocol.Type) p2p.Lane {
	switch typ {
	case protocol.TypeAttach,
		protocol.TypeTunnel,
		protocol.TypeForwardDial,
		protocol.TypeRemoteForwardListen,
		protocol.TypeRemoteForwardAccept,
		protocol.TypeForwardSSHAgent,
		protocol.TypeDeviceConn,
		protocol.TypeDeviceListen,
		protocol.TypeDeviceAccept,
		protocol.TypeReadFile,
		protocol.TypeWriteFile,
		protocol.TypeStageFile:
		return p2p.LaneBulk
	default:
		return p2p.LaneControl
	}
}

func (d *Daemon) peerStream(ctx context.Context, node *protocol.Node) (*transport.Stream, error) {
	stream, _, err := d.peerStreamHopLane(ctx, node, p2p.LaneControl)
	return stream, err
}

func (d *Daemon) peerStreamLane(ctx context.Context, node *protocol.Node, lane p2p.Lane) (*transport.Stream, error) {
	stream, _, err := d.peerStreamHopLane(ctx, node, lane)
	return stream, err
}

func (d *Daemon) peerStreamHop(ctx context.Context, node *protocol.Node) (*transport.Stream, *protocol.Node, error) {
	return d.peerStreamHopLane(ctx, node, p2p.LaneControl)
}

func (d *Daemon) peerStreamHopLane(ctx context.Context, node *protocol.Node, lane p2p.Lane) (*transport.Stream, *protocol.Node, error) {
	hops := hopsOf(ctx)
	if hops >= maxHops {
		return nil, nil, fmt.Errorf("%s is more than %d nodes away", node.GetName(), maxHops)
	}
	to, err := d.hopTo(node)
	if err != nil {
		return nil, nil, err
	}
	if to.GetPeerId() == "" || d.p2p == nil {
		return nil, nil, fmt.Errorf("%s cannot be reached: it is not linked over IVNP", node.GetName())
	}
	s, err := d.p2p.OpenNodeLane(ctx, to.GetId(), to.GetPeerId(), to.GetMultiaddrs(), lane)
	if errors.Is(err, p2p.ErrNotTrusted) {
		if to != node {
			return nil, nil, fmt.Errorf("%s, which this node reaches %s through, has not let it in", to.GetName(), node.GetName())
		}
		return nil, nil, fmt.Errorf("%s has not let this node in; ask it to", node.GetName())
	} else if errors.Is(err, p2p.ErrNotNode) {
		return nil, nil, fmt.Errorf("%s cannot be reached: the peer there is not the node known by that ID", to.GetName())
	} else if err != nil {
		return nil, nil, meshreach.Unreached(d.log, to, protocol.ReachStream, err)
	}
	stream := transport.NewPeerStream(s)
	hello := d.hello()
	hello.Hops = hops
	stopHail := context.AfterFunc(ctx, func() { _ = s.Reset() })
	hailErr := stream.Hail(hello)
	if !stopHail() {
		_ = s.Reset()
		return nil, nil, meshreach.Unreached(d.log, to, protocol.ReachStream, ctx.Err())
	}
	if hailErr != nil {
		_ = s.Reset()
		return nil, nil, meshreach.Unreached(d.log, to, protocol.ReachStream, hailErr)
	}
	return stream, to, nil
}

// hopTo is the node a request for node is sent to: node itself, or the
// peer this daemon reaches it through.
func (d *Daemon) hopTo(node *protocol.Node) (*protocol.Node, error) {
	if via := d.routing()[node.GetId()].Via; via != "" {
		return d.node(via)
	}
	return node, nil
}

// forwardUnary forwards any routed unary RPC envelope verbatim to its target
// peer node and relays the reply (or coded error) back to stream. The peer
// is given the asker's bound less this daemon's margin of it
// (meshreach.Bound), in which a request that failed on the way, or was not
// answered, is told to the asker as a protocol.NodeUnreachable.
func (d *Daemon) forwardUnary(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, req routed) error {
	if within := transport.Within(env); within > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, within)
		defer cancel()
	}
	ctx, cancel := meshreach.Bound(ctx, forwardWithin)
	defer cancel()
	node, err := d.node(req.GetNodeId())
	if err != nil {
		return err
	}
	peer, to, err := d.peerStreamHopLane(ctx, node, laneForType(env.Type()))
	if err != nil {
		return err
	}
	defer peer.Close()

	outEnv, err := protocol.Encode(env.Type(), "", req)
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		outEnv.WithinMs = uint32(min(max(time.Until(deadline).Milliseconds(), 1), math.MaxUint32))
	}
	stop := context.AfterFunc(ctx, func() { _ = peer.Close() })
	replyEnv, callErr := func() (*protocol.Envelope, error) {
		if err := protocol.WriteFrame(peer, outEnv, peer.Packs()); err != nil {
			return nil, err
		}
		return peer.Recv()
	}()
	if !stop() {
		return meshreach.Unreached(d.log, to, protocol.ReachReply, ctx.Err())
	}
	if callErr != nil {
		return meshreach.Unreached(d.log, to, protocol.ReachReply, callErr)
	}
	replyEnv.Id = env.GetId()
	return protocol.WriteFrame(stream, replyEnv, stream.Packs())
}

// forwardRunMetaPrompt streams MetaPromptEvent frames from the target peer back
// to the local mobile client until the terminal Done event (or error/hangup).
func (d *Daemon) forwardRunMetaPrompt(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, req *protocol.RunMetaPrompt) error {
	if within := transport.Within(env); within > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, within)
		defer cancel()
	}
	node, err := d.node(req.GetNodeId())
	if err != nil {
		return err
	}
	openCtx, openCancel := context.WithTimeout(ctx, relayOpenWithin)
	peer, err := d.peerStream(openCtx, node)
	openCancel()
	if err != nil {
		return err
	}
	defer peer.Close()

	// Watch for client hangup so cancelling a running meta prompt on Android
	// immediately cancels execution on the desktop daemon.
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()
	go func() {
		_, _ = stream.Recv()
		cancelReq()
	}()
	stopPeer := context.AfterFunc(reqCtx, func() { _ = peer.Hangup() })
	defer stopPeer()

	outEnv, err := protocol.Encode(protocol.TypeRunMetaPrompt, "", req)
	if err != nil {
		return err
	}
	if deadline, ok := reqCtx.Deadline(); ok {
		outEnv.WithinMs = uint32(min(max(time.Until(deadline).Milliseconds(), 1), math.MaxUint32))
	}
	if err := protocol.WriteFrame(peer, outEnv, peer.Packs()); err != nil {
		return err
	}
	for {
		peerEnv, err := peer.Recv()
		if err != nil {
			if reqCtx.Err() != nil {
				return reqCtx.Err()
			}
			return err
		}
		peerEnv.Id = env.GetId()
		if err := protocol.WriteFrame(stream, peerEnv, stream.Packs()); err != nil {
			return err
		}
		if peerEnv.Type() == protocol.TypeError {
			return nil
		}
		if ev, perr := protocol.Body[*protocol.MetaPromptEvent](peerEnv); perr == nil && ev.GetDone() {
			return nil
		}
	}
}

// relayToPeer splices a streaming request between the local front-end and the
// target peer node, unpacking zstd-compressed and zstd-streamed frames when
// the front-end is on an unpacked local socket.
func (d *Daemon) relayToPeer(ctx context.Context, typ protocol.Type, req routed, client *transport.Stream) error {
	node, err := d.node(req.GetNodeId())
	if err != nil {
		return err
	}
	openCtx, openCancel := context.WithTimeout(ctx, relayOpenWithin)
	peer, err := d.peerStreamLane(openCtx, node, laneForType(typ))
	if err != nil {
		openCancel()
		return err
	}
	unpacks := isFramedRelay(typ) && !client.Packs()
	if unpacks {
		protocol.AskPackedStream(req)
	}
	stopOpen := context.AfterFunc(openCtx, func() { _ = peer.Close() })
	handshakeErr := func() error {
		if err := peer.Send(typ, "", req); err != nil {
			return err
		}
		_, err := peer.Welcomed()
		return err
	}()
	stopped := stopOpen()
	openCancel()
	if !stopped {
		peer.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.DeadlineExceeded
	}
	if handshakeErr != nil {
		peer.Close()
		return handshakeErr
	}
	splice := transport.Splice
	if unpacks {
		splice = transport.SpliceUnpacking
	}
	if err := splice(ctx, client, peer); err != nil && !isClosed(err) {
		d.log.Debug("relay ended", "node", node.GetName(), "type", typ, "err", err)
	}
	return nil
}

func isFramedRelay(typ protocol.Type) bool {
	switch typ {
	case protocol.TypeAttach, protocol.TypeWatchBlock, protocol.TypeWatchChat, protocol.TypeWatchMessages,
		protocol.TypeSubscribeSession, protocol.TypeWatchFiles,
		protocol.TypeRemoteForwardListen:
		return true
	default:
		return false
	}
}

func isClosed(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, p2p.ErrReset)
}

type hopsKey struct{}

func withHops(ctx context.Context, hops uint32) context.Context {
	return context.WithValue(ctx, hopsKey{}, hops)
}

func hopsOf(ctx context.Context) uint32 {
	h, _ := ctx.Value(hopsKey{}).(uint32)
	return h
}
