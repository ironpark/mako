//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// texts are the blocks' texts, joined, each a tool's name for a call.
func texts(blocks []*protocol.LiveBlock) string {
	var out []string
	for _, b := range blocks {
		out = append(out, b.GetText()+b.GetTool())
	}
	return strings.Join(out, "|")
}

// A step's pieces join into its blocks; a new step starts again; a log
// that grows drops the blocks before the one streaming, and all of a step
// that ended; a step that ended and was never logged goes in time.
func TestLiveBlocksLeaveAsTheLogTakesThem(t *testing.T) {
	var h liveHub
	k := liveKey("s", "")
	look := func(size int64) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.chats[k].look(size)
	}
	if !h.take(livePost{Session: "s", Step: "t:0", Pieces: []livePiece{{Kind: "text", Index: 0, Text: "Hel"}}}) {
		t.Fatal("the first post is not said to be")
	}
	h.take(livePost{Session: "s", Step: "t:0", Pieces: []livePiece{{Kind: "text", Index: 0, Text: "lo"}, {Kind: "tool", Index: 1, Tool: "Bash"}}})
	h.take(livePost{Session: "s", Step: "t:0", Pieces: []livePiece{{Kind: "input", Index: 1, Text: `{"command":"ls`}, {Kind: "input", Index: 1, Text: strings.Repeat("x", 2*liveArgs)}}})
	if got := h.blocks(k); len(got) != 2 || got[0].GetText() != "Hello" || got[1].GetTool() != "Bash" || len(got[1].GetText()) > 2*liveArgs {
		t.Fatalf("blocks %q", texts(got))
	}
	if look(0) {
		t.Fatal("a log that did not grow")
	}
	if !look(10) || texts(h.blocks(k))[:len(`{"command":"ls`)] != `{"command":"ls` || len(h.blocks(k)) != 1 {
		t.Fatalf("after the log grew: %q", texts(h.blocks(k)))
	}
	h.take(livePost{Session: "s", Step: "t:0", End: true})
	look(20)
	if got := h.blocks(k); len(got) != 0 {
		t.Fatalf("a step ended and logged left %q", texts(got))
	}
	if h.take(livePost{Session: "s", Agent: "sub", Step: "t:0", Pieces: []livePiece{{Kind: "text", Index: 0, Text: "Sub"}}}) {
		t.Fatal("a subagent's post is the session's first")
	}
	if got := texts(h.blocks(liveKey("s", "sub"))); got != "Sub" || len(h.blocks(k)) != 0 {
		t.Fatalf("a subagent's reply %q, the session's %q", got, texts(h.blocks(k)))
	}
	h.take(livePost{Session: "s", Step: "t:1", Pieces: []livePiece{{Kind: "text", Index: 0, Text: "Next"}}, End: true})
	if got := texts(h.blocks(k)); got != "Next" {
		t.Fatalf("a new step: %q", got)
	}
	h.chats[k].ended = time.Now().Add(-liveStale - time.Second)
	look(20)
	if len(h.blocks(k)) != 0 {
		t.Fatal("a step never logged stayed")
	}
	h.forget("s")
	if len(h.chats) != 0 || h.blocks(k) != nil {
		t.Fatal("a session closed left its replies")
	}
}

// An item can finish before its transcript record is flushed, well before
// the turn ends. Neither event by itself should lose the live reply.
func TestLiveItemCompletionAndLogGrowth(t *testing.T) {
	for _, first := range []string{"completion", "growth"} {
		t.Run(first, func(t *testing.T) {
			var h liveHub
			key := liveKey("s", "")
			h.take(livePost{Session: "s", Step: "turn", Pieces: []livePiece{{Kind: "text", Text: "done"}}})
			c := h.chats[key]
			complete := func() { h.take(livePost{Session: "s", Step: "turn", CompletedBefore: 1}) }
			grow := func() { c.look(100) }
			a, b := complete, grow
			if first == "growth" {
				a, b = grow, complete
			}
			a()
			if got := texts(h.blocks(key)); got != "done" {
				t.Fatalf("reply lost after %s alone: %q", first, got)
			}
			b()
			if got := h.blocks(key); len(got) != 0 {
				t.Fatalf("reply still live after both events: %v", got)
			}
		})
	}
}

// Two followers of one conversation hear the same: what streams, and that
// the log grew, which one does not take from the other.
func TestFollowersHearAlike(t *testing.T) {
	var h liveHub
	k := liveKey("s", "")
	var size atomic.Int64
	a, stopA := h.follow(k, size.Load)
	defer stopA()
	b, stopB := h.follow(k, size.Load)
	defer stopB()
	hear := func(feed <-chan *protocol.ChatLive, what string, ok func(*protocol.ChatLive) bool) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case l := <-feed:
				if ok(l) {
					return
				}
			case <-deadline:
				t.Fatalf("no %s", what)
			}
		}
	}
	h.take(livePost{Session: "s", Step: "t:0", Pieces: []livePiece{{Kind: "text", Index: 0, Text: "Hi"}}, End: true})
	for _, feed := range []<-chan *protocol.ChatLive{a, b} {
		hear(feed, "the text", func(l *protocol.ChatLive) bool { return texts(l.GetBlocks()) == "Hi" })
	}
	size.Store(10)
	for _, feed := range []<-chan *protocol.ChatLive{a, b} {
		hear(feed, "word of the log", func(l *protocol.ChatLive) bool { return l.GetLogged() && len(l.GetBlocks()) == 0 })
	}
	stopA()
	stopB()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.chats[k].stop != nil {
		t.Fatal("the look-out outlived its followers")
	}
}

