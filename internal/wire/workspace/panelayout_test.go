package workspace

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"
)

func TestPaneTreeLegacyJSONParity(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	legacyJSON := []byte(`{"ID":1,"Group":null,"Vertical":false,"Ratio":0.5,"First":{"ID":3,"Group":{"ID":1,"Tabs":["s1"],"Active":"s1"},"Vertical":false,"Ratio":0,"First":null,"Second":null},"Second":{"ID":2,"Group":{"ID":2,"Tabs":["s2"],"Active":"s2"},"Vertical":false,"Ratio":0,"First":null,"Second":null}}`)
	tree, err := ParsePaneTree(legacyJSON)
	if err != nil {
		t.Fatalf("ParsePaneTree: %v", err)
	}
	if tree.Focused != 0 || tree.Zoomed != 0 {
		t.Fatalf("expected Focused=0 Zoomed=0, got %d %d", tree.Focused, tree.Zoomed)
	}
	got, err := MarshalPaneTree(tree)
	if err != nil {
		t.Fatalf("MarshalPaneTree: %v", err)
	}
	if !bytes.Equal(got, legacyJSON) {
		t.Fatalf("legacy JSON mismatch:\ngot:  %s\nwant: %s", got, legacyJSON)
	}

	// Non-zero Focused and Zoomed round-trip and are cleared if the referenced pane disappears.
	tree.Focused = 2
	tree.Zoomed = 2
	withState, err := MarshalPaneTree(tree)
	if err != nil {
		t.Fatalf("MarshalPaneTree with focus/zoom: %v", err)
	}
	reloaded, err := ParsePaneTree(withState)
	if err != nil {
		t.Fatalf("ParsePaneTree reloaded: %v", err)
	}
	if reloaded.Focused != 2 || reloaded.Zoomed != 2 {
		t.Fatalf("expected Focused=2 Zoomed=2, got %d %d", reloaded.Focused, reloaded.Zoomed)
	}

	reloaded.RemoveTab("s2")
	pruned := reloaded.Prune()
	if pruned.Focused != 0 || pruned.Zoomed != 0 {
		t.Fatalf("expected pruned Focused=0 Zoomed=0 after pane 2 collapsed, got %d %d", pruned.Focused, pruned.Zoomed)
	}
	if len(pruned.Groups()) != 1 || pruned.Groups()[0].ID != 1 {
		t.Fatalf("expected single remaining pane 1, got %+v", pruned.Groups())
	}
}

func TestSplitPaneAndValidation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	root := &PaneNode{
		ID: 1,
		Group: &PaneGroup{
			ID:     1,
			Tabs:   []string{"s1"},
			Active: "s1",
		},
	}

	// Self-splitting the sole tab of pane 1 must fail.
	if _, _, err := SplitPane(root, 1, []string{"s1"}, "s1", PaneEdgeRight, 0.5); !errors.Is(err, ErrSelfSplit) {
		t.Fatalf("expected ErrSelfSplit, got %v", err)
	}
	// Out-of-bounds ratios must fail.
	for _, bad := range []float64{0.05, 0.95, -0.2, math.NaN(), math.Inf(1)} {
		if _, _, err := SplitPane(root, 1, []string{"s2"}, "s2", PaneEdgeRight, bad); !errors.Is(err, ErrInvalidRatio) {
			t.Fatalf("ratio %v: expected ErrInvalidRatio, got %v", bad, err)
		}
	}

	// Horizontal split (right) creates two side-by-side panes and focuses the new pane.
	splitH, pane2ID, err := SplitPane(root, 1, []string{"s2"}, "s2", PaneEdgeRight, 0.4)
	if err != nil {
		t.Fatalf("SplitPane right: %v", err)
	}
	if splitH.Vertical || splitH.Ratio != 0.4 {
		t.Fatalf("unexpected split root: vertical=%v ratio=%v", splitH.Vertical, splitH.Ratio)
	}
	if splitH.Focused != pane2ID {
		t.Fatalf("expected Focused=%d, got %d", pane2ID, splitH.Focused)
	}
	if got := splitH.Tabs(); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Fatalf("expected tabs [s1 s2], got %v", got)
	}

	// Zoom pane 2, then split vertically (top); zoom should clear so both panes are visible.
	zoomed, _, err := ZoomPane(splitH, pane2ID, ZoomOn)
	if err != nil {
		t.Fatalf("ZoomPane: %v", err)
	}
	splitV, pane3ID, err := SplitPane(zoomed, pane2ID, []string{"s3"}, "s3", PaneEdgeTop, 0.3)
	if err != nil {
		t.Fatalf("SplitPane top: %v", err)
	}
	if splitV.Zoomed != 0 {
		t.Fatalf("expected split to exit zoom, got Zoomed=%d", splitV.Zoomed)
	}
	if splitV.Focused != pane3ID {
		t.Fatalf("expected Focused=%d, got %d", pane3ID, splitV.Focused)
	}
	if got := splitV.Tabs(); !slices.Equal(got, []string{"s1", "s3", "s2"}) {
		t.Fatalf("expected tabs [s1 s3 s2], got %v", got)
	}
}

