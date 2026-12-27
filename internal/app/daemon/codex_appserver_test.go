package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func testSleepCommand() []string {
	if runtime.GOOS == "windows" {
		return []string{"powershell.exe", "-NoLogo", "-NoProfile", "-Command", "Start-Sleep -Seconds 30"}
	}
	return []string{"sh", "-c", "sleep 30"}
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

// A thread can have no rollout yet. Answer binding probes immediately so
// only the requests deliberately stalled by an abort test time out.
func startCodexWithoutRollout(t *testing.T, handler func(json.RawMessage, string, json.RawMessage, func(any))) *mockCodexWSServer {
	t.Helper()
	return startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/read" {
			var req appserver.ThreadReadParams
			if err := json.Unmarshal(params, &req); err != nil {
				t.Errorf("thread/read: %v", err)
				return
			}
			reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": req.ThreadID}}})
			return
		}
		if handler != nil {
			handler(id, method, params, reply)
		}
	})
}

func (m *mockCodexWSServer) wsURL() string {
	return "ws" + strings.TrimPrefix(m.srv.URL, "http")
}

// activeConn waits for the server-side Upgrade handler to publish m.conn.
// DialContext returns as soon as the client reads HTTP 101, which can race
// ahead of the server handler storing m.conn under CPU contention.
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

func writeFakeCodexRollout(t *testing.T, codexHome, threadID, cwd string) string {
	t.Helper()
	dir := filepath.Join(codexHome, "sessions", "2026", "11", "21")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-11-21T00-00-00-"+threadID+".jsonl")
	line, _ := json.Marshal(map[string]any{
		"type":      "session_meta",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"payload": map[string]any{
			"id":        threadID,
			"cwd":       cwd,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		},
	})
	if err := os.WriteFile(path, append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexBridgeNativeDeliveryAndFallback(t *testing.T) {
	var mu sync.Mutex
	var queued []string
	var started []string
	rejectQueue := false

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/queue/add":
			var p appserver.ThreadQueueAddParams
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			reject := rejectQueue
			if !reject && len(p.Input) > 0 {
				queued = append(queued, p.Input[0].Text)
			}
			mu.Unlock()
			if reject {
				reply(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32600, "message": "ephemeral thread does not support queued submissions"},
				})
				return
			}
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"queuedSubmission": map[string]any{"id": "q-1", "clientUserMessageId": p.ClientUserMessageID}},
			})
		case "turn/start":
			var p appserver.TurnStartParams
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			if len(p.Input) > 0 {
				started = append(started, p.Input[0].Text)
			}
			mu.Unlock()
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress"}},
			})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}

	s, err := session.Start(session.Spec{
		ID: "codex-s1", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetStatus(protocol.AgentWorking) // even mid-turn, native delivery pushes immediately

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-live-1", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	_, release := d.projectAgents.server(t.Context(), "", s.ID(), "")
	defer release()
	peer := d.projectAgents.activate(s)
	go d.deliverAgentMessages(peer)

	// 1. Primary path: thread/queue/add delivers mid-turn without waiting for PTY prompt.
	if _, err := d.projectAgents.messages.send("boss", s.ID(), "ping over app-server", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "queued message not delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(queued) == 1 && strings.Contains(queued[0], "ping over app-server")
	})

	// 2. Fallback path: -32600 from thread/queue/add falls back to turn/start.
	mu.Lock()
	rejectQueue = true
	mu.Unlock()
	if _, err := d.projectAgents.messages.send("boss", s.ID(), "fallback to turn/start", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "turn/start fallback not invoked", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(started) == 1 && strings.Contains(started[0], "fallback to turn/start")
	})
}