// A front-end follows a session on another node: what the agent's mod
// posts there streams to it, and the log growing says so.
func TestAChatIsFollowedAcrossNodes(t *testing.T) {
	a := meshDaemon(t, "live-a")
	b := meshDaemon(t, "live-b", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	addSessionOf(t, b, "agent", "claude")
	s, _ := b.sessions.get("agent")
	log := filepath.Join(t.TempDir(), "c.jsonl")
	if err := os.WriteFile(log, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.SetConversation("c", log)
	if b.liveSocket == "" {
		t.Fatal("no live socket")
	}
	post := func(body string, want int) {
		t.Helper()
		hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", b.liveSocket)
		}}}
		resp, err := hc.Post("http://mako/live", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("post answered %s", resp.Status)
		}
	}
	waitFor(t, "the other node", func() bool { return lists(t.Context(), dialDaemon(t, a), "agent") })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan *protocol.ChatLive, 16)
	go func() {
		_ = dialDaemon(t, a).WatchChat(ctx, &protocol.WatchChat{NodeId: b.config().NodeID, SessionId: "agent"}, func(l *protocol.ChatLive) { got <- l })
	}()
	next := func(what string, ok func(*protocol.ChatLive) bool) {
		t.Helper()
		for {
			select {
			case l := <-got:
				if ok(l) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("no %s", what)
			}
		}
	}
	next("first word", func(*protocol.ChatLive) bool { return true })
	post(`{"session":"agent","token":"forged","step":"t:0","pieces":[{"k":"text","i":0,"t":"Forged"}]}`, http.StatusForbidden)
	token := b.liveToken("agent")
	post(`{"session":"agent","token":"`+token+`","step":"t:0","pieces":[{"k":"text","i":0,"t":"Thinking about it"}]}`, http.StatusNoContent)
	next("the streamed text", func(l *protocol.ChatLive) bool { return texts(l.GetBlocks()) == "Thinking about it" })
	post(`{"session":"agent","token":"`+token+`","step":"t:0","end":true}`, http.StatusNoContent)
	f, _ := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"assistant"}` + "\n")
	f.Close()
	next("word of the log", func(l *protocol.ChatLive) bool { return l.GetLogged() && len(l.GetBlocks()) == 0 })
}

func TestLiveSocketDuringRecovery(t *testing.T) {
	d := New(nil, nil)
	// Short path for Unix socket limits on macOS.
	dir, err := os.MkdirTemp("", "mako-live")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.listenLive(ctx, dir)
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", d.liveSocket)
		},
	}}
	defer client.CloseIdleConnections()
	check := func(path, id string, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"session": id, "token": "wrong", "wait_seconds": -1})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Post("http://mako"+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s for %q = %d, want %d", path, id, resp.StatusCode, want)
		}
	}
	paths := []string{"/live", "/poll", "/reply", "/state", "/messages/ack", "/mako/status", "/suggestion", "/follow-up"}
	for _, path := range paths {
		check(path, "missing", http.StatusServiceUnavailable)
	}
	lease, err := d.storeSessions().AcquireLease(t.Context(), "starting", sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	seedTestRecordWithRun(t, d, sessionstore.Record{ID: "unattached"}, sessionstore.PhaseLive, sessionstore.ExecState{})
	seedTestRecord(t, d, sessionstore.Record{ID: "stopped"})
	close(d.ready)
	for _, path := range paths {
		check(path, "missing", http.StatusNotFound)
	}
	for _, path := range paths {
		check(path, "starting", http.StatusServiceUnavailable)
		check(path, "unattached", http.StatusServiceUnavailable)
		check(path, "stopped", http.StatusNotFound)
	}
}

func TestLivePollBringsMessages(t *testing.T) {
	d := meshDaemon(t, "live-msg")
	addSessionOf(t, d, "claude-main", "claude")
	if d.liveSocket == "" {
		t.Fatal("no live socket")
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", d.liveSocket)
	}}}
	post := func(path string, body any) *http.Response {
		t.Helper()
		b, _ := json.Marshal(body)
		resp, err := hc.Post("http://mako"+path, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Forged token and unknown session are rejected.
	r := post("/poll", livePollReq{liveAuth: liveAuth{"claude-main", "forged"}, WaitSeconds: 1})
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("forged poll status = %d, want 403", r.StatusCode)
	}
	r = post("/poll", livePollReq{liveAuth: liveAuth{"missing", "x"}, WaitSeconds: 1})
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("missing session poll status = %d, want 404", r.StatusCode)
	}

	token := d.liveToken("claude-main")

	// Start a blocking long-poll from the mod; verify it wakes immediately on send
	// and registers an active waiter to suppress PTY fallback.
	pollCh := make(chan livePollResp, 1)
	go func() {
		resp := post("/poll", livePollReq{liveAuth: liveAuth{"claude-main", token}, AfterMessage: 0, WaitSeconds: 10})
		defer resp.Body.Close()
		var out livePollResp
		_ = json.NewDecoder(resp.Body).Decode(&out)
		pollCh <- out
	}()
	waitForWithin(t, 3*time.Second, "mod poll never registered active waiter", func() bool {
		return d.projectAgents.hasCLIWaiter("claude-main")
	})

	first, err := d.projectAgents.messages.send("worker-1", "claude-main", "build is green", "")
	if err != nil {
		t.Fatal(err)
	}
	var got livePollResp
	select {
	case got = <-pollCh:
	case <-time.After(5 * time.Second):
		t.Fatal("mod long-poll timed out")
	}
	if m := got.Message; m == nil || m.LastID != first.ID || !strings.Contains(m.Prompt, "build is green") || !strings.Contains(m.Summary, "worker-1") {
		t.Fatalf("unexpected poll response: %+v", got.Message)
	}
	// Grace window keeps PTY fallback suppressed between poll return and ack/next poll.
	if !d.projectAgents.hasCLIWaiter("claude-main") {
		t.Fatal("expected mod grace window to keep PTY fallback suppressed")
	}

	// Polling with after_message = first.ID waits for newer messages only.
	poll2Ch := make(chan livePollResp, 1)
	go func() {
		resp := post("/poll", livePollReq{liveAuth: liveAuth{"claude-main", token}, AfterMessage: first.ID, WaitSeconds: 10})
		defer resp.Body.Close()
		var out livePollResp
		_ = json.NewDecoder(resp.Body).Decode(&out)
		poll2Ch <- out
	}()
	time.Sleep(100 * time.Millisecond)
	second, err := d.projectAgents.messages.send("worker-2", "claude-main", "lint passed", "")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got2 := <-poll2Ch:
		if m := got2.Message; m == nil || m.LastID != second.ID || strings.Contains(m.Prompt, "build is green") || !strings.Contains(m.Prompt, "lint passed") {
			t.Fatalf("unexpected second poll response: %+v", got2.Message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second mod long-poll timed out")
	}

	// Acking marks both messages delivered and empties the inbox.
	ackResp := post("/messages/ack", liveMessagesAckReq{liveAuth: liveAuth{"claude-main", token}, AckThrough: second.ID})
	ackResp.Body.Close()
	if ackResp.StatusCode != http.StatusNoContent {
		t.Fatalf("ack status = %d, want 204", ackResp.StatusCode)
	}
	if inbox, _ := d.projectAgents.messages.pending("claude-main"); len(inbox) != 0 {
		t.Fatalf("expected empty inbox after mod ack, got %+v", inbox)
	}

	// /mako/status reports project sessions and child status summary.
	mainSess, _ := d.sessions.get("claude-main")
	childSess, err := session.Start(session.Spec{
		ID: "claude-child", NodeID: d.config().NodeID, Agent: "claude", Project: mainSess.Info().GetProject(),
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 80, Rows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = childSess.Close() })
	d.sessions.add(childSess)
	childSess.SetStatus(protocol.AgentWorking)
	seedTestRecord(t, d, sessionstore.Record{
		ID:  "claude-child",
		Def: sessionstore.Definition{ParentID: "claude-main"},
	})

	statusResp := post("/mako/status", liveAuth{"claude-main", token})
	defer statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("/mako/status status = %d", statusResp.StatusCode)
	}
	var statusOut liveMakoStatusResp
	if err := json.NewDecoder(statusResp.Body).Decode(&statusOut); err != nil {
		t.Fatal(err)
	}
	if statusOut.ChildStatus != "1 subagent working" || !strings.Contains(statusOut.Summary, "claude-child") || !strings.Contains(statusOut.Summary, "[child]") {
		t.Fatalf("unexpected /mako/status: %+v", statusOut)
	}
}

// GUI user prompts sent to Claude must stay on the PTY so Claude Code receives
// an authentic user turn instead of wrapping it in the mako-live plugin envelope.
func TestHandleSendKeepsClaudeUserPromptOnPTY(t *testing.T) {
	d := meshDaemon(t, "live-send")
	dir := t.TempDir()
	ptyOut := filepath.Join(dir, "pty.out")
	s, err := session.Start(session.Spec{
		ID: "claude-gui", NodeID: d.config().NodeID, Agent: "claude", Project: dir,
		Command: []string{"sh", "-c", `stty -echo; printf '\033[?2004h'; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
		Cols:    80, Rows: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	waitFor(t, "pty never enabled bracketed paste", func() bool {
		snap, err := s.Snapshot(true)
		return err == nil && strings.Contains(snap.GetText(), "\x1b[?2004h")
	})

	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", d.liveSocket)
	}}}
	token := d.liveToken("claude-gui")

	// Even while mako-live mod is actively long-polling for inter-agent messages,
	// GUI user prompts go directly to PTY without being routed to the mod.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		b, _ := json.Marshal(livePollReq{liveAuth: liveAuth{"claude-gui", token}, WaitSeconds: 5})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://mako/poll", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := hc.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	waitForWithin(t, 3*time.Second, "mod never registered waiter", func() bool {
		return d.projectAgents.hasCLIWaiter("claude-gui")
	})

	st, done := ask(t, func(st *transport.Stream, env *protocol.Envelope) error {
		return d.handleSend(t.Context(), st, env)
	}, protocol.TypeSend, &protocol.Send{SessionId: "claude-gui", Text: "buildx installed", Keys: []byte("\r")})
	env, err := st.Recv()
	if err != nil || env.Type() != protocol.TypeSessionInfo {
		t.Fatalf("handleSend: %v, %v", env, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("handleSend err: %v", err)
	}
	waitFor(t, "user prompt never reached PTY", func() bool {
		b, _ := os.ReadFile(ptyOut)
		return strings.Contains(string(b), "buildx installed")
	})
}

// textBlocks returns the concatenated text of live "text" blocks only.
func textBlocks(blocks []*protocol.LiveBlock) string {
	var out []string
	for _, b := range blocks {
		if b.GetKind() == "text" {
			out = append(out, b.GetText())
		}
	}
	return strings.Join(out, "|")
}

// statusBlock returns the text of a trailing live "thinking" status block.
func statusBlock(blocks []*protocol.LiveBlock) string {
	if n := len(blocks); n > 0 && blocks[n-1].GetKind() == "thinking" {
		return blocks[n-1].GetText()
	}
	return ""
}

