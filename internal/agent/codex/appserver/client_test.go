package appserver

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// newPipeClient returns a stdio (NDJSON) client over in-process pipe ends,
// standing in for a `codex app-server --stdio` child's stdout and stdin.
func newPipeClient(r io.ReadCloser, w io.WriteCloser, maxFrame int, mode notificationMode) *AppServerClient {
	return newClient(newNDJSONTransport(r, w, maxFrame, func() error {
		_ = w.Close()
		return r.Close()
	}), mode)
}

// testPeer is the app-server end of a test connection, speaking raw frames
// with the same framing as the client's transport.
type testPeer struct {
	read   func() ([]byte, error)
	write  func([]byte) error
	hangUp func()
}

type peerRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (p *testPeer) next() (peerRequest, error) {
	frame, err := p.read()
	if err != nil {
		return peerRequest{}, err
	}
	var req peerRequest
	if err := json.Unmarshal(frame, &req); err != nil {
		return peerRequest{}, fmt.Errorf("peer: bad frame %q: %w", frame, err)
	}
	return req, nil
}

func (p *testPeer) recv(t *testing.T) peerRequest {
	t.Helper()
	req, err := p.next()
	if err != nil {
		t.Fatalf("peer recv: %v", err)
	}
	return req
}

func (p *testPeer) send(t *testing.T, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.write(b); err != nil {
		t.Fatalf("peer send: %v", err)
	}
}

// hangUpReply, returned by a serve handler, drops the connection instead of
// answering, as a crashing server would.
type hangUpReply struct{}

// serve answers every request with handle (nil: no reply) until the
// connection ends. It runs on its own goroutine, so it never fails the test.
func (p *testPeer) serve(handle func(req peerRequest) any) {
	for {
		req, err := p.next()
		if err != nil {
			return
		}
		resp := handle(req)
		if resp == nil {
			continue
		}
		if _, ok := resp.(hangUpReply); ok {
			p.hangUp()
			return
		}
		b, err := json.Marshal(resp)
		if err != nil || p.write(b) != nil {
			return
		}
	}
}

func connectStdio(t *testing.T) (*AppServerClient, *testPeer) {
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	c := newPipeClient(clientR, clientW, stdioMaxFrameBytes, liveNotifications)
	hangUp := func() {
		_ = serverW.Close()
		_ = serverR.Close()
	}
	t.Cleanup(func() {
		_ = c.Close()
		hangUp()
	})
	sc := bufio.NewScanner(serverR)
	return c, &testPeer{
		read: func() ([]byte, error) {
			if sc.Scan() {
				return sc.Bytes(), nil
			}
			return nil, cmp.Or(sc.Err(), io.EOF)
		},
		write: func(b []byte) error {
			_, err := serverW.Write(append(b, '\n'))
			return err
		},
		hangUp: hangUp,
	}
}

func connectWS(t *testing.T) (*AppServerClient, *testPeer) {
	conns := make(chan *websocket.Conn, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conns <- conn
		<-release
	}))
	c, err := DialAppServerWS(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), "")
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	conn := <-conns
	t.Cleanup(func() {
		_ = c.Close()
		_ = conn.Close()
		close(release)
		srv.Close()
	})
	return c, &testPeer{
		read: func() ([]byte, error) {
			_, b, err := conn.ReadMessage()
			return b, err
		},
		write: func(b []byte) error { return conn.WriteMessage(websocket.TextMessage, b) },
		// Drop the TCP connection without a close frame, like a crashed server.
		hangUp: func() { _ = conn.Close() },
	}
}

var transportCases = []struct {
	name    string
	connect func(t *testing.T) (*AppServerClient, *testPeer)
}{
	{"websocket", connectWS},
	{"stdio", connectStdio},
}

func forEachTransport(t *testing.T, test func(t *testing.T, c *AppServerClient, p *testPeer)) {
	for _, tc := range transportCases {
		t.Run(tc.name, func(t *testing.T) {
			c, p := tc.connect(t)
			test(t, c, p)
		})
	}
}

