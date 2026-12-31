package codexbridge

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCodexResumeAutoUnarchive(t *testing.T) {
	var mu sync.Mutex
	archived := true
	unarchivedCalls := 0
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/resume":
			mu.Lock()
			isArc := archived
			mu.Unlock()
			if isArc {
				reply(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32600, "message": "thread th-arc is archived"},
				})
				return
			}
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"thread": map[string]any{"id": "th-arc", "path": "/tmp/th-arc.jsonl"}},
			})
		case "thread/unarchive":
			mu.Lock()
			unarchivedCalls++
			archived = false
			mu.Unlock()
			// Also verify tolerating "no archived rollout found" when unarchiving!
			reply(map[string]any{
				"id":    id,
				"error": map[string]any{"code": -32600, "message": "no archived rollout found for thread th-arc"},
			})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	res, err := ResumeThread(t.Context(), client, appserver.ThreadResumeParams{ThreadID: "th-arc", ExcludeTurns: true})
	if err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}
	if res.Thread.ID != "th-arc" {
		t.Fatalf("thread ID = %q, want th-arc", res.Thread.ID)
	}
	mu.Lock()
	calls := unarchivedCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("unarchive calls = %d, want 1", calls)
	}
}

func TestCodexBridgeBackgroundTerminalsAndForegroundFilter(t *testing.T) {
	origPoll := BGPollInterval
	BGPollInterval = 50 * time.Millisecond
	t.Cleanup(func() { BGPollInterval = origPoll })

	var mu sync.Mutex
	bgRows := []map[string]any{
		{"itemId": "cmd-fg", "processId": "p-fg", "command": "go test ./..."},
		{"itemId": "cmd-bg", "processId": "p-bg", "command": "npm run dev"},
	}
	unsupported := false
	var listCalls atomic.Int32

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/backgroundTerminals/list" {
			listCalls.Add(1)
			mu.Lock()
			unsup := unsupported
			rows := bgRows
			mu.Unlock()
			if unsup {
				reply(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32601, "message": "method not found"},
				})
				return
			}
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"data": rows, "nextCursor": nil},
			})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-bg-1", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m := newTestManager()
	s.SetConversation("th-bg", "")
	b := NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-bg", true)
	// Simulate foreground command in progress before attach triggers first poll.
	b.mu.Lock()
	b.fgItems["cmd-fg"] = true
	b.fgProcesses["p-fg"] = true
	b.mu.Unlock()
	m.Attach(s, b)
	defer b.Close()

	// Only p-bg should appear while p-fg is running in foreground.
	waitFor(t, "background terminal not reported or foreground not filtered", func() bool {
		tasks := s.Info().GetTasks()
		return len(tasks) == 1 && tasks[0].GetId() == "p-bg" && tasks[0].GetCommand() == "npm run dev" && tasks[0].GetRunning()
	})

	// Once turn completes and p-fg disappears, only p-bg remains; when bgRows empties, tasks clear.
	mu.Lock()
	bgRows = nil
	mu.Unlock()
	mock.sendNotification(t, "turn/completed", map[string]any{
		"threadId": "th-bg",
		"turn":     map[string]any{"id": "turn-1", "status": "completed"},
	})
	waitFor(t, "background terminals did not clear", func() bool {
		return len(s.Info().GetTasks()) == 0
	})

	// -32601 MethodNotFound marks background terminals unsupported and suppresses future calls.
	mu.Lock()
	unsupported = true
	mu.Unlock()
	b.ScheduleBackgroundRefresh(s)
	waitFor(t, "bgUnsupported not set after -32601", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.bgUnsupported
	})
	before := listCalls.Load()
	b.ScheduleBackgroundRefresh(s)
	time.Sleep(40 * time.Millisecond)
	if listCalls.Load() != before {
		t.Fatalf("expected no further RPC calls after -32601, got %d -> %d", before, listCalls.Load())
	}
}