// An agy session streams its in-flight reply and live activity status from the
// PTY screen buffer to WatchChat while working, clears text atomically when
// transcript_full.jsonl catches up, and clears promptly when leaving AgentWorking.
func TestAgyScreenLiveStreamsAndClears(t *testing.T) {
	d := meshDaemon(t, "agy-live")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "transcript_full.jsonl")
	if err := os.WriteFile(logPath, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nSay hello\n</USER_REQUEST>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Shell process that renders agy-like frames triggered by commands written to stdin.
	script := `stty -echo
rule="────────────────────────────────────────────────────────────────────────────────"
div="────────────────────────────────────────────────────────────"
frame() {
  printf '\033[2J\033[H%s\n> %s\n\n%s\n%s\n%s\n>\n%s\n%s' "$div" "$1" "$2" "$3" "$rule" "$rule" "$4"
}
while IFS= read -r cmd; do
  case "$cmd" in
    spinner)
      frame "Say hello" "" "⢸  Reading file..." "esc to cancel                          auto · Gemini 4 Hydrogen · medium"
      ;;
    part1)
      frame "Say hello" "  Hello from agy" "⣾  Generating..." "esc to cancel                          auto · Gemini 4 Hydrogen · medium"
      ;;
    part2)
      frame "Say hello" "  Hello from agy live stream!" "⠙  Generating..." "esc to cancel                          auto · Gemini 4 Hydrogen · medium"
      ;;
    turn2)
      frame "Second prompt" "  Second turn streaming" "⠹  Generating..." "esc to cancel                          auto · Gemini 4 Hydrogen · medium"
      ;;
    idle)
      frame "Second prompt" "  Second turn streaming" "" "? for shortcuts                        auto · Gemini 4 Hydrogen · medium"
      ;;
    reflow)
      frame "Second prompt" "  Reformatted second turn reply" "⠹  Generating..." "esc to cancel                          auto · Gemini 4 Hydrogen · medium"
      ;;
    perm)
      printf '\033[2J\033[H%s\n> Second prompt\n\n  Second turn streaming\n\n● Ran (date) (ctrl+o to expand)\n\nRequesting permission for:\n   date\n\n> 1. Yes\n  2. No\n\n  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command\nesc to cancel                          accept-edits · Gemini 4 Hydrogen · medium' "$div"
      ;;
  esac
done`

	s, err := session.Start(session.Spec{
		ID:      "agy-1",
		NodeID:  d.config().NodeID,
		Agent:   "agy",
		Project: dir,
		Command: []string{"/bin/sh", "-c", script},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-1", logPath)
	s.SetStatus(protocol.AgentWorking)
	d.sessions.add(s)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan *protocol.ChatLive, 32)
	go func() {
		_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{SessionId: "agy-1"}, func(l *protocol.ChatLive) { got <- l })
	}()

	next := func(what string, ok func(*protocol.ChatLive) bool) {
		t.Helper()
		for {
			select {
			case l := <-got:
				if ok(l) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	// Initial empty snapshot on connect.
	next("initial WatchChat message", func(l *protocol.ChatLive) bool { return len(l.GetBlocks()) == 0 })

	send := func(cmd string) {
		t.Helper()
		if _, err := s.Write([]byte(cmd + "\n")); err != nil {
			t.Fatal(err)
		}
	}

	// Spinner-only frame emits the live activity status ("Reading file…") with no text block.
	send("spinner")
	next("spinner status", func(l *protocol.ChatLive) bool {
		return textBlocks(l.GetBlocks()) == "" && statusBlock(l.GetBlocks()) == "Reading file…"
	})

	// First streamed chunk appears live along with Generating… status.
	send("part1")
	next("part1 live text", func(l *protocol.ChatLive) bool {
		return textBlocks(l.GetBlocks()) == "Hello from agy" && statusBlock(l.GetBlocks()) == "Generating…"
	})

	// Monotonic growth updates the same live block.
	send("part2")
	next("part2 live text", func(l *protocol.ChatLive) bool {
		return textBlocks(l.GetBlocks()) == "Hello from agy live stream!"
	})

	// When transcript_full.jsonl writes the completed PLANNER_RESPONSE, WatchChat
	// signals Logged=true and clears the live text block atomically (no duplicate).
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Hello from agy live stream!"}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	next("log growth clears live text block", func(l *protocol.ChatLive) bool {
		return l.GetLogged() && textBlocks(l.GetBlocks()) == ""
	})

	// Second turn: streams live, then clears promptly when status leaves AgentWorking.
	f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nSecond prompt\n</USER_REQUEST>"}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	send("turn2")
	next("turn2 live text", func(l *protocol.ChatLive) bool { return textBlocks(l.GetBlocks()) == "Second turn streaming" })

	// Non-monotonic reflow replaces the block cleanly without duplication.
	send("reflow")
	next("reflowed live text", func(l *protocol.ChatLive) bool { return textBlocks(l.GetBlocks()) == "Reformatted second turn reply" })

	// A permission dialog appearing mid-stream clears live text and status even
	// before status transitions away from AgentWorking.
	send("perm")
	next("permission dialog clears live block", func(l *protocol.ChatLive) bool { return len(l.GetBlocks()) == 0 })

	// Back to streaming, then verify leaving AgentWorking clears promptly.
	send("turn2")
	next("turn2 resumed live text", func(l *protocol.ChatLive) bool { return textBlocks(l.GetBlocks()) == "Second turn streaming" })

	s.SetStatus(protocol.AgentDone)
	next("status change clears live block", func(l *protocol.ChatLive) bool { return len(l.GetBlocks()) == 0 })

	// While idle, even if screen still shows text, nothing is re-emitted.
	send("idle")
	time.Sleep(250 * time.Millisecond)
	if blocks := d.live.blocks(liveKey("agy-1", "")); len(blocks) != 0 {
		t.Fatalf("idle screen emitted blocks: %q", texts(blocks))
	}
}

func TestLastLoggedAssistantText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	logs, ok := agentreg.As[agent.Logs]("agy")
	if !ok {
		t.Fatal("agy driver missing Logs")
	}

	// Empty / missing file returns "".
	if got := lastLoggedAssistantText(path, logs); got != "" {
		t.Fatalf("missing file = %q, want empty", got)
	}

	// Turn 1 reply is returned until a newer USER_INPUT resets it.
	turn1 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nFirst\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"First reply"}` + "\n"
	if err := os.WriteFile(path, []byte(turn1), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := lastLoggedAssistantText(path, logs); got != "First reply" {
		t.Fatalf("turn1 = %q, want %q", got, "First reply")
	}

	// New USER_INPUT preserves the previous turn's assistant reply so a newly
	// submitted turn cannot flash Turn 1's reply before the PTY redraws Turn 2.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nSecond\n</USER_REQUEST>"}` + "\n")
	f.Close()
	if got := lastLoggedAssistantText(path, logs); got != "First reply" {
		t.Fatalf("after new USER_INPUT = %q, want %q", got, "First reply")
	}

	// Large file (> screenLiveTailWindow) still finds the latest reply from the tail.
	pad := `{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","content":"` + strings.Repeat("x", screenLiveTailWindow+4096) + `"}` + "\n"
	tail := `{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Tail reply"}` + "\n"
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(pad + tail)
	f.Close()
	if got := lastLoggedAssistantText(path, logs); got != "Tail reply" {
		t.Fatalf("large tail = %q, want %q", got, "Tail reply")
	}
}

// Sending a new message to an idle agy session must never briefly flash the
// previous turn's completed response before agy repaints the new turn prompt,
// even when USER_INPUT is already logged and the previous reply used markdown
// links/formatting that render differently on the PTY.
func TestAgyScreenLiveDoesNotFlashPreviousTurnOnNewMessage(t *testing.T) {
	d := meshDaemon(t, "agy-no-flash")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "transcript_full.jsonl")
	initialLog := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nFirst question\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Updated [go.mod](file:///repo/go.mod) with ` + "`sqlite`" + `."}` + "\n"
	if err := os.WriteFile(logPath, []byte(initialLog), 0o600); err != nil {
		t.Fatal(err)
	}

	script := `stty -echo
rule="────────────────────────────────────────────────────────────────────────────────"
div="────────────────────────────────────────────────────────────"
while IFS= read -r cmd; do
  case "$cmd" in
    idle1)
      printf '\033[2J\033[H%s\n> First question\n\n  Updated go.mod with sqlite.\n\n%s\n>\n%s\n? for shortcuts                        auto · Gemini 4 Neon · high' "$div" "$rule" "$rule"
      ;;
    submit_race)
      printf '\033[2J\033[H%s\n> First question\n\n  Updated go.mod with sqlite.\n⣾  Thinking...\n%s\n>\n%s\nesc to cancel                          auto · Gemini 4 Neon · high' "$div" "$rule" "$rule"
      ;;
    turn2_prompt)
      printf '\033[2J\033[H%s\n> First question\n\n  Updated go.mod with sqlite.\n\n%s\n> Second question\n⣾  Thinking...\n%s\n>\n%s\nesc to cancel                          auto · Gemini 4 Neon · high' "$div" "$div" "$rule" "$rule"
      ;;
    turn2_stream)
      printf '\033[2J\033[H%s\n> First question\n\n  Updated go.mod with sqlite.\n\n%s\n> Second question\n\n  Brand new reply!\n⠙  Generating...\n%s\n>\n%s\nesc to cancel                          auto · Gemini 4 Neon · high' "$div" "$div" "$rule" "$rule"
      ;;
  esac
done`

	s, err := session.Start(session.Spec{
		ID:      "agy-nf",
		NodeID:  d.config().NodeID,
		Agent:   "agy",
		Project: dir,
		Command: []string{"/bin/sh", "-c", script},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-nf", logPath)
	s.SetStatus(protocol.AgentDone)
	d.sessions.add(s)

	send := func(cmd string) {
		t.Helper()
		if _, err := s.Write([]byte(cmd + "\n")); err != nil {
			t.Fatal(err)
		}
	}

	// Render idle screen after Turn 1 completes.
	send("idle1")
	time.Sleep(150 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan *protocol.ChatLive, 32)
	go func() {
		_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{SessionId: "agy-nf"}, func(l *protocol.ChatLive) { got <- l })
	}()

	// Wait for initial empty WatchChat frame and allow idle baseline to capture.
	select {
	case l := <-got:
		if len(l.GetBlocks()) != 0 {
			t.Fatalf("initial idle frame emitted blocks: %q", texts(l.GetBlocks()))
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial WatchChat frame")
	}
	time.Sleep(200 * time.Millisecond)

	// User submits Turn 2: USER_INPUT is logged, status flips to AgentWorking,
	// and agy shows the working footer BEFORE painting "> Second question".
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nSecond question\n</USER_REQUEST>"}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	send("submit_race")
	s.SetStatus(protocol.AgentWorking)

	// Observe WatchChat for 350ms: must NEVER emit Turn 1's text, while live
	// status ("Thinking…") is shown immediately.
	sawStatus := false
	deadline := time.After(350 * time.Millisecond)
drain:
	for {
		select {
		case l := <-got:
			if txt := textBlocks(l.GetBlocks()); txt != "" {
				t.Fatalf("stale previous turn flashed on new message: %q", txt)
			}
			if statusBlock(l.GetBlocks()) == "Thinking…" {
				sawStatus = true
			}
		case <-deadline:
			break drain
		}
	}
	if !sawStatus {
		t.Fatal("expected Thinking… activity status while waiting for Turn 2")
	}

	// Once agy paints the new turn prompt and streams Turn 2, it appears live.
	send("turn2_prompt")
	time.Sleep(150 * time.Millisecond)
	send("turn2_stream")
	for {
		select {
		case l := <-got:
			if textBlocks(l.GetBlocks()) == "Brand new reply!" && statusBlock(l.GetBlocks()) == "Generating…" {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for Turn 2 live stream")
		}
	}
}

// Even when Turn 1's logged markdown differs slightly (e.g. <br> in tables) OR
// the viewport shifts on submit (composer shrinks / spinner scrolls 1 line) OR
// the user submits the exact same prompt twice, Turn 1 must never flash as live
// text before Turn 2's prompt is painted on screen.
func TestAgyScreenLiveDoesNotFlashOnViewportShiftOrSamePrompt(t *testing.T) {
	d := meshDaemon(t, "agy-no-flash-shift")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "transcript_full.jsonl")
	initialLog := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n계속\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"요약:\n\n| 항목 | 설명 |\n| --- | --- |\n| A | 첫 줄<br>둘째 줄 |"}` + "\n"
	if err := os.WriteFile(logPath, []byte(initialLog), 0o600); err != nil {
		t.Fatal(err)
	}

	script := `stty -echo
rule="────────────────────────────────────────────────────────────────────────────────"
div="────────────────────────────────────────────────────────────"
while IFS= read -r cmd; do
  case "$cmd" in
    idle_tall_composer)
      printf '\033[2J\033[H%s\n> 계속\n\n  ┌──────┬───────────────┐\n  │ 항목 │ 설명          │\n  ├──────┼───────────────┤\n  │ A    │ 첫 줄 둘째 줄 │\n  └──────┴───────────────┘\n\n%s\n> 계속\n> 두번째줄\n%s\n? for shortcuts                        auto · Gemini 4 Neon · high' "$div" "$rule" "$rule"
      ;;
    submit_shifted)
      printf '\033[2J\033[H%s\n> 계속\n\n  요약:\n\n  ┌──────┬───────────────┐\n  │ 항목 │ 설명          │\n  ├──────┼───────────────┤\n  │ A    │ 첫 줄 둘째 줄 │\n  └──────┴───────────────┘\n⣾  Thinking...\n%s\n>\n%s\nesc to cancel                          auto · Gemini 4 Neon · high' "$div" "$rule" "$rule"
      ;;
    turn2_stream)
      printf '\033[2J\033[H%s\n> 계속\n\n  요약:\n\n  ┌──────┬───────────────┐\n  │ 항목 │ 설명          │\n  ├──────┼───────────────┤\n  │ A    │ 첫 줄 둘째 줄 │\n  └──────┴───────────────┘\n\n%s\n> 계속\n\n  새 응답입니다.\n⠙  Generating...\n%s\n>\n%s\nesc to cancel                          auto · Gemini 4 Neon · high' "$div" "$div" "$rule" "$rule"
      ;;
  esac
