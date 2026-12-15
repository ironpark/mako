package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

func TestLayoutStateCommitTreeAndSplitRatio(t *testing.T) {
	l := newLayoutState(layoutdoc.Default(), builtinBlocks(), ggui.State(defaultPrefs()))

	rev0 := signal.Peek(l.wsRev)
	active := l.commitTree("space|proj", func(root *layoutNode) int {
		g := root.groups()[0]
		g.insert("t1", 0)
		g.insert("t2", 1)
		return g.ID
	}, func([]string) func(string) string {
		return func(string) string { return "" }
	})
	if active != "t2" {
		t.Fatalf("active = %q, want t2", active)
	}
	if got := l.peekActiveTab(); got != "t2" {
		t.Fatalf("peekActiveTab = %q, want t2", got)
	}
	if !l.hasTab("t1") || !l.hasTab("t2") || l.hasTab("missing") {
		t.Fatalf("hasTab unexpected for tabs %v", l.peekTabs())
	}
	if signal.Peek(l.wsRev) <= rev0 {
		t.Fatalf("wsRev did not increment after commitTree")
	}

	// Split and verify ratio update mutates cloned tree and bumps wsRev.
	l.commitTree("space|proj", func(root *layoutNode) int {
		root.remove("t2")
		root.split("t2", root.groups()[0].ID, dropRight)
		return root.groupOf("t2").ID
	}, func([]string) func(string) string {
		return func(string) string { return "" }
	})
	splitID := l.peekTree().ID
	revBefore := signal.Peek(l.wsRev)
	l.setSplitRatio(splitID, 0.35)
	if got := l.peekTree().Ratio; got != 0.35 {
		t.Fatalf("Ratio = %v, want 0.35", got)
	}
	if signal.Peek(l.wsRev) != revBefore+1 {
		t.Fatalf("wsRev = %d, want %d", signal.Peek(l.wsRev), revBefore+1)
	}
	// Idempotent ratio update does not bump wsRev.
	l.setSplitRatio(splitID, 0.35)
	if signal.Peek(l.wsRev) != revBefore+1 {
		t.Fatalf("idempotent setSplitRatio bumped wsRev to %d", signal.Peek(l.wsRev))
	}
}

func TestLayoutStateDragChipHintAndDoubleTap(t *testing.T) {
	l := newLayoutState(layoutdoc.Default(), builtinBlocks(), ggui.State(defaultPrefs()))

	l.holdChip("1\x00proj")
	if got := signal.Peek(l.ChipHeld); got != "1\x00proj" {
		t.Fatalf("ChipHeld = %q, want 1\\x00proj", got)
	}
	l.releaseChip("1\x00other")
	if got := signal.Peek(l.ChipHeld); got != "1\x00proj" {
		t.Fatalf("releaseChip for non-matching key cleared ChipHeld: %q", got)
	}

	ghost := &dragGhost{size: ggui.Sz(80, 24)}
	l.startTabDrag(tabDrag{ID: "s1"}, ghost)
	if !signal.Peek(l.Dragging) || signal.Peek(l.ChipHeld) != "" || signal.Peek(l.DragItem).ID != "s1" || signal.Peek(l.DragGhost) != ghost {
		t.Fatalf("startTabDrag left inconsistent state")
	}

	l.setTabHint(1, 2)
	if got := signal.Peek(l.TabHint); got != (tabHint{Group: 1, Index: 2}) {
		t.Fatalf("TabHint = %+v, want {1 2}", got)
	}
	l.clearTabHint(2) // wrong group: must not clear
	if got := signal.Peek(l.TabHint); got != (tabHint{Group: 1, Index: 2}) {
		t.Fatalf("clearTabHint(2) cleared group 1 hint: %+v", got)
	}
	l.clearTabHint(1)
	if got := signal.Peek(l.TabHint); got != (tabHint{}) {
		t.Fatalf("clearTabHint(1) did not clear hint: %+v", got)
	}

	l.endDrag()
	if signal.Peek(l.Dragging) || signal.Peek(l.DragItem).ID != "" || signal.Peek(l.DragGhost) != nil {
		t.Fatalf("endDrag did not reset drag state")
	}

	t0 := time.Unix(1000, 0)
	if l.tapTab("doc1", t0) {
		t.Fatal("first tap reported double-tap")
	}
	if !l.tapTab("doc1", t0.Add(doubleTap/2)) {
		t.Fatal("second tap within doubleTap did not report double-tap")
	}
	if l.tapTab("doc1", t0.Add(doubleTap*2)) {
		t.Fatal("tap after doubleTap window reported double-tap")
	}
	if l.tapTab("doc2", t0.Add(doubleTap*2+time.Millisecond)) {
		t.Fatal("tap on different tab reported double-tap")
	}
}

