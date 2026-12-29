package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// This subprocess emulates a native agent, holding its own log open. No API
// calls or installed agent binaries are used by the lifecycle tests.
func TestConversationAgentProcess(t *testing.T) {
	agent := os.Getenv("MAKO_FAKE_AGENT")
	if agent == "" {
		return
	}
	split := slices.Index(os.Args, "--")
	args := os.Args[split+1:]
	if slices.Contains(args, "--help") {
		fmt.Println("--no-daemon")
		os.Exit(0)
	}
	if slices.Contains(args, "--version") {
		fmt.Println("1.5.25")
		os.Exit(0)
	}
	// The background auth probe can run after resume. It must not create
	// a transcript or replace the interactive session's captured arguments.
	if agent == "codex" && len(args) >= 2 && args[0] == "login" && args[1] == "status" {
		fmt.Println("Not logged in")
		os.Exit(1)
	}
	if len(args) > 0 {
		switch args[0] {
		case "plugin", "features", "app-server", "models":
			os.Exit(0)
		}
	}
	f, err := beginConversation(agent, os.Getenv("MAKO_FAKE_ROOT"), "", args)
	if err != nil {
		os.Exit(2)
	}
	defer func() { _ = f.Close() }()
	_, _ = io.Copy(os.Stdout, os.Stdin)
	os.Exit(0)
}

