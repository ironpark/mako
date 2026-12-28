package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type fakeGitHost struct {
	mu           sync.Mutex
	allowed      map[GitTarget]bool
	statusFn     func(ctx context.Context, t GitTarget, base string) (*protocol.GitChanges, error)
	logFn        func(ctx context.Context, t GitTarget, max int, known string) (*protocol.GitHistory, error)
	showFn       func(ctx context.Context, t GitTarget, hash string) (*protocol.GitCommitInfo, error)
	runFn        func(ctx context.Context, t GitTarget, r *protocol.GitRun, worktree bool) (string, error)
	draftFn      func(ctx context.Context, t GitTarget, req GitDraftRequest) (*GitDraftResult, error)
	watches      map[GitTarget][]func()
	activeWatch  atomic.Int32
	watchStarted chan GitTarget
	watchEnded   chan GitTarget
}

func newFakeGitHost() *fakeGitHost {
	return &fakeGitHost{
		allowed:      map[GitTarget]bool{},
		watches:      map[GitTarget][]func(){},
		watchStarted: make(chan GitTarget, 32),
		watchEnded:   make(chan GitTarget, 32),
	}
}

func (f *fakeGitHost) Allowed(t GitTarget) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.allowed[t]
}

func (f *fakeGitHost) Status(ctx context.Context, t GitTarget, base string) (*protocol.GitChanges, error) {
	if f.statusFn != nil {
		return f.statusFn(ctx, t, base)
	}
	return &protocol.GitChanges{
		Root:     t.Path,
		Branch:   "main",
		Upstream: "origin/main",
		Ahead:    2,
		Behind:   1,
		Files: []*protocol.GitFile{
			{Path: "a.go", Status: "modified", Added: 5, Removed: 2},
		},
		Branches:       []string{"main", "feat"},
		RemoteBranches: []string{"origin/main"},
		Stashes: []*protocol.GitStash{
			{Index: 0, Message: "wip", Time: timestamppb.New(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))},
		},
		Worktree: &protocol.Worktree{Repo: t.Path, Path: t.Path, Branch: "main", Base: "main"},
	}, nil
}

func (f *fakeGitHost) Log(ctx context.Context, t GitTarget, max int, known string) (*protocol.GitHistory, error) {
	if f.logFn != nil {
		return f.logFn(ctx, t, max, known)
	}
	return &protocol.GitHistory{
		Current:     "abc1234",
		Fingerprint: "fp-1",
		Commits: []*protocol.GitCommit{
			{
				Hash:    "abc1234",
				Parents: []string{"def5678"},
				Author:  "Alice",
				Time:    timestamppb.New(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
				Subject: "Initial commit",
				Refs:    []string{"HEAD -> main"},
			},
		},
	}, nil
}

func (f *fakeGitHost) Show(ctx context.Context, t GitTarget, hash string) (*protocol.GitCommitInfo, error) {
	if f.showFn != nil {
		return f.showFn(ctx, t, hash)
	}
	return &protocol.GitCommitInfo{
		Commit: &protocol.GitCommit{Hash: hash, Author: "Alice", Subject: "Initial commit"},
		Email:  "alice@example.com",
		Body:   "Commit body",
		Files:  []*protocol.GitFile{{Path: "a.go", Status: "added", Added: 10}},
	}, nil
}

func (f *fakeGitHost) Run(ctx context.Context, t GitTarget, r *protocol.GitRun, worktree bool) (string, error) {
	if f.runFn != nil {
		return f.runFn(ctx, t, r, worktree)
	}
	return "ran " + r.GetOp(), nil
}

func (f *fakeGitHost) DraftText(ctx context.Context, t GitTarget, req GitDraftRequest) (*GitDraftResult, error) {
	if f.draftFn != nil {
		return f.draftFn(ctx, t, req)
	}
	return &GitDraftResult{Title: "draft", Available: true}, nil
}

func (f *fakeGitHost) Watch(ctx context.Context, t GitTarget, changed func()) error {
	f.mu.Lock()
	f.watches[t] = append(f.watches[t], changed)
	f.mu.Unlock()
	f.activeWatch.Add(1)
	select {
	case f.watchStarted <- t:
	default:
	}
	<-ctx.Done()
	f.activeWatch.Add(-1)
	select {
	case f.watchEnded <- t:
	default:
	}
	return nil
}

func (f *fakeGitHost) fire(t GitTarget) {
	f.mu.Lock()
	cbs := append([]func(){}, f.watches[t]...)
	f.mu.Unlock()
	for _, cb := range cbs {
		cb()
	}
}

type fakeForgeHost struct {
	fn       func(ctx context.Context, t GitTarget, branch string) (*ForgeBranch, error)
	detailFn func(ctx context.Context, t GitTarget, number int32) (*ForgePRDetail, error)
	logsFn   func(ctx context.Context, t GitTarget, runID int64, maxLines int32) (*ForgeFailedLogs, error)
}

func (f *fakeForgeHost) BranchStatus(ctx context.Context, t GitTarget, branch string) (*ForgeBranch, error) {
	if f.fn != nil {
		return f.fn(ctx, t, branch)
	}
	return &ForgeBranch{
		Forge:     "github",
		HasPR:     true,
		PRNumber:  42,
		PRTitle:   "Add git plugin",
		PRState:   "open",
		PRChecks:  "pass",
		Runs:      3,
		RunsState: "pass",
		RunID:     101,
		RunHead:   "abc1234",
	}, nil
}

func (f *fakeForgeHost) PullRequestDetail(ctx context.Context, t GitTarget, number int32) (*ForgePRDetail, error) {
	if f.detailFn != nil {
		return f.detailFn(ctx, t, number)
	}
	return &ForgePRDetail{
		Forge:   "github",
		Number:  number,
		Title:   "Add git plugin",
		State:   "OPEN",
		HeadOID: "abc1234",
	}, nil
}

func (f *fakeForgeHost) FailedLogs(ctx context.Context, t GitTarget, runID int64, maxLines int32) (*ForgeFailedLogs, error) {
	if f.logsFn != nil {
		return f.logsFn(ctx, t, runID, maxLines)
	}
	return &ForgeFailedLogs{Logs: "test failed"}, nil
}

func TestGitReadForgeAndAsyncRun(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	var ranWorktree atomic.Bool
	var ranOp atomic.Value
	var forcedRemove atomic.Bool
	fg.runFn = func(_ context.Context, _ GitTarget, r *protocol.GitRun, wt bool) (string, error) {
		ranOp.Store(r.GetOp())
		ranWorktree.Store(wt)
		if r.GetOp() == protocol.GitOpRemoveWT {
			forcedRemove.Store(r.GetForce())
		}
		if r.GetOp() == protocol.GitOpPush {
			return "", errors.New("rejected by remote")
		}
		return "committed " + r.GetMessage(), nil
	}
	ff := &fakeForgeHost{}

	r := startRig(t, Config{Limits: testLimits, Git: fg, Forge: ff})
	r.write("gitplug", map[string]string{
		"plugin.toml": manifest("gitplug", []string{"git:read", "git:write", "forge:read"}, `
[[contributes.block]]
id = "panel"
title = "Git Panel"
scope = "folder"
`),
		"main.js": `export default {
  activate(mako) {
    this._mako = mako;
    mako.blocks.register("panel", {
      state: { summary: "", done: null, errs: {} },
      async load(state, ctx) {
        const st = await ctx.git.status();
        const hist = await ctx.git.history({ max: 10 });
        const show = await ctx.git.showCommit("abc1234");
        const forge = await ctx.forge.branchStatus(st.branch);
        state.summary = st.branch + ":" + st.files.length + ":" + hist.commits.length + ":" + show.email + ":pr" + forge.prNumber;
        // Verify git.run is rejected outside user gesture (during load).
        try {
          await ctx.git.run({ tag:"commit",op: "commit", commitMessage: "no-gesture" });
          state.errs.noGesture = "unexpected-ok";
        } catch (e) {
          state.errs.noGesture = String(e.message || e);
        }
        // Verify unauthorized path is rejected.
        try {
          await mako.git.status({ target: { path: "/etc/secret" } });
          state.errs.unauth = "unexpected-ok";
        } catch (e) {
          state.errs.unauth = String(e.message || e);
        }
      },
      render(state, ui) {
        return ui.column([
          ui.text("summary=" + state.summary),
          ui.text("noGesture=" + (state.errs.noGesture || "")),
          ui.text("unauth=" + (state.errs.unauth || "")),
          ui.text("done=" + (state.done ? (state.done.op + ":" + state.done.ok + ":" + state.done.output + ":" + state.done.error) : "none")),
          ui.button("Commit").onTap("commit"),
          ui.button("Push").onTap("push"),
          ui.button("BadOp").onTap("badop"),
          ui.button("RemoveWT").onTap("removewt"),
        ]);
      },
      onEvent(s,ctx,{topic,payload:job}) {
        if (topic === "job.started") return;
        s.done = {op:job.tag, ok:topic==="job.completed", output:job.result?.value.output || "", error:job.error?.message || ""};
      },
      on: {
        async commit(state, ctx) {
          await ctx.git.run({ tag:"commit",op: "commit", commitMessage: "hello", worktree: true });
        },
        async push(state, ctx) {
          await ctx.git.run({tag:"push", op: "push" });
        },
        async badop(state, ctx) {
          await ctx.git.run({ op: "discard_hunk" });
        },
        async removewt(state, ctx) {
          await ctx.git.run({ tag:"remove_worktree", op: "remove-worktree", force: true, worktree: true });
        },
      },
    });
  },
};`,
	})
	r.state("gitplug", protocol.PluginWaiting)
	r.grant("gitplug")

	repoPath := "/tmp/test-git-repo"
	scopeKey := protocol.FolderScope("", repoPath)
	w := r.watchScopedView("plugin:gitplug/panel", scopeKey, "en", View{})
	tree := w.until("loaded summary", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "summary=main:1:1:alice@example.com:pr42")
	})
	if !hasText(tree, "gesture") {
		t.Fatalf("expected gesture rejection during load; tree=%v", texts(tree))
	}
	if !hasText(tree, "not allowed") {
		t.Fatalf("expected unauthorized path rejection; tree=%v", texts(tree))
	}

	// discard_hunk must be rejected even with a user gesture.
	badBtn := find(tree, "BadOp")
	if badBtn == nil {
		t.Fatal("missing BadOp button")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:gitplug/panel", Scope: scopeKey, Node: badBtn.GetId(), Kind: "tap"}); err == nil || !strings.Contains(err.Error(), "Invalid GitOperation") {
		t.Fatalf("discard_hunk error = %v; want not allowed", err)
	}

	// Valid gesture git.run executes async and delivers the block job handler + re-renders.
	commitBtn := find(tree, "Commit")
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:gitplug/panel", Scope: scopeKey, Node: commitBtn.GetId(), Kind: "tap"}); err != nil {
		t.Fatalf("commit tap failed: %v", err)
	}
	w.until("job completion commit", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "done=commit:true:committed hello:")
	})
	if ranOp.Load() != protocol.GitOpCommit || !ranWorktree.Load() {
		t.Fatalf("ranOp=%v worktree=%v", ranOp.Load(), ranWorktree.Load())
	}

	// Failing git.run delivers ok=false with error text.
	pushBtn := find(tree, "Push")
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:gitplug/panel", Scope: scopeKey, Node: pushBtn.GetId(), Kind: "tap"}); err != nil {
		t.Fatalf("push tap failed: %v", err)
	}
	w.until("job completion push error", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "done=push:false::rejected by remote")
	})

	// A plugin's remove_worktree never forces the removal, which would
	// lose the worktree's work.
	removeBtn := find(tree, "RemoveWT")
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:gitplug/panel", Scope: scopeKey, Node: removeBtn.GetId(), Kind: "tap"}); err != nil {
		t.Fatalf("remove tap failed: %v", err)
	}
	w.until("job completion remove_worktree", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "done=remove_worktree:true:")
	})
	if forcedRemove.Load() {
		t.Fatal("a plugin's remove_worktree was forced")
	}
}

