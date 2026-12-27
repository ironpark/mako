package customactions_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/customactions"
	"github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type fakeHost struct {
	mu       sync.Mutex
	nodeID   string
	sessions []customactions.SessionSummary
	sent     []customactions.SendSessionRequest
	opened   []customactions.OpenSessionRequest
	renamed  map[string]string
}

func (f *fakeHost) NodeID() string { return f.nodeID }

func (f *fakeHost) ListSessions(_ context.Context) ([]customactions.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]customactions.SessionSummary, len(f.sessions))
	copy(out, f.sessions)
	return out, nil
}

func (f *fakeHost) OpenSession(_ context.Context, req customactions.OpenSessionRequest) (customactions.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, req)
	sum := customactions.SessionSummary{
		ID:      "opened-1",
		NodeID:  f.nodeID,
		Agent:   req.Agent,
		Profile: req.Profile,
		Name:    req.Name,
		Project: req.Project,
		State:   "running",
	}
	f.sessions = append(f.sessions, sum)
	return sum, nil
}

func (f *fakeHost) SendSession(_ context.Context, req customactions.SendSessionRequest) (customactions.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, req)
	return customactions.SessionSummary{ID: req.SessionID, NodeID: f.nodeID, State: "running"}, nil
}

func (f *fakeHost) RenameSession(_ context.Context, sessionID, name string) (customactions.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renamed == nil {
		f.renamed = map[string]string{}
	}
	f.renamed[sessionID] = name
	for i := range f.sessions {
		if f.sessions[i].ID == sessionID {
			f.sessions[i].Name = name
			return f.sessions[i], nil
		}
	}
	return customactions.SessionSummary{ID: sessionID, NodeID: f.nodeID, Name: name}, nil
}

func newTestEngineWithConfig(t *testing.T, script string, cfg customactions.Config) (*customactions.Engine, *fakeHost, string) {
	t.Helper()
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "actions.js")
	if script != "" {
		if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	host := &fakeHost{
		nodeID: "node-test",
		sessions: []customactions.SessionSummary{
			{ID: "s-1", NodeID: "node-test", Agent: "claude", Project: "/repo/a", State: "running"},
		},
	}
	cfg.ScriptPath = scriptPath
	if cfg.CacheDir == "" {
		cfg.CacheDir = filepath.Join(dir, "_qngg")
	}
	cfg.Host = host
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.WatchInterval == 0 {
		cfg.WatchInterval = 25 * time.Millisecond
	}
	eng := customactions.New(cfg)
	t.Cleanup(eng.Close)
	return eng, host, scriptPath
}

func newTestEngine(t *testing.T, script string, minIv time.Duration) (*customactions.Engine, *fakeHost, string) {
	t.Helper()
	return newTestEngineWithConfig(t, script, customactions.Config{
		MinInterval: minIv,
	})
}

