package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// waitSessionState polls s until its reported state matches want.
func waitSessionState(t *testing.T, s *session.Session, want protocol.SessionState) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s.Info().GetState() == want {
			return
		}
	}
	t.Fatalf("session %s state = %q, want %q", s.ID(), s.Info().GetState(), want)
}

func TestResumeExitedSessionInPlace(t *testing.T) {
	home, project, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	starts := filepath.Join(project, "starts")
	crashOnce := filepath.Join(project, "crash-once")
	if err := os.WriteFile(crashOnce, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stand-in for claude: exits immediately with code 42 on its first run
	// (simulating a crash), then stays alive on resume.
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do case \"$a\" in --help|-h|--version) exit 0;; esac; done\n" +
		"echo \"$*\" >> " + starts + "\n" +
		"if [ -f " + crashOnce + " ]; then rm -f " + crashOnce + "; echo crashed; exit 42; fi\n" +
		"exec cat\n"
	claude := filepath.Join(bin, "claude")
	if err := os.WriteFile(claude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {Command: []string{claude}},
	}}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project, Name: "Crashed Agent"})
	if err != nil {
		t.Fatal(err)
	}
	conversation := s.Info().GetConversationId()
	if conversation == "" {
		t.Fatal("expected native conversation ID to be pinned")
	}
	s.SetTitle("Working on PR")
	waitSessionState(t, s, protocol.StateExited)
	startsIn(t, starts, 1)

	// Passive attach on an exited session still keeps the exited snapshot.
	attached, err := d.attachSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if attached != s || attached.Info().GetState() != protocol.StateExited {
		t.Fatalf("attachSession restarted exited session unexpectedly: %+v", attached.Info())
	}

	// Resume restarts the session in place, keeping ID, name, title, and conversation.
	resumed, err := d.resumeSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if resumed == s {
		t.Fatal("expected a new live session instance after resume")
	}
	got := resumed.Info()
	if got.GetId() != s.ID() || got.GetState() != protocol.StateRunning {
		t.Fatalf("resumed = %+v, want id %q running", got, s.ID())
	}
	if got.GetConversationId() != conversation {
		t.Fatalf("conversation = %q, want %q", got.GetConversationId(), conversation)
	}
	if got.GetName() != "Crashed Agent" || got.GetTitle() != "Working on PR" {
		t.Fatalf("metadata lost: name=%q title=%q", got.GetName(), got.GetTitle())
	}
	if lines := startsIn(t, starts, 2); !strings.Contains(lines[1], conversation) {
		t.Fatalf("resumed command did not carry conversation %q: %q", conversation, lines)
	}

	// Resuming an already-running session is idempotent and does not spawn again.
	same, err := d.resumeSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if same != resumed {
		t.Fatal("resuming a running session should return the existing session")
	}
	if lines := startsIn(t, starts, 2); len(lines) != 2 {
		t.Fatalf("unexpected extra start on idempotent resume: %q", lines)
	}
}

func TestResumeExitedPlainSessionAndFailureRetainsStopped(t *testing.T) {
	project, bin := t.TempDir(), t.TempDir()
	failFlag := filepath.Join(project, "fail-next")
	script := "#!/bin/sh\n" +
		"if [ -f " + failFlag + " ]; then exit 7; fi\n" +
		"exec cat\n"
	prog := filepath.Join(bin, "prog")
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(failFlag, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"plain": {Command: []string{prog}},
	}}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "plain", Project: project, Name: "Shell"})
	if err != nil {
		t.Fatal(err)
	}
	waitSessionState(t, s, protocol.StateExited)

	// Simulate a failed resume (missing binary). The session must remain saved
	// as StateStopped so a later retry succeeds.
	if err := os.Remove(prog); err != nil {
		t.Fatal(err)
	}
	if _, err := d.resumeSession(t.Context(), s.ID()); err == nil {
		t.Fatal("expected resume to fail when binary is missing")
	}
	if st := stateOf(d.listSessions(), s.ID()); st != string(protocol.StateStopped) {
		t.Fatalf("after failed resume, listed state = %q, want %q", st, protocol.StateStopped)
	}

	// Restore binary and remove fail flag; retrying resume succeeds in place.
	if err := os.Remove(failFlag); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	resumed, err := d.resumeSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if resumed.ID() != s.ID() || resumed.Info().GetState() != protocol.StateRunning || resumed.Info().GetName() != "Shell" {
		t.Fatalf("resumed = %+v", resumed.Info())
	}
}

