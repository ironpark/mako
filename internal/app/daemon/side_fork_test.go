package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// livePostJSON posts body to a live socket handler as a mod does.
func livePostJSON(ctx context.Context, h http.HandlerFunc, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw)).WithContext(ctx))
	return w
}

func sideForkAsks(d *Daemon, session string) int {
	d.sideForks.mu.Lock()
	defer d.sideForks.mu.Unlock()
	return len(d.sideForks.asks[session])
}

// sideForkMod polls d for session's side questions as the mod does, and
// answers each with reply, until ctx ends. The prompts it was handed go to
// prompts.
func sideForkMod(ctx context.Context, d *Daemon, session string, prompts chan<- string, reply func(prompt string) sideForkReply) {
	token := d.liveToken(session)
	for ctx.Err() == nil {
		w := livePostJSON(ctx, d.serveLiveSidePoll, liveSidePollReq{Session: session, Token: token, WaitSeconds: 1})
		var ask liveSidePollResp
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &ask) != nil || ask.ID == 0 {
			continue
		}
		prompts <- ask.Prompt
		r := reply(ask.Prompt)
		livePostJSON(ctx, d.serveLiveSideAnswer, liveSideAnswerReq{Session: session, Token: token, ID: ask.ID, Text: r.Text, Reason: r.Reason})
	}
}

