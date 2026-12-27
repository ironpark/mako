package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
)

// ErrResponseUncertain marks errors from Call when the JSON-RPC request frame
// was already written to the transport before the response was lost (for
// example, context timeout or connection drop while awaiting reply).
// Callers must not fall back to PTY typing or automatically retry on uncertain
// delivery to prevent duplicate prompt submission.
var ErrResponseUncertain = errors.New("codex app-server: request sent but response was not received")

// ErrResponseDecode marks errors from Call when the JSON-RPC server returned a
// successful result payload (confirming the request was accepted), but local
// JSON unmarshaling into out failed. Prompt callers treat this as accepted so
// they never retry or fall back to PTY typing.
var ErrResponseDecode = errors.New("codex app-server: response accepted but failed to decode")

// callStageError attaches a transport-stage sentinel to cause without altering
// cause.Error() so non-prompt RPC error messages stay clean for users.
type callStageError struct {
	stage error
	cause error
}

func (e *callStageError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return e.stage.Error()
}

func (e *callStageError) Unwrap() []error {
	if e.cause != nil {
		return []error{e.stage, e.cause}
	}
	return []error{e.stage}
}

// RPCError is a JSON-RPC 2.0 error returned by codex app-server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("codex app-server rpc error %d: %s", e.Code, e.Message)
}

// IsInvalidRequest reports whether err is a JSON-RPC -32600 invalid request error
// (for example, when a thread does not support queued submissions or has no rollout yet).
func IsInvalidRequest(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32600
}

// IsMethodNotFound reports whether err is a JSON-RPC -32601 method not found error.
func IsMethodNotFound(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32601
}