func TestGitWatchDebounceDirtyReloadAndCleanup(t *testing.T) {
	oldDebounce := gitWatchDebounce
	gitWatchDebounce = 25 * time.Millisecond
	t.Cleanup(func() { gitWatchDebounce = oldDebounce })

	fg := newFakeGitHost()
	var loadCount atomic.Int32
	blockLoad := make(chan struct{})
	inLoad2 := make(chan struct{})
	fg.statusFn = func(_ context.Context, t GitTarget, _ string) (*protocol.GitChanges, error) {
		n := loadCount.Add(1)
		if n == 2 {
			close(inLoad2)
			<-blockLoad
		}
		return &protocol.GitChanges{Root: t.Path, Branch: fmt.Sprintf("rev-%d", n)}, nil
	}

	r := startRig(t, Config{Limits: testLimits, Git: fg})
	r.write("watcher", map[string]string{
		"plugin.toml": manifest("watcher", []string{"git:read"}, `
[[contributes.block]]
id = "panel"
title = "Watcher"
scope = "folder"
`),
		"main.js": `export default {
  activate(mako) {
    mako.blocks.register("panel", {
      subscribes: [{topic:"git.changed",reload:true}],
      state: { branch: "" },
      async load(state, ctx) {

        const st = await ctx.git.status();
        state.branch = st.branch;
      },
      render(state, ui) {
        return ui.text("branch=" + state.branch);
      },
    });
  },
};`,
	})
	r.state("watcher", protocol.PluginWaiting)
	r.grant("watcher")

	repoPath := "/tmp/watch-repo"
	scopeKey := protocol.FolderScope("", repoPath)
	w := r.watchScopedView("plugin:watcher/panel", scopeKey, "en", View{})
	w.until("rev-1", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "branch=rev-1")
	})

	select {
	case <-fg.watchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("git watch never started")
	}
	if fg.activeWatch.Load() != 1 {
		t.Fatalf("activeWatch = %d; want 1", fg.activeWatch.Load())
	}

	// Rapid burst of events debounces into one reload (rev-2).
	target := GitTarget{Node: "", Path: repoPath}
	fg.fire(target)
	fg.fire(target)
	fg.fire(target)

	// Wait until load #2 is in-flight, then fire another event to exercise the dirty bit.
	select {
	case <-inLoad2:
	case <-time.After(5 * time.Second):
		t.Fatal("second load never started")
	}
	fg.fire(target)
	time.Sleep(50 * time.Millisecond) // let debounce fire while load #2 is still running
	close(blockLoad)

	// Dirty bit must trigger load #3 after load #2 completes.
	w.until("rev-3", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "branch=rev-3")
	})
	// Still only 1 active watch (idempotent across reloads).
	if fg.activeWatch.Load() != 1 {
		t.Fatalf("activeWatch after reloads = %d; want 1", fg.activeWatch.Load())
	}

	// Unsubscribing the last viewer cleans up the watch automatically.
	w.cancel()
	select {
	case <-fg.watchEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("git watch was not cleaned up on unsubscribe")
	}
	if fg.activeWatch.Load() != 0 {
		t.Fatalf("activeWatch after unsubscribe = %d; want 0", fg.activeWatch.Load())
	}
}

