package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func startTestDaemonForGoal(t *testing.T) (*Daemon, *client.Client) {
	t.Helper()
	return startTestDaemonForGoalWithConfig(t, nil)
}

func startTestDaemonForGoalWithConfig(t *testing.T, mutate func(*config.Config)) (*Daemon, *client.Client) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	cfg := config.Default()
	cfg.P2P.Disabled = true
	if mutate != nil {
		mutate(cfg)
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	c, err := client.Dial(t.Context(), d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return d, c
}

func TestCodexBridgeGoalNotificationsSubagentIsolationAndRPCs(t *testing.T) {
	var mu sync.Mutex
	var lastSetObj string
	var clearCount int
	unsupported := false

	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, params json.RawMessage, reply func(any)) {
		switch method {
		case "thread/goal/set":
			mu.Lock()
			unsup := unsupported
			mu.Unlock()
			if unsup {
				reply(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32601, "message": "method not found"},
				})
				return
			}
			var p appserver.ThreadGoalSetParams
			_ = json.Unmarshal(params, &p)
			obj := ""
			if p.Objective != nil {
				obj = *p.Objective
			}
			mu.Lock()
			lastSetObj = obj
			mu.Unlock()
			reply(map[string]any{
				"id": id,
				"result": map[string]any{
					"goal": map[string]any{
						"threadId":  p.ThreadID,
						"objective": obj,
						"status":    "active",
						"updatedAt": 1781680099,
					},
				},
			})
		case "thread/goal/clear":
			mu.Lock()
			clearCount++
			mu.Unlock()
			reply(map[string]any{
				"id":     id,
				"result": map[string]any{"cleared": true},
			})
		}
	})

	d, cli := startTestDaemonForGoal(t)

	s, err := session.Start(session.Spec{
		ID:       "codex-goal-sess",
		NodeID:   d.config().NodeID,
		Agent:    "codex",
		Project:  t.TempDir(),
		Command:  testSleepCommand(),
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)

	wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	b := codexbridge.NewBridge(d.ctx, s.ID(), wsClient, nil, nil, nil)
	b.SetThread("thread-parent", true)
	d.attachCodexBridge(s, b)
	t.Cleanup(b.Close)

	// 1. Parent thread goal notification updates SessionInfo.Goal.
	mock.sendNotification(t, "thread/goal/updated", map[string]any{
		"threadId": "thread-parent",
		"goal": map[string]any{
			"threadId":  "thread-parent",
			"objective": "ship unified goals",
			"status":    "paused",
			"updatedAt": 1781680010,
		},
	})
	waitUntil(t, 2*time.Second, func() bool {
		g := s.Info().GetGoal()
		return g != nil && g.GetStatus() == protocol.GoalActive && g.GetText() == "ship unified goals" && g.GetProviderStatus() == "paused"
	}, "parent goal update not applied")

	// 2. Subagent / other-thread goal notifications must NOT hijack parent goal state.
	mock.sendNotification(t, "thread/goal/updated", map[string]any{
		"threadId": "thread-subagent",
		"goal": map[string]any{
			"threadId":  "thread-subagent",
			"objective": "subagent goal hijack",
			"status":    "active",
			"updatedAt": 1781680020,
		},
	})
	mock.sendNotification(t, "thread/goal/cleared", map[string]any{
		"threadId": "thread-subagent",
	})
	// Wait briefly and ensure another valid notification settles after the ignored ones.
	mock.sendNotification(t, "thread/goal/updated", map[string]any{
		"threadId": "thread-parent",
		"goal": map[string]any{
			"threadId":  "thread-parent",
			"objective": "ship unified goals",
			"status":    "active",
			"updatedAt": 1781680021,
		},
	})
	waitUntil(t, 2*time.Second, func() bool {
		g := s.Info().GetGoal()
		return g != nil && g.GetProviderStatus() == "active" && g.GetText() == "ship unified goals"
	}, "parent goal was clobbered by subagent notification")

	// 3. GoalAction edit via client RPC invokes thread/goal/set and updates SessionInfo.
	info, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionEdit,
		Objective: "ship unified goals v2",
	})
	if err != nil {
		t.Fatalf("GoalAction edit: %v", err)
	}
	if info.GetGoal().GetText() != "ship unified goals v2" || !info.GetGoal().GetCanEdit() || !info.GetGoal().GetCanClear() {
		t.Fatalf("unexpected goal after edit: %v", info.GetGoal())
	}
	mu.Lock()
	if lastSetObj != "ship unified goals v2" {
		t.Fatalf("server saw objective %q", lastSetObj)
	}
	mu.Unlock()

	// 4. GoalAction clear via client RPC invokes thread/goal/clear.
	info, err = cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionClear,
	})
	if err != nil {
		t.Fatalf("GoalAction clear: %v", err)
	}
	if info.GetGoal().GetStatus() != protocol.GoalInactive || info.GetGoal().GetReason() != protocol.GoalReasonCleared {
		t.Fatalf("unexpected goal after clear: %v", info.GetGoal())
	}
	mu.Lock()
	if clearCount != 1 {
		t.Fatalf("clearCount = %d, want 1", clearCount)
	}
	mu.Unlock()

	// 5. Unsupported Codex version (-32601) returns CodeUnsupported and disables CanEdit/CanClear.
	mock.sendNotification(t, "thread/goal/updated", map[string]any{
		"threadId": "thread-parent",
		"goal": map[string]any{
			"threadId":  "thread-parent",
			"objective": "active before unsupported",
			"status":    "active",
			"updatedAt": 1781680100,
		},
	})
	waitUntil(t, 2*time.Second, func() bool {
		return s.Info().GetGoal().GetText() == "active before unsupported"
	}, "goal did not become active")

	mu.Lock()
	unsupported = true
	mu.Unlock()
	_, err = cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionEdit,
		Objective: "fail unsupported",
	})
	if !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("expected CodeUnsupported, got %v", err)
	}
	if g := s.Info().GetGoal(); g.GetCanEdit() || g.GetCanClear() {
		t.Fatalf("expected CanEdit/CanClear disabled after unsupported error, got %v", g)
	}

	// 6. Switching to a new top-level thread clears the previous thread's goal.
	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{"id": "thread-new"},
	})
	waitUntil(t, 2*time.Second, func() bool {
		return s.Info().GetGoal() == nil
	}, "switching thread did not clear old goal")
}

