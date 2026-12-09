package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A start that commits saves its run as its live session has it, whole:
// what its provider told of it (an OMP RPC agent's goal and fast mode, an
// ACP agent's models and modes) and its size, as a daemon started again
// reads them; and of the fields other writers own, what they wrote as it
// ran (a rename).
func TestACommittedStartSavesItsRunAsItIs(t *testing.T) {
	t.Run("omp rpc", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		t.Setenv("HOME", t.TempDir())
		bin := writeFakeOMPRPCScript(t, t.TempDir(), filepath.Join(t.TempDir(), "argv"))
		raw, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		raw = bytes.ReplaceAll(raw, []byte(`"fastModeSupported":true`), []byte(`"fastModeSupported":true,"fastModeEnabled":true,"goal":{"enabled":true,"mode":"active","goal":{"id":"g1","status":"active","objective":"agent goal","tokensUsed":1,"timeUsedSeconds":1,"createdAt":1,"updatedAt":1}}`))
		if err := os.WriteFile(bin, raw, 0o700); err != nil {
			t.Fatal(err)
		}
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{"omp": {Command: []string{bin}, Protocol: agentspec.ProtocolOMPRPC}})
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "omp", Project: p, Cols: 113, Rows: 37})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(s.ID()) })
		live := s.Info()
		if live.GetGoal().GetText() != "agent goal" || !live.GetFastMode() {
			t.Fatalf("the agent told no goal or fast mode: %v", live)
		}
		e, _ := restartACPTestDaemon(t, d).savedEntry(s.ID())
		if e.Info.GetGoal().GetText() != live.GetGoal().GetText() || e.Info.GetFastMode() != live.GetFastMode() || e.Info.GetCols() != 113 || e.Info.GetRows() != 37 {
			t.Errorf("saved goal %q fast %v size %dx%d, want %q %v 113x37", e.Info.GetGoal().GetText(), e.Info.GetFastMode(), e.Info.GetCols(), e.Info.GetRows(), live.GetGoal().GetText(), live.GetFastMode())
		}
	})
	t.Run("acp", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		a, _, _ := gatedACP(t.TempDir())
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{"a": a})
		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "a", Project: p})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.closeSession(s.ID()) })
		live := s.Info().GetControls()
		if len(live.GetModels()) == 0 || len(live.GetModes()) == 0 {
			t.Fatalf("the agent advertised no models or modes: %v", live)
		}
		e, _ := restartACPTestDaemon(t, d).savedEntry(s.ID())
		if saved := e.Info.GetControls(); len(saved.GetModels()) != len(live.GetModels()) || len(saved.GetModes()) != len(live.GetModes()) {
			t.Errorf("saved models %v modes %v, want %v %v", saved.GetModels(), saved.GetModes(), live.GetModels(), live.GetModes())
		}
	})
	t.Run("native renamed as it starts", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		d, p := newACPTestDaemon(t, map[string]agentspec.Agent{
			"boxed": {Command: []string{"/bin/sh", "-c", "sleep 30"}, Sandbox: agentspec.SandboxWorkspace},
		})
		id := savedStopped(d, p, "boxed", false)
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
		d.confinement = wrappingSandbox{wrap: func() {
			if _, err := d.renameSession(id, "renamed as it starts"); err != nil {
				t.Error(err)
			}
		}}
		s, err := d.resumeSession(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })
		e, _ := restartACPTestDaemon(t, d).savedEntry(id)
		if e.Info.GetName() != "renamed as it starts" || s.Info().GetName() != e.Info.GetName() {
			t.Errorf("named %q saved, %q live, want the rename's", e.Info.GetName(), s.Info().GetName())
		}
		if mem := d.saved[id]; mem.Info.GetState() != protocol.StateRunning || mem.StartID != "" || !mem.WasRunning {
			t.Errorf("saved as %q, start %q, running %v, want its run committed", mem.Info.GetState(), mem.StartID, mem.WasRunning)
		}
	})
}

// wrappingSandbox confines nothing, and runs wrap as a start wraps its
// agent's command, once its session is saved, before it commits.
type wrappingSandbox struct {
	unconfinedSandbox
	wrap func()
}

func (w wrappingSandbox) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	w.wrap()
	return w.unconfinedSandbox.Command(spec, argv)
}

