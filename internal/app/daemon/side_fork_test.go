package daemon

import (
	"bytes"
	"context"
	"encoding/json"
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

// runMod is session's mod until ctx ends: it polls d and carries out each
// request with do.
func runMod(ctx context.Context, d *Daemon, session string, do func(modRequest) modReply) {
	auth := liveAuth{session, d.liveToken(session)}
	var after uint64
	for ctx.Err() == nil {
		w := livePostJSON(ctx, d.serveLivePoll, livePollReq{liveAuth: auth, AfterRequest: after, WaitSeconds: 1})
		var resp livePollResp
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
			continue
		}
		for _, r := range resp.Requests {
			after = r.ID
			livePostJSON(ctx, d.serveLiveReply, liveReplyReq{liveAuth: auth, modReply: do(r), ID: r.ID})
		}
	}
}

// startMod is runMod, connected as it returns, until stop does.
func startMod(t *testing.T, d *Daemon, session string, do func(modRequest) modReply) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMod(ctx, d, session, do)
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	waitFor(t, "the mod never connected", func() bool { return d.mods.connected(session) })
	return stop
}

// startSideForkSession starts a claude session whose screen shows a dialog
// over the prompt: a side question pasted at it is refused, so one answered
// was not asked through the terminal.
func startSideForkSession(t *testing.T, d *Daemon, id string) *session.Session {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("PTY shell script test is POSIX-only")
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

	prompts := make(chan string, 4)
	startMod(t, d, s.ID(), func(r modRequest) modReply {
		prompts <- r.Prompt
		return modReply{Text: "  retry.go owns it.\n"}
	})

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
	d, _ := startTestDaemonForGoal(t)
	s := startSideForkSession(t, d, "claude-side-fork-through")

	// No mod: not asked this way, at once.
	if _, ok, err := d.askSideQuestionFork(t.Context(), s.ID(), nil, "q"); ok || err != nil {
		t.Fatalf("with no mod: ok=%v err=%v, want neither", ok, err)
	}
	// A mod whose fork has no reply: asked another way.
	startMod(t, d, s.ID(), func(modRequest) modReply { return modReply{Reason: "nothing-to-fork"} })
	if _, ok, err := d.askSideQuestionFork(t.Context(), s.ID(), nil, "q"); ok || err != nil {
		t.Fatalf("a fork with nothing to fork: ok=%v err=%v, want neither", ok, err)
	}
}
