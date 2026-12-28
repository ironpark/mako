package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// queueCodex stands in for a codex program with one thread, whose queue does as
// that of Codex 0.180.0 does: an interrupted turn holds it until another turn
// begins, however that does and through a restart, and nothing says so. A turn
// that ends otherwise has the next of the queue begin one. What began a turn is
// in its log a moment after that, or never, if the turn was stopped before.
type queueCodex struct {
	path  string // of the file it keeps its state in between restarts
	mu    sync.Mutex
	conns map[*websocket.Conn]bool
	queueState
	active, text string // the turn on, and what it began with
}

type queueState struct {
	Rollout string
	Held    bool
	Queue   []queuedText
	Took    []string // what turns began with
	N       int
}

type queuedText struct{ ID, Client, Text string }

const queueThread = "0199e2a0-1111-7000-8000-000000000001"

// runQueueCodex is the test binary as that program.
func runQueueCodex(path string) {
	at := slices.Index(os.Args, "--listen")
	switch {
	case slices.Contains(os.Args, "--help"):
		fmt.Println("codex app-server --listen <addr> --remote <addr>")
		return
	case at < 0: // its terminal
		time.Sleep(time.Minute)
		return
	}
	c := &queueCodex{path: path, conns: map[*websocket.Conn]bool{}}
	c.queueState = readQueueState(path)
	ln, err := net.Listen("unix", strings.TrimPrefix(os.Args[at+1], "unix://"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = http.Serve(ln, c)
}

func readQueueState(path string) (st queueState) {
	b, _ := os.ReadFile(path)
	_ = json.Unmarshal(b, &st)
	return st
}

func (c *queueCodex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	c.mu.Lock()
	c.conns[conn] = true
	c.mu.Unlock()
	for {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				ClientUserMessageID, QueuedSubmissionID string
				Input                                   []struct{ Text string }
			}
		}
		if conn.ReadJSON(&req) != nil {
			c.mu.Lock()
			delete(c.conns, conn)
			c.mu.Unlock()
			return
		}
		if len(req.ID) == 0 {
			continue
		}
		c.mu.Lock()
		p, text := req.Params, ""
		if len(p.Input) > 0 {
			text = p.Input[0].Text
		}
		result, after := map[string]any{}, func() {}
		switch req.Method {
		case "thread/loaded/list":
			result["data"] = []string{queueThread}
		case "thread/read", "thread/resume":
			result["thread"] = map[string]any{"id": queueThread, "path": c.Rollout, "status": map[string]any{"type": "idle"}}
		case "turn/start":
			if c.active == "" {
				after = c.begin(p.ClientUserMessageID, text)
			}
			result["turn"] = map[string]any{"id": c.active, "status": "inProgress"}
		case "turn/interrupt":
			after = func() { c.end("interrupted") }
		case "thread/queue/add":
			c.N++
			q := queuedText{fmt.Sprint("q", c.N), p.ClientUserMessageID, text}
			c.Queue = append(c.Queue, q)
			result["queuedSubmission"] = map[string]any{"id": q.ID, "clientUserMessageId": q.Client}
			after = c.next
		case "thread/queue/delete":
			n := len(c.Queue)
			c.Queue = slices.DeleteFunc(c.Queue, func(q queuedText) bool { return q.ID == p.QueuedSubmissionID })
			result["deleted"] = len(c.Queue) < n
		}
		_ = conn.WriteJSON(map[string]any{"id": req.ID, "result": result})
		after()
		c.save()
		c.mu.Unlock()
	}
}

func (c *queueCodex) save() {
	b, _ := json.Marshal(c.queueState)
	if os.WriteFile(c.path+".new", b, 0o600) == nil {
		_ = os.Rename(c.path+".new", c.path)
	}
}

func (c *queueCodex) tell(method string, params map[string]any) {
	params["threadId"] = queueThread
	for conn := range c.conns {
		_ = conn.WriteJSON(map[string]any{"method": method, "params": params, "emittedAtMs": time.Now().UnixMilli()})
	}
}

