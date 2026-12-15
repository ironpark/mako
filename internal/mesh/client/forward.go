package client

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const remoteForwardBindTimeout = 15 * time.Second

// ForwardDial opens a bidirectional stream to a loopback TCP endpoint or Unix
// domain socket on req.NodeId. Once ForwardConnected is returned, the returned
// ReadWriteCloser carries raw connection bytes.
func (c *Client) ForwardDial(ctx context.Context, req *protocol.ForwardDial) (*protocol.ForwardConnected, io.ReadWriteCloser, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, nil, err
	}
	reply, err := transport.CallContext[*protocol.ForwardConnected](ctx, s, protocol.TypeForwardDial, req)
	if err != nil {
		_ = s.Close()
		return nil, nil, err
	}
	return reply, s, nil
}

// RemoteForwardStream holds an open RemoteForwardListen control stream. Closing
// it immediately tears down the remote listener, drops pending connections, and
// unlinks any remote Unix socket.
type RemoteForwardStream struct {
	stream    *transport.Stream
	ready     *protocol.RemoteForwardEvent
	ctx       context.Context
	mu        sync.Mutex
	stopWatch func() bool
	closeOnce sync.Once
	closeErr  error
}

// OpenRemoteForwardListen binds a remote loopback TCP listener or Unix domain
// socket on req.NodeId and returns the control stream once the initial bind
// RemoteForwardEvent arrives.
func (c *Client) OpenRemoteForwardListen(ctx context.Context, req *protocol.RemoteForwardListen) (*RemoteForwardStream, error) {
	openCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		openCtx, cancel = context.WithTimeout(ctx, remoteForwardBindTimeout)
		defer cancel()
	}
	s, err := c.stream(openCtx)
	if err != nil {
		return nil, err
	}
	ready, err := transport.CallContext[*protocol.RemoteForwardEvent](openCtx, s, protocol.TypeRemoteForwardListen, req)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	rf := &RemoteForwardStream{
		stream: s,
		ready:  ready,
		ctx:    ctx,
	}
	rf.mu.Lock()
	rf.stopWatch = context.AfterFunc(ctx, func() { _ = rf.closeInternal(false) })
	rf.mu.Unlock()
	return rf, nil
}

// Ready returns the initial bind confirmation event from the target node.
func (r *RemoteForwardStream) Ready() *protocol.RemoteForwardEvent {
	return r.ready
}

// Recv reads the next incoming connection notification on the control stream.
func (r *RemoteForwardStream) Recv() (*protocol.RemoteForwardEvent, error) {
	env, err := r.stream.Recv()
	if err != nil {
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		return nil, err
	}
	return transport.Reply[*protocol.RemoteForwardEvent](env)
}

// Close hangs up the control stream so the remote daemon immediately tears down
// the listener and cleans up any created Unix socket.
func (r *RemoteForwardStream) Close() error {
	return r.closeInternal(true)
}

func (r *RemoteForwardStream) closeInternal(stopWatch bool) error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		stop := r.stopWatch
		r.stopWatch = nil
		r.mu.Unlock()
		if stopWatch && stop != nil {
			stop()
		}
		r.closeErr = r.stream.Hangup()
	})
	return r.closeErr
}

// RemoteForwardAccept claims a pending connection announced by
// RemoteForwardEvent.AcceptId on req.NodeId.
func (c *Client) RemoteForwardAccept(ctx context.Context, req *protocol.RemoteForwardAccept) (*protocol.ForwardConnected, io.ReadWriteCloser, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, nil, err
	}
	reply, err := transport.CallContext[*protocol.ForwardConnected](ctx, s, protocol.TypeRemoteForwardAccept, req)
	if err != nil {
		_ = s.Close()
		return nil, nil, err
	}
	return reply, s, nil
}

// DetectSessionPorts discovers listening TCP ports for a running session on
// req.NodeId.
func (c *Client) DetectSessionPorts(ctx context.Context, req *protocol.DetectSessionPorts) (*protocol.DetectedSessionPorts, error) {
	return request[*protocol.DetectedSessionPorts](ctx, c, protocol.TypeDetectSessionPorts, req)
}

// ForwardSSHAgent opens a long-lived multiplexed SSH-agent stream attached to
// req.SessionId on req.NodeId.
func (c *Client) ForwardSSHAgent(ctx context.Context, req *protocol.ForwardSSHAgent) (*protocol.ForwardConnected, io.ReadWriteCloser, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, nil, err
	}
	reply, err := transport.CallContext[*protocol.ForwardConnected](ctx, s, protocol.TypeForwardSSHAgent, req)
	if err != nil {
		_ = s.Close()
		return nil, nil, err
	}
	return reply, s, nil
}