// recoverAfterCrash journals, as a crash left it, the record of the
// promotion of m of session id, before it persisted, and has a daemon
// started again recover it.
func recoverAfterCrash(t *testing.T, d *Daemon, id string, m gitops.PromotionMark) *Daemon {
	t.Helper()
	d.sessionMu.Lock()
	e := d.saved[id]
	e.PendingPromotion = pendingPromotionOf(m, "preparing")
	d.saved[id] = e
	if err := d.saveSessionsLocked(); err != nil {
		t.Fatal(err)
	}
	d.sessionMu.Unlock()
	next := restartACPTestDaemon(t, d)
	next.sweepPendingPromotions(t.Context())
	return next
}

// A boot recovering a promotion a crash left takes back nothing that may
// be the user's work: of the promotion's own worktree, only one without
// changes; no branch, its own or one made again of its name, advanced or
// not. Its snapshot refs go, and its record with what it took back, or
// stays while its own worktree is left, for the next boot.
func TestABootRecoversNothingThatMayBeTheUsersWork(t *testing.T) {
	for _, tc := range []string{"its own worktree, clean", "its own worktree, changed", "its own branch, advanced", "a branch made again at its base"} {
		t.Run(tc, func(t *testing.T) {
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
			wantWorktree, wantRecord := false, false
			wantBranch := gitIn(t, repo, "rev-parse", "promoted")
			switch tc {
			case "its own worktree, changed":
				if err := os.WriteFile(filepath.Join(wt, "work.txt"), []byte("the user's\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				wantWorktree, wantRecord = true, true
			case "its own branch, advanced":
				gitIn(t, wt, "commit", "-q", "--allow-empty", "-m", "the user's")
				wantBranch = gitIn(t, repo, "rev-parse", "promoted")
			case "a branch made again at its base":
				gitIn(t, repo, "worktree", "remove", "--force", wt)
				gitIn(t, repo, "branch", "-D", "promoted")
				gitIn(t, repo, "branch", "promoted", prep.Mark.Base)
			}
			next := recoverAfterCrash(t, d, id, prep.Mark)
			if _, err := os.Stat(wt); (err == nil) != wantWorktree {
				t.Errorf("its worktree left: %v, want %v", err == nil, wantWorktree)
			}
			if wantWorktree {
				if got, err := os.ReadFile(filepath.Join(wt, "work.txt")); err != nil || string(got) != "the user's\n" {
					t.Errorf("the worktree's change: %q, %v", got, err)
				}
			}
			if got := gitIn(t, repo, "rev-parse", "--verify", "--quiet", "promoted"); got != wantBranch {
				t.Errorf("the branch is at %q, want %q", got, wantBranch)
			}
			if refs := gitIn(t, repo, "for-each-ref", prep.SnapshotPrefix); refs != "" {
				t.Errorf("its snapshot refs are left: %q", refs)
			}
			if e, _ := next.savedEntry(id); (e.PendingPromotion != nil) != wantRecord {
				t.Errorf("its record: %+v, want one: %v", e.PendingPromotion, wantRecord)
			}
		})
	}
}

// A promotion that fails to persist (step 9) takes back what it made, and
// only then its record, in memory and on disk; what it cannot take back
// (a worktree locked), it keeps the record of, in memory and on disk,
// through later saves, for a boot to retry. So does one whose setup, or
// restart in its worktree, fails.
func TestAFailedPromotionKeepsItsRecordWhileWhatItMadeIsLeft(t *testing.T) {
	for _, tc := range []struct {
		name   string
		how    string
		locked bool
	}{
		{"persist fails", "persist", false},
		{"persist fails, worktree locked", "persist", true},
		{"setup fails, worktree locked", "setup", true},
		{"restart fails, worktree locked", "restart", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			t.Setenv("HOME", t.TempDir())
			setup := ""
			if tc.how == "setup" {
				setup = "setup_cmd = \"git worktree lock . && exit 21\"\n"
			}
			repo, cfg := initDaemonGitRepo(t, setup)
			a, _, _ := gatedACP(t.TempDir())
			d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"operator": a})
			d.repoTrust = repotrust.Open(t.TempDir())
			if setup != "" {
				if _, err := d.repoTrust.Trust(repo, ".mako/worktree.toml", repotrust.Hash(cfg)); err != nil {
					t.Fatal(err)
				}
			}
			var id string
			var wt string
			promoted := make(chan error, 1)
			switch tc.how {
			case "persist", "setup":
				id = savedStopped(d, repo, "operator", false)
				if tc.how == "persist" {
					// Its persist (step 9) fails, once.
					failed := false
					j := &d.sessionMu.journal
					j.writeMu.Lock()
					j.write = func(path string, data []byte) error {
						var sf sessionFile
						if err := json.Unmarshal(data, &sf); err != nil {
							return err
						}
						if p := sf.Sessions[id].PendingPromotion; p != nil && p.Phase == "persisted" && !failed {
							failed, wt = true, p.WorktreePath
							if tc.locked {
								gitIn(t, repo, "worktree", "lock", wt)
							}
							return errors.New("the disk is full")
						}
						return fsutil.Write(path, data)
					}
					j.writeMu.Unlock()
				}
				_, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: id, Branch: "promoted", KeepMainChanges: true})
				promoted <- err
			case "restart":
				s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "operator", Project: repo})
				if err != nil {
					t.Fatal(err)
				}
				id = s.ID()
				gate := filepath.Join(t.TempDir(), "release")
				b := a
				b.Env = map[string]string{"MAKO_TEST_ACP_SERVER": "v2", "MAKO_TEST_ACP_NEW_TITLE": "restarting", "MAKO_TEST_ACP_NEW_REFUSE": gate}
				repointAgent(d, "operator", b)
				go func() {
					_, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: id, Branch: "promoted", KeepMainChanges: true})
					promoted <- err
				}()
				waitForWithin(t, 20*time.Second, "the promotion's restart", func() bool {
					current, _ := d.sessions.get(id)
					return current != nil && current != s && current.AutoTitle() == "restarting"
				})
				e, _ := d.savedEntry(id)
				wt = e.PendingPromotion.WorktreePath
				gitIn(t, repo, "worktree", "lock", wt)
				if err := os.WriteFile(gate, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-promoted; err == nil {
				t.Fatal("the promotion succeeded")
			}
			if wt == "" {
				wt = filepath.Join(repo+".worktrees", "promoted")
			}
			_, statErr := os.Stat(wt)
			if (statErr == nil) != tc.locked {
				t.Fatalf("its worktree left: %v, want %v", statErr == nil, tc.locked)
			}
			check := func(when string) {
				t.Helper()
				mem := d.saved[id].PendingPromotion
				disk, _ := restartACPTestDaemon(t, d).savedEntry(id)
				if (mem != nil) != tc.locked || (disk.PendingPromotion != nil) != tc.locked {
					t.Errorf("%s: its record in memory %+v, on disk %+v, want one: %v", when, mem, disk.PendingPromotion, tc.locked)
				}
			}
			check("as it fails")
			if _, err := d.renameSession(id, "renamed since"); err != nil {
				t.Fatal(err)
			}
			check("after a later save")
			if tc.locked {
				gitIn(t, repo, "worktree", "unlock", wt)
				next := restartACPTestDaemon(t, d)
				next.sweepPendingPromotions(t.Context())
				if e, _ := next.savedEntry(id); e.PendingPromotion != nil {
					t.Errorf("a boot after it is unlocked keeps its record: %+v", e.PendingPromotion)
				}
				if _, err := os.Stat(wt); err == nil {
					t.Error("a boot after it is unlocked leaves its worktree")
				}
			}
		})
	}
}

