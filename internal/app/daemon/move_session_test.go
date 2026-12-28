package daemon

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session moved to another project is the same session there, and its
// agent goes on with the same conversation: nothing is handed off to it or
// added to the chat.
func TestMoveSessionResumesItsConversation(t *testing.T) {
	d, s := projectMCPDaemon(t)
	id := s.ID()
	waitConversation(t, s)
	conv, log := s.Info().GetConversationId(), s.TranscriptPath()
	before, _ := d.savedRecord(id)
	// What it was opened with, among it which plugins it may call, is kept
	// in memory only, and goes along.
	d.setSessionRequestEnv(id, map[string]string{"AGENT_MAKO_PLUGINS": "kanban"})

	var folders []string
	for range 2 {
		to, _ := initDaemonGitRepo(t, "")
		folders = append(folders, to)
		stat, err := os.Stat(log)
		if err != nil {
			t.Fatal(err)
		}
		res, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: id, Agent: "claude", Project: to})
		if err != nil {
			t.Fatal(err)
		}
		if got := res.GetSession(); got.GetId() != id || got.GetProject() != to || got.GetRepo() == "" || got.GetConversationId() != conv {
			t.Fatalf("moved session = %+v", got)
		}
		if res.GetHandoff() != nil {
			t.Fatalf("handed off %+v", res.GetHandoff())
		}
		// The agent writes to its log as it starts.
		for end := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if now, err := os.Stat(log); err == nil && now.Size() > stat.Size() {
				break
			}
			if time.Now().After(end) {
				t.Fatal("the agent did not go on with its log")
			}
		}
	}

	if got := d.sessionRequestEnv(id)["AGENT_MAKO_PLUGINS"]; got != "kanban" {
		t.Fatalf("moved with plugins %q, want kanban", got)
	}
	if allow := d.sessionPluginAllowByID(id); !allow("kanban", "add") || allow("okf", "read") {
		t.Fatal("the moved session may call other plugins than before")
	}

	live, ok := d.sessions.get(id)
	if !ok || live == s || live.Info().GetProject() != folders[1] {
		t.Fatal("the agent was not started again in the new folder")
	}
	// Claude Code reports the log it would have in the new folder.
	reported := filepath.Join(filepath.Dir(filepath.Dir(log)), "moved", filepath.Base(log))
	if err := d.reportConversation(live, time.Now().UnixNano(), agent.Event{SessionID: conv, Transcript: reported}); err != nil {
		t.Fatal(err)
	}
	if live.TranscriptPath() != log {
		t.Fatalf("bound to %q, want %q", live.TranscriptPath(), log)
	}
	rec, _ := d.savedRecord(id)
	if rec.Place.Project != folders[1] || rec.Def.Request.GetProject() != folders[1] || rec.Outbox != (sessionstore.Outbox{}) {
		t.Fatalf("saved in %q, starting in %q with %+v, want %q", rec.Place.Project, rec.Def.Request.GetProject(), rec.Outbox, folders[1])
	}
	if before.Def.PinnedRepo == nil || *before.Def.PinnedRepo != "" || rec.Def.PinnedRepo == nil || *rec.Def.PinnedRepo == "" {
		t.Fatalf("pinned repository = %v, was %v; want the new folder's", rec.Def.PinnedRepo, before.Def.PinnedRepo)
	}
	if rec.Conv.ConversationID != conv || rec.Conv.TranscriptPath != log || len(rec.Conv.Segments) != 0 {
		t.Fatalf("saved conversation = %+v, want %s in %s", rec.Conv, conv, log)
	}
	var args []string
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(log))), "args.json"))
	if err != nil || json.Unmarshal(raw, &args) != nil {
		t.Fatalf("arguments %s: %v", raw, err)
	}
	if i := slices.Index(args, "--resume"); i < 0 || args[i+1] != conv {
		t.Fatalf("started with %q, want --resume %s", args, conv)
	}

	read := func() []string {
		chat, err := d.readChatLocal(t.Context(), &protocol.ReadChat{SessionId: id})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range chat.GetMessages() {
			got = append(got, strings.TrimSpace(m.GetRole()+" "+m.GetDetail()))
		}
		return got
	}
	want := []string{"user", "user", "user"}
	if got := read(); !slices.Equal(got, want) {
		t.Fatalf("chat = %q, want %q", got, want)
	}
}

// A session moved with a note has it typed to its agent, which goes on with
// the same conversation: one stopped to be moved is told to carry on.
func TestMoveSessionTypesItsNote(t *testing.T) {
	d, s := projectMCPDaemon(t)
	waitConversation(t, s)
	const note = "carry on where you left off"
	res, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: t.TempDir(), Note: note})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetHandoff() != nil {
		t.Fatalf("handed off %+v", res.GetHandoff())
	}
	live, ok := d.sessions.get(s.ID())
	if !ok {
		t.Fatal("the session is gone")
	}
	// The fake agent echoes what it is sent, and says nothing by itself.
	if _, err := live.Write([]byte("ready\r")); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		text, err := live.PlainTextUnwrapped()
		if err == nil && strings.Contains(text, note) {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the note was not typed: %q, %v", text, err)
		}
	}
}