func TestResumeConcurrentSerializesAndWaitsForCleanup(t *testing.T) {
	project, bin := t.TempDir(), t.TempDir()
	starts := filepath.Join(project, "starts")
	crashOnce := filepath.Join(project, "crash-once")
	if err := os.WriteFile(crashOnce, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"echo run >> " + starts + "\n" +
		"if [ -f " + crashOnce + " ]; then rm -f " + crashOnce + "; exit 1; fi\n" +
		"exec cat\n"
	prog := filepath.Join(bin, "prog")
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"plain": {Command: []string{prog}},
	}}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "plain", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	waitSessionState(t, s, protocol.StateExited)
	<-s.Done()
	waitCleanupCleared(t, d, s.ID())
	startsIn(t, starts, 1)

	// Hold an artificial pending cleanup channel for s to verify resume
	// waits for old cleanup to finish before spawning the replacement.
	gate := d.registerSessionCleanup(s)
	var gateOnce sync.Once
	finishGate := func() { gateOnce.Do(func() { d.finishSessionCleanup(s, gate) }) }
	defer finishGate()

	const callers = 4
	results := make([]*session.Session, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = d.resumeSession(t.Context(), s.ID())
		}(i)
	}

	// While gate is open, the replacement process must not have started yet.
	time.Sleep(100 * time.Millisecond)
	if data, _ := os.ReadFile(starts); len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 1 {
		t.Fatalf("replacement started before previous cleanup finished: %q", string(data))
	}

	finishGate()

	wg.Wait()
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d failed: %v", i, errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("caller %d got distinct session %p, want %p", i, results[i], results[0])
		}
	}
	if lines := startsIn(t, starts, 2); len(lines) != 2 {
		t.Fatalf("expected exactly 2 total starts (initial + 1 resumed), got %d: %q", len(lines), lines)
	}
}

func TestResumeSessionRPC(t *testing.T) {
	dir, err := os.MkdirTemp("", "mk-resume-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	project, bin := t.TempDir(), t.TempDir()
	crashOnce := filepath.Join(project, "crash-once")
	if err := os.WriteFile(crashOnce, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ -f " + crashOnce + " ]; then rm -f " + crashOnce + "; exit 134; fi\n" +
		"exec cat\n"
	prog := filepath.Join(bin, "prog")
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		NodeID: "node-rpc",
		Name:   "rpc",
		Agents: map[string]agentspec.Agent{"plain": {Command: []string{prog}}},
	}
	cfg.P2P.Disabled = true
	d := New(cfg, nil)
	d.dir = dir
	d.hookBinary = ""
	d.mcp = nil

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	t.Cleanup(func() {
		cancel()
		<-done
	})

	c, err := client.Dial(t.Context(), d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	info, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "plain", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		list, err := c.Sessions(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if stateOf(list, info.GetId()) == string(protocol.StateExited) {
			break
		}
	}
	if list, err := c.Sessions(t.Context()); err != nil || stateOf(list, info.GetId()) != string(protocol.StateExited) {
		t.Fatalf("session did not reach exited state: err=%v state=%q", err, stateOf(list, info.GetId()))
	}

	resumed, err := c.Resume(t.Context(), &protocol.ResumeSession{SessionId: info.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if resumed.GetId() != info.GetId() || resumed.GetState() != protocol.StateRunning {
		t.Fatalf("Resume RPC returned %+v", resumed)
	}
}

func waitCleanupCleared(t *testing.T, d *Daemon, id string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if d.pendingSessionCleanup(id) == nil {
			return
		}
	}
	t.Fatalf("session %s cleanup channel was not cleared", id)
}

func drainStatusPoke(d *Daemon) {
	for {
		select {
		case <-d.statusPoke:
		default:
			return
		}
	}
}

func TestResumeACPSessionCleanupTracking(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"mockv2": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
		},
	})

	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:   "mockv2",
		Project: project,
		Name:    "ACP Agent",
	})
	if err != nil {
		t.Fatal(err)
	}

	firstCleanup := d.pendingSessionCleanup(s.ID())
	if firstCleanup == nil {
		t.Fatal("startACPSession did not register session cleanup entry")
	}
	select {
	case <-firstCleanup:
		t.Fatal("session cleanup channel closed while ACP session is still running")
	default:
	}

	// Simulate an ACP session exit; cleanup goroutine must close and remove the entry.
	s.ExitHeadless(1)
	select {
	case <-firstCleanup:
	case <-time.After(5 * time.Second):
		t.Fatal("ACP session cleanup channel did not close after exit")
	}
	if afterExit := d.pendingSessionCleanup(s.ID()); afterExit != nil {
		t.Fatal("session cleanup entry remained registered after ACP cleanup finished")
	}
	if b := d.acpBridge(s.ID()); b != nil {
		t.Fatal("ACP bridge remained registered after cleanup finished")
	}

	// Resuming the exited ACP session in place must register a fresh cleanup channel.
	resumed, err := d.resumeSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if resumed == s || resumed.ID() != s.ID() || resumed.Info().GetState() != protocol.StateRunning {
		t.Fatalf("resumed ACP session = %+v", resumed.Info())
	}
	secondCleanup := d.pendingSessionCleanup(s.ID())
	if secondCleanup == nil || secondCleanup == firstCleanup {
		t.Fatal("resumed ACP session did not register a distinct session cleanup entry")
	}

	resumed.ExitHeadless(0)
	select {
	case <-secondCleanup:
	case <-time.After(5 * time.Second):
		t.Fatal("resumed ACP session cleanup channel did not close after exit")
	}
	waitCleanupCleared(t, d, s.ID())
}

