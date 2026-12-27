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
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/acp-go/router"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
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
	msg = mendMessage(msg)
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

// mendMessage makes msg readable for the SDK, which leaves out a message with
// text that is not valid Unicode: a request then waits for its reply forever.
// An agent in JavaScript that cuts a string in the middle of an emoji writes
// such text, as half of a surrogate pair. It becomes U+FFFD.
func mendMessage(msg jsontext.Value) jsontext.Value {
	if utf8.Valid(msg) && !bytes.Contains(msg, []byte(`\ud`)) && !bytes.Contains(msg, []byte(`\uD`)) {
		return msg
	}
	mended, err := jsontext.AppendFormat(nil, msg,
		jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true), jsontext.PreserveRawStrings(false))
	if err != nil {
		return msg
	}
	return mended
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

	refused   chan jsontext.Value // answers to requests too long to send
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
		refused: make(chan jsontext.Value), wakeAck: make(chan struct{}, 1), ackFailed: make(chan struct{}), stop: make(chan struct{}), stopped: make(chan struct{})}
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
		case msg := <-t.refused:
			return msg, nil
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
			ev.Line = mendMessage(ev.Line)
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
	}
	err := t.peer.SendRPC(data)
	if errors.Is(err, corewire.ErrRPCTooLong) {
		return t.refuse(data, err)
	}
	return err
}

// refuse settles a message too long to send. The SDK takes an error from
// WriteMessage for a broken transport and ends the session, so the message
// alone fails: a request is answered here, and a response is sent as an error.
func (t *acpStdioTransport) refuse(data jsontext.Value, cause error) error {
	var msg struct {
		Method string         `json:"method"`
		ID     jsontext.Value `json:"id"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return err
	}
	if len(msg.ID) == 0 {
		return nil
	}
	type rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	reply, err := json.Marshal(struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Error   rpcError       `json:"error"`
	}{"2.0", msg.ID, rpcError{-32603, cause.Error()}})
	if err != nil {
		return err
	}
	if msg.Method == "" {
		return t.peer.SendRPC(reply)
	}
	// The reader may itself be waiting for the writer.
	go func() {
		select {
		case t.refused <- reply:
		case <-t.stop:
		}
	}()
	return nil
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

const acpDirectWaitDelay = 250 * time.Millisecond

// acpDirectProcessTransport runs a local stdio ACP child inside a
// bridgehost.Tree (process group on Unix, kill-on-close Job Object on Windows)
// when no external mako-core helper binary is configured (interactive fallback,
// pre-launch catalog probes, and session/list discovery probes).
type acpDirectProcessTransport struct {
	stdio      acpgo.Transport
	stdinW     *os.File
	stdoutR    *os.File
	tree       *bridgehost.Tree
	ctx        context.Context
	stopOnDone func() bool

	exited       chan struct{}
	mu           sync.Mutex
	waitErr      error
	closeOnce    sync.Once
	stdoutMu     sync.Mutex
	stdoutTimer  *time.Timer
	stdoutClosed bool
}

func startACPDirectProcess(ctx context.Context, argv []string, dir string, env []string, stderr io.Writer) (*acpDirectProcessTransport, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	tree, err := bridgehost.StartTree(cmd)
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()
	if err != nil {
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return nil, err
	}

	stderrDst := stderr
	if stderrDst == nil {
		stderrDst = io.Discard
	}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(stderrDst, stderrR)
		_ = stderrR.Close()
	}()

	p := &acpDirectProcessTransport{
		stdio:   acpgo.NewStdioTransport(stdoutR, stdinW),
		stdinW:  stdinW,
		stdoutR: stdoutR,
		tree:    tree,
		ctx:     ctx,
		exited:  make(chan struct{}),
	}
	p.stopOnDone = context.AfterFunc(ctx, func() {
		p.Kill(0)
	})
	go func() {
		// Wait for the direct ACP subprocess to exit without reaping its PID.
		p.tree.WaitLeaderExit()
		// Give stderr up to acpDirectWaitDelay to close naturally on clean exit.
		// Only if a background descendant holds inherited pipes open past the
		// drain delay do we kill the process group—and we do so BEFORE Reap calls
		// cmd.Wait() (while the leader PID is still un-reaped and cannot be reused).
		select {
		case <-stderrDone:
		case <-time.After(acpDirectWaitDelay):
			p.tree.Kill(nil, 0)
			select {
			case <-stderrDone:
			case <-time.After(100 * time.Millisecond):
				_ = stderrR.Close()
				<-stderrDone
			}
		}
		werr := p.tree.Reap(cmd)
		p.tree.Close()

		p.mu.Lock()
		p.waitErr = werr
		p.mu.Unlock()
		close(p.exited)
		// Safety net: if a descendant escaped the process group (e.g. setsid on
		// Unix or nested job unavailable on Windows) and still holds stdout open
		// after tree teardown, unblock the reader after acpCloseGrace.
		p.stdoutMu.Lock()
		if !p.stdoutClosed {
			p.stdoutTimer = time.AfterFunc(acpCloseGrace, p.closeStdout)
		}
		p.stdoutMu.Unlock()
	}()
	return p, nil
}

func (p *acpDirectProcessTransport) PID() int {
	if p == nil {
		return 0
	}
	return p.tree.PID()
}

func (p *acpDirectProcessTransport) Exited() <-chan struct{} {
	return p.exited
}

func (p *acpDirectProcessTransport) WaitErr() error {
	if p == nil {
		return nil
	}
	<-p.exited
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (p *acpDirectProcessTransport) ReadMessage(ctx context.Context) (jsontext.Value, error) {
	msg, err := p.stdio.ReadMessage(ctx)
	return mendMessage(msg), err
}

func (p *acpDirectProcessTransport) WriteMessage(ctx context.Context, data jsontext.Value) error {
	return p.stdio.WriteMessage(ctx, data)
}

func (p *acpDirectProcessTransport) closeStdout() {
	p.stdoutMu.Lock()
	if p.stdoutTimer != nil {
		p.stdoutTimer.Stop()
		p.stdoutTimer = nil
	}
	if !p.stdoutClosed {
		p.stdoutClosed = true
		_ = p.stdoutR.Close()
	}
	p.stdoutMu.Unlock()
}

// Kill terminates the entire process tree (process group on Unix, Job Object on
// Windows) with optional grace before forced termination.
func (p *acpDirectProcessTransport) Kill(grace time.Duration) {
	if p == nil {
		return
	}
	_ = p.stdinW.Close()
	p.tree.Kill(p.exited, grace)
}

// Close closes stdin, gives a responsive stdio agent a brief window to exit on
// EOF before terminating the entire process tree, waits for reap, and closes
// the tree's OS handle (Win32 Job Object) and stdout pipe.
func (p *acpDirectProcessTransport) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		if p.stopOnDone != nil {
			p.stopOnDone()
		}
		_ = p.stdinW.Close()
		if p.ctx == nil || p.ctx.Err() == nil {
			timer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-p.exited:
				timer.Stop()
			case <-timer.C:
			}
		}
		p.tree.Kill(p.exited, acpCloseGrace)
		<-p.exited
		p.tree.Close()
		p.closeStdout()
	})
	return nil
}

func (p *acpDirectProcessTransport) Detach() error {
	return p.Close()
}