func TestCodexBridgeLiveStreamingQuotaStatusAndCleanup(t *testing.T) {
	var mu sync.Mutex
	var resumedIDs []string
	codexHome := t.TempDir()
	projDir := t.TempDir()
	th2Path := writeFakeCodexRollout(t, codexHome, "th-2", projDir)

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/read":
			var p appserver.ThreadReadParams
			_ = json.Unmarshal(params, &p)
			path := ""
			if p.ThreadID == "th-2" {
				path = th2Path
			}
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"thread": map[string]any{"id": p.ThreadID, "path": path}},
			})
		case "thread/resume":
			var p appserver.ThreadResumeParams
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			resumedIDs = append(resumedIDs, p.ThreadID)
			mu.Unlock()
			path := ""
			if p.ThreadID == "th-2" {
				path = th2Path
			}
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"thread": map[string]any{"id": p.ThreadID, "path": path}},
			})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}

	s, err := session.Start(session.Spec{
		ID: "codex-s2", NodeID: "test-node", Agent: "codex", Project: projDir,
		Command: testSleepCommand(), Env: map[string]string{"CODEX_HOME": codexHome}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:    s.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "codex"}, NodeID: s.Info().GetNodeId(), Agent: "codex"},
		Place: sessionstore.Place{Project: projDir},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, s)

	tmpSock := filepath.Join(t.TempDir(), "fake.sock")
	if err := os.WriteFile(tmpSock, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, func() { _ = os.Remove(tmpSock) })
	b.SetThread("th-1", true)
	b.SetBootState(appserver.EffectiveAuth{}, &protocol.Usage{Model: "gpt-6.2-sol", Effort: "low"})
	d.attachCodexBridge(s, b)

	// Initial usage is reported immediately on attach.
	if rep := s.Reported(); rep.GetModel() != "gpt-6.2-sol" || rep.GetEffort() != "low" {
		t.Fatalf("initial Reported = %+v", rep)
	}

	// 1. Turn start + reasoning + tool + agentMessage deltas -> liveHub blocks + AgentWorking.
	mock.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-1",
		"turn":     map[string]any{"id": "turn-1", "status": "inProgress"},
	})
	mock.sendNotification(t, "item/started", map[string]any{
		"threadId": "th-1", "turnId": "turn-1",
		"item": map[string]any{"type": "reasoning", "id": "r-1"},
	})
	mock.sendNotification(t, "item/started", map[string]any{
		"threadId": "th-1", "turnId": "turn-1",
		"item": map[string]any{"type": "commandExecution", "id": "cmd-1", "command": "go test ./..."},
	})
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-1", "turnId": "turn-1", "itemId": "msg-1", "delta": "All ",
	})
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-1", "turnId": "turn-1", "itemId": "msg-1", "delta": "green!",
	})

	key := liveKey(s.ID(), "")
	waitFor(t, "live blocks not populated", func() bool {
		blocks := d.live.blocks(key)
		return len(blocks) == 3 &&
			blocks[0].GetKind() == "thinking" &&
			blocks[1].GetKind() == "tool" && blocks[1].GetTool() == "Bash" && blocks[1].GetText() == "go test ./..." &&
			blocks[2].GetKind() == "text" && blocks[2].GetText() == "All green!"
	})
	if got := s.Info().GetStatus(); got != protocol.AgentWorking {
		t.Fatalf("status = %q, want working", got)
	}

	// The rollout can grow before item/completed. A follower has already
	// read the final message, but the last block is still streaming.
	var logSize atomic.Int64
	logSize.Store(100)
	feed, stop := d.live.follow(key, logSize.Load)
	defer stop()
	if got := (<-feed).GetBlocks(); len(got) != 1 || got[0].GetText() != "All green!" {
		t.Fatalf("last live message before completion = %v", got)
	}
	complete := func(turn, id string) {
		mock.sendNotification(t, "item/completed", map[string]any{
			"threadId": "th-1", "turnId": turn,
			"item": map[string]any{"type": "agentMessage", "id": id, "text": "All green!"},
		})
	}
	complete("turn-1", "msg-1")
	deadline := time.After(2 * time.Second)
	for waiting := true; waiting; {
		select {
		case frame := <-feed:
			if frame.GetLogged() {
				if len(frame.GetBlocks()) != 0 {
					t.Fatalf("completed message still live: %v", frame)
				}
				waiting = false
			}
		case <-deadline:
			t.Fatal("completion waited for another log write")
		}
	}

	// Identical text in a new item must survive a late completion.
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-1", "turnId": "turn-1", "itemId": "msg-2", "delta": "All green!",
	})
	complete("turn-1", "msg-1")
	complete("older-turn", "msg-2")

	// 2. Waiting on approval via thread/status/changed activeFlags.
	mock.sendNotification(t, "thread/status/changed", map[string]any{
		"threadId": "th-1",
		"status":   map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}},
	})
	waitFor(t, "waiting status not reported", func() bool {
		return s.Info().GetStatus() == protocol.AgentWaiting
	})

	if got := d.live.blocks(key); len(got) != 1 || got[0].GetText() != "All green!" {
		t.Fatalf("late completion disturbed the new message: %v", got)
	}

	// 3. Token usage + rate limits updates -> s.Reported().
	mock.sendNotification(t, "thread/tokenUsage/updated", map[string]any{
		"threadId": "th-1", "turnId": "turn-1",
		"tokenUsage": map[string]any{
			"total":              map[string]any{"inputTokens": 1200, "cachedInputTokens": 200, "outputTokens": 300, "totalTokens": 1500},
			"last":               map[string]any{"inputTokens": 900},
			"modelContextWindow": 200000,
		},
	})
	mock.sendNotification(t, "account/rateLimits/updated", map[string]any{
		"rateLimits": map[string]any{
			"limitId":   "codex",
			"primary":   map[string]any{"usedPercent": 15.0, "windowDurationMins": 300, "resetsAt": 1700001000},
			"secondary": map[string]any{"usedPercent": 42.5, "windowDurationMins": 10080, "resetsAt": 1700500000},
		},
	})
	waitFor(t, "usage and rate limits not reported", func() bool {
		rep := s.Reported()
		return rep.GetWindow() == 200000 && rep.GetInput() == 1000 && rep.GetOutput() == 300 &&
			len(rep.GetLimits()) == 2 &&
			rep.GetLimits()[0].GetMinutes() == 300 && rep.GetLimits()[0].GetUsed() == 15.0 &&
			rep.GetLimits()[1].GetMinutes() == 10080 && rep.GetLimits()[1].GetUsed() == 42.5
	})

	// 4. Turn completion -> AgentDone.
	mock.sendNotification(t, "turn/completed", map[string]any{
		"threadId": "th-1",
		"turn":     map[string]any{"id": "turn-1", "status": "completed"},
	})
	waitFor(t, "done status not reported", func() bool {
		return s.Info().GetStatus() == protocol.AgentDone
	})

	if got := d.live.blocks(key); len(got) != 1 {
		t.Fatalf("reply disappeared before the rollout was written: %v", got)
	}
	logSize.Store(200)
	waitFor(t, "completed turn still streaming after log growth", func() bool {
		return len(d.live.blocks(key)) == 0
	})

	// 5. In-session thread switch (/new or /resume) -> updates active thread & subscribes.
	mock.sendNotification(t, "thread/status/changed", map[string]any{
		"threadId": "th-2",
		"status":   map[string]any{"type": "active", "activeFlags": []string{}},
	})
	waitFor(t, "resume not requested for switched thread", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return b.ThreadID() == "th-2" && len(resumedIDs) == 1 && resumedIDs[0] == "th-2"
	})
	waitFor(t, "switched conversation and rollout not bound", func() bool {
		return s.Info().GetConversationId() == "th-2" && s.TranscriptPath() == th2Path
	})

	// 6. Close cleans up bridge registration and socket file.
	b.Close()
	waitFor(t, "bridge not removed after close", func() bool {
		return d.codexBridge(s.ID()) == nil
	})
	if _, err := os.Stat(tmpSock); !os.IsNotExist(err) {
		t.Fatalf("socket file was not cleaned up: %v", err)
	}
}

func TestCodexBridgeDefersConversationBindUntilRolloutExists(t *testing.T) {
	codexHome := t.TempDir()
	projDir := t.TempDir()
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "11", "21")
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-11-21T00-00-00-th-new.jsonl")

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "thread/read" {
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"thread": map[string]any{"id": "th-new", "path": rolloutPath}},
			})
		}
	})
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}

	s, err := session.Start(session.Spec{
		ID: "codex-0turn", NodeID: "test-node", Agent: "codex", Project: projDir,
		Command: testSleepCommand(), Env: map[string]string{"CODEX_HOME": codexHome}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:    s.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "codex"}, NodeID: s.Info().GetNodeId(), Agent: "codex"},
		Place: sessionstore.Place{Project: projDir},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, s)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThreadState("th-new", rolloutPath, true, false)
	d.attachCodexBridge(s, b)
	defer b.Close()

	// Before Turn 1 materializes the rollout file, ConversationId must stay empty
	// so sleepSession/reattach cannot brick an unmaterialized 0-turn session.
	mock.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-new",
		"turn":     map[string]any{"id": "turn-1", "status": "inProgress"},
	})
	waitFor(t, "turn/started status not applied", func() bool {
		return s.Info().GetStatus() == protocol.AgentWorking
	})
	if got := s.Info().GetConversationId(); got != "" {
		t.Fatalf("bound ConversationId %q before rollout existed on disk", got)
	}

	// Once the rollout file is written on disk, turn/completed binds ConversationId + TranscriptPath.
	written := writeFakeCodexRollout(t, codexHome, "th-new", projDir)
	mock.sendNotification(t, "turn/completed", map[string]any{
		"threadId": "th-new",
		"turn":     map[string]any{"id": "turn-1", "status": "completed"},
	})
	waitFor(t, "conversation not bound after rollout materialized", func() bool {
		return s.Info().GetConversationId() == "th-new" && s.TranscriptPath() == written
	})
}

