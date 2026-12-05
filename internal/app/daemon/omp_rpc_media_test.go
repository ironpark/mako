package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/session"
)

type closeNotifyWriter struct {
	io.WriteCloser
	once   sync.Once
	closed chan struct{}
}

func (w *closeNotifyWriter) Close() error {
	w.once.Do(func() { close(w.closed) })
	return w.WriteCloser.Close()
}

type ompMediaTestRig struct {
	bridge       *ompRPCBridge
	clientClosed chan struct{}
}

func newOMPMediaTestRig(
	t *testing.T,
	leaseTime, reapBackoff time.Duration,
	handle func(command string, clientClosed <-chan struct{}) (data json.RawMessage, errMsg string, respond bool),
) *ompMediaTestRig {
	t.Helper()

	stdoutR, stdoutW := io.Pipe()
	stdinR, stdinW := io.Pipe()
	clientClosed := make(chan struct{})
	writer := &closeNotifyWriter{WriteCloser: stdinW, closed: clientClosed}
	serverDone := make(chan struct{})

	go func() {
		defer close(serverDone)
		defer stdoutW.Close()
		if _, err := io.WriteString(stdoutW, "{\"type\":\"ready\"}\n"); err != nil {
			return
		}
		scanner := bufio.NewScanner(stdinR)
		for scanner.Scan() {
			var req struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				return
			}
			data, errMsg, respond := handle(req.Type, clientClosed)
			if !respond {
				return
			}
			resp := struct {
				Type    string          `json:"type"`
				ID      string          `json:"id"`
				Command string          `json:"command"`
				Success bool            `json:"success"`
				Data    json.RawMessage `json:"data,omitempty"`
				Error   string          `json:"error,omitempty"`
			}{
				Type:    "response",
				ID:      req.ID,
				Command: req.Type,
				Success: errMsg == "",
				Data:    data,
				Error:   errMsg,
			}
			line, err := json.Marshal(resp)
			if err != nil {
				return
			}
			if _, err := stdoutW.Write(append(line, '\n')); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	client, err := omprpc.NewClient(ctx, stdoutR, writer)
	if err != nil {
		cancel()
		_ = writer.Close()
		<-serverDone
		t.Fatalf("omprpc.NewClient: %v", err)
	}

	s, err := session.StartHeadless(session.Spec{ID: "omp-media-test"})
	if err != nil {
		cancel()
		_ = client.Close()
		<-serverDone
		t.Fatalf("session.StartHeadless: %v", err)
	}

	b := &ompRPCBridge{
		d:       New(nil, slog.New(slog.DiscardHandler)),
		session: s,
		client:  client,
		ctx:     ctx,
		cancel:  cancel,
		media: ompRPCMediaState{
			leaseTime:   leaseTime,
			reapBackoff: reapBackoff,
		},
	}
	b.commands = omprpc.Commands{Transport: b}

	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		<-serverDone
		s.ExitHeadless(0)
	})

	return &ompMediaTestRig{
		bridge:       b,
		clientClosed: clientClosed,
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestOMPMediaDictationKeepsFinalTextWithItsCapture(t *testing.T) {
	var b ompRPCBridge
	if _, err := b.media.begin("first", "dictation"); err != nil {
		t.Fatal(err)
	}
	b.ompMediaEvent(omprpc.RpcServerFrame{Value: omprpc.DictationEndEvent{CaptureID: "first", Text: "final draft"}})
	if _, err := b.media.begin("next", "dictation"); err != nil {
		t.Fatal(err)
	}
	b.ompMediaEvent(omprpc.RpcServerFrame{Value: omprpc.DictationTranscriptEvent{CaptureID: "first", Text: "stale preview"}})
	if next := b.media.status("next", "dictation", false); next.Phase != "starting" || next.Text != "" {
		t.Errorf("old capture changed the active one: %+v", next)
	}
	if first := b.media.status("first", "dictation", false); first.Phase != "ended" || first.Text != "final draft" {
		t.Errorf("terminal dictation result lost when the next capture began: %+v", first)
	}
}

func TestOMPMediaLeaseExpiryRetriesAndSucceedsWithoutClosingClient(t *testing.T) {
	t.Run("first retry succeeds", func(t *testing.T) {
		var stopCalls atomic.Int32
		rig := newOMPMediaTestRig(t, 20*time.Millisecond, 5*time.Millisecond, func(command string, _ <-chan struct{}) (json.RawMessage, string, bool) {
			switch command {
			case "dictation_start":
				return json.RawMessage(`{}`), "", true
			case "dictation_stop":
				stopCalls.Add(1)
				return json.RawMessage(`{"text":"clean stop"}`), "", true
			default:
				return json.RawMessage(`{}`), "", true
			}
		})

		if _, err := rig.bridge.ompMediaStart(t.Context(), "cap-1", "dictation"); err != nil {
			t.Fatalf("ompMediaStart: %v", err)
		}
		rig.bridge.media.mu.Lock()
		c := rig.bridge.media.active
		rig.bridge.media.mu.Unlock()

		waitClosed(t, c.ended, "capture to end on first reap attempt")
		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("dictation_stop attempts = %d, want 1", got)
		}
		if st := rig.bridge.media.status("cap-1", "dictation", false); st.Phase != "ended" || st.Text != "clean stop" {
			t.Fatalf("unexpected capture status: %+v", st)
		}
		select {
		case <-rig.clientClosed:
			t.Fatal("client was closed despite successful stop")
		default:
		}
		if notice := rig.bridge.session.Info().GetNotice(); notice != nil {
			t.Fatalf("unexpected notice posted on clean stop: %+v", notice)
		}
		if _, err := rig.bridge.Call(t.Context(), "get_state", nil, time.Second); err != nil {
			t.Fatalf("client should remain usable after clean stop: %v", err)
		}
	})

	t.Run("second retry succeeds after first failure", func(t *testing.T) {
		var stopCalls atomic.Int32
		rig := newOMPMediaTestRig(t, 20*time.Millisecond, 5*time.Millisecond, func(command string, _ <-chan struct{}) (json.RawMessage, string, bool) {
			switch command {
			case "dictation_start":
				return json.RawMessage(`{}`), "", true
			case "dictation_stop":
				if stopCalls.Add(1) == 1 {
					return nil, "transient device error", true
				}
				return json.RawMessage(`{"text":"stopped on retry"}`), "", true
			default:
				return json.RawMessage(`{}`), "", true
			}
		})

		if _, err := rig.bridge.ompMediaStart(t.Context(), "cap-2", "dictation"); err != nil {
			t.Fatalf("ompMediaStart: %v", err)
		}
		rig.bridge.media.mu.Lock()
		c := rig.bridge.media.active
		rig.bridge.media.mu.Unlock()

		waitClosed(t, c.ended, "capture to end on second reap attempt")
		if got := stopCalls.Load(); got != 2 {
			t.Fatalf("dictation_stop attempts = %d, want 2", got)
		}
		if st := rig.bridge.media.status("cap-2", "dictation", false); st.Phase != "ended" || st.Text != "stopped on retry" {
			t.Fatalf("unexpected capture status: %+v", st)
		}
		select {
		case <-rig.clientClosed:
			t.Fatal("client was closed despite successful second retry")
		default:
		}
		if notice := rig.bridge.session.Info().GetNotice(); notice != nil {
			t.Fatalf("unexpected notice posted on recovered stop: %+v", notice)
		}
		if _, err := rig.bridge.Call(t.Context(), "get_state", nil, time.Second); err != nil {
			t.Fatalf("client should remain usable after recovered stop: %v", err)
		}
	})

	t.Run("terminal event during backoff ends capture without closing client", func(t *testing.T) {
		var stopCalls atomic.Int32
		firstFailed := make(chan struct{})
		// Long backoff proves <-c.ended wakes up the backoff select immediately.
		rig := newOMPMediaTestRig(t, 20*time.Millisecond, 5*time.Second, func(command string, _ <-chan struct{}) (json.RawMessage, string, bool) {
			switch command {
			case "live_stop":
				if stopCalls.Add(1) == 1 {
					close(firstFailed)
				}
				return nil, "still shutting down", true
			default:
				return json.RawMessage(`{}`), "", true
			}
		})

		c, err := rig.bridge.media.begin("live-1", "live")
		if err != nil {
			t.Fatalf("media.begin: %v", err)
		}
		c.signalIssued()
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			rig.bridge.ompMediaWatchLease(c)
		}()

		waitClosed(t, firstFailed, "first live_stop failure")
		rig.bridge.ompMediaEvent(omprpc.RpcServerFrame{Value: omprpc.LiveEndEvent{}})
		waitClosed(t, watchDone, "lease watcher to exit after LiveEndEvent")

		if got := stopCalls.Load(); got != 1 {
			t.Fatalf("live_stop attempts = %d, want 1", got)
		}
		select {
		case <-rig.clientClosed:
			t.Fatal("client was closed even though LiveEndEvent ended capture")
		default:
		}
		if notice := rig.bridge.session.Info().GetNotice(); notice != nil {
			t.Fatalf("unexpected notice posted when capture ended via event: %+v", notice)
		}
		if _, err := rig.bridge.Call(t.Context(), "get_state", nil, time.Second); err != nil {
			t.Fatalf("client should remain usable after LiveEndEvent: %v", err)
		}
	})
}

