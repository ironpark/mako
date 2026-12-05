package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestHandleCaptureSessionAndSendNamedKeys(t *testing.T) {
	d := New(&config.Config{NodeID: "cap-node", Name: "cap-box"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s, err := session.Start(session.Spec{
		ID:      "term-rpc-1",
		NodeID:  "cap-node",
		Agent:   "shell",
		Project: t.TempDir(),
		Command: []string{"sh", "-c", "printf 'READY\\n'; IFS= read -r line; printf 'GOT:%s\\n' \"$line\"; sleep 5"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("session.Start: %v", err)
	}
	d.sessions.add(s)
	t.Cleanup(func() {
		_ = s.Close()
		d.sessions.remove("term-rpc-1")
	})

	capture := func(req *protocol.CaptureSession) (*protocol.CapturedScreen, error) {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleCaptureSession(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeCaptureSession, req)
		env, err := st.Recv()
		if err != nil {
			return nil, err
		}
		if herr := <-done; herr != nil {
			return nil, herr
		}
		return transport.Reply[*protocol.CapturedScreen](env)
	}

	send := func(req *protocol.Send) (*protocol.SessionInfo, error) {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleSend(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeSend, req)
		env, err := st.Recv()
		if err != nil {
			return nil, err
		}
		if herr := <-done; herr != nil {
			return nil, herr
		}
		return transport.Reply[*protocol.SessionInfo](env)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		capRes, err := capture(&protocol.CaptureSession{
			SessionId: "term-rpc-1",
			Format:    protocol.CaptureFormatText,
		})
		if err == nil && strings.Contains(capRes.GetText(), "READY") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Send raw text plus named Enter key over TypeSend.
	if _, err := send(&protocol.Send{
		SessionId: "term-rpc-1",
		Text:      "hello-rpc",
		KeyNames:  []string{"Enter"},
		Raw:       true,
	}); err != nil {
		t.Fatalf("TypeSend raw+key_names: %v", err)
	}

	var gotText string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		capRes, err := capture(&protocol.CaptureSession{
			SessionId: "term-rpc-1",
			Format:    protocol.CaptureFormatText,
		})
		if err == nil && strings.Contains(capRes.GetText(), "GOT:hello-rpc") {
			gotText = capRes.GetText()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(gotText, "GOT:hello-rpc") {
		t.Fatalf("captured screen missing GOT:hello-rpc; got:\n%s", gotText)
	}

	// Verify invalid key name returns an error instead of silently succeeding.
	if _, err := send(&protocol.Send{
		SessionId: "term-rpc-1",
		KeyNames:  []string{"BogusKeyName"},
		Raw:       true,
	}); err == nil {
		t.Fatal("expected error for unknown key name")
	}

	// Verify unknown session returns an error on CaptureSession.
	if _, err := capture(&protocol.CaptureSession{
		SessionId: "no-such-session",
		Format:    protocol.CaptureFormatText,
	}); err == nil {
		t.Fatal("expected error for unknown session on CaptureSession")
	}
}

func TestHandleWaitSession(t *testing.T) {
	d := New(&config.Config{NodeID: "wait-node", Name: "wait-box"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.saved = map[string]savedSession{}

	callWait := func(req *protocol.WaitSession) (*protocol.Exited, error) {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleWaitSession(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeWaitSession, req)
		env, err := st.Recv()
		if err != nil {
			return nil, err
		}
		if herr := <-done; herr != nil {
			return nil, herr
		}
		return transport.Reply[*protocol.Exited](env)
	}

	t.Run("live session exits while waiting", func(t *testing.T) {
		s, err := session.Start(session.Spec{
			ID:      "wait-live",
			NodeID:  "wait-node",
			Agent:   "shell",
			Project: t.TempDir(),
			Command: []string{"sh", "-c", "sleep 0.1; exit 7"},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("session.Start: %v", err)
		}
		d.sessions.add(s)
		t.Cleanup(func() {
			_ = s.Close()
			d.sessions.remove("wait-live")
		})

		ex, err := callWait(&protocol.WaitSession{SessionId: "wait-live"})
		if err != nil {
			t.Fatalf("handleWaitSession: %v", err)
		}
		if ex.GetSessionId() != "wait-live" || ex.GetExitCode() != 7 {
			t.Fatalf("got %+v, want wait-live exit 7", ex)
		}
	})

	t.Run("already exited live session returns immediately", func(t *testing.T) {
		s, err := session.StartHeadless(session.Spec{ID: "wait-done", NodeID: "wait-node", Agent: "claude"})
		if err != nil {
			t.Fatalf("StartHeadless: %v", err)
		}
		s.ExitHeadless(3)
		d.sessions.add(s)
		t.Cleanup(func() { d.sessions.remove("wait-done") })

		ex, err := callWait(&protocol.WaitSession{SessionId: "wait-done"})
		if err != nil {
			t.Fatalf("handleWaitSession: %v", err)
		}
		if ex.GetSessionId() != "wait-done" || ex.GetExitCode() != 3 {
			t.Fatalf("got %+v, want wait-done exit 3", ex)
		}
	})

	t.Run("saved exited session returns immediately", func(t *testing.T) {
		code := int64(9)
		d.sessionMu.Lock()
		d.saved["saved-exited"] = savedSession{
			Info: &protocol.SessionInfo{
				Id:       "saved-exited",
				NodeId:   "wait-node",
				State:    protocol.StateExited,
				ExitCode: &code,
			},
		}
		d.sessionMu.Unlock()

		ex, err := callWait(&protocol.WaitSession{SessionId: "saved-exited"})
		if err != nil {
			t.Fatalf("handleWaitSession: %v", err)
		}
		if ex.GetSessionId() != "saved-exited" || ex.GetExitCode() != 9 {
			t.Fatalf("got %+v, want saved-exited exit 9", ex)
		}
	})

	t.Run("saved stopped session without exit status returns error", func(t *testing.T) {
		d.sessionMu.Lock()
		d.saved["saved-stopped"] = savedSession{
			Info: &protocol.SessionInfo{
				Id:     "saved-stopped",
				NodeId: "wait-node",
				State:  protocol.StateStopped,
			},
		}
		d.sessionMu.Unlock()

		_, err := callWait(&protocol.WaitSession{SessionId: "saved-stopped"})
		if err == nil || !strings.Contains(err.Error(), "stopped") || !strings.Contains(err.Error(), "no exit status") {
			t.Fatalf("expected stopped no exit status error, got %v", err)
		}
	})

	t.Run("unknown session returns error", func(t *testing.T) {
		_, err := callWait(&protocol.WaitSession{SessionId: "missing-wait"})
		if err == nil || !strings.Contains(err.Error(), "unknown session") {
			t.Fatalf("expected unknown session error, got %v", err)
		}
	})

	t.Run("client hangup unblocks handler promptly", func(t *testing.T) {
		s, err := session.StartHeadless(session.Spec{ID: "wait-hangup", NodeID: "wait-node", Agent: "claude"})
		if err != nil {
			t.Fatalf("StartHeadless: %v", err)
		}
		d.sessions.add(s)
		t.Cleanup(func() {
			s.ExitHeadless(0)
			d.sessions.remove("wait-hangup")
		})

		a, b := net.Pipe()
		clientStream := transport.NewStream(a)
		serverStream := transport.NewStream(b)
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })

		done := make(chan error, 1)
		go func() {
			env, err := serverStream.Recv()
			if err != nil {
				done <- err
				return
			}
			done <- d.handleWaitSession(context.Background(), serverStream, env)
		}()

		if err := clientStream.Send(protocol.TypeWaitSession, "w1", &protocol.WaitSession{SessionId: "wait-hangup"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(40 * time.Millisecond)
		_ = clientStream.Hangup()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("handleWaitSession did not unblock after client hangup")
		}
	})
}

func TestHandleSendHeadlessACPSemantics(t *testing.T) {
	d := New(&config.Config{NodeID: "acp-node", Name: "acp-box"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s, err := session.StartHeadless(session.Spec{ID: "acp-1", NodeID: "acp-node", Agent: "claude"})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	d.sessions.add(s)
	t.Cleanup(func() {
		s.ExitHeadless(0)
		d.sessions.remove("acp-1")
	})

	b := &acpBridge{
		d:            d,
		sessionID:    s.ID(),
		protoVersion: "v1",
		ctx:          context.Background(),
		v1Queue:      make(chan acpQueuedPrompt, 8),
		sess:         s,
	}
	d.acpMu.Lock()
	d.acpBridges = map[string]*acpBridge{s.ID(): b}
	d.acpMu.Unlock()

	send := func(req *protocol.Send) error {
		req.SessionId = s.ID()
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleSend(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeSend, req)
		_, _ = st.Recv()
		return <-done
	}

	cancelCount := func() uint64 {
		b.turnMu.Lock()
		defer b.turnMu.Unlock()
		return b.cancelGen
	}

	// 1. Raw with non-empty text MUST fail and MUST NOT enqueue sendUserPrompt.
	for _, req := range []*protocol.Send{
		{Text: "do not run", Raw: true},
		{Text: "do not run", KeyNames: []string{"Enter"}, Raw: true},
	} {
		if err := send(req); err == nil || !strings.Contains(err.Error(), "raw terminal input is not supported") {
			t.Fatalf("raw+text send(%+v): err=%v, want raw unsupported error", req, err)
		}
		if len(b.v1Queue) != 0 {
			t.Fatalf("raw+text send(%+v) unexpectedly called sendUserPrompt!", req)
		}
	}

	// 2. Non-raw prompt delivery: plain text, legacy Enter bytes, named Enter/Return.
	for _, tc := range []struct {
		name string
		req  *protocol.Send
	}{
		{"plain text", &protocol.Send{Text: "prompt-plain"}},
		{"legacy CR", &protocol.Send{Text: "prompt-cr", Keys: []byte("\r")}},
		{"named Enter", &protocol.Send{Text: "prompt-enter", KeyNames: []string{"Enter"}}},
		{"named Return", &protocol.Send{Text: "prompt-return", KeyNames: []string{"Return"}}},
	} {
		if err := send(tc.req); err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		select {
		case got := <-b.v1Queue:
			if got.text != tc.req.Text {
				t.Fatalf("%s: queued %q, want %q", tc.name, got.text, tc.req.Text)
			}
		default:
			t.Fatalf("%s: prompt was not enqueued", tc.name)
		}
	}

	// 3. Bare interrupts: Escape, esc, Ctrl+C, C-c, ^C, raw ESC bytes, raw Ctrl+C bytes.
	for _, tc := range []struct {
		name string
		req  *protocol.Send
	}{
		{"named Escape", &protocol.Send{KeyNames: []string{"Escape"}, Raw: true}},
		{"named esc", &protocol.Send{KeyNames: []string{"esc"}}},
		{"named Ctrl+C", &protocol.Send{KeyNames: []string{"Ctrl+C"}, Raw: true}},
		{"named C-c", &protocol.Send{KeyNames: []string{"C-c"}, Raw: true}},
		{"named ^C", &protocol.Send{KeyNames: []string{"^C"}, Raw: true}},
		{"raw ESC bytes", &protocol.Send{Keys: []byte("\x1b"), Raw: true}},
		{"raw ETX bytes", &protocol.Send{Keys: []byte("\x03"), Raw: true}},
	} {
		before := cancelCount()
		if err := send(tc.req); err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if after := cancelCount(); after != before+1 {
			t.Fatalf("%s: cancelGen = %d, want %d", tc.name, after, before+1)
		}
	}

	// 4. Unsupported keys and raw bytes must fail cleanly without prompting or cancelling.
	for _, tc := range []struct {
		name    string
		req     *protocol.Send
		wantSub string
	}{
		{"Up key", &protocol.Send{KeyNames: []string{"Up"}, Raw: true}, `key "Up" is not supported for headless ACP sessions`},
		{"Shift+Enter with text", &protocol.Send{Text: "hi", KeyNames: []string{"Shift+Enter"}}, `key "Shift+Enter" is not supported for headless ACP sessions`},
		{"Ctrl+Shift+C", &protocol.Send{KeyNames: []string{"Ctrl+Shift+C"}, Raw: true}, `key "Ctrl+Shift+C" is not supported for headless ACP sessions`},
		{"bare Enter", &protocol.Send{KeyNames: []string{"Enter"}, Raw: true}, `key "Enter" is not supported for headless ACP sessions`},
		{"Enter plus Up", &protocol.Send{Text: "hi", KeyNames: []string{"Enter", "Up"}}, `key "Up" is not supported for headless ACP sessions`},
		{"invalid key token", &protocol.Send{KeyNames: []string{"NotARealKey"}, Raw: true}, "NotARealKey"},
		{"raw non-interrupt keys", &protocol.Send{Keys: []byte("abc"), Raw: true}, "raw terminal input is not supported for headless ACP sessions"},
		{"empty raw", &protocol.Send{Raw: true}, "raw terminal input is not supported for headless ACP sessions"},
	} {
		before := cancelCount()
		err := send(tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("%s: err=%v, want substring %q", tc.name, err, tc.wantSub)
		}
		if len(b.v1Queue) != 0 {
			t.Fatalf("%s: unexpectedly enqueued prompt", tc.name)
		}
		if cancelCount() != before {
			t.Fatalf("%s: unexpectedly called cancelTurn", tc.name)
		}
	}
}

func TestHandleSendHeadlessOMPRPCSemantics(t *testing.T) {
	d := New(&config.Config{NodeID: "omp-node", Name: "omp-box"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s, err := session.StartHeadless(session.Spec{
		ID:            "omp-1",
		NodeID:        "omp-node",
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	d.sessions.add(s)
	t.Cleanup(func() {
		s.ExitHeadless(0)
		d.sessions.remove("omp-1")
	})

	var (
		mu       sync.Mutex
		prompts  []string
		aborts   int
		abortErr error
	)
	b := &ompRPCBridge{
		d:       d,
		session: s,
		commands: omprpc.Commands{Transport: ompQueueTransportFunc(func(_ context.Context, command string, params any, _ time.Duration) (json.RawMessage, error) {
			mu.Lock()
			defer mu.Unlock()
			switch command {
			case "prompt":
				req, ok := params.(omprpc.PromptCommand)
				if !ok {
					t.Fatalf("prompt params = %T, want omprpc.PromptCommand", params)
				}
				prompts = append(prompts, req.Message)
				return json.RawMessage(`{}`), nil
			case "abort":
				aborts++
				return nil, abortErr
			default:
				t.Fatalf("unexpected OMP RPC command %q", command)
				return nil, nil
			}
		})},
	}
	d.sessionMu.Lock()
	d.saved = map[string]savedSession{
		s.ID(): {OMPTranscriptExpected: true},
	}
	d.ompRPCBridges = map[string]*ompRPCBridge{s.ID(): b}
	d.sessionMu.Unlock()

	send := func(req *protocol.Send) error {
		req.SessionId = s.ID()
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleSend(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeSend, req)
		_, _ = st.Recv()
		return <-done
	}

	popPrompt := func() (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(prompts) == 0 {
			return "", false
		}
		got := prompts[0]
		prompts = prompts[1:]
		return got, true
	}
	abortCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return aborts
	}

	// 1. Raw with non-empty text MUST fail with OMP RPC error and MUST NOT submit.
	for _, req := range []*protocol.Send{
		{Text: "do not run", Raw: true},
		{Text: "do not run", KeyNames: []string{"Enter"}, Raw: true},
	} {
		err := send(req)
		if err == nil || !strings.Contains(err.Error(), "raw terminal input is not supported for headless OMP RPC sessions") {
			t.Fatalf("raw+text send(%+v): err=%v, want OMP RPC raw unsupported error", req, err)
		}
		if got, ok := popPrompt(); ok {
			t.Fatalf("raw+text send(%+v) unexpectedly submitted %q", req, got)
		}
	}

	// 2. Non-raw prompt delivery: plain text, legacy Enter bytes, named Enter/Return,
	// and direct sendToSession. Also verify auth error is cleared on submit.
	authSeq := time.Now().Add(time.Minute).UnixNano()
	for _, tc := range []struct {
		name string
		req  *protocol.Send
	}{
		{"plain text", &protocol.Send{Text: "omp-plain"}},
		{"legacy CR", &protocol.Send{Text: "omp-cr", Keys: []byte("\r")}},
		{"legacy LF", &protocol.Send{Text: "omp-lf", Keys: []byte("\n")}},
		{"kitty Enter", &protocol.Send{Text: "omp-kitty", Keys: []byte("\x1b[13u")}},
		{"named Enter", &protocol.Send{Text: "omp-enter", KeyNames: []string{"Enter"}}},
		{"named Return", &protocol.Send{Text: "omp-return", KeyNames: []string{"Return"}}},
	} {
		authSeq += 10
		if !s.ReportAuthError(&protocol.AuthError{Kind: "oauth_expired", Summary: "expired"}, authSeq) {
			t.Fatalf("%s: ReportAuthError returned false", tc.name)
		}
		if err := send(tc.req); err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		got, ok := popPrompt()
		if !ok || got != tc.req.Text {
			t.Fatalf("%s: submitted (%q, %v), want %q", tc.name, got, ok, tc.req.Text)
		}
		if s.Info().GetAuthError() != nil {
			t.Fatalf("%s: auth error was not cleared on submit", tc.name)
		}
	}
	if err := d.sendToSession(context.Background(), s, "omp-direct", []byte("\r")); err != nil {
		t.Fatalf("sendToSession: unexpected err: %v", err)
	}
	if got, ok := popPrompt(); !ok || got != "omp-direct" {
		t.Fatalf("sendToSession: submitted (%q, %v), want %q", got, ok, "omp-direct")
	}

	// 3. Bare interrupts: Escape / Ctrl+C bytes and named keys (raw and non-raw).
	for _, tc := range []struct {
		name string
		req  *protocol.Send
	}{
		{"named Escape", &protocol.Send{KeyNames: []string{"Escape"}, Raw: true}},
		{"named esc", &protocol.Send{KeyNames: []string{"esc"}}},
		{"named Ctrl+C", &protocol.Send{KeyNames: []string{"Ctrl+C"}, Raw: true}},
		{"named C-c", &protocol.Send{KeyNames: []string{"C-c"}}},
		{"named ^C", &protocol.Send{KeyNames: []string{"^C"}, Raw: true}},
		{"raw ESC bytes", &protocol.Send{Keys: []byte("\x1b"), Raw: true}},
		{"non-raw ESC bytes", &protocol.Send{Keys: []byte("\x1b")}},
		{"kitty ESC bytes", &protocol.Send{Keys: []byte("\x1b[27u")}},
		{"raw ETX bytes", &protocol.Send{Keys: []byte("\x03"), Raw: true}},
		{"non-raw ETX bytes", &protocol.Send{Keys: []byte("\x03")}},
	} {
		before := abortCount()
		if err := send(tc.req); err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if after := abortCount(); after != before+1 {
			t.Fatalf("%s: aborts = %d, want %d", tc.name, after, before+1)
		}
	}

	// 4. Abort errors from OMP RPC must propagate to the caller.
	mu.Lock()
	abortErr = errors.New("abort failed")
	mu.Unlock()
	if err := send(&protocol.Send{KeyNames: []string{"Escape"}, Raw: true}); err == nil || !strings.Contains(err.Error(), "abort failed") {
		t.Fatalf("abort error propagation (named Escape): got %v", err)
	}
	if err := send(&protocol.Send{Keys: []byte("\x03")}); err == nil || !strings.Contains(err.Error(), "abort failed") {
		t.Fatalf("abort error propagation (Ctrl+C bytes): got %v", err)
	}
	mu.Lock()
	abortErr = nil
	mu.Unlock()

	// 5. Unsupported keys and raw bytes must fail with OMP RPC error without prompting or aborting.
	for _, tc := range []struct {
		name    string
		req     *protocol.Send
		wantSub string
	}{
		{"Up key", &protocol.Send{KeyNames: []string{"Up"}, Raw: true}, `key "Up" is not supported for headless OMP RPC sessions`},
		{"Shift+Enter with text", &protocol.Send{Text: "hi", KeyNames: []string{"Shift+Enter"}}, `key "Shift+Enter" is not supported for headless OMP RPC sessions`},
		{"Ctrl+Shift+C", &protocol.Send{KeyNames: []string{"Ctrl+Shift+C"}, Raw: true}, `key "Ctrl+Shift+C" is not supported for headless OMP RPC sessions`},
		{"bare Enter", &protocol.Send{KeyNames: []string{"Enter"}, Raw: true}, `key "Enter" is not supported for headless OMP RPC sessions`},
		{"Enter plus Up", &protocol.Send{Text: "hi", KeyNames: []string{"Enter", "Up"}}, `key "Up" is not supported for headless OMP RPC sessions`},
		{"invalid key token", &protocol.Send{KeyNames: []string{"NotARealKey"}, Raw: true}, "NotARealKey"},
		{"non-interrupt bytes", &protocol.Send{Keys: []byte("abc")}, "raw terminal input is not supported for headless OMP RPC sessions"},
		{"raw non-interrupt bytes", &protocol.Send{Keys: []byte("abc"), Raw: true}, "raw terminal input is not supported for headless OMP RPC sessions"},
		{"text with unsupported bytes", &protocol.Send{Text: "hi", Keys: []byte("x")}, "raw terminal input is not supported for headless OMP RPC sessions"},
		{"empty raw", &protocol.Send{Raw: true}, "raw terminal input is not supported for headless OMP RPC sessions"},
	} {
		before := abortCount()
		err := send(tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("%s: err=%v, want substring %q", tc.name, err, tc.wantSub)
		}
		if got, ok := popPrompt(); ok {
			t.Fatalf("%s: unexpectedly submitted prompt %q", tc.name, got)
		}
		if abortCount() != before {
			t.Fatalf("%s: unexpectedly called abort", tc.name)
		}
	}

	// 6. Disconnected OMP RPC bridge must return an error on both sendRequestToSession and sendToSession.
	d.removeOMPRPCBridge(s.ID(), b)
	for _, tc := range []struct {
		name string
		req  *protocol.Send
	}{
		{"plain text", &protocol.Send{Text: "hello"}},
		{"named key", &protocol.Send{KeyNames: []string{"Escape"}, Raw: true}},
		{"raw text", &protocol.Send{Text: "hello", Raw: true}},
	} {
		err := send(tc.req)
		if err == nil || !strings.Contains(err.Error(), `OMP RPC session "omp-1" is not connected`) {
			t.Fatalf("disconnected %s: err=%v, want not connected error", tc.name, err)
		}
	}
	if err := d.sendToSession(context.Background(), s, "hello", []byte("\r")); err == nil || !strings.Contains(err.Error(), `OMP RPC session "omp-1" is not connected`) {
		t.Fatalf("disconnected sendToSession: err=%v, want not connected error", err)
	}
}

func TestStoppedSessionErrorsInSendAndCapture(t *testing.T) {
	d := New(&config.Config{NodeID: "stop-node", Name: "stop-box"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.saved = map[string]savedSession{
		"stopped-1": {
			Info: &protocol.SessionInfo{
				Id:     "stopped-1",
				NodeId: "stop-node",
				State:  protocol.StateStopped,
			},
		},
	}

	callSend := func(sid string) error {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleSend(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeSend, &protocol.Send{SessionId: sid, Text: "hi"})
		_, _ = st.Recv()
		return <-done
	}
	callCapture := func(sid string) error {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleCaptureSession(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeCaptureSession, &protocol.CaptureSession{SessionId: sid})
		_, _ = st.Recv()
		return <-done
	}

	if err := callSend("stopped-1"); err == nil || !strings.Contains(err.Error(), `session "stopped-1" is stopped`) {
		t.Fatalf("handleSend stopped: got %v", err)
	}
	if err := callSend("missing-1"); err == nil || !strings.Contains(err.Error(), `unknown session "missing-1"`) {
		t.Fatalf("handleSend unknown: got %v", err)
	}
	if err := callCapture("stopped-1"); err == nil || !strings.Contains(err.Error(), `session "stopped-1" is stopped`) {
		t.Fatalf("handleCaptureSession stopped: got %v", err)
	}
	if err := callCapture("missing-1"); err == nil || !strings.Contains(err.Error(), `unknown session "missing-1"`) {
		t.Fatalf("handleCaptureSession unknown: got %v", err)
	}
}

func TestHandleSendPeerRevisionGate(t *testing.T) {
	d := New(&config.Config{NodeID: "local-node", Name: "local-box"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.peers.upsert(&protocol.Node{Id: "old-peer", Name: "old-box", Revision: protocol.RevisionTerminalIO - 1})
	d.peers.upsert(&protocol.Node{Id: "zero-peer", Name: "zero-box", Revision: 0})
	d.peers.upsert(&protocol.Node{Id: "new-peer", Name: "new-box", Revision: protocol.RevisionTerminalIO})

	callSend := func(req *protocol.Send) error {
		st, done := ask(t, func(srv *transport.Stream, env *protocol.Envelope) error {
			err := d.handleSend(context.Background(), srv, env)
			if err != nil {
				_ = protocol.WriteError(srv, env.GetId(), err)
			}
			return err
		}, protocol.TypeSend, req)
		_, _ = st.Recv()
		return <-done
	}

	// Old peer (< 71) must be rejected before forwarding for key_names or raw.
	for _, req := range []*protocol.Send{
		{NodeId: "old-peer", SessionId: "s1", KeyNames: []string{"Enter"}},
		{NodeId: "old-peer", SessionId: "s1", Text: "hi", Raw: true},
	} {
		err := callSend(req)
		if err == nil || !strings.Contains(err.Error(), "protocol revision") || !strings.Contains(err.Error(), "old-box") {
			t.Fatalf("expected revision gate error for %+v, got %v", req, err)
		}
	}

	// Old peer with plain Send (no key_names, raw=false), rev==0 peer, and rev>=71 peer
	// must NOT be rejected by the revision gate (they proceed to peerStream and fail on IVNP link).
	for _, req := range []*protocol.Send{
		{NodeId: "old-peer", SessionId: "s1", Text: "plain"},
		{NodeId: "zero-peer", SessionId: "s1", KeyNames: []string{"Enter"}, Raw: true},
		{NodeId: "new-peer", SessionId: "s1", KeyNames: []string{"Enter"}, Raw: true},
	} {
		err := callSend(req)
		if err == nil {
			t.Fatalf("expected peer dial error (no p2p) for %+v", req)
		}
		if strings.Contains(err.Error(), "protocol revision") {
			t.Fatalf("did not expect revision gate error for %+v, got %v", req, err)
		}
	}
}