done`

	s, err := session.Start(session.Spec{
		ID:      "agy-nf-shift",
		NodeID:  d.config().NodeID,
		Agent:   "agy",
		Project: dir,
		Command: []string{"/bin/sh", "-c", script},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-nf-shift", logPath)
	s.SetStatus(protocol.AgentDone)
	d.sessions.add(s)

	send := func(cmd string) {
		t.Helper()
		if _, err := s.Write([]byte(cmd + "\n")); err != nil {
			t.Fatal(err)
		}
	}

	send("idle_tall_composer")
	time.Sleep(150 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan *protocol.ChatLive, 32)
	go func() {
		_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{SessionId: "agy-nf-shift"}, func(l *protocol.ChatLive) { got <- l })
	}()

	select {
	case <-got:
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial WatchChat frame")
	}
	time.Sleep(200 * time.Millisecond)

	// User submits identical prompt "계속": composer shrinks uncovering "요약:"
	// above the table, status flips to AgentWorking, USER_INPUT is logged,
	// while the 2nd "> 계속" is not yet painted.
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n계속\n</USER_REQUEST>"}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	send("submit_shifted")
	s.SetStatus(protocol.AgentWorking)

	deadline := time.After(350 * time.Millisecond)
drain:
	for {
		select {
		case l := <-got:
			if txt := textBlocks(l.GetBlocks()); txt != "" {
				t.Fatalf("stale previous turn flashed on viewport shift: %q", txt)
			}
		case <-deadline:
			break drain
		}
	}

	// Once the 2nd "> 계속" paints and Turn 2 streams, it must appear immediately.
	send("turn2_stream")
	for {
		select {
		case l := <-got:
			if textBlocks(l.GetBlocks()) == "새 응답입니다." {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for Turn 2 live reply after same-prompt turn")
		}
	}
}

// Rapid disconnect + reconnect on a screen-polled liveChat synchronously clears
// old screen blocks and fences out any in-flight poller from the cancelled
// generation so follower 2 never sees stale blocks or gets its stream clobbered.
func TestScreenLiveRapidDisconnectReconnectFencesStalePoller(t *testing.T) {
	var h liveHub
	k := liveKey("agy-race", "")
	var size atomic.Int64

	poller1Started := make(chan struct{})
	poller1Release := make(chan struct{})
	poller1Done := make(chan bool, 1)
	var gen1 atomic.Uint64

	// Follower 1 connects; poller 1 emits "Stale text" on tick 1, then blocks
	// inside poll() on tick 2 while follower 1 disconnects and follower 2 connects.
	var tick1 atomic.Int32
	feed1, stop1 := h.followWith(k, size.Load, func(gen uint64) func(func() int64) (bool, int64) {
		gen1.Store(gen)
		return func(sz func() int64) (bool, int64) {
			n := tick1.Add(1)
			if n == 1 {
				h.takeForGen(gen, livePost{
					Session: "agy-race",
					Step:    "screen:1",
					Pieces:  []livePiece{{Kind: "text", Index: 0, Text: "Stale text"}},
				})
				return true, sz()
			}
			if n == 2 {
				close(poller1Started)
				<-poller1Release
				ok := h.takeForGen(gen, livePost{
					Session: "agy-race",
					Step:    "screen:1",
					Pieces:  []livePiece{{Kind: "text", Index: 0, Text: " CORRUPT"}},
				})
				poller1Done <- ok
			}
			return true, sz()
		}
	})

	// Wait until follower 1 sees "Stale text" and poller 1 is parked mid-tick 2.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case l := <-feed1:
			if texts(l.GetBlocks()) == "Stale text" {
				goto parked
			}
		case <-deadline:
			t.Fatal("timed out waiting for follower 1 text")
		}
	}
parked:
	select {
	case <-poller1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for poller 1 tick 2")
	}

	// Disconnect follower 1 while poller 1 is still mid-poll, and immediately
	// reconnect follower 2 with a fresh poller.
	stop1()

	var tick2 atomic.Int32
	feed2, stop2 := h.followWith(k, size.Load, func(gen uint64) func(func() int64) (bool, int64) {
		return func(sz func() int64) (bool, int64) {
			switch tick2.Add(1) {
			case 1:
				h.takeForGen(gen, livePost{
					Session: "agy-race",
					Step:    "screen:1",
					Pieces:  []livePiece{{Kind: "text", Index: 0, Text: "Hello"}},
				})
			case 2:
				h.takeForGen(gen, livePost{
					Session: "agy-race",
					Step:    "screen:1",
					Pieces:  []livePiece{{Kind: "text", Index: 0, Text: " world!"}},
				})
			}
			return true, sz()
		}
	})
	defer stop2()

	// Follower 2's initial snapshot must be empty (not "Stale text").
	initLive := <-feed2
	if len(initLive.GetBlocks()) != 0 {
		t.Fatalf("follower 2 saw stale initial blocks: %q", texts(initLive.GetBlocks()))
	}

	// Wait for follower 2's first chunk, then release the stale poller 1 so it
	// races directly against follower 2's second monotonic delta.
	deadline = time.After(3 * time.Second)
	for {
		select {
		case l := <-feed2:
			if texts(l.GetBlocks()) == "Hello" {
				goto releaseStale
			}
		case <-deadline:
			t.Fatal("timed out waiting for follower 2 initial text")
		}
	}
releaseStale:
	close(poller1Release)
	if ok := <-poller1Done; ok {
		t.Fatalf("stale poller (gen %d) was allowed to mutate active chat", gen1.Load())
	}

	// Follower 2 must cleanly receive "Hello world!" without clobbering or corruption.
	deadline = time.After(3 * time.Second)
	for {
		select {
		case l := <-feed2:
			if got := texts(l.GetBlocks()); got == "Hello world!" {
				return
			} else if strings.Contains(got, "CORRUPT") || got == " world!" {
				t.Fatalf("follower 2 stream corrupted: %q", got)
			}
		case <-deadline:
			t.Fatal("timed out waiting for follower 2 delta")
		}
	}
}

// While an agy coordinator is idle at its ">" prompt with active Swarm/Agent
// status rows in the bottom chrome, screenLivePoller must surface those live
// activity lines to WatchChat (without shortcut chrome) and clear them once
// the Swarm finishes.
func TestAgyScreenLiveEmitsSwarmActivityWhileCoordinatorIdle(t *testing.T) {
	d := meshDaemon(t, "agy-swarm-idle")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "transcript_full.jsonl")
	if err := os.WriteFile(logPath, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\n/swarm\n</USER_REQUEST>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	script := `stty -echo
