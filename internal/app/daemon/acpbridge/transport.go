package acpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/acp-go/router"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/wire/corewire"
)

type detachableTransport interface {
	acpgo.Transport
	Detach() error
}

// Wrap a fresh transport passed to router.Connect to retain the initialize
// reply before the SDK decodes it. Each version-probe attempt uses its own
// transport. Once initialized, messages pass through without JSON decoding.
type acpInitializingTransport struct {
	detachableTransport
	requestID atomic.Pointer[json.RawMessage]
	result    atomic.Pointer[json.RawMessage]
}

func (t *acpInitializingTransport) WriteMessage(ctx context.Context, msg jsontext.Value) error {
	if t.requestID.Load() == nil {
		var request struct {
			Method string
			ID     json.RawMessage
		}
		if json.Unmarshal(msg, &request) == nil && request.Method == "initialize" && len(request.ID) != 0 {
			t.requestID.Store(&request.ID)
		}
	}
	return t.detachableTransport.WriteMessage(ctx, msg)
}

func (t *acpInitializingTransport) ReadMessage(ctx context.Context) (jsontext.Value, error) {
	msg, err := t.detachableTransport.ReadMessage(ctx)
	if err == nil && t.result.Load() == nil {
		if id := t.requestID.Load(); id != nil {
			var reply struct {
				ID     json.RawMessage
				Result json.RawMessage
			}
			if json.Unmarshal(msg, &reply) == nil && bytes.Equal(reply.ID, *id) && len(reply.Result) != 0 {
				t.result.Store(&reply.Result)
			}
		}
	}
	return msg, err
}

// Call after router.Connect succeeds and before publishing the bridge.
func (t *acpInitializingTransport) retainInitializeResult(agent *router.Agent) error {
	raw := t.result.Load()
	if raw == nil {
		return errors.New("ACP initialize reply missing from transport")
	}
	retainACPInitRaw(agent, *raw)
	return nil
}

type stdioCorePeer interface {
	Events() <-chan core.StdioEvent
	SendRPC([]byte) error
	SendAck(uint64) error
	SendACPCheckpoint(corewire.ACPCheckpointPayload) error
	Detach() error
	Close(time.Duration) error
}

var _ stdioCorePeer = (*core.StdioClient)(nil)

type acpStdioTransport struct {
	peer       stdioCorePeer
	checkpoint func() (corewire.ACPCheckpointPayload, error)
	// observe runs on the ACP reader in wire order. It handles sideband
	// events and may skip an RPC already reflected in a restored checkpoint.
	observe func(core.StdioEvent) (deliver bool, err error)

	received  atomic.Uint64
	wakeAck   chan struct{}
	ackFailed chan struct{}
	ackErr    error // published by closing ackFailed
	stop      chan struct{}
	stopped   chan struct{}
	once      sync.Once
	closeErr  error
}

func newACPStdioTransport(peer stdioCorePeer, checkpoint func() (corewire.ACPCheckpointPayload, error), observe func(core.StdioEvent) (bool, error)) *acpStdioTransport {
	t := &acpStdioTransport{peer: peer, checkpoint: checkpoint, observe: observe,
		wakeAck: make(chan struct{}, 1), ackFailed: make(chan struct{}), stop: make(chan struct{}), stopped: make(chan struct{})}
	go t.sendAcks()
	return t
}

// ACKs are cumulative. A slow socket write costs one worker and a single
// wakeup, even for a burst of thousands of notifications.
func (t *acpStdioTransport) sendAcks() {
	defer close(t.stopped)
	var sent uint64
	for {
		select {
		case <-t.stop:
			return
		case <-t.wakeAck:
			seq := t.received.Load()
			if seq <= sent {
				continue
			}
			if err := t.peer.SendAck(seq); err != nil {
				t.ackErr = err
				close(t.ackFailed)
				return
			}
			sent = seq
		}
	}
}