// startSideForkSession starts a claude session whose screen shows a dialog
// over the prompt: a side question pasted at it is refused, so one answered
// was not asked through the terminal.
func startSideForkSession(t *testing.T, d *Daemon, id string) *session.Session {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PTY shell script test is POSIX-only")
	}
	if len(d.liveSecret) == 0 {
		d.liveSecret = []byte("side-fork-test-secret")
	}
	s, err := session.Start(session.Spec{
		ID:       id,
		NodeID:   d.config().NodeID,
		Agent:    "claude",
		Project:  t.TempDir(),
		Command:  []string{"/bin/sh", "-c", `printf 'Pick a model\n  1. one\n  2. two\nEnter to select · Esc to cancel\n'; sleep 30`},
		Cols:     100,
		Rows:     30,
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	s.ReportStatus(protocol.AgentWorking, time.Now().UnixNano())
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if screen, _, ok := s.ScreenState(); ok && strings.Contains(screen, "Enter to select") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return s
}

func TestAskSideQuestionForkAnswersOffTheTerminal(t *testing.T) {
	d, cli := startTestDaemonForGoal(t)
	s := startSideForkSession(t, d, "claude-side-fork")

	// With no mod polling, the question goes to the terminal, which refuses it.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := cli.AskSideQuestion(ctx, &protocol.AskSideQuestion{NodeId: d.config().NodeID, SessionId: s.ID(), Question: "which file?"}); err == nil {
		t.Fatal("a side question with no mod and a dialog on screen was answered")
	}

	modCtx, stopMod := context.WithCancel(t.Context())
	defer stopMod()
	prompts := make(chan string, 4)
	go sideForkMod(modCtx, d, s.ID(), prompts, func(string) sideForkReply {
		return sideForkReply{Text: "  retry.go owns it.\n"}
	})
	deadline := time.Now().Add(3 * time.Second)
	for !d.sideForks.listening(s.ID()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	res, err := cli.AskSideQuestion(ctx, &protocol.AskSideQuestion{
		NodeId:    d.config().NodeID,
		SessionId: s.ID(),
		Question:  "and who calls it?",
		History:   []*protocol.SideChatTurn{{Question: "which file owns retry?", Answer: "retry.go"}},
	})
	if err != nil {
		t.Fatalf("AskSideQuestion: %v", err)
	}
	if res.GetMode() != protocol.SideQuestionModeFork || res.GetAnswer() != "retry.go owns it." {
		t.Fatalf("answer = (%q, %q), want the mod's, by fork", res.GetAnswer(), res.GetMode())
	}
	prompt := <-prompts
	for _, want := range []string{"call no tool", "Question: which file owns retry?", "Answer: retry.go", "Question: and who calls it?"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the fork's prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Index(prompt, "Answer: retry.go") > strings.Index(prompt, "Question: and who calls it?") {
		t.Errorf("the side chat so far does not come before the question:\n%s", prompt)
	}
	// The session was left as it was.
	if info := s.Info(); info.GetState() != protocol.StateRunning || info.GetStatus() != protocol.AgentWorking {
		t.Fatalf("session is %s/%s, want running/working", info.GetState(), info.GetStatus())
	}
}

func TestAskSideQuestionForkFallsThrough(t *testing.T) {
	origPickup, origGrace := sideForkPickup, sideForkPollGrace
	sideForkPickup, sideForkPollGrace = 80*time.Millisecond, 2*time.Second
	t.Cleanup(func() { sideForkPickup, sideForkPollGrace = origPickup, origGrace })

	d, _ := startTestDaemonForGoal(t)
	s := startSideForkSession(t, d, "claude-side-fork-through")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// No mod: not asked this way, at once.
	if _, ok, err := d.askSideQuestionFork(ctx, s.ID(), nil, "q"); ok || err != nil {
		t.Fatalf("with no mod: ok=%v err=%v, want neither", ok, err)
	}

	// A mod whose fork has no reply: asked another way.
	modCtx, stopMod := context.WithCancel(t.Context())
	prompts := make(chan string, 4)
	modDone := make(chan struct{})
	go func() {
		defer close(modDone)
		sideForkMod(modCtx, d, s.ID(), prompts, func(string) sideForkReply {
			return sideForkReply{Reason: "nothing-to-fork"}
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !d.sideForks.listening(s.ID()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok, err := d.askSideQuestionFork(ctx, s.ID(), nil, "q"); ok || err != nil {
		t.Fatalf("a fork with nothing to fork: ok=%v err=%v, want neither", ok, err)
	}
	if _, err := d.sideForks.ask(ctx, s.ID(), "q"); !errors.Is(err, sideForkRefusal("nothing-to-fork")) {
		t.Fatalf("ask = %v, want the mod's reason", err)
	}

	// A mod that polled a moment ago and is gone: given up on once nobody
	// takes the question.
	stopMod()
	<-modDone
	if !d.sideForks.listening(s.ID()) {
		t.Fatal("a mod between two polls is not taken to be listening")
	}
	started := time.Now()
	if _, err := d.sideForks.ask(ctx, s.ID(), "q"); !errors.Is(err, errSideForkUnavailable) {
		t.Fatalf("ask with nobody polling = %v, want errSideForkUnavailable", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("gave up after %v, want about the pickup wait", took)
	}
	if n := sideForkAsks(d, s.ID()); n != 0 {
		t.Fatalf("%d questions still wait on the mod", n)
	}
}

func TestSideForkHandlersProveTheSession(t *testing.T) {
	d, _ := startTestDaemonForGoal(t)
	s := startSideForkSession(t, d, "claude-side-fork-auth")
	ctx := t.Context()

	if w := livePostJSON(ctx, d.serveLiveSidePoll, liveSidePollReq{Session: s.ID(), Token: "not-it", WaitSeconds: -1}); w.Code != http.StatusForbidden {
		t.Fatalf("poll with another's token = %d, want 403", w.Code)
	}
	if w := livePostJSON(ctx, d.serveLiveSidePoll, liveSidePollReq{Session: "no-such", Token: d.liveToken("no-such"), WaitSeconds: -1}); w.Code != http.StatusNotFound {
		t.Fatalf("poll for no session = %d, want 404", w.Code)
	}
	if w := livePostJSON(ctx, d.serveLiveSideAnswer, liveSideAnswerReq{Session: s.ID(), Token: "not-it", ID: 1, Text: "x"}); w.Code != http.StatusForbidden {
		t.Fatalf("answer with another's token = %d, want 403", w.Code)
	}
	// An answer to a question nobody waits on any more.
	if w := livePostJSON(ctx, d.serveLiveSideAnswer, liveSideAnswerReq{Session: s.ID(), Token: d.liveToken(s.ID()), ID: 99, Text: "x"}); w.Code != http.StatusGone {
		t.Fatalf("answer to no question = %d, want 410", w.Code)
	}
	// A poll that finds nothing says so, and leaves the mod listening.
	w := livePostJSON(ctx, d.serveLiveSidePoll, liveSidePollReq{Session: s.ID(), Token: d.liveToken(s.ID()), WaitSeconds: -1})
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "{}" {
		t.Fatalf("empty poll = %d %q, want 200 {}", w.Code, w.Body.String())
	}
	if !d.sideForks.listening(s.ID()) {
		t.Fatal("the session's mod is not taken to be listening after its poll")
	}

	// A question the asker gave up on is not handed out after.
	askCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := d.sideForks.ask(askCtx, s.ID(), "q"); done <- err }()
	for sideForkAsks(d, s.ID()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("ask = %v, want cancelled", err)
	}
	if a := d.sideForks.next(ctx, s.ID(), 0); a != nil {
		t.Fatalf("a question given up on was handed out: %q", a.prompt)
	}
}