rule="────────────────────────────────────────────────────────────────────────────────"
div="────────────────────────────────────────────────────────────"
while IFS= read -r cmd; do
  case "$cmd" in
    swarm1)
      printf '\033[2J\033[H%s\n> /swarm\n\n  Started workers.\n\n%s\n>\n%s\n● Swarm(Plugin UI)  coordinator: @ui-schema · 69 posts · alt+s board · alt+x dismiss\n● Agent(worker: Swarm Worker (ui-schema))  Working · 1m10s' "$div" "$rule" "$rule"
      ;;
    swarm2)
      printf '\033[2J\033[H%s\n> /swarm\n\n  Started workers.\n\n%s\n>\n%s\n● Swarm(Plugin UI)  coordinator: @ui-schema · 70 posts · alt+s board · alt+x dismiss\n● Agent(worker: Swarm Worker (ui-schema))  Running tests · 1m25s' "$div" "$rule" "$rule"
      ;;
    done)
      printf '\033[2J\033[H%s\n> /swarm\n\n  Started workers.\n\n%s\n>\n%s\n● Swarm(Plugin UI)  Done · 71 posts · alt+s board · alt+x dismiss' "$div" "$rule" "$rule"
      ;;
  esac
done`

	s, err := session.Start(session.Spec{
		ID:      "agy-sw",
		NodeID:  d.config().NodeID,
		Agent:   "agy",
		Project: dir,
		Command: []string{"/bin/sh", "-c", script},
		Cols:    120,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-sw", logPath)
	s.SetStatus(protocol.AgentDone) // coordinator idle at ">"
	d.sessions.add(s)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan *protocol.ChatLive, 32)
	go func() {
		_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{SessionId: "agy-sw"}, func(l *protocol.ChatLive) { got <- l })
	}()

	waitFor := func(what string, ok func(*protocol.ChatLive) bool) {
		t.Helper()
		for {
			select {
			case l := <-got:
				if ok(l) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	send := func(cmd string) {
		t.Helper()
		if _, err := s.Write([]byte(cmd + "\n")); err != nil {
			t.Fatal(err)
		}
	}

	waitFor("initial snapshot", func(l *protocol.ChatLive) bool { return len(l.GetBlocks()) == 0 })

	send("swarm1")
	waitFor("idle swarm activity", func(l *protocol.ChatLive) bool {
		st := statusBlock(l.GetBlocks())
		return textBlocks(l.GetBlocks()) == "" &&
			strings.Contains(st, "Swarm(Plugin UI) · coordinator: @ui-schema · 69 posts") &&
			strings.Contains(st, "Agent(worker: Swarm Worker (ui-schema)) · Working · 1m10s") &&
			!strings.Contains(st, "alt+s")
	})

	send("swarm2")
	waitFor("updated swarm activity", func(l *protocol.ChatLive) bool {
		st := statusBlock(l.GetBlocks())
		return strings.Contains(st, "70 posts") && strings.Contains(st, "Running tests · 1m25s")
	})

	send("done")
	waitFor("cleared swarm activity", func(l *protocol.ChatLive) bool { return len(l.GetBlocks()) == 0 })
}

func TestLiveSuggestionEndpointAndScreenGhostFallback(t *testing.T) {
	d := meshDaemon(t, "claude-ghost")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	dir := t.TempDir()
	script := `
while IFS= read -r cmd; do
  case "$cmd" in
    ghost1)
      printf '\033[2J\033[H'
      printf 'All checks passed.\n'
      printf '──────────────────────────────────────────────────\n'
      printf '❯\302\240\033[2mRun go test and commit\033[0m\n'
      printf '──────────────────────────────────────────────────\n'
      printf '  ? for shortcuts\n'
      ;;
    clear)
      printf '\033[2J\033[H'
      printf '──────────────────────────────────────────────────\n'
      printf '❯ \n'
      printf '──────────────────────────────────────────────────\n'
      printf '  ? for shortcuts\n'
      ;;
  esac
done
`
	s, err := session.Start(session.Spec{
		ID:      "claude-ghost",
		NodeID:  d.config().NodeID,
		Agent:   "claude",
		Project: dir,
		Command: []string{"/bin/sh", "-c", script},
		Cols:    100,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetStatus(protocol.AgentDone)
	d.sessions.add(s)

	got := make(chan *protocol.ChatLive, 32)
	go func() {
		_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{SessionId: "claude-ghost"}, func(l *protocol.ChatLive) { got <- l })
	}()

	waitFor := func(what string, ok func(*protocol.ChatLive) bool) {
		t.Helper()
		for {
			select {
			case l := <-got:
				if ok(l) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	waitFor("initial snapshot", func(l *protocol.ChatLive) bool { return len(l.GetBlocks()) == 0 })

	// 1. ScreenGhost fallback extracts dim ghost text from Claude's PTY prompt
	// box, drawn as Claude Code 2.1 draws it: a no-break space after the
	// marker, then the suggestion in SGR dim.
	if _, err := s.Write([]byte("ghost1\n")); err != nil {
		t.Fatal(err)
	}
	waitFor("screen ghost suggestion", func(l *protocol.ChatLive) bool {
		return suggestionBlock(l.GetBlocks()) == "Run go test and commit"
	})

	// While the agent asks the user something, the screen offers nothing,
	// and once it rests at its prompt again the suggestion is read again.
	s.SetStatus(protocol.AgentWaiting)
	waitFor("no suggestion while waiting", func(l *protocol.ChatLive) bool { return suggestionBlock(l.GetBlocks()) == "" })
	s.SetStatus(protocol.AgentDone)
	waitFor("screen ghost suggestion again", func(l *protocol.ChatLive) bool {
		return suggestionBlock(l.GetBlocks()) == "Run go test and commit"
	})

	// 2. Native /suggestion push takes precedence over PTY screen fallback.
	postSuggestion := func(token, text string) int {
		t.Helper()
		body, _ := json.Marshal(liveSuggestionReq{Session: "claude-ghost", Token: token, Text: text})
		client := &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", d.liveSocket)
			},
		}}
		resp, err := client.Post("http://mako/suggestion", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := postSuggestion("wrong-token", "spoofed"); code != http.StatusForbidden {
		t.Fatalf("wrong token status = %d, want 403", code)
	}
	if code := postSuggestion(d.liveToken("claude-ghost"), "Add integration tests"); code != http.StatusNoContent {
		t.Fatalf("valid token status = %d, want 204", code)
	}
	waitFor("native suggestion", func(l *protocol.ChatLive) bool {
		return suggestionBlock(l.GetBlocks()) == "Add integration tests"
	})

	// Screen clearing does not clobber native suggestion once native channel is active.
	if _, err := s.Write([]byte("clear\n")); err != nil {
		t.Fatal(err)
	}
	// Starting a streaming reply automatically clears the active suggestion.
	d.live.take(livePost{
		Session: "claude-ghost",
		Step:    "t1:0",
		Pieces:  []livePiece{{Kind: "text", Index: 0, Text: "Working on it"}},
	})
	waitFor("suggestion cleared on reply stream", func(l *protocol.ChatLive) bool {
		return suggestionBlock(l.GetBlocks()) == "" && textBlocks(l.GetBlocks()) == "Working on it"
	})
}

// The hub keeps one suggestion per session, ahead of the reply's blocks;
// the mod's pushes outrank the screen; a step that begins clears it, and a
// late post of a step already seen does not.
func TestLiveSuggestionLifecycle(t *testing.T) {
	var h liveHub
	key := liveKey("s", "")
	h.take(livePost{Session: "s", Step: "t1:0", Pieces: []livePiece{{Kind: "thinking", Index: 0, Text: "Thinking"}}})
	h.setSuggestion("s", "  Run the tests\n")
	blocks := h.blocks(key)
	if len(blocks) != 2 || blocks[0].GetKind() != protocol.LiveKindSuggestion || blocks[0].GetText() != "Run the tests" {
		t.Fatalf("blocks = %v, want the trimmed suggestion first", blocks)
	}
	if last := blocks[len(blocks)-1]; last.GetKind() != "thinking" {
		t.Fatalf("last block = %v, want the reply's thinking line", last)
	}

	h.take(livePost{Session: "s", Step: "t1:0", End: true, Pieces: []livePiece{{Kind: "text", Index: 1, Text: "Done."}}})
	if got := suggestionBlock(h.blocks(key)); got != "Run the tests" {
		t.Fatalf("after a late post of the same step, suggestion = %q", got)
	}

	gen := h.chats[key].gen
	h.setSuggestionForGen(gen, "s", "read off the screen")
	if got := suggestionBlock(h.blocks(key)); got != "Run the tests" {
		t.Fatalf("screen fallback replaced a pushed suggestion: %q", got)
	}

	h.take(livePost{Session: "s", Step: "t2:0", Pieces: []livePiece{{Kind: "text", Index: 0, Text: "On it"}}})
	if got := suggestionBlock(h.blocks(key)); got != "" {
		t.Fatalf("a new step kept the suggestion %q", got)
	}

	h.setSuggestion("s", "Commit the changes")
	h.clearSuggestion("s")
	if got := suggestionBlock(h.blocks(key)); got != "" {
		t.Fatalf("clearSuggestion kept %q", got)
	}

	// Without a push, the screen fallback of the current look-out is heard,
	// and a superseded look-out's is not.
	h.setSuggestionForGen(0, "other", "nobody follows this chat")
	if got := suggestionBlock(h.blocks(liveKey("other", ""))); got != "" {
		t.Fatalf("a chat that does not exist got %q", got)
	}
	feed, stop := h.follow(liveKey("screen", ""), func() int64 { return 0 })
	<-feed
	c := h.chats[liveKey("screen", "")]
	h.setSuggestionForGen(c.gen-1, "screen", "stale")
	if got := suggestionBlock(h.blocks(liveKey("screen", ""))); got != "" {
		t.Fatalf("a superseded look-out set %q", got)
	}
	h.setSuggestionForGen(c.gen, "screen", "Run go vet")
	if got := suggestionBlock(h.blocks(liveKey("screen", ""))); got != "Run go vet" {
		t.Fatalf("screen suggestion = %q", got)
	}
	stop()
	if got := suggestionBlock(h.blocks(liveKey("screen", ""))); got != "" {
		t.Fatalf("the last follower left and the screen suggestion %q stayed", got)
	}
}

// A process that ends forgets the suggestion its mod pushed, and that it
// pushed one, so that the screen is read again for one started under the
// same ID, which may run without the mod.
func TestLiveSuggestionResetsWhenTheProcessEnds(t *testing.T) {
	var h liveHub
	key := liveKey("s", "")
	feed, stop := h.follow(key, func() int64 { return 0 })
	defer stop()
	<-feed
	h.setSuggestion("s", "Run the tests")
	gen := h.chats[key].gen
	h.resetSuggestion("s")
	if got := suggestionBlock(h.blocks(key)); got != "" {
		t.Fatalf("after the process ended, suggestion = %q", got)
	}
	h.setSuggestionForGen(gen, "s", "read off the screen")
	if got := suggestionBlock(h.blocks(key)); got != "read off the screen" {
		t.Fatalf("the screen fallback stayed off after a reset: %q", got)
	}
	h.resetSuggestion("unknown") // a session with no chat is no matter
}

func TestLiveSuggestionEndpointRejects(t *testing.T) {
	d := meshDaemon(t, "claude-ghost-rejects")
	post := func(method string, body []byte) int {
		t.Helper()
		client := &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", d.liveSocket)
			},
		}}
		req, err := http.NewRequest(method, "http://mako/suggestion", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	body, _ := json.Marshal(liveSuggestionReq{Session: "nobody", Token: "x", Text: "hi"})
	if code := post(http.MethodGet, body); code != http.StatusBadRequest {
		t.Fatalf("GET status = %d, want 400", code)
	}
	if code := post(http.MethodPost, []byte("not json")); code != http.StatusBadRequest {
		t.Fatalf("bad body status = %d, want 400", code)
	}
	if code := post(http.MethodPost, body); code != http.StatusNotFound {
		t.Fatalf("unknown session status = %d, want 404", code)
	}
}

// A prompt with a blank line in it echoes as two paragraphs, the second
// indented as a reply is: the poller reads the screen against the prompt
// the transcript logged, so the second paragraph never streams as the
// assistant's.
func TestAgyScreenLiveKeepsAMultiParagraphPromptOutOfTheReply(t *testing.T) {
	d := meshDaemon(t, "agy-live-paragraphs")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "transcript_full.jsonl")
	user := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n[Mako project task: report to the parent.]\n\nReply with the single word READY.\n</USER_REQUEST>"}`
	if err := os.WriteFile(logPath, []byte(user+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `stty -echo
rule="────────────────────────────────────────────────────────────────────────────────"
div="────────────────────────────────────────────────────────────"
while IFS= read -r cmd; do
  printf '\033[2J\033[H%s\n> [Mako project task: report to the parent.]\n\n  Reply with the single word READY.\n\n  %s\n⣾  Generating...\n%s\n>\n%s\nesc to cancel                          auto · Gemini 4 Hydrogen · medium' "$div" "$cmd" "$rule" "$rule"
done`
	s, err := session.Start(session.Spec{
		ID: "agy-p", NodeID: d.config().NodeID, Agent: "agy", Project: dir,
		Command: []string{"/bin/sh", "-c", script}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-p", logPath)
	s.SetStatus(protocol.AgentWorking)
	d.sessions.add(s)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan *protocol.ChatLive, 32)
	go func() {
		_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{SessionId: "agy-p"}, func(l *protocol.ChatLive) { got <- l })
	}()
	if _, err := s.Write([]byte("READY\n")); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case l := <-got:
			text := textBlocks(l.GetBlocks())
			if strings.Contains(text, "single word") {
				t.Fatalf("the prompt's second paragraph streamed as the reply: %q", text)
			}
			if text == "READY" {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for the reply")
		}
	}
}

