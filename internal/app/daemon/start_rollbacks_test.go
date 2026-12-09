package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// An ACP branch, or a fork of a session's tip, of a named session is named
// as its start names it, after its source, live and saved.
func TestANamedACPBranchOrForkIsNamedAfterItsSource(t *testing.T) {
	t.Run("branch", func(t *testing.T) {
		d, req := boxedBranchSource(t)
		if _, err := d.renameSession(req.SourceSessionId, "named source"); err != nil {
			t.Fatal(err)
		}
		a, _, _ := gatedACP(t.TempDir())
		repointAgent(d, "target", a)
		req.TargetAgent = "target"
		d.confinement = unconfinedSandbox{}
		r, err := d.branchSessionFromTurn(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(r.Session.Id) })
		e, _ := d.savedEntry(r.Session.Id)
		if r.Session.Name != "named source (branch)" || e.Info.GetName() != r.Session.Name {
			t.Fatalf("the branch is named %q live, %q saved, want %q", r.Session.Name, e.Info.GetName(), "named source (branch)")
		}
	})
	t.Run("fork", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		a, _, _ := gatedACP(t.TempDir())
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{"fake-acp": a})
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "fake-acp", Project: p, Name: "named source"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(s.ID()) })
		sendAndWaitTurn(t, d, s, "first turn", "Hello from ACP v2: first turn")
		fork, err := d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: s.ID(), ForkTip: true, ExpectedConversationId: s.Info().GetConversationId()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(fork.Id) })
		e, _ := d.savedEntry(fork.Id)
		if fork.Name != "named source (fork)" || e.Info.GetName() != fork.Name {
			t.Fatalf("the fork is named %q live, %q saved, want %q", fork.Name, e.Info.GetName(), "named source (fork)")
		}
	})
}

// gitIn runs git in dir, failing t should it fail.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A promotion a session's start refuses, as it would persist it, or a
// cancel of which as it waits for one, takes back what it made, and then
// its record: none is left that a boot would roll back, of names that
// may by then be another's.
func TestAPromotionRefusedLeavesNoRecordOfItself(t *testing.T) {
	for _, how := range []string{"refused", "cancelled"} {
		t.Run(how, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			gate := t.TempDir()
			ready, release := filepath.Join(gate, "ready"), filepath.Join(gate, "release")
			setup := "setup_cmd = \"touch '" + ready + "'; while [ ! -f '" + release + "' ]; do sleep 0.05; done\"\n"
			repo, cfg := initDaemonGitRepo(t, setup)
			a, env, initReady := gatedACP(t.TempDir())
			d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"operator": a})
			d.repoTrust = repotrust.Open(t.TempDir())
			if _, err := d.repoTrust.Trust(repo, ".mako/worktree.toml", repotrust.Hash(cfg)); err != nil {
				t.Fatal(err)
			}
			id := savedStopped(d, repo, "operator", false)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := d.promoteSessionToWorktree(ctx, &protocol.PromoteToWorktree{SessionId: id, Branch: "promoted", KeepMainChanges: true})
				done <- err
			}()
			waitForWithin(t, 20*time.Second, "the promotion's setup", func() bool { _, err := os.Stat(ready); return err == nil })
			e, _ := d.savedEntry(id)
			if e.PendingPromotion == nil || e.PendingPromotion.Token == "" {
				t.Fatalf("the promotion under way is recorded as %+v, want its record and identity", e.PendingPromotion)
			}
			wt := e.PendingPromotion.WorktreePath
			started := make(chan error, 1)
			if how == "refused" {
				// The session starts as the promotion makes its worktree.
				s, err := d.startSession(t.Context(), id, &protocol.OpenSession{Agent: "operator", Project: repo})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })
			} else {
				// A start of it is under way as the promotion would persist.
				go func() {
					req := &protocol.OpenSession{Agent: "operator", Project: repo, Env: env}
					_, err := d.startSession(t.Context(), id, req)
					started <- err
				}()
				waitForWithin(t, 20*time.Second, "the start's agent", func() bool { _, err := os.Stat(initReady); return err == nil })
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if how == "cancelled" {
				// It waits for the start, then is cancelled.
				time.Sleep(300 * time.Millisecond)
				cancel()
			}
			err := <-done
			switch {
			case how == "refused" && (err == nil || !strings.Contains(err.Error(), "changed concurrently")):
				t.Fatalf("the promotion: %v, want it refused", err)
			case how == "cancelled" && err != context.Canceled: //nolint:errorlint // its wait for the start's, unwrapped
				t.Fatalf("the promotion: %v, want it cancelled as it waited for the start", err)
			}
			if how == "cancelled" {
				if err := os.WriteFile(filepath.Join(filepath.Dir(initReady), "release"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := <-started; err == nil {
					if s, ok := d.sessions.get(id); ok {
						t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })
					}
				}
			}
			if _, err := os.Stat(wt); !os.IsNotExist(err) {
				t.Errorf("its worktree is left: %v", err)
			}
			if out := gitIn(t, repo, "branch", "--list", "promoted"); out != "" {
				t.Errorf("its branch is left: %q", out)
			}
			if p := d.saved[id].PendingPromotion; p != nil {
				t.Errorf("its record is left in memory: %+v", p)
			}
			if p, _ := restartACPTestDaemon(t, d).savedEntry(id); p.PendingPromotion != nil {
				t.Errorf("its record is left on disk: %+v", p.PendingPromotion)
			}
		})
	}
}