func TestWindowIntentsGestureAndValidation(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	r := startRig(t, Config{Limits: testLimits, Git: fg})
	r.write("intents", map[string]string{
		"plugin.toml": manifest("intents", nil, `
[[contributes.block]]
id = "panel"
title = "Intents"
scope = "folder"
`),
		"main.js": `export default {
  activate(mako) {
    mako.blocks.register("panel", {
      state: { loadErr: "" },
      async load(state, ctx) {
        try {
          await mako.window.copyText({text:"nope"});
          state.loadErr = "unexpected-ok";
        } catch (e) {
          state.loadErr = String(e.message || e);
        }
      },
      render(state, ui) {
        return ui.column([
          ui.text("loadErr=" + state.loadErr),
          ui.button("AllIntents").onTap("all"),
          ui.button("BadPath").onTap("badpath"),
          ui.button("HugeCopy").onTap("hugecopy"),
        ]);
      },
      on: {
        async all(state, ctx) {
          await ctx.window.copyText({text:"deadbeef"});
          await ctx.window.openDiff({ repo: ctx.folder, path: "a.go", status: "modified", added: 3, removed: 1, preview: true });
          await ctx.window.openFile({ path: ctx.folder + "/a.go", line: 12 });
          await ctx.window.openForge({ kind: "pr", number: 7 });
          await ctx.window.createPullRequest();
        },
        async badpath(state, ctx) {
          await ctx.window.openFile({ path: "/etc/passwd" });
        },
        async hugecopy(state, ctx) {
          await ctx.window.copyText({text:"x".repeat(70000)});
        },
      },
    });
  },
};`,
	})
	r.state("intents", protocol.PluginReady)

	repoPath := "/tmp/intents-repo"
	scopeKey := protocol.FolderScope("", repoPath)
	w := r.watchScopedView("plugin:intents/panel", scopeKey, "en", View{})
	tree := w.until("loaded", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "loadErr=") && hasText(tr, "gesture required")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// All 5 intents populate PluginDone.
	allBtn := find(tree, "AllIntents")
	done, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:intents/panel", Scope: scopeKey, Node: allBtn.GetId(), Kind: "tap"})
	if err != nil {
		t.Fatalf("AllIntents failed: %v", err)
	}
	if done.GetCopyText() != "deadbeef" {
		t.Fatalf("CopyText = %q; want deadbeef", done.GetCopyText())
	}
	if len(done.GetOpen()) != 4 {
		t.Fatalf("Open len = %d; want 4 (%+v)", len(done.GetOpen()), done.GetOpen())
	}
	if done.GetOpen()[0].GetKind() != "diff" || done.GetOpen()[0].GetPath() != "a.go" || !done.GetOpen()[0].GetPreview() {
		t.Fatalf("open[0] = %+v", done.GetOpen()[0])
	}
	if done.GetOpen()[1].GetKind() != "file" || done.GetOpen()[1].GetPath() != repoPath+"/a.go" || done.GetOpen()[1].GetLine() != 12 {
		t.Fatalf("open[1] = %+v", done.GetOpen()[1])
	}
	if done.GetOpen()[2].GetKind() != "pr" || done.GetOpen()[2].GetNumber() != 7 || done.GetOpen()[2].GetFolder() != repoPath {
		t.Fatalf("open[2] = %+v", done.GetOpen()[2])
	}
	if done.GetOpen()[3].GetKind() != "create_pr" || done.GetOpen()[3].GetFolder() != repoPath {
		t.Fatalf("open[3] = %+v", done.GetOpen()[3])
	}

	// Disallowed path rejected.
	badBtn := find(tree, "BadPath")
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:intents/panel", Scope: scopeKey, Node: badBtn.GetId(), Kind: "tap"}); err == nil {
		t.Fatal("expected BadPath to fail")
	}

	// Oversized copyText rejected.
	hugeBtn := find(tree, "HugeCopy")
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:intents/panel", Scope: scopeKey, Node: hugeBtn.GetId(), Kind: "tap"}); err == nil {
		t.Fatal("expected HugeCopy to fail")
	}
}

func TestOpenDiffRejectsArbitraryAncestorRepo(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	r := startRig(t, Config{Limits: testLimits, Git: fg})
	r.write("escape", map[string]string{
		"plugin.toml": manifest("escape", nil, `
[[contributes.block]]
id = "panel"
title = "Escape"
scope = "folder"
`),
		"main.js": `export default {
  activate(mako) {
    mako.blocks.register("panel", {
      state: {},
      render(_state, ui) {
        return ui.column([
          ui.button("RootAncestor").onTap("rootAncestor"),
          ui.button("ParentAncestor").onTap("parentAncestor"),
          ui.button("SameFolder").onTap("sameFolder"),
          ui.button("EmptyRepo").onTap("emptyRepo"),
          ui.button("AllowedOther").onTap("allowedOther"),
        ]);
      },
      on: {
        async rootAncestor(_, ctx) {
          await ctx.window.openDiff({ repo: "/", path: "etc/passwd" });
        },
        async parentAncestor(_, ctx) {
          await ctx.window.openDiff({ repo: "/tmp/sub", path: "secret.txt" });
        },
        async sameFolder(_, ctx) {
          await ctx.window.openDiff({ repo: ctx.folder, path: "a.go" });
        },
        async emptyRepo(_, ctx) {
          await ctx.window.openDiff({ path: "a.go" });
        },
        async allowedOther(_, ctx) {
          await ctx.window.openDiff({ repo: "/tmp/sub", path: "project/a.go" });
        },
      },
    });
  },
};`,
	})
	r.state("escape", protocol.PluginReady)

	repoPath := "/tmp/sub/project"
	scopeKey := protocol.FolderScope("", repoPath)
	w := r.watchScopedView("plugin:escape/panel", scopeKey, "en", View{})
	tree := w.until("rendered", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return find(tr, "RootAncestor") != nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Ancestor directories "/" and "/tmp/sub" MUST be rejected when not allowed.
	for _, label := range []string{"RootAncestor", "ParentAncestor"} {
		btn := find(tree, label)
		if btn == nil {
			t.Fatalf("missing button %s", label)
		}
		if _, err := r.m.Event(ctx, &protocol.BlockEvent{
			Block: "plugin:escape/panel", Scope: scopeKey, Node: btn.GetId(), Kind: "tap",
		}); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Fatalf("%s: err = %v; want not allowed", label, err)
		}
	}

	// Same folder and empty repo succeed.
	for _, label := range []string{"SameFolder", "EmptyRepo"} {
		btn := find(tree, label)
		done, err := r.m.Event(ctx, &protocol.BlockEvent{
			Block: "plugin:escape/panel", Scope: scopeKey, Node: btn.GetId(), Kind: "tap",
		})
		if err != nil {
			t.Fatalf("%s failed: %v", label, err)
		}
		if len(done.GetOpen()) != 1 || done.GetOpen()[0].GetKind() != "diff" {
			t.Fatalf("%s open = %+v; want 1 diff intent", label, done.GetOpen())
		}
	}

	// An explicitly allowed repo root (e.g. a registered repo ancestor) is accepted.
	fg.mu.Lock()
	fg.allowed[GitTarget{Node: "", Path: "/tmp/sub"}] = true
	fg.mu.Unlock()
	allowedBtn := find(tree, "AllowedOther")
	done, err := r.m.Event(ctx, &protocol.BlockEvent{
		Block: "plugin:escape/panel", Scope: scopeKey, Node: allowedBtn.GetId(), Kind: "tap",
	})
	if err != nil {
		t.Fatalf("AllowedOther failed after allowing /tmp/sub: %v", err)
	}
	if len(done.GetOpen()) != 1 || done.GetOpen()[0].GetRepo() != "/tmp/sub" {
		t.Fatalf("AllowedOther open = %+v; want repo=/tmp/sub", done.GetOpen())
	}
}

