//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/app/daemon/migrate"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A start writes of its session only its own fields, and a start that
// fails gives back only them: what other writers wrote of the session as
// it ran (a promotion, a checkpoint, the user's draft), each as its writer
// left it, and what of it is a generation's (a shutdown's capture, a meta
// prompt, an agent's title) is that generation's alone.

// passGate is wrapGate of a sandbox that lets the start go on.
type passGate struct {
	wrapGate
}

func (g passGate) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	if g.at != nil {
		g.at()
	}
	return g.unconfinedSandbox.Command(spec, argv)
}

// A promotion of a session a restore is starting waits for the start, and
// moves the session as the start leaves it: one that fails gives back
// only what it saved, and the worktree the promotion made is the session's.
func TestAPromotionAsARestoreStartsMovesTheSessionItLeaves(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	repo, _ := initDaemonGitRepo(t, "")
	a, env, ready := gatedACP(t.TempDir())
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": a})
	id := newSessionID()
	d.sessionMu.Lock()
	d.journalSessionLocked(id, savedSession{Info: &protocol.SessionInfo{Id: id, Project: repo, Agent: "gated", State: protocol.StateStopped}, Request: &protocol.OpenSession{Agent: "gated", Project: repo, Env: env}, WasRunning: true})
	d.sessionMu.Unlock()
	reconfigure(d, func(c *config.Config) {
		c.Restore = config.Restore{Enabled: true, Rules: []config.RestoreRule{{Program: os.Args[0]}}}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restoring := make(chan struct{})
	go func() { defer close(restoring); d.autoRestoreSessions(ctx) }()
	waitForWithin(t, 20*time.Second, "the restore's agent to initialize", func() bool { _, err := os.Stat(ready); return err == nil })
	type result struct {
		res *protocol.PromoteToWorktreeResult
		err error
	}
	promoted := make(chan result, 1)
	go func() {
		res, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: id, Branch: "moved", KeepMainChanges: true})
		promoted <- result{res, err}
	}()
	waitForWithin(t, 10*time.Second, "the promotion to wait for the start, or end", func() bool {
		return len(promoted) > 0 || blockedIn("promoteSessionToWorktree", "lockAfterStart")
	})
	cancel() // the start fails
	<-restoring
	r := <-promoted
	if r.err != nil {
		t.Fatal(r.err)
	}
	moved := r.res.GetSession().GetWorktree().GetPath()
	if moved == "" {
		t.Fatal("promoted to no worktree")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.Info.GetWorktree().GetPath() != moved || e.Info.GetProject() != moved {
		t.Fatalf("saved in %q (worktree %q), want the worktree it was promoted to, %q", e.Info.GetProject(), e.Info.GetWorktree().GetPath(), moved)
	}
}

// An agent home's migration, as a start of one of its sessions is under
// way, is refused, as for a session running: the start resumes the
// conversation from where it read it. Once the start is over, it moves the
// transcript, and the session saved is where it is.
func TestAnAgentsHomeIsNotMigratedUnderAStart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"claude": {Command: []string{bin}, Sandbox: agentspec.SandboxWorkspace}})
	const conv = "11111111-2222-4333-8444-555555555555"
	path := filepath.Join(home, ".claude", "projects", "-w-test", conv+".jsonl")
	line, err := json.Marshal(map[string]string{"type": "user", "sessionId": conv, "cwd": project})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	id := newSessionID()
	d.sessionMu.Lock()
	d.journalSessionLocked(id, savedSession{Info: &protocol.SessionInfo{Id: id, Project: project, Agent: "claude", ConversationId: conv, State: protocol.StateStopped}, Request: &protocol.OpenSession{Agent: "claude", Project: project}, TranscriptPath: path, Sandbox: agentspec.SandboxWorkspace})
	d.sessionMu.Unlock()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	migrateHome := func() (*protocol.AgentHomeMigrated, error) {
		return migrate.Run(homeMigrateHost{d}, migrate.Options{Agent: "claude", Isolate: true, MoveSessions: true})
	}
	var during error
	d.confinement = wrapGate{at: func() { _, during = migrateHome() }}
	if _, err := d.resumeSession(t.Context(), id); err == nil {
		t.Fatal("the resume was not refused")
	}
	if during == nil {
		t.Error("the agent's home was migrated as a start of its session was under way")
	}
	saved := func() string {
		if err := d.flushSessions(); err != nil {
			t.Fatal(err)
		}
		e, _ := restartACPTestDaemon(t, d).savedEntry(id)
		if _, err := os.Stat(e.TranscriptPath); err != nil {
			t.Fatalf("the session is saved with a transcript not there: %v", err)
		}
		return e.TranscriptPath
	}
	saved()
	if res, err := migrateHome(); err != nil || res.GetMovedSessions() != 1 {
		t.Fatalf("migrated %v, %v; want the session's transcript moved", res, err)
	}
	if got := saved(); got == path {
		t.Fatalf("saved at %q still, migrated", got)
	}
}