// A boot's sweep of a promotion's record takes back only what the
// promotion made: a worktree, and branch, of its names another made since
// (the user, a later promotion) are left as they are, and of its own, its
// snapshot refs, gone.
func TestABootRollsBackOnlyWhatItsPromotionMade(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	repo, _ := initDaemonGitRepo(t, "")
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{})
	id := savedStopped(d, repo, "operator", false)
	prep, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{SessionID: id, Project: repo, Branch: "promoted"})
	if err != nil {
		t.Fatal(err)
	}
	wt := prep.Made.Path
	// What the promotion made is gone, and its names reused: a worktree of
	// the user's at its path, on a branch of its name, of another commit.
	gitIn(t, repo, "worktree", "remove", "--force", wt)
	gitIn(t, repo, "branch", "-D", "promoted")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "commit", "-qam", "v2")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "promoted", wt)
	theirs := gitIn(t, repo, "rev-parse", "promoted")
	if err := os.WriteFile(filepath.Join(wt, "work.txt"), []byte("the user's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The promotion's record, as a crash before it persisted left it.
	d.sessionMu.Lock()
	e := d.saved[id]
	e.PendingPromotion = pendingPromotionOf(prep.Mark, "preparing")
	d.saved[id] = e
	if err := d.saveSessionsLocked(); err != nil {
		t.Fatal(err)
	}
	d.sessionMu.Unlock()
	next := restartACPTestDaemon(t, d)
	next.sweepPendingPromotions(t.Context())
	if got, err := os.ReadFile(filepath.Join(wt, "work.txt")); err != nil || string(got) != "the user's\n" {
		t.Fatalf("the user's worktree at the promotion's path: %q, %v", got, err)
	}
	if got := gitIn(t, repo, "rev-parse", "promoted"); got != theirs {
		t.Fatalf("the user's branch is at %q, want %q", got, theirs)
	}
	if refs := gitIn(t, repo, "for-each-ref", prep.SnapshotPrefix); refs != "" {
		t.Errorf("the promotion's snapshot refs are left: %q", refs)
	}
	if e, _ := next.savedEntry(id); e.PendingPromotion != nil {
		t.Errorf("the record is left: %+v", e.PendingPromotion)
	}
}

// failingJournal has d's journal fail its writes, until the second, on
// which, before it fails it, the user renames session id, which is saved
// once the journal writes again: as a step that journaled a write ahead
// fails to flush it, and is undone.
func failingJournal(t *testing.T, d *Daemon, id, name string) (renamed func() error) {
	t.Helper()
	var (
		mu       sync.Mutex
		failing  = true
		writes   int
		renameCh = make(chan error, 1)
	)
	j := &d.sessionMu.journal
	j.writeMu.Lock()
	j.write = func(path string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if !failing {
			return fsutil.Write(path, data)
		}
		writes++
		if writes == 2 {
			// The rename takes sessionMu, and waits to write until this
			// write fails: the step's undo comes after it.
			go func() {
				_, err := d.renameSession(id, name)
				renameCh <- err
			}()
			for d.sessionMu.TryLock() {
				d.sessionMu.mu.Unlock()
				time.Sleep(time.Millisecond)
			}
			failing = false
		}
		return errors.New("the disk is full")
	}
	j.writeMu.Unlock()
	t.Cleanup(func() {
		j.writeMu.Lock()
		j.write = nil
		j.writeMu.Unlock()
	})
	return func() error {
		select {
		case err := <-renameCh:
			return err
		case <-time.After(10 * time.Second):
			return errors.New("no rename")
		}
	}
}

// A run's ID a step journals ahead of its run, whose flush fails, is
// undone by itself alone: of the Codex bridge's, a PTY's restart's, an ACP
// agent's core's, a rename accepted meanwhile is kept.
func TestAFailedRunWriteAheadKeepsARenameMeanwhile(t *testing.T) {
	steps := map[string]func(t *testing.T, d *Daemon, id string) error{
		"codex": func(t *testing.T, d *Daemon, id string) error {
			return d.codexWriteAhead(id)("another-core-run")
		},
		"pty restart": func(t *testing.T, d *Daemon, id string) error {
			spawned := false
			j := journalSpawn(d, func(context.Context, session.SpawnRequest) (*os.File, error) {
				spawned = true
				return nil, nil
			})
			_, err := j.Spawn(t.Context(), session.SpawnRequest{SessionID: id, RunID: "another-core-run"})
			if spawned {
				t.Error("the restart spawned though its run's ID is not on disk")
			}
			return err
		},
		"acp core": func(t *testing.T, d *Daemon, id string) error {
			s, err := session.StartHeadless(session.Spec{ID: id, NodeID: "node", Agent: "operator"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			b := &acpBridge{d: d, sessionID: id, coreMeta: corewire.ACPMeta{Transport: "stdio"}}
			b.sess = s
			_, err = b.startTransport(t.Context(), []string{"/bin/false"}, nil)
			return err
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			d, p := newACPTestDaemon(t, map[string]agentspec.Agent{})
			d.coreBinary = "mako-core"
			id := savedStopped(d, p, "operator", false)
			d.sessionMu.Lock()
			e := d.saved[id]
			e.Intent, e.RunID = "starting", ""
			if name == "pty restart" {
				e.Intent, e.RunID = "live", "the-core-run"
			}
			d.journalSessionLocked(id, e)
			d.sessionMu.Unlock()
			renamed := failingJournal(t, d, id, "renamed meanwhile")
			if err := step(t, d, id); err == nil {
				t.Fatal("the step's write ahead was flushed")
			}
			if err := renamed(); err != nil {
				t.Fatal(err)
			}
			got := d.saved[id]
			if got.Info.GetName() != "renamed meanwhile" {
				t.Errorf("undone to the name %q, want the rename's", got.Info.GetName())
			}
			if got.Intent != e.Intent || got.RunID != e.RunID || got.CodexRunID != "" {
				t.Errorf("undone to run %q/%q/%q, want %q/%q/", got.Intent, got.RunID, got.CodexRunID, e.Intent, e.RunID)
			}
			if err := d.flushSessions(); err != nil {
				t.Fatal(err)
			}
			if disk, _ := restartACPTestDaemon(t, d).savedEntry(id); disk.Info.GetName() != "renamed meanwhile" {
				t.Errorf("saved the name %q, want the rename's", disk.Info.GetName())
			}
		})
	}
}

// A promotion whose restart in its worktree fails gives back only what it
// moved: a rename accepted as the restart ran is kept.
func TestAPromotionsFailedRestartKeepsARenameMeanwhile(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	repo, _ := initDaemonGitRepo(t, "")
	a, _, _ := gatedACP(t.TempDir())
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"operator": a})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "operator", Project: repo, Name: "before"})
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "release")
	a.Env = map[string]string{"MAKO_TEST_ACP_SERVER": "v2", "MAKO_TEST_ACP_NEW_TITLE": "restarting", "MAKO_TEST_ACP_NEW_REFUSE": gate}
	repointAgent(d, "operator", a)
	done := make(chan error, 1)
	go func() {
		_, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: s.ID(), Branch: "restart", KeepMainChanges: true})
		done <- err
	}()
	waitForWithin(t, 20*time.Second, "the promotion's restart", func() bool {
		select {
		case err := <-done:
			t.Fatalf("the promotion ended early: %v", err)
		default:
		}
		current, _ := d.sessions.get(s.ID())
		return current != nil && current != s && current.AutoTitle() == "restarting"
	})
	if _, err := d.renameSession(s.ID(), "renamed meanwhile"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("the promotion's restart succeeded")
	}
	e := d.saved[s.ID()]
	if e.Info.GetName() != "renamed meanwhile" {
		t.Errorf("undone to the name %q, want the rename's", e.Info.GetName())
	}
	if e.Info.GetProject() != repo || e.Info.GetWorktree() != nil || e.Request.GetProject() != repo || e.PendingPromotion != nil {
		t.Errorf("undone to project %q worktree %v request %q record %+v, want it in %q as before", e.Info.GetProject(), e.Info.GetWorktree(), e.Request.GetProject(), e.PendingPromotion, repo)
	}
	if disk, _ := restartACPTestDaemon(t, d).savedEntry(s.ID()); disk.Info.GetName() != "renamed meanwhile" {
		t.Errorf("saved the name %q, want the rename's", disk.Info.GetName())
	}
}