type callResult struct {
	method string
	echo   string
	err    error
}

func goCall(ctx context.Context, c *AppServerClient, method string) <-chan callResult {
	ch := make(chan callResult, 1)
	go func() {
		var out struct {
			Echo string `json:"echo"`
		}
		err := c.Call(ctx, method, nil, &out)
		ch <- callResult{method: method, echo: out.Echo, err: err}
	}()
	return ch
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func TestClientCorrelatesOutOfOrderResponses(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		methods := []string{"a", "b", "c"}
		var calls []<-chan callResult
		for _, m := range methods {
			calls = append(calls, goCall(t.Context(), c, m))
		}
		var reqs []peerRequest
		for range methods {
			reqs = append(reqs, p.recv(t))
		}
		// Responses nobody waits for must not disturb correlation.
		p.send(t, map[string]any{"id": 999, "result": map[string]any{"echo": "stray"}})
		p.send(t, map[string]any{"id": "not-a-number", "result": map[string]any{"echo": "stray"}})
		for i := len(reqs) - 1; i >= 0; i-- {
			p.send(t, map[string]any{"jsonrpc": "2.0", "id": reqs[i].ID, "result": map[string]any{"echo": reqs[i].Method}})
		}
		for _, call := range calls {
			res := await(t, call)
			if res.err != nil || res.echo != res.method {
				t.Fatalf("call %q got echo %q err %v", res.method, res.echo, res.err)
			}
		}
	})
}

func TestClientDeliversNotificationsInterleavedWithResponses(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		var mu sync.Mutex
		var intercepted []string
		c.SetNotificationInterceptor(func(n Notification) bool {
			mu.Lock()
			defer mu.Unlock()
			intercepted = append(intercepted, n.Method)
			return n.Method == "consumed"
		})

		call := goCall(t.Context(), c, "slow")
		req := p.recv(t)
		p.send(t, map[string]any{"method": "first", "emittedAtMs": 7, "params": map[string]any{"n": 1}})
		p.send(t, map[string]any{"method": "consumed"})
		p.send(t, map[string]any{"id": req.ID, "result": map[string]any{"echo": "slow"}})
		p.send(t, map[string]any{"id": nil, "method": "second"}) // a null id is a notification
		if res := await(t, call); res.err != nil || res.echo != "slow" {
			t.Fatalf("call = %+v", res)
		}

		first := await(t, c.Notifications())
		if first.Method != "first" || first.EmittedAtMs != 7 || string(first.Params) != `{"n":1}` {
			t.Fatalf("first notification = %+v", first)
		}
		if second := await(t, c.Notifications()); second.Method != "second" {
			t.Fatalf("second notification = %+v, want second (consumed must not be queued)", second)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.Join(intercepted, ",") != "first,consumed,second" {
			t.Fatalf("interceptor saw %v", intercepted)
		}
	})
}

func TestClientReturnsServerErrorObjects(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "thread/rollback")
		req := p.recv(t)
		p.send(t, map[string]any{"id": req.ID, "error": map[string]any{
			"code": -32601, "message": "method not found", "data": map[string]any{"method": "thread/rollback"},
		}})
		err := await(t, call).err
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32601 || string(rpcErr.Data) != `{"method":"thread/rollback"}` {
			t.Fatalf("err = %#v, want *RPCError -32601", err)
		}
		if !IsMethodNotFound(err) || IsInvalidRequest(err) {
			t.Fatalf("classification wrong for %v", err)
		}
		// The server answered, so delivery is certain.
		if errors.Is(err, ErrResponseUncertain) || errors.Is(err, ErrResponseDecode) {
			t.Fatalf("server error marked as transport stage: %v", err)
		}
		if err.Error() != "codex app-server rpc error -32601: method not found" {
			t.Fatalf("message = %q", err.Error())
		}
	})
}