// A checkpoint of a turn of the session's earlier run, saved as a resume
// of it is under way, outlives the resume refused.
func TestALateCheckpointOutlivesARefusedResume(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	a.Sandbox = agentspec.SandboxWorkspace
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": a})
	id := savedStopped(d, project, "boxed", false)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	rec := d.turns.record(id, gitops.CheckpointEntry{Commit: "last-completed-turn"}, true)
	d.confinement = wrapGate{at: func() { d.persistTurnCheckpoint(id, rec) }}
	if _, err := d.resumeSession(t.Context(), id); err == nil {
		t.Fatal("the resume was not refused")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.TurnCheckpoint == nil || e.TurnCheckpoint.Commit != rec.commit {
		t.Fatalf("saved the checkpoint %+v, want the last turn's, %q", e.TurnCheckpoint, rec.commit)
	}
}

// A failed branch keeps the draft a front-end wrote of its session as it
// started, though edited back to the draft the branch seeded it with.
func TestADraftEditedBackToItsSeedOutlivesAFailedBranch(t *testing.T) {
	for _, last := range []string{"changed prompt", "boxed prompt"} {
		t.Run(last, func(t *testing.T) {
			d, branch := boxedBranchSource(t)
			a, _, _ := gatedACP(t.TempDir())
			repointAgent(d, "target", a)
			branch.TargetAgent = "target"
			var h *sessionHost
			d.confinement = wrapGate{at: func() {
				for _, s := range d.sessions.all() {
					if s.ID() == branch.GetSourceSessionId() {
						continue
					}
					held, let, err := d.host(t.Context(), s)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(let)
					h = held
					for _, text := range []string{"intermediate prompt", last} {
						if res, err := h.setDraft(&protocol.HostOrigin{ClientId: "editor"}, text); err != nil || res.GetSeq() == 0 {
							t.Fatalf("the edit %q: %v, %v", text, res, err)
						}
					}
				}
			}}
			if _, err := d.branchSessionFromTurn(t.Context(), branch); err == nil {
				t.Fatal("the branch was not refused")
			}
			if h == nil {
				t.Fatal("no branch was hosted")
			}
			h.mu.Lock()
			shown := h.state.GetDraft().GetText()
			h.mu.Unlock()
			d.hosts.mu.Lock()
			kept := d.hosts.drafts[h.id].GetText()
			d.hosts.mu.Unlock()
			if shown != last || kept != last {
				t.Fatalf("the draft shown %q, kept %q; want the last edit, %q", shown, kept, last)
			}
		})
	}
}

// A shutdown's capture of a session a resume is starting is of the start's
// run: saved to restore once the start commits, and, applied after the
// start failed, of no run of the session's, not saved.
func TestAShutdownsCaptureOfAStartIsOfItsRun(t *testing.T) {
	for _, commits := range []bool{true, false} {
		t.Run(map[bool]string{true: "commits", false: "fails"}[commits], func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			a, _, _ := gatedACP(t.TempDir())
			a.Sandbox = agentspec.SandboxWorkspace
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": a})
			id := savedStopped(d, project, "boxed", false)
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
			reconfigure(d, func(c *config.Config) {
				c.Restore = config.Restore{Enabled: true, Rules: []config.RestoreRule{{Program: os.Args[0]}}}
			})
			cfg := d.followed().restore
			var caps []shutdownCapture
			collect := func() { caps = d.collectShutdownCapture(cfg) }
			if commits {
				d.confinement = passGate{wrapGate{at: collect}}
			} else {
				d.confinement = wrapGate{at: collect}
			}
			s, err := d.resumeSession(t.Context(), id)
			if commits != (err == nil) {
				t.Fatalf("the resume: %v", err)
			}
			if len(caps) == 0 {
				t.Fatal("the shutdown found no session running")
			}
			if s != nil {
				defer func() { _ = s.Close(); d.waitSessionCleanup(s) }()
			}
			d.applyShutdownCapture(cfg, caps)
			if err := d.flushSessions(); err != nil {
				t.Fatal(err)
			}
			if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.WasRunning != commits {
				t.Fatalf("saved %s, to restore %v; want %v", e.Info.GetState(), e.WasRunning, commits)
			}
		})
	}
}