func TestRectsAndNavigateDirection(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// Build a 3-pane layout: left pane (1), right-top pane (3), right-bottom pane (2).
	root := &PaneNode{
		ID:    1,
		Group: &PaneGroup{ID: 1, Tabs: []string{"left"}, Active: "left"},
	}
	root, rightBottomID, err := SplitPane(root, 1, []string{"rb"}, "rb", PaneEdgeRight, 0.5)
	if err != nil {
		t.Fatalf("SplitPane right: %v", err)
	}
	root, rightTopID, err := SplitPane(root, rightBottomID, []string{"rt"}, "rt", PaneEdgeTop, 0.5)
	if err != nil {
		t.Fatalf("SplitPane top: %v", err)
	}

	rects := root.Rects()
	if len(rects) != 3 {
		t.Fatalf("expected 3 rects, got %d", len(rects))
	}

	// From right-top: down -> right-bottom, left -> left pane, right -> ErrNoPaneInDir.
	if got, err := root.NavigateDirection(rightTopID, "down"); err != nil || got != rightBottomID {
		t.Fatalf("down from right-top: got (%d, %v), want %d", got, err, rightBottomID)
	}
	if got, err := root.NavigateDirection(rightTopID, "left"); err != nil || got != 1 {
		t.Fatalf("left from right-top: got (%d, %v), want 1", got, err)
	}
	if _, err := root.NavigateDirection(rightTopID, "right"); !errors.Is(err, ErrNoPaneInDir) {
		t.Fatalf("right from right-top: expected ErrNoPaneInDir, got %v", err)
	}
	if got, err := root.NavigateDirection(rightBottomID, "up"); err != nil || got != rightTopID {
		t.Fatalf("up from right-bottom: got (%d, %v), want %d", got, err, rightTopID)
	}

	// Cycle next / prev across all 3 panes.
	order := []int{1, rightTopID, rightBottomID}
	cur := 1
	for i := 1; i <= len(order); i++ {
		nxt, err := root.NavigateDirection(cur, "next")
		if err != nil {
			t.Fatalf("next from %d: %v", cur, err)
		}
		want := order[i%len(order)]
		if nxt != want {
			t.Fatalf("next step %d: got %d, want %d", i, nxt, want)
		}
		cur = nxt
	}
	prev, err := root.NavigateDirection(1, "prev")
	if err != nil || prev != rightBottomID {
		t.Fatalf("prev from 1: got (%d, %v), want %d", prev, err, rightBottomID)
	}
}

func TestZoomPaneModes(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	root := &PaneNode{
		ID:    1,
		Group: &PaneGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"},
	}
	root, pane2, err := SplitPane(root, 1, []string{"s2"}, "s2", PaneEdgeRight, 0.5)
	if err != nil {
		t.Fatalf("SplitPane: %v", err)
	}

	// Toggle on pane 1 -> zoomed=1, focused=1.
	root, z, err := ZoomPane(root, 1, ZoomToggle)
	if err != nil || z != 1 || root.Zoomed != 1 || root.Focused != 1 {
		t.Fatalf("ZoomToggle on 1: z=%d root=(%d,%d) err=%v", z, root.Focused, root.Zoomed, err)
	}
	// Toggle on pane 2 while pane 1 is zoomed -> switches zoom to pane 2.
	root, z, err = ZoomPane(root, pane2, ZoomToggle)
	if err != nil || z != pane2 || root.Zoomed != pane2 {
		t.Fatalf("ZoomToggle retarget to %d: z=%d err=%v", pane2, z, err)
	}
	// Toggle again on pane 2 -> unzooms.
	root, z, err = ZoomPane(root, pane2, ZoomToggle)
	if err != nil || z != 0 || root.Zoomed != 0 {
		t.Fatalf("ZoomToggle off %d: z=%d err=%v", pane2, z, err)
	}
	// Unknown pane returns ErrPaneNotFound.
	if _, _, err := ZoomPane(root, 999, ZoomOn); !errors.Is(err, ErrPaneNotFound) {
		t.Fatalf("expected ErrPaneNotFound, got %v", err)
	}
}

