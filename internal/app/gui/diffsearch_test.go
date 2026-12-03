package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDiffTabWorkTreeAndSymbolicScopeKeys(t *testing.T) {
	root := fileRoot{Node: "n1", Path: "/repo"}

	uncom := diffTab{Root: root, Repo: "/repo"}
	turn := diffTab{Root: root, Repo: "/repo", Scope: protocol.DiffScopeLatestTurn, SessionID: "s1", Checkpoint: "aaa1111"}
	turnNext := diffTab{Root: root, Repo: "/repo", Scope: protocol.DiffScopeLatestTurn, SessionID: "s1", Checkpoint: "bbb2222"}
	commit := diffTab{Root: root, Repo: "/repo", Scope: protocol.DiffScopeCommit, Commit: "abc1234"}
	branch := diffTab{Root: root, Repo: "/repo", Scope: protocol.DiffScopeBranch, Base: "origin/main"}
	pr := diffTab{Root: root, Repo: "/repo", Pull: 42, Commit: "def5678"}

	// Discard Hunk is ONLY permitted for uncommitted workTree().
	if !uncom.workTree() {
		t.Fatal("uncommitted diffTab must have workTree() == true")
	}
	for name, dt := range map[string]diffTab{
		"latest_turn": turn,
		"commit":      commit,
		"branch":      branch,
		"pr":          pr,
	} {
		if dt.workTree() {
			t.Errorf("%s diffTab must have workTree() == false", name)
		}
	}

	// Symbolic turn:<sessionID> key keeps the same tab ID across new turn checkpoints!
	if turn.against() != "turn:s1" {
		t.Fatalf("turn.against() = %q, want turn:s1", turn.against())
	}
	if turn.against() != turnNext.against() {
		t.Fatalf("turn key changed across checkpoints: %q vs %q", turn.against(), turnNext.against())
	}
	if commit.against() != "commit:abc1234" {
		t.Fatalf("commit.against() = %q", commit.against())
	}
	if branch.against() != "branch:origin/main" {
		t.Fatalf("branch.against() = %q", branch.against())
	}
}

func TestCmdFRoutingAndWorkspaceDiffSearchNavigation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "127.0.0.1:1")
	m.post = func(fn func()) { fn() }

	// 1. On a session tab, Cmd+F (openFind) opens session find, NOT diff search.
	m.showTab("sess-1")
	m.openFind()
	if !ggui.Peek(m.FindOpen) || ggui.Peek(m.diffSearch.Open) {
		t.Fatalf("on session tab: FindOpen=%v diffSearch.Open=%v, want true/false", ggui.Peek(m.FindOpen), ggui.Peek(m.diffSearch.Open))
	}
	m.FindOpen.Set(false)

	// 2. On a native diff tab, Cmd+F opens workspace-level diff search, NOT session find.
	root := fileRoot{Node: "n1", Path: "/repo"}
	f1 := &protocol.GitFile{Path: "a.go", Status: protocol.GitModified}
	m.openDiffFrom(diffTab{Root: root, Repo: "/repo", Scope: protocol.DiffScopeUncommitted}, f1, true)
	m.openFind()
	if ggui.Peek(m.FindOpen) || !ggui.Peek(m.diffSearch.Open) {
		t.Fatalf("on diff tab: FindOpen=%v diffSearch.Open=%v, want false/true", ggui.Peek(m.FindOpen), ggui.Peek(m.diffSearch.Open))
	}

	// 3. Stepping across files reuses the preview diff tab without closing or resetting search state.
	m.diffSearch.Query.Set("needle")
	m.diffSearch.Result.Set(diffSearchSnapshot{
		Query: "needle",
		Matches: []*protocol.GitDiffSearchMatch{
			{Path: "a.go", Status: protocol.GitModified, Op: "+", NewLine: 5, Text: "needle one"},
			{Path: "b.go", Status: protocol.GitAdded, Op: "+", NewLine: 12, Text: "needle two"},
			{Path: "big.lock", Status: protocol.GitModified, Op: "+", NewLine: 2500, Text: "needle drawer", DrawerOnly: true},
		},
		TotalFiles: 3,
		ActiveIdx:  0,
	})

	m.stepDiffSearch(1)
	if got := ggui.Peek(m.diffSearch.Result).ActiveIdx; got != 1 {
		t.Fatalf("ActiveIdx = %d, want 1", got)
	}
	if !ggui.Peek(m.diffSearch.Open) {
		t.Fatal("diffSearch closed while stepping across files")
	}
	if sel := ggui.Peek(m.Selected); !strings.HasSuffix(sel, "b.go") {
		t.Fatalf("stepDiffSearch(1) selected %q, want b.go preview tab", sel)
	}
	if len(ggui.Peek(m.Tabs)) != 2 { // sess-1 + reused preview diff tab
		t.Fatalf("expected preview tab reuse (2 tabs), got %q", ggui.Peek(m.Tabs))
	}

	// Stepping onto a drawer_only match advances ActiveIdx without replacing the open tab.
	m.stepDiffSearch(1)
	if got := ggui.Peek(m.diffSearch.Result).ActiveIdx; got != 2 {
		t.Fatalf("ActiveIdx = %d, want 2", got)
	}
	if sel := ggui.Peek(m.Selected); !strings.HasSuffix(sel, "b.go") {
		t.Fatalf("drawer_only match unexpectedly navigated away from b.go to %q", sel)
	}

	// 4. search_diff PluginOpen intent opens/retargets workspace diff search cleanly.
	m.closeDiffSearch()
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:       "search_diff",
		Node:       "n1",
		Folder:     "/repo",
		Repo:       "/repo",
		DiffScope:  protocol.DiffScopeLatestTurn,
		SessionId:  "s-99",
		Checkpoint: "deadbeef1234",
	})
	if !ggui.Peek(m.diffSearch.Open) {
		t.Fatal("search_diff intent did not open diffSearch")
	}
	tgt := ggui.Peek(m.diffSearch.Target)
	if tgt.Scope != protocol.DiffScopeLatestTurn || tgt.SessionID != "s-99" || tgt.Checkpoint != "deadbeef1234" {
		t.Fatalf("unexpected diffSearch target after intent: %+v", tgt)
	}
}

