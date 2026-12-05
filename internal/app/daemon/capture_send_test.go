package daemon

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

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