func TestMoveToPaneAndSwap(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	root := &PaneNode{
		ID:    1,
		Group: &PaneGroup{ID: 1, Tabs: []string{"s1", "s2"}, Active: "s2"},
	}
	root, pane2, err := SplitPane(root, 1, []string{"s3"}, "s3", PaneEdgeRight, 0.5)
	if err != nil {
		t.Fatalf("SplitPane: %v", err)
	}

	// SwapTabs across panes swaps s2 and s3 and updates active tabs.
	swappedTabs, err := SwapTabs(root, "s2", "s3")
	if err != nil {
		t.Fatalf("SwapTabs: %v", err)
	}
	if !slices.Equal(swappedTabs.FindGroup(1).Tabs, []string{"s1", "s3"}) || swappedTabs.FindGroup(1).Active != "s3" {
		t.Fatalf("unexpected pane 1 after SwapTabs: %+v", swappedTabs.FindGroup(1))
	}
	if !slices.Equal(swappedTabs.FindGroup(pane2).Tabs, []string{"s2"}) || swappedTabs.FindGroup(pane2).Active != "s2" {
		t.Fatalf("unexpected pane 2 after SwapTabs: %+v", swappedTabs.FindGroup(pane2))
	}

	// SwapPanes swaps entire tab lists between pane 1 and pane 2.
	swappedPanes, err := SwapPanes(swappedTabs, 1, pane2)
	if err != nil {
		t.Fatalf("SwapPanes: %v", err)
	}
	if !slices.Equal(swappedPanes.FindGroup(1).Tabs, []string{"s2"}) {
		t.Fatalf("unexpected pane 1 after SwapPanes: %+v", swappedPanes.FindGroup(1))
	}
	if !slices.Equal(swappedPanes.FindGroup(pane2).Tabs, []string{"s1", "s3"}) {
		t.Fatalf("unexpected pane 2 after SwapPanes: %+v", swappedPanes.FindGroup(pane2))
	}

	// MoveToPane as tab collapses pane 1 when its sole tab s2 moves into pane 2.
	merged, focusID, err := MoveToPane(swappedPanes, []string{"s2"}, "s2", pane2, PaneEdgeTab, 0.5)
	if err != nil {
		t.Fatalf("MoveToPane tab: %v", err)
	}
	if len(merged.Groups()) != 1 || focusID != pane2 {
		t.Fatalf("expected single pane %d after merge, got focus=%d groups=%d", pane2, focusID, len(merged.Groups()))
	}
	if !slices.Equal(merged.FindGroup(pane2).Tabs, []string{"s1", "s3", "s2"}) || merged.FindGroup(pane2).Active != "s2" {
		t.Fatalf("unexpected merged tabs: %+v", merged.FindGroup(pane2))
	}

	// MoveToPane along bottom edge splits s2 out into a new bottom pane.
	resplit, pane3, err := MoveToPane(merged, []string{"s2"}, "s2", pane2, PaneEdgeBottom, 0.5)
	if err != nil {
		t.Fatalf("MoveToPane bottom: %v", err)
	}
	if !resplit.Vertical || len(resplit.Groups()) != 2 || resplit.Focused != pane3 {
		t.Fatalf("unexpected resplit state: vertical=%v groups=%d focused=%d", resplit.Vertical, len(resplit.Groups()), resplit.Focused)
	}
}

func TestResizePaneAndSplit(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	single := &PaneNode{
		ID:    1,
		Group: &PaneGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"},
	}
	r60 := 0.6
	if _, _, _, err := ResizePane(single, 1, &r60, nil); !errors.Is(err, ErrNoSplits) {
		t.Fatalf("expected ErrNoSplits on single pane, got %v", err)
	}

	root, pane2, err := SplitPane(single, 1, []string{"s2"}, "s2", PaneEdgeRight, 0.5)
	if err != nil {
		t.Fatalf("SplitPane: %v", err)
	}

	// Resizing Second child (pane2) to ratio 0.7 sets parent First ratio to 0.3.
	r70 := 0.7
	resized, splitID, firstRatio, err := ResizePane(root, pane2, &r70, nil)
	if err != nil {
		t.Fatalf("ResizePane second ratio=0.7: %v", err)
	}
	if splitID != resized.ID || math.Abs(firstRatio-0.3) > 1e-6 {
		t.Fatalf("expected splitID=%d firstRatio=0.3, got splitID=%d ratio=%v", resized.ID, splitID, firstRatio)
	}

	// Growing Second child by delta +0.15 shrinks First ratio from 0.3 -> 0.15.
	d15 := 0.15
	resized, _, firstRatio, err = ResizePane(resized, pane2, nil, &d15)
	if err != nil {
		t.Fatalf("ResizePane second delta=+0.15: %v", err)
	}
	if math.Abs(firstRatio-0.15) > 1e-6 {
		t.Fatalf("expected firstRatio=0.15, got %v", firstRatio)
	}

	// Large delta clamps to [0.1, 0.9].
	d90 := 0.9
	resized, _, firstRatio, err = ResizePane(resized, pane2, nil, &d90)
	if err != nil {
		t.Fatalf("ResizePane clamp: %v", err)
	}
	if math.Abs(firstRatio-MinSplitRatio) > 1e-6 {
		t.Fatalf("expected clamped firstRatio=%v, got %v", MinSplitRatio, firstRatio)
	}

	// Direct ResizeSplit updates the split node's First ratio.
	resizedSplit, gotRatio, err := ResizeSplit(resized, resized.ID, &r60, nil)
	if err != nil || math.Abs(gotRatio-0.6) > 1e-6 || math.Abs(resizedSplit.Ratio-0.6) > 1e-6 {
		t.Fatalf("ResizeSplit: ratio=%v node.Ratio=%v err=%v", gotRatio, resizedSplit.Ratio, err)
	}
}
