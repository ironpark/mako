package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
)

func initTestGitRepo(t *testing.T) (repo string, runGit func(dir string, args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo = t.TempDir()
	runGit = func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repo, "init", "-q", "-b", "main")
	runGit(repo, "config", "user.name", "Tester")
	runGit(repo, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "README.md")
	runGit(repo, "commit", "-q", "-m", "initial commit")
	return repo, runGit
}

func TestDaemonGitHostAllowed(t *testing.T) {
	d := meshDaemon(t, "a")
	gh := d.pluginGitHost()

	dirProj := t.TempDir()
	dirSub := filepath.Join(dirProj, "nested")
	if err := os.MkdirAll(dirSub, 0o755); err != nil {
		t.Fatal(err)
	}
	dirSess := t.TempDir()
	dirSaved := t.TempDir()
	dirWT := t.TempDir()
	dirWTRepo := t.TempDir()
	dirOther := t.TempDir()
	remoteNode := "remote-node-1"

	delta := &protocol.WorkspaceState{
		Projects: map[string]*protocol.ProjectEntry{
			"p1": {
				CreatedAt: mark(),
				Name:      &protocol.StringReg{Value: "Proj"},
				Roots: map[string]*protocol.ProjectRootEntry{
					"r1": {
						CreatedAt: mark(),
						Locations: map[string]*protocol.ElementMeta{
							workspace.LocationKey(d.config().NodeID, dirProj): {AddedAt: mark()},
							workspace.LocationKey(remoteNode, "/srv/app"):     {AddedAt: mark()},
						},
					},
				},
			},
		},
	}
	if changed, err := d.workspace.edit(delta); err != nil || !changed {
		t.Fatal("workspace edit had no effect")
	}
	d.syncWorkspaceProjects()

	s, err := session.Start(session.Spec{
		ID: "live-sess", NodeID: d.config().NodeID, Agent: "claude", Project: dirSess,
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	d.sessions.add(s)

	seedTestRecord(t, d, sessionstore.Record{
		ID:  "saved-wt",
		Def: sessionstore.Definition{NodeID: d.config().NodeID},
		Place: sessionstore.Place{
			Project: dirSaved,
			Worktree: &protocol.Worktree{
				Repo:   dirWTRepo,
				Path:   dirWT,
				Branch: "feat/x",
				Base:   "main",
			},
		},
	})

	allowedCases := []plugin.GitTarget{
		{Node: "", Path: dirProj},
		{Node: protocol.LocalScopeNode, Path: dirSub},
		{Node: d.config().NodeID, Path: dirSess},
		{Node: "", Path: dirSaved},
		{Node: "local", Path: dirWT},
		{Node: "", Path: dirWTRepo},
		{Node: remoteNode, Path: "/srv/app"},
		{Node: remoteNode, Path: "/srv/app/pkg"},
	}
	for _, tc := range allowedCases {
		if !gh.Allowed(tc) {
			t.Errorf("Allowed(%+v) = false, want true", tc)
		}
	}

	// A link inside the project to a folder outside it is not within it,
	// and a path that does not exist yet is judged by the folders it is in.
	linkOut := filepath.Join(dirProj, "link-out")
	if err := os.Symlink(dirOther, linkOut); err != nil {
		t.Fatal(err)
	}
	linkIn := filepath.Join(dirProj, "link-in")
	if err := os.Symlink(dirSub, linkIn); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []plugin.GitTarget{
		{Node: "", Path: linkIn},
		{Node: "", Path: filepath.Join(dirSub, "not-yet")},
	} {
		if !gh.Allowed(tc) {
			t.Errorf("Allowed(%+v) = false, want true", tc)
		}
	}

	deniedCases := []plugin.GitTarget{
		{Node: "", Path: linkOut},
		{Node: "", Path: filepath.Join(linkOut, "not-yet")},
		{Node: "", Path: dirOther},
		{Node: "local", Path: "relative/path"},
		{Node: "", Path: filepath.Join(dirProj, "..", filepath.Base(dirOther))},
		{Node: "", Path: dirProj + "/../escape"},
		{Node: remoteNode, Path: "/srv/other"},
		{Node: remoteNode, Path: "/srv/app/../other"},
		{Node: "unknown-node", Path: dirProj},
	}
	for _, tc := range deniedCases {
		if gh.Allowed(tc) {
			t.Errorf("Allowed(%+v) = true, want false", tc)
		}
	}
}

func TestDaemonGitHostLocalStatusLogShowRunAndWorktree(t *testing.T) {
	d := meshDaemon(t, "a")
	c := dialDaemon(t, d)
	gh := d.pluginGitHost()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo, runGit := initTestGitRepo(t)
	wtPath := filepath.Join(t.TempDir(), "wt-feat")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/wt", wtPath, "main")

	wtMeta := &protocol.Worktree{
		Repo:   repo,
		Path:   wtPath,
		Branch: "feat/wt",
		Base:   "main",
		Start:  "main",
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "wt-sess",
		Def:   sessionstore.Definition{NodeID: d.config().NodeID},
		Place: sessionstore.Place{Project: wtPath, Worktree: wtMeta},
	})

	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Main repo status has no session worktree.
	mainCh, err := gh.Status(ctx, plugin.GitTarget{Node: "local", Path: repo}, "")
	if err != nil {
		t.Fatal(err)
	}
	if mainCh.GetNotRepo() || mainCh.GetBranch() != "main" || mainCh.GetWorktree() != nil {
		t.Fatalf("main status = %+v", mainCh)
	}
	if len(mainCh.GetFiles()) != 1 || mainCh.GetFiles()[0].GetPath() != "notes.txt" {
		t.Fatalf("main files = %+v", mainCh.GetFiles())
	}

	// Worktree status populates GitChanges.Worktree (field 12) daemon-side.
	wtCh, err := gh.Status(ctx, plugin.GitTarget{Node: "", Path: wtPath}, "")
	if err != nil {
		t.Fatal(err)
	}
	if wtCh.GetWorktree() == nil || wtCh.GetWorktree().GetBranch() != "feat/wt" || wtCh.GetWorktree().GetBase() != "main" {
		t.Fatalf("worktree status missing Worktree: %+v", wtCh)
	}

	// Stream handler handleGitStatus shares the same code path and populates Worktree too.
	rpcCh, err := c.GitStatus(ctx, &protocol.GitStatus{Path: wtPath})
	if err != nil {
		t.Fatal(err)
	}
	if rpcCh.GetWorktree() == nil || rpcCh.GetWorktree().GetBranch() != "feat/wt" {
		t.Fatalf("handleGitStatus missing Worktree: %+v", rpcCh)
	}

	// Log + known fingerprint + Show.
	hist, err := gh.Log(ctx, plugin.GitTarget{Path: repo}, 20, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist.GetCommits()) != 1 || hist.GetCommits()[0].GetSubject() != "initial commit" || hist.GetFingerprint() == "" {
		t.Fatalf("log = %+v", hist)
	}
	histAgain, err := gh.Log(ctx, plugin.GitTarget{Path: repo}, 20, hist.GetFingerprint())
	if err != nil {
		t.Fatal(err)
	}
	if !histAgain.GetUnchanged() {
		t.Fatalf("expected unchanged history, got %+v", histAgain)
	}
	info, err := gh.Show(ctx, plugin.GitTarget{Path: repo}, hist.GetCommits()[0].GetHash())
	if err != nil {
		t.Fatal(err)
	}
	if info.GetCommit().GetSubject() != "initial commit" || len(info.GetFiles()) != 1 {
		t.Fatalf("show = %+v", info)
	}

	// Run: commit notes.txt.
	if _, err := gh.Run(ctx, plugin.GitTarget{Path: repo}, &protocol.GitRun{
		Op:      protocol.GitOpCommit,
		Message: "add notes",
		Paths:   []string{"notes.txt"},
	}, false); err != nil {
		t.Fatalf("commit run: %v", err)
	}
	afterCommit, err := gh.Status(ctx, plugin.GitTarget{Path: repo}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterCommit.GetFiles()) != 0 {
		t.Fatalf("expected clean tree after commit, got %+v", afterCommit.GetFiles())
	}

	// Run MUST NOT trust a caller-supplied Worktree when worktree == false.
	if _, err := gh.Run(ctx, plugin.GitTarget{Path: wtPath}, &protocol.GitRun{
		Op:       protocol.GitOpRemoveWT,
		Worktree: wtMeta,
	}, false); err == nil {
		t.Fatal("Run accepted caller-supplied Worktree with worktree=false")
	}

	// Run with worktree == true on a non-worktree path must fail.
	if _, err := gh.Run(ctx, plugin.GitTarget{Path: repo}, &protocol.GitRun{
		Op: protocol.GitOpRemoveWT,
	}, true); err == nil {
		t.Fatal("Run with worktree=true succeeded on main repo without session worktree")
	}

	// Run with worktree == true on wtPath looks up wtMeta daemon-side and removes the worktree.
	if _, err := gh.Run(ctx, plugin.GitTarget{Path: wtPath}, &protocol.GitRun{
		Op: protocol.GitOpRemoveWT,
	}, true); err != nil {
		t.Fatalf("remove_worktree via daemon lookup failed: %v", err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("worktree directory still exists after remove_worktree: err=%v", err)
	}
}

func TestDaemonGitHostRemoteForwardingAndWatch(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo, runGit := initTestGitRepo(t)
	wtPath := filepath.Join(t.TempDir(), "remote-wt")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/remote", wtPath, "main")

	seedTestRecord(t, p.server, sessionstore.Record{
		ID:  "srv-wt",
		Def: sessionstore.Definition{NodeID: p.server.config().NodeID},
		Place: sessionstore.Place{
			Project: wtPath,
			Worktree: &protocol.Worktree{
				Repo:   repo,
				Path:   wtPath,
				Branch: "feat/remote",
				Base:   "main",
			},
		},
	})

	remoteID := p.server.config().NodeID
	gh := p.phone.pluginGitHost()

	// Remote Status includes server-attached Worktree.
	ch, err := gh.Status(ctx, plugin.GitTarget{Node: remoteID, Path: wtPath}, "")
	if err != nil {
		t.Fatal(err)
	}
	if ch.GetBranch() != "feat/remote" || ch.GetWorktree() == nil || ch.GetWorktree().GetBranch() != "feat/remote" {
		t.Fatalf("remote status = %+v", ch)
	}

	// Remote Log & Show.
	hist, err := gh.Log(ctx, plugin.GitTarget{Node: remoteID, Path: repo}, 10, "")
	if err != nil || len(hist.GetCommits()) != 1 {
		t.Fatalf("remote log = %+v, err = %v", hist, err)
	}
	info, err := gh.Show(ctx, plugin.GitTarget{Node: remoteID, Path: repo}, hist.GetCommits()[0].GetHash())
	if err != nil || info.GetCommit().GetSubject() != "initial commit" {
		t.Fatalf("remote show = %+v, err = %v", info, err)
	}

	// Remote Watch relays WatchFiles notifications from server to phone.
	watchCtx, watchCancel := context.WithCancel(ctx)
	changed := make(chan struct{}, 8)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- gh.Watch(watchCtx, plugin.GitTarget{Node: remoteID, Path: repo}, func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
	}()
	time.Sleep(250 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(repo, "remote-edit.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(10 * time.Second):
		t.Fatal("remote Watch did not notify on worktree change")
	}
	watchCancel()
	if err := <-watchDone; err != nil {
		t.Fatalf("remote Watch returned error: %v", err)
	}
}

// A plugin allowed only at a subfolder of a peer's repository sees none of
// the repository's worktrees outside it, on a read against a base too, where
// scopedReadPrefix cannot see into the peer.
func TestDaemonGitHostPeerStatusHidesWorktreesOutsideScope(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo, runGit := initTestGitRepo(t)
	// A peer answers with its paths resolved, which are compared as text.
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("f\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-qm", "sub")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/sib", filepath.Join(t.TempDir(), "sibling"), "main")
	gh := p.phone.pluginGitHost()
	remoteID := p.server.config().NodeID
	allow := func(id, dir string) {
		t.Helper()
		changed, err := p.phone.workspace.edit(&protocol.WorkspaceState{Projects: map[string]*protocol.ProjectEntry{
			id: {CreatedAt: mark(), Name: &protocol.StringReg{Value: id}, Roots: map[string]*protocol.ProjectRootEntry{
				"r": {CreatedAt: mark(), Locations: map[string]*protocol.ElementMeta{workspace.LocationKey(remoteID, dir): {AddedAt: mark()}}},
			}},
		}})
		if err != nil || !changed {
			t.Fatal("workspace edit had no effect", err)
		}
		p.phone.syncWorkspaceProjects()
	}
	allow("sub", sub)
	if !gh.Allowed(plugin.GitTarget{Node: remoteID, Path: sub}) || gh.Allowed(plugin.GitTarget{Node: remoteID, Path: repo}) {
		t.Fatal("want the phone allowed at the peer's subfolder alone")
	}
	for _, base := range []string{"", "main"} {
		ch, err := gh.Status(ctx, plugin.GitTarget{Node: remoteID, Path: sub}, base)
		if err != nil {
			t.Fatalf("peer Status(sub, base=%q): %v", base, err)
		}
		if len(ch.GetWorktrees()) != 0 {
			t.Fatalf("peer Status(sub, base=%q) leaked worktrees outside the subfolder: %+v", base, ch.GetWorktrees())
		}
	}
	// Allowed at the repository, the plugin sees them all.
	allow("repo", repo)
	for _, base := range []string{"", "main"} {
		ch, err := gh.Status(ctx, plugin.GitTarget{Node: remoteID, Path: repo}, base)
		if err != nil || len(ch.GetWorktrees()) != 2 {
			t.Fatalf("peer Status(repo, base=%q) = %d worktrees, %v; want 2", base, len(ch.GetWorktrees()), err)
		}
	}
}

type failingTreeFileWatcher struct{}

func (f failingTreeFileWatcher) NewPathWatcher(logf func(string, ...any)) PathWatcher {
	return noopPathWatcher{}
}

func (f failingTreeFileWatcher) NewTreeWatcher(settle time.Duration) TreeWatcher {
	return failingTreeWatcher{}
}

type noopPathWatcher struct{}

func (noopPathWatcher) Set([]string) {}
func (noopPathWatcher) Run(ctx context.Context, _ chan<- []string) {
	<-ctx.Done()
}

type failingTreeWatcher struct{}

func (failingTreeWatcher) Set([]string) {}
func (failingTreeWatcher) Run(context.Context, chan<- []string) error {
	return errors.New("tree watch unsupported")
}

func (failingTreeWatcher) Close() error { return nil }

func TestDaemonGitHostWatchLocalFSFallbackAndSessionStamp(t *testing.T) {
	// 1. Live FS + index watch.
	t.Run("fs_and_index", func(t *testing.T) {
		d := meshDaemon(t, "watch-local")
		repo, runGit := initTestGitRepo(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		changed := make(chan struct{}, 8)
		wctx, wcancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- d.pluginGitHost().Watch(wctx, plugin.GitTarget{Node: "local", Path: repo}, func() {
				select {
				case changed <- struct{}{}:
				default:
				}
			})
		}()
		time.Sleep(250 * time.Millisecond)

		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		select {
		case <-changed:
		case <-time.After(10 * time.Second):
			t.Fatal("Watch did not fire on worktree file write")
		}

		// Drain any coalesced notifications, then stage & commit to exercise git ref/index watch.
		time.Sleep(350 * time.Millisecond)
		for len(changed) > 0 {
			<-changed
		}
		runGit(repo, "add", "a.txt")
		runGit(repo, "commit", "-q", "-m", "add a")
		select {
		case <-changed:
		case <-time.After(10 * time.Second):
			t.Fatal("Watch did not fire on git commit")
		}
		wcancel()
		if err := <-done; err != nil {
			t.Fatalf("Watch returned %v", err)
		}
	})

	// 2. Fallback stamp poll when TreeWatcher fails.
	t.Run("fallback_stamp_poll", func(t *testing.T) {
		prev := gitWatchFallbackInterval
		gitWatchFallbackInterval = 100 * time.Millisecond
		t.Cleanup(func() { gitWatchFallbackInterval = prev })

		d := meshDaemon(t, "watch-fallback")
		d.fileWatcher = failingTreeFileWatcher{}
		repo, runGit := initTestGitRepo(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		changed := make(chan struct{}, 8)
		wctx, wcancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- d.pluginGitHost().Watch(wctx, plugin.GitTarget{Path: repo}, func() {
				select {
				case changed <- struct{}{}:
				default:
				}
			})
		}()
		time.Sleep(150 * time.Millisecond)

		if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(repo, "add", "b.txt")
		runGit(repo, "commit", "-q", "-m", "fallback commit")

		select {
		case <-changed:
		case <-time.After(5 * time.Second):
			t.Fatal("fallback stamp poll did not fire after commit")
		}
		wcancel()
		if err := <-done; err != nil {
			t.Fatalf("Watch returned %v", err)
		}
	})

	// 3. Session GitStamp update notification (reproducing repoStamp).
	t.Run("session_git_stamp", func(t *testing.T) {
		prev := gitWatchFallbackInterval
		gitWatchFallbackInterval = time.Hour // isolate session stamp trigger
		t.Cleanup(func() { gitWatchFallbackInterval = prev })

		d := meshDaemon(t, "watch-stamp")
		d.fileWatcher = failingTreeFileWatcher{}
		repo, runGit := initTestGitRepo(t)
		wtPath := filepath.Join(t.TempDir(), "stamp-wt")
		runGit(repo, "worktree", "add", "-q", "-b", "feat/stamp", wtPath, "main")

		seedTestRecord(t, d, sessionstore.Record{
			ID:    "s-wt",
			Def:   sessionstore.Definition{NodeID: d.config().NodeID},
			Place: sessionstore.Place{Project: wtPath},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		changed := make(chan struct{}, 8)
		wctx, wcancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- d.pluginGitHost().Watch(wctx, plugin.GitTarget{Path: repo}, func() {
				select {
				case changed <- struct{}{}:
				default:
				}
			})
		}()
		time.Sleep(150 * time.Millisecond)

		// Commit inside the linked worktree, invalidate cached heads, and fire session change.
		if err := os.WriteFile(filepath.Join(wtPath, "wt.txt"), []byte("wt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(wtPath, "add", "wt.txt")
		runGit(wtPath, "commit", "-q", "-m", "wt commit")
		d.heads.mu.Lock()
		d.heads.known = nil
		d.heads.mu.Unlock()
		d.changes.fire(false, true)

		select {
		case <-changed:
		case <-time.After(5 * time.Second):
			t.Fatal("Watch did not fire on linked worktree session GitStamp change")
		}
		wcancel()
		if err := <-done; err != nil {
			t.Fatalf("Watch returned %v", err)
		}
	})
}

func TestBundledMakoGitWatchOverDaemon(t *testing.T) {
	d := meshDaemon(t, "a")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	waitFor(t, "mako-git bundled plugin ready", func() bool {
		return d.plugins != nil && findPlugin(d.plugins.List(), "mako-git") != nil
	})

	repo, _ := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)

	stream, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.Send(protocol.TypeWatchBlock, "1", &protocol.WatchBlock{
		Block:      "plugin:mako-git/panel",
		Scope:      scope,
		Standalone: true,
	}); err != nil {
		t.Fatal(err)
	}

	var tree *protocol.UiNode
	deadline := time.After(15 * time.Second)
	for {
		type recvRes struct {
			env *protocol.Envelope
			err error
		}
		ch := make(chan recvRes, 1)
		go func() {
			env, err := stream.Recv()
			ch <- recvRes{env, err}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("recv: %v", res.err)
			}
			u, err := protocol.Body[*protocol.BlockUpdate](res.env)
			if err != nil {
				t.Fatalf("body: %v", err)
			}
			if u.GetError() != "" {
				t.Fatalf("mako-git block error: %s", u.GetError())
			}
			if u.GetTree() != nil {
				tree = u.GetTree()
			} else if len(u.GetOps()) > 0 && tree != nil {
				next, err := protocol.ApplyUi(tree, u.GetOps())
				if err != nil {
					t.Fatal(err)
				}
				tree = next
			}
			if tree != nil && strings.Contains(treeText(tree), "dirty.txt") {
				return
			}
		case <-deadline:
			t.Fatalf("mako-git never rendered dirty.txt; last tree=%q", treeText(tree))
		}
	}
}

func TestDaemonForgeHostHelpers(t *testing.T) {
	if got := forgeRunsState(nil); got != "" {
		t.Fatalf("forgeRunsState(nil) = %q", got)
	}
	if got := forgeRunsState([]*protocol.ForgeItem{{State: "completed", Checks: "success"}}); got != "success" {
		t.Fatalf("forgeRunsState(success) = %q", got)
	}
	if got := forgeRunsState([]*protocol.ForgeItem{
		{State: "completed", Checks: "success"},
		{State: "completed", Checks: "failure"},
	}); got != "failure" {
		t.Fatalf("forgeRunsState(failure) = %q", got)
	}
	if got := forgeRunsState([]*protocol.ForgeItem{
		{State: "completed", Checks: "failure"},
		{State: "in_progress", Checks: "pending"},
	}); got != "pending" {
		t.Fatalf("forgeRunsState(pending) = %q", got)
	}

	// Non-forge local repository returns a clean error rather than panicking.
	d := meshDaemon(t, "forge-local")
	repo, _ := initTestGitRepo(t)
	if _, err := d.pluginForgeHost().BranchStatus(context.Background(), plugin.GitTarget{Path: repo}, "main"); err == nil {
		t.Fatal("expected error for local repo without forge remote")
	}
	if _, err := d.pluginForgeHost().PullRequestDetail(context.Background(), plugin.GitTarget{Path: repo}, 1); err == nil {
		t.Fatal("expected PullRequestDetail error for local repo without forge remote")
	}
	if _, err := d.pluginForgeHost().FailedLogs(context.Background(), plugin.GitTarget{Path: repo}, 1, 100); err == nil {
		t.Fatal("expected FailedLogs error for local repo without forge remote")
	}

	// A legacy peer that ignores all_prs returns an ordinary list with
	// BranchMatched == false; BranchStatus exposes only the single primary entry.
	legacyPRs := &protocol.ForgeItems{
		Forge: "github",
		Items: []*protocol.ForgeItem{
			{Number: 10, Title: "Primary", State: "OPEN", Head: "feat/x", Base: "main"},
			{Number: 11, Title: "Stranger fork", State: "OPEN", Head: "feat/x", Base: "main", Fork: true, HeadOwner: "stranger"},
			{Number: 12, Title: "Another", State: "CLOSED", Head: "feat/x", Base: "release"},
		},
		BranchMatched: false,
	}
	legacyOut := buildForgeBranch(legacyPRs, &protocol.ForgeItems{Forge: "github"}, false, "/remote/repo")
	if !legacyOut.HasPR || legacyOut.PRNumber != 10 || len(legacyOut.PRs) != 1 || legacyOut.PRs[0].Number != 10 {
		t.Fatalf("legacy peer buildForgeBranch = %+v, want single PR #10", legacyOut)
	}

	// A peer that sets BranchMatched == true preserves all verified branch PRs.
	modernPRs := &protocol.ForgeItems{
		Forge:         "github",
		Items:         legacyPRs.Items,
		BranchMatched: true,
	}
	modernOut := buildForgeBranch(modernPRs, &protocol.ForgeItems{Forge: "github"}, false, "/remote/repo")
	if len(modernOut.PRs) != 3 || modernOut.PRs[0].Number != 10 || modernOut.PRs[1].Number != 11 || modernOut.PRs[2].Number != 12 {
		t.Fatalf("modern peer buildForgeBranch = %+v, want all 3 PRs", modernOut)
	}
}

func TestDaemonGitHostSubfolderPaths(t *testing.T) {
	for _, scope := range []string{"repo", "sub"} {
		t.Run(scope, func(t *testing.T) {
			repo, git := initTestGitRepo(t)
			sub := filepath.Join(repo, "sub")
			if err := os.Mkdir(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			write := func(name, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("sub/README.md", "sub")
			git(repo, "add", ".")
			git(repo, "commit", "-m", "sub")
			d := meshDaemon(t, "a")
			base := repo
			if scope == "sub" {
				base = sub
			}
			seedTestRecord(t, d, sessionstore.Record{
				ID:    "s",
				Place: sessionstore.Place{Project: base},
			})
			host := d.pluginGitHost()
			run := func(op string, paths ...string) error {
				_, err := host.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{Op: op, Message: "selected", Paths: paths}, false)
				return err
			}
			write("README.md", "changed root")
			write("sub/README.md", "changed sub")
			if scope == "sub" {
				for _, op := range []string{protocol.GitOpCommit, protocol.GitOpDiscardFiles} {
					if err := run(op, "sub/README.md", "README.md"); err == nil {
						t.Fatalf("%s accepted mixed scope", op)
					}
				}
				if err := os.Symlink(repo, filepath.Join(sub, "link")); err != nil {
					t.Fatal(err)
				}
				if err := run(protocol.GitOpDiscardFiles, "sub/link/README.md"); err == nil {
					t.Fatal("discard followed link outside scope")
				}
				if err := os.Symlink(filepath.Join(repo, "README.md"), filepath.Join(sub, ".gitignore")); err != nil {
					t.Fatal(err)
				}
				if err := run(protocol.GitOpIgnore, "sub/README.md"); err == nil {
					t.Fatal("ignore wrote through link outside scope")
				}
				if err := run(protocol.GitOpCommit); err == nil {
					t.Fatal("unscoped commit-all")
				}
			} else {
				if err := run(protocol.GitOpDiscardFiles, "README.md"); err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(filepath.Join(repo, "README.md")); err != nil || string(got) != "hello\n" {
					t.Fatalf("root discard: %q, %v", got, err)
				}
				write("README.md", "changed root")
			}
			if err := run(protocol.GitOpCommit, "sub/README.md"); err != nil {
				t.Fatal(err)
			}
			if git(repo, "show", "HEAD:README.md") != "hello" || git(repo, "show", "HEAD:sub/README.md") != "changed sub" {
				t.Fatal("committed wrong README")
			}
			write("sub/README.md", "discard me")
			if err := run(protocol.GitOpDiscardFiles, "sub/README.md"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(repo, "README.md")); err != nil || string(got) != "changed root" {
				t.Fatalf("root file: %q, %v", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(sub, "README.md")); err != nil || string(got) != "changed sub" {
				t.Fatalf("sub file: %q, %v", got, err)
			}
		})
	}
}

func TestDaemonGitHostSubfolderScopingForWorktreesStashResolveAndReset(t *testing.T) {
	repo, git := initTestGitRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sub/file.txt", "base\n")
	git(repo, "add", ".")
	git(repo, "commit", "-m", "add sub/file")

	// Create a sibling linked worktree outside repo.
	wtSibling := filepath.Join(t.TempDir(), "wt-sibling")
	git(repo, "worktree", "add", "-q", "-b", "feat/sib", wtSibling, "main")

	// Full repo scope sees both worktrees; subfolder-restricted scope omits sibling worktrees outside sub.
	dRepo := meshDaemon(t, "repo-scope")
	seedTestRecord(t, dRepo, sessionstore.Record{ID: "s1", Place: sessionstore.Place{Project: repo}})
	chRepo, err := dRepo.pluginGitHost().Status(t.Context(), plugin.GitTarget{Path: repo}, "")
	if err != nil {
		t.Fatalf("Status(repo): %v", err)
	}
	if len(chRepo.GetWorktrees()) != 2 {
		t.Fatalf("repo scope worktrees = %+v, want 2", chRepo.GetWorktrees())
	}

	dSub := meshDaemon(t, "sub-scope")
	seedTestRecord(t, dSub, sessionstore.Record{ID: "s2", Place: sessionstore.Place{Project: sub}})
	subHost := dSub.pluginGitHost()
	chSub, err := subHost.Status(t.Context(), plugin.GitTarget{Path: sub}, "")
	if err != nil {
		t.Fatalf("Status(sub): %v", err)
	}
	if len(chSub.GetWorktrees()) != 0 {
		t.Fatalf("restricted sub scope leaked worktrees outside scope: %+v", chSub.GetWorktrees())
	}

	// Restricted sub scope: stash without paths and reset are denied; stash with scoped paths works.
	write("README.md", "root-dirty\n")
	write("sub/file.txt", "sub-dirty\n")
	if _, err := subHost.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{Op: protocol.GitOpStash}, false); err == nil {
		t.Fatal("restricted sub scope allowed unscoped stash")
	}
	if _, err := subHost.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{Op: protocol.GitOpStash, Paths: []string{"README.md"}}, false); err == nil {
		t.Fatal("restricted sub scope allowed stashing root file")
	}
	if _, err := subHost.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{Op: protocol.GitOpReset, Commit: "HEAD~1", ResetMode: protocol.GitResetSoft}, false); err == nil {
		t.Fatal("restricted sub scope allowed reset")
	}
	if _, err := subHost.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{Op: protocol.GitOpStash, Message: "scoped", Paths: []string{"sub/file.txt"}}, false); err != nil {
		t.Fatalf("restricted sub scope stash with scoped path: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "sub", "file.txt")); string(b) != "base\n" {
		t.Fatalf("sub/file.txt = %q, want base\\n", b)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "README.md")); string(b) != "root-dirty\n" {
		t.Fatalf("README.md altered by scoped stash: %q", b)
	}
	git(repo, "checkout", "--", "README.md")

	// Restricted sub scope: resolve_conflict allows files inside sub and rejects root files.
	git(repo, "switch", "-qc", "conflict-branch")
	write("README.md", "branch-root\n")
	write("sub/file.txt", "branch-sub\n")
	git(repo, "commit", "-qam", "branch")
	git(repo, "switch", "-q", "main")
	write("README.md", "main-root\n")
	write("sub/file.txt", "main-sub\n")
	git(repo, "commit", "-qam", "main")
	_, _ = dRepo.pluginGitHost().Run(t.Context(), plugin.GitTarget{Path: repo}, &protocol.GitRun{Op: protocol.GitOpMergeBranch, Branch: "conflict-branch"}, false)

	if _, err := subHost.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{
		Op:           protocol.GitOpResolveConflict,
		Paths:        []string{"README.md"},
		ConflictSide: protocol.GitConflictOurs,
	}, false); err == nil {
		t.Fatal("restricted sub scope resolved root conflict outside sub")
	}
	if _, err := subHost.Run(t.Context(), plugin.GitTarget{Path: sub}, &protocol.GitRun{
		Op:           protocol.GitOpResolveConflict,
		Paths:        []string{"sub/file.txt"},
		ConflictSide: protocol.GitConflictTheirs,
	}, false); err != nil {
		t.Fatalf("restricted sub scope resolve_conflict inside sub: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "sub", "file.txt")); string(b) != "branch-sub\n" {
		t.Fatalf("sub/file.txt after theirs = %q, want branch-sub\\n", b)
	}
}

// What an older peer would take for something else is held back for a peer
// of RevisionGitForgeHostOps; what it already does is forwarded as before.
func TestNeedsGitForgeHostOps(t *testing.T) {
	for _, tc := range []struct {
		r    *protocol.GitRun
		want bool
	}{
		{&protocol.GitRun{Op: protocol.GitOpReset}, true},
		{&protocol.GitRun{Op: protocol.GitOpResolveConflict}, true},
		{&protocol.GitRun{Op: protocol.GitOpStash, Paths: []string{"a"}}, true},
		{&protocol.GitRun{Op: protocol.GitOpPush, Force: true}, true},
		{&protocol.GitRun{Op: protocol.GitOpStash}, false},
		{&protocol.GitRun{Op: protocol.GitOpPush}, false},
		{&protocol.GitRun{Op: protocol.GitOpDeleteBranch, Force: true}, false},
		{&protocol.GitRun{Op: protocol.GitOpCommit, Paths: []string{"a"}}, false},
	} {
		if got := needsGitForgeHostOps(tc.r); got != tc.want {
			t.Errorf("needsGitForgeHostOps(%v) = %v, want %v", tc.r, got, tc.want)
		}
	}
}

func TestDaemonGitHostSnapshotLocalPeerAndLegacyFallback(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repo, runGit := initTestGitRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	runGit(repo, "checkout", "-q", "-b", "feat/snap")
	if err := os.WriteFile(filepath.Join(repo, "feat.go"), []byte("package feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "feat.go")
	runGit(repo, "commit", "-q", "-m", "feat commit")
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtSibling := filepath.Join(t.TempDir(), "wt-snap-sib")
	runGit(repo, "worktree", "add", "-q", "-b", "feat/sib", wtSibling, "main")

	// 1. Local snapshot: status + history + branch scoped changes + worktrees, then fingerprint short-circuit.
	localGH := p.server.pluginGitHost().(daemonGitHost)
	var _ plugin.GitSnapshotHost = localGH
	seedTestRecord(t, p.server, sessionstore.Record{ID: "srv-snap", Place: sessionstore.Place{Project: repo}})
	snap1, err := localGH.Snapshot(ctx, plugin.GitTarget{Path: repo}, &protocol.GitSnapshot{
		Path:             repo,
		Worktrees:        true,
		IncludeHistory:   true,
		HistoryMax:       50,
		DiffScope:        protocol.DiffScopeBranch,
		ScopeBase:        "main",
		BranchCommitsMax: 50,
	})
	if err != nil {
		t.Fatalf("local Snapshot(1): %v", err)
	}
	if snap1.GetStatusError() != "" || snap1.GetHistoryError() != "" || snap1.GetScopedError() != "" {
		t.Fatalf("local Snapshot(1) errors: status=%q history=%q scoped=%q", snap1.GetStatusError(), snap1.GetHistoryError(), snap1.GetScopedError())
	}
	if snap1.GetStatus().GetBranch() != "feat/snap" || len(snap1.GetStatus().GetWorktrees()) != 2 {
		t.Fatalf("local Snapshot(1) status = %+v", snap1.GetStatus())
	}
	if len(snap1.GetHistory().GetCommits()) != 2 || snap1.GetHistory().GetFingerprint() == "" {
		t.Fatalf("local Snapshot(1) history = %+v", snap1.GetHistory())
	}
	if snap1.GetScoped().GetResolvedBase() != "main" || len(snap1.GetScoped().GetFiles()) == 0 {
		t.Fatalf("local Snapshot(1) scoped = %+v", snap1.GetScoped())
	}

	// History unchanged short-circuit + commits scope.
	snap2, err := localGH.Snapshot(ctx, plugin.GitTarget{Path: repo}, &protocol.GitSnapshot{
		Path:             repo,
		IncludeHistory:   true,
		HistoryMax:       50,
		HistoryKnown:     snap1.GetHistory().GetFingerprint(),
		DiffScope:        "commits",
		ScopeBase:        "main",
		BranchCommitsMax: 50,
	})
	if err != nil {
		t.Fatalf("local Snapshot(2): %v", err)
	}
	if !snap2.GetHistory().GetUnchanged() {
		t.Fatalf("local Snapshot(2) history expected unchanged, got %+v", snap2.GetHistory())
	}
	if len(snap2.GetBranchCommits().GetCommits()) != 1 || snap2.GetBranchCommits().GetCommits()[0].GetSubject() != "feat commit" {
		t.Fatalf("local Snapshot(2) branchCommits = %+v", snap2.GetBranchCommits())
	}

	// 2. Peer single-RPC snapshot (RevisionGitSnapshot) + worktree filtering for subfolder-only permission.
	remoteID := p.server.config().NodeID
	phoneGH := p.phone.pluginGitHost().(daemonGitHost)
	seedTestRecord(t, p.phone, sessionstore.Record{
		ID:    "phone-allow-repo",
		Def:   sessionstore.Definition{NodeID: remoteID},
		Place: sessionstore.Place{Project: repo},
	})
	peerSnap, err := phoneGH.Snapshot(ctx, plugin.GitTarget{Node: remoteID, Path: repo}, &protocol.GitSnapshot{
		Path:           repo,
		Worktrees:      true,
		IncludeHistory: true,
		HistoryMax:     50,
		DiffScope:      protocol.DiffScopeBranch,
		ScopeBase:      "main",
	})
	if err != nil {
		t.Fatalf("peer Snapshot: %v", err)
	}
	if peerSnap.GetStatus().GetBranch() != "feat/snap" || len(peerSnap.GetStatus().GetWorktrees()) != 2 || len(peerSnap.GetHistory().GetCommits()) != 2 || len(peerSnap.GetScoped().GetFiles()) == 0 {
		t.Fatalf("peer Snapshot = %+v", peerSnap)
	}

	// 3. Legacy peer fallback (< RevisionGitSnapshot) returns identical sections via snapshotFallback.
	fallbackSnap := phoneGH.snapshotFallback(ctx, plugin.GitTarget{Node: remoteID, Path: repo}, &protocol.GitSnapshot{
		Path:             repo,
		Worktrees:        true,
		IncludeHistory:   true,
		HistoryMax:       50,
		DiffScope:        "commits",
		ScopeBase:        "main",
		BranchCommitsMax: 50,
	})
	if fallbackSnap.GetStatusError() != "" || fallbackSnap.GetHistoryError() != "" || fallbackSnap.GetBranchCommitsError() != "" {
		t.Fatalf("legacy snapshotFallback errors: %+v", fallbackSnap)
	}
	if fallbackSnap.GetStatus().GetBranch() != "feat/snap" || len(fallbackSnap.GetHistory().GetCommits()) != 2 || len(fallbackSnap.GetBranchCommits().GetCommits()) != 1 {
		t.Fatalf("legacy snapshotFallback = %+v", fallbackSnap)
	}

	// 4. Peer ForgeBranchStatus RPC round-trip (single RPC on RevisionGitSnapshot).
	_, err = p.phone.pluginForgeHost().BranchStatus(ctx, plugin.GitTarget{Node: remoteID, Path: repo}, "feat/snap")
	if err == nil || !strings.Contains(err.Error(), "not on a forge") {
		t.Fatalf("peer ForgeBranchStatus err = %v, want non-forge remote error", err)
	}
}
