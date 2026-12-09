package codexbridge

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

func testSleepCommand() []string {
	if runtime.GOOS == "windows" {
		return []string{"powershell.exe", "-NoLogo", "-NoProfile", "-Command", "Start-Sleep -Seconds 30"}
	}
	return []string{"sh", "-c", "sleep 30"}
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	waitForWithin(t, 5*time.Second, desc, cond)
}

func waitForWithin(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func newTestManager() *Manager {
	return NewManager(ManagerConfig{
		Runtime: func() bridgehost.RuntimeConfig {
			return bridgehost.RuntimeConfig{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		},
	})
}

type mockCodexWSServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	writeMu sync.Mutex
	conn    *websocket.Conn
	ready   chan struct{}
	handler func(id json.RawMessage, method string, params json.RawMessage, reply func(any))
}

func startMockCodexWSServer(t *testing.T, handler func(id json.RawMessage, method string, params json.RawMessage, reply func(any))) *mockCodexWSServer {
	t.Helper()
	m := &mockCodexWSServer{
		ready:   make(chan struct{}),
		handler: handler,
	}
	upgrader := websocket.Upgrader{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		m.mu.Lock()
		m.conn = conn
		close(m.ready)
		m.ready = make(chan struct{})
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			if m.conn == conn {
				m.conn = nil
			}
			m.mu.Unlock()
			_ = conn.Close()
		}()
		reply := func(v any) {
			m.writeMu.Lock()
			defer m.writeMu.Unlock()
			_ = conn.WriteJSON(v)
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if m.handler != nil {
				m.handler(req.ID, req.Method, req.Params, reply)
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockCodexWSServer) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

func (m *mockCodexWSServer) activeConn(t *testing.T) *websocket.Conn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		conn := m.conn
		ready := m.ready
		m.mu.Unlock()
		if conn != nil {
			return conn
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("mock server has no active connection")
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ready:
			timer.Stop()
		case <-timer.C:
			t.Fatal("mock server has no active connection")
		case <-t.Context().Done():
			timer.Stop()
			t.Fatalf("mock server has no active connection: %v", t.Context().Err())
		}
	}
}

func (m *mockCodexWSServer) sendNotificationAt(t *testing.T, method string, params any, emittedAtMs int64) {
	t.Helper()
	conn := m.activeConn(t)
	msg := map[string]any{"method": method, "params": params}
	if emittedAtMs > 0 {
		msg["emittedAtMs"] = emittedAtMs
	}
	m.writeMu.Lock()
	err := conn.WriteJSON(msg)
	m.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

func (m *mockCodexWSServer) sendNotification(t *testing.T, method string, params any) {
	t.Helper()
	m.sendNotificationAt(t, method, params, 0)
}

type blockingLiveSink struct {
	release chan struct{}
}

func (s *blockingLiveSink) TakeLive(bridgehost.LivePost) bool { return false }
func (s *blockingLiveSink) NotifyLiveChanged(string)          {}
func (s *blockingLiveSink) SetSuggestion(string, string)      {}
func (s *blockingLiveSink) ClearSuggestion(string)            {}
func (s *blockingLiveSink) ClearLive(string) {
	if s.release != nil {
		<-s.release
	}
}