func TestClientMarksUndecodableResultAccepted(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "turn/start")
		req := p.recv(t)
		p.send(t, map[string]any{"id": req.ID, "result": map[string]any{"echo": 42}})
		err := await(t, call).err
		if !errors.Is(err, ErrResponseDecode) || errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("err = %v, want ErrResponseDecode only", err)
		}
		if !strings.HasPrefix(err.Error(), "codex app-server decode turn/start: ") {
			t.Fatalf("message = %q", err.Error())
		}
	})
}

func TestClientFailsPendingCallsWhenConnectionDrops(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "turn/start")
		p.recv(t)
		p.hangUp()

		err := await(t, call).err
		if !errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("err = %v, want ErrResponseUncertain", err)
		}
		await(t, c.Done())
		// Notifications closes before Done, so this ends at once.
		for n := range c.Notifications() {
			t.Fatalf("unexpected notification %+v", n)
		}
		// A call after the disconnect is never written, so it is not uncertain.
		err = c.Call(t.Context(), "turn/start", nil, nil)
		if err == nil || errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("call after disconnect err = %v", err)
		}
	})
}

func TestClientCloseFailsPendingCalls(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "thread/read")
		p.recv(t)
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := await(t, call).err; !errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("err = %v, want ErrResponseUncertain", err)
		}
		await(t, c.Done())
	})
}

func TestClientContextCancelDropsLateResponse(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		ctx, cancel := context.WithCancel(t.Context())
		call := goCall(ctx, c, "turn/interrupt")
		stale := p.recv(t)
		cancel()
		err := await(t, call).err
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("err = %v, want Canceled and ErrResponseUncertain", err)
		}
		if err.Error() != context.Canceled.Error() {
			t.Fatalf("message = %q, want the bare context error", err.Error())
		}

		// The cancelled call's late reply must not be taken for the next one's.
		next := goCall(t.Context(), c, "fresh")
		req := p.recv(t)
		p.send(t, map[string]any{"id": stale.ID, "result": map[string]any{"echo": "stale"}})
		p.send(t, map[string]any{"id": req.ID, "result": map[string]any{"echo": "fresh"}})
		if res := await(t, next); res.err != nil || res.echo != "fresh" {
			t.Fatalf("next call = %+v", res)
		}
	})
}

func TestClientAnswersHandledServerRequests(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		var seen []string // written by the read loop, read after a later frame round-trips
		var seenMu sync.Mutex
		c.SetServerRequestHandler(func(id json.RawMessage, method string, params json.RawMessage) (bool, any, *RPCError) {
			seenMu.Lock()
			seen = append(seen, method)
			seenMu.Unlock()
			switch method {
			case "item/tool/call":
				return true, map[string]any{"ok": string(params)}, nil
			case "item/commandExecution/requestApproval":
				return true, nil, &RPCError{Code: -32000, Message: "declined"}
			}
			return false, nil, nil
		})
		// Neither a request nor a notification: dropped, never handed to the handler.
		p.send(t, map[string]any{"id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}, "params": map[string]any{"threadId": "th"}})
		p.send(t, map[string]any{"id": "srv-1", "method": "ignored/request"})
		p.send(t, map[string]any{"id": "srv-2", "method": "item/tool/call", "params": map[string]any{"x": 1}})
		p.send(t, map[string]any{"id": 3, "method": "item/commandExecution/requestApproval"})

		replies := map[string]string{}
		for range 2 {
			frame, err := p.read()
			if err != nil {
				t.Fatal(err)
			}
			var reply struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.Unmarshal(frame, &reply); err != nil {
				t.Fatal(err)
			}
			replies[string(reply.ID)] = string(frame)
		}
		if got := replies[`"srv-2"`]; got != `{"jsonrpc":"2.0","id":"srv-2","result":{"ok":"{\"x\":1}"}}` {
			t.Fatalf("tool reply = %s", got)
		}
		if got := replies[`3`]; got != `{"jsonrpc":"2.0","id":3,"error":{"code":-32000,"message":"declined"}}` {
			t.Fatalf("approval reply = %s", got)
		}
		// The unhandled request got no reply: the next frame is our own call.
		call := goCall(t.Context(), c, "after")
		if req := p.recv(t); req.Method != "after" {
			t.Fatalf("next frame = %+v, want the after call", req)
		}
		p.hangUp()
		await(t, call)
		seenMu.Lock()
		defer seenMu.Unlock()
		if want := []string{"ignored/request", "item/tool/call", "item/commandExecution/requestApproval"}; !slices.Equal(seen, want) {
			t.Fatalf("handler saw %q, want %q", seen, want)
		}
	})
}