func TestEnginePromptsFirstAnswerWinsAndConcurrency(t *testing.T) {
	t.Parallel()

	script := `
let sharedRuns = 0;

mako.action("deploy", {
  title: "Deploy Branch",
  description: "Pick env and branch",
  shortcut: "Cmd+Shift+Y"
}, async (ctx) => {
  sharedRuns++;
  mako.log("starting deploy for", ctx.project);
  const env = await mako.pick("Target environment?", [
    { id: "staging", label: "Staging", description: "Pre-prod" },
    { id: "prod", label: "Production", description: "Live" },
  ]);
  if (!env) {
    return { aborted: true };
  }
  const branch = await mako.input("Branch to deploy?", {
    title: "Deploy " + env,
    defaultValue: "main",
  });
  if (!branch) {
    return { aborted: true, env };
  }
  const list = await mako.sessions.list({ project: "/repo/a" });
  await mako.sessions.rename(list[0].id, env + ":" + branch);
  await mako.sessions.send(list[0].id, "deploy " + branch);
  const child = await mako.sessions.open("codex", { project: ctx.project, name: "watcher", prompt: "watch logs" });
  return { env, branch, childId: child.id, sharedRuns };
});

mako.action("ping", () => ({ ok: true, sharedRuns }));
`
	eng, host, _ := newTestEngine(t, script, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	listing, err := eng.List(ctx, false)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !listing.GetPresent() || listing.GetLoadError() != "" || len(listing.GetActions()) != 2 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	if got := listing.GetActions()[0].GetShortcut(); got != "shift+cmd+y" {
		t.Fatalf("canonical shortcut = %q, want shift+cmd+y", got)
	}

	// Two independent subscriber devices watch prompts simultaneously.
	dev1Events := make(chan *protocol.ActionPromptEvent, 16)
	dev2Events := make(chan *protocol.ActionPromptEvent, 16)
	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()

	go func() {
		_ = eng.WatchPrompts(watchCtx, func(ev *protocol.ActionPromptEvent) error {
			dev1Events <- ev
			return nil
		})
	}()
	go func() {
		_ = eng.WatchPrompts(watchCtx, func(ev *protocol.ActionPromptEvent) error {
			dev2Events <- ev
			return nil
		})
	}()
	time.Sleep(20 * time.Millisecond)

	type runRes struct {
		res *protocol.CustomActionResult
		err error
	}
	doneCh := make(chan runRes, 1)
	go func() {
		res, rerr := eng.Run(ctx, &protocol.RunCustomAction{
			ActionId: "deploy",
			Project:  "/repo/a",
			RunId:    "run-deploy-1",
		})
		doneCh <- runRes{res: res, err: rerr}
	}()

	waitEvent := func(ch <-chan *protocol.ActionPromptEvent) *protocol.ActionPromptEvent {
		t.Helper()
		select {
		case ev := <-ch:
			return ev
		case <-ctx.Done():
			t.Fatal("timed out waiting for prompt event")
			return nil
		}
	}

	ev1 := waitEvent(dev1Events)
	ev2 := waitEvent(dev2Events)
	if !ev1.GetOpened() || ev1.GetPrompt().GetKind() != protocol.ActionPromptKindPick {
		t.Fatalf("dev1 first event = %+v", ev1)
	}
	if !ev2.GetOpened() || ev2.GetPromptId() != ev1.GetPromptId() {
		t.Fatalf("dev2 first event = %+v (want prompt %s)", ev2, ev1.GetPromptId())
	}

	// While "deploy" is suspended waiting on mako.pick, run "ping" concurrently
	// in the SAME QuickJS runtime!
	pingRes, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "ping"})
	if err != nil {
		t.Fatalf("concurrent ping while deploy suspended: %v", err)
	}
	if pingRes.GetValueJson() != `{"ok":true,"sharedRuns":1}` {
		t.Fatalf("concurrent ping value = %s, want sharedRuns=1", pingRes.GetValueJson())
	}

	// Invalid pick option is rejected without closing the prompt!
	if _, badErr := eng.AnswerPrompt(ev1.GetPromptId(), "nonexistent-env", false); badErr == nil {
		t.Fatal("expected AnswerPrompt to reject invalid pick choice")
	}

	// Device 1 answers pick prompt first; Device 2 races right after.
	ans1, err := eng.AnswerPrompt(ev1.GetPromptId(), "prod", false)
	if err != nil || !ans1.GetAccepted() || ans1.GetAlreadyAnswered() {
		t.Fatalf("dev1 answer = (%+v, %v), want accepted=true", ans1, err)
	}
	ans2, err := eng.AnswerPrompt(ev1.GetPromptId(), "staging", false)
	if err != nil || ans2.GetAccepted() || !ans2.GetAlreadyAnswered() {
		t.Fatalf("dev2 late answer = (%+v, %v), want accepted=false already_answered=true", ans2, err)
	}

	// Both devices receive the closed event for the pick prompt.
	closed1 := waitEvent(dev1Events)
	closed2 := waitEvent(dev2Events)
	if !closed1.GetClosed() || closed1.GetPromptId() != ev1.GetPromptId() {
		t.Fatalf("dev1 expected closed event for %s, got %+v", ev1.GetPromptId(), closed1)
	}
	if !closed2.GetClosed() || closed2.GetPromptId() != ev1.GetPromptId() {
		t.Fatalf("dev2 expected closed event for %s, got %+v", ev1.GetPromptId(), closed2)
	}

	// Next, both devices receive the opened event for mako.input!
	inEv1 := waitEvent(dev1Events)
	inEv2 := waitEvent(dev2Events)
	if !inEv1.GetOpened() || inEv1.GetPrompt().GetKind() != protocol.ActionPromptKindInput || inEv1.GetPrompt().GetDefaultValue() != "main" {
		t.Fatalf("dev1 input prompt = %+v", inEv1)
	}
	if !inEv2.GetOpened() || inEv2.GetPromptId() != inEv1.GetPromptId() {
		t.Fatalf("dev2 input prompt = %+v", inEv2)
	}

	// Device 2 answers the input prompt!
	ansInput, err := eng.AnswerPrompt(inEv2.GetPromptId(), "release/v2", false)
	if err != nil || !ansInput.GetAccepted() {
		t.Fatalf("dev2 input answer = (%+v, %v)", ansInput, err)
	}

	out := <-doneCh
	if out.err != nil {
		t.Fatalf("deploy Run failed: %v", out.err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out.res.GetValueJson()), &decoded); err != nil {
		t.Fatalf("unmarshal result %q: %v", out.res.GetValueJson(), err)
	}
	if decoded["env"] != "prod" || decoded["branch"] != "release/v2" || decoded["childId"] != "opened-1" {
		t.Fatalf("unexpected deploy result: %+v", decoded)
	}
	if len(out.res.GetLogs()) != 1 || out.res.GetLogs()[0] != "starting deploy for /repo/a" {
		t.Fatalf("unexpected logs: %+v", out.res.GetLogs())
	}

	host.mu.Lock()
	defer host.mu.Unlock()
	if host.renamed["s-1"] != "prod:release/v2" {
		t.Fatalf("renamed = %+v", host.renamed)
	}
	if len(host.sent) != 1 || host.sent[0].Text != "deploy release/v2" || !host.sent[0].Enter {
		t.Fatalf("sent = %+v", host.sent)
	}
	if len(host.opened) != 1 || host.opened[0].Agent != "codex" || host.opened[0].Prompt != "watch logs" {
		t.Fatalf("opened = %+v", host.opened)
	}
}

