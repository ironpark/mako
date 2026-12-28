//go:build unix

package daemon

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// closedRig is a daemon whose claude notes each start, with its environment's
// UNDO_TEST and its arguments, in the file starts.
func closedRig(t *testing.T) (d *Daemon, project, starts string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	project, starts = filepath.Join(t.TempDir(), "project"), filepath.Join(t.TempDir(), "starts")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do case \"$a\" in --help|-h|--version) exit 0;; esac; done\n" +
		"echo \"$UNDO_TEST $*\" >> " + starts + "\n" +
		"exec cat\n"
	claude := filepath.Join(bin, "claude")
	if err := os.WriteFile(claude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d = meshDaemonPrepared(t, "undo", func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{"claude": {Command: []string{claude}}}
	}, func(d *Daemon) { d.mcp = nil })
	return d, project, starts
}

func TestReopenBringsBackClosedSession(t *testing.T) {
	d, project, starts := closedRig(t)
	c := dialDaemon(t, d)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "claude", Project: project, Name: "Mine", Env: map[string]string{"UNDO_TEST": "kept"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, conversation := s.ID(), s.Info().GetConversationId()
	if conversation == "" {
		t.Fatal("no conversation ID")
	}
	s.SetTitle("Fixing the build")
	startsIn(t, starts, 1)

	if err := c.Kill(t.Context(), &protocol.CloseSession{SessionId: id, Reopenable: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.savedRecord(id); ok || len(d.listSessions()) != 0 {
		t.Fatal("the closed session is still listed")
	}
	// A resume that waited for the close does not undo it.
	if _, err := c.Resume(t.Context(), &protocol.ResumeSession{SessionId: id}); err == nil {
		t.Fatal("a plain resume brought the closed session back")
	}

	got, err := c.Resume(t.Context(), &protocol.ResumeSession{SessionId: id, Reopen: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetId() != id || got.GetState() != protocol.StateRunning || got.GetProject() != s.Info().GetProject() ||
		got.GetName() != "Mine" || got.GetTitle() != "Fixing the build" || got.GetConversationId() != conversation {
		t.Fatalf("brought back as %+v", got)
	}
	if line := startsIn(t, starts, 2)[1]; !strings.Contains(line, conversation) || !strings.HasPrefix(line, "kept ") {
		t.Fatalf("started again as %q, want conversation %q and its environment", line, conversation)
	}
	if _, ok := d.savedRecord(id); !ok {
		t.Fatal("the session brought back is not saved")
	}

	// Its host serves it, and not a caller that still holds the closed one.
	if _, _, err := d.host(t.Context(), s); err != errHostClosed {
		t.Fatalf("a host for the instance closed: %v", err)
	}
	desk := followHost(t, c, &protocol.SubscribeSession{SessionId: id, ClientId: "desk"}, nil)
	desk.until("the session", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == id })
	act(t, c, &protocol.SessionAction{SessionId: id, ClientId: "desk", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "And the tests"}}})
	desk.until("the draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "And the tests" })

	// Closed again it comes back again, asked twice it is the same one, and a
	// session never closed does not.
	if err := d.closeReopenable(id); err != nil {
		t.Fatal(err)
	}
	again, err := d.reopenSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := d.reopenSession(t.Context(), id); err != nil || same != again {
		t.Fatalf("reopened twice: %v", err)
	}
	if _, err := c.Resume(t.Context(), &protocol.ResumeSession{SessionId: "missing", Reopen: true}); !protocol.HasCode(err, protocol.CodeNotKept) {
		t.Fatalf("reopening a session that never was: %v", err)
	}
}

func TestOnlyReopenableClosesAreKept(t *testing.T) {
	d := meshDaemon(t, "kept")
	request := &protocol.OpenSession{Agent: "claude"}
	seedTestRecord(t, d, sessionstore.Record{ID: "mine", Def: sessionstore.Definition{Agent: "claude", Request: request}})
	for i := range maxClosedSessions + 1 {
		child := fmt.Sprintf("child-%d", i)
		seedTestRecord(t, d, sessionstore.Record{ID: child, Def: sessionstore.Definition{Agent: "claude", ParentID: "mine", Request: request}})
	}
	seedTestRecord(t, d, sessionstore.Record{ID: "rolled-back", Def: sessionstore.Definition{Agent: "claude", Request: request}})
	if err := d.closeReopenable("mine"); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession("rolled-back"); err != nil {
		t.Fatal(err)
	}
	if len(d.closed.list) != 1 || d.closed.list[0].rec.ID != "mine" {
		t.Fatalf("%d kept, want the one closed as reopenable", len(d.closed.list))
	}
}

func TestReopenThatFailsLeavesTheSessionClosed(t *testing.T) {
	d, project, starts := closedRig(t)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "claude", Project: project, Env: map[string]string{"UNDO_TEST": "kept"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	startsIn(t, starts, 1)
	if err := d.closeReopenable(id); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(project, project+"-away"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := d.reopenSession(t.Context(), id); err == nil {
			t.Fatal("reopened in a folder that is gone")
		}
		if d.storeSessions().HasRecord(id) || len(d.listSessions()) != 0 || d.sessionRequestEnv(id) != nil {
			t.Fatal("the session that did not start stays listed")
		}
	}
	if err := os.Rename(project+"-away", project); err != nil {
		t.Fatal(err)
	}
	back, err := d.reopenSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if line := startsIn(t, starts, 2)[1]; !strings.HasPrefix(line, "kept ") {
		t.Fatalf("started again as %q, without its environment", line)
	}
	_, let, err := d.host(t.Context(), back)
	if err != nil {
		t.Fatal(err)
	}
	let()
}

func TestReopenedShellDoesNotRunItsCommandAgain(t *testing.T) {
	d, project, _ := closedRig(t)
	t.Setenv("SHELL", "/bin/sh")
	ran := filepath.Join(t.TempDir(), "ran")
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "shell", Project: project, Args: []string{"-c", "echo once >> " + ran + "; exec cat"},
	})
	if err != nil {
		t.Fatal(err)
	}
	startsIn(t, ran, 1)
	if err := d.closeReopenable(s.ID()); err != nil {
		t.Fatal(err)
	}
	back, err := d.reopenSession(t.Context(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if command := strings.Join(back.Info().GetCommand(), " "); strings.Contains(command, "once") {
		t.Fatalf("reopened as %q", command)
	}
}

// The log tells a session closed as it ran from one that had exited.
func TestCloseLogsWhetherTheSessionRan(t *testing.T) {
	d := pluginChildDaemon(t, plugin.New(plugin.Config{}))
	logs := &lockedBuffer{}
	d.log = slog.New(slog.NewTextHandler(logs, nil))
	for _, exited := range []bool{false, true} {
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if exited {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			waitSessionState(t, s, protocol.StateExited)
			d.waitSessionCleanup(s)
			if _, ok := d.sessions.get(s.ID()); !ok {
				t.Fatal("the exited session is not listed")
			}
		}
		if err := d.closeSession(s.ID()); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf(`msg="session closed" id=%s running=%v`, s.ID(), !exited)
		if got := logs.String(); !strings.Contains(got, want) {
			t.Errorf("exited %v: no %q in %s", exited, want, got)
		}
	}
}

// A session deleted leaves the archive, and is back in its place there when
// reopened, but not if that fails. One that is not this node's stays.
func TestADeletedSessionLeavesTheArchive(t *testing.T) {
	d, project, _ := closedRig(t)
	d.workspace.load(d.dir, d.config().NodeID)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id, asked := s.ID(), &protocol.HLC{Logical: 1}
	in := func(rank string) *protocol.ElementMeta {
		return &protocol.ElementMeta{AddedAt: asked, Rank: rank, RankClock: asked}
	}
	if _, err := d.workspace.edit(&protocol.WorkspaceState{ArchivedSessions: map[string]*protocol.ElementMeta{
		id: in("b"), "another node's": in("a"), "a later one's": in("c"),
	}}); err != nil {
		t.Fatal(err)
	}
	archived := func(want ...string) {
		t.Helper()
		if got := workspace.ArchivedSessions(d.workspace.get(false).GetState()); !slices.Equal(got, want) {
			t.Errorf("archived are %q, want %q", got, want)
		}
	}
	if err := d.closeReopenable(id); err != nil {
		t.Fatal(err)
	}
	archived("another node's", "a later one's")
	if _, err := d.reopenSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	archived("another node's", id, "a later one's")
	if err := d.closeReopenable(id); err != nil {
		t.Fatal(err)
	}
	closed, _ := d.closed.get(id)
	lease, err := d.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseResume)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.seedClosed(lease, closed); err != nil {
		t.Fatal(err)
	}
	d.unseedClosed(lease)
	lease.Release()
	archived("another node's", "a later one's")
	if _, err := d.reopenSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession(id); err != nil {
		t.Fatal(err)
	}
	archived("another node's", "a later one's")
}

// A session archived by an edit that comes once it is deleted, from a window
// here or another node, does not stay in the archive. Reopened, it can be
// archived again.
func TestADeletedSessionIsNotArchivedLater(t *testing.T) {
	d, project, _ := closedRig(t)
	d.workspace.load(d.dir, d.config().NodeID)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id, asked := s.ID(), &protocol.HLC{Logical: 1}
	archive := func(w *workspaces, ids ...string) {
		t.Helper()
		in := map[string]*protocol.ElementMeta{}
		for i, id := range ids {
			in[id] = &protocol.ElementMeta{AddedAt: asked, Rank: string(rune('a' + i)), RankClock: asked}
		}
		if _, err := w.edit(&protocol.WorkspaceState{ArchivedSessions: in}); err != nil {
			t.Fatal(err)
		}
	}
	archived := func(when string, w *workspaces, want ...string) {
		t.Helper()
		if got := workspace.ArchivedSessions(w.get(false).GetState()); !slices.Equal(got, want) {
			t.Errorf("%s, archived are %q, want %q", when, got, want)
		}
	}
	if err := d.closeReopenable(id); err != nil {
		t.Fatal(err)
	}
	archive(&d.workspace, id, "another node's")
	archived("by a window", &d.workspace, "another node's")

	var peer workspaces
	if _, err := peer.load(t.TempDir(), "peer"); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.merge(d.workspace.get(true)); err != nil {
		t.Fatal(err)
	}
	archive(&peer, id)
	archived("on the other node", &peer, id, "another node's")
	if _, err := d.workspace.merge(peer.get(true)); err != nil {
		t.Fatal(err)
	}
	archived("by another node", &d.workspace, "another node's")
	if _, err := peer.merge(d.workspace.get(true)); err != nil {
		t.Fatal(err)
	}
	archived("told of it, the other node", &peer, "another node's")

	if _, err := d.reopenSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	archive(&d.workspace, id)
	archived("reopened", &d.workspace, id, "another node's")
}

// A session deleted while an edit that archives it is being written down does
// not stay in the archive either.
func TestASessionDeletedAsItIsArchivedLeavesTheArchive(t *testing.T) {
	d, _, _ := closedRig(t)
	d.workspace.load(d.dir, d.config().NodeID)
	asked := &protocol.HLC{Logical: 1}
	for i := range 40 {
		id := fmt.Sprintf("s%d", i)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := d.workspace.edit(&protocol.WorkspaceState{ArchivedSessions: map[string]*protocol.ElementMeta{id: {AddedAt: asked, Rank: "a", RankClock: asked}}}); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			time.Sleep(time.Duration(i%8) * 50 * time.Microsecond)
			d.unarchiveDeleted(id)
		})
		wg.Wait()
		if d.archivedAs(id) != nil {
			t.Fatalf("%s, deleted, is archived", id)
		}
	}
}
