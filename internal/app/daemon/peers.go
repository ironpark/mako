package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshreach"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// hello is the greeting this daemon sends when it dials someone.
func (d *Daemon) hello() *protocol.Hello {
	return &protocol.Hello{
		Name:    d.config().Name,
		Version: config.Version,
	}
}

// laneForType maps a Mako protocol message type to its p2p traffic lane so
// heavy terminal, tunnel, forwarding, device, and file transfers stay isolated
// on LaneBulk and never head-of-line block interactive RPCs and watches on
// LaneControl.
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

// peerStream opens a hailed stream for node over IVNP on LaneControl.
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
	if isFromPeer(ctx) && config.IsSSHNodeID(node.GetId()) {
		return nil, nil, errPeerSSHHostDenied
	}
	if d.ssh != nil && d.ssh.isDaemonTunnel(node.GetId()) {
		stream, err := d.ssh.dialDaemon(ctx, node.GetId())
		return stream, node, err
	}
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
		return nil, nil, d.unreached(to, protocol.ReachStream, err)
	}
	stream := transport.NewPeerStream(s)
	hello := d.hello()
	hello.Hops = hops
	// The request follows the hello at once; its welcome is read with
	// the reply.
	stopHail := context.AfterFunc(ctx, func() { _ = s.Reset() })
	hailErr := stream.Hail(hello)
	if !stopHail() {
		_ = s.Reset()
		return nil, nil, d.unreached(to, protocol.ReachStream, ctx.Err())
	}
	if hailErr != nil {
		_ = s.Reset()
		return nil, nil, d.unreached(to, protocol.ReachStream, hailErr)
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

// unreached is a request that failed on its way to the node to, as its
// asker is told (meshreach.Unreached).
func (d *Daemon) unreached(to *protocol.Node, stage string, err error) error {
	return meshreach.Unreached(d.log, to, stage, err)
}

// node resolves a node ID to its record.
func (d *Daemon) node(nodeID string) (*protocol.Node, error) {
	if node, ok := d.peers.get(nodeID); ok {
		return node, nil
	}
	if d.ssh != nil {
		if node, ok := d.ssh.node(nodeID); ok {
			return node, nil
		}
	}
	return nil, fmt.Errorf("unknown node %q", nodeID)
}

// relayToPeer hands a front-end's stream to the daemon of the node req
// names, as a request of type typ whose stream then carries what that
// daemon says: an attached session, a tunnel, or a block's updates. The
// relay copies the bytes both ways without reading them, as both legs
// speak the same.
func (d *Daemon) relayToPeer(ctx context.Context, typ protocol.Type, req routed, client *transport.Stream) error {
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	node, err := d.node(req.GetNodeId())
	if err != nil {
		return err
	}
	switch typ {
	case protocol.TypeForwardDial, protocol.TypeRemoteForwardListen, protocol.TypeRemoteForwardAccept, protocol.TypeForwardSSHAgent:
		if node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionForward {
			name := node.GetName()
			if name == "" {
				name = node.GetId()
			}
			return &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: fmt.Sprintf("node %s runs protocol revision %d (need >= %d for forwarding); upgrade and restart makod on that node", name, node.GetRevision(), protocol.RevisionForward),
			}
		}
	}
	openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
	peer, err := d.peerStreamLane(openCtx, node, laneForType(typ))
	if err != nil {
		openCancel()
		return err
	}
	unpacks := isFramedRelay(typ) && !client.Packs()
	if unpacks {
		protocol.AskPackedStream(req)
	}
	wireReq := req
	isTunnel := d.ssh != nil && d.ssh.isDaemonTunnel(node.GetId())
	if isTunnel {
		wireReq = d.ssh.prepareDaemonRequest(node.GetId(), req)
	}
	stopOpen := context.AfterFunc(openCtx, func() { _ = peer.Hangup() })
	handshakeErr := func() error {
		if err := peer.Send(typ, "", wireReq); err != nil {
			return err
		}
		// What follows the welcome is the client's: the bytes from there on
		// are copied.
		_, err := peer.Welcomed()
		return err
	}()
	stopped := stopOpen()
	openErr := openCtx.Err()
	openCancel()
	if !stopped {
		_ = peer.Hangup()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if openErr != nil {
			return openErr
		}
		if handshakeErr != nil {
			return handshakeErr
		}
		return context.DeadlineExceeded
	}
	if handshakeErr != nil {
		_ = peer.Close()
		return handshakeErr
	}
	if isTunnel && typ == protocol.TypeWatchFiles {
		if err := d.relayTunneledWatchFiles(ctx, node.GetId(), client, peer); err != nil && !isClosed(err) {
			d.log.Debug("relay ended", "node", node.GetName(), "type", typ, "err", err)
		}
		return nil
	}
	splice := transport.Splice
	if unpacks {
		// The socket carries frames plain. Framed streams (attach, block,
		// chat, session host, file watches) may carry zstd-packed or streamed
		// frames from peers; a tunnel's and a device's bytes are raw and are
		// copied as they come.
		splice = transport.SpliceUnpacking
	}
	if err := splice(ctx, client, peer); err != nil && !isClosed(err) {
		d.log.Debug("relay ended", "node", node.GetName(), "type", typ, "err", err)
	}
	return nil
}

// isFramedRelay reports whether a relayed stream of type typ carries Mako
// protocol envelopes (which peers may compress with packedBit or streamedBit)
// rather than raw application bytes (tunnels, device relays).
func isFramedRelay(typ protocol.Type) bool {
	switch typ {
	case protocol.TypeAttach, protocol.TypeWatchBlock, protocol.TypeWatchChat, protocol.TypeWatchMessages,
		protocol.TypeSubscribeSession, protocol.TypeWatchFiles, protocol.TypeWaitSession,
		protocol.TypeWatchActionPrompts, protocol.TypeWatchOpenTargets, protocol.TypeRemoteForwardListen:
		return true
	default:
		return false
	}
}

// relayTunneledWatchFiles relays a WatchFiles stream to a tunneled remote
// makod while normalizing subsequent WatchFiles update frames against the
// SSH host's probed home directory.
func (d *Daemon) relayTunneledWatchFiles(ctx context.Context, nodeID string, client, peer *transport.Stream) error {
	closeBoth := func() {
		client.Close()
		peer.Close()
	}
	defer closeBoth()
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()

	errs := make(chan error, 2)
	go func() {
		defer closeBoth()
		_, err := io.Copy(client, peer)
		errs <- err
	}()
	go func() {
		defer closeBoth()
		for {
			env, err := client.Recv()
			if err != nil {
				errs <- err
				return
			}
			if r, err := protocol.Body[*protocol.WatchFiles](env); err == nil {
				if err := peer.Send(protocol.TypeWatchFiles, env.GetId(), d.ssh.prepareDaemonRequest(nodeID, r)); err != nil {
					errs <- err
					return
				}
				continue
			}
			if err := protocol.WriteFrame(peer, env, peer.Packs()); err != nil {
				errs <- err
				return
			}
		}
	}()
	return errors.Join(<-errs, <-errs)
}