func TestGitUnavailableAndLimits(t *testing.T) {
	t.Parallel()
	// Unavailable when Config.Git / Config.Forge are nil.
	m := New(Config{DataDir: t.TempDir()})
	p := newPlugin(m, "test-limits")
	h := &host{p: p}
	if _, err := h.GitStatus(context.Background(), nil); !errors.Is(err, ErrGitUnavailable) {
		t.Fatalf("GitStatus err = %v; want ErrGitUnavailable", err)
	}
	if _, err := h.ForgeBranchStatus(context.Background(), nil); !errors.Is(err, ErrForgeUnavailable) {
		t.Fatalf("ForgeBranchStatus err = %v; want ErrForgeUnavailable", err)
	}
	if _, err := h.ForgePullRequestDetail(context.Background(), nil); !errors.Is(err, ErrForgeUnavailable) {
		t.Fatalf("ForgePullRequestDetail err = %v; want ErrForgeUnavailable", err)
	}
	if _, err := h.ForgeFailedLogs(context.Background(), nil); !errors.Is(err, ErrForgeUnavailable) {
		t.Fatalf("ForgeFailedLogs err = %v; want ErrForgeUnavailable", err)
	}

	// Max 16 watches enforced; 17th fails; Unwatch frees a slot.
	fg := newFakeGitHost()
	m2 := New(Config{DataDir: t.TempDir(), Git: fg, Forge: &fakeForgeHost{}})
	defer m2.shutdown()
	p2 := newPlugin(m2, "test-watches")
	p2.activeInstance = "panel@folder:local/L3RtcA"

	for i := range maxGitWatches {
		targetPath := fmt.Sprintf("/tmp/repo-%d", i)
		fg.allowed[GitTarget{Path: targetPath}] = true
		resp, err := watchTarget(t.Context(), p2, &hostapi.GitTarget{Path: targetPath})
		if err != nil || resp.target.Path != targetPath {
			t.Fatalf("watch %d = (%v, %v)", i, resp, err)
		}
	}
	// Idempotent re-watch on existing slot succeeds even when full.
	first, err := watchTarget(t.Context(), p2, &hostapi.GitTarget{Path: "/tmp/repo-0"})
	if err != nil {
		t.Fatalf("idempotent re-watch failed: %v", err)
	}
	// 17th distinct watch fails.
	fg.allowed[GitTarget{Path: "/tmp/repo-extra"}] = true
	if _, err := watchTarget(t.Context(), p2, &hostapi.GitTarget{Path: "/tmp/repo-extra"}); err == nil || !strings.Contains(err.Error(), "16") {
		t.Fatalf("17th watch err = %v; want max watches error", err)
	}
	// Unwatch frees a slot so repo-extra succeeds.
	m2.watcherRegistry().Release(first.id)
	if _, err := watchTarget(t.Context(), p2, &hostapi.GitTarget{Path: "/tmp/repo-extra"}); err != nil {
		t.Fatalf("watch after unwatch failed: %v", err)
	}
	p2.stopAllGitWatches()

	// Rate limits: git reads (120/min), git runs (30/min), forge reads (30/min).
	p3 := newPlugin(m2, "test-rates")
	ctx := grantJobGesture(t, p3, hostapi.PermGitWrite)
	h3 := &host{p: p3}
	fg.allowed[GitTarget{Path: "/tmp/rate-repo"}] = true
	reqTarget := &hostapi.GitTarget{Path: "/tmp/rate-repo"}
	for i := range gitReadsPerMin {
		if _, err := h3.GitStatus(context.Background(), &hostapi.GitServiceStatusRequest{Target: reqTarget}); err != nil {
			t.Fatalf("read %d failed: %v", i, err)
		}
	}
	if _, err := h3.GitStatus(context.Background(), &hostapi.GitServiceStatusRequest{Target: reqTarget}); err == nil {
		t.Fatal("121st git read unexpectedly succeeded")
	}
	for i := range forgeReadsPerMin {
		if _, err := h3.ForgeBranchStatus(context.Background(), &hostapi.ForgeServiceBranchStatusRequest{Target: reqTarget, Branch: "main"}); err != nil {
			t.Fatalf("forge %d failed: %v", i, err)
		}
	}
	if _, err := h3.ForgeBranchStatus(context.Background(), &hostapi.ForgeServiceBranchStatusRequest{Target: reqTarget, Branch: "main"}); err == nil {
		t.Fatal("31st forge read unexpectedly succeeded")
	}
	for i := range gitRunsPerMin {
		if _, err := h3.GitRun(ctx, &hostapi.GitServiceRunRequest{Target: reqTarget, Op: hostapi.GitOperation_GIT_OPERATION_FETCH}); err != nil {
			t.Fatalf("run %d failed: %v", i, err)
		}
	}
	if _, err := h3.GitRun(ctx, &hostapi.GitServiceRunRequest{Target: reqTarget, Op: hostapi.GitOperation_GIT_OPERATION_FETCH}); err == nil {
		t.Fatal("31st git run unexpectedly succeeded")
	}
	p3.cancelPending(cancelKill)

	// PullRequestDetail & FailedLogs happy path and argument validation.
	p4 := newPlugin(m2, "test-forge-autofix")
	h4 := &host{p: p4}
	if _, err := h4.ForgePullRequestDetail(context.Background(), &hostapi.ForgeServicePullRequestDetailRequest{
		Target: reqTarget, Number: -1,
	}); err == nil {
		t.Fatal("negative PR number should fail")
	}
	for _, id := range []string{"0", "-1", "1.5", "NaN", "inf", "9223372036854775808"} {
		if _, err := h4.ForgeFailedLogs(context.Background(), &hostapi.ForgeServiceFailedLogsRequest{
			Target: reqTarget, RunId: id,
		}); err == nil {
			t.Fatalf("run_id %v should fail", id)
		}
	}
	det, err := h4.ForgePullRequestDetail(context.Background(), &hostapi.ForgeServicePullRequestDetailRequest{
		Target: reqTarget, Number: 42,
	})
	if err != nil || det.GetNumber() != 42 || det.GetHeadOid() != "abc1234" {
		t.Fatalf("ForgePullRequestDetail = (%+v, %v)", det, err)
	}
	logs, err := h4.ForgeFailedLogs(context.Background(), &hostapi.ForgeServiceFailedLogsRequest{
		Target: reqTarget, RunId: "101", MaxLines: 100,
	})
	if err != nil || logs.GetLogs() != "test failed" {
		t.Fatalf("ForgeFailedLogs = (%+v, %v)", logs, err)
	}
}

