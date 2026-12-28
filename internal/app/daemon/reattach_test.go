package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestReattachReplayDeadlineAndVersionQuarantine(t *testing.T) {
	run := t.TempDir()
	d := New(&config.Config{NodeID: "node"}, nil)
	if _, err := makoenv.EnsureCoreSocketDir(run); err != nil {
		t.Fatal(err)
	}
	var sockets []net.Listener
	defer func() {
		for _, ln := range sockets {
			_ = ln.Close()
		}
	}()
	const runID = "0011223344556677"
	for _, id := range []string{"hung1", "hung2", "future"} {
		m := corewire.Metadata{ProtoVersion: corewire.ProtoVersion, SessionID: id, RunID: runID, Mode: corewire.ModePTY, Token: "token", CoreBuild: "old"}
		if id == "future" {
			m.ProtoVersion++
		}
		path, _ := corewire.MetadataPath(run, id, runID)
		if err := corewire.WriteMetadataAtomic(path, m); err != nil {
			t.Fatal(err)
		}
		seedTestRecordWithRun(t, d, sessionstore.Record{
			ID:  id,
			Def: sessionstore.Definition{Request: &protocol.OpenSession{}},
		}, sessionstore.PhaseLive, sessionstore.ExecState{RunID: runID})
		if id == "future" {
			continue
		}
		addr, _ := corewire.SocketAddr(run, id, runID)
		ln, err := corewire.Listen(addr)
		if err != nil {
			t.Fatal(err)
		}
		sockets = append(sockets, ln)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			_, _ = corewire.ReadFrame(c)
			_ = corewire.WriteJSONFrame(c, corewire.FrameHello, corewire.HelloPayload{ProtoVersion: corewire.ProtoVersion, Mode: corewire.ModePTY})
			_, _ = corewire.ReadFrame(c) // ATTACH without answering REPLAY_DONE.
			_, _ = corewire.ReadFrame(c)
		}()
	}
	start := time.Now()
	ids, live, q, err := d.reattachCores(t.Context(), run)
	if err != nil || len(ids) != 0 || len(live) != 0 || len(q) != 3 {
		t.Fatalf("ids %v live %d quarantined %d err %v", ids, len(live), len(q), err)
	}
	if elapsed := time.Since(start); elapsed >= 5500*time.Millisecond {
		t.Fatalf("parallel recovery took %s", elapsed)
	}
	if err := newCoreGCPlan("new", nil, live, q).run(run); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"hung1", "hung2", "future"} {
		path, _ := corewire.MetadataPath(run, id, runID)
		rp, ok := d.storeSessions().RunPersist(id)
		if !ok || rp.Phase != sessionstore.PhaseLive {
			t.Fatalf("lost journal for %s: ok=%v rp=%+v", id, ok, rp)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

// A session whose deletion a crash cut short is deleted as the daemon starts,
// and leaves the archive then.
func TestReattachFinishesADeletionOfAnArchivedSession(t *testing.T) {
	run := t.TempDir()
	d := New(&config.Config{NodeID: "test"}, nil)
	d.storeSessions().BindPath(filepath.Join(run, "sessions.v2.json"), d.config().NodeID)
	if _, err := d.workspace.load(run, d.config().NodeID); err != nil {
		t.Fatal(err)
	}
	seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:  "s",
		Def: sessionstore.Definition{Request: &protocol.OpenSession{}},
	}, sessionstore.PhaseClosing, sessionstore.ExecState{})
	seedTestRecord(t, d, sessionstore.Record{ID: "led", Def: sessionstore.Definition{Agent: "claude", ParentID: "s", Joined: true}})
	asked := &protocol.HLC{Logical: 1}
	if _, err := d.workspace.edit(&protocol.WorkspaceState{ArchivedSessions: map[string]*protocol.ElementMeta{"s": {AddedAt: asked}}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(run, "cores"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := d.reattachCores(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if d.storeSessions().HasRecord("s") {
		t.Fatal("it is not deleted")
	}
	if d.archivedAs("s") != nil {
		t.Error("it is still archived")
	}
	if notes := notesTo(d, "led"); len(notes) != 1 || mustTestRecord(t, d, "led").Def.ParentID != "" {
		t.Errorf("the agent it led was told %+v", notes)
	}
}

func TestReattachOrphanClose(t *testing.T) {
	run := t.TempDir()
	d := New(&config.Config{}, nil)
	m := corewire.Metadata{SessionID: "orphan", RunID: "0011223344556677", Mode: corewire.ModePTY, ProtoVersion: corewire.ProtoVersion}
	path, _ := corewire.MetadataPath(run, m.SessionID, m.RunID)
	if err := corewire.WriteMetadataAtomic(path, m); err != nil {
		t.Fatal(err)
	}
	if _, err := makoenv.EnsureCoreSocketDir(run); err != nil {
		t.Fatal(err)
	}
	addr, _ := corewire.SocketAddr(run, m.SessionID, m.RunID)
	ln, err := corewire.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	frame := make(chan corewire.FrameType, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = corewire.ReadFrame(c)
		_ = corewire.WriteJSONFrame(c, corewire.FrameHello, corewire.HelloPayload{ProtoVersion: corewire.ProtoVersion, Mode: m.Mode})
		f, _ := corewire.ReadFrame(c)
		frame <- f.Type
	}()
	_, _, q, err := d.reattachCores(t.Context(), run)
	if err != nil || len(q) != 0 {
		t.Fatalf("orphan quarantine %d err %v", len(q), err)
	}
	select {
	case typ := <-frame:
		if typ != corewire.FrameClose {
			t.Fatal(typ)
		}
	default:
		t.Fatal("orphan never received CLOSE")
	}
}

func TestCoreRestartWriteAhead(t *testing.T) {
	run := t.TempDir()
	d := New(&config.Config{NodeID: "test"}, nil)
	d.storeSessions().BindPath(filepath.Join(run, "sessions.v2.json"), d.config().NodeID)
	_, activeRun := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:  "s",
		Def: sessionstore.Definition{Request: &protocol.OpenSession{}},
	}, sessionstore.PhaseLive, sessionstore.ExecState{RunID: "old"})
	const next = "0011223344556677"
	j := journalSpawn(d, activeRun, func(ctx context.Context, req session.SpawnRequest) (*os.File, error) {
		reloaded := New(d.config(), nil)
		if err := reloaded.loadSessions(run); err != nil {
			t.Fatal(err)
		}
		if rp, ok := reloaded.storeSessions().RunPersist("s"); !ok || rp.Phase != sessionstore.PhaseStarting || rp.Exec.RunID != next {
			t.Fatalf("spawn observed journal ok=%v %+v", ok, rp)
		}
		// Concurrent reads must not block during spawn.
		if _, ok := d.storeSessions().Get("s"); !ok {
			t.Fatal("store reader blocked or missing record during spawn")
		}
		return os.Open(os.DevNull)
	})
	f, err := j.Spawn(t.Context(), session.SpawnRequest{SessionID: "s", RunID: next})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if rp, ok := d.storeSessions().RunPersist("s"); !ok || rp.Phase != sessionstore.PhaseLive || rp.Exec.RunID != next {
		t.Fatalf("restart not committed: ok=%v %+v", ok, rp)
	}
}

// Exercise the actual start and boot entry points for both halves of Codex,
// then force-restart the adopted bridge and verify both new generations.
func TestReattachCodexPairAndRestart(t *testing.T) {
	core, hash, fake, dir, run := buildTestMakoCoreAndFakeCodex(t)
	t.Cleanup(func() { _, _ = corewire.CloseAllInDir(context.Background(), run, time.Second) })
	cfg := config.Default()
	cfg.Agents = map[string]agentspec.Agent{"codex": {Command: []string{fake}}}
	project := t.TempDir()
	newDaemon := func() *Daemon {
		d := New(cfg, nil)
		d.dir, d.coreBinary, d.coreBuildHash = dir, core, hash
		if err := d.loadSessions(dir); err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := newDaemon()
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	initial, _ := d.storeSessions().RunPersist(id)
	pid := s.PID()
	if initial.Exec.CodexRunID == "" || initial.Phase != sessionstore.PhaseLive || d.codexBridge(id) == nil {
		t.Fatal("expected journaled Codex pair")
	}
	d.detachAllCodexBridges()
	d.sessions.detachAll()
	d.waitSessionCleanup(s)
	d.conversations.stopAndWait()
	recovered := newDaemon()
	defer recovered.conversations.stopAndWait()
	live, metas, q, err := recovered.reattachCores(t.Context(), run)
	if err != nil || !live[id] || len(metas) != 2 || len(q) != 0 {
		t.Fatalf("reattach: live %v metas %d quarantine %d err %v", live, len(metas), len(q), err)
	}
	s, _ = recovered.sessions.get(id)
	defer func() { _ = s.Close(); recovered.waitSessionCleanup(s) }()
	bridge := recovered.codexBridge(id)
	if s.PID() != pid || bridge == nil {
		t.Fatal("lost PTY or server during recovery")
	}
	if _, err := recovered.forceRestartCodexBridge(s, bridge); err != nil {
		t.Fatal(err)
	}
	next, _ := recovered.storeSessions().RunPersist(id)
	if next.Phase != sessionstore.PhaseLive || next.Exec.RunID == initial.Exec.RunID || next.Exec.CodexRunID == initial.Exec.CodexRunID || s.PID() == pid || next.Exec.AgentPID != s.PID() {
		t.Fatalf("replacement pair failed: %+v", next)
	}
	for _, idRun := range []string{next.Exec.RunID, next.Exec.CodexRunID} {
		path, _ := corewire.MetadataPath(run, id, idRun)
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReattachCoresWithLegacyRunDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("desktop Unix legacy $TMPDIR migration test")
	}
	core, hash, _, _, _ := buildTestMakoCoreAndFakeCodex(t)
	dir := t.TempDir()
	legacyRun, err := os.MkdirTemp("/tmp", "ml-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = corewire.CloseAllInDir(context.Background(), legacyRun, time.Second)
		_ = os.RemoveAll(legacyRun)
	})
	newRun, err := os.MkdirTemp("/tmp", "mn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = corewire.CloseAllInDir(context.Background(), newRun, time.Second)
		_ = os.RemoveAll(newRun)
	})

	cfg := config.Default()
	d1 := New(cfg, nil)
	d1.dir, d1.coreBinary, d1.coreBuildHash = dir, core, hash
	if err := d1.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	// Spawn a live core in the pre-unification legacyRun directory.
	id := "0123456789abcdef"
	runID := "aabbccddeeff0011"
	project := t.TempDir()
	_, activeRun := seedTestRecordWithRun(t, d1, sessionstore.Record{
		ID:    id,
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Project: project}},
		Place: sessionstore.Place{Project: project},
	}, sessionstore.PhaseStarting, sessionstore.ExecState{RunID: runID})
	spawner := d1.sessionSpawner(activeRun, legacyRun)
	s, err := session.Start(session.Spec{
		ID:      id,
		Project: project,
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		RunID:   runID,
		Spawner: spawner,
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := d1.storeSessions().AcquireLease(t.Context(), id, sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := d1.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, cerr := tx.CommitRun(lease, activeRun, sessionstore.CommitRunOpts{
			Def:     sessionstore.Definition{Request: &protocol.OpenSession{Project: project}},
			Place:   sessionstore.Place{Project: project},
			Exec:    sessionstore.ExecState{RunID: runID},
			Session: s,
		})
		return cerr
	}); err != nil {
		lease.Release()
		t.Fatal(err)
	}
	lease.Release()
	if err := s.Detach(); err != nil {
		t.Fatal(err)
	}

	// Boot a new daemon using newRun + legacyRun and verify the core is recovered.
	d2 := New(cfg, nil)
	d2.dir, d2.coreBinary, d2.coreBuildHash = dir, core, hash
	if err := d2.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	live, metas, q, err := d2.reattachCoresWithLegacy(t.Context(), newRun, legacyRun)
	if err != nil || !live[id] || len(metas) != 1 || len(q) != 0 {
		t.Fatalf("reattachCoresWithLegacy: live=%v metas=%d q=%d err=%v", live, len(metas), len(q), err)
	}
	recovered, ok := d2.sessions.get(id)
	if !ok {
		t.Fatal("expected recovered session in registry")
	}
	defer func() {
		_ = recovered.Close()
		d2.waitSessionCleanup(recovered)
	}()
	rp, ok := d2.storeSessions().RunPersist(id)
	if !ok || rp.Exec.RunID != runID || rp.Phase != sessionstore.PhaseLive {
		t.Fatalf("saved run lost RunID or Phase: ok=%v %+v", ok, rp)
	}
}