// A meta prompt of a run that ended acts for the session no longer as
// the session's end is told.
func TestAMetaPromptOfARunEndedIsRefusedAsItsEndIsTold(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	gate := filepath.Join(t.TempDir(), "exit")
	d, p := newACPTestDaemon(t, map[string]agentspec.Agent{
		"native": {Command: []string{"/bin/sh", "-c", "while [ ! -f '" + gate + "' ]; do sleep 0.05; done"}},
	})
	d.plugins = plugin.New(plugin.Config{})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "native", Project: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(); d.waitSessionCleanup(s) })
	h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: s.ID()}, p, "", nil, "")
	if err := h.actsFor(); err != nil {
		t.Fatal(err)
	}
	type verdict struct {
		acts, asks bool
	}
	told := make(chan verdict, 1)
	t.Cleanup(d.plugins.RegisterSessionLifecycleSink([]string{plugin.TopicSessionEnded}, func(plugin.SessionLifecycleEvent) {
		told <- verdict{h.actsFor() == nil, !d.catalogLimitAt(s.ID(), h.gen).cacheOnly}
	}))
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-told:
		if v.acts || v.asks {
			t.Errorf("as its end is told, a meta prompt of the run acts for it: %v, asks agents for catalogs: %v", v.acts, v.asks)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("its end was not told")
	}
}