func TestClientOneShotRetainsNoNotifications(t *testing.T) {
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	c := newPipeClient(clientR, clientW, stdioMaxFrameBytes, discardNotifications)
	defer c.Close()
	defer serverW.Close()
	go func() {
		sc := bufio.NewScanner(serverR)
		if !sc.Scan() {
			return
		}
		var req peerRequest
		_ = json.Unmarshal(sc.Bytes(), &req)
		// Far more than a live client's 256-slot queue holds.
		for i := range 1000 {
			b, _ := json.Marshal(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"delta": strings.Repeat("x", i)}})
			_, _ = serverW.Write(append(b, '\n'))
		}
		b, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"echo": "done"}})
		_, _ = serverW.Write(append(b, '\n'))
	}()
	if res := await(t, goCall(t.Context(), c, "model/list")); res.err != nil || res.echo != "done" {
		t.Fatalf("call = %+v", res)
	}
	if n := len(c.notifs); n != 0 {
		t.Fatalf("one-shot client retained %d notifications", n)
	}
}

func TestClientSendsNothingForAnEndedContext(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := c.Call(ctx, "turn/start", nil, nil)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("err = %v, want bare context.Canceled", err)
		}
		call := goCall(t.Context(), c, "next")
		if req := p.recv(t); req.Method != "next" {
			t.Fatalf("first frame = %q, want next: the cancelled call must not be sent", req.Method)
		}
		p.hangUp()
		await(t, call)
	})
}

func TestClientWaitForWriteEndsWithContext(t *testing.T) {
	// Only a pipe can stall a write: nothing drains it until the peer reads.
	c, p := connectStdio(t)
	stalled := goCall(t.Context(), c, "stalled") // blocks inside the write
	for deadline := time.Now().Add(5 * time.Second); len(c.writeSem) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("stalled call never started writing")
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.Call(ctx, "queued", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrResponseUncertain) {
		t.Fatalf("err = %v, want bare DeadlineExceeded", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("call waited %v behind a stalled write", waited)
	}

	req := p.recv(t)
	if req.Method != "stalled" {
		t.Fatalf("frame = %q, want stalled", req.Method)
	}
	p.send(t, map[string]any{"id": req.ID, "result": map[string]any{"echo": "stalled"}})
	if res := await(t, stalled); res.err != nil {
		t.Fatalf("stalled call: %v", res.err)
	}
	next := goCall(t.Context(), c, "next")
	if req := p.recv(t); req.Method != "next" {
		t.Fatalf("frame = %q, want next: the timed-out call must not be sent", req.Method)
	}
	p.hangUp()
	await(t, next)
}

func TestClientSettlesOnlyOnRealResponses(t *testing.T) {
	forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
		call := goCall(t.Context(), c, "thread/queue/add")
		req := p.recv(t)
		// Neither result nor error: not an answer, so the call keeps waiting.
		p.send(t, map[string]any{"id": req.ID})
		p.send(t, map[string]any{"id": req.ID, "error": nil})
		p.send(t, map[string]any{"id": req.ID, "error": map[string]any{"code": -32600, "message": "queue unsupported"}})
		if err := await(t, call).err; !IsInvalidRequest(err) {
			t.Fatalf("err = %v, want the real -32600", err)
		}

		// An explicit null result is a success.
		call = goCall(t.Context(), c, "turn/interrupt")
		req = p.recv(t)
		p.send(t, map[string]any{"id": req.ID, "result": nil})
		if res := await(t, call); res.err != nil {
			t.Fatalf("null result: %v", res.err)
		}
	})
}