func TestOMPMediaLeaseExpiryForceReapsAndClosesClientAfterExhaustedRetries(t *testing.T) {
	for _, kind := range []string{"dictation", "live"} {
		t.Run(kind, func(t *testing.T) {
			var stopCalls atomic.Int32
			startCmd, stopCmd := kind+"_start", kind+"_stop"
			rig := newOMPMediaTestRig(t, 20*time.Millisecond, 5*time.Millisecond, func(command string, _ <-chan struct{}) (json.RawMessage, string, bool) {
				switch command {
				case startCmd:
					return json.RawMessage(`{}`), "", true
				case stopCmd:
					stopCalls.Add(1)
					return nil, fmt.Sprintf("%s stuck", kind), true
				default:
					return json.RawMessage(`{}`), "", true
				}
			})

			if _, err := rig.bridge.ompMediaStart(t.Context(), "stuck-"+kind, kind); err != nil {
				t.Fatalf("ompMediaStart: %v", err)
			}
			rig.bridge.media.mu.Lock()
			c := rig.bridge.media.active
			rig.bridge.media.mu.Unlock()

			waitClosed(t, rig.clientClosed, "client.Close() after exhausted reap retries")
			waitClosed(t, c.ended, "c.finish() to close c.ended")

			if got := stopCalls.Load(); got != ompMediaReapAttempts {
				t.Fatalf("%s attempts = %d, want %d", stopCmd, got, ompMediaReapAttempts)
			}
			st := rig.bridge.media.status("stuck-"+kind, kind, false)
			if st.Phase != "ended" {
				t.Fatalf("capture phase = %q, want ended", st.Phase)
			}
			if !strings.Contains(st.Error, "lease expiry") || !strings.Contains(st.Error, "closed OMP RPC process") {
				t.Fatalf("capture error = %q, want lease expiry reap message", st.Error)
			}
			notice := rig.bridge.session.Info().GetNotice()
			if notice == nil {
				t.Fatal("expected session notice after forced microphone reap, got nil")
			}
			if notice.GetTitle() != "Microphone capture force-stopped" {
				t.Fatalf("notice title = %q, want %q", notice.GetTitle(), "Microphone capture force-stopped")
			}
			if !strings.Contains(notice.GetBody(), kind) || !strings.Contains(notice.GetBody(), "3 attempts") {
				t.Fatalf("notice body = %q, want mention of %q and 3 attempts", notice.GetBody(), kind)
			}
		})
	}
}