func TestCodexBridgeIgnoresSubagentEphemeralAndAbandonedThreads(t *testing.T) {
	codexHome := t.TempDir()
	projDir := t.TempDir()
	th1Path := writeFakeCodexRollout(t, codexHome, "th-1", projDir)
	thNewPath := writeFakeCodexRollout(t, codexHome, "th-new-main", projDir)

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/read":
			var p appserver.ThreadReadParams
			_ = json.Unmarshal(params, &p)
			thread := map[string]any{"id": p.ThreadID}
			switch p.ThreadID {
			case "th-sub-read":
				thread["parentThreadId"] = "th-1"
			case "th-eph-read":
				thread["ephemeral"] = true
			case "th-1":
				thread["path"] = th1Path
			case "th-new-main":
				thread["path"] = thNewPath
			}
			reply(map[string]any{"id": id, "result": map[string]any{"thread": thread}})
		case "thread/resume":
			var p appserver.ThreadResumeParams
			_ = json.Unmarshal(params, &p)
			reply(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": p.ThreadID, "path": thNewPath}}})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-hijack", NodeID: "test-node", Agent: "codex", Project: projDir,
		Command: testSleepCommand(), Env: map[string]string{"CODEX_HOME": codexHome}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetConversation("th-1", th1Path)

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:    s.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "codex"}, NodeID: s.Info().GetNodeId(), Agent: "codex"},
		Place: sessionstore.Place{Project: projDir},
		Conv:  sessionstore.Conversation{ConversationID: "th-1", TranscriptPath: th1Path},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, s)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThreadState("th-1", "", true, true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	// 1. Subagent and ephemeral thread/started notifications must be ignored.
	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{"id": "th-sub-1", "parentThreadId": "th-1", "ephemeral": false},
	})
	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{"id": "th-sub-src", "source": map[string]any{"subAgent": "worker"}},
	})
	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{"id": "th-eph-1", "ephemeral": true},
	})
	// 2. Subsequent status/changed for ignored threads or unannounced subagent/ephemeral threads must not hijack.
	mock.sendNotification(t, "thread/status/changed", map[string]any{
		"threadId": "th-sub-1", "status": map[string]any{"type": "active", "activeFlags": []string{}},
	})
	mock.sendNotification(t, "thread/status/changed", map[string]any{
		"threadId": "th-sub-read", "status": map[string]any{"type": "active", "activeFlags": []string{}},
	})
	mock.sendNotification(t, "thread/status/changed", map[string]any{
		"threadId": "th-eph-read", "status": map[string]any{"type": "active", "activeFlags": []string{}},
	})

	// 3. Genuine /new switches to th-new-main; abandoned th-1 going idle must NOT switch back.
	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{"id": "th-new-main", "path": thNewPath, "ephemeral": false},
	})
	mock.sendNotification(t, "thread/status/changed", map[string]any{
		"threadId": "th-1", "status": map[string]any{"type": "idle"},
	})

	waitFor(t, "genuine /new thread not bound", func() bool {
		return b.ThreadID() == "th-new-main" && s.Info().GetConversationId() == "th-new-main"
	})
	// Send a marker delta on th-new-main to ensure the idle notification for th-1 was already processed before checking.
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-new-main", "turnId": "tu-1", "itemId": "it-1", "delta": "ok",
	})
	waitFor(t, "delta on new thread not received", func() bool {
		blocks := d.live.blocks(liveKey(s.ID(), ""))
		return len(blocks) == 1 && blocks[0].GetText() == "ok"
	})
	if got := b.ThreadID(); got != "th-new-main" {
		t.Fatalf("abandoned thread hijacked active thread back to %q", got)
	}
}

func TestCodexBridgeApprovalPreservationAndSeqAnchoring(t *testing.T) {
	mock := startCodexWithoutRollout(t, nil)
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-approval", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-a", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	// 1. A delayed WS notification emitted 1s ago uses emittedAtMs, so a newer
	// PermissionRequest hook at `now` is not dropped by stale seq ordering.
	oldMs := time.Now().Add(-time.Second).UnixMilli()
	mock.sendNotificationAt(t, "turn/started", map[string]any{
		"threadId": "th-a",
		"turn":     map[string]any{"id": "turn-a", "status": "inProgress"},
	}, oldMs)
	waitFor(t, "turn/started not applied", func() bool {
		return s.Info().GetStatus() == protocol.AgentWorking
	})

	hookSeq := time.Now().UnixNano()
	if !s.ReportStatus(protocol.AgentWaiting, hookSeq) {
		t.Fatal("PermissionRequest hook status was dropped by delayed WS notification seq")
	}
	if _, ok := s.BeginApproval(hookSeq, &protocol.Approval{Id: "ap-1", Tool: "Bash"}); !ok {
		t.Fatal("BeginApproval failed")
	}

	// 2. Mid-turn thread/status/changed {active, activeFlags: []} must NOT withdraw the live approval!
	mock.sendNotificationAt(t, "thread/status/changed", map[string]any{
		"threadId": "th-a",
		"status":   map[string]any{"type": "active", "activeFlags": []string{}},
	}, time.Now().Add(time.Second).UnixMilli())
	// Send a follow-up live delta to synchronize before checking approval.
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-a", "turnId": "turn-a", "itemId": "m-1", "delta": "sync",
	})
	waitFor(t, "sync delta not received", func() bool {
		return len(d.live.blocks(liveKey(s.ID(), ""))) == 1
	})
	if s.Info().GetApproval().GetId() != "ap-1" {
		t.Fatalf("live approval was prematurely withdrawn: %+v", s.Info().GetApproval())
	}

	// 3. systemError clears AgentWorking to AgentIdle.
	s.FinishApproval(hookSeq, "ap-1", protocol.AgentWorking)
	mock.sendNotificationAt(t, "thread/status/changed", map[string]any{
		"threadId": "th-a",
		"status":   map[string]any{"type": "systemError"},
	}, time.Now().Add(2*time.Second).UnixMilli())
	waitFor(t, "systemError did not clear AgentWorking to AgentIdle", func() bool {
		return s.Info().GetStatus() == protocol.AgentIdle
	})
}