func TestResumeStatusPokeDeferredUntilOutcome(t *testing.T) {
	setupExited := func(t *testing.T) (*Daemon, *session.Session, string, string) {
		t.Helper()
		project, bin := t.TempDir(), t.TempDir()
		crashOnce := filepath.Join(project, "crash-once")
		if err := os.WriteFile(crashOnce, []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n" +
			"if [ -f " + crashOnce + " ]; then rm -f " + crashOnce + "; exit 7; fi\n" +
			"exec cat\n"
		prog := filepath.Join(bin, "prog")
		if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		d := New(&config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
			"plain": {Command: []string{prog}},
		}}, nil)
		d.mcp = nil
		if err := d.loadSessions(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.sessions.closeAll)

		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "plain", Project: project})
		if err != nil {
			t.Fatal(err)
		}
		waitSessionState(t, s, protocol.StateExited)
		<-s.Done()
		waitCleanupCleared(t, d, s.ID())
		drainStatusPoke(d)
		return d, s, prog, crashOnce
	}

	waitStoppedListed := func(t *testing.T, d *Daemon, id string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if stateOf(d.listSessions(), id) == string(protocol.StateStopped) {
				return
			}
		}
		t.Fatalf("session %s did not transition to %q while paused in resume", id, protocol.StateStopped)
	}

	// holdStart holds the start a resume makes where it waits for the exit
	// cleanup of another generation of the session (claimStart), once the
	// resume has stopped the exited one.
	holdStart := func(t *testing.T, d *Daemon, id string) func() {
		t.Helper()
		other, err := session.StartHeadless(session.Spec{ID: id, NodeID: "node", Agent: "plain"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = other.Close() })
		ch := d.registerSessionCleanup(other)
		var once sync.Once
		release := func() { once.Do(func() { d.finishSessionCleanup(other, ch) }) }
		t.Cleanup(release)
		return release
	}

	t.Run("success", func(t *testing.T) {
		d, s, _, _ := setupExited(t)

		releaseStart := holdStart(t, d, s.ID())

		type result struct {
			s   *session.Session
			err error
		}
		resCh := make(chan result, 1)
		go func() {
			rs, err := d.resumeSession(t.Context(), s.ID())
			resCh <- result{s: rs, err: err}
		}()

		// Once resumeSession has moved the exited session to StateStopped and
		// blocked before starting its replacement, it must NOT poke status.
		waitStoppedListed(t, d, s.ID())
		select {
		case <-d.statusPoke:
			t.Fatal("resumeSession emitted premature status poke while StateStopped mid-resume")
		case res := <-resCh:
			t.Fatalf("resumeSession returned prematurely before start gate released: %+v", res)
		case <-time.After(100 * time.Millisecond):
		}

		releaseStart()

		res := <-resCh
		if res.err != nil {
			t.Fatalf("resumeSession failed: %v", res.err)
		}
		if res.s.Info().GetState() != protocol.StateRunning {
			t.Fatalf("resumed state = %q, want %q", res.s.Info().GetState(), protocol.StateRunning)
		}
		select {
		case <-d.statusPoke:
		case <-time.After(time.Second):
			t.Fatal("resumeSession did not poke status after successful restart")
		}
	})

	t.Run("failure", func(t *testing.T) {
		d, s, prog, _ := setupExited(t)

		releaseStart := holdStart(t, d, s.ID())

		errCh := make(chan error, 1)
		go func() {
			_, err := d.resumeSession(t.Context(), s.ID())
			errCh <- err
		}()

		// Keep prog in place while verifying the pre-start pause so startSession
		// resolves the launch and blocks on holdStart instead of failing early in
		// agentspec.ResolveWith before reaching claimStart.
		waitStoppedListed(t, d, s.ID())
		select {
		case <-d.statusPoke:
			t.Fatal("resumeSession emitted premature status poke before restart attempt")
		case err := <-errCh:
			t.Fatalf("resumeSession returned prematurely before start gate released: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		// Remove the binary right before releasing the start gate so the restart
		// attempt fails and emits the deferred status poke.
		if err := os.Remove(prog); err != nil {
			t.Fatal(err)
		}
		releaseStart()

		if err := <-errCh; err == nil {
			t.Fatal("expected resumeSession to fail when binary is missing")
		}
		if st := stateOf(d.listSessions(), s.ID()); st != string(protocol.StateStopped) {
			t.Fatalf("listed state after failed resume = %q, want %q", st, protocol.StateStopped)
		}
		select {
		case <-d.statusPoke:
		case <-time.After(time.Second):
			t.Fatal("resumeSession did not poke status after failed restart left session StateStopped")
		}
	})
}