// wireMessage handles all JSON-RPC 2.0 frames emitted by codex app-server.
type wireMessage struct {
	ID          json.RawMessage `json:"id,omitempty"`
	Method      string          `json:"method,omitempty"`
	Params      json.RawMessage `json:"params,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       *RPCError       `json:"error,omitempty"`
	EmittedAtMs int64           `json:"emittedAtMs,omitempty"`
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

// AppServerClient speaks JSON-RPC 2.0 to codex app-server over any transport:
// a WebSocket on a Unix socket or loopback TCP (DialAppServerUnix,
// DialAppServerWS), or the NDJSON stdio of a short-lived
// `codex app-server --stdio` process. One read loop correlates responses to
// pending calls by id, delivers notifications, and answers server requests.
type AppServerClient struct {
	t transport
	// writeSem (capacity 1) serializes writeFrame; unlike a mutex, a caller
	// can give up waiting for it when its context ends.
	writeSem chan struct{}

	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	closed  bool
	readErr error

	interruptMu    sync.Mutex
	interruptCount int
	interruptDone  chan struct{}

	queue     *notifQueue // nil when notifications are discarded
	notifs    chan Notification
	done      chan struct{}
	closing   chan struct{} // closed by Close
	closeOnce sync.Once

	reqHandlerMu sync.RWMutex
	reqHandler   func(id json.RawMessage, method string, params json.RawMessage) (handled bool, result any, rpcErr *RPCError)

	notifHookMu sync.RWMutex
	notifHook   func(Notification) bool
}

// notificationMode says whether a client queues notifications for
// Notifications() or only shows them to the interceptor.
type notificationMode int

const (
	// liveNotifications queues them, for a long-lived session that consumes
	// Notifications().
	liveNotifications notificationMode = iota
	// discardNotifications queues none, for one-shot clients that never read
	// Notifications(), so a burst of them retains nothing.
	discardNotifications
)

// newClient starts the read loop over t; the client owns t from here on.
func newClient(t transport, mode notificationMode) *AppServerClient {
	c := &AppServerClient{
		t:        t,
		writeSem: make(chan struct{}, 1),
		pending:  map[int64]chan rpcResponse{},
		notifs:   make(chan Notification),
		done:     make(chan struct{}),
		closing:  make(chan struct{}),
	}
	if mode == liveNotifications {
		c.queue = newNotifQueue(notifPreviewLimit, notifQueueLimit)
		go c.handOutNotifications()
	} else {
		close(c.notifs)
	}
	go c.readLoop()
	return c
}

// handOutNotifications passes the queue on to Notifications().
func (c *AppServerClient) handOutNotifications() {
	defer close(c.notifs)
	for {
		n, ok := c.queue.pop()
		if !ok {
			return
		}
		select {
		case c.notifs <- n:
		case <-c.closing:
			return
		}
	}
}

// Notifications returns the server's notifications in order. It ends with
// Close, or after the last of them when the connection drops. Those that only
// preview an item may be missing when the consumer is far behind.
func (c *AppServerClient) Notifications() <-chan Notification { return c.notifs }

// Done is closed when the underlying connection terminates.
func (c *AppServerClient) Done() <-chan struct{} { return c.done }

// SetServerRequestHandler registers an optional handler for JSON-RPC server
// requests (messages carrying both id and method). The handler is invoked
// synchronously in readLoop (so state updates happen before any subsequent
// frame or disconnect), and must be non-blocking; when fn returns handled=true,
// the JSON-RPC reply is written asynchronously.
func (c *AppServerClient) SetServerRequestHandler(fn func(id json.RawMessage, method string, params json.RawMessage) (handled bool, result any, rpcErr *RPCError)) {
	c.reqHandlerMu.Lock()
	c.reqHandler = fn
	c.reqHandlerMu.Unlock()
}

// SetNotificationInterceptor registers an optional lossless handler invoked
// synchronously in readLoop for every incoming server notification before it
// enters the queue. When fn returns true, the
// notification is consumed and not queued to Notifications(). Handlers must be
// non-blocking so readLoop is never stalled.
func (c *AppServerClient) SetNotificationInterceptor(fn func(Notification) bool) {
	c.notifHookMu.Lock()
	c.notifHook = fn
	c.notifHookMu.Unlock()
}

// Close closes the transport, which ends the read loop and fails all pending
// RPC calls. For a stdio client it also ends the app-server process.
func (c *AppServerClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closing)
		if c.queue != nil {
			c.queue.close()
		}
		err = c.t.close()
	})
	return err
}

func (c *AppServerClient) readLoop() {
	defer func() {
		c.mu.Lock()
		c.closed = true
		err := c.readErr
		if err == nil {
			err = io.EOF
		}
		for id, ch := range c.pending {
			ch <- rpcResponse{err: err}
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if c.queue != nil {
			c.queue.end()
		}
		close(c.done)
	}()

	for {
		frame, err := c.t.readFrame()
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			c.mu.Unlock()
			return
		}
		c.dispatch(frame)
	}
}

// dispatch routes one inbound frame: a response to its pending call, a
// notification to the interceptor or Notifications(), a server request to
// the registered handler. Frames that are not JSON-RPC objects, responses
// with neither result nor error, and responses nobody waits for (late, after
// a cancelled call) are dropped; a pending call settles only on a real
// answer. An explicit "result": null is a real answer: it decodes as a
// non-nil RawMessage "null", unlike an absent member.
func (c *AppServerClient) dispatch(frame []byte) {
	var msg wireMessage
	if json.Unmarshal(frame, &msg) != nil {
		return
	}
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case hasID && msg.Method == "":
		var id int64
		if json.Unmarshal(msg.ID, &id) != nil || (msg.Result == nil && msg.Error == nil) {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if msg.Error != nil {
			ch <- rpcResponse{err: msg.Error}
		} else {
			ch <- rpcResponse{result: msg.Result}
		}
	case !hasID && msg.Method != "":
		c.deliverNotification(Notification{Method: msg.Method, Params: msg.Params, EmittedAtMs: msg.EmittedAtMs})
	case hasID:
		c.handleServerRequest(msg)
	}
}

func (c *AppServerClient) deliverNotification(n Notification) {
	c.notifHookMu.RLock()
	hook := c.notifHook
	c.notifHookMu.RUnlock()
	if hook != nil && hook(n) {
		return
	}
	if c.queue != nil {
		c.queue.push(n)
	}
}

// handleServerRequest is passive by default so the connected --remote TUI and
// Mako's PermissionRequest hook handle main-thread approvals, while registered
// side-thread handlers can reject unsolicited tool/approval requests
// synchronously before any subsequent frame or disconnect can race ahead of
// the refusal.
func (c *AppServerClient) handleServerRequest(msg wireMessage) {
	c.reqHandlerMu.RLock()
	handler := c.reqHandler
	c.reqHandlerMu.RUnlock()
	if handler == nil {
		return
	}
	reqID := slices.Clone(msg.ID)
	handled, result, rpcErr := handler(reqID, msg.Method, slices.Clone(msg.Params))
	if !handled {
		return
	}
	var resp any
	if rpcErr != nil {
		resp = struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Error   *RPCError       `json:"error"`
		}{JSONRPC: "2.0", ID: reqID, Error: rpcErr}
	} else {
		resp = struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  any             `json:"result"`
		}{JSONRPC: "2.0", ID: reqID, Result: result}
	}
	if payload, err := json.Marshal(resp); err == nil {
		go func() {
			_ = c.writeFrame(context.Background(), payload)
		}()
	}
}

// Call sends a JSON-RPC 2.0 request and decodes the response into out (if non-nil).
//
// A context that ends before the request is written returns the bare
// ctx.Err(): nothing was sent. Once written, losing the response (context
// end, disconnect) is marked ErrResponseUncertain.
func (c *AppServerClient) Call(ctx context.Context, method string, params, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	c.mu.Lock()
	if c.closed {
		err := c.readErr
		c.mu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return err
	}
	c.pending[id] = ch
	c.mu.Unlock()

	req := struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int64  `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		c.dropPending(id)
		return err
	}
	if err := c.writeFrame(ctx, payload); err != nil {
		c.dropPending(id)
		return err
	}

	select {
	case resp := <-ch:
		if resp.err != nil {
			if _, ok := errors.AsType[*RPCError](resp.err); ok {
				return resp.err
			}
			return &callStageError{stage: ErrResponseUncertain, cause: resp.err}
		}
		if out != nil && len(resp.result) > 0 {
			if err := json.Unmarshal(resp.result, out); err != nil {
				return &callStageError{
					stage: ErrResponseDecode,
					cause: fmt.Errorf("codex app-server decode %s: %w", method, err),
				}
			}
		}
		return nil
	case <-ctx.Done():
		c.dropPending(id)
		return &callStageError{stage: ErrResponseUncertain, cause: ctx.Err()}
	}
}

// Notify sends a JSON-RPC 2.0 notification (no response expected).
func (c *AppServerClient) Notify(method string, params any) error {
	msg := struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.writeFrame(context.Background(), payload)
}

// writeFrame writes one frame once no other write is in progress. Waiting
// for that ends with ctx, returning the bare ctx.Err() with nothing sent; a
// write already in progress is only interrupted by Close.
func (c *AppServerClient) writeFrame(ctx context.Context, payload []byte) error {
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.writeSem }()
	if err := ctx.Err(); err != nil { // both were ready; select picked at random
		return err
	}
	return c.t.writeFrame(payload)
}

func (c *AppServerClient) dropPending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}