// A switch's source, found running by a shutdown before the switch stopped
// it, is in no image of the switch saved to restore, the capture saved as
// the switch's target starts, or as the switch ends.
func TestNoImageOfASwitchAShutdownCapturesRestoresItsSource(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	target := a
	target.Sandbox = agentspec.SandboxWorkspace
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": a, "target": target})
	d.coreBinary = testCoreBinary(t)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "source", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+s.ID())) })
	reconfigure(d, func(c *config.Config) {
		c.Restore = config.Restore{Enabled: true, Rules: []config.RestoreRule{{Program: os.Args[0]}}}
	})
	cfg := d.followed().restore
	found := d.collectShutdownCapture(cfg)
	if len(found) != 1 {
		t.Fatalf("the shutdown found %d sessions running", len(found))
	}
	d.confinement = wrapGate{at: func() {
		d.applyShutdownCapture(cfg, found)
		d.captureSessionsForShutdown()
	}}
	var images [][]byte
	j := &d.sessionMu.journal
	j.writeMu.Lock()
	j.write = func(path string, data []byte) error {
		images = append(images, data)
		return fsutil.Write(path, data)
	}
	j.writeMu.Unlock()
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "target"}); err == nil {
		t.Fatal("the switch succeeded")
	}
	d.applyShutdownCapture(cfg, found)
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	j.writeMu.Lock()
	written := images
	j.write = nil
	j.writeMu.Unlock()
	if len(written) < 3 {
		t.Fatalf("the switch wrote %d images", len(written))
	}
	for i, data := range written {
		var f sessionFile
		if err := json.Unmarshal(data, &f); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := fsutil.Write(filepath.Join(dir, "sessions.json"), data); err != nil {
			t.Fatal(err)
		}
		n := New(d.config(), d.log)
		n.ctx, n.dir = t.Context(), dir
		if err := n.loadSessions(dir); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := n.reattachCores(t.Context(), t.TempDir()); err != nil {
			t.Fatal(err)
		}
		n.autoRestoreSessions(t.Context())
		if l, ok := n.sessions.get(s.ID()); ok {
			_ = l.Close()
			n.waitSessionCleanup(l)
			e := f.Sessions[s.ID()]
			t.Errorf("a boot from image %d of %d (%s %q %s, to restore %v) started %s", i+1, len(written), e.Info.GetAgent(), e.Intent, e.Info.GetState(), e.WasRunning, l.Agent())
		}
		n.acpCatalog.closeAndWait()
	}
}