// An agent that cannot go on with its conversation in the new folder has it
// handed off instead.
func TestMoveSessionHandsOff(t *testing.T) {
	d, s := projectMCPDaemon(t)
	id := s.ID()
	waitConversation(t, s)
	from := s.Info().GetProject()
	to := t.TempDir()
	command, root := fakeAgent(t, "codex")
	if err := d.updateConfigFile(func(c *config.Config) {
		c.Agents["codex"] = agentspec.Agent{Command: []string{command}, Env: map[string]string{"MAKO_FAKE_AGENT": "codex", "MAKO_FAKE_ROOT": root, "CODEX_HOME": root}}
	}); err != nil {
		t.Fatal(err)
	}
	res, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: id, Agent: "codex", Project: to})
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := d.savedRecord(id)
	segs := rec.Conv.Segments
	if res.GetHandoff().GetTotalTurns() != 1 || len(segs) != 1 || segs[0].Project != from || segs[0].HandoffToProject != to {
		t.Fatalf("handed off %+v, archived %+v", res.GetHandoff(), segs)
	}
}

func TestResumesElsewhere(t *testing.T) {
	for _, c := range []struct {
		agent, program, protocol string
		want                     bool
	}{
		{"claude", "/bin/claude", "", true},
		{"codex", "/bin/codex", "", true},
		{"claude", "/bin/wrapper", "", false},
		{"claude", "/bin/claude", agentspec.ProtocolACP, false},
		{"opencode", "/bin/opencode", "", false},
		{"pi", "/bin/pi", "", false},
	} {
		launch := &agentspec.Launch{Protocol: c.protocol}
		launch.Command = []string{c.program}
		if got := resumesElsewhere(c.agent, launch); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestMoveSessionRefusedLeavesItRunning(t *testing.T) {
	d, s := projectMCPDaemon(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"relative", file, filepath.Join(t.TempDir(), "missing")} {
		if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: to}); err == nil {
			t.Errorf("moved to %q", to)
		}
	}
	s.SetStatus(protocol.AgentWorking)
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: t.TempDir()}); !protocol.HasCode(err, protocol.CodeBusy) {
		t.Errorf("moving a session at work: %v", err)
	}
	if live, ok := d.sessions.get(s.ID()); !ok || live != s || live.Info().GetState() != protocol.StateRunning {
		t.Fatal("a refused move stopped the session")
	}

	seedTestRecord(t, d, sessionstore.Record{
		ID:    "boxed",
		Def:   sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace},
		Place: sessionstore.Place{Project: t.TempDir()},
	})
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: "boxed", Agent: "claude", Project: t.TempDir()}); !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Errorf("moving a sandboxed session: %v", err)
	}
}

// A move whose agent does not start leaves the session resumable where it was.
func TestMoveSessionRollsBack(t *testing.T) {
	d, s := projectMCPDaemon(t)
	waitConversation(t, s)
	before, _ := d.savedRecord(s.ID())
	// Found on the path, but it does not start.
	if err := os.WriteFile(d.config().Agents["claude"].Command[0], []byte("#!/nonexistent/interpreter\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: t.TempDir()}); err == nil {
		t.Fatal("moved with an agent that does not start")
	}
	rec, _ := d.savedRecord(s.ID())
	if rec.Place.Project != before.Place.Project || rec.Def.Request.GetProject() != before.Def.Request.GetProject() ||
		rec.Conv.ConversationID != before.Conv.ConversationID {
		t.Fatalf("after a failed move: %+v, want %+v", rec, before)
	}
}

// An agent whose conversation mako cannot read has its note all the same.
func TestMoveSessionTellsTheNoteWithoutAConversation(t *testing.T) {
	logs := &lockedBuffer{}
	d, _ := projectMCPDaemonLog(t, slog.New(slog.NewTextHandler(logs, nil)))
	if err := d.updateConfigFile(func(c *config.Config) {
		c.Agents["other"] = agentspec.Agent{Command: []string{"sh", "-c", "echo ready; exec cat"}}
	}); err != nil {
		t.Fatal(err)
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "other", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const note = "carry on where you left off"
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "other", Project: t.TempDir(), Note: note}); err != nil {
		t.Fatal(err)
	}
	live, _ := d.sessions.get(s.ID())
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		text, _ := live.PlainTextUnwrapped()
		got := logs.String()
		if strings.Contains(got, note) {
			t.Fatalf("the note's text is in the log:\n%s", got)
		}
		if strings.Contains(text, note) && strings.Contains(got, "with a note to carry on") && strings.Contains(got, "prompt: typed") {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("typed %q, and logged:\n%s", text, got)
		}
	}
}