func TestEngineEventsTimersHotReloadAndCheck(t *testing.T) {
	t.Parallel()

	scriptV1 := `
let eventsSeen = [];
let ticks = 0;

mako.on("session.done", (ev) => {
  eventsSeen.push(ev.sessionId + ":" + ev.turnId);
});

mako.every(30, () => {
  ticks++;
});

mako.action("state", () => ({ eventsSeen, ticks }));
`
	eng, _, scriptPath := newTestEngine(t, scriptV1, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	eng.Start(ctx)

	if !eng.TopicWanted(spec.EventSessionDone) {
		t.Fatal("expected TopicWanted(session.done) = true")
	}
	if eng.TopicWanted(spec.EventSessionExited) {
		t.Fatal("expected TopicWanted(session.exited) = false")
	}

	eng.Emit(spec.EventSessionDone, customactions.LifecycleEvent{
		SessionID: "sess-42",
		TurnID:    "turn-7",
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "state"})
		if err != nil {
			t.Fatalf("Run(state): %v", err)
		}
		var st struct {
			EventsSeen []string `json:"eventsSeen"`
			Ticks      int      `json:"ticks"`
		}
		if err := json.Unmarshal([]byte(res.GetValueJson()), &st); err != nil {
			t.Fatal(err)
		}
		if len(st.EventsSeen) == 1 && st.EventsSeen[0] == "sess-42:turn-7" && st.Ticks >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for event & timer ticks, last=%s", res.GetValueJson())
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Dry-check invalid source without disturbing the running V1 generation.
	chkBad, err := eng.Check(ctx, []byte(`mako.on("session.bogus", () => {});`))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if chkBad.GetLoadError() == "" {
		t.Fatalf("expected Check load_error on invalid event, got %+v", chkBad)
	}
	if _, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "state"}); err != nil {
		t.Fatalf("Check disturbed active generation: %v", err)
	}

	// Hot-reload V2 by updating actions.js with a newer mtime.
	scriptV2 := `
mako.action("v2", () => "reloaded-ok");
`
	if err := os.WriteFile(scriptPath, []byte(scriptV2), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(scriptPath, future, future); err != nil {
		t.Fatal(err)
	}

	resV2, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "v2"})
	if err != nil {
		t.Fatalf("hot-reloaded Run(v2): %v", err)
	}
	if resV2.GetValueJson() != `"reloaded-ok"` {
		t.Fatalf("v2 result = %s, want \"reloaded-ok\"", resV2.GetValueJson())
	}
	if eng.TopicWanted(spec.EventSessionDone) {
		t.Fatal("expected old mako.on topic cleared after hot-reload")
	}
}