// agyScreenScript is a fake agy that paints, for each line it reads, the
// screen of that name in screens.
func agyScreenScript(screens map[string]string) string {
	var b strings.Builder
	b.WriteString("stty -echo\nwhile IFS= read -r cmd; do\n  case \"$cmd\" in\n")
	for name, screen := range screens {
		fmt.Fprintf(&b, "    %s) printf '\\033[2J\\033[H%%s' %s ;;\n", name, shellQuote(screen))
	}
	b.WriteString("  esac\ndone")
	return b.String()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

const (
	agyTestDivider = "────────────────────────────────────────────────────────────"
	agyTestRule    = "────────────────────────────────────────────────────────────────────────────────"
	agyTestIdle    = agyTestRule + "\n>\n" + agyTestRule + "\n? for shortcuts                        auto · Gemini 4 Neon · high"
	agyTestWorking = "⣾  Generating...\n" + agyTestRule + "\n>\n" + agyTestRule + "\nesc to cancel                          auto · Gemini 4 Neon · high"
)

func agyUserRecord(step int, text string) string {
	content, _ := json.Marshal("<USER_REQUEST>\n" + text + "\n</USER_REQUEST>")
	return fmt.Sprintf(`{"step_index":%d,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":%s}`, step, content) + "\n"
}

func agyReplyRecord(step int, text string) string {
	content, _ := json.Marshal(text)
	return fmt.Sprintf(`{"step_index":%d,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":%s}`, step, content) + "\n"
}

func agyToolCallRecord(step int, text, toolName string) string {
	content, _ := json.Marshal(text)
	tool, _ := json.Marshal(toolName)
	return fmt.Sprintf(`{"step_index":%d,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":%s,"tool_calls":[{"name":%s,"args":{}}]}`, step, content, tool) + "\n"
}

func agyGenericRecord(step int, text string) string {
	content, _ := json.Marshal(text)
	return fmt.Sprintf(`{"step_index":%d,"source":"MODEL","type":"GENERIC","status":"DONE","content":%s}`, step, content) + "\n"
}

func agySystemMessageRecord(step int, text string) string {
	content, _ := json.Marshal(text)
	return fmt.Sprintf(`{"step_index":%d,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":%s}`, step, content) + "\n"
}

// agyScreens is a fake agy session painting screens, its transcript, and a
// screen poller of it the test ticks itself: each tick falls where the
// test means it to, as the look-out's ticks fall where they will, before
// or after the session's status catches up with its log and screen.
type agyScreens struct {
	t       *testing.T
	s       *session.Session
	logPath string
	hub     liveHub
	key     string
	poll    func(size func() int64) (bool, int64)
}

const agyScreensGen = 1

// startAgyScreens starts a fake agy session painting screens, status, its
// transcript holding log.
func startAgyScreens(t *testing.T, log string, status protocol.AgentStatus, screens map[string]string) *agyScreens {
	t.Helper()
	dir := t.TempDir()
	a := &agyScreens{t: t, logPath: filepath.Join(dir, "transcript_full.jsonl")}
	if err := os.WriteFile(a.logPath, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "agy-screens", Agent: "agy", Project: dir,
		Command: []string{"/bin/sh", "-c", agyScreenScript(screens)}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetConversation("conv-agy-screens", a.logPath)
	s.SetStatus(status)
	a.s = s
	a.key = liveKey(s.ID(), "")
	a.hub.mu.Lock()
	a.hub.chat(a.key).gen = agyScreensGen
	a.hub.mu.Unlock()
	makePoll, _ := screenPollerFactory(&a.hub, s)
	a.poll = makePoll(agyScreensGen)
	return a
}

// show paints screen and waits until the session's screen shows want.
func (a *agyScreens) show(screen, want string) {
	a.t.Helper()
	if _, err := a.s.Write([]byte(screen + "\n")); err != nil {
		a.t.Fatal(err)
	}
	waitFor(a.t, "screen "+screen+" never showed "+want, func() bool {
		text, err := a.s.PlainTextUnwrapped()
		return err == nil && strings.Contains(text, want)
	})
}

// log appends records to the transcript.
func (a *agyScreens) log(records string) {
	a.t.Helper()
	f, err := os.OpenFile(a.logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		a.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(records); err != nil {
		a.t.Fatal(err)
	}
}

// tick runs one look-out tick of the poller.
func (a *agyScreens) tick() {
	a.poll(func() int64 {
		fi, err := os.Stat(a.logPath)
		if err != nil {
			return 0
		}
		return fi.Size()
	})
}

// wantLive fails unless the live text the ticks posted is want.
func (a *agyScreens) wantLive(want string) {
	a.t.Helper()
	if got := textBlocks(a.hub.blocks(a.key)); got != want {
		a.t.Fatalf("live text %q, want %q", got, want)
	}
}

// A newer prompt that starts with the whole previous one, painted before
// agy logs it, while the previous turn is still the latest logged: its
// further lines are no reply. Nothing is read of the turn until its prompt
// is logged, and then only below the echo of all of it.
func TestAgyScreenLiveReadsNothingBelowANewerPromptNotLoggedYet(t *testing.T) {
	const first, second = "Reply with the single word READY.", "Reply with the single word READY.\nThen say DONE."
	a := startAgyScreens(t, agyUserRecord(0, first)+agyReplyRecord(1, "READY"), protocol.AgentDone, map[string]string{
		"idle": agyTestDivider + "\n> " + first + "\n\n  READY\n\n" + agyTestIdle,
		"next": agyTestDivider + "\n> " + first + "\n\n  READY\n\n" + agyTestDivider + "\n> " + first + "\n  Then say DONE.\n\n  DONE\n" + agyTestWorking,
	})
	a.show("idle", "? for shortcuts")
	a.tick() // the idle baseline is taken

	a.show("next", "Then say DONE.")
	a.s.SetStatus(protocol.AgentWorking)
	a.tick()
	a.wantLive("")

	a.log(agyUserRecord(2, second))
	a.tick()
	a.wantLive("DONE")
}

// A prompt of paragraphs agy has painted only part of, the whole of it
// logged: its painted paragraphs are no reply, as where its echo ends is
// not known until agy paints all of it.
func TestAgyScreenLiveReadsNothingBelowAPartlyPaintedPrompt(t *testing.T) {
	const prompt = "HEADER\n\nFIRST PARAGRAPH\n\nSECOND PARAGRAPH"
	a := startAgyScreens(t, agyUserRecord(0, prompt), protocol.AgentWorking, map[string]string{
		"partly": agyTestDivider + "\n> HEADER\n\n  FIRST PARAGRAPH\n" + agyTestWorking,
		"whole":  agyTestDivider + "\n> HEADER\n\n  FIRST PARAGRAPH\n\n  SECOND PARAGRAPH\n\n  done\n" + agyTestWorking,
	})
	a.show("partly", "FIRST PARAGRAPH")
	a.tick()
	a.wantLive("")
	a.show("whole", "done")
	a.tick()
	a.wantLive("done")
}

// Watching a session while idle reads its idle screen against its latest
// logged prompt, as a working one is: the baseline is the reply alone, not
// the prompt's later paragraphs with it, so a next reply that repeats them
// is not taken for the previous turn's. agy logs a prompt as it is sent
// and paints its turn, while the session reads working only once its hooks
// or screen tell: an idle read meanwhile, of the prompt logged or of the
// turn painted, takes no baseline of that turn.
func TestAgyScreenLiveIdleBaselineIsReadAgainstTheLoggedPrompt(t *testing.T) {
	const first = "[Mako project task: report to the parent.]\n\nReply with the single word READY."
	for _, tc := range []struct {
		name string
		// turn logs the next prompt and paints its turn, ticking as it goes.
		turn func(log, paint, tick func())
	}{
		{"read at rest", func(log, paint, _ func()) {
			log()
			paint()
		}},
		{"read once the prompt is logged", func(log, paint, tick func()) {
			log()
			tick()
			paint()
			tick()
		}},
		{"read once the turn is painted", func(log, paint, tick func()) {
			paint()
			tick()
			log()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := startAgyScreens(t, agyUserRecord(0, first)+agyReplyRecord(1, "READY"), protocol.AgentDone, map[string]string{
				"idle": agyTestDivider + "\n> [Mako project task: report to the parent.]\n\n  Reply with the single word READY.\n\n  READY\n\n" + agyTestIdle,
				"next": agyTestDivider + "\n> [Mako project task: report to the parent.]\n\n  Reply with the single word READY.\n\n  READY\n\n" +
					agyTestDivider + "\n> Repeat the sentence.\n\n  Reply with the single word READY.\n" + agyTestWorking,
			})
			a.show("idle", "? for shortcuts")
			a.tick()
			tc.turn(
				func() { a.log(agyUserRecord(2, "Repeat the sentence.")) },
				func() { a.show("next", "Repeat the sentence.") },
				a.tick,
			)
			a.s.SetStatus(protocol.AgentWorking)
			a.tick()
			a.wantLive("Reply with the single word READY.")
		})
	}
}

// unloggedPromptTurns are the two ways agy's screen shows a prompt of two
// paragraphs, "completely different question" and "NEW USER PARAGRAPH",
// not logged yet, while the latest logged prompt is not known to be
// answered: attached mid-turn, the latest logged prompt is an older,
// unrelated one; attached all along, the previous reply was logged after
// the last idle read, which so took its prompt as still awaiting one. Each
// starts the session on that screen, working.
var unloggedPromptTurns = []struct {
	name  string
	start func(t *testing.T) *agyScreens
}{
	{"attached mid-turn", func(t *testing.T) *agyScreens {
		a := startAgyScreens(t, agyUserRecord(0, "old topic")+agyReplyRecord(1, "old reply"), protocol.AgentWorking, map[string]string{
			"next": agyTestDivider + "\n> old topic\n\n  old reply\n\n" + agyUnloggedTurn,
		})
		a.show("next", "NEW USER PARAGRAPH")
		return a
	}},
	{"previous reply logged late", func(t *testing.T) *agyScreens {
		const previous = agyTestDivider + "\n> first question\n\n  first reply\n\n"
		a := startAgyScreens(t, agyUserRecord(0, "first question"), protocol.AgentDone, map[string]string{
			"idle": previous + agyTestIdle,
			"next": previous + agyUnloggedTurn,
		})
		a.show("idle", "? for shortcuts")
		a.tick() // the idle read: the prompt awaits its reply
		a.show("next", "NEW USER PARAGRAPH")
		a.s.SetStatus(protocol.AgentWorking)
		a.log(agyReplyRecord(1, "first reply"))
		return a
	}},
}

const agyUnloggedTurn = agyTestDivider + "\n> completely different question\n\n  NEW USER PARAGRAPH\n\n  reply\n" + agyTestWorking

// Once agy logs the prompt on screen, the reply is read below its echo,
// whatever was read of the turn before.
func TestAgyScreenLiveReadsAPromptOnceLoggedBelowItsEcho(t *testing.T) {
	for _, tc := range unloggedPromptTurns {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.start(t)
			a.log(agyUserRecord(2, "completely different question\n\nNEW USER PARAGRAPH"))
			a.tick()
			a.wantLive("reply")
		})
	}
}

// Before agy logs the new prompt, the poller fails closed rather than falling
// back to plain-text layout, so an unlogged multi-paragraph prompt's later
// paragraphs never leak as the assistant's reply. Once logged, the reply
// streams immediately (covered by TestAgyScreenLiveReadsAPromptOnceLoggedBelowItsEcho).
func TestAgyScreenLiveKeepsAnUnloggedPromptOutOfTheReply(t *testing.T) {
	for _, tc := range unloggedPromptTurns {
		t.Run(tc.name, func(t *testing.T) {
			a := tc.start(t)
			a.tick()
			a.wantLive("")
		})
	}
}

// Collapsed agy paste placeholders ("[Pasted text #N +M lines]" and
// "[Pasted text #N M chars]") match the expanded USER_INPUT prompt in the log
// without blacking out live streaming (including on a first/mid-turn attach
// without an idle baseline and when followed by another user paragraph).
func TestAgyScreenLiveStreamsWithPastePlaceholders(t *testing.T) {
	var lines43 []string
	for i := range 43 {
		if i == 15 {
			lines43 = append(lines43, "")
			continue
		}
		lines43 = append(lines43, fmt.Sprintf("pasted line %d", i+1))
	}
	pasted43 := strings.Join(lines43, "\n")
	pasted3500 := strings.Repeat("a", 3500)

	t.Run("multiline_paste_mid_turn", func(t *testing.T) {
		a := startAgyScreens(t, agyUserRecord(0, pasted43), protocol.AgentWorking, map[string]string{
			"work": agyTestDivider + "\n> [Pasted text #1 +42 lines]\n\n  Here is the fix.\n" + agyTestWorking,
		})
		a.show("work", "Here is the fix.")
		a.tick()
		a.wantLive("Here is the fix.")
	})

	t.Run("chars_paste_mid_turn", func(t *testing.T) {
		a := startAgyScreens(t, agyUserRecord(0, pasted3500), protocol.AgentWorking, map[string]string{
			"work": agyTestDivider + "\n> [Pasted text #1 3500 chars]\n\n  Summary ready.\n" + agyTestWorking,
		})
		a.show("work", "Summary ready.")
		a.tick()
		a.wantLive("Summary ready.")
	})

	t.Run("paste_plus_followup_user_paragraph", func(t *testing.T) {
		prompt := "line 1\nline 2\nline 3\nline 4\n\nExplain the panic."
		a := startAgyScreens(t, agyUserRecord(0, prompt), protocol.AgentWorking, map[string]string{
			"work": agyTestDivider + "\n> [Pasted text #1 +3 lines]\n\n  Explain the panic.\n\n  Found the nil deref.\n" + agyTestWorking,
		})
		a.show("work", "Found the nil deref.")
		a.tick()
		a.wantLive("Found the nil deref.")
	})
}

// A reactive wakeup (SYSTEM_MESSAGE after a tool-less PLANNER_RESPONSE with
// status "DONE") continues under the same USER_INPUT prompt echo; turnComplete
// returns to false so the wakeup response streams live even after an idle tick,
// and once the wakeup completes a subsequent unlogged turn still fails closed.
func TestAgyScreenLiveReactiveWakeupAfterSystemMessage(t *testing.T) {
	const prompt = "Run the background build and report back."
	initialLog := agyUserRecord(0, prompt) +
		agyToolCallRecord(1, "Starting background build.", "run_command") +
		agyGenericRecord(2, "started task bg-1") +
		agyReplyRecord(3, "Waiting for background build.")

	a := startAgyScreens(t, initialLog, protocol.AgentDone, map[string]string{
		"idle": agyTestDivider + "\n> " + prompt + "\n\n● Ran (go build) (ctrl+o to expand)\n  ⎿  started task bg-1\n\n  Waiting for background build.\n\n" + agyTestIdle,
		"wake": agyTestDivider + "\n> " + prompt + "\n\n● Ran (go build) (ctrl+o to expand)\n  ⎿  started task bg-1\n\n  Waiting for background build.\n\n▸ Thought for 1s, 42 tokens\n\n  Build succeeded cleanly!\n" + agyTestWorking,
		"next": agyTestDivider + "\n> " + prompt + "\n\n  Build succeeded cleanly!\n\n" + agyUnloggedTurn,
	})
	a.show("idle", "? for shortcuts")
	a.tick() // idle baseline captured while turnComplete == true

	// Background task completes: SYSTEM_MESSAGE logged under the same USER_INPUT.
	a.log(agySystemMessageRecord(4, "[Message] sender=bg-1 build exited 0"))
	a.show("wake", "Build succeeded cleanly!")
	a.s.SetStatus(protocol.AgentWorking)
	a.tick()
	a.wantLive("Build succeeded cleanly!")

	// Once the wakeup finishes with a final tool-less PLANNER_RESPONSE(DONE),
	// a newer unlogged multi-paragraph turn fails closed.
	a.log(agyReplyRecord(5, "Build succeeded cleanly!"))
	a.show("next", "NEW USER PARAGRAPH")
	a.tick()
	a.wantLive("")
}

// Multi-step tool turns keep turnComplete=false across PLANNER_RESPONSE(tool_calls)
// and GENERIC records (even if the session briefly reads non-working during tool
// confirmation), so the subsequent assistant prose streams live.
func TestAgyScreenLiveMultiStepToolTurnStreams(t *testing.T) {
	const prompt = "Run the tests and fix failures."
	log := agyUserRecord(0, prompt) +
		agyToolCallRecord(1, "Running tests first.", "run_command") +
		agyGenericRecord(2, "FAIL: TestFoo")

	a := startAgyScreens(t, log, protocol.AgentWaiting, map[string]string{
		"wait": agyTestDivider + "\n> " + prompt + "\n\n  Running tests first.\n\n● Ran (go test ./...) (ctrl+o to expand)\n  ⎿  FAIL: TestFoo\n\n" + agyTestIdle,
		"work": agyTestDivider + "\n> " + prompt + "\n\n  Running tests first.\n\n● Ran (go test ./...) (ctrl+o to expand)\n  ⎿  FAIL: TestFoo\n\n  Fixing TestFoo now.\n" + agyTestWorking,
	})
	a.show("wait", "FAIL: TestFoo")
	a.tick() // non-working tick mid-turn must NOT mark the turn complete

	a.show("work", "Fixing TestFoo now.")
	a.s.SetStatus(protocol.AgentWorking)
	a.tick()
	a.wantLive("Fixing TestFoo now.")
}

// Even when the latest logged turn is definitively complete (turnComplete=true),
// idle ticks must keep answered=false so ExtractBaseline captures the completed
// reply and Gate B continues suppressing stale pre-turn screen text on submit
// or wakeup (even when Gate A is inactive because awaitingReply==false and
// matchesLogged does not match due to markdown/table rendering differences).
func TestAgyScreenLiveIdleBaselineAndGateBSurviveCompletedTurn(t *testing.T) {
	const prompt = "continue"
	log := agyUserRecord(0, prompt) +
		agyReplyRecord(1, "Summary:\n\n| Col | Val |\n| --- | --- |\n| A | first<br>second |")

	t.Run("gate_b_suppresses_shifted_baseline_without_gate_a", func(t *testing.T) {
		a := startAgyScreens(t, log, protocol.AgentDone, map[string]string{
			"idle":  agyTestDivider + "\n> " + prompt + "\n\n  ┌─────┬──────────────┐\n  │ Col │ Val          │\n  ├─────┼──────────────┤\n  │ A   │ first second │\n  └─────┴──────────────┘\n\n" + agyTestRule + "\n> draft line 1\n> draft line 2\n" + agyTestRule + "\n? for shortcuts                        auto · Gemini 4 Neon · high",
			"shift": agyTestDivider + "\n> " + prompt + "\n\n  Summary:\n\n  ┌─────┬──────────────┐\n  │ Col │ Val          │\n  ├─────┼──────────────┤\n  │ A   │ first second │\n  └─────┴──────────────┘\n" + agyTestWorking,
			"reply": agyTestDivider + "\n> " + prompt + "\n\n  Summary:\n\n  ┌─────┬──────────────┐\n  │ Col │ Val          │\n  ├─────┼──────────────┤\n  │ A   │ first second │\n  └─────┴──────────────┘\n\n▸ Thought for 1s, 10 tokens\n\n  Fresh wakeup reply.\n" + agyTestWorking,
		})
		a.show("idle", "? for shortcuts")
		a.tick() // must capture idleText via ExtractBaseline with answered=false

		// SYSTEM_MESSAGE reopens the turn (turnComplete=false, awaitingReply=false),
		// so Gate A is inactive; only Gate B (idleText) suppresses the shifted
		// pre-turn screen text whose markdown differs from lastLogged.
		a.log(agySystemMessageRecord(2, "[Message] sender=bg-1 done"))
		a.show("shift", "Summary:")
		a.s.SetStatus(protocol.AgentWorking)
		a.tick()
		a.wantLive("")

		a.show("reply", "Fresh wakeup reply.")
		a.tick()
		a.wantLive("Fresh wakeup reply.")
	})

	t.Run("same_prompt_turn2_suppresses_until_painted", func(t *testing.T) {
		a := startAgyScreens(t, log, protocol.AgentDone, map[string]string{
			"idle": agyTestDivider + "\n> " + prompt + "\n\n  ┌─────┬──────────────┐\n  │ Col │ Val          │\n  ├─────┼──────────────┤\n  │ A   │ first second │\n  └─────┴──────────────┘\n\n" + agyTestRule + "\n> draft line 1\n> draft line 2\n" + agyTestRule + "\n? for shortcuts                        auto · Gemini 4 Neon · high",
			"race": agyTestDivider + "\n> " + prompt + "\n\n  Summary:\n\n  ┌─────┬──────────────┐\n  │ Col │ Val          │\n  ├─────┼──────────────┤\n  │ A   │ first second │\n  └─────┴──────────────┘\n" + agyTestWorking,
			"turn2": agyTestDivider + "\n> " + prompt + "\n\n  Summary:\n\n  ┌─────┬──────────────┐\n  │ Col │ Val          │\n  ├─────┼──────────────┤\n  │ A   │ first second │\n  └─────┴──────────────┘\n\n" +
				agyTestDivider + "\n> " + prompt + "\n\n  Fresh Turn 2 reply.\n" + agyTestWorking,
		})
		a.show("idle", "? for shortcuts")
		a.tick()

		a.log(agyUserRecord(2, prompt))
		a.show("race", "Summary:")
		a.s.SetStatus(protocol.AgentWorking)
		a.tick()
		a.wantLive("")

		a.show("turn2", "Fresh Turn 2 reply.")
		a.tick()
		a.wantLive("Fresh Turn 2 reply.")
	})
}

// A chat watched as its session sleeps is told its watch is over, rather
// than left on a stream nothing comes on once the session wakes.
func TestAWatchedChatEndsAsItsSessionSleeps(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	claude := filepath.Join(bin, "claude")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in --help|-h|--version) exit 0;; esac; done\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, c := startTestDaemonForGoalWithConfig(t, func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{"claude": {Command: []string{claude}}}
	})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// watch follows the chat until what is posted as text comes, and then
	// until the watch ends.
	watch := func(text string) (heard, ended chan struct{}) {
		heard, ended = make(chan struct{}), make(chan struct{})
		var once sync.Once
		go func() {
			defer close(ended)
			_ = c.WatchChat(ctx, &protocol.WatchChat{SessionId: id}, func(l *protocol.ChatLive) {
				if texts(l.GetBlocks()) == text {
					once.Do(func() { close(heard) })
				}
			})
		}()
		return heard, ended
	}
	wait := func(what string, ch chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("%s: never", what)
		}
		if ctx.Err() != nil {
			t.Fatalf("%s: only as the test gave up", what)
		}
	}
	post := func(text string) {
		d.live.take(livePost{Session: id, Step: text, Pieces: []livePiece{{Kind: "text", Text: text}}})
	}

	post("one")
	heard, ended := watch("one")
	wait("the reply before the sleep", heard)
	if _, err := d.sleepSession(id); err != nil {
		t.Fatal(err)
	}
	wait("the end of the watch", ended)
	if _, err := d.attachSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	post("two")
	heard, _ = watch("two")
	wait("the reply after the wake", heard)
}