func TestCodexBridgeGoalSurvivesConversationBindingAndThreadSwitch(t *testing.T) {
	mock := startMockCodexWSServer(t, nil)
	d, _ := startTestDaemonForGoal(t)

	project := t.TempDir()
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	rollout1 := writeFakeCodexRollout(t, codexHome, "thread-first", project)
	rollout2 := writeFakeCodexRollout(t, codexHome, "thread-second", project)

	s, err := session.Start(session.Spec{
		ID:       "codex-bind-goal-sess",
		NodeID:   d.config().NodeID,
		Agent:    "codex",
		Project:  project,
		Command:  testSleepCommand(),
		Env:      map[string]string{"CODEX_HOME": codexHome},
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:    s.ID(),
		Def:   sessionstore.Definition{NodeID: s.Info().GetNodeId(), Agent: "codex"},
		Place: sessionstore.Place{Project: project},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, s)

	wsClient, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	b := codexbridge.NewBridge(d.ctx, s.ID(), wsClient, nil, nil, nil)
	b.SetThread("thread-first", true)
	d.attachCodexBridge(s, b)
	t.Cleanup(b.Close)

	// 1. Goal arrives on a brand-new session before conversationID is bound,
	//    then rollout materializes and binds ("") -> "thread-first": goal must survive.
	mock.sendNotification(t, "thread/goal/updated", map[string]any{
		"threadId": "thread-first",
		"goal": map[string]any{
			"threadId":  "thread-first",
			"objective": "keep goal across initial bind",
			"status":    "active",
			"updatedAt": 1781680200,
		},
	})
	waitUntil(t, 2*time.Second, func() bool {
		return s.Info().GetGoal().GetText() == "keep goal across initial bind"
	}, "initial goal not observed before bind")

	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{"id": "thread-first", "path": rollout1},
	})
	waitUntil(t, 2*time.Second, func() bool {
		return s.Info().GetConversationId() == "thread-first"
	}, "thread-first rollout did not bind")
	if got := s.Info().GetGoal(); got == nil || got.GetText() != "keep goal across initial bind" {
		t.Fatalf("initial bind wiped active goal: %v", got)
	}

	// 2. Switching to thread-second carrying a goal + rollout path binds thread-second
	//    immediately after reporting its goal: goal for thread-second must survive.
	mock.sendNotification(t, "thread/started", map[string]any{
		"thread": map[string]any{
			"id":   "thread-second",
			"path": rollout2,
			"goal": map[string]any{
				"threadId":  "thread-second",
				"objective": "second thread goal",
				"status":    "active",
				"updatedAt": 1781680300,
			},
		},
	})
	waitUntil(t, 2*time.Second, func() bool {
		return s.Info().GetConversationId() == "thread-second"
	}, "thread-second rollout did not bind")
	if got := s.Info().GetGoal(); got == nil || got.GetText() != "second thread goal" || got.GetSourceSessionId() != "thread-second" {
		t.Fatalf("thread switch bind wiped goal for thread-second: %v", got)
	}
}