func TestCodexAbortStaleEpochExitAndNotificationsIgnored(t *testing.T) {
	srv1 := startMockCodexWSServer(t, nil)
	srv2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/resume" {
			reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-epoch"}}})
		}
	})
	c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-epoch", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m := newTestManager()
	oldExited := make(chan struct{})
	b := NewBridge(t.Context(), s.ID(), c1, nil, oldExited, nil)
	b.SetThread("th-epoch", true)
	b.restartServer = func(ctx context.Context, prevThreadID string, _ RestartOverrides) (*RestartOutcome, error) {
		c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
		if err != nil {
			return nil, err
		}
		_, _ = c2.ThreadResume(ctx, appserver.ThreadResumeParams{ThreadID: prevThreadID, ExcludeTurns: true})
		return &RestartOutcome{
			Client:        c2,
			ThreadID:      prevThreadID,
			ResumedThread: true,
			TUICmd:        testSleepCommand(),
		}, nil
	}
	m.Attach(s, b)
	defer b.Close()

	srv1.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-epoch", "turn": map[string]any{"id": "turn-1", "status": "inProgress"},
	})
	waitFor(t, "turn-1 not active", func() bool { return s.Info().GetStatus() == protocol.AgentWorking })

	// Force restart advances epoch 1 -> 2.
	res := m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 40 * time.Millisecond})
	if !res.ForcedRestart || !res.ResumedThread {
		t.Fatalf("abort result = %+v, want forced restart + resumed", res)
	}

	// Start a new active turn on epoch 2.
	srv2.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-epoch", "turn": map[string]any{"id": "turn-2", "status": "inProgress"},
	})
	waitFor(t, "turn-2 not active on epoch 2", func() bool {
		b.mu.Lock()
		ok := b.turnActive && b.activeTurnID == "turn-2" && b.epoch == 2
		b.mu.Unlock()
		return ok && s.Info().GetStatus() == protocol.AgentWorking
	})

	// Fire a stale exit from epoch 1 AND a stale turn/completed notification tagged with epoch 1.
	close(oldExited)
	b.onProcessExit(1)
	staleParams, _ := json.Marshal(map[string]any{
		"threadId": "th-epoch",
		"turn":     map[string]any{"id": "turn-2", "status": "interrupted"},
	})
	m.HandleNotification(s, b, appserver.Notification{Method: "turn/completed", Params: staleParams}, 1)

	// Epoch 2's active turn must remain completely untouched.
	b.mu.Lock()
	active, turnID, epoch := b.turnActive, b.activeTurnID, b.epoch
	b.mu.Unlock()
	if !active || turnID != "turn-2" || epoch != 2 {
		t.Fatalf("stale epoch 1 corrupted epoch 2 state: active=%v turnID=%q epoch=%d", active, turnID, epoch)
	}
	if s.Info().GetStatus() != protocol.AgentWorking {
		t.Fatalf("stale epoch 1 altered session status to %q", s.Info().GetStatus())
	}
}

func TestCodexAbortConcurrentDeduplicatedAndDeliverSerialized(t *testing.T) {
	var intCalls atomic.Int32
	srv1 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "turn/interrupt" {
			intCalls.Add(1)
		}
	})

	var deliveredMu sync.Mutex
	var delivered2 []string
	srv2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/resume":
			reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-conc"}}})
		case "turn/start": // a thread resumed may hold its queue
			var p appserver.TurnStartParams
			_ = json.Unmarshal(params, &p)
			if len(p.Input) > 0 {
				deliveredMu.Lock()
				delivered2 = append(delivered2, p.Input[0].Text)
				deliveredMu.Unlock()
			}
			reply(map[string]any{"id": id, "result": map[string]any{"turn": map[string]any{"id": "turn-conc"}}})
		}
	})

	c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-conc", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m := newTestManager()
	b := NewBridge(t.Context(), s.ID(), c1, nil, nil, nil)
	b.SetThread("th-conc", true)
	var restartCalls atomic.Int32
	restartStarted := make(chan struct{}, 1)
	b.restartServer = func(ctx context.Context, prevThreadID string, _ RestartOverrides) (*RestartOutcome, error) {
		restartCalls.Add(1)
		select {
		case restartStarted <- struct{}{}:
		default:
		}
		time.Sleep(40 * time.Millisecond)
		c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
		if err != nil {
			return nil, err
		}
		_, _ = c2.ThreadResume(ctx, appserver.ThreadResumeParams{ThreadID: prevThreadID, ExcludeTurns: true})
		return &RestartOutcome{
			Client:        c2,
			ThreadID:      prevThreadID,
			ResumedThread: true,
			TUICmd:        testSleepCommand(),
		}, nil
	}
	m.Attach(s, b)
	defer b.Close()

	srv1.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-conc", "turn": map[string]any{"id": "turn-conc", "status": "inProgress"},
	})
	waitFor(t, "turn-conc not active", func() bool { return s.Info().GetStatus() == protocol.AgentWorking })

	const callers = 5
	results := make([]AbortResult, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 60 * time.Millisecond})
		}(i)
	}

	// Launch a message delivery while force restart is underway; it must wait
	// for abort/restart to finish and deliver cleanly to server 2.
	deliverErr := make(chan error, 1)
	go func() {
		<-restartStarted
		deliverErr <- b.DeliverMessage(t.Context(), "after-concurrent-abort")
	}()

	wg.Wait()
	if err := <-deliverErr; err != nil {
		t.Fatalf("DeliverMessage during restart failed: %v", err)
	}
	if intCalls.Load() != 1 {
		t.Fatalf("turn/interrupt calls = %d, want 1", intCalls.Load())
	}
	if restartCalls.Load() != 1 {
		t.Fatalf("restart calls = %d, want 1", restartCalls.Load())
	}
	for i, r := range results {
		if !r.HadActiveTurn || !r.Aborted || !r.ForcedRestart || !r.ResumedThread || r.Err != nil {
			t.Fatalf("caller %d result = %+v, want deduped forced restart success", i, r)
		}
	}
	deliveredMu.Lock()
	gotDelivered := slices.Clone(delivered2)
	deliveredMu.Unlock()
	if !slices.Equal(gotDelivered, []string{"after-concurrent-abort"}) {
		t.Fatalf("delivered to server 2 = %v, want [after-concurrent-abort]", gotDelivered)
	}
}