func (t *acpStdioTransport) ReadMessage(ctx context.Context) (jsontext.Value, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.stop:
			return nil, io.EOF
		case <-t.ackFailed:
			return nil, t.ackErr
		case ev, ok := <-t.peer.Events():
			if !ok {
				return nil, io.EOF
			}
			if ev.Err != nil {
				return nil, ev.Err
			}
			if ev.Type == corewire.FrameRPCRecv && ev.Seq > t.received.Load() {
				t.received.Store(ev.Seq)
				select {
				case t.wakeAck <- struct{}{}:
				default:
				}
			}
			deliver := true
			if t.observe != nil {
				var err error
				deliver, err = t.observe(ev)
				if err != nil {
					return nil, err
				}
			}
			switch ev.Type {
			case corewire.FrameRPCRecv:
				if deliver {
					return jsontext.Value(ev.Line), nil
				}
			case corewire.FrameExited:
				return nil, io.EOF
			}
		}
	}
}

func (t *acpStdioTransport) WriteMessage(ctx context.Context, data jsontext.Value) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.stop:
		return io.ErrClosedPipe
	case <-t.ackFailed:
		return t.ackErr
	default:
		return t.peer.SendRPC(data)
	}
}

func (t *acpStdioTransport) Detach() error {
	t.once.Do(func() {
		close(t.stop)
		var err error
		if t.checkpoint == nil {
			err = errors.New("ACP detach missing final checkpoint")
		} else {
			var p corewire.ACPCheckpointPayload
			p, err = t.checkpoint()
			if err == nil {
				err = t.peer.SendACPCheckpoint(p)
			}
		}
		t.closeErr = errors.Join(err, t.peer.Detach())
		<-t.stopped
	})
	return t.closeErr
}

func (t *acpStdioTransport) Close() error {
	t.once.Do(func() {
		close(t.stop)
		t.closeErr = t.peer.Close(acpCloseGrace)
		<-t.stopped
	})
	return t.closeErr
}

// acphttp exposes stream cancellation and reader shutdown through Close.
// Intercept its final DELETE at this client's HTTP boundary during detach.
type acpHTTPRoundTripper struct {
	base         http.RoundTripper
	detaching    atomic.Bool
	connectionID atomic.Pointer[string]
}

func (rt *acpHTTPRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodDelete && rt.detaching.Load() {
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
	}
	resp, err := rt.base.RoundTrip(req)
	if err == nil && req.Method == http.MethodPost {
		if id := resp.Header.Get(acphttp.ConnectionIDHeader); id != "" {
			rt.connectionID.Store(&id)
		}
	}
	return resp, err
}

type acpHTTPTransport struct {
	*acphttp.ClientTransport
	rt   *acpHTTPRoundTripper
	once sync.Once
	err  error
}

// client may supply cookies, credentials and a custom HTTP dialer. Give the
// transport its own connection pool when the underlying transport is cloneable.
// Pass headers and cookie-jar options through opts.
func newACPHTTPTransport(endpoint string, client *http.Client, opts ...acphttp.ClientOption) *acpHTTPTransport {
	var c http.Client
	if client != nil {
		c = *client
	}
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	if pool, ok := base.(*http.Transport); ok {
		base = pool.Clone()
	}
	if c.Jar == nil {
		c.Jar, _ = cookiejar.New(nil)
	}
	rt := &acpHTTPRoundTripper{base: base}
	c.Transport = rt
	opts = append(opts, acphttp.WithHTTPClient(&c))
	return &acpHTTPTransport{ClientTransport: acphttp.NewClientTransport(endpoint, opts...), rt: rt}
}

func (t *acpHTTPTransport) ConnectionID() string {
	if id := t.rt.connectionID.Load(); id != nil {
		return *id
	}
	return ""
}

func (t *acpHTTPTransport) shutdown(detach bool) error {
	t.once.Do(func() {
		t.rt.detaching.Store(detach)
		t.err = t.ClientTransport.Close()
		if pool, ok := t.rt.base.(interface{ CloseIdleConnections() }); ok {
			pool.CloseIdleConnections()
		}
	})
	return t.err
}