func TestOMPMediaLeaseExpiryForceReapsWhenStopStuckInFlight(t *testing.T) {
	stopInFlight := make(chan struct{})
	rig := newOMPMediaTestRig(t, time.Hour, 5*time.Millisecond, func(command string, clientClosed <-chan struct{}) (json.RawMessage, string, bool) {
		switch command {
		case "dictation_stop":
			close(stopInFlight)
			// Simulate a hung OMP process that never replies to dictation_stop until terminated.
			<-clientClosed
			return nil, "", false
		default:
			return json.RawMessage(`{}`), "", true
		}
	})

	c, err := rig.bridge.media.begin("hung-stop", "dictation")
	if err != nil {
		t.Fatalf("media.begin: %v", err)
	}
	c.signalIssued()

	stopDone := make(chan error, 1)
	go func() {
		_, err := rig.bridge.ompMediaStop(t.Context(), "hung-stop", "dictation")
		stopDone <- err
	}()
	waitClosed(t, stopInFlight, "in-flight dictation_stop")

	// Expire the lease deterministically after the in-flight stop is already stuck.
	rig.bridge.media.mu.Lock()
	c.leaseUntil = time.Now()
	rig.bridge.media.mu.Unlock()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		rig.bridge.ompMediaWatchLease(c)
	}()

	// Reap must finish the capture, record a notice, and close the client.
	waitClosed(t, watchDone, "lease watcher to complete forced reap")
	waitClosed(t, rig.clientClosed, "client.Close() to release hung microphone")
	waitClosed(t, c.ended, "c.finish() on hung stop")

	select {
	case err := <-stopDone:
		if err == nil {
			t.Fatal("expected stuck ompMediaStop to fail after client close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight ompMediaStop did not unblock after client close")
	}
	if notice := rig.bridge.session.Info().GetNotice(); notice == nil || notice.GetTitle() != "Microphone capture force-stopped" {
		t.Fatalf("notice = %+v, want Microphone capture force-stopped", notice)
	}
}