func TestCodexAbortResumeFailureFallsBackCleanly(t *testing.T) {
	srv1 := startMockCodexWSServer(t, nil)
	srv2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/resume" {
			reply(map[string]any{
				"id":    id,
				"error": map[string]any{"code": -32600, "message": "no rollout found for thread id"},
			})
		}
	})
	c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-noresume", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m := newTestManager()
	b := NewBridge(t.Context(), s.ID(), c1, nil, nil, nil)
	b.SetThread("th-missing", true)
	b.restartServer = func(ctx context.Context, prevThreadID string, _ RestartOverrides) (*RestartOutcome, error) {
		c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
		if err != nil {
			return nil, err
		}
		_, err = ResumeThread(ctx, c2, appserver.ThreadResumeParams{ThreadID: prevThreadID, ExcludeTurns: true})
		return &RestartOutcome{
			Client:        c2,
			ResumedThread: err == nil,
			TUICmd:        testSleepCommand(),
		}, nil
	}
	m.Attach(s, b)
	defer b.Close()

	srv1.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-missing", "turn": map[string]any{"id": "turn-1", "status": "inProgress"},
	})
	waitFor(t, "turn-1 not working", func() bool { return s.Info().GetStatus() == protocol.AgentWorking })

	res := m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 40 * time.Millisecond})
	if !res.ForcedRestart || res.ResumedThread || res.Err != nil {
		t.Fatalf("result = %+v, want ForcedRestart=true ResumedThread=false Err=nil", res)
	}
	if b.ThreadID() != "" {
		t.Fatalf("stale threadID %q not cleared after failed resume", b.ThreadID())
	}
	if !strings.Contains(s.Info().GetNotice().GetBody(), "could not be resumed") {
		t.Fatalf("unexpected notice = %+v", s.Info().GetNotice())
	}
	if s.Info().GetState() != protocol.StateRunning || s.Info().GetStatus() != protocol.AgentIdle {
		t.Fatalf("post-fallback state=%q status=%q", s.Info().GetState(), s.Info().GetStatus())
	}
}

// slowEnd is a live reply stream slow to take the end of a turn, which comes
// before the session shows it.
type slowEnd struct{ bridgehost.LiveSink }