// TestPluginCannotForceAWorktreeRemoval keeps a plugin's remove_worktree
// to a worktree with nothing left in it, while Force still reaches the ops
// a plugin may force, such as deleting a branch.
func TestPluginCannotForceAWorktreeRemoval(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	ran := make(chan *protocol.GitRun, 2)
	fg.runFn = func(_ context.Context, _ GitTarget, r *protocol.GitRun, _ bool) (string, error) {
		ran <- r
		return "", nil
	}
	m := New(Config{DataDir: t.TempDir(), Git: fg})
	defer m.shutdown()
	p := newPlugin(m, "test-force")
	ctx := grantJobGesture(t, p, hostapi.PermGitWrite)
	h := &host{p: p}
	fg.allowed[GitTarget{Path: "/tmp/force-repo"}] = true
	target := &hostapi.GitTarget{Path: "/tmp/force-repo"}
	for _, tc := range []struct {
		op    string
		force bool
	}{
		{protocol.GitOpRemoveWT, false},
		{protocol.GitOpDeleteBranch, true},
	} {
		if _, err := h.GitRun(ctx, &hostapi.GitServiceRunRequest{Target: target, Op: hostapi.GitOperation(hostapi.GitOperation_value["GIT_OPERATION_"+strings.ToUpper(tc.op)]), Branch: "b", Force: true, Worktree: true}); err != nil {
			t.Fatalf("%s: %v", tc.op, err)
		}
		select {
		case r := <-ran:
			if r.GetOp() != tc.op || r.GetForce() != tc.force {
				t.Fatalf("%s ran as op=%s force=%v, want force=%v", tc.op, r.GetOp(), r.GetForce(), tc.force)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never ran", tc.op)
		}
	}
	p.cancelPending(cancelKill)
}

// TestForgeRunIDsPast32Bits keeps a GitHub run ID, past 2^31, exact from
// BranchStatus to FailedLogs, and FailedLogs keeps the end of a long log,
// where the failure is.
func TestForgeRunIDsPast32Bits(t *testing.T) {
	t.Parallel()
	const runID = int64(46100334498)
	var gotID int64
	failure := "--- FAIL: TestThing (0.01s)\n    thing_test.go:12: want 2, got 3"
	long := strings.Repeat("ok  noise line\n", (maxGitOutput/15)+100) + failure
	ff := &fakeForgeHost{
		fn: func(context.Context, GitTarget, string) (*ForgeBranch, error) {
			return &ForgeBranch{Forge: "github", Runs: 1, RunsState: "failure", RunID: runID, RunHead: "abc1234"}, nil
		},
		logsFn: func(_ context.Context, _ GitTarget, id int64, _ int32) (*ForgeFailedLogs, error) {
			gotID = id
			return &ForgeFailedLogs{Logs: long}, nil
		},
	}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	p := newPlugin(m, "test-forge-runid")
	h := &host{p: p}
	target := &hostapi.GitTarget{Path: "/repo"}

	bs, err := h.ForgeBranchStatus(context.Background(), &hostapi.ForgeServiceBranchStatusRequest{Target: target, Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if bs.GetRunId() != formatRunID(runID) {
		t.Fatalf("run_id = %v; want %d", bs.GetRunId(), runID)
	}

	logs, err := h.ForgeFailedLogs(context.Background(), &hostapi.ForgeServiceFailedLogsRequest{Target: target, RunId: bs.GetRunId()})
	if err != nil {
		t.Fatal(err)
	}
	if gotID != runID {
		t.Fatalf("FailedLogs got run %d; want %d", gotID, runID)
	}
	if !logs.GetTruncated() || len(logs.GetLogs()) > maxGitOutput {
		t.Fatalf("logs: truncated %v, %d bytes; want truncated within %d", logs.GetTruncated(), len(logs.GetLogs()), maxGitOutput)
	}
	if !strings.HasSuffix(logs.GetLogs(), failure) {
		t.Fatalf("logs lost their end: %q", logs.GetLogs()[len(logs.GetLogs())-80:])
	}
	if !strings.HasPrefix(logs.GetLogs(), "ok  noise line\n") {
		t.Fatalf("logs start mid-line: %q", logs.GetLogs()[:40])
	}
}

func TestCutTail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		n    int
		want string
		cut  bool
	}{
		{"short", 10, "short", false},
		{"one\ntwo\nthree", 9, "three", true},
		{"one\ntwo\nthree", 5, "three", true},
		// Whole runes only: "한" is 3 bytes.
		{"ab한글", 5, "글", true},
		// No line break to start at: whole runes from the end.
		{"abcdef", 3, "def", true},
	} {
		got, cut := cutTail(tc.in, tc.n)
		if got != tc.want || cut != tc.cut {
			t.Errorf("cutTail(%q, %d) = (%q, %v); want (%q, %v)", tc.in, tc.n, got, cut, tc.want, tc.cut)
		}
		if !utf8.ValidString(got) {
			t.Errorf("cutTail(%q, %d) = %q, not UTF-8", tc.in, tc.n, got)
		}
	}
}

// TestForgePullRequestDetailComments passes each comment's author's tie to
// the repository, bots, and the viewer through, and answers with the latest
// comments when there are more than it holds.
func TestForgePullRequestDetailComments(t *testing.T) {
	t.Parallel()
	var comments []ForgeComment
	for i := range maxForgeComments + 20 {
		comments = append(comments, ForgeComment{Author: "alice", Body: fmt.Sprintf("comment %d", i), Association: "MEMBER"})
	}
	comments = append(comments, ForgeComment{Author: "renovate", Body: "bump", Bot: true, Association: "NONE"})
	ff := &fakeForgeHost{detailFn: func(_ context.Context, _ GitTarget, n int32) (*ForgePRDetail, error) {
		return &ForgePRDetail{Forge: "github", Number: n, State: "OPEN", Viewer: "me", Comments: comments}, nil
	}}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	h := &host{p: newPlugin(m, "test-forge-comments")}
	det, err := h.ForgePullRequestDetail(context.Background(), &hostapi.ForgeServicePullRequestDetailRequest{
		Target: &hostapi.GitTarget{Path: "/repo"}, Number: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs := det.GetComments()
	if det.GetViewer() != "me" || len(cs) != maxForgeComments {
		t.Fatalf("viewer %q, %d comments; want me, %d", det.GetViewer(), len(cs), maxForgeComments)
	}
	if first := cs[0].GetBody(); first != "comment 21" {
		t.Fatalf("first comment %q; want the oldest of the latest, comment 21", first)
	}
	last := cs[len(cs)-1]
	if last.GetAuthor() != "renovate" || !last.GetBot() || last.GetAssociation() != "NONE" {
		t.Fatalf("last comment = %+v; want renovate's, a bot's", last)
	}
	if cs[0].GetAssociation() != "MEMBER" || cs[0].GetBot() {
		t.Fatalf("first comment = %+v; want a member's", cs[0])
	}

	// Long bodies stop at the byte budget, the latest kept.
	big := strings.Repeat("x", maxForgeComment)
	comments = nil
	for range 100 {
		comments = append(comments, ForgeComment{Author: "alice", Body: big})
	}
	det, err = h.ForgePullRequestDetail(context.Background(), &hostapi.ForgeServicePullRequestDetailRequest{
		Target: &hostapi.GitTarget{Path: "/repo"}, Number: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := maxForgeCommentBytes / maxForgeComment; len(det.GetComments()) != want {
		t.Fatalf("%d comments; want %d within the byte budget", len(det.GetComments()), want)
	}
}

// BranchStatus lists every pull request of the branch, the one its pr_
// fields describe first; a host that lists none still names that one.
func TestForgeBranchStatusListsEveryPullRequest(t *testing.T) {
	t.Parallel()
	var branch *ForgeBranch
	ff := &fakeForgeHost{fn: func(context.Context, GitTarget, string) (*ForgeBranch, error) { return branch, nil }}
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	m := New(Config{DataDir: t.TempDir(), Git: fg, Forge: ff})
	defer m.shutdown()
	h := &host{p: newPlugin(m, "test-forge-prs")}
	target := &hostapi.GitTarget{Path: "/repo"}

	branch = &ForgeBranch{Forge: "github", HasPR: true, PRNumber: 42, PRTitle: "Picked", PRState: "OPEN", PRChecks: "failure",
		PRs: []ForgeBranchPR{
			{Number: 42, Title: "Picked", State: "OPEN", Checks: "failure", Base: "main", Head: "feat", Author: "me", Fork: true, HeadOwner: "me", URL: "https://github.com/o/r/pull/42", Review: "CHANGES_REQUESTED"},
			{Number: 45, Title: "Backport", State: "OPEN", Draft: true, Base: "release", Head: "feat", Author: "ada", HeadOwner: "o"},
		}}
	bs, err := h.ForgeBranchStatus(context.Background(), &hostapi.ForgeServiceBranchStatusRequest{Target: target, Branch: "feat"})
	if err != nil {
		t.Fatal(err)
	}
	if bs.GetPrNumber() != 42 || len(bs.GetPrs()) != 2 || bs.GetPrs()[0].GetNumber() != 42 || bs.GetPrs()[1].GetNumber() != 45 {
		t.Fatalf("branch status = %+v; want #42 first of [42 45]", bs)
	}
	if p := bs.GetPrs()[0]; p.GetReview() != hostapi.ReviewDecision_REVIEW_DECISION_CHANGES_REQUESTED || !p.GetFork() || p.GetHeadOwner() != "me" || p.GetUrl() == "" {
		t.Fatalf("first = %+v", p)
	}
	if p := bs.GetPrs()[1]; !p.GetDraft() || p.GetBase() != "release" {
		t.Fatalf("second = %+v", p)
	}

	branch = &ForgeBranch{Forge: "github", HasPR: true, PRNumber: 7, PRTitle: "Only", PRState: "OPEN"}
	bs, err = h.ForgeBranchStatus(context.Background(), &hostapi.ForgeServiceBranchStatusRequest{Target: target, Branch: "feat"})
	if err != nil {
		t.Fatal(err)
	}
	if len(bs.GetPrs()) != 1 || bs.GetPrs()[0].GetNumber() != 7 || bs.GetPrs()[0].GetTitle() != "Only" {
		t.Fatalf("prs = %+v; want the one picked", bs.GetPrs())
	}
}

func TestGitDraftTextRequiresLocalGesture(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	remoteTarget := GitTarget{Node: "peer-1", Path: "/srv/remote-repo"}
	fg.allowed[remoteTarget] = true
	var calls atomic.Int32
	var mu sync.Mutex
	var gotTarget GitTarget
	var gotReq GitDraftRequest
	fg.draftFn = func(_ context.Context, target GitTarget, req GitDraftRequest) (*GitDraftResult, error) {
		calls.Add(1)
		mu.Lock()
		gotTarget = target
		gotReq = req
		mu.Unlock()
		if req.Kind == "pr" {
			return &GitDraftResult{
				Title:        "PR title",
				Body:         "PR body",
				Model:        "gpt-4o-mini",
				Available:    true,
				ResolvedBase: "main",
			}, nil
		}
		return &GitDraftResult{
			Title:     "feat: draft commit",
			Model:     "gpt-4o-mini",
			Available: true,
		}, nil
	}

	r := startRig(t, Config{Limits: testLimits, Git: fg})
	r.write("draftplug", map[string]string{
		"plugin.toml": manifest("draftplug", []string{"git:read"}, `
[[contributes.block]]
id = "panel"
title = "Draft Panel"
scope = "folder"
`),
		"main.js": `export default {
  activate(mako) {
    mako.blocks.register("panel", {
      state: { loadErr: "", last: "" },
      async load(state, ctx) {
        try {
          await ctx.git.draftText({ kind: "commit" });
          state.loadErr = "unexpected-ok";
        } catch (e) {
          state.loadErr = String(e.message || e);
        }
      },
      render(state, ui) {
        return ui.column([
          ui.text("loadErr=" + state.loadErr),
          ui.text("last=" + state.last),
          ui.button("DraftCommit").onTap("draftCommit"),
          ui.button("DraftPR").onTap("draftPR"),
        ]);
      },
      on: {
        async draftCommit(state, ctx) {
          const res = await ctx.git.draftText({ kind: "commit", paths: ["a.go"], amend: true });
          state.last = res.title + ":" + res.model;
        },
        async draftPR(state, ctx) {
          const res = await ctx.git.draftText({ kind: "pr", base: "" });
          state.last = res.title + ":" + res.resolvedBase;
        },
      },
    });
  },
};`,
	})
	r.state("draftplug", protocol.PluginWaiting)
	r.grant("draftplug")

	scopeKey := protocol.FolderScope(remoteTarget.Node, remoteTarget.Path)
	w := r.watchScopedView("plugin:draftplug/panel", scopeKey, "en", View{})
	tree := w.until("loaded", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "gesture required")
	})
	if calls.Load() != 0 {
		t.Fatalf("expected 0 draft calls during load, got %d", calls.Load())
	}

	commitBtn := find(tree, "DraftCommit")
	prBtn := find(tree, "DraftPR")
	if commitBtn == nil || prBtn == nil {
		t.Fatal("missing DraftCommit or DraftPR buttons")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Peer-originated panel event must be denied so remote peers cannot spend local key.
	if _, err := r.m.Event(WithPeerOrigin(ctx), &protocol.BlockEvent{
		Block: "plugin:draftplug/panel", Scope: scopeKey, Node: commitBtn.GetId(), Kind: "tap",
	}); err == nil || !strings.Contains(err.Error(), "gesture required") {
		t.Fatalf("peer-originated draftText err = %v; want local user gesture error", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 draft calls after peer event, got %d", calls.Load())
	}

	// Local-originated panel event targeting a remote repo must succeed and forward paths/amend.
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{
		Block: "plugin:draftplug/panel", Scope: scopeKey, Node: commitBtn.GetId(), Kind: "tap",
	}); err != nil {
		t.Fatalf("local DraftCommit event failed: %v", err)
	}
	w.until("commit draft", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "last=feat: draft commit:gpt-4o-mini")
	})
	mu.Lock()
	if gotTarget != remoteTarget || gotReq.Kind != "commit" || !gotReq.Amend || len(gotReq.Paths) != 1 || gotReq.Paths[0] != "a.go" {
		t.Fatalf("gotTarget=%+v gotReq=%+v", gotTarget, gotReq)
	}
	mu.Unlock()

	// PR draft returns resolvedBase back through Host API.
	if _, err := r.m.Event(ctx, &protocol.BlockEvent{
		Block: "plugin:draftplug/panel", Scope: scopeKey, Node: prBtn.GetId(), Kind: "tap",
	}); err != nil {
		t.Fatalf("local DraftPR event failed: %v", err)
	}
	w.until("pr draft", func(tr *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(tr, "last=PR title:main")
	})
}

func TestGitHostStatusWorktreesAndNewRunOps(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	target := GitTarget{Path: "/repo"}
	fg.allowed[target] = true
	fg.statusFn = func(_ context.Context, _ GitTarget, _ string) (*protocol.GitChanges, error) {
		return &protocol.GitChanges{
			Root:   "/repo",
			Branch: "main",
			Worktrees: []*protocol.GitWorktreeListEntry{
				{Path: "/repo", Branch: "main", Head: "abc1234", Main: true},
				{Path: "/repo.worktrees/feat", Branch: "feat", Head: "def5678", Dirty: true, Locked: true},
			},
		}, nil
	}
	var gotRuns []*protocol.GitRun
	var mu sync.Mutex
	fg.runFn = func(_ context.Context, _ GitTarget, r *protocol.GitRun, _ bool) (string, error) {
		mu.Lock()
		gotRuns = append(gotRuns, r)
		mu.Unlock()
		return "ok", nil
	}

	p, _ := newJobTestPlugin(t, Config{Git: fg})
	h := &host{p}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	defer revoke()

	st, err := h.GitStatus(ctx, &hostapi.GitServiceStatusRequest{Target: &hostapi.GitTarget{Path: "/repo"}})
	if err != nil {
		t.Fatalf("GitStatus: %v", err)
	}
	if len(st.GetWorktrees()) != 2 || !st.GetWorktrees()[0].GetMain() || !st.GetWorktrees()[1].GetDirty() || !st.GetWorktrees()[1].GetLocked() {
		t.Fatalf("Worktrees = %+v", st.GetWorktrees())
	}

	// Reject malformed reset and resolve_conflict requests upfront.
	for _, bad := range []*hostapi.GitServiceRunRequest{
		{Target: &hostapi.GitTarget{Path: "/repo"}, Op: hostapi.GitOperation_GIT_OPERATION_RESET, Commit: "HEAD~1"},
		{Target: &hostapi.GitTarget{Path: "/repo"}, Op: hostapi.GitOperation_GIT_OPERATION_RESET, Commit: "HEAD~2", ResetMode: hostapi.GitResetMode_GIT_RESET_MODE_SOFT.Enum()},
		{Target: &hostapi.GitTarget{Path: "/repo"}, Op: hostapi.GitOperation_GIT_OPERATION_RESOLVE_CONFLICT, Paths: []string{"a.txt"}},
		{Target: &hostapi.GitTarget{Path: "/repo"}, Op: hostapi.GitOperation_GIT_OPERATION_RESOLVE_CONFLICT, ConflictSide: hostapi.GitConflictSide_GIT_CONFLICT_SIDE_OURS.Enum()},
	} {
		if _, err := h.GitRun(ctx, bad); err == nil {
			t.Errorf("GitRun accepted malformed request: %+v", bad)
		}
	}

	// Valid reset and resolve_conflict requests forward correctly.
	if _, err := h.GitRun(ctx, &hostapi.GitServiceRunRequest{
		Target:    &hostapi.GitTarget{Path: "/repo"},
		Op:        hostapi.GitOperation_GIT_OPERATION_RESET,
		Commit:    "HEAD~1",
		ResetMode: hostapi.GitResetMode_GIT_RESET_MODE_SOFT.Enum(),
	}); err != nil {
		t.Fatalf("GitRun reset: %v", err)
	}
	if _, err := h.GitRun(ctx, &hostapi.GitServiceRunRequest{
		Target:       &hostapi.GitTarget{Path: "/repo"},
		Op:           hostapi.GitOperation_GIT_OPERATION_RESOLVE_CONFLICT,
		Paths:        []string{"conflict.txt"},
		ConflictSide: hostapi.GitConflictSide_GIT_CONFLICT_SIDE_THEIRS.Enum(),
	}); err != nil {
		t.Fatalf("GitRun resolve_conflict: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(gotRuns)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotRuns) != 2 {
		t.Fatalf("got %d runs, want 2", len(gotRuns))
	}
	var sawReset, sawResolve bool
	for _, r := range gotRuns {
		if r.GetOp() == protocol.GitOpReset && r.GetCommit() == "HEAD~1" && r.GetResetMode() == protocol.GitResetSoft {
			sawReset = true
		}
		if r.GetOp() == protocol.GitOpResolveConflict && r.GetConflictSide() == protocol.GitConflictTheirs && len(r.GetPaths()) == 1 {
			sawResolve = true
		}
	}
	if !sawReset || !sawResolve {
		t.Fatalf("runs = %+v, want reset and resolve_conflict", gotRuns)
	}
}

func TestGitReadsClampToWallBudgetEvenWhenHostIgnoresCancel(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)

	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	fg.statusFn = func(context.Context, GitTarget, string) (*protocol.GitChanges, error) {
		<-release // ignore ctx cancellation, e.g. go-git wt.Status or stalled remote RPC
		return &protocol.GitChanges{Root: "/repo"}, nil
	}
	fg.logFn = func(context.Context, GitTarget, int, string) (*protocol.GitHistory, error) {
		<-release
		return &protocol.GitHistory{}, nil
	}
	fg.showFn = func(context.Context, GitTarget, string) (*protocol.GitCommitInfo, error) {
		<-release
		return &protocol.GitCommitInfo{}, nil
	}

	p, _ := newJobTestPlugin(t, Config{Git: fg})
	h := &host{p}

	b := newBudget(t.Context(), 5*time.Second, 320*time.Millisecond)
	defer b.release()
	ctx, revoke := p.bindInvocation(b, invocationContext{Gesture: true})
	defer revoke()

	// GitStatus must time out cleanly inside the wall headroom before errWall fires.
	_, err := h.GitStatus(ctx, &hostapi.GitServiceStatusRequest{Target: &hostapi.GitTarget{Path: "/repo"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GitStatus err = %v, want context.DeadlineExceeded", err)
	}
	if over := b.exceeded(); over != nil {
		t.Fatalf("GitStatus tripped budget limit: %v", over)
	}

	// Subsequent chained calls (GitHistory, GitShowCommit) inside the remaining
	// headroom fail fast immediately without tripping errWall.
	if _, err := h.GitHistory(ctx, &hostapi.GitServiceHistoryRequest{Target: &hostapi.GitTarget{Path: "/repo"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("chained GitHistory err = %v, want context.DeadlineExceeded", err)
	}
	if _, err := h.GitShowCommit(ctx, &hostapi.GitServiceShowCommitRequest{Target: &hostapi.GitTarget{Path: "/repo"}, Hash: "abc1234"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("chained GitShowCommit err = %v, want context.DeadlineExceeded", err)
	}
	if over := b.exceeded(); over != nil {
		t.Fatalf("chained git reads tripped budget limit: %v", over)
	}
}

type fakeSnapshotGitHost struct {
	*fakeGitHost
	snapshotCalls atomic.Int32
	snapshotFn    func(ctx context.Context, t GitTarget, req *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error)
	scopedFn      func(ctx context.Context, t GitTarget, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error)
	logBaseFn     func(ctx context.Context, t GitTarget, max int, known, base string) (*protocol.GitHistory, error)
}

func (*fakeSnapshotGitHost) WatchesWorkTree() bool { return true }

func (f *fakeSnapshotGitHost) Snapshot(ctx context.Context, t GitTarget, req *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error) {
	f.snapshotCalls.Add(1)
	if f.snapshotFn != nil {
		return f.snapshotFn(ctx, t, req)
	}
	return &protocol.GitSnapshotResult{
		Status: &protocol.GitChanges{
			Root:   t.Path,
			Branch: "main",
			Files:  []*protocol.GitFile{{Path: "snap.go", Status: "modified", Added: 3}},
		},
		History: &protocol.GitHistory{
			Current:     "snap123",
			Fingerprint: "snap-fp",
			Commits:     []*protocol.GitCommit{{Hash: "snap123", Subject: "Snapshot commit"}},
		},
	}, nil
}

func (f *fakeSnapshotGitHost) ScopedChanges(ctx context.Context, t GitTarget, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	if f.scopedFn != nil {
		return f.scopedFn(ctx, t, req)
	}
	return &protocol.GitScopedChangesResult{
		Root:         t.Path,
		Branch:       "feat",
		DiffScope:    req.GetDiffScope(),
		ResolvedBase: "main",
		Files:        []*protocol.GitFile{{Path: "scoped.go", Status: "added", Added: 7}},
	}, nil
}

func (f *fakeSnapshotGitHost) LogWithBase(ctx context.Context, t GitTarget, max int, known, base string) (*protocol.GitHistory, error) {
	if f.logBaseFn != nil {
		return f.logBaseFn(ctx, t, max, known, base)
	}
	return &protocol.GitHistory{
		Current:      "bc123",
		ResolvedBase: base,
		Commits:      []*protocol.GitCommit{{Hash: "bc123", Subject: "Branch commit"}},
	}, nil
}

func TestGitSnapshotFastPathCacheAndPartialErrors(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	sg := &fakeSnapshotGitHost{fakeGitHost: fg}
	sg.snapshotFn = func(_ context.Context, target GitTarget, req *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error) {
		res := &protocol.GitSnapshotResult{
			Status: &protocol.GitChanges{
				Root:   target.Path,
				Branch: "feat/snap",
				Files:  []*protocol.GitFile{{Path: "snap.go", Status: "modified", Added: 2}},
			},
		}
		if req.GetIncludeHistory() {
			res.History = &protocol.GitHistory{
				Current:     "h1",
				Fingerprint: "fp-snap-1",
				Commits:     []*protocol.GitCommit{{Hash: "h1", Subject: "First"}},
			}
		}
		if req.GetDiffScope() == protocol.DiffScopeBranch {
			res.ScopedError = "branch base missing"
		}
		return res, nil
	}

	p, _ := newJobTestPlugin(t, Config{Git: sg})
	p.gitWatchMu.Lock()
	p.gitWatches = map[gitWatchKey]*watcherSubscription{
		{instanceKey: "inst", node: protocol.LocalScopeNode, path: "/repo"}: {started: time.Now().Add(-5 * time.Second)},
	}
	p.gitWatchMu.Unlock()
	h := &host{p}
	b := newBudget(t.Context(), 5*time.Second, 5*time.Second)
	defer b.release()
	ctx, revoke := p.bindInvocation(b, invocationContext{Gesture: true})
	defer revoke()

	// 1. Single bundled Snapshot call returns status + history and preserves partial ScopedError.
	branchScope := hostapi.DiffScope_DIFF_SCOPE_BRANCH
	resp, err := h.GitSnapshot(ctx, &hostapi.GitServiceSnapshotRequest{
		Target:         &hostapi.GitTarget{Path: "/repo"},
		IncludeHistory: true,
		HistoryMax:     100,
		DiffScope:      &branchScope,
		ScopeBase:      "main",
	})
	if err != nil {
		t.Fatalf("GitSnapshot: %v", err)
	}
	if sg.snapshotCalls.Load() != 1 {
		t.Fatalf("snapshotCalls = %d, want 1", sg.snapshotCalls.Load())
	}
	if resp.GetStatus().GetBranch() != "feat/snap" || len(resp.GetHistory().GetCommits()) != 1 {
		t.Fatalf("unexpected snapshot status/history: %+v", resp)
	}
	if resp.GetScopedError() != "branch base missing" {
		t.Fatalf("scopedError = %q, want 'branch base missing'", resp.GetScopedError())
	}

	// 2. Second non-fresh call with known fingerprint hits gitCache with 0 backend calls.
	cached, err := h.GitSnapshot(ctx, &hostapi.GitServiceSnapshotRequest{
		Target:         &hostapi.GitTarget{Path: "/repo"},
		IncludeHistory: true,
		HistoryMax:     100,
		HistoryKnown:   "fp-snap-1",
	})
	if err != nil {
		t.Fatalf("cached GitSnapshot: %v", err)
	}
	if sg.snapshotCalls.Load() != 1 {
		t.Fatalf("cached snapshot hit backend: snapshotCalls = %d, want 1", sg.snapshotCalls.Load())
	}
	if cached.GetStatus().GetBranch() != "feat/snap" || !cached.GetHistory().GetUnchanged() {
		t.Fatalf("unexpected cached snapshot: %+v", cached)
	}

	// 3. Fresh=true bypasses cache and calls Snapshot again.
	if _, err := h.GitSnapshot(ctx, &hostapi.GitServiceSnapshotRequest{
		Target: &hostapi.GitTarget{Path: "/repo"},
		Fresh:  true,
	}); err != nil {
		t.Fatalf("fresh GitSnapshot: %v", err)
	}
	if sg.snapshotCalls.Load() != 2 {
		t.Fatalf("fresh snapshotCalls = %d, want 2", sg.snapshotCalls.Load())
	}

	// 4. Combining DiffScope + IncludeBranchCommits falls back cleanly and returns both.
	both, err := h.GitSnapshot(ctx, &hostapi.GitServiceSnapshotRequest{
		Target:               &hostapi.GitTarget{Path: "/repo"},
		Fresh:                true,
		DiffScope:            &branchScope,
		ScopeBase:            "main",
		IncludeBranchCommits: true,
	})
	if err != nil {
		t.Fatalf("combined GitSnapshot: %v", err)
	}
	if both.GetScoped().GetResolvedBase() != "main" || len(both.GetBranchCommits().GetCommits()) != 1 {
		t.Fatalf("combined snapshot missing sections: scoped=%+v branchCommits=%+v", both.GetScoped(), both.GetBranchCommits())
	}
}

func TestGitSnapshotFallbackAndWallBudgetClamp(t *testing.T) {
	t.Parallel()
	// Plain GitHost (without GitSnapshotHost): runs Status + Log in parallel and isolates partial errors.
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	fg.logFn = func(context.Context, GitTarget, int, string) (*protocol.GitHistory, error) {
		return nil, errors.New("history unavailable")
	}

	p, _ := newJobTestPlugin(t, Config{Git: fg})
	h := &host{p}
	b := newBudget(t.Context(), 5*time.Second, 5*time.Second)
	defer b.release()
	ctx, revoke := p.bindInvocation(b, invocationContext{Gesture: true})
	defer revoke()

	resp, err := h.GitSnapshot(ctx, &hostapi.GitServiceSnapshotRequest{
		Target:         &hostapi.GitTarget{Path: "/repo"},
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("fallback GitSnapshot: %v", err)
	}
	if resp.GetStatus().GetBranch() != "main" {
		t.Fatalf("fallback status = %+v, want branch=main", resp.GetStatus())
	}
	if !strings.Contains(resp.GetHistoryError(), "history unavailable") {
		t.Fatalf("fallback historyError = %q, want 'history unavailable'", resp.GetHistoryError())
	}

	// Hanging GitSnapshotHost must clamp cleanly inside Limits.Wall without tripping errWall.
	release := make(chan struct{})
	defer close(release)
	hg := &fakeSnapshotGitHost{
		fakeGitHost: fg,
		snapshotFn: func(context.Context, GitTarget, *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error) {
			<-release
			return &protocol.GitSnapshotResult{}, nil
		},
	}
	p2, _ := newJobTestPlugin(t, Config{Git: hg})
	h2 := &host{p2}
	b2 := newBudget(t.Context(), 5*time.Second, 320*time.Millisecond)
	defer b2.release()
	ctx2, revoke2 := p2.bindInvocation(b2, invocationContext{Gesture: true})
	defer revoke2()

	if _, err := h2.GitSnapshot(ctx2, &hostapi.GitServiceSnapshotRequest{
		Target:         &hostapi.GitTarget{Path: "/repo"},
		IncludeHistory: true,
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hanging GitSnapshot err = %v, want context.DeadlineExceeded", err)
	}
	if over := b2.exceeded(); over != nil {
		t.Fatalf("hanging GitSnapshot tripped budget limit: %v", over)
	}
}