// TestCodexLiveAppServerSmoke verifies live integration against the locally
// installed `codex` binary without making any LLM requests. Opt-in via
// MAKO_LIVE_CODEX_SMOKE=1.
func TestCodexLiveAppServerSmoke(t *testing.T) {
	if os.Getenv("MAKO_LIVE_CODEX_SMOKE") != "1" {
		t.Skip("set MAKO_LIVE_CODEX_SMOKE=1 to run live codex app-server smoke test")
	}
	entry, ok := agentreg.Lookup("codex")
	if !ok {
		t.Fatal("codex driver not registered")
	}
	program, err := agent.Find("codex", entry.Info.Dirs...)
	if err != nil {
		t.Skipf("codex binary not installed: %v", err)
	}

	// 1. Live Catalog(refresh=true) via `codex app-server --stdio` model/list.
	cat, ok := agentreg.As[agent.ModelCatalog]("codex")
	if !ok {
		t.Fatal("codex driver does not implement ModelCatalog")
	}
	models, err := cat.Catalog(t.Context(), agent.CatalogRequest{Program: program, Mode: agent.CatalogRefresh})
	if err != nil {
		t.Fatalf("Catalog(refresh=true): %v", err)
	}
	if len(models) == 0 {
		t.Fatal("Catalog(refresh=true) returned 0 models")
	}
	t.Logf("live catalog returned %d models (first: %s / %s, efforts=%v)", len(models), models[0].ID, models[0].Name, models[0].Efforts)

	// 2. Full prepareCodexAppServer lifecycle with isolated CODEX_HOME (zero user ~/.codex pollution).
	tmpHome := t.TempDir()
	projDir := t.TempDir()
	runRoot := t.TempDir()
	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = runRoot

	launch := agentspec.Launch{
		Command: []string{
			program,
			"-c", `model_reasoning_effort="low"`,
			"--model", models[0].ID,
			"--dangerously-bypass-approvals-and-sandbox",
			"--add-dir", projDir,
			"--no-daemon",
			"--",
			"-fix-me",
		},
		Env: map[string]string{"CODEX_HOME": tmpHome},
	}
	var convID, transcriptPath string
	cl, b, stop := d.prepareCodexAppServer(t.Context(), "smoke-1", mustCheckTestLaunch(t, d, "codex", projDir, launch), &convID, &transcriptPath)
	if b == nil {
		t.Fatal("prepareCodexAppServer returned nil bridge (unexpected fallback)")
	}
	defer stop()
	launch = cl.Launch()

	// Brand-new session must NOT pre-create an unmaterialized thread or pass `resume <id>`
	// (Codex TUI's `thread/resume` bootstrap fails with -32600 when no rollout exists on disk yet).
	if b.ThreadID() != "" {
		t.Fatalf("new session unexpectedly pre-created thread %q", b.ThreadID())
	}
	if convID != "" {
		t.Fatalf("new session prematurely bound convID=%q", convID)
	}
	joined := strings.Join(launch.Command, " ")
	if !strings.Contains(joined, "--remote") || strings.Contains(joined, " resume ") || strings.Contains(joined, "--no-daemon") || strings.Contains(joined, "--add-dir") || !strings.Contains(joined, "--dangerously-bypass-approvals-and-sandbox -- -fix-me") {
		t.Fatalf("unexpected rewritten TUI command: %q", launch.Command)
	}
	t.Logf("live bridge ready: cmd=%q", launch.Command)

	// 3. Clean teardown: process exits and socket file is removed.
	stop()
	select {
	case <-b.Exited():
	default:
		t.Fatal("codex app-server process still running after Close")
	}
	if entries, err := os.ReadDir(filepath.Join(runRoot, "run")); err == nil && len(entries) != 0 {
		t.Fatalf("leftover files in run dir: %v", entries)
	}
}

func TestCodexRewindThreadPaginatedAndLegacy(t *testing.T) {
	t.Run("paginated beforeTurnId", func(t *testing.T) {
		var gotBeforeTurn string
		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "thread/read":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{"thread": map[string]any{
						"id":          "th-orig",
						"historyMode": "paginated",
					}},
				})
			case "thread/turns/list":
				reply(map[string]any{
					"id":     id,
					"result": map[string]any{"data": []map[string]any{{"id": "t0"}, {"id": "t1"}, {"id": "t2"}}},
				})
			case "thread/fork":
				var p appserver.ThreadForkParams
				_ = json.Unmarshal(params, &p)
				gotBeforeTurn = p.BeforeTurnID
				reply(map[string]any{
					"id":     id,
					"result": map[string]any{"thread": map[string]any{"id": "th-forked", "path": "/tmp/th-forked.jsonl"}},
				})
			}
		})
		client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		res, err := client.RewindThread(t.Context(), appserver.RewindThreadOptions{
			ThreadID:      "th-orig",
			UserTurnIndex: 1,
			Cwd:           "/tmp/proj",
		})
		if err != nil {
			t.Fatalf("RewindThread paginated: %v", err)
		}
		if res.ThreadID != "th-forked" || gotBeforeTurn != "t1" {
			t.Fatalf("res=%+v beforeTurnId=%q, want th-forked / t1", res, gotBeforeTurn)
		}
	})

	t.Run("legacy fork plus rollback", func(t *testing.T) {
		var rolledTurns int
		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "thread/read":
				reply(map[string]any{
					"id": id,
					"result": map[string]any{"thread": map[string]any{
						"id":          "th-leg",
						"historyMode": "legacy",
					}},
				})
			case "thread/turns/list":
				reply(map[string]any{
					"id":     id,
					"result": map[string]any{"data": []map[string]any{{"id": "t0"}, {"id": "t1"}, {"id": "t2"}}},
				})
			case "thread/fork":
				reply(map[string]any{
					"id":     id,
					"result": map[string]any{"thread": map[string]any{"id": "th-leg-fork", "path": "/tmp/th-leg-fork.jsonl"}},
				})
			case "thread/rollback":
				var p appserver.ThreadRollbackParams
				_ = json.Unmarshal(params, &p)
				rolledTurns = p.NumTurns
				reply(map[string]any{
					"id":     id,
					"result": map[string]any{"thread": map[string]any{"id": p.ThreadID, "path": "/tmp/th-leg-fork.jsonl"}},
				})
			}
		})
		client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		res, err := client.RewindThread(t.Context(), appserver.RewindThreadOptions{
			ThreadID:        "th-leg",
			UserTurnIndex:   1,
			ServerUserAgent: "codex/0.150.0",
		})
		if err != nil {
			t.Fatalf("RewindThread legacy: %v", err)
		}
		if res.ThreadID != "th-leg-fork" || rolledTurns != 2 {
			t.Fatalf("res=%+v rolledTurns=%d, want th-leg-fork / 2", res, rolledTurns)
		}
	})
}

