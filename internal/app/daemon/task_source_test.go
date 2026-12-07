//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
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

// TestCodexBridgeTaskRefreshNotLostOnThreadSwitch verifies that when a thread
// switch (rotating taskEpoch and marking bgDirty) occurs while an earlier
// thread/backgroundTerminals/list RPC is paused in flight, releasing the paused
// RPC does NOT drop the new thread's refresh; the worker continues the loop
// under the new tid/taskEpoch and commits the new thread's background tasks.
func TestCodexBridgeTaskRefreshNotLostOnThreadSwitch(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-task-switch"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.StartHeadless(session.Spec{
		ID:       "codex-bg-thread-switch",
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

	th1Started := make(chan struct{}, 1)
	releaseTh1 := make(chan struct{})
	var th2Calls atomic.Int32
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method != "thread/backgroundTerminals/list" {
			return
		}
		var p struct {
			ThreadID string `json:"threadId"`
		}
		_ = json.Unmarshal(params, &p)
		switch p.ThreadID {
		case "th-1":
			select {
			case th1Started <- struct{}{}:
			default:
			}
			<-releaseTh1
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"data": []map[string]any{
						{"processId": "stale-th1-bg", "command": "sleep 60"},
					},
				},
			})
		case "th-2":
			th2Calls.Add(1)
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"data": []map[string]any{
						{"processId": "live-th2-bg", "command": "vite dev"},
					},
				},
			})
		}
	})
	c, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS: %v", err)
	}
	defer c.Close()

	b := newCodexBridge(t.Context(), s.ID(), c, nil, nil, nil)
	b.setThread("th-1", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	select {
	case <-th1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("initial thread/backgroundTerminals/list for th-1 did not start")
	}

	// Switch active thread while th-1 RPC is paused: rebind taskEpoch + bind conversation + schedule refresh.
	b.mu.Lock()
	b.tid = "th-2"
	epoch := b.epoch
	b.mu.Unlock()
	b.rebindTaskBridge(s, epoch)
	s.SetConversation("th-2", "")
	b.scheduleBackgroundRefresh(s)

	b.mu.Lock()
	inFlight := b.bgInFlight
	dirty := b.bgDirty
	b.mu.Unlock()
	if !inFlight || !dirty {
		t.Fatalf("expected coalesced refresh while th-1 RPC paused: bgInFlight=%v bgDirty=%v", inFlight, dirty)
	}

	// Unblock paused th-1 RPC: stale th-1 result must be discarded and th-2 refresh must run & commit.
	close(releaseTh1)
	waitFor(t, "th-2 background task committed after thread switch", func() bool {
		tasks := s.Info().GetTasks()
		return len(tasks) == 1 && tasks[0].GetId() == "live-th2-bg"
	})
	if th2Calls.Load() < 1 {
		t.Fatalf("th-2 list calls = %d, want >= 1", th2Calls.Load())
	}
}

// TestCodexBridgeSameEpochRefreshSerialization verifies that bgInFlight stays
// true across s.ReportBridgeTasks so a concurrent scheduleBackgroundRefresh
// firing mid-commit coalesces via bgDirty instead of spawning a second worker
// that could commit out of order on the same taskEpoch.
func TestCodexBridgeSameEpochRefreshSerialization(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-task-serial"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	commit1Entered := make(chan struct{}, 1)
	allowCommit1 := make(chan struct{})
	var commitHookOnce sync.Once
	var commitReady atomic.Bool

	s, err := session.StartHeadless(session.Spec{
		ID:      "codex-bg-serial",
		NodeID:  cfg.NodeID,
		Agent:   "codex",
		Project: dir,
		OnChange: func() {
			if commitReady.Load() {
				commitHookOnce.Do(func() {
					commit1Entered <- struct{}{}
					<-allowCommit1
				})
			}
			d.pokeStatus()
		},
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	s.SetConversation("th-serial", "")
	d.sessions.add(s)

	var listCalls atomic.Int32
	var activeRPCs atomic.Int32
	var maxConcurrentRPCs atomic.Int32
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method != "thread/backgroundTerminals/list" {
			return
		}
		cur := activeRPCs.Add(1)
		for {
			prev := maxConcurrentRPCs.Load()
			if cur <= prev || maxConcurrentRPCs.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer activeRPCs.Add(-1)

		n := listCalls.Add(1)
		procID := "snap-1"
		if n == 1 {
			commitReady.Store(true)
		} else {
			procID = "snap-2"
		}
		reply(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"data": []map[string]any{
					{"processId": procID, "command": "cmd-" + procID},
				},
			},
		})
	})
	c, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS: %v", err)
	}
	defer c.Close()

	b := newCodexBridge(t.Context(), s.ID(), c, nil, nil, nil)
	b.setThread("th-serial", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	// Wait until worker 1 is mid-commit inside s.ReportBridgeTasks for snap-1.
	select {
	case <-commit1Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("snap-1 commit did not enter OnChange")
	}

	// Trigger a second refresh while snap-1 is still committing. Because bgInFlight
	// remains true until after ReportBridgeTasks returns, this must only set bgDirty
	// and must NOT spawn a concurrent second worker/RPC.
	b.scheduleBackgroundRefresh(s)

	b.mu.Lock()
	inFlight := b.bgInFlight
	dirty := b.bgDirty
	b.mu.Unlock()
	if !inFlight || !dirty {
		close(allowCommit1)
		t.Fatalf("mid-commit scheduleBackgroundRefresh did not coalesce: bgInFlight=%v bgDirty=%v", inFlight, dirty)
	}
	if got := listCalls.Load(); got != 1 {
		close(allowCommit1)
		t.Fatalf("concurrent RPC spawned mid-commit: listCalls=%d, want 1", got)
	}

	// Release snap-1 commit; worker 1 must then loop and commit snap-2 in order.
	close(allowCommit1)
	waitFor(t, "snap-2 committed after snap-1", func() bool {
		tasks := s.Info().GetTasks()
		return len(tasks) == 1 && tasks[0].GetId() == "snap-2"
	})
	if got := maxConcurrentRPCs.Load(); got != 1 {
		t.Fatalf("max concurrent list RPCs = %d, want 1", got)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("listCalls = %d, want 2", got)
	}
}