// A meta prompt acts for the run of its session it was started for, and
// for no other: one started as an ACP agent initializes acts for the run
// once it commits; one of a run whose process exited, for none.
func TestAMetaPromptActsForItsRunAlone(t *testing.T) {
	t.Run("started as its agent initializes", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		a, env, ready := gatedACP(t.TempDir())
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{"a": a})
		id := newSessionID()
		done := make(chan error, 1)
		go func() {
			_, err := d.startSession(t.Context(), id, &protocol.OpenSession{Agent: "a", Project: p, Env: env})
			done <- err
		}()
		waitForWithin(t, 20*time.Second, "the agent to initialize", func() bool { _, err := os.Stat(ready); return err == nil })
		h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: id}, p, "", nil, "")
		if err := h.actsFor(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(ready), "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if s, ok := d.sessions.get(id); ok {
			t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })
		}
		if err := h.actsFor(); err != nil {
			t.Fatalf("of the run it was started for, committed: %v", err)
		}
	})
	t.Run("of a run exited", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		gate := filepath.Join(t.TempDir(), "exit")
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{
			"native": {Command: []string{"/bin/sh", "-c", "while [ ! -f '" + gate + "' ]; do sleep 0.05; done"}},
		})
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "native", Project: p})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })
		h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, p, "", nil, "")
		if err := h.actsFor(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		<-s.Done()
		d.waitSessionCleanup(s)
		if err := h.actsFor(); err == nil {
			t.Fatal("a meta prompt of a run exited acts for its session")
		}
		if !d.catalogLimitAt(s.ID(), h.gen).cacheOnly {
			t.Error("a meta prompt of a run exited asks agents for catalogs")
		}
	})
}