func TestCodexAbortGracefulInterruptAndStaleTurnGuard(t *testing.T) {
	var mu sync.Mutex
	var interrupts []appserver.TurnInterruptParams
	var restartCalled atomic.Int32
	var mock *mockCodexWSServer
	mock = startCodexWithoutRollout(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "turn/interrupt" {
			var p appserver.TurnInterruptParams
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			interrupts = append(interrupts, p)
			mu.Unlock()
			reply(map[string]any{"id": id, "result": map[string]any{}})
			go func(turnID string) {
				// First emit a stale completion for a different turn; it must be ignored.
				mock.sendNotification(t, "turn/completed", map[string]any{
					"threadId": "th-grace",
					"turn":     map[string]any{"id": "turn-stale", "status": "completed"},
				})
				time.Sleep(15 * time.Millisecond)
				if turnID == "turn-1" {
					mock.sendNotification(t, "turn/completed", map[string]any{
						"threadId": "th-grace",
						"turn":     map[string]any{"id": "turn-1", "status": "interrupted"},
					})
				} else {
					mock.sendNotification(t, "codex/event/turn_aborted", map[string]any{
						"threadId": "th-grace",
						"msg":      map[string]any{"type": "turn_aborted", "turn_id": turnID},
					})
				}
			}(p.TurnID)
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-abort-grace", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)
	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-grace", true)
	b.SetRestartServer(func(context.Context, string, codexbridge.RestartOverrides) (*codexbridge.RestartOutcome, error) {
		restartCalled.Add(1)
		return nil, nil
	})
	d.attachCodexBridge(s, b)
	defer b.Close()

	// 1. Start turn-1, stream a delta, then interrupt via handleSend("\x1b").
	mock.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-grace",
		"turn":     map[string]any{"id": "turn-1", "status": "inProgress"},
	})
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-grace", "turnId": "turn-1", "itemId": "m1", "delta": "working...",
	})
	waitFor(t, "turn-1 did not become working", func() bool {
		return s.Info().GetStatus() == protocol.AgentWorking && len(d.live.blocks(liveKey(s.ID(), ""))) == 1
	})

	st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleSend(t.Context(), st, env)
	}, protocol.TypeSend, &protocol.Send{SessionId: s.ID(), Keys: []byte("\x1b")})
	env, err := st.Recv()
	if err != nil || env.Type() != protocol.TypeSessionInfo {
		t.Fatalf("handleSend interrupt reply = %v, %v", env, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("handleSend interrupt err: %v", err)
	}
	waitFor(t, "status did not settle to idle", func() bool {
		return s.Info().GetStatus() == protocol.AgentIdle
	})
	if restartCalled.Load() != 0 {
		t.Fatalf("graceful interrupt unexpectedly triggered force restart (%d)", restartCalled.Load())
	}

	// 2. Start turn-2, ensure subagent codex/event notifications with snake_case
	// and camelCase thread IDs cannot settle the parent turn, then settle via
	// legacy codex/event/turn_aborted for the parent thread.
	mock.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-grace",
		"turn":     map[string]any{"id": "turn-2", "status": "inProgress"},
	})
	waitFor(t, "turn-2 did not become working", func() bool {
		return s.Info().GetStatus() == protocol.AgentWorking
	})
	// Subagent codex/event variants must all be ignored for parent thread "th-grace".
	mock.sendNotification(t, "codex/event/turn_aborted", map[string]any{
		"thread_id": "th-sub-snake",
		"msg":       map[string]any{"type": "turn_aborted", "turn_id": "turn-2"},
	})
	mock.sendNotification(t, "codex/event/turn_aborted", map[string]any{
		"conversation_id": "th-sub-conv",
		"msg":             map[string]any{"type": "turn_aborted", "turn_id": "turn-2"},
	})
	mock.sendNotification(t, "codex/event/turn_aborted", map[string]any{
		"msg": map[string]any{"type": "turn_aborted", "turnId": "turn-2", "threadId": "th-sub-nested"},
	})
	// Synchronize with a parent delta to guarantee all three subagent events were processed.
	mock.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-grace", "turnId": "turn-2", "itemId": "m2", "delta": "still-running",
	})
	waitFor(t, "turn-2 sync delta not received", func() bool {
		blocks := d.live.blocks(liveKey(s.ID(), ""))
		return len(blocks) == 1 && blocks[0].GetText() == "still-running"
	})
	stillActive, stillTurnID := b.ActiveTurn()
	if !stillActive || stillTurnID != "turn-2" || s.Info().GetStatus() != protocol.AgentWorking {
		t.Fatalf("subagent codex/event settled parent turn: active=%v turnID=%q status=%q", stillActive, stillTurnID, s.Info().GetStatus())
	}

	res := d.abortCodexTurn(t.Context(), s, b, codexbridge.AbortOptions{GracePeriod: time.Second})
	if !res.HadActiveTurn || !res.Aborted || res.ForcedRestart {
		t.Fatalf("turn-2 abort result = %+v, want graceful abort", res)
	}
	waitFor(t, "turn-2 status did not settle to idle", func() bool {
		return s.Info().GetStatus() == protocol.AgentIdle
	})
	mu.Lock()
	gotInterrupts := slices.Clone(interrupts)
	mu.Unlock()
	if len(gotInterrupts) != 2 || gotInterrupts[0].TurnID != "turn-1" || gotInterrupts[1].TurnID != "turn-2" {
		t.Fatalf("interrupts = %+v, want [turn-1, turn-2]", gotInterrupts)
	}

	// 3. When idle (no active turn), abortCodexTurn reports HadActiveTurn=false.
	idleRes := d.abortCodexTurn(t.Context(), s, b, codexbridge.AbortOptions{GracePeriod: 100 * time.Millisecond})
	if idleRes.HadActiveTurn || idleRes.Aborted || idleRes.ForcedRestart {
		t.Fatalf("idle abort result = %+v, want empty", idleRes)
	}
}

