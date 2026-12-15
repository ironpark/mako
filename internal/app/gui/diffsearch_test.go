package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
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
	if !signal.Peek(m.overlays.FindOpen) || signal.Peek(m.diffSearch.Open) {
		t.Fatalf("on session tab: FindOpen=%v diffSearch.Open=%v, want true/false", signal.Peek(m.overlays.FindOpen), signal.Peek(m.diffSearch.Open))
	}
	signal.Set(m.overlays.FindOpen, false)

	// 2. On a native diff tab, Cmd+F opens workspace-level diff search, NOT session find.
	root := fileRoot{Node: "n1", Path: "/repo"}
	f1 := &protocol.GitFile{Path: "a.go", Status: protocol.GitModified}
	m.openDiffFrom(diffTab{Root: root, Repo: "/repo", Scope: protocol.DiffScopeUncommitted}, f1, true)
	m.openFind()
	if signal.Peek(m.overlays.FindOpen) || !signal.Peek(m.diffSearch.Open) {
		t.Fatalf("on diff tab: FindOpen=%v diffSearch.Open=%v, want false/true", signal.Peek(m.overlays.FindOpen), signal.Peek(m.diffSearch.Open))
	}

	// 3. Stepping across files reuses the preview diff tab without closing or resetting search state.
	signal.Set(m.diffSearch.Query, "needle")
	signal.Set(m.diffSearch.Result, diffSearchSnapshot{
		Target:   signal.Peek(m.diffSearch.Target),
		Query:    "needle",
		Complete: true,
		Matches: []*protocol.GitDiffSearchMatch{
			{Path: "a.go", Status: protocol.GitModified, Op: "+", NewLine: 5, Text: "needle one"},
			{Path: "b.go", Status: protocol.GitAdded, Op: "+", NewLine: 12, Text: "needle two"},
			{Path: "big.lock", Status: protocol.GitModified, Op: "+", NewLine: 2500, Text: "needle drawer", DrawerOnly: true},
		},
		TotalFiles: 3,
		ActiveIdx:  0,
	})

	m.stepDiffSearch(1)
	if got := signal.Peek(m.diffSearch.Result).ActiveIdx; got != 1 {
		t.Fatalf("ActiveIdx = %d, want 1", got)
	}
	if !signal.Peek(m.diffSearch.Open) {
		t.Fatal("diffSearch closed while stepping across files")
	}
	if sel := m.layout.peekActiveTab(); !strings.HasSuffix(sel, "b.go") {
		t.Fatalf("stepDiffSearch(1) selected %q, want b.go preview tab", sel)
	}
	if len(m.layout.peekTabs()) != 2 { // sess-1 + reused preview diff tab
		t.Fatalf("expected preview tab reuse (2 tabs), got %q", m.layout.peekTabs())
	}

	// Stepping onto a drawer_only match advances ActiveIdx without replacing the open tab.
	m.stepDiffSearch(1)
	if got := signal.Peek(m.diffSearch.Result).ActiveIdx; got != 2 {
		t.Fatalf("ActiveIdx = %d, want 2", got)
	}
	if sel := m.layout.peekActiveTab(); !strings.HasSuffix(sel, "b.go") {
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
	if !signal.Peek(m.diffSearch.Open) {
		t.Fatal("search_diff intent did not open diffSearch")
	}
	tgt := signal.Peek(m.diffSearch.Target)
	// Symbolic latest_turn targets keep SessionID and leave Checkpoint empty so
	// a failed capture on the current turn never falls back to a prior SHA.
	if tgt.Scope != protocol.DiffScopeLatestTurn || tgt.SessionID != "s-99" || tgt.Checkpoint != "" {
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

func TestDiffSearchRegressionsRevisionRetargetSpaceAndScrollPrune(t *testing.T) {
	m := newModel(config.Default(), "")

	// P1 #11: supportsDiffScopes uses nodeSupportsRevision (rejects unknown / older-revision self or peer).
	if m.supportsDiffScopes("") {
		t.Fatal("supportsDiffScopes should return false when Conn.Self is nil")
	}
	signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Id: "local", Revision: protocol.RevisionDiffScopes - 1}})
	if m.supportsDiffScopes("") {
		t.Fatal("supportsDiffScopes should return false when local daemon predates RevisionDiffScopes")
	}
	signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Id: "local", Revision: protocol.RevisionDiffScopes}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "peer-old", Revision: protocol.RevisionDiffScopes - 1},
		{Id: "peer-new", Revision: protocol.RevisionDiffScopes},
	})
	if !m.supportsDiffScopes("") || !m.supportsDiffScopes("peer-new") || m.supportsDiffScopes("peer-old") || m.supportsDiffScopes("unknown-node") {
		t.Fatal("supportsDiffScopes did not match nodeSupportsRevision semantics")
	}

	// P2 #7: Pinned checkpoint tab preserves Checkpoint in diffGroup; symbolic session tab keeps Checkpoint empty in diffGroup.
	pinned := diffTab{
		Root:       fileRoot{Node: "local", Path: "/repo"},
		Repo:       "/repo",
		Scope:      protocol.DiffScopeLatestTurn,
		Checkpoint: "1111111111111111111111111111111111111111",
		File:       &protocol.GitFile{Path: "a.go"},
	}
	symbolic := diffTab{
		Root:       fileRoot{Node: "local", Path: "/repo"},
		Repo:       "/repo",
		Scope:      protocol.DiffScopeLatestTurn,
		SessionID:  "s1",
		Checkpoint: "2222222222222222222222222222222222222222",
		File:       &protocol.GitFile{Path: "a.go"},
	}
	if pinned.group().Checkpoint != "1111111111111111111111111111111111111111" {
		t.Fatalf("pinned group lost checkpoint: %+v", pinned.group())
	}
	if symbolic.group().Checkpoint != "" || symbolic.group().SessionID != "s1" {
		t.Fatalf("symbolic group should not pin checkpoint: %+v", symbolic.group())
	}

	// P2 #6 & P2 #16: Literal whitespace preserved; retarget immediately clears old matches;
	// closing while loading marks incomplete so reopen restarts.
	t1 := diffSearchTarget{Root: fileRoot{Node: "local", Path: "/repoA"}, Repo: "/repoA", Scope: protocol.DiffScopeUncommitted}
	t2 := diffSearchTarget{Root: fileRoot{Node: "local", Path: "/repoB"}, Repo: "/repoB", Scope: protocol.DiffScopeBranch, Base: "main"}
	m.openDiffSearchTarget(t1)
	signal.Set(m.diffSearch.Query, "  indented  ")
	signal.Set(m.diffSearch.Result, diffSearchSnapshot{
		Target:    t1,
		Query:     "  indented  ",
		Complete:  true,
		Matches:   []*protocol.GitDiffSearchMatch{{Path: "old.go", Op: "+", NewLine: 1, Text: "  indented  "}},
		ActiveIdx: 0,
	})
	m.openDiffSearchTarget(t2)
	afterRetarget := signal.Peek(m.diffSearch.Result)
	if len(afterRetarget.Matches) != 0 || afterRetarget.Target != t2 {
		t.Fatalf("retarget retained stale matches: %+v", afterRetarget)
	}
	// Closing while Loading marks Complete=false so reopen triggers restart.
	signal.Set(m.diffSearch.Result, diffSearchSnapshot{Target: t2, Query: "  indented  ", Loading: true, Complete: false, ActiveIdx: -1})
	m.closeDiffSearch()
	if signal.Peek(m.diffSearch.Result).Loading || signal.Peek(m.diffSearch.Result).Complete {
		t.Fatalf("expected closed in-flight snapshot to have Loading=false Complete=false, got %+v", signal.Peek(m.diffSearch.Result))
	}

	// P1 #4: Disabled group reload clears symbolic checkpoint & search matches and surfaces error.
	m.openDiffSearchTarget(diffSearchTarget{
		Root:      fileRoot{Node: "local", Path: "/repo"},
		Repo:      "/repo",
		Scope:     protocol.DiffScopeLatestTurn,
		SessionID: "s1",
	})
	signal.Set(m.diffSearch.Result, diffSearchSnapshot{
		Target:    signal.Peek(m.diffSearch.Target),
		Query:     "foo",
		Complete:  true,
		Matches:   []*protocol.GitDiffSearchMatch{{Path: "a.go"}},
		ActiveIdx: 0,
	})
	m.diffSearchGroupReloaded(symbolic.group(), "", "No checkpoint was captured for the current turn.")
	if res := signal.Peek(m.diffSearch.Result); len(res.Matches) != 0 || res.Err == "" {
		t.Fatalf("expected disabled reload to clear matches and set Err, got %+v", res)
	}

	// P2 #9: Preview tab replacement drops replaced scroll controller.
	m.openDiffFrom(diffTab{Root: fileRoot{Node: "local", Path: "/repo"}, Repo: "/repo"}, &protocol.GitFile{Path: "one.go"}, true)
	id1 := diffTabID("local", "/repo", protocol.DiffScopeUncommitted, "one.go")
	_ = m.diffSearch.scrollFor(id1)
	m.openDiffFrom(diffTab{Root: fileRoot{Node: "local", Path: "/repo"}, Repo: "/repo"}, &protocol.GitFile{Path: "two.go"}, true)
	if _, stillThere := m.diffSearch.scrolls[id1]; stillThere {
		t.Fatal("preview tab replacement retained obsolete scroll controller")
	}

	// P2 #8: Space-window search_diff binds overlay ownership to sw and hides main overlay;
	// opening session Find closes diff search.
	sw := &spaceWindowState{spaceID: "space-42", context: ggui.State(""), scope: ggui.State(scopeKey{}), focusGroup: ggui.State(0)}
	m.openDiffSearchTargetIn(sw, t1)
	if signal.Peek(m.diffSearch.Owner) != "space-42" || m.diffSearch.ownerSW != sw {
		t.Fatalf("expected Space window ownership space-42, got %q", signal.Peek(m.diffSearch.Owner))
	}
	signal.Set(m.layout.Selected, "sess-1")
	m.openFind()
	if signal.Peek(m.diffSearch.Open) {
		t.Fatal("opening session Find should close diff search overlay")
	}

	// P1 #14: Linear-time diffTextHighlighted on a long minified line with repeated hits.
	longLine := strings.Repeat("a ", 50_000)
	_ = diffTextHighlighted(&protocol.DiffLine{Op: "+", New: 1, Text: longLine}, wordSpan{}, diffMode{}, ggui.TextStyle{}, "+", "a", false)
}