// begin begins a turn with text, and returns what tells of it. The turn ends by
// itself, unless text says that it is long.
func (c *queueCodex) begin(client, text string) func() {
	c.N++
	turn := fmt.Sprint("turn", c.N)
	c.active, c.text, c.Held = turn, text, false
	c.Took = append(c.Took, text)
	return func() {
		c.tell("turn/started", map[string]any{"turn": map[string]any{"id": turn}})
		take := func() {
			c.log("user", text)
			c.tell("item/started", map[string]any{"turnId": turn, "item": map[string]any{
				"type": "userMessage", "id": "item-" + turn, "clientId": client, "content": []map[string]any{{"type": "text", "text": text}},
			}})
		}
		switch {
		case strings.Contains(text, "unwritten"):
		case strings.Contains(text, "late"):
			time.AfterFunc(700*time.Millisecond, func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.active == turn {
					take()
				}
			})
		default:
			take()
		}
		if !strings.HasPrefix(text, "long") {
			time.AfterFunc(100*time.Millisecond, func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.active == turn {
					c.end("completed")
					c.save()
				}
			})
		}
	}
}

func (c *queueCodex) log(role, text string) {
	line, _ := json.Marshal(map[string]any{"timestamp": time.Now(), "type": "response_item", "payload": map[string]any{
		"type": "message", "role": role, "content": []map[string]any{{"type": "input_text", "text": text}},
	}})
	if f, err := os.OpenFile(c.Rollout, os.O_APPEND|os.O_WRONLY, 0); err == nil {
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
}

func (c *queueCodex) end(status string) {
	turn := c.active
	if status == "interrupted" {
		c.log("user", "<turn_aborted>\nThe user interrupted the previous turn on purpose.\n</turn_aborted>")
	}
	c.active, c.Held = "", status == "interrupted"
	c.tell("thread/status/changed", map[string]any{"status": map[string]any{"type": "idle"}})
	c.tell("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": status}})
	c.next()
}

func (c *queueCodex) next() {
	if c.active == "" && !c.Held && len(c.Queue) > 0 {
		q := c.Queue[0]
		c.Queue = c.Queue[1:]
		c.begin(q.Client, q.Text)()
	}
}

// openQueueCodex is a session of the stand-in.
func openQueueCodex(t *testing.T) (d *Daemon, s *session.Session, logs *lockedBuffer, state func() queueState) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in listens on a unix socket")
	}
	logs = &lockedBuffer{}
	d, _ = projectMCPDaemonLog(t, slog.New(slog.NewTextHandler(logs, nil)))
	home, project := t.TempDir(), t.TempDir()
	bin, path := filepath.Join(home, "codex"), filepath.Join(home, "state")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, bin); err != nil {
		t.Fatal(err)
	}
	rollout := writeFakeCodexRollout(t, home, queueThread, project)
	(&queueCodex{path: path, queueState: queueState{Rollout: rollout}}).save()
	if err := d.updateConfigFile(func(c *config.Config) {
		c.Agents["codex"] = agentspec.Agent{Command: []string{bin}, Env: map[string]string{"CODEX_HOME": home, "MAKO_TEST_QUEUE_CODEX": path}}
	}); err != nil {
		t.Fatal(err)
	}
	state = func() queueState { return readQueueState(path) }
	if s, err = d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex", Project: project}); err != nil {
		t.Fatal(err)
	}
	if d.codexBridge(s.ID()) == nil {
		t.Fatalf("no bridge:\n%s", logs)
	}
	return d, s, logs, state
}

