package customactions_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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

func newTestEngine(t *testing.T, script string, minIv time.Duration) (*customactions.Engine, *fakeHost, string) {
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
	eng := customactions.New(customactions.Config{
		ScriptPath:    scriptPath,
		CacheDir:      filepath.Join(dir, "qngg-cache"),
		Host:          host,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		MinInterval:   minIv,
		WatchInterval: 25 * time.Millisecond,
	})
	t.Cleanup(eng.Close)
	return eng, host, scriptPath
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
	// Give watchers a moment to register before starting action, or rely on initial snapshot!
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

	// Wait for pick prompt on both devices.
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

	// Device 1 answers pick prompt first; Device 2 races right after.
	ans1 := eng.AnswerPrompt(ev1.GetPromptId(), "prod", false)
	if !ans1.GetAccepted() || ans1.GetAlreadyAnswered() {
		t.Fatalf("dev1 answer = %+v, want accepted=true", ans1)
	}
	ans2 := eng.AnswerPrompt(ev1.GetPromptId(), "staging", false)
	if ans2.GetAccepted() || !ans2.GetAlreadyAnswered() {
		t.Fatalf("dev2 late answer = %+v, want accepted=false already_answered=true", ans2)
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
	ansInput := eng.AnswerPrompt(inEv2.GetPromptId(), "release/v2", false)
	if !ansInput.GetAccepted() {
		t.Fatalf("dev2 input answer = %+v", ansInput)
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

	// Wait for at least 2 timer ticks and the emitted event to be processed.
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