func TestCodexAbortPendingApprovalDeniedFirst(t *testing.T) {
	mock := startCodexWithoutRollout(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "turn/interrupt" {
			reply(map[string]any{"id": id, "result": map[string]any{}})
		}
	})
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "codex-abort-ap", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)
	d.approvals.watch(true)

	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-ap", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	mock.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-ap",
		"turn":     map[string]any{"id": "turn-ap", "status": "inProgress"},
	})
	waitFor(t, "turn-ap not working", func() bool {
		return s.Info().GetStatus() == protocol.AgentWorking
	})

	hookSeq := time.Now().UnixNano() + int64(time.Second)
	s.ReportStatus(protocol.AgentWaiting, hookSeq)
	replyCh := make(chan hookReply, 1)
	go func() {
		replyCh <- d.approvals.ask(t.Context(), s, "codex", agent.Event{Tool: "Bash", Input: json.RawMessage(`{"command":"sleep 99"}`)}, hookSeq)
	}()
	waitFor(t, "approval never became pending", func() bool {
		return s.Info().GetApproval() != nil
	})

	forceOff := false
	res := d.abortCodexTurn(t.Context(), s, b, codexbridge.AbortOptions{
		GracePeriod:           60 * time.Millisecond,
		ForceRestartOnTimeout: &forceOff,
	})
	if !res.HadActiveTurn {
		t.Fatalf("expected HadActiveTurn=true, got %+v", res)
	}
	select {
	case rep := <-replyCh:
		if rep.Decision != protocol.DecisionDeny {
			t.Fatalf("approval decision = %q, want deny", rep.Decision)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending approval was not denied on abort")
	}
}

func TestCodexAbortTimeoutTriggersForceRestartResumeAndPTYRespawn(t *testing.T) {
	origGrace := codexbridge.AbortGracePeriod
	codexbridge.AbortGracePeriod = 80 * time.Millisecond
	t.Cleanup(func() { codexbridge.AbortGracePeriod = origGrace })

	// Server 1: wedged — acknowledges or ignores turn/interrupt and NEVER sends turn/completed.
	var int1Count atomic.Int32
	srv1 := startCodexWithoutRollout(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		if method == "turn/interrupt" {
			int1Count.Add(1)
			// Intentionally do not respond or emit turn/completed to simulate a wedged server.
		}
	})

	// Server 2: fresh restarted server — handles thread/resume and subsequent turns/deliveries.
	var mu2 sync.Mutex
	var resumedIDs []string
	var delivered2 []string
	srv2 := startCodexWithoutRollout(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/resume":
			var p appserver.ThreadResumeParams
			_ = json.Unmarshal(params, &p)
			mu2.Lock()
			resumedIDs = append(resumedIDs, p.ThreadID)
			mu2.Unlock()
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"thread": map[string]any{"id": p.ThreadID, "path": ""}},
			})
		case "thread/queue/add":
			var p appserver.ThreadQueueAddParams
			_ = json.Unmarshal(params, &p)
			if len(p.Input) > 0 {
				mu2.Lock()
				delivered2 = append(delivered2, p.Input[0].Text)
				mu2.Unlock()
			}
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"queuedSubmission": map[string]any{"id": "q-after-restart"}},
			})
		case "thread/backgroundTerminals/list":
			reply(map[string]any{"id": id, "result": map[string]any{"data": []any{}}})
		}
	})

	client1, err := appserver.DialAppServerWS(t.Context(), srv1.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}

	// Start a real dummy old server process group + socket file to verify cleanup on restart.
	oldCmd := exec.Command(testSleepCommand()[0], testSleepCommand()[1:]...)
	codexbridge.ConfigureServerCmd(oldCmd)
	if err := oldCmd.Start(); err != nil {
		t.Fatal(err)
	}
	oldExited := make(chan struct{})
	go func() {
		_ = oldCmd.Wait()
		close(oldExited)
	}()
	oldSock := filepath.Join(t.TempDir(), "old-codex.sock")
	if err := os.WriteFile(oldSock, []byte("sock"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := session.Start(session.Spec{
		ID: "codex-force-1", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
		Command: testSleepCommand(), Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	oldPTYPID := s.PID()
	sub := s.Subscribe()
	defer sub.Close()
	reattachedSeen := make(chan struct{}, 1)
	go func() {
		var buf strings.Builder
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for {
			chunk, ok := sub.Next(ctx)
			if !ok {
				return
			}
			buf.Write(chunk)
			if strings.Contains(buf.String(), "reattached-tui") {
				select {
				case reattachedSeen <- struct{}{}:
				default:
				}
				return
			}
		}
	}()

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)

	s.SetConversation("th-wedged", "")
	b := codexbridge.NewBridge(t.Context(), s.ID(), client1, oldCmd, oldExited, func() { _ = os.Remove(oldSock) })
	b.SetThread("th-wedged", true)
	var restartCount atomic.Int32
	b.SetRestartServer(func(ctx context.Context, prevThreadID string, _ codexbridge.RestartOverrides) (*codexbridge.RestartOutcome, error) {
		restartCount.Add(1)
		c2, err := appserver.DialAppServerWS(ctx, srv2.wsURL(), "")
		if err != nil {
			return nil, err
		}
		res, err := codexbridge.ResumeThread(ctx, c2, appserver.ThreadResumeParams{ThreadID: prevThreadID, ExcludeTurns: true})
		if err != nil {
			_ = c2.Close()
			return nil, err
		}
		tuiCmd := testSleepCommand()
		if runtime.GOOS != "windows" {
			tuiCmd = []string{"sh", "-c", "printf 'reattached-tui'; sleep 30"}
		}
		return &codexbridge.RestartOutcome{
			Client:        c2,
			ThreadID:      res.Thread.ID,
			ResumedThread: true,
			TUICmd:        tuiCmd,
		}, nil
	})
	d.attachCodexBridge(s, b)
	defer b.Close()

	// Start wedged turn with live streaming blocks + background task.
	srv1.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-wedged",
		"turn":     map[string]any{"id": "turn-wedged", "status": "inProgress"},
	})
	srv1.sendNotification(t, "item/started", map[string]any{
		"threadId": "th-wedged", "turnId": "turn-wedged",
		"item": map[string]any{"type": "commandExecution", "id": "cmd-1", "command": "sleep 9999"},
	})
	bgEpoch := b.TaskEpoch()
	s.ReportBridgeTasks("th-wedged", bgEpoch, []*protocol.BackgroundTask{{Id: "bg-1", Command: "old-bg", Running: true}})
	waitFor(t, "wedged turn state not established", func() bool {
		return s.Info().GetStatus() == protocol.AgentWorking && len(d.live.blocks(liveKey(s.ID(), ""))) == 1
	})

	// Trigger interrupt via handleSend("\x1b").
	st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleSend(t.Context(), st, env)
	}, protocol.TypeSend, &protocol.Send{SessionId: s.ID(), Keys: []byte("\x1b")})
	env, err := st.Recv()
	if err != nil || env.Type() != protocol.TypeSessionInfo {
		t.Fatalf("handleSend reply = %v, %v", env, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("handleSend err: %v", err)
	}

	if int1Count.Load() != 1 {
		t.Fatalf("turn/interrupt calls on server 1 = %d, want 1", int1Count.Load())
	}
	if restartCount.Load() != 1 {
		t.Fatalf("restart calls = %d, want 1", restartCount.Load())
	}
	// Old server process and socket file cleaned up.
	select {
	case <-oldExited:
	case <-time.After(3 * time.Second):
		t.Fatal("old app-server process was not terminated")
	}
	if _, err := os.Stat(oldSock); !os.IsNotExist(err) {
		t.Fatalf("old socket file was not removed: %v", err)
	}
	// Old client disconnected.
	select {
	case <-client1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("old AppServerClient was not closed")
	}
	// Thread resumed on server 2.
	mu2.Lock()
	gotResumed := slices.Clone(resumedIDs)
	mu2.Unlock()
	if !slices.Equal(gotResumed, []string{"th-wedged"}) {
		t.Fatalf("resumed thread IDs = %v, want [th-wedged]", gotResumed)
	}
	// Session UI state: not stuck in working, live blocks cleared, tasks cleared, notice posted, PTY alive & respawned.
	info := s.Info()
	if info.GetState() != protocol.StateRunning {
		t.Fatalf("session state = %q, want running", info.GetState())
	}
	if info.GetStatus() != protocol.AgentIdle {
		t.Fatalf("session status = %q, want idle", info.GetStatus())
	}
	if len(d.live.blocks(liveKey(s.ID(), ""))) != 0 {
		t.Fatalf("live blocks not cleared after force restart: %+v", d.live.blocks(liveKey(s.ID(), "")))
	}
	if len(info.GetTasks()) != 0 {
		t.Fatalf("stale tasks not cleared after force restart: %+v", info.GetTasks())
	}
	if !strings.Contains(info.GetNotice().GetBody(), "restarted and the previous thread was resumed") {
		t.Fatalf("unexpected recovery notice: %+v", info.GetNotice())
	}
	if s.PID() == oldPTYPID {
		t.Fatalf("session PTY PID did not change after restart (%d)", oldPTYPID)
	}
	if runtime.GOOS != "windows" {
		select {
		case <-reattachedSeen:
		case <-time.After(3 * time.Second):
			t.Fatal("subscriber did not receive respawned PTY output")
		}
	}
	if d.codexBridge(s.ID()) != b {
		t.Fatal("codexBridge was unexpectedly unregistered after restart")
	}

	// Post-restart health: server 2 notifications & new prompt delivery work cleanly.
	srv2.sendNotification(t, "turn/started", map[string]any{
		"threadId": "th-wedged",
		"turn":     map[string]any{"id": "turn-after", "status": "inProgress"},
	})
	srv2.sendNotification(t, "item/agentMessage/delta", map[string]any{
		"threadId": "th-wedged", "turnId": "turn-after", "itemId": "m-after", "delta": "recovered!",
	})
	waitFor(t, "post-restart delta not received", func() bool {
		blocks := d.live.blocks(liveKey(s.ID(), ""))
		return s.Info().GetStatus() == protocol.AgentWorking && len(blocks) == 1 && blocks[0].GetText() == "recovered!"
	})
	srv2.sendNotification(t, "turn/completed", map[string]any{
		"threadId": "th-wedged",
		"turn":     map[string]any{"id": "turn-after", "status": "completed"},
	})
	waitFor(t, "post-restart turn did not complete", func() bool {
		return s.Info().GetStatus() == protocol.AgentDone
	})

	if !d.deliverViaCodexBridge(t.Context(), s.ID(), "next prompt") {
		t.Fatal("post-restart deliverViaCodexBridge failed")
	}
	mu2.Lock()
	gotDelivered := slices.Clone(delivered2)
	mu2.Unlock()
	if !slices.Equal(gotDelivered, []string{"next prompt"}) {
		t.Fatalf("post-restart delivered = %v, want [next prompt]", gotDelivered)
	}
}