func TestFindDiffMatchLineAndSplitRowHighlighting(t *testing.T) {
	lines := []*protocol.DiffLine{
		{Op: "@", Text: "@@ -10,3 +10,3 @@"},
		{Op: " ", Old: 10, New: 10, Text: "\tctx line"},
		{Op: "-", Old: 11, Text: "\told Needle"},
		{Op: "+", New: 11, Text: "\tnew NEEDLE"},
		{Op: " ", Old: 12, New: 12, Text: "\tafter"},
	}

	// Exact (op, sideLine) match.
	if got := findDiffMatchLine(lines, &protocol.GitDiffSearchMatch{Op: "-", OldLine: 11}); got != 2 {
		t.Fatalf("exact '-' match = %d, want 2", got)
	}
	if got := findDiffMatchLine(lines, &protocol.GitDiffSearchMatch{Op: "+", NewLine: 11}); got != 3 {
		t.Fatalf("exact '+' match = %d, want 3", got)
	}
	// Fallback when op shifted: matches by newLine, then oldLine.
	if got := findDiffMatchLine(lines, &protocol.GitDiffSearchMatch{Op: "+", NewLine: 12}); got != 4 {
		t.Fatalf("fallback newLine = %d, want 4", got)
	}

	// Render unified and split modes with active search jump & highlight via EachKeyed + ScrollController.
	d := &protocol.Diff{Path: "x.go", Lines: lines}
	for _, split := range []bool{false, true} {
		scroll := newDiffScrollState()
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return diffRowsWithSearch(d, diffMode{Split: split}, noSel, func(int, bool) {}, func(int) ggui.Widget { return ggui.Widget(nil) }, diffRowSearchOpts{
				Query:       "needle",
				ActiveMatch: &protocol.GitDiffSearchMatch{Op: "+", NewLine: 11},
				JumpSeq:     1,
				Scroll:      scroll,
			})
		}, ggui.Sz(800, 400))
		p.Frame()
		p.Frame()
		sem := p.Semantics().String()
		if !strings.Contains(sem, "new NEEDLE") {
			t.Errorf("split=%v: expected rendered diff text containing 'new NEEDLE', got:\n%s", split, sem)
		}
		p.Close()
	}
}