// slowLog is a daemon and a session of a Claude Code that has yet to write the
// log at path, as its hook said when it began.
func slowLog(t *testing.T) (d *Daemon, s *session.Session, conv, path string) {
	t.Helper()
	d, _ = projectMCPDaemon(t)
	root, command := t.TempDir(), filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nprintf 'ready\\033[?2004h'; exec cat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.updateConfigFile(func(c *config.Config) {
		c.Agents["claude"] = agentspec.Agent{Command: []string{command}, Env: map[string]string{"CLAUDE_CONFIG_DIR": root}}
	}); err != nil {
		t.Fatal(err)
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	conv = conversationUUID()
	path = filepath.Join(root, "projects", "project", conv+".jsonl")
	if err := d.reportConversation(s, time.Now().UnixNano(), agent.Event{SessionID: conv, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	if s.TranscriptPath() != "" {
		t.Fatal("bound to a log not written yet")
	}
	return d, s, conv, path
}

// turn has the agent of s take a prompt and end its turn.
func turn(s *session.Session) {
	s.ReportPrompt(false, time.Now().UnixNano())
	s.ReportTurnEnd(time.Now().UnixNano())
}

func writeTurn(t *testing.T, path, conv, cwd string) {
	t.Helper()
	line, _ := json.Marshal(map[string]any{"type": "user", "uuid": conversationUUID(), "sessionId": conv, "cwd": cwd, "timestamp": time.Now(), "message": map[string]any{"role": "user", "content": "the task"}})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A session moved right after its first turn goes on with its conversation,
// though the daemon had not come round to bind the log.
func TestMoveSessionFindsAConversationJustWritten(t *testing.T) {
	d, s, conv, path := slowLog(t)
	turn(s)
	writeTurn(t, path, conv, s.Info().GetProject())
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: t.TempDir(), Note: "carry on"}); err != nil {
		t.Fatal(err)
	}
	rec, _ := d.savedRecord(s.ID())
	if rec.Conv.ConversationID != conv || rec.Conv.TranscriptPath != path || len(rec.Conv.Segments) != 0 {
		t.Fatalf("goes on with %+v, want %s in %s", rec.Conv, conv, path)
	}
}

// One whose agent was told something that no log has stays where it is, its
// agent running: moved, it would start with nothing of that. One told nothing,
// or nothing since its conversation was cleared, moves.
func TestMoveSessionNeverLosesItsTask(t *testing.T) {
	for name, tt := range map[string]struct {
		told, cleared, headed, moves bool
	}{
		"told":                   {told: true},
		"told, a log without it": {told: true, headed: true},
		"told nothing":           {moves: true},
		"cleared since":          {told: true, cleared: true, moves: true},
	} {
		for _, note := range []string{"", "carry on"} {
			t.Run(name+" "+note, func(t *testing.T) {
				d, s, conv, path := slowLog(t)
				if tt.told {
					turn(s)
				}
				if tt.headed {
					writeTurn(t, path, conv, s.Info().GetProject())
					line, _ := json.Marshal(map[string]any{"type": "mode", "sessionId": conv, "cwd": s.Info().GetProject(), "timestamp": time.Now()})
					if err := os.WriteFile(path, append(line, '\n'), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tt.cleared {
					next := conversationUUID()
					if err := d.reportConversation(s, time.Now().UnixNano(), agent.Event{SessionID: next, Transcript: filepath.Join(filepath.Dir(path), next+".jsonl")}); err != nil {
						t.Fatal(err)
					}
				}
				_, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: t.TempDir(), Note: note})
				if moved := err == nil; moved != tt.moves {
					t.Fatalf("moved %v, %v", moved, err)
				}
				if live, _ := d.sessions.get(s.ID()); !tt.moves && (live != s || s.Info().GetState() != protocol.StateRunning) {
					t.Fatal("its agent was stopped")
				}
			})
		}
	}
}

// One opened with a prompt waits until its agent has it.
func TestMoveSessionWaitsForItsFirstPrompt(t *testing.T) {
	d, _, _, _ := slowLog(t)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir(), Prompt: "the task"})
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "claude", Project: t.TempDir()})
		if !protocol.HasCode(err, protocol.CodeBusy) {
			t.Fatalf("moved before it had its prompt: %v", err)
		}
		if text, _ := s.PlainTextUnwrapped(); strings.Contains(text, "the task") {
			return
		}
		if time.Now().After(end) {
			t.Fatal("never typed")
		}
	}
}