func TestCodexAbortIdleFallsBackToPTYAndDiscoversTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh to capture PTY Escape")
	}
	dir := t.TempDir()
	ptyOut := filepath.Join(dir, "esc.out")
	s, err := session.Start(session.Spec{
		ID: "codex-idle-esc", NodeID: "test-node", Agent: "codex", Project: dir,
		Command: []string{"sh", "-c", `stty raw -echo; dd bs=1 count=1 of=esc.out 2>/dev/null; sleep 30`},
		Cols:    80, Rows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var mu sync.Mutex
	var gotInterrupt appserver.TurnInterruptParams
	var srv *mockCodexWSServer
	srv = startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/turns/list":
			reply(map[string]any{
				"id": id,
				"result": map[string]any{"data": []map[string]any{
					{"id": "turn-discovered", "status": "inProgress"},
					{"id": "turn-old", "status": "completed"},
				}},
			})
		case "turn/interrupt":
			var p appserver.TurnInterruptParams
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			gotInterrupt = p
			mu.Unlock()
			reply(map[string]any{"id": id, "result": map[string]any{}})
			go srv.sendNotification(t, "turn/completed", map[string]any{
				"threadId": "th-disc",
				"turn":     map[string]any{"id": p.TurnID, "status": "interrupted"},
			})
		}
	})

	client, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.sessions.add(s)
	b := codexbridge.NewBridge(t.Context(), s.ID(), client, nil, nil, nil)
	b.SetThread("th-disc", true)
	d.attachCodexBridge(s, b)
	defer b.Close()

	// 1. When idle (no active turn), Escape via handleSend falls back to PTY.
	st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleSend(t.Context(), st, env)
	}, protocol.TypeSend, &protocol.Send{SessionId: s.ID(), Keys: []byte("\x1b")})
	if env, err := st.Recv(); err != nil || env.Type() != protocol.TypeSessionInfo {
		t.Fatalf("idle handleSend reply = %v, %v", env, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("idle handleSend err: %v", err)
	}
	waitFor(t, "idle Escape never reached PTY", func() bool {
		raw, _ := os.ReadFile(ptyOut)
		return string(raw) == "\x1b"
	})

	// 2. When working without a prior turn/started notification, abort discovers
	// the inProgress turn in the thread and sends turn/interrupt for it.
	s.SetStatus(protocol.AgentWorking)
	res := d.abortCodexTurn(t.Context(), s, b, codexbridge.AbortOptions{GracePeriod: time.Second})
	if !res.HadActiveTurn || !res.Aborted || res.ForcedRestart {
		t.Fatalf("discovered-turn abort = %+v, want graceful abort", res)
	}
	mu.Lock()
	got := gotInterrupt
	mu.Unlock()
	if got.ThreadID != "th-disc" || got.TurnID != "turn-discovered" {
		t.Fatalf("discovered TurnInterrupt = %+v, want th-disc / turn-discovered", got)
	}
}