// TestCodexBridgeRebindTaskBridgeStaleEpochGuard verifies that a delayed
// rebindTaskBridge call from an older bridge epoch (or after close) cannot
// allocate/release a taskEpoch or disturb a newer bridge generation's tasks.
func TestCodexBridgeRebindTaskBridgeStaleEpochGuard(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-task-rebind"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.StartHeadless(session.Spec{
		ID:       "codex-bg-rebind-guard",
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

	b := newCodexBridge(t.Context(), s.ID(), nil, nil, nil, nil)
	defer b.Close()

	// Bind epoch 1 and then advance bridge to epoch 2 with a fresh taskEpoch.
	b.rebindTaskBridge(s, 1)
	b.mu.Lock()
	epoch1Task := b.taskEpoch
	b.epoch = 2
	b.mu.Unlock()
	if epoch1Task == 0 {
		t.Fatal("rebindTaskBridge(epoch 1) did not allocate taskEpoch")
	}

	b.rebindTaskBridge(s, 2)
	b.mu.Lock()
	epoch2Task := b.taskEpoch
	b.mu.Unlock()
	if epoch2Task <= epoch1Task {
		t.Fatalf("epoch2Task (%d) <= epoch1Task (%d)", epoch2Task, epoch1Task)
	}

	s.ReportBridgeTasks("th-1", epoch2Task, []*protocol.BackgroundTask{{Id: "epoch2-bg", Command: "make watch", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "epoch2-bg" {
		t.Fatalf("tasks under epoch 2 = %+v, want [epoch2-bg]", got)
	}

	// Delayed rebind from stale epoch 1 must be a complete no-op on both b and s.
	b.rebindTaskBridge(s, 1)
	b.mu.Lock()
	afterStaleTaskEpoch := b.taskEpoch
	b.mu.Unlock()
	if afterStaleTaskEpoch != epoch2Task {
		t.Fatalf("stale rebindTaskBridge mutated b.taskEpoch: got %d, want %d", afterStaleTaskEpoch, epoch2Task)
	}
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "epoch2-bg" {
		t.Fatalf("stale rebindTaskBridge disturbed session tasks: %+v", got)
	}

	// Epoch 2 must still retain task authority on s.
	s.ReportBridgeTasks("th-1", epoch2Task, []*protocol.BackgroundTask{{Id: "epoch2-bg-updated", Command: "make watch", Running: true}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "epoch2-bg-updated" {
		t.Fatalf("epoch 2 lost task authority after stale rebindTaskBridge: %+v", got)
	}
}

// TestCodexBridgeAttachConcurrentBgUnsupportedStillRegistersBridge verifies that
// if b.bgUnsupported flips to true concurrently while attachCodexBridge is
// binding task authority, attachCodexBridge releases the taskEpoch without
// returning early and still registers d.codexBridges[s.ID()] = b, whereas a
// concurrent b.Close() returns early without registering a closed bridge.
func TestCodexBridgeAttachConcurrentBgUnsupportedStillRegistersBridge(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-attach-unsup"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	var b *codexBridge
	var flipUnsupportedOnce sync.Once
	var armFlip atomic.Bool

	s, err := session.StartHeadless(session.Spec{
		ID:      "codex-attach-unsup",
		NodeID:  cfg.NodeID,
		Agent:   "codex",
		Project: dir,
		OnChange: func() {
			if armFlip.Load() {
				flipUnsupportedOnce.Do(func() {
					b.mu.Lock()
					b.bgUnsupported = true
					b.mu.Unlock()
				})
			}
			d.pokeStatus()
		},
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.ExitHeadless(0)
	s.SetConversation("th-attach", "")
	d.sessions.add(s)

	// Seed a log task so s.BindTaskBridge() clears it and fires OnChange mid-attach.
	s.ReportTasks("th-attach", []*protocol.BackgroundTask{{
		Id:      "seed-log-task",
		Command: "sleep 10",
		Running: true,
		Started: time.Now().Unix() + 10,
	}})

	srv := startMockCodexWSServer(t, func(json.RawMessage, string, json.RawMessage, func(any)) {})
	c, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS: %v", err)
	}
	defer c.Close()

	b = newCodexBridge(t.Context(), s.ID(), c, nil, nil, nil)
	b.setThread("th-attach", true)
	armFlip.Store(true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	if got := d.codexBridge(s.ID()); got != b {
		t.Fatalf("d.codexBridge(%q) = %v, want %v (bridge must still be registered when bgUnsupported flips concurrently)", s.ID(), got, b)
	}
	b.mu.Lock()
	gotTaskEpoch := b.taskEpoch
	gotUnsupported := b.bgUnsupported
	b.mu.Unlock()
	if !gotUnsupported || gotTaskEpoch != 0 {
		t.Fatalf("bridge state = (bgUnsupported=%v, taskEpoch=%d), want (true, 0)", gotUnsupported, gotTaskEpoch)
	}

	// Task authority must have been released back to log polling.
	s.ReportTasks("th-attach", []*protocol.BackgroundTask{{
		Id:      "log-after-concurrent-unsup",
		Command: "make check",
		Running: true,
		Started: time.Now().Unix() + 10,
	}})
	if got := s.Info().GetTasks(); len(got) != 1 || got[0].GetId() != "log-after-concurrent-unsup" {
		t.Fatalf("log tasks after concurrent bgUnsupported = %+v, want [log-after-concurrent-unsup]", got)
	}

	// Contrast: a closed bridge must return early and NOT be registered.
	sClosed, err := session.StartHeadless(session.Spec{
		ID:      "codex-attach-closed",
		NodeID:  cfg.NodeID,
		Agent:   "codex",
		Project: dir,
	})
	if err != nil {
		t.Fatalf("StartHeadless closed: %v", err)
	}
	defer sClosed.ExitHeadless(0)
	bClosed := newCodexBridge(t.Context(), sClosed.ID(), nil, nil, nil, nil)
	bClosed.Close()
	d.attachCodexBridge(sClosed, bClosed)
	if got := d.codexBridge(sClosed.ID()); got != nil {
		t.Fatalf("closed bridge was unexpectedly registered: %v", got)
	}
}

// TestCodexBridgeForceRestartResetsBgUnsupported verifies that restarting a
// managed Codex app-server resets bgUnsupported so an upgraded/restarted server
// re-probes thread/backgroundTerminals/list and commits live tasks.
func TestCodexBridgeForceRestartResetsBgUnsupported(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "node-restart-unsup"
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.ctx = t.Context()

	s, err := session.Start(session.Spec{
		ID:       "codex-restart-unsup",
		NodeID:   cfg.NodeID,
		Agent:    "codex",
		Project:  dir,
		Command:  testSleepCommand(),
		Cols:     80,
		Rows:     24,
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatalf("session.Start: %v", err)
	}
	defer s.Close()
	s.SetConversation("th-upgrade", "")
	d.sessions.add(s)

	srv1 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"error":   map[string]any{"code": -32601, "message": "Method not found"},
			})
		}
	})
	c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS 1: %v", err)
	}
	defer c1.Close()

	srv2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			reply(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"data": []map[string]any{
						{"processId": "upgraded-bg-1", "command": "go run ."},
					},
				},
			})
		}
	})

	b := newCodexBridge(t.Context(), s.ID(), c1, nil, nil, nil)
	b.setThread("th-upgrade", true)
	b.restartServer = func(ctx context.Context, prevThreadID string) (*codexRestartOutcome, error) {
		c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
		if err != nil {
			return nil, err
		}
		return &codexRestartOutcome{
			client:        c2,
			threadID:      prevThreadID,
			resumedThread: true,
			tuiCmd:        testSleepCommand(),
		}, nil
	}
	d.attachCodexBridge(s, b)
	defer b.Close()

	waitFor(t, "initial server marked bgUnsupported", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.bgUnsupported && b.taskEpoch == 0
	})

	resumed, err := d.forceRestartCodexBridge(s, b)
	if err != nil || !resumed {
		t.Fatalf("forceRestartCodexBridge = (resumed=%v, err=%v), want (true, nil)", resumed, err)
	}

	waitFor(t, "replacement server re-probed and committed background tasks", func() bool {
		tasks := s.Info().GetTasks()
		return len(tasks) == 1 && tasks[0].GetId() == "upgraded-bg-1"
	})
	b.mu.Lock()
	unsup := b.bgUnsupported
	taskEpoch := b.taskEpoch
	b.mu.Unlock()
	if unsup || taskEpoch == 0 {
		t.Fatalf("after restart: bgUnsupported=%v taskEpoch=%d, want (false, >0)", unsup, taskEpoch)
	}
}