func TestClaudeGoalTranscriptTrackingAndActionControl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PTY fixture")
	}
	prevWait, prevPoll := claudeGoalConfirmWait, claudeGoalConfirmPoll
	// The fake agent below confirms as soon as it reads each command, so a
	// long wait costs nothing and keeps a loaded machine from timing out.
	claudeGoalConfirmWait = 10 * time.Second
	claudeGoalConfirmPoll = 20 * time.Millisecond
	t.Cleanup(func() {
		claudeGoalConfirmWait, claudeGoalConfirmPoll = prevWait, prevPoll
	})

	d, cli := startTestDaemonForGoal(t)

	project := t.TempDir()
	claudeDir := filepath.Join(t.TempDir(), "claude-config")
	logDir := filepath.Join(claudeDir, "projects", "test-proj")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	convID := "11111111-2222-3333-4444-555555555555"
	logPath := filepath.Join(logDir, convID+".jsonl")
	if err := os.WriteFile(logPath, []byte(
		`{"type":"user","sessionId":"`+convID+`","cwd":`+jsonQuote(project)+`,"message":{"role":"user","content":"start"}}`+"\n"+
			`{"type":"attachment","isSidechain":false,"uuid":"rev-1","sessionId":"`+convID+`","timestamp":"2026-06-19T14:38:48.095Z","attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":"keep tests green"}}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	// PTY process captures whatever slash commands are typed into stdin into cmdLog.
	cmdLog := filepath.Join(t.TempDir(), "stdin.log")
	s, err := session.Start(session.Spec{
		ID:       "claude-goal-sess",
		NodeID:   d.config().NodeID,
		Agent:    "claude",
		Project:  project,
		Command:  []string{"sh", "-c", "stty -echo 2>/dev/null; cat > " + cmdLog},
		Env:      map[string]string{"CLAUDE_CONFIG_DIR": claudeDir},
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation(convID, logPath)
	d.sessions.add(s)
	d.trackConversation(s)

	// Refresh activity reads the initial active goal with CanEdit & CanClear.
	d.refreshActivity(s)
	g := s.Info().GetGoal()
	if g == nil || g.GetStatus() != protocol.GoalActive || g.GetText() != "keep tests green" || !g.GetCanEdit() || !g.GetCanClear() {
		t.Fatalf("unexpected initial Claude goal: %v", g)
	}

	// 1. Refuse goal action while Claude is working (not at prompt).
	s.SetStatus(protocol.AgentWorking)
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionClear,
	}); err == nil || !strings.Contains(err.Error(), "idle at its prompt") {
		t.Fatalf("expected busy/prompt readiness rejection, got %v", err)
	}

	// 2. Reject invalid actions and empty objectives.
	s.SetStatus(protocol.AgentIdle)
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    "stop",
	}); err == nil {
		t.Fatal("expected unsupported action error")
	}
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionEdit,
		Objective: "   ",
	}); err == nil {
		t.Fatal("expected empty objective error")
	}

	// confirmWhenRead plays Claude: once cmd has reached the PTY's reader
	// (cat copies each submitted line to cmdLog), it appends the goal_status
	// line that the command makes Claude write. Tying the confirmation to the
	// input, not to a timer, means a GoalAction returns only after its
	// command was read, so no command is still unread when the test closes
	// the session.
	confirmWhenRead := func(cmd, line string) {
		go func() {
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				if raw, _ := os.ReadFile(cmdLog); strings.Contains(string(raw), cmd) {
					break
				}
				select {
				case <-t.Context().Done():
					return
				case <-tick.C:
				}
			}
			f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return
			}
			_, _ = f.WriteString(line + "\n")
			_ = f.Close()
		}()
	}

	// 3. Edit goal at idle prompt submits `/goal ...` and observes transcript confirmation.
	confirmWhenRead("/goal refactor parser cleanly",
		`{"type":"attachment","isSidechain":false,"uuid":"rev-2","sessionId":"`+convID+`","timestamp":"2026-06-19T14:39:00.000Z","attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":"refactor parser cleanly"}}`)
	updated, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionEdit,
		Objective: "refactor parser\ncleanly",
	})
	if err != nil {
		t.Fatalf("Claude GoalAction edit: %v", err)
	}
	if updated.GetGoal().GetText() != "refactor parser cleanly" || updated.GetGoal().GetSourceRevision() != "rev-2" {
		t.Fatalf("unexpected goal after edit: %v", updated.GetGoal())
	}

	// 4. Clear goal at idle prompt submits `/goal clear` and observes cleared sentinel.
	confirmWhenRead("/goal clear",
		`{"type":"attachment","isSidechain":false,"uuid":"rev-3","sessionId":"`+convID+`","timestamp":"2026-06-19T14:40:00.000Z","attachment":{"type":"goal_status","met":true,"sentinel":true,"condition":"refactor parser cleanly"}}`)
	cleared, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionClear,
	})
	if err != nil {
		t.Fatalf("Claude GoalAction clear: %v", err)
	}
	if cleared.GetGoal().GetStatus() != protocol.GoalInactive || cleared.GetGoal().GetReason() != protocol.GoalReasonCleared {
		t.Fatalf("unexpected goal after clear: %v", cleared.GetGoal())
	}

	// 5. Clearing again with no active goal is rejected.
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionClear,
	}); err == nil || !strings.Contains(err.Error(), "no active goal") {
		t.Fatalf("expected no active goal error, got %v", err)
	}

	// Verify exact slash commands written to Claude's PTY.
	_ = s.Close()
	raw, err := os.ReadFile(cmdLog)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.Contains(got, "/goal refactor parser cleanly") || !strings.Contains(got, "/goal clear") {
		t.Fatalf("expected `/goal refactor parser cleanly` and `/goal clear` in PTY input, got %q", got)
	}
}

func TestGoalActionRejectsUnsupportedAgentsAndUnbridgedCodex(t *testing.T) {
	d, cli := startTestDaemonForGoal(t)

	for _, tc := range []struct {
		id    string
		agent string
	}{
		{id: "shell-goal-sess", agent: "shell"},
		{id: "codex-pty-only", agent: "codex"},
	} {
		s, err := session.Start(session.Spec{
			ID:      tc.id,
			NodeID:  d.config().NodeID,
			Agent:   tc.agent,
			Project: t.TempDir(),
			Command: testSleepCommand(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		d.sessions.add(s)

		_, err = cli.GoalAction(t.Context(), &protocol.GoalAction{
			SessionId: s.ID(),
			Action:    protocol.GoalActionSet,
			Objective: "do something",
		})
		if !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("%s: expected CodeUnsupported, got %v", tc.agent, err)
		}
	}
}

func TestAgyGoalTrackingSetterOnlyAndRejectsEditClear(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PTY fixture")
	}
	prevWait, prevPoll := claudeGoalConfirmWait, claudeGoalConfirmPoll
	claudeGoalConfirmWait = 5 * time.Second
	claudeGoalConfirmPoll = 20 * time.Millisecond
	t.Cleanup(func() {
		claudeGoalConfirmWait, claudeGoalConfirmPoll = prevWait, prevPoll
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	d, cli := startTestDaemonForGoal(t)

	convID := "44444444-5555-6666-7777-888888888888"
	logPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-07T01:00:00Z","content":"<USER_REQUEST>\nhello\n</USER_REQUEST>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmdLog := filepath.Join(t.TempDir(), "agy-stdin.log")
	s, err := session.Start(session.Spec{
		ID:       "agy-goal-sess",
		NodeID:   d.config().NodeID,
		Agent:    "agy",
		Project:  t.TempDir(),
		Command:  []string{"sh", "-c", "stty -echo 2>/dev/null; cat > " + cmdLog},
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation(convID, logPath)
	s.SetStatus(protocol.AgentIdle)
	d.sessions.add(s)
	d.trackConversation(s)

	// Confirm transcript line once `/goal ship agy goals` reaches PTY stdin.
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if raw, _ := os.ReadFile(cmdLog); strings.Contains(string(raw), "/goal ship agy goals") {
				f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
				if err == nil {
					_, _ = f.WriteString(`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-07T01:01:00Z","content":"<USER_REQUEST>\n/goal ship agy goals\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n/goal is a [Slash Command]:\n</ADDITIONAL_METADATA>"}` + "\n")
					_ = f.Close()
				}
				return
			}
			select {
			case <-t.Context().Done():
				return
			case <-tick.C:
			}
		}
	}()

	// 1. GoalAction set succeeds on agy and produces CanEdit=false, CanClear=false.
	updated, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionSet,
		Objective: "ship agy goals",
	})
	if err != nil {
		t.Fatalf("agy GoalAction set: %v", err)
	}
	g := updated.GetGoal()
	if !g.Active() || g.GetSource() != "agy" || g.GetText() != "ship agy goals" {
		t.Fatalf("unexpected agy goal after set: %+v", g)
	}
	if g.GetCanEdit() || g.GetCanClear() {
		t.Fatalf("agy active goal must have CanEdit=false, CanClear=false; got %+v", g)
	}

	// 2. Edit and Clear are cleanly rejected with CodeUnsupported on agy.
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionEdit,
		Objective: "cannot edit",
	}); !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("agy GoalAction edit err = %v, want CodeUnsupported", err)
	}
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: s.ID(),
		Action:    protocol.GoalActionClear,
	}); !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("agy GoalAction clear err = %v, want CodeUnsupported", err)
	}
}