func TestCodexBridgeFastModeEndToEnd(t *testing.T) {
	t.Run("unsupported agent rejects fast_mode configure", func(t *testing.T) {
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		s, err := session.Start(session.Spec{
			ID: "agy-no-fast", NodeID: "test-node", Agent: "agy", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		d.sessions.add(s)

		if s.Info().GetControls().GetFastMode() {
			t.Fatalf("agy session should not advertise Controls.FastMode")
		}
		_, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
			return d.handleConfigureAgent(t.Context(), st, env)
		}, protocol.TypeConfigureAgent, &protocol.ConfigureAgent{
			SessionId: s.ID(),
			FastMode:  new(true),
		})
		if err := <-done; err == nil || !strings.Contains(err.Error(), "does not support fast mode") {
			t.Fatalf("expected unsupported fast mode error, got %v", err)
		}
	})

	t.Run("claude session advertises and toggles fast_mode", func(t *testing.T) {
		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		s, err := session.Start(session.Spec{
			ID: "claude-fast", NodeID: "test-node", Agent: "claude", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		d.sessions.add(s)

		if !s.Info().GetControls().GetFastMode() {
			t.Fatalf("claude session should advertise Controls.FastMode")
		}
		st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
			return d.handleConfigureAgent(t.Context(), st, env)
		}, protocol.TypeConfigureAgent, &protocol.ConfigureAgent{
			SessionId: s.ID(),
			FastMode:  new(true),
		})
		env, err := st.Recv()
		if err != nil || env.Type() != protocol.TypeSessionInfo {
			t.Fatalf("claude enable reply = %v, %v", env, err)
		}
		if err := <-done; err != nil {
			t.Fatalf("claude fast mode enable failed: %v", err)
		}
		if !env.GetSessionInfo().GetFastMode() || !s.Info().GetFastMode() {
			t.Fatalf("expected claude fast mode enabled, info=%v session=%v", env.GetSessionInfo().GetFastMode(), s.Info().GetFastMode())
		}

		st, done = ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
			return d.handleConfigureAgent(t.Context(), st, env)
		}, protocol.TypeConfigureAgent, &protocol.ConfigureAgent{
			SessionId: s.ID(),
			FastMode:  new(false),
		})
		env, err = st.Recv()
		if err != nil || env.Type() != protocol.TypeSessionInfo {
			t.Fatalf("claude disable reply = %v, %v", env, err)
		}
		if err := <-done; err != nil {
			t.Fatalf("claude fast mode disable failed: %v", err)
		}
		if env.GetSessionInfo().GetFastMode() || s.Info().GetFastMode() {
			t.Fatalf("expected claude fast mode disabled, info=%v session=%v", env.GetSessionInfo().GetFastMode(), s.Info().GetFastMode())
		}
	})

	t.Run("idle toggle uses thread/resume and never mutates global config", func(t *testing.T) {
		var mu sync.Mutex
		var resumeTiers []string
		var wroteGlobalConfig bool

		mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
			switch method {
			case "config/value/write":
				mu.Lock()
				wroteGlobalConfig = true
				mu.Unlock()
				reply(map[string]any{"id": id, "result": map[string]any{}})
			case "thread/resume":
				var p appserver.ThreadResumeParams
				_ = json.Unmarshal(params, &p)
				mu.Lock()
				resumeTiers = append(resumeTiers, p.ServiceTier)
				mu.Unlock()
				retTier := "default"
				if p.ServiceTier == "fast" {
					retTier = "priority"
				}
				reply(map[string]any{
					"id": id,
					"result": map[string]any{
						"thread":      map[string]any{"id": p.ThreadID},
						"serviceTier": retTier,
					},
				})
			}
		})

		wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
		if err != nil {
			t.Fatal(err)
		}
		s, err := session.Start(session.Spec{
			ID: "codex-fast-idle", NodeID: "test-node", Agent: "codex", Project: t.TempDir(),
			Command: testSleepCommand(), Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		d.sessions.add(s)

		b := codexbridge.NewBridge(t.Context(), s.ID(), wsClient, nil, nil, nil)
		b.SetThread("th-idle", true)
		d.attachCodexBridge(s, b)
		defer b.Close()

		if info := s.Info(); !info.GetControls().GetFastMode() || info.GetFastMode() {
			t.Fatalf("after attach: controls=%v fastMode=%v", info.GetControls(), info.GetFastMode())
		}

		// Enable Fast Mode via handleConfigureAgent.
		st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
			return d.handleConfigureAgent(t.Context(), st, env)
		}, protocol.TypeConfigureAgent, &protocol.ConfigureAgent{
			SessionId: s.ID(),
			FastMode:  new(true),
		})
		env, err := st.Recv()
		if err != nil || env.Type() != protocol.TypeSessionInfo {
			t.Fatalf("enable fast mode reply = %v, %v", env, err)
		}
		if err := <-done; err != nil {
			t.Fatalf("enable handler err: %v", err)
		}
		if !env.GetSessionInfo().GetFastMode() || !env.GetSessionInfo().GetControls().GetFastMode() {
			t.Fatalf("SessionInfo after enable: fast=%v controls=%v", env.GetSessionInfo().GetFastMode(), env.GetSessionInfo().GetControls())
		}
		if rep := s.Reported(); rep == nil || rep.FastMode == nil || !rep.GetFastMode() {
			t.Fatalf("s.Reported() after enable = %v, want FastMode=true", rep)
		}

		// Disable Fast Mode via handleConfigureAgent.
		st, done = ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
			return d.handleConfigureAgent(t.Context(), st, env)
		}, protocol.TypeConfigureAgent, &protocol.ConfigureAgent{
			SessionId: s.ID(),
			FastMode:  new(false),
		})
		env, err = st.Recv()
		if err != nil || env.Type() != protocol.TypeSessionInfo {
			t.Fatalf("disable fast mode reply = %v, %v", env, err)
		}
		if err := <-done; err != nil {
			t.Fatalf("disable handler err: %v", err)
		}
		if env.GetSessionInfo().GetFastMode() {
			t.Fatalf("SessionInfo after disable still has FastMode=true")
		}
		if rep := s.Reported(); rep == nil || rep.FastMode == nil || rep.GetFastMode() {
			t.Fatalf("s.Reported() after disable = %v, want FastMode=false", rep)
		}

		mu.Lock()
		defer mu.Unlock()
		if wroteGlobalConfig {
			t.Fatal("fast mode toggle must not write global Codex config")
		}
		if !slices.Equal(resumeTiers, []string{"fast", "default"}) {
			t.Fatalf("resume serviceTiers = %v, want [fast default]", resumeTiers)
		}
	})

}