// beginConversation has agent, started with args in folder cwd, log its
// conversation under root.
func beginConversation(agent, root, cwd string, args []string) (*os.File, error) {
	id := ""
	for i, arg := range args {
		if (arg == "--session-id" || arg == "--resume" || arg == "resume") && i+1 < len(args) {
			id = args[i+1]
		}
	}
	if id == "" {
		id = conversationUUID()
	}
	path := filepath.Join(root, "projects", "project", id+".jsonl")
	if agent == "codex" {
		path = filepath.Join(root, "sessions", "2026", "10", "26", "rollout-"+id+".jsonl")
	}
	_ = os.MkdirAll(filepath.Dir(path), 0700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	var record any = map[string]any{"type": "user", "sessionId": id, "cwd": cwd, "timestamp": time.Now(), "message": map[string]any{"role": "user", "content": "original conversation"}}
	if agent == "codex" {
		record = map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": cwd, "timestamp": time.Now(), "source": "cli"}}
	}
	capture, _ := json.Marshal(args)
	if tmp, err := os.CreateTemp(root, ".args-*.json"); err == nil {
		tmpPath := tmp.Name()
		_, wErr := tmp.Write(capture)
		cErr := tmp.Close()
		if wErr == nil && cErr == nil {
			_ = os.Rename(tmpPath, filepath.Join(root, "args.json"))
		} else {
			_ = os.Remove(tmpPath)
		}
	}
	_ = json.NewEncoder(f).Encode(record)
	return f, nil
}

// What is typed to end a conversationAgent, as in a terminal.
const (
	keyEOF  = "\x04" // it exits
	keyQuit = "\x1c" // it is killed
)

// conversationAgent is the agent of fakeAgent without a process, for tests of
// what does not depend on one. d is told of its conversation, unless nil, as it
// would find that itself by the files a process has open.
func conversationAgent(t *testing.T, d *Daemon) session.Program {
	return func(req session.SpawnRequest, in io.Reader, out io.Writer) int64 {
		env := map[string]string{}
		for _, kv := range req.Env {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		if root := env["MAKO_FAKE_ROOT"]; root != "" {
			f, err := beginConversation(env["MAKO_FAKE_AGENT"], root, req.Dir, req.Command[1:])
			if err != nil {
				t.Error(err)
				return 2
			}
			defer func() { _ = f.Close() }()
			if d != nil {
				stop := make(chan struct{})
				defer close(stop)
				go tellConversation(d, req.SessionID, env["MAKO_FAKE_AGENT"], f.Name(), stop)
			}
		}
		_, _ = io.WriteString(out, "ready\x1b[?2004h") // that it takes pasted text
		for buf := make([]byte, 4<<10); ; {
			n, err := in.Read(buf)
			switch {
			case err != nil || bytes.Contains(buf[:n], []byte(keyEOF)):
				return 0
			case bytes.Contains(buf[:n], []byte(keyQuit)):
				return -1
			}
			_, _ = out.Write(buf[:n])
		}
	}
}

// tellConversation binds session id of d, once it runs, to the log at path.
func tellConversation(d *Daemon, id, agent, path string, stop <-chan struct{}) {
	for {
		if s, ok := d.sessions.get(id); ok {
			if s.TranscriptPath() != "" {
				return
			}
			if conversation, _, err := transcript.Identify(agent, s.Info().GetProject(), []string{path}); err == nil && conversation != "" {
				_ = d.bindConversation(s, conversation, path)
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func fakeAgent(t *testing.T, agent string) (string, string) {
	t.Helper()
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), agent)
	// What the daemon asks of the program is answered without the test binary,
	// which takes a while to start.
	body := "#!/bin/sh\nfor arg; do case $arg in --help) echo --no-daemon; exit;; --version) echo 1.5.25; exit;; esac; done\n" + noRaceExitSleep + "exec '" + strings.ReplaceAll(exe, "'", `'\''`) + "' -test.run=TestConversationAgentProcess -- \"$@\"\n"
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return script, root
}

func waitConversation(t *testing.T, s *session.Session) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for s.TranscriptPath() == "" {
		if time.Now().After(deadline) {
			t.Fatal("native conversation was not identified")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNativeConversationSurvivesDaemonRestartWithoutOpeningChat(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			command, root := fakeAgent(t, agent)
			cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{agent: {Command: []string{command}, Args: []string{"--model", "test-model"}, Env: map[string]string{"MAKO_FAKE_AGENT": agent, "MAKO_FAKE_ROOT": root, "CLAUDE_CONFIG_DIR": root, "CODEX_HOME": root}}}}
			saved, project := t.TempDir(), t.TempDir()
			daemon := func() *Daemon {
				d := New(cfg, nil)
				d.mcp = nil
				if err := d.loadSessions(saved); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(d.sessions.closeAll)
				return d
			}
			first := daemon()
			s, err := first.openSession(t.Context(), &protocol.OpenSession{Agent: agent, Project: project, Args: []string{"initial prompt"}})
			if err != nil {
				t.Fatal(err)
			}
			waitConversation(t, s)
			nativeID := s.Info().GetConversationId()
			if nativeID == "" {
				t.Fatal("missing native ID")
			}
			first.sessions.closeAll()
			next := daemon()
			if got := next.listSessions()[0].GetConversationId(); got != nativeID {
				t.Fatalf("saved ID=%q want %q", got, nativeID)
			}
			resumed, err := next.attachSession(t.Context(), s.ID())
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			var args []string
			for {
				data, _ := os.ReadFile(filepath.Join(root, "args.json"))
				_ = json.Unmarshal(data, &args)
				if slices.Contains(args, nativeID) && (slices.Contains(args, "resume") || slices.Contains(args, "--resume")) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("not resumed: %q", args)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if slices.Contains(args, "initial prompt") || !slices.Contains(args, "test-model") {
				t.Fatalf("resume flags: %q", args)
			}
			chat, err := next.chatForSession(t.Context(), resumed, transcript.Span{})
			if err != nil || chat.GetConversation() != nativeID {
				t.Fatalf("automatic chat=%+v, %v", chat, err)
			}
			// A missing saved log must not silently become an empty, new conversation.
			next.sessions.closeAll()
			if err := os.Remove(resumed.TranscriptPath()); err != nil {
				t.Fatal(err)
			}
			if _, err := daemon().attachSession(t.Context(), s.ID()); err == nil {
				t.Fatal("missing conversation silently restarted")
			}
		})
	}
}

func TestConcurrentAgentsInSameProjectBindTheirOwnLogs(t *testing.T) {
	command, root := fakeAgent(t, "codex")
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{"codex": {Command: []string{command}, Env: map[string]string{"MAKO_FAKE_AGENT": "codex", "MAKO_FAKE_ROOT": root, "CODEX_HOME": root}}}}
	d := New(cfg, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer d.sessions.closeAll()
	project := t.TempDir()
	a, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	waitConversation(t, a)
	waitConversation(t, b)
	if a.Info().GetConversationId() == b.Info().GetConversationId() || a.TranscriptPath() == b.TranscriptPath() {
		t.Fatal("concurrent sessions share a conversation")
	}
	for _, s := range []*session.Session{a, b} {
		chat, err := d.chatForSession(t.Context(), s, transcript.Span{})
		if err != nil || chat.GetConversation() != s.Info().GetConversationId() {
			t.Fatalf("wrong chat: %+v %v", chat, err)
		}
	}

	// A reader that has the conversation is told it is unchanged.
	read := func(seen uint64, patch ...bool) *protocol.Chat {
		stream, done := ask(t, func(s *transport.Stream, env *protocol.Envelope) error {
			return d.handleReadChat(t.Context(), s, env)
		}, protocol.TypeReadChat, &protocol.ReadChat{SessionId: a.Info().GetId(), Seen: seen, Patch: len(patch) > 0})
		env, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		out, err := transport.Reply[*protocol.Chat](env)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := read(0)
	if first.GetUnchanged() || first.GetDigest() == 0 || first.GetConversation() == "" {
		t.Fatalf("first read: %+v", first)
	}
	if again := read(first.GetDigest()); !again.GetUnchanged() || again.GetDigest() != first.GetDigest() || len(again.GetMessages()) != 0 {
		t.Fatalf("a read of what was seen: %+v", again)
	}

	// A reader that takes patches is sent what changed since, which puts
	// back together what a whole read sends.
	say := func(text string) {
		t.Helper()
		log, err := os.OpenFile(a.TranscriptPath(), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		if _, err := log.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	say("one")
	say("two")
	base := read(first.GetDigest(), true)
	if len(base.GetMessages()) == 0 {
		t.Fatal("the messages said are not read")
	}
	say("three")
	patched := read(base.GetDigest(), true)
	whole := read(0)
	if patched.GetBase() != base.GetDigest() || patched.GetDigest() != whole.GetDigest() {
		t.Fatalf("a patch: base %d of %d, digest %d of %d", patched.GetBase(), base.GetDigest(), patched.GetDigest(), whole.GetDigest())
	}
	old := base.GetMessages()
	got := append(slices.Clone(old[patched.GetDrop():patched.GetDrop()+patched.GetKeep()]), patched.GetMessages()...)
	if !slices.EqualFunc(got, whole.GetMessages(), func(x, y *protocol.ChatMessage) bool { return proto.Equal(x, y) }) {
		t.Fatalf("patched to %v, want %v", got, whole.GetMessages())
	}
	if len(patched.GetMessages()) >= len(whole.GetMessages()) {
		t.Fatalf("a patch sent %d messages of %d", len(patched.GetMessages()), len(whole.GetMessages()))
	}
}

func TestDaemonShutdownWaitsForConversationsAndPlugins(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", home)

	cfg := config.Default()
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir = home

	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- d.Run(ctx)
	}()

	select {
	case <-d.Ready():
	case err := <-runErr:
		t.Fatalf("Daemon.Run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Daemon.Run did not become ready")
	}

	s, err := session.Start(session.Spec{
		ID: "conv-wait", NodeID: cfg.NodeID, Agent: "claude", Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.sessions.add(s)
	d.trackConversation(s)

	waitForWithin(t, 2*time.Second, "followConversations never started", func() bool {
		d.conversations.mu.Lock()
		defer d.conversations.mu.Unlock()
		return d.conversations.running
	})

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Daemon.Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Daemon.Run did not exit after cancel")
	}

	d.conversations.mu.Lock()
	stillRunning := d.conversations.running
	stopped := d.conversations.stopped
	d.conversations.mu.Unlock()
	if stillRunning || !stopped {
		t.Fatalf("conversations state after Run exit: running=%v stopped=%v, want false/true", stillRunning, stopped)
	}
}

func TestFollowConversationsRunIDPreventsStaleDeferReset(t *testing.T) {
	d := New(&config.Config{NodeID: "n1"}, slog.New(slog.DiscardHandler))
	s, err := session.Start(session.Spec{
		ID: "conv-runid", NodeID: "n1", Agent: "claude", Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// Simulate an older exited instance (runID 1) running its defer after a newer
	// instance (runID 2) has already been spawned and set running=true.
	d.conversations.mu.Lock()
	d.conversations.running = true
	d.conversations.runID = 2
	d.conversations.sessions = map[*session.Session]*conversation{s: {}}
	d.conversations.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // immediately exits followConversations and triggers defer
	d.conversations.wg.Add(1)
	d.followConversations(ctx, 1)

	d.conversations.mu.Lock()
	runningAfterStale := d.conversations.running
	d.conversations.mu.Unlock()
	if !runningAfterStale {
		t.Fatal("stale followConversations(runID=1) defer cleared running=false for newer runID=2")
	}

	// Matching runID 2 defer must clear running=false.
	d.conversations.wg.Add(1)
	d.followConversations(ctx, 2)
	d.conversations.mu.Lock()
	runningAfterCurrent := d.conversations.running
	d.conversations.mu.Unlock()
	if runningAfterCurrent {
		t.Fatal("current followConversations(runID=2) defer did not clear running=false")
	}
}