func TestLayoutStateParseWindowDocDedupsErrors(t *testing.T) {
	l := newLayoutState(layoutdoc.Default(), builtinBlocks(), ggui.State(defaultPrefs()))

	// Empty body matches initial winDocBody == "": unchanged.
	if _, changed, err := l.parseWindowDoc(""); changed || err != nil {
		t.Fatalf("parseWindowDoc(\"\") = changed:%v err:%v, want false nil", changed, err)
	}

	// First invalid JSON reports error and falls back to default doc.
	doc, changed, err := l.parseWindowDoc("{not-json")
	if !changed || err == nil || doc == nil {
		t.Fatalf("first bad doc: doc=%v changed=%v err=%v", doc, changed, err)
	}
	// Repeating identical body is a no-op.
	if _, changed, err := l.parseWindowDoc("{not-json"); changed || err != nil {
		t.Fatalf("repeat bad doc: changed=%v err=%v, want false nil", changed, err)
	}
	// Switching to empty and back to the same invalid body does not re-report the error.
	if _, changed, err := l.parseWindowDoc(""); !changed || err != nil {
		t.Fatalf("reset to default: changed=%v err=%v", changed, err)
	}
	if doc, changed, err := l.parseWindowDoc("{not-json"); !changed || err != nil || doc == nil {
		t.Fatalf("second encounter of same bad doc: doc=%v changed=%v err=%v", doc, changed, err)
	}
}

func TestLayoutStateTabEasePruneAndRekey(t *testing.T) {
	l := newLayoutState(layoutdoc.Default(), builtinBlocks(), ggui.State(defaultPrefs()))
	e1 := l.tabEaseOf("k1", 1)
	_ = l.tabEaseOf("k1", 2)
	_ = l.tabEaseOf("other", 1)

	l.rekeyTabEases("k1", "k2")
	if l.tabEases[paneRef{Key: "k2", GroupID: 1}] != e1 {
		t.Fatal("rekeyTabEases did not preserve pane 1 entry")
	}
	if _, stale := l.tabEases[paneRef{Key: "k1", GroupID: 1}]; stale {
		t.Fatal("rekeyTabEases left stale key")
	}

	root := newLayout() // only has group ID 1
	l.pruneTabEases("k2", root)
	if len(l.tabEases) != 1 || l.tabEases[paneRef{Key: "k2", GroupID: 1}] != e1 {
		t.Fatalf("pruneTabEases left unexpected entries: %v", l.tabEases)
	}

	l.tabNodes["s1"] = "n1"
	l.tabNodes["s2"] = "n2"
	root.groups()[0].insert("s1", 0)
	kept := l.keptTabNodes(map[string]*layoutNode{"k2": root})
	if len(kept) != 1 || kept["s1"] != "n1" {
		t.Fatalf("keptTabNodes = %v, want {s1:n1}", kept)
	}
	if !slices.Equal(l.peekTabs(), []string(nil)) {
		t.Fatalf("unexpected tabs: %v", l.peekTabs())
	}
}