func (slowEnd) TakeLive(p bridgehost.LivePost) bool {
	if p.End {
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// However Codex says that a turn is over, a stop returns once the session
// shows it, so that the session can be moved then.
func TestAStopReturnsWithTheSessionAtRest(t *testing.T) {
	for name, end := range map[string]appserver.Notification{
		"idle":        {Method: "thread/status/changed", Params: json.RawMessage(`{"threadId":"th","status":{"type":"idle"}}`)},
		"failed":      {Method: "thread/status/changed", Params: json.RawMessage(`{"threadId":"th","status":{"type":"systemError"}}`)},
		"interrupted": {Method: "turn/completed", Params: json.RawMessage(`{"threadId":"th","turn":{"id":"turn","status":"interrupted"}}`)},
		"completed":   {Method: "turn/completed", Params: json.RawMessage(`{"threadId":"th","turn":{"id":"turn","status":"completed"}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newTestManager()
			m.hooks.Live = slowEnd{}
			s, err := session.Start(session.Spec{
				ID: "stop-" + name, NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
				Command: testSleepCommand(), Cols: 80, Rows: 24,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			b := NewBridge(t.Context(), s.ID(), nil, nil, nil, nil)
			defer b.Close()
			b.mu.Lock()
			b.tid, b.bound, b.subscribed = "th", true, true
			epoch := b.epoch
			b.mu.Unlock()
			m.HandleNotification(s, b, appserver.Notification{Method: "turn/started", Params: json.RawMessage(`{"threadId":"th","turn":{"id":"turn"}}`)}, epoch)
			if s.Info().GetStatus() != protocol.AgentWorking {
				t.Fatalf("on a turn the session is %q", s.Info().GetStatus())
			}

			stopped := make(chan AbortResult, 1)
			go func() { stopped <- m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 10 * time.Second}) }()
			waitFor(t, "the stop under way", func() bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				return b.aborting != nil
			})
			go m.HandleNotification(s, b, end, epoch)
			res := <-stopped
			if status := s.Info().GetStatus(); !res.Aborted || res.ForcedRestart || protocol.AtWork(status) {
				t.Fatalf("stopped (%+v), the session is %q", res, status)
			}
		})
	}
}

func TestCodexAbortStaleEpochGoalAndAuthNotificationsIgnored(t *testing.T) {
	m := newTestManager()
	s, err := session.Start(session.Spec{
		ID: "codex-stale-goal-auth", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	b := NewBridge(t.Context(), s.ID(), nil, nil, nil, nil)
	defer b.Close()
	b.mu.Lock()
	b.epoch = 2
	b.tid = "th-ep2"
	b.bound = true
	b.mu.Unlock()

	emit := func(epoch uint64, method string, params any) {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		m.HandleNotification(s, b, appserver.Notification{
			Method:      method,
			Params:      raw,
			EmittedAtMs: time.Now().UnixMilli(),
		}, epoch)
	}

	// Establish active goal and auth error on epoch 2.
	emit(2, "thread/goal/updated", map[string]any{
		"threadId": "th-ep2",
		"goal": map[string]any{
			"threadId":  "th-ep2",
			"objective": "epoch-2 objective",
			"status":    "active",
			"updatedAt": 1781690000,
		},
	})
	emit(2, "error", map[string]any{
		"threadId":  "th-ep2",
		"turnId":    "turn-ep2",
		"willRetry": false,
		"error": map[string]any{
			"codexErrorInfo": "unauthorized",
			"message":        "Your access token could not be refreshed.",
		},
	})
	if got := s.Info().GetGoal(); got == nil || got.GetText() != "epoch-2 objective" {
		t.Fatalf("epoch-2 goal = %v, want epoch-2 objective", got)
	}
	if ae := s.Info().GetAuthError(); ae == nil || ae.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("epoch-2 authError = %v, want oauth_expired", ae)
	}

	// Stale epoch 1 notifications must not overwrite or clear epoch 2 goal or auth error.
	emit(1, "thread/goal/updated", map[string]any{
		"threadId": "th-ep2",
		"goal": map[string]any{
			"threadId":  "th-ep2",
			"objective": "stale epoch-1 objective",
			"status":    "active",
			"updatedAt": 1781690099,
		},
	})
	emit(1, "thread/goal/cleared", map[string]any{"threadId": "th-ep2"})
	emit(1, "account/login/completed", map[string]any{"loginId": "l-stale", "success": true})
	emit(1, "turn/completed", map[string]any{
		"threadId": "th-ep2",
		"turn":     map[string]any{"id": "turn-ep1", "status": "completed"},
	})

	if got := s.Info().GetGoal(); got == nil || got.GetText() != "epoch-2 objective" {
		t.Fatalf("stale epoch 1 corrupted epoch 2 goal: %v", got)
	}
	if ae := s.Info().GetAuthError(); ae == nil || ae.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("stale epoch 1 corrupted epoch 2 authError: %v", ae)
	}
}

func TestCodexAbortRestartPropagatesAndClearsGoal(t *testing.T) {
	t.Run("resumed thread propagates goal and supports post-restart goal RPCs", func(t *testing.T) {
		srv1 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			if method == "thread/read" {
				reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-goal-r"}}})
			}
		})
		var setCalls atomic.Int32
		srv2 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "thread/read":
				reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-goal-r"}}})
			case "thread/resume":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"thread": map[string]any{
							"id": "th-goal-r",
							"goal": map[string]any{
								"threadId":  "th-goal-r",
								"objective": "resumed goal objective",
								"status":    "active",
								"updatedAt": 1781691000,
							},
						},
					},
				})
			case "thread/goal/set":
				setCalls.Add(1)
				var p appserver.ThreadGoalSetParams
				_ = json.Unmarshal(params, &p)
				obj := ""
				if p.Objective != nil {
					obj = *p.Objective
				}
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"goal": map[string]any{
							"threadId":  p.ThreadID,
							"objective": obj,
							"status":    "active",
							"updatedAt": 1781691005,
						},
					},
				})
			case "thread/backgroundTerminals/list":
				reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
			}
		})

		c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		s, err := session.Start(session.Spec{
			ID: "codex-restart-goal-ok", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		m := newTestManager()
		b := NewBridge(t.Context(), s.ID(), c1, nil, nil, nil)
		b.SetThread("th-goal-r", true)
		b.restartServer = func(ctx context.Context, prevThreadID string, _ RestartOverrides) (*RestartOutcome, error) {
			c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
			if err != nil {
				return nil, err
			}
			res, err := ResumeThread(ctx, c2, appserver.ThreadResumeParams{ThreadID: prevThreadID, ExcludeTurns: true})
			if err != nil {
				_ = c2.Close()
				return nil, err
			}
			var initGoal *protocol.GoalStatus
			if res.Thread.Goal != nil {
				initGoal = appserver.MapThreadGoal(res.Thread.Goal, res.Thread.ID, true, true, time.Now())
			}
			return &RestartOutcome{
				Client:        c2,
				ThreadID:      res.Thread.ID,
				ResumedThread: true,
				InitGoal:      initGoal,
				TUICmd:        testSleepCommand(),
			}, nil
		}
		m.Attach(s, b)
		defer b.Close()

		srv1.sendNotification(t, "turn/started", map[string]any{
			"threadId": "th-goal-r", "turn": map[string]any{"id": "t1", "status": "inProgress"},
		})
		waitFor(t, "turn did not start", func() bool { return s.Info().GetStatus() == protocol.AgentWorking })

		res := m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 40 * time.Millisecond})
		if !res.ForcedRestart || !res.ResumedThread || res.Err != nil {
			t.Fatalf("abort result = %+v, want forced restart + resumed", res)
		}
		if got := s.Info().GetGoal(); got == nil || got.GetText() != "resumed goal objective" || !got.GetCanEdit() {
			t.Fatalf("post-restart goal = %v, want resumed goal objective (editable)", got)
		}

		// Subsequent SetGoal uses the swapped client safely under -race.
		if err := b.SetGoal(t.Context(), s, "updated post-restart goal"); err != nil {
			t.Fatalf("post-restart SetGoal: %v", err)
		}
		if setCalls.Load() != 1 || s.Info().GetGoal().GetText() != "updated post-restart goal" {
			t.Fatalf("setCalls=%d goal=%v", setCalls.Load(), s.Info().GetGoal())
		}
	})

	t.Run("failed thread resume clears previous goal", func(t *testing.T) {
		srv1 := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			if method == "thread/read" {
				reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-goal-fail"}}})
			}
		})
		srv2 := startMockCodexWSServer(t, nil)

		c1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		s, err := session.Start(session.Spec{
			ID: "codex-restart-goal-clear", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		m := newTestManager()
		b := NewBridge(t.Context(), s.ID(), c1, nil, nil, nil)
		b.SetThread("th-goal-fail", true)
		b.restartServer = func(ctx context.Context, prevThreadID string, _ RestartOverrides) (*RestartOutcome, error) {
			c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
			if err != nil {
				return nil, err
			}
			return &RestartOutcome{
				Client:        c2,
				ResumedThread: false,
				TUICmd:        testSleepCommand(),
			}, nil
		}
		m.Attach(s, b)
		defer b.Close()

		s.ReportBridgeGoal(&protocol.GoalStatus{
			Source:          "codex",
			Status:          protocol.GoalActive,
			Text:            "old thread goal",
			SourceSessionId: "th-goal-fail",
			SourceRevision:  "1",
		})
		srv1.sendNotification(t, "turn/started", map[string]any{
			"threadId": "th-goal-fail", "turn": map[string]any{"id": "t1", "status": "inProgress"},
		})
		waitFor(t, "turn did not start", func() bool { return s.Info().GetStatus() == protocol.AgentWorking })

		res := m.AbortTurn(t.Context(), s, b, AbortOptions{GracePeriod: 40 * time.Millisecond})
		if !res.ForcedRestart || res.ResumedThread || res.Err != nil {
			t.Fatalf("abort result = %+v, want forced restart with resumed=false", res)
		}
		if got := s.Info().GetGoal(); got != nil {
			t.Fatalf("stale goal survived failed thread resume: %v", got)
		}
	})
}

// Codex acknowledges queue/add after an interrupt but leaves the queue
// paused. Only a direct start gets a new turn running.
func TestCodexPromptAfterInterrupt(t *testing.T) {
	// Idle can release the abort waiter before turn/completed arrives.
	for name, event := range map[string]string{
		"idle":        `{"method":"thread/status/changed","params":{"threadId":"th","status":{"type":"idle"}}}`,
		"interrupted": `{"method":"turn/completed","params":{"threadId":"th","turn":{"id":"first","status":"interrupted"}}}`,
		"legacy":      `{"method":"codex/event/turn_aborted","params":{"threadId":"th","msg":{"type":"turn_aborted","turn_id":"first"}}}`,
	} {
		t.Run(name, func(t *testing.T) { testPromptAfterInterrupt(t, json.RawMessage(event)) })
	}
}

func testPromptAfterInterrupt(t *testing.T, event json.RawMessage) {
	deliveries := make(chan string, 4)
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		result := map[string]any{}
		switch method {
		case "turn/interrupt":
			reply(event)
		case "turn/start", "thread/queue/add":
			var p appserver.TurnStartParams
			if err := json.Unmarshal(params, &p); err != nil || p.ThreadID != "th" || len(p.Input) != 1 {
				t.Errorf("bad prompt: %s", params)
				break
			}
			deliveries <- method + " " + p.Input[0].Text
			result["turn"] = map[string]string{"id": "next"}
		}
		reply(map[string]any{"id": id, "result": result})
	})
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	s, err := session.Start(session.Spec{
		ID: "codex-stop", NodeID: "node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetConversation("th", "")
	m := newTestManager()
	b := NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th", true)
	m.Attach(s, b)
	defer b.Close()
	mock.sendNotification(t, "turn/started", map[string]any{"threadId": "th", "turn": map[string]string{"id": "first", "status": "inProgress"}})
	waitFor(t, "first turn not active", func() bool { _, id := b.ActiveTurn(); return id == "first" })
	if res := m.AbortTurn(t.Context(), s, b, AbortOptions{}); !res.Aborted || res.ForcedRestart || res.Err != nil {
		t.Fatalf("abort: %+v", res)
	}
	for _, msg := range []string{"resume", "follow-up"} {
		if err := b.DeliverMessage(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"turn/start resume", "thread/queue/add follow-up"} {
		select {
		case got := <-deliveries:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		default:
			t.Fatalf("missing %q", want)
		}
	}
}

// A command cut inside a character fails the whole of every message with the
// session in it, the node's state to its peers among them.
func TestLongBackgroundCommandKeepsTheSessionSendable(t *testing.T) {
	command := strings.Repeat("가", codexBGCommandMaxLen)
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		reply(map[string]any{"id": id, "result": map[string]any{"data": []map[string]any{{"processId": "p", "command": command}}}})
	})
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.StartHeadless(session.Spec{ID: "codex-long-command", NodeID: "test-node", Agent: "codex", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetConversation("th", "")
	b := NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th", true)
	newTestManager().Attach(s, b)
	defer b.Close()
	waitFor(t, "background command not reported", func() bool { return len(s.Info().GetTasks()) == 1 })
	info := s.Info()
	if _, err := proto.Marshal(&protocol.NodeState{Sessions: []*protocol.SessionInfo{info}}); err != nil {
		t.Fatal(err)
	}
	if got := info.GetTasks()[0].GetCommand(); !strings.HasPrefix(command, got) || len(got) < codexBGCommandMaxLen-2 {
		t.Fatalf("command of %d bytes", len(got))
	}
}