func TestCapGoalAndGoalActionBackendEnforcement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PTY fixture")
	}

	d, cli := startTestDaemonForGoal(t)
	nodeID := d.config().NodeID

	// 1. Verify computeDynamicSessionCaps advertises CapGoal ONLY when the actual backend supports goals.
	defaultAgents := d.agents()
	wrapperAgents := map[string]agentspec.Agent{
		"agy":    {Command: []string{"/usr/local/bin/my-agy-wrapper"}},
		"claude": {Command: []string{"/usr/local/bin/my-claude-wrapper"}},
	}
	acpAgents := map[string]agentspec.Agent{
		"agy": {Command: []string{"agy"}, Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: "stdio"}},
	}

	// Start a real Codex bridge on a running Codex session to test live-bridge CapGoal and unsupported downgrade.
	mockCodex := startMockCodexWSServer(t, nil)
	codexSess, err := session.Start(session.Spec{
		ID:      "codex-bridged-cap",
		NodeID:  nodeID,
		Agent:   "codex",
		Project: t.TempDir(),
		Command: testSleepCommand(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = codexSess.Close() })
	d.sessions.add(codexSess)
	wsClient, err := appserver.DialAppServerWS(t.Context(), mockCodex.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	cb := codexbridge.NewBridge(d.ctx, codexSess.ID(), wsClient, nil, nil, nil)
	cb.SetThread("thread-cap", true)
	d.attachCodexBridge(codexSess, cb)
	t.Cleanup(cb.Close)

	for _, tc := range []struct {
		name       string
		info       *protocol.SessionInfo
		saved      *sessionstore.Record
		configured map[string]agentspec.Agent
		wantCap    bool
	}{
		{
			name:       "native_pty_claude_running",
			info:       &protocol.SessionInfo{Id: "c1", NodeId: nodeID, Agent: "claude", State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    true,
		},
		{
			name:       "native_pty_agy_running",
			info:       &protocol.SessionInfo{Id: "a1", NodeId: nodeID, Agent: "agy", State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    true,
		},
		{
			name:       "native_pty_agy_stopped",
			info:       &protocol.SessionInfo{Id: "a-stop", NodeId: nodeID, Agent: "agy", State: protocol.StateStopped},
			configured: defaultAgents,
			wantCap:    false,
		},
		{
			name:       "acp_agy_headless_running",
			info:       &protocol.SessionInfo{Id: "a-acp", NodeId: nodeID, Agent: "agy", Headless: true, Caps: protocol.CapACP, State: protocol.StateRunning},
			saved:      &sessionstore.Record{Conv: sessionstore.Conversation{ACPSessionID: "acp-1"}},
			configured: acpAgents,
			wantCap:    false,
		},
		{
			name:       "acp_claude_headless_running",
			info:       &protocol.SessionInfo{Id: "c-acp", NodeId: nodeID, Agent: "claude", Headless: true, Caps: protocol.CapACP, State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    false,
		},
		{
			name:       "custom_wrapper_agy_running",
			info:       &protocol.SessionInfo{Id: "a-wrap", NodeId: nodeID, Agent: "agy", State: protocol.StateRunning},
			configured: wrapperAgents,
			wantCap:    false,
		},
		{
			name:       "custom_wrapper_claude_running",
			info:       &protocol.SessionInfo{Id: "c-wrap", NodeId: nodeID, Agent: "claude", State: protocol.StateRunning},
			configured: wrapperAgents,
			wantCap:    false,
		},
		{
			name:       "direct_ssh_claude_running",
			info:       &protocol.SessionInfo{Id: "c-ssh", NodeId: "ssh:devbox", Agent: "claude", Caps: protocol.CapDirectSSH, State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    false,
		},
		{
			name:       "codex_unbridged_running",
			info:       &protocol.SessionInfo{Id: "codex-nobridge", NodeId: nodeID, Agent: "codex", State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    false,
		},
		{
			name:       "codex_live_bridge_running",
			info:       codexSess.Info(),
			configured: defaultAgents,
			wantCap:    true,
		},
		{
			name:       "omp_rpc_running",
			info:       &protocol.SessionInfo{Id: "omp-rpc", NodeId: nodeID, Agent: "omp", Headless: true, AgentProtocol: agentspec.ProtocolOMPRPC, State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    true,
		},
		{
			name:       "omp_acp_running",
			info:       &protocol.SessionInfo{Id: "omp-acp", NodeId: nodeID, Agent: "omp", Headless: true, Caps: protocol.CapACP, State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    false,
		},
		{
			name:       "shell_running",
			info:       &protocol.SessionInfo{Id: "sh-1", NodeId: nodeID, Agent: "shell", State: protocol.StateRunning},
			configured: defaultAgents,
			wantCap:    false,
		},
	} {
		t.Run("cap/"+tc.name, func(t *testing.T) {
			got := d.computeDynamicSessionCaps(tc.info, tc.saved, false, tc.configured)&protocol.CapGoal != 0
			if got != tc.wantCap {
				t.Fatalf("CapGoal = %v, want %v", got, tc.wantCap)
			}
		})
	}

	// Once Codex bridge marks goals unsupported, CapGoal must turn off immediately.
	cb.MarkGoalUnsupported(codexSess)
	if got := d.computeDynamicSessionCaps(codexSess.Info(), nil, false, defaultAgents) & protocol.CapGoal; got != 0 {
		t.Fatalf("CapGoal stayed set after Codex markGoalUnsupported: %#x", got)
	}

	// 2. GoalAction{"set"} must reject ACP agy sessions with CodeUnsupported (never typing into a backend).
	acpSess, err := session.StartHeadless(session.Spec{
		ID:       "agy-acp-goal-reject",
		NodeID:   nodeID,
		Agent:    "agy",
		Project:  t.TempDir(),
		Caps:     protocol.CapACP,
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { acpSess.ExitHeadless(0) })
	d.sessions.add(acpSess)
	if _, err := cli.GoalAction(t.Context(), &protocol.GoalAction{
		SessionId: acpSess.ID(),
		Action:    protocol.GoalActionSet,
		Objective: "should be rejected on ACP",
	}); !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("ACP agy GoalAction set err = %v, want CodeUnsupported", err)
	}

	// 3. GoalAction{"set"} must reject custom-wrapper agy & claude sessions with CodeUnsupported
	//    and NEVER type `/goal` into the wrapper's PTY; refreshActivity also clears CanEdit/CanClear.
	wd, wcli := startTestDaemonForGoalWithConfig(t, func(cfg *config.Config) {
		cfg.Agents = wrapperAgents
	})
	wNodeID := wd.config().NodeID

	for _, agentName := range []string{"agy", "claude"} {
		cmdLog := filepath.Join(t.TempDir(), agentName+"-wrapper-stdin.log")
		ws, err := session.Start(session.Spec{
			ID:       agentName + "-wrapper-goal-reject",
			NodeID:   wNodeID,
			Agent:    agentName,
			Project:  t.TempDir(),
			Command:  []string{"sh", "-c", "stty -echo 2>/dev/null; cat > " + cmdLog},
			OnChange: wd.pokeStatus,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		ws.SetStatus(protocol.AgentIdle)
		wd.sessions.add(ws)

		if _, err := wcli.GoalAction(t.Context(), &protocol.GoalAction{
			SessionId: ws.ID(),
			Action:    protocol.GoalActionSet,
			Objective: "do not type into wrapper",
		}); !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("custom-wrapper %s GoalAction set err = %v, want CodeUnsupported", agentName, err)
		}
		_ = ws.Close()
		if raw, _ := os.ReadFile(cmdLog); len(raw) != 0 {
			t.Fatalf("custom-wrapper %s unexpectedly received PTY input: %q", agentName, string(raw))
		}
	}

	// Verify refreshActivity leaves CanEdit=false, CanClear=false for a custom-wrapper claude session.
	project := t.TempDir()
	claudeDir := filepath.Join(t.TempDir(), "claude-wrap-cfg")
	logDir := filepath.Join(claudeDir, "projects", "wrap-proj")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	convID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	logPath := filepath.Join(logDir, convID+".jsonl")
	if err := os.WriteFile(logPath, []byte(
		`{"type":"user","sessionId":"`+convID+`","cwd":`+jsonQuote(project)+`,"message":{"role":"user","content":"start"}}`+"\n"+
			`{"type":"attachment","isSidechain":false,"uuid":"rev-w1","sessionId":"`+convID+`","timestamp":"2026-06-19T14:38:48.095Z","attachment":{"type":"goal_status","met":false,"sentinel":true,"condition":"wrapper goal"}}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapClaude, err := session.Start(session.Spec{
		ID:      "claude-wrapper-activity",
		NodeID:  wNodeID,
		Agent:   "claude",
		Project: project,
		Command: testSleepCommand(),
		Env:     map[string]string{"CLAUDE_CONFIG_DIR": claudeDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wrapClaude.Close() })
	wrapClaude.SetConversation(convID, logPath)
	wd.sessions.add(wrapClaude)
	wd.trackConversation(wrapClaude)
	wd.refreshActivity(wrapClaude)
	if g := wrapClaude.Info().GetGoal(); !g.Active() || g.GetCanEdit() || g.GetCanClear() {
		t.Fatalf("custom-wrapper claude active goal must have CanEdit=false, CanClear=false; got %+v", g)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(msg)
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