// A meta prompt of a session's replacement, the replacement undone, is of
// no run of the session's: it asks no agent for a catalog, and starts no
// agent, though the session it was of, its source, is saved unsandboxed.
func TestAMetaPromptOfAnUndoneReplacementFailsClosed(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\ntouch '"+ran+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, _, _ := gatedACP(t.TempDir())
	target := a
	target.Sandbox = agentspec.SandboxWorkspace
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"source": a, "target": target,
		"agy": {Command: []string{filepath.Join(bin, "agy")}, Env: map[string]string{"HOME": t.TempDir()}},
	})
	id := savedStopped(d, project, "source", false)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	var h *daemonMetaPromptHost
	d.confinement = wrapGate{at: func() {
		h = d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: id}, project, "", nil, "")
	}}
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: id, Agent: "target"}); err == nil {
		t.Fatal("the switch succeeded")
	}
	if h == nil {
		t.Fatal("no meta prompt ran as the replacement started")
	}
	if _, err := h.Agents(t.Context(), "agy", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the undone replacement's meta prompt ran an agent for its catalog")
	}
	if res, err := h.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "source", Prompt: "hi"}); err == nil {
		t.Errorf("the undone replacement's meta prompt started %v", res)
	}
}

// A resume that starts saves the session's names as they are as it
// commits: a name cleared, a newer title, as it started, though it read
// others, and a title its agent gave it as it started.
func TestAResumeSavesTheNamesAsTheyAreAsItCommits(t *testing.T) {
	for _, agentTitle := range []string{"", "the agent's title"} {
		t.Run(agentTitle, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			a, _, _ := gatedACP(t.TempDir())
			a.Sandbox = agentspec.SandboxWorkspace
			if agentTitle != "" {
				a.Env = map[string]string{"MAKO_TEST_ACP_SERVER": "v2", "MAKO_TEST_ACP_NEW_TITLE": agentTitle}
			}
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": a})
			id := savedStopped(d, project, "boxed", false)
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
			d.setSessionAutoTitle(id, "previous auto")
			// Renamed as it begins, after it read the session.
			d.confinement = passGate{wrapGate{pre: func() {
				if _, err := d.renameSession(id, ""); err != nil {
					t.Error(err)
				}
				d.setSessionAutoTitle(id, "latest auto")
			}}}
			s, err := d.resumeSession(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(); d.waitSessionCleanup(s) }()
			want := "latest auto"
			if agentTitle != "" {
				want = agentTitle
			}
			if got := s.Info(); got.GetName() != "" || got.GetAutoTitle() != want {
				t.Errorf("named %q, titled %q; want no name, %q", got.GetName(), got.GetAutoTitle(), want)
			}
			if err := d.flushSessions(); err != nil {
				t.Fatal(err)
			}
			if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.Info.GetName() != "" || e.Info.GetAutoTitle() != want {
				t.Errorf("saved %q, titled %q; want no name, %q", e.Info.GetName(), e.Info.GetAutoTitle(), want)
			}
		})
	}
}

// A switch's target that fails, its agent having titled the session as it
// started, leaves the source titled as it was.
func TestAFailedSwitchsTargetDoesNotTitleTheSource(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	target := a
	refuse := filepath.Join(t.TempDir(), "refuse")
	target.Env = map[string]string{"MAKO_TEST_ACP_SERVER": "v2", "MAKO_TEST_ACP_NEW_TITLE": "the target's title", "MAKO_TEST_ACP_NEW_REFUSE": refuse}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": a, "target": target})
	id := savedStopped(d, project, "source", false)
	d.setSessionAutoTitle(id, "the source's title")
	switched := make(chan error, 1)
	go func() {
		_, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: id, Agent: "target"})
		switched <- err
	}()
	waitForWithin(t, 20*time.Second, "the target's agent to title the session", func() bool {
		s, ok := d.sessions.get(id)
		return ok && s.AutoTitle() == "the target's title"
	})
	if err := os.WriteFile(refuse, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-switched; err == nil {
		t.Fatal("the switch succeeded")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.Info.GetAgent() != "source" || e.Info.GetAutoTitle() != "the source's title" {
		t.Fatalf("saved of %s, titled %q; want the source's, %q", e.Info.GetAgent(), e.Info.GetAutoTitle(), "the source's title")
	}
}