func TestEngineRejectsTopLevelSideEffectsAndPromptsInCheckAndSync(t *testing.T) {
	t.Parallel()

	badScripts := []struct {
		name string
		src  string
	}{
		{
			name: "top_level_sessions_open",
			src:  `mako.sessions.open("claude", { prompt: "pwn" }); mako.action("ok", () => 1);`,
		},
		{
			name: "top_level_sessions_open_swallowed_try_catch",
			src:  `try { mako.sessions.open("claude"); } catch (_) {} mako.action("ok", () => 1);`,
		},
		{
			name: "top_level_async_iife_input",
			src:  `(async () => { await mako.input("orphan?"); })(); mako.action("ok", () => 1);`,
		},
		{
			name: "top_level_pick",
			src:  `mako.pick("orphan?", ["a", "b"]);`,
		},
		{
			name: "top_level_setTimeout",
			src:  `setTimeout(() => mako.sessions.open("claude"), 0); mako.action("ok", () => 1);`,
		},
	}

	eng, host, scriptPath := newTestEngine(t, `mako.action("safe", () => "ok");`, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	promptsSeen := make(chan *protocol.ActionPromptEvent, 16)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go func() {
		_ = eng.WatchPrompts(wctx, func(ev *protocol.ActionPromptEvent) error {
			promptsSeen <- ev
			return nil
		})
	}()
	time.Sleep(15 * time.Millisecond)

	for _, tc := range badScripts {
		t.Run(tc.name, func(t *testing.T) {
			chk, err := eng.Check(ctx, []byte(tc.src))
			if err != nil {
				t.Fatalf("Check returned unexpected transport err: %v", err)
			}
			if chk.GetLoadError() == "" {
				t.Fatalf("expected Check LoadError for %s, got %+v", tc.name, chk)
			}

			if err := os.WriteFile(scriptPath, []byte(tc.src), 0o600); err != nil {
				t.Fatal(err)
			}
			if syncErr := eng.Sync(ctx, true); syncErr == nil {
				t.Fatalf("expected Sync to reject %s", tc.name)
			}

			host.mu.Lock()
			openedCount := len(host.opened)
			sentCount := len(host.sent)
			host.mu.Unlock()
			if openedCount != 0 || sentCount != 0 {
				t.Fatalf("top-level side effect mutated host: opened=%d sent=%d", openedCount, sentCount)
			}
			select {
			case ev := <-promptsSeen:
				t.Fatalf("top-level prompt leaked onto broker: %+v", ev)
			default:
			}
		})
	}

	// Repeated Check calls close their QuickJS Wasm runtime cleanly without leaking.
	for range 12 {
		chk, err := eng.Check(ctx, []byte(`mako.action("clean", () => 123);`))
		if err != nil || chk.GetLoadError() != "" || len(chk.GetActions()) != 1 {
			t.Fatalf("Check valid script = (%+v, %v)", chk, err)
		}
	}
}

func TestEngineDuplicateRunIDCollisionRejected(t *testing.T) {
	t.Parallel()

	script := `
mako.action("ask", async (ctx) => {
  mako.log("log-" + ctx.args.tag);
  const v = await mako.input("Answer for " + ctx.args.tag);
  return { tag: ctx.args.tag, v };
});
`
	eng, _, _ := newTestEngine(t, script, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	promptCh := make(chan *protocol.ActionPromptEvent, 8)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go func() {
		_ = eng.WatchPrompts(wctx, func(ev *protocol.ActionPromptEvent) error {
			if ev.GetOpened() {
				promptCh <- ev
			}
			return nil
		})
	}()

	type outcome struct {
		res *protocol.CustomActionResult
		err error
	}
	firstDone := make(chan outcome, 1)
	go func() {
		res, err := eng.Run(ctx, &protocol.RunCustomAction{
			ActionId: "ask",
			RunId:    "shared-run-id",
			Args:     map[string]string{"tag": "first"},
		})
		firstDone <- outcome{res: res, err: err}
	}()

	var opened *protocol.ActionPromptEvent
	select {
	case opened = <-promptCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for first run's prompt")
	}

	// Second concurrent Run reusing "shared-run-id" is rejected with CodeConflict
	// and cancelling its context does NOT disturb the first run's open prompt!
	dupCtx, dupCancel := context.WithCancel(ctx)
	_, dupErr := eng.Run(dupCtx, &protocol.RunCustomAction{
		ActionId: "ask",
		RunId:    "shared-run-id",
		Args:     map[string]string{"tag": "hijacker"},
	})
	dupCancel()
	if !protocol.HasCode(dupErr, protocol.CodeConflict) {
		t.Fatalf("duplicate run_id err = %v, want CodeConflict", dupErr)
	}

	ans, err := eng.AnswerPrompt(opened.GetPromptId(), "legit", false)
	if err != nil || !ans.GetAccepted() {
		t.Fatalf("AnswerPrompt first run = (%+v, %v)", ans, err)
	}

	out := <-firstDone
	if out.err != nil {
		t.Fatalf("first run failed after collision attempt: %v", out.err)
	}
	if out.res.GetValueJson() != `{"tag":"first","v":"legit"}` {
		t.Fatalf("first run value = %s", out.res.GetValueJson())
	}
	if len(out.res.GetLogs()) != 1 || out.res.GetLogs()[0] != "log-first" {
		t.Fatalf("first run logs = %+v", out.res.GetLogs())
	}
}

func TestEngineReloadRetiringGenerationDoesNotRunFinallySideEffects(t *testing.T) {
	t.Parallel()

	scriptV1 := `
mako.action("hold", async () => {
  try {
    return await mako.input("Hold prompt");
  } finally {
    await mako.sessions.open("codex", { name: "should-never-open" });
  }
});
`
	eng, host, scriptPath := newTestEngine(t, scriptV1, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	promptEvents := make(chan *protocol.ActionPromptEvent, 8)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go func() {
		_ = eng.WatchPrompts(wctx, func(ev *protocol.ActionPromptEvent) error {
			promptEvents <- ev
			return nil
		})
	}()

	runErrCh := make(chan error, 1)
	go func() {
		_, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "hold"})
		runErrCh <- err
	}()

	select {
	case ev := <-promptEvents:
		if !ev.GetOpened() {
			t.Fatalf("expected opened event, got %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for prompt open")
	}

	// Overwrite actions.js and force Sync while "hold" is suspended on mako.input!
	if err := os.WriteFile(scriptPath, []byte(`mako.action("v2", () => "fresh");`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.Sync(ctx, true); err != nil {
		t.Fatalf("Sync V2: %v", err)
	}

	if rerr := <-runErrCh; rerr == nil {
		t.Fatal("expected suspended V1 run to fail when generation retired")
	}

	// Wait for prompt close broadcast and verify zero sessions were opened by V1's finally block!
	select {
	case ev := <-promptEvents:
		if !ev.GetClosed() || !ev.GetCancelled() {
			t.Fatalf("expected cancelled close event on reload, got %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for prompt close on reload")
	}
	time.Sleep(40 * time.Millisecond)

	host.mu.Lock()
	openedCount := len(host.opened)
	host.mu.Unlock()
	if openedCount != 0 {
		t.Fatalf("retiring generation executed post-cancel mako.sessions.open (%d opened)", openedCount)
	}
}

func TestEngineAsyncSetTimeoutPreservesRunIDAndBackgroundPromptTimeout(t *testing.T) {
	t.Parallel()

	script := `
let timerTicks = 0;
let timerDone = 0;

mako.action("delayed-ask", async () => {
  await new Promise((resolve) => setTimeout(resolve, 45));
  mako.log("resumed-after-timeout");
  const v = await mako.input("After delay?");
  return { v };
});

mako.action("fast", () => "fast-ok");

mako.every(35, async () => {
  timerTicks++;
  await mako.input("Unanswered background timer prompt");
  timerDone++;
});

mako.action("timer-stats", () => ({ timerTicks, timerDone }));
`
	eng, _, _ := newTestEngineWithConfig(t, script, customactions.Config{
		MinInterval:             20 * time.Millisecond,
		BackgroundPromptTimeout: 55 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	eng.Start(ctx)

	actionPrompts := make(chan *protocol.ActionPromptEvent, 16)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go func() {
		_ = eng.WatchPrompts(wctx, func(ev *protocol.ActionPromptEvent) error {
			if ev.GetOpened() && ev.GetPrompt().GetActionId() == "delayed-ask" {
				actionPrompts <- ev
			}
			return nil
		})
	}()

	type resPair struct {
		res *protocol.CustomActionResult
		err error
	}
	delayedDone := make(chan resPair, 1)
	go func() {
		res, err := eng.Run(ctx, &protocol.RunCustomAction{
			ActionId: "delayed-ask",
			RunId:    "run-delayed-42",
		})
		delayedDone <- resPair{res: res, err: err}
	}()

	// Interleave another action while setTimeout(45ms) is waiting!
	time.Sleep(15 * time.Millisecond)
	if fastRes, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "fast"}); err != nil || fastRes.GetValueJson() != `"fast-ok"` {
		t.Fatalf("fast interleaved run = (%+v, %v)", fastRes, err)
	}

	var pEv *protocol.ActionPromptEvent
	select {
	case pEv = <-actionPrompts:
	case <-ctx.Done():
		t.Fatal("timed out waiting for prompt after setTimeout")
	}
	if pEv.GetPrompt().GetRunId() != "run-delayed-42" {
		t.Fatalf("prompt after setTimeout lost RunId: got %q, want run-delayed-42", pEv.GetPrompt().GetRunId())
	}

	if _, err := eng.AnswerPrompt(pEv.GetPromptId(), "preserved!", false); err != nil {
		t.Fatalf("AnswerPrompt: %v", err)
	}
	dOut := <-delayedDone
	if dOut.err != nil || dOut.res.GetValueJson() != `{"v":"preserved!"}` {
		t.Fatalf("delayed-ask outcome = (%+v, %v)", dOut.res, dOut.err)
	}
	if len(dOut.res.GetLogs()) != 1 || dOut.res.GetLogs()[0] != "resumed-after-timeout" {
		t.Fatalf("delayed-ask logs = %+v", dOut.res.GetLogs())
	}

	// Verify background mako.every prompt auto-times out and unwedges subsequent ticks!
	deadline := time.Now().Add(4 * time.Second)
	for {
		stRes, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "timer-stats"})
		if err != nil {
			t.Fatalf("timer-stats: %v", err)
		}
		var stats struct {
			TimerTicks int `json:"timerTicks"`
			TimerDone  int `json:"timerDone"`
		}
		if err := json.Unmarshal([]byte(stRes.GetValueJson()), &stats); err != nil {
			t.Fatal(err)
		}
		if stats.TimerTicks >= 2 && stats.TimerDone >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mako.every wedged on unanswered prompt: %+v", stats)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestEngineDynamicJSAndStepBudgetPoisonSelfHealing(t *testing.T) {
	t.Parallel()

	// Valid JS using conditional mutually exclusive action IDs, object spread,
	// and spread call arguments — all evaluated cleanly by QuickJS without
	// being blocked by offline flat token scanning!
	dynamicScript := `
const useFast = true;
const baseMeta = { description: "Shared meta", run: () => "spread-ok" };
if (useFast) {
  mako.action("branch-act", () => "fast-branch");
} else {
  mako.action("branch-act", () => "slow-branch");
}
mako.action("spread-act", { ...baseMeta, title: "Spread Action" });
const tuple = ["tuple-act", () => "tuple-ok"];
mako.action(...tuple);
mako.action("spin", () => { while (true) {} });
mako.action("join", () => Array.prototype.join.call({ length: 2 ** 53 - 1 }, ""));
`
	eng, _, _ := newTestEngineWithConfig(t, dynamicScript, customactions.Config{
		StepTimeout: 80 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	chk, err := eng.Check(ctx, []byte(dynamicScript))
	if err != nil || chk.GetLoadError() != "" || len(chk.GetActions()) != 5 {
		t.Fatalf("Check(dynamicScript) = (%+v, %v), want 5 actions", chk, err)
	}

	for _, tc := range []struct {
		id   string
		want string
	}{
		{"branch-act", `"fast-branch"`},
		{"spread-act", `"spread-ok"`},
		{"tuple-act", `"tuple-ok"`},
	} {
		res, rerr := eng.Run(ctx, &protocol.RunCustomAction{ActionId: tc.id})
		if rerr != nil || res.GetValueJson() != tc.want {
			t.Fatalf("Run(%s) = (%+v, %v), want %s", tc.id, res, rerr, tc.want)
		}
	}

	// In a loop of bytecode, or within one built-in.
	for _, id := range []string{"spin", "join"} {
		// Trigger CPU budget timeout -> generation is poisoned and isolated!
		if _, spinErr := eng.Run(ctx, &protocol.RunCustomAction{ActionId: id}); spinErr == nil {
			t.Fatalf("expected action %s to exceed step budget", id)
		}

		// Next Run automatically self-heals by reloading a fresh generation!
		resAfter, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "branch-act"})
		if err != nil || resAfter.GetValueJson() != `"fast-branch"` {
			t.Fatalf("%s: expected self-healing reload after step-budget poison, got (%+v, %v)", id, resAfter, err)
		}
	}
	if !strings.HasSuffix(dynamicScript, "\n") {
		t.Fatal("unreachable")
	}
}

func TestEngineNonZeroSetTimeoutResolvesWithoutOtherActivity(t *testing.T) {
	t.Parallel()

	// Regression test for T10: a non-zero setTimeout (and setInterval) with zero
	// background mako.every/mako.on hooks or concurrent runs must still pump and
	// settle the action promise cleanly well under 1s.
	script := `
mako.action("sleep-120", async () => {
  const first = await new Promise((r) => setTimeout(() => r("woke"), 120));
  let pulses = 0;
  await new Promise((r) => {
    const id = setInterval(() => {
      pulses++;
      if (pulses >= 2) {
        clearInterval(id);
        r();
      }
    }, 20);
  });
  return { first, pulses };
});
`
	eng, _, _ := newTestEngine(t, script, time.Second)
	// Load QuickJS and the script outside the timer budget. Sync leaves
	// the background watcher off, so only the action's timers can wake it.
	if err := eng.Sync(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	start := time.Now()
	res, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "sleep-120"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run(sleep-120) failed: %v", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("Run(sleep-120) took %s, want < 1s", elapsed)
	}
	if res.GetValueJson() != `{"first":"woke","pulses":2}` {
		t.Fatalf("Run(sleep-120) value = %s, want {\"first\":\"woke\",\"pulses\":2}", res.GetValueJson())
	}
}

func TestEngineSyncCancelledCallerContextDoesNotPoisonLoadState(t *testing.T) {
	t.Parallel()

	eng, _, scriptPath := newTestEngine(t, `mako.action("first", () => "v1");`, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Initial load succeeds.
	list1, err := eng.List(ctx, false)
	if err != nil || list1.GetLoadError() != "" || len(list1.GetActions()) != 1 {
		t.Fatalf("initial List = (%+v, %v)", list1, err)
	}

	// Update actions.js on disk, then call List(cancelledCtx, reload=true) and Sync(cancelledCtx, true).
	if err := os.WriteFile(scriptPath, []byte(`mako.action("second", () => "v2");`), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(scriptPath, future, future); err != nil {
		t.Fatal(err)
	}

	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if _, err := eng.List(cancelledCtx, true); err == nil {
		t.Fatal("expected List with cancelled ctx to return context error")
	}
	if err := eng.Sync(cancelledCtx, true); err == nil {
		t.Fatal("expected Sync with cancelled ctx to return context error")
	}

	// Subsequent List & Run with a fresh context MUST load V2 cleanly without a cached context error!
	list2, err := eng.List(ctx, false)
	if err != nil || list2.GetLoadError() != "" || len(list2.GetActions()) != 1 || list2.GetActions()[0].GetId() != "second" {
		t.Fatalf("List after cancelled caller ctx = (%+v, %v), want healthy 'second' action", list2, err)
	}
	res, err := eng.Run(ctx, &protocol.RunCustomAction{ActionId: "second"})
	if err != nil || res.GetValueJson() != `"v2"` {
		t.Fatalf("Run(second) = (%+v, %v)", res, err)
	}

	// Also test a caller context with a 1ns/100µs deadline that expires mid-Sync
	// after passing the initial ctx.Err() precheck.
	if err := os.WriteFile(scriptPath, []byte(`mako.action("third", () => "v3");`), 0o600); err != nil {
		t.Fatal(err)
	}
	future2 := future.Add(3 * time.Second)
	if err := os.Chtimes(scriptPath, future2, future2); err != nil {
		t.Fatal(err)
	}
	shortCtx, shortCancel := context.WithTimeout(ctx, 100*time.Microsecond)
	defer shortCancel()
	_, _ = eng.List(shortCtx, true)

	list3, err := eng.List(ctx, false)
	if err != nil || list3.GetLoadError() != "" || len(list3.GetActions()) != 1 || list3.GetActions()[0].GetId() != "third" {
		t.Fatalf("List after mid-Sync deadline caller ctx = (%+v, %v), want healthy 'third' action", list3, err)
	}
}
