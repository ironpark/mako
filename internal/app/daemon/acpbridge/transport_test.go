package acpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/acp-go/router"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/wire/corewire"
)

func TestACPTransportHTTP(t *testing.T) {
	for _, detach := range []bool{true, false} {
		name := "close"
		if detach {
			name = "detach"
		}
		t.Run(name, func(t *testing.T) {
			opened, stopped := make(chan struct{}), make(chan struct{})
			var deletes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					w.Header().Set(acphttp.ConnectionIDHeader, "local-conn")
					io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`)
				case http.MethodGet:
					w.Header().Set("Content-Type", "text/event-stream")
					w.(http.Flusher).Flush()
					close(opened)
					<-r.Context().Done()
					close(stopped)
				case http.MethodDelete:
					if got := r.Header.Get(acphttp.ConnectionIDHeader); got != "local-conn" {
						t.Errorf("DELETE with connection %q", got)
					}
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			tr := newACPHTTPTransport(server.URL, server.Client())
			defer tr.Close()
			capture := &acpInitializingTransport{detachableTransport: tr}
			err := capture.WriteMessage(ctx, jsontext.Value(`{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":1}}`))
			if err != nil {
				t.Fatal(err)
			}
			if msg, err := capture.ReadMessage(ctx); err != nil || !strings.Contains(string(msg), "result") {
				t.Fatalf("initialize reply %s, %v", msg, err)
			}
			agent := &router.Agent{}
			if err := capture.retainInitializeResult(agent); err != nil {
				t.Fatal(err)
			}
			b := &Bridge{agent: agent}
			raw, err := b.CheckpointInitRaw()
			if err != nil || string(raw) != `{"protocolVersion":1}` {
				t.Fatalf("retained initialize result %s: %v", raw, err)
			}
			select {
			case <-opened:
			case <-ctx.Done():
				t.Fatal("event stream did not open")
			}
			if tr.ConnectionID() != "local-conn" {
				t.Fatal("lost connection ID")
			}
			var want int32
			if detach {
				err = tr.Detach()
			} else {
				err = tr.Close()
				want = 1
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-stopped:
			case <-ctx.Done():
				t.Fatal("event stream did not stop")
			}
			if _, err := tr.ReadMessage(ctx); !errors.Is(err, io.EOF) {
				t.Fatalf("read after shutdown: %v", err)
			}
			if err := tr.Close(); err != nil {
				t.Fatal(err)
			}
			if got := deletes.Load(); got != want {
				t.Fatalf("server received %d DELETE requests, want %d", got, want)
			}
		})
	}
}

type acpTestStdioPeer struct {
	events  chan core.StdioEvent
	acks    chan uint64
	release chan struct{}
	sent    []byte
	limit   int // the longest message taken, when not 0
	calls   []string
	p       corewire.ACPCheckpointPayload
	err     error
}

func (p *acpTestStdioPeer) Events() <-chan core.StdioEvent { return p.events }
func (p *acpTestStdioPeer) SendRPC(b []byte) error {
	if p.limit > 0 && len(b) > p.limit {
		return fmt.Errorf("%w: %d bytes", corewire.ErrRPCTooLong, len(b))
	}
	p.sent = append([]byte(nil), b...)
	return nil
}
func (p *acpTestStdioPeer) SendAck(seq uint64) error { p.acks <- seq; <-p.release; return nil }
func (p *acpTestStdioPeer) SendACPCheckpoint(cp corewire.ACPCheckpointPayload) error {
	p.p = cp
	p.calls = append(p.calls, "checkpoint")
	return p.err
}
func (p *acpTestStdioPeer) Close(time.Duration) error { p.calls = append(p.calls, "close"); return nil }
func (p *acpTestStdioPeer) Detach() error             { p.calls = append(p.calls, "detach"); return nil }

func TestACPTransportAsyncACK(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	p := &acpTestStdioPeer{events: make(chan core.StdioEvent, 3), acks: make(chan uint64, 2), release: make(chan struct{})}
	var entered atomic.Bool
	unblock := make(chan struct{})
	tr := newACPStdioTransport(p, func() (corewire.ACPCheckpointPayload, error) { return corewire.ACPCheckpointPayload{Seq: 97}, nil }, func(ev core.StdioEvent) (bool, error) {
		if entered.CompareAndSwap(false, true) {
			select {
			case <-unblock:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		return ev.Seq != 99, nil
	})
	release := func() {
		select {
		case <-p.release:
		default:
			close(p.release)
		}
	}
	defer func() { release(); tr.Detach() }()
	line := []byte(`{"jsonrpc":"2.0","method":"session/update"}`)
	p.events <- core.StdioEvent{Type: corewire.FrameRPCRecv, Seq: 98, Line: line}
	read := make(chan error, 1)
	go func() {
		msg, err := tr.ReadMessage(ctx)
		if err == nil && string(msg) != string(line) {
			err = errors.New("different received message")
		}
		read <- err
	}()
	select {
	case seq := <-p.acks:
		if seq != 98 {
			t.Fatalf("first ACK %d", seq)
		}
	case <-ctx.Done():
		t.Fatal("ACK waited on bridge callback")
	}
	close(unblock)
	select {
	case err := <-read:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("ReadMessage waited on ACK write")
	}
	p.events <- core.StdioEvent{Type: corewire.FrameRPCRecv, Seq: 99, Line: []byte("duplicate")}
	p.events <- core.StdioEvent{Type: corewire.FrameRPCRecv, Seq: 100, Line: line}
	if msg, err := tr.ReadMessage(ctx); err != nil || string(msg) != string(line) {
		t.Fatalf("read during blocked ACK: %s, %v", msg, err)
	}
	release()
	select {
	case seq := <-p.acks:
		if seq != 100 {
			t.Fatalf("cumulative ACK %d", seq)
		}
	case <-ctx.Done():
		t.Fatal("missed final ACK")
	}
	if err := tr.WriteMessage(ctx, line); err != nil || string(p.sent) != string(line) {
		t.Fatalf("write %q, %v", p.sent, err)
	}
	if err := tr.Detach(); err != nil {
		t.Fatal(err)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if p.p.Seq != 97 || !reflect.DeepEqual(p.calls, []string{"checkpoint", "detach"}) {
		t.Fatalf("final snapshot %+v, calls %v", p.p, p.calls)
	}
}

// A message too long for the core fails alone: the SDK ends the connection on
// any error of WriteMessage.
func TestACPTransportRefusesOneLongMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := &acpTestStdioPeer{events: make(chan core.StdioEvent, 1), limit: 200}
	tr := newACPStdioTransport(p, nil, nil)
	defer tr.Close()
	long := strings.Repeat("a", 200)

	if err := tr.WriteMessage(ctx, jsontext.Value(`{"jsonrpc":"2.0","id":"p-1","method":"session/prompt","params":"`+long+`"}`)); err != nil {
		t.Fatal(err)
	}
	msg, err := tr.ReadMessage(ctx)
	if err != nil || !strings.HasPrefix(string(msg), `{"jsonrpc":"2.0","id":"p-1","error":{"code":-32603,"message":"corewire: RPC message too long`) {
		t.Fatalf("the caller of the request gets %s, %v", msg, err)
	}
	if p.sent != nil {
		t.Fatalf("the agent gets %s", p.sent)
	}
	if err := tr.WriteMessage(ctx, jsontext.Value(`{"jsonrpc":"2.0","id":4,"result":"`+long+`"}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(p.sent), `{"jsonrpc":"2.0","id":4,"error":{"code":-32603`) {
		t.Fatalf("the agent's request is answered with %s", p.sent)
	}
	const next = `{"jsonrpc":"2.0","id":5,"method":"session/prompt"}`
	if err := tr.WriteMessage(ctx, jsontext.Value(next)); err != nil || string(p.sent) != next {
		t.Fatalf("the next message: %s, %v", p.sent, err)
	}
}

// The SDK reads no message with text that is not valid Unicode. If that is a
// reply, its request waits forever.
func TestACPTransportMendsText(t *testing.T) {
	line := []byte(`{"jsonrpc":"2.0","id":1,"result":{"n":1.50,"text":"cut \ud83d"}}`)
	want := `{"jsonrpc":"2.0","id":1,"result":{"n":1.50,"text":"cut ` + "\ufffd" + `"}}`
	p := &acpTestStdioPeer{events: make(chan core.StdioEvent, 1), acks: make(chan uint64, 1), release: make(chan struct{})}
	close(p.release)
	p.events <- core.StdioEvent{Type: corewire.FrameRPCRecv, Seq: 1, Line: line}
	stdio := newACPStdioTransport(p, nil, func(ev core.StdioEvent) (bool, error) {
		if string(ev.Line) != want {
			t.Errorf("the bridge sees %s", ev.Line)
		}
		return true, nil
	})
	defer stdio.Close()
	endpoint := &acpInitializingTransport{detachableTransport: acpTestEndpoint(line)}
	for _, tr := range []interface {
		ReadMessage(context.Context) (jsontext.Value, error)
	}{stdio, endpoint} {
		if msg, err := tr.ReadMessage(t.Context()); err != nil || string(msg) != want {
			t.Errorf("%T: %s, %v", tr, msg, err)
		}
	}
}

// acpTestEndpoint is an endpoint that says one thing.
type acpTestEndpoint jsontext.Value

func (e acpTestEndpoint) ReadMessage(context.Context) (jsontext.Value, error) {
	return jsontext.Value(e), nil
}
func (acpTestEndpoint) WriteMessage(context.Context, jsontext.Value) error { return nil }
func (acpTestEndpoint) Close() error                                       { return nil }
func (acpTestEndpoint) Detach() error                                      { return nil }

func FuzzMendMessage(f *testing.F) {
	for _, s := range []string{`{"a":"\ud83d"}`, `{"a":"\uD83D\uDE00 \ude00"}`, "{\"a\":\"\xff\"}", `{"\ud800":1,"\ud801":2}`, `["\\ud83d"]`, `{"n":1.50e+2} `, `{"a":"\ud8`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, msg []byte) {
		got := mendMessage(slices.Clone(msg))
		var was, is any
		if json.Unmarshal(msg, &was) != nil {
			if !bytes.Equal(got, msg) {
				t.Fatalf("%q, which is no JSON, became %q", msg, got)
			}
			return
		}
		if !got.IsValid(jsontext.AllowDuplicateNames(true)) {
			t.Fatalf("%q became %q, which the SDK cannot read", msg, got)
		}
		if err := json.Unmarshal(got, &is); err != nil || !reflect.DeepEqual(was, is) {
			t.Fatalf("%q became %q: %v", msg, got, err)
		}
	})
}

func TestACPTransportStdioShutdown(t *testing.T) {
	p := &acpTestStdioPeer{}
	tr := newACPStdioTransport(p, nil, nil)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tr.Detach(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.calls, []string{"close"}) {
		t.Fatalf("destructive shutdown: %v", p.calls)
	}

	p = &acpTestStdioPeer{err: errors.New("wire write failed")}
	tr = newACPStdioTransport(p, func() (corewire.ACPCheckpointPayload, error) { return corewire.ACPCheckpointPayload{}, nil }, nil)
	if err := tr.Detach(); !errors.Is(err, p.err) || !reflect.DeepEqual(p.calls, []string{"checkpoint", "detach"}) {
		t.Fatalf("checkpoint failure: %v, %v", err, p.calls)
	}
}

func TestACPTransportUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket transport")
	}
	// Darwin has a short sockaddr_un limit. The testing temp directory can
	// already exceed it, so bind a short path in a private temp directory.
	dir, err := os.MkdirTemp("/tmp", "acp-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	path := filepath.Join(dir, "rpc")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err == nil {
			_, err = io.WriteString(conn, line)
		}
		done <- err
	}()
	tr, err := dialACPUnixNDJSON(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	msg := jsontext.Value(`{"jsonrpc":"2.0","id":1,"result":"ok"}`)
	if err := tr.WriteMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if got, err := tr.ReadMessage(ctx); err != nil || string(got) != string(msg) {
		t.Fatalf("read %q, %v", got, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := tr.Detach(); err != nil {
		t.Fatal(err)
	}

	httpPath := filepath.Join(dir, "http")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set(acphttp.ConnectionIDHeader, "unix-conn")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	srv.Listener.Close()
	srv.Listener, err = net.Listen("unix", httpPath)
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer srv.Close()
	httpTr := newACPUnixHTTPTransport(httpPath, "http://unix/acp")
	defer httpTr.Detach()
	if err := httpTr.WriteMessage(ctx, jsontext.Value(`{"jsonrpc":"2.0","method":"initialize","id":1}`)); err != nil {
		t.Fatal(err)
	}
	if httpTr.ConnectionID() != "unix-conn" {
		t.Fatal("did not reach Unix HTTP endpoint")
	}
}

func TestACPTerminalLostAcrossRestart(t *testing.T) {
	b := &Bridge{}
	c := &acpV1ClientTerm{acpV1Client: &acpV1Client{bridge: b}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, output := c.TerminalOutput(ctx, &acp1.TerminalOutputRequest{TerminalID: "term-1"})
	_, wait := c.WaitForTerminalExit(ctx, &acp1.WaitForTerminalExitRequest{TerminalID: "term-1"})
	_, kill := c.KillTerminal(ctx, &acp1.KillTerminalRequest{TerminalID: "term-1"})
	_, release := c.ReleaseTerminal(ctx, &acp1.ReleaseTerminalRequest{TerminalID: "term-1"})
	for name, err := range map[string]error{"output": output, "wait": wait, "kill": kill, "release": release} {
		rpc, ok := errors.AsType[*acpgo.RequestError](err)
		if !ok || rpc.Code != acpgo.ErrorCodeResourceNotFound || !strings.Contains(rpc.Message, "terminal lost across daemon restart") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestACPTerminalReleaseRetry(t *testing.T) {
	exited := make(chan struct{})
	close(exited)
	mt := &acpManagedTerminal{exited: exited, out: newACPTailBuffer(128)}
	mt.out.Write([]byte("finished"))
	b := &Bridge{terms: map[acp1.TerminalID]*acpManagedTerminal{"term-local": mt}}
	req := &acp1.ReleaseTerminalRequest{TerminalID: "term-local"}
	if _, err := b.ReleaseTerminal(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if out, _ := b.terminalSnapshot(req.TerminalID); out != "finished" {
		t.Fatalf("released output = %q", out)
	}
	if _, err := b.ReleaseTerminal(t.Context(), req); err != nil {
		t.Fatalf("release retry: %v", err)
	}
}