func (t *acpHTTPTransport) Detach() error { return t.shutdown(true) }
func (t *acpHTTPTransport) Close() error  { return t.shutdown(false) }

func acpUnixDialContext(path string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}
}

// errACPLoopbackRedirect is why the client of an ACP endpoint on this
// machine (a Unix socket, or a literal loopback address) follows no
// redirect: one could take it to an agent elsewhere, which the session
// would take for one on this machine.
var errACPLoopbackRedirect = errors.New("an ACP endpoint on this machine may not redirect elsewhere")

// errACPNonLoopback is returned when a local/loopback ACP dial resolves to
// a non-loopback address.
var errACPNonLoopback = errors.New("an ACP loopback endpoint must connect to a loopback IP address")

func refuseACPRedirect(*http.Request, []*http.Request) error { return errACPLoopbackRedirect }

// loopbackDialControl verifies before connect(2) that the resolved remote
// socket address is a loopback IP.
func loopbackDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errACPNonLoopback
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return errACPNonLoopback
	}
	return nil
}

// newACPLoopbackHTTPClientWithPeer returns an HTTP client for dialing a
// loopback or local --mode exec ACP endpoint: it never uses a proxy, never
// follows redirects, verifies in net.Dialer.Control that every dialed socket
// connects to a loopback IP, and optionally records the connected peer addr.
func newACPLoopbackHTTPClientWithPeer(peer *atomic.Pointer[net.Addr]) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   loopbackDialControl,
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil && peer != nil {
			remote := conn.RemoteAddr()
			peer.Store(&remote)
		}
		return conn, err
	}
	return &http.Client{
		Transport:     t,
		CheckRedirect: refuseACPRedirect,
	}
}

func newACPLoopbackHTTPClient() *http.Client {
	return newACPLoopbackHTTPClientWithPeer(nil)
}

// acpEndpointClient is the HTTP client for dialing an HTTP or WebSocket ACP
// endpoint: for one at a literal loopback address (spec.LoopbackURL), which
// mako treats as on this machine, one that uses no proxy, follows no
// redirect, and verifies loopback in Dialer.Control so it reaches that
// address and nothing else; nil, the default, for any other.
func acpEndpointClient(endpoint string) *http.Client {
	if !agentspec.LoopbackURL(endpoint) {
		return nil
	}
	return newACPLoopbackHTTPClient()
}

// newACPUnixHTTPTransport is the transport of an HTTP ACP endpoint at the
// Unix socket path, which, like a loopback one (acpEndpointClient), uses no
// proxy and follows no redirect.
func newACPUnixHTTPTransport(path, endpoint string, opts ...acphttp.ClientOption) *acpHTTPTransport {
	client := &http.Client{
		Transport:     &http.Transport{DialContext: acpUnixDialContext(path)},
		CheckRedirect: refuseACPRedirect,
	}
	return newACPHTTPTransport(endpoint, client, opts...)
}

// Unix NDJSON and WebSocket transports release their one local socket on
// either lifecycle operation. The owner manages any local --mode exec core.
type acpSocketTransport struct {
	acpgo.Transport
	closeSocket func() error
	once        sync.Once
	err         error
}

func (t *acpSocketTransport) Close() error {
	t.once.Do(func() { t.err = t.closeSocket() })
	return t.err
}
func (t *acpSocketTransport) Detach() error { return t.Close() }

func dialACPUnixNDJSON(ctx context.Context, path string) (detachableTransport, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return &acpSocketTransport{Transport: acpgo.NewStdioTransport(conn, conn), closeSocket: conn.Close}, nil
}

func dialACPWebSocket(ctx context.Context, endpoint string, opts ...acphttp.ClientOption) (detachableTransport, error) {
	ws, err := acphttp.DialWebSocket(ctx, endpoint, opts...)
	if err != nil {
		return nil, err
	}
	return &acpSocketTransport{Transport: ws, closeSocket: ws.Close}, nil
}