// stoppedCodex is a session of the stand-in whose turn was interrupted with
// the messages queued in its queue.
func stoppedCodex(t *testing.T, queued ...string) (d *Daemon, s *session.Session, logs *lockedBuffer, state func() queueState) {
	t.Helper()
	d, s, logs, state = openQueueCodex(t)
	b := d.codexBridge(s.ID())
	for _, text := range append([]string{"long task"}, queued...) {
		if err := b.DeliverMessage(t.Context(), text); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the turn", func() bool { on, _ := b.ActiveTurn(); return on && s.TranscriptPath() != "" })
	if res := d.abortCodexTurn(t.Context(), s, b, codexbridge.AbortOptions{}); !res.Aborted || res.ForcedRestart {
		t.Fatalf("stop: %+v", res)
	}
	waitFor(t, "the queue held", func() bool { st := state(); return st.Held && len(st.Queue) == len(queued) })
	return d, s, logs, state
}

// A session moved with Move now is told to carry on, once and before all else,
// though the thread it goes on with holds its queue. What the user sends right
// after it has moved comes after that.
func TestMoveSessionTellsAStoppedCodex(t *testing.T) {
	const note = "carry on"
	for name, tt := range map[string]struct{ queued, sent, want []string }{
		"alone":             {want: []string{"long task", note}},
		"a message sent":    {sent: []string{"and this"}, want: []string{"long task", note, "and this"}},
		"older ones queued": {queued: []string{"old", "older"}, want: []string{"long task", note, "old", "older"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, s, logs, state := stoppedCodex(t, tt.queued...)
			if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "codex", Project: t.TempDir(), Note: note}); err != nil {
				t.Fatal(err)
			}
			for _, text := range tt.sent {
				waitFor(t, "the note", func() bool { return slices.Contains(state().Took, note) })
				if err := d.codexBridge(s.ID()).DeliverMessage(t.Context(), text); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, "the turns", func() bool { return len(state().Took) >= len(tt.want) })
			time.Sleep(300 * time.Millisecond) // for one too many
			if got := state(); !slices.Equal(got.Took, tt.want) || len(got.Queue) != 0 {
				t.Fatalf("turns began with %q, want %q; queued %v", got.Took, tt.want, got.Queue)
			}
			waitFor(t, "the log", func() bool { return strings.Contains(logs.String(), "a turn began with it") })
		})
	}
}

// Without a move too, a Codex stopped and started again takes the next message
// at once, whoever sends it. Until one is, it does nothing of what its queue
// holds.
func TestCodexTakesAMessageStoppedAndRestarted(t *testing.T) {
	for name, send := range map[string]func(context.Context, codexTurnControl, string) error{
		"the user's": func(ctx context.Context, c codexTurnControl, text string) error {
			_, err := c.SubmitUserTurn(ctx, text)
			return err
		},
		"another agent's": func(ctx context.Context, c codexTurnControl, text string) error {
			_, err := c.DeliverAgentMessages(ctx, nil, nil, []agentMessage{{Text: text}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, s, _, state := stoppedCodex(t, "old")
			if _, err := d.sleepSession(s.ID()); err != nil {
				t.Fatal(err)
			}
			s, err := d.resumeSession(t.Context(), s.ID())
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
			if got := state(); len(got.Took) != 1 || len(got.Queue) != 1 {
				t.Fatalf("by itself, turns began with %q; queued %v", got.Took, got.Queue)
			}
			if err := send(t.Context(), codexTurnControl{d: d, s: s, b: d.codexBridge(s.ID())}, "next"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "a turn", func() bool { return len(state().Took) > 1 })
			if got := state().Took; !strings.Contains(got[1], "next") {
				t.Fatalf("turns began with %q", got)
			}
		})
	}
}

// A prompt typed is logged as taken once the agent's hook tells of a turn that
// began with it, and not for a turn begun with something else.
func TestTypedPromptIsTakenOnceATurnBeginsWithIt(t *testing.T) {
	logs := &lockedBuffer{}
	d, s := projectMCPDaemonLog(t, slog.New(slog.NewTextHandler(logs, nil)))
	done := make(chan struct{})
	go func() { defer close(done); d.typePrompt(s, "carry\non") }()
	waitFor(t, "the prompt typed", func() bool { return strings.Contains(logs.String(), "first prompt: typed") })
	d.turns.start(s.ID(), time.Now().UnixNano(), "something else")
	time.Sleep(3 * initialPromptPoll)
	if strings.Contains(logs.String(), "a turn began") {
		t.Fatalf("another's turn counts:\n%s", logs)
	}
	d.turns.start(s.ID(), time.Now().UnixNano(), "carry on")
	<-done
	if got := logs.String(); !strings.Contains(got, "a turn began with it") || strings.Contains(got, "carry") {
		t.Fatalf("logged:\n%s", got)
	}
}
