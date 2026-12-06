//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestCodexBridgeTaskEpochInterleavingAndFallback verifies:
//  1. A delayed thread/backgroundTerminals/list response from an earlier bridge
//     epoch cannot overwrite a newer bridge or log fallback tasks after close.
//  2. Marking bgUnsupported releases task authority back to log immediately so
//     ReportTasks succeeds.
//  3. Legitimate ReportBridgeTasks immediately wakes Session.Changed().
func TestCodexBridgeTaskEpochInterleavingAndFallback(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-task-epoch"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.StartHeadless(session.Spec{
		ID:       "codex-bg-epoch",
		NodeID:   cfg.NodeID,
		Agent:    "codex",
		Project:  dir,
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	s.SetConversation("th-1", "")
	d.sessions.add(s)

	// 1. Paused RPC on bridge 1 while bridge 1 is closed and authority returns to log.
	rpcStarted := make(chan struct{}, 1)
	releaseRPC := make(chan struct{})
	srv1 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			select {
			case rpcStarted <- struct{}{}:
			default:
			}
			<-releaseRPC
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"data": []map[string]any{
						{"processId": "stale-pid", "command": "sleep 999"},
					},
				},
			})
		}
	})
	c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS 1: %v", err)
	}
	defer c1.Close()

	b1 := newCodexBridge(t.Context(), s.ID(), c1, nil, nil, nil)
	b1.setThread("th-1", true)
	d.attachCodexBridge(s, b1)

	select {
	case <-rpcStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("bridge 1 did not issue thread/backgroundTerminals/list")
	}

	// While RPC is paused, close bridge 1 -> releases authority back to log.
	b1.Close()

	// Log reports a task; must be accepted now that bridge 1 released authority.
	s.ReportTasks("th-1", []*protocol.BackgroundTask{{
		Id:      "log-task-1",
		Command: "make test",
		Running: true,
		Started: time.Now().Unix() + 10,
	}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-task-1" {
		t.Fatalf("log task after bridge close = %+v, want [log-task-1]", got)
	}

	// Unblock the delayed bridge 1 RPC; stale bridge snapshot must NOT overwrite log task.
	close(releaseRPC)
	time.Sleep(100 * time.Millisecond)
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-task-1" {
		t.Fatalf("delayed bridge 1 snapshot overwrote log task: %+v", got)
	}

	// 2. Attach bridge 2 with method-not-found -> releases authority back to log immediately.
	srv2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"error": map[string]any{
					"code":    -32601,
					"message": "Method not found",
				},
			})
		}
	})
	c2, err := appserver.DialAppServerWS(t.Context(), srv2.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS 2: %v", err)
	}
	defer c2.Close()

	b2 := newCodexBridge(t.Context(), s.ID(), c2, nil, nil, nil)
	b2.setThread("th-1", true)
	d.attachCodexBridge(s, b2)
	defer b2.Close()

	waitFor(t, "bridge 2 bgUnsupported releases authority to log", func() bool {
		b2.mu.Lock()
		unsupported := b2.bgUnsupported && b2.taskEpoch == 0
		b2.mu.Unlock()
		return unsupported
	})

	s.ReportTasks("th-1", []*protocol.BackgroundTask{{
		Id:      "log-task-after-unsupported",
		Command: "go test ./...",
		Running: true,
		Started: time.Now().Unix() + 10,
	}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-task-after-unsupported" {
		t.Fatalf("tasks after bgUnsupported release = %+v, want [log-task-after-unsupported]", got)
	}

	// 3. Attach bridge 3 that succeeds -> immediately wakes Session.Changed().
	srv3 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"data": []map[string]any{
						{"processId": "live-bg-3", "itemId": "item-3", "command": "pnpm dev"},
					},
				},
			})
		}
	})
	c3, err := appserver.DialAppServerWS(t.Context(), srv3.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS 3: %v", err)
	}
	defer c3.Close()

	changed := s.Changed()
	b3 := newCodexBridge(context.Background(), s.ID(), c3, nil, nil, nil)
	b3.setThread("th-1", true)
	d.attachCodexBridge(s, b3)
	defer b3.Close()

	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("Session.Changed() did not wake when bridge 3 bound/reported tasks")
	}
	waitFor(t, "bridge 3 live task committed", func() bool {
		tasks := s.Info().GetTasks()
		return len(tasks) == 1 && tasks[0].GetId() == "live-bg-3"
	})
}
