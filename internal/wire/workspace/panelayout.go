package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// AllSpaceID is the workspace layout space ID covering all sessions.
	AllSpaceID = "all"

	// MinSplitRatio and MaxSplitRatio bound pane split divider ratios.
	MinSplitRatio = 0.1
	MaxSplitRatio = 0.9
)

// PaneEdge identifies a drop or split position relative to a target pane.
type PaneEdge string

const (
	PaneEdgeTab    PaneEdge = "tab"
	PaneEdgeLeft   PaneEdge = "left"
	PaneEdgeRight  PaneEdge = "right"
	PaneEdgeTop    PaneEdge = "top"
	PaneEdgeBottom PaneEdge = "bottom"
)

// ZoomMode specifies how pane zoom state is mutated.
type ZoomMode string

const (
	ZoomToggle ZoomMode = "toggle"
	ZoomOn     ZoomMode = "on"
	ZoomOff    ZoomMode = "off"
)

// Sentinel errors returned by pane tree mutations so callers can map not-found
// vs invalid usage vs operational constraint failures cleanly.
var (
	ErrPaneNotFound    = errors.New("pane not found")
	ErrSplitNotFound   = errors.New("split not found")
	ErrNoPaneInDir     = errors.New("no pane in that direction")
	ErrNoSplits        = errors.New("layout has no splits to resize")
	ErrSelfSplit       = errors.New("cannot split a pane using all of its own tabs")
	ErrInvalidRatio    = errors.New("split ratio must be between 0.1 and 0.9")
	ErrInvalidPosition = errors.New("invalid pane position")
)

// PaneGroup is one leaf pane: its ordered tabs and currently active tab.
// Field names match internal/app/gui's tabGroup JSON format verbatim.
type PaneGroup struct {
	ID     int
	Tabs   []string
	Active string
}

// PaneNode is a pane tree node as stored in WorkspaceState.layouts[key].doc.
// Field names match internal/app/gui's layoutNode JSON format verbatim; Focused
// and Zoomed carry omitempty so legacy trees without them serialize identically.
type PaneNode struct {
	ID            int
	Group         *PaneGroup
	Vertical      bool
	Ratio         float64
	First, Second *PaneNode
	Focused       int `json:",omitempty"`
	Zoomed        int `json:",omitempty"`
}

// PaneRect is the normalized [0,1]x[0,1] bounding rectangle of a leaf pane.
type PaneRect struct {
	GroupID int     `json:"pane_id"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	W       float64 `json:"width"`
	H       float64 `json:"height"`
}

// LayoutKey formats a WorkspaceState.layouts key ("spaceID|context").
func LayoutKey(spaceID, context string) string {
	if spaceID == "" {
		spaceID = AllSpaceID
	}
	return spaceID + "|" + context
}

// SplitLayoutKey splits a WorkspaceState.layouts key into spaceID and context.
func SplitLayoutKey(key string) (spaceID, context string) {
	s, c, ok := strings.Cut(key, "|")
	if !ok {
		return key, ""
	}
	return s, c
}

// NewPaneTree returns a fresh single-pane tree with empty group ID 1.
func NewPaneTree() *PaneNode {
	return &PaneNode{ID: 1, Group: &PaneGroup{ID: 1}}
}

// ParsePaneTree decodes a serialized pane tree document, returning a normalized
// non-nil tree with at least one leaf pane when raw is valid JSON or empty.
func ParsePaneTree(raw []byte) (*PaneNode, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return NewPaneTree(), nil
	}
	var root PaneNode
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	focused, zoomed := root.Focused, root.Zoomed
	cleaned := sanitizeParsedSubtree(&root)
	if cleaned == nil || len(cleaned.Groups()) == 0 {
		return NewPaneTree(), nil
	}
	clearInnerRootState(cleaned.First)
	clearInnerRootState(cleaned.Second)
	cleaned.Focused = 0
	cleaned.Zoomed = 0
	ensureUniquePositiveIDs(cleaned)
	if focused > 0 && cleaned.FindGroup(focused) != nil {
		cleaned.Focused = focused
	}
	if zoomed > 0 && cleaned.FindGroup(zoomed) != nil && (cleaned.Focused == 0 || cleaned.Focused == zoomed) {
		cleaned.Zoomed = zoomed
	}
	return cleaned, nil
}

func sanitizeParsedSubtree(n *PaneNode) *PaneNode {
	if n == nil {
		return nil
	}
	if n.Group != nil {
		n.First, n.Second = nil, nil
		return n
	}
	first := sanitizeParsedSubtree(n.First)
	second := sanitizeParsedSubtree(n.Second)
	switch {
	case first == nil && second == nil:
		return nil
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		n.First, n.Second = first, second
		return n
	}
}

func ensureUniquePositiveIDs(root *PaneNode) {
	if root == nil {
		return
	}
	nextID := max(root.MaxID(), 0)
	seenNodes := map[int]bool{}
	seenGroups := map[int]bool{}
	var walk func(n *PaneNode)
	walk = func(n *PaneNode) {
		if n == nil {
			return
		}
		if n.ID <= 0 || seenNodes[n.ID] {
			nextID++
			n.ID = nextID
		}
		seenNodes[n.ID] = true
		if n.Group != nil {
			if n.Group.ID <= 0 || seenGroups[n.Group.ID] {
				nextID++
				n.Group.ID = nextID
			}
			seenGroups[n.Group.ID] = true
			return
		}
		walk(n.First)
		walk(n.Second)
	}
	walk(root)
}

// MarshalPaneTree encodes root into the canonical workspace pane tree JSON.
func MarshalPaneTree(root *PaneNode) ([]byte, error) {
	if root == nil {
		root = NewPaneTree()
	}
	return json.Marshal(root)
}

// ValidateSplitRatio checks that ratio is finite and within [MinSplitRatio, MaxSplitRatio].
func ValidateSplitRatio(ratio float64) error {
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < MinSplitRatio-1e-9 || ratio > MaxSplitRatio+1e-9 {
		return fmt.Errorf("%w (got %v)", ErrInvalidRatio, ratio)
	}
	return nil
}

func clampRatio(r float64) float64 {
	r = math.Round(r*10000) / 10000
	if r < MinSplitRatio {
		return MinSplitRatio
	}
	if r > MaxSplitRatio {
		return MaxSplitRatio
	}
	return r
}

func effectiveRatio(r float64) float64 {
	if math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 || r >= 1 {
		return 0.5
	}
	return r
}

// Clone returns a deep copy of n.
func (n *PaneNode) Clone() *PaneNode {
	if n == nil {
		return nil
	}
	c := *n
	if n.Group != nil {
		g := *n.Group
		g.Tabs = slices.Clone(g.Tabs)
		c.Group = &g
	}
	c.First = n.First.Clone()
	c.Second = n.Second.Clone()
	return &c
}

// tabs returns all tab IDs in the tree in leaf order (used internally by workspace).
func (n *PaneNode) tabs() []string { return n.Tabs() }

// Tabs returns all tab IDs in the tree in leaf order.
func (n *PaneNode) Tabs() []string {
	if n == nil {
		return nil
	}
	var out []string
	if n.Group != nil {
		out = append(out, n.Group.Tabs...)
	}
	out = append(out, n.First.Tabs()...)
	out = append(out, n.Second.Tabs()...)
	return out
}

// Leaves returns all leaf pane nodes in order (left-to-right, top-to-bottom).
func (n *PaneNode) Leaves() []*PaneNode {
	if n == nil {
		return nil
	}
	if n.Group != nil {
		return []*PaneNode{n}
	}
	return append(n.First.Leaves(), n.Second.Leaves()...)
}

// Groups returns all leaf PaneGroups in order (left-to-right, top-to-bottom).
func (n *PaneNode) Groups() []*PaneGroup {
	var out []*PaneGroup
	for _, l := range n.Leaves() {
		if l.Group != nil {
			out = append(out, l.Group)
		}
	}
	return out
}

// FindGroup finds the leaf PaneGroup with ID id, or nil.
func (n *PaneNode) FindGroup(id int) *PaneGroup {
	for _, g := range n.Groups() {
		if g.ID == id {
			return g
		}
	}
	return nil
}

// GroupOf finds the leaf PaneGroup holding tab, or nil.
func (n *PaneNode) GroupOf(tab string) *PaneGroup {
	if tab == "" {
		return nil
	}
	for _, g := range n.Groups() {
		if slices.Contains(g.Tabs, tab) {
			return g
		}
	}
	return nil
}

// Node finds the tree node (split or leaf) with ID id, or nil.
func (n *PaneNode) Node(id int) *PaneNode {
	if n == nil {
		return nil
	}
	if n.ID == id {
		return n
	}
	if c := n.First.Node(id); c != nil {
		return c
	}
	return n.Second.Node(id)
}

// SplitNode finds an internal split node (Group == nil) with ID id, or nil.
func (n *PaneNode) SplitNode(id int) *PaneNode {
	if n == nil || n.Group != nil {
		return nil
	}
	if n.ID == id {
		return n
	}
	if c := n.First.SplitNode(id); c != nil {
		return c
	}
	return n.Second.SplitNode(id)
}

// MaxID returns the maximum node or group ID in the tree.
func (n *PaneNode) MaxID() int {
	if n == nil {
		return 0
	}
	id := max(n.ID, n.First.MaxID(), n.Second.MaxID())
	if n.Group != nil {
		id = max(id, n.Group.ID)
	}
	return id
}

func isEmptyPaneLeaf(n *PaneNode) bool {
	return n != nil && n.Group != nil && len(n.Group.Tabs) == 0
}

func (n *PaneNode) pruneSubtree() *PaneNode {
	if n == nil || n.Group != nil {
		return n
	}
	first := n.First.pruneSubtree()
	second := n.Second.pruneSubtree()
	switch {
	case first == nil || isEmptyPaneLeaf(first):
		return second
	case second == nil || isEmptyPaneLeaf(second):
		return first
	default:
		n.First, n.Second = first, second
		return n
	}
}

// Prune collapses splits whose child panes became empty while preserving the
// last remaining pane and valid root Focused / Zoomed group IDs. If pruning
// collapses any pane or leaves focus outside the zoomed pane, Zoomed is cleared.
func (n *PaneNode) Prune() *PaneNode {
	if n == nil {
		return NewPaneTree()
	}
	origGroups := len(n.Groups())
	focused, zoomed := n.Focused, n.Zoomed
	out := n.pruneSubtree()
	if out == nil || len(out.Groups()) == 0 {
		return NewPaneTree()
	}
	// Clear any Focused/Zoomed fields on non-root descendants promoted or left behind.
	clearInnerRootState(out)
	if focused > 0 && out.FindGroup(focused) != nil {
		out.Focused = focused
	}
	if zoomed > 0 && out.FindGroup(zoomed) != nil && len(out.Groups()) == origGroups && (out.Focused == 0 || out.Focused == zoomed) {
		out.Zoomed = zoomed
	}
	return out
}

func clearInnerRootState(n *PaneNode) {
	if n == nil {
		return
	}
	n.Focused = 0
	n.Zoomed = 0
	clearInnerRootState(n.First)
	clearInnerRootState(n.Second)
}

// EffectiveFocus returns the target pane's Group.ID, preferring hintTab's pane
// when hintTab is non-empty and present in the tree, then root.Focused, then
// the first pane.
func (n *PaneNode) EffectiveFocus(hintTab string) int {
	if n == nil {
		return 0
	}
	if hintTab != "" {
		if g := n.GroupOf(hintTab); g != nil {
			return g.ID
		}
	}
	if n.Focused > 0 && n.FindGroup(n.Focused) != nil {
		return n.Focused
	}
	groups := n.Groups()
	if len(groups) == 0 {
		return 0
	}
	return groups[0].ID
}

// FocusPane focuses targetGroupID (optionally activating activeTab when present
// in that pane) and clears root.Zoomed whenever focus moves outside the zoomed pane.
func FocusPane(root *PaneNode, targetGroupID int, activeTab string) (*PaneNode, error) {
	if root == nil {
		return nil, ErrPaneNotFound
	}
	next := root.Clone()
	g := next.FindGroup(targetGroupID)
	if g == nil {
		return nil, fmt.Errorf("%w: %d", ErrPaneNotFound, targetGroupID)
	}
	if activeTab != "" && slices.Contains(g.Tabs, activeTab) {
		g.Active = activeTab
	} else if g.Active == "" && len(g.Tabs) > 0 {
		g.Active = g.Tabs[0]
	}
	next.Focused = targetGroupID
	if next.Zoomed != 0 && next.Zoomed != targetGroupID {
		next.Zoomed = 0
	}
	return next, nil
}

// RemoveTab removes tab from whichever pane holds it, updating that pane's
// Active tab to a neighbor when needed.
func (n *PaneNode) RemoveTab(tab string) {
	g := n.GroupOf(tab)
	if g == nil {
		return
	}
	i := slices.Index(g.Tabs, tab)
	if i < 0 {
		return
	}
	g.Tabs = slices.Delete(g.Tabs, i, i+1)
	if g.Active == tab {
		g.Active = ""
		if len(g.Tabs) > 0 {
			g.Active = g.Tabs[min(i, len(g.Tabs)-1)]
		}
	}
}

// RemoveTabSet removes all tabs in drop from every pane in the tree.
func (n *PaneNode) RemoveTabSet(drop map[string]bool) {
	for _, g := range n.Groups() {
		activeIdx := slices.Index(g.Tabs, g.Active)
		activeDropped := g.Active != "" && drop[g.Active]
		kept := make([]string, 0, len(g.Tabs))
		nextActive := ""
		for i, id := range g.Tabs {
			if drop[id] {
				continue
			}
			if activeDropped && i > activeIdx && nextActive == "" {
				nextActive = id
			}
			kept = append(kept, id)
		}
		g.Tabs = kept
		if len(kept) == 0 {
			g.Active = ""
		} else if activeDropped || !slices.Contains(kept, g.Active) {
			if nextActive != "" {
				g.Active = nextActive
			} else {
				g.Active = kept[len(kept)-1]
			}
		}
	}
}

// Rects returns the normalized [0,1]x[0,1] layout rectangles of all leaf panes.
func (n *PaneNode) Rects() []PaneRect {
	var out []PaneRect
	var walk func(cur *PaneNode, x, y, w, h float64)
	walk = func(cur *PaneNode, x, y, w, h float64) {
		if cur == nil {
			return
		}
		if cur.Group != nil {
			out = append(out, PaneRect{
				GroupID: cur.Group.ID,
				X:       math.Round(x*10000) / 10000,
				Y:       math.Round(y*10000) / 10000,
				W:       math.Round(w*10000) / 10000,
				H:       math.Round(h*10000) / 10000,
			})
			return
		}
		r := effectiveRatio(cur.Ratio)
		if cur.Vertical {
			walk(cur.First, x, y, w, h*r)
			walk(cur.Second, x, y+h*r, w, h*(1-r))
		} else {
			walk(cur.First, x, y, w*r, h)
			walk(cur.Second, x+w*r, y, w*(1-r), h)
		}
	}
	walk(n, 0, 0, 1, 1)
	return out
}

// NavigateDirection resolves a directional focus step ("left", "right", "up",
// "down", "next", "prev") starting from fromGroupID.
func (n *PaneNode) NavigateDirection(fromGroupID int, dir string) (int, error) {
	groups := n.Groups()
	if len(groups) == 0 {
		return 0, ErrPaneNotFound
	}
	curIdx := slices.IndexFunc(groups, func(g *PaneGroup) bool { return g.ID == fromGroupID })
	if curIdx < 0 {
		curIdx = 0
		fromGroupID = groups[0].ID
	}

	switch strings.ToLower(strings.TrimSpace(dir)) {
	case "next":
		return groups[(curIdx+1)%len(groups)].ID, nil
	case "prev", "previous":
		return groups[(curIdx-1+len(groups))%len(groups)].ID, nil
	}

	rects := n.Rects()
	rIdx := slices.IndexFunc(rects, func(r PaneRect) bool { return r.GroupID == fromGroupID })
	if rIdx < 0 {
		return 0, ErrPaneNotFound
	}
	cur := rects[rIdx]
	curCX := cur.X + cur.W/2
	curCY := cur.Y + cur.H/2
	const eps = 1e-6

	bestID := 0
	bestDist := math.Inf(1)
	bestOverlap := -1.0
	bestCrossDist := math.Inf(1)

	for _, cand := range rects {
		if cand.GroupID == fromGroupID {
			continue
		}
		var (
			dist      float64
			overlap   float64
			crossDist float64
			valid     bool
		)
		candCX := cand.X + cand.W/2
		candCY := cand.Y + cand.H/2

		switch strings.ToLower(strings.TrimSpace(dir)) {
		case "left":
			if cand.X+cand.W <= cur.X+eps {
				valid = true
				dist = cur.X - (cand.X + cand.W)
				overlap = intervalOverlap(cur.Y, cur.Y+cur.H, cand.Y, cand.Y+cand.H)
				crossDist = math.Abs(candCY - curCY)
			}
		case "right":
			if cand.X >= cur.X+cur.W-eps {
				valid = true
				dist = cand.X - (cur.X + cur.W)
				overlap = intervalOverlap(cur.Y, cur.Y+cur.H, cand.Y, cand.Y+cand.H)
				crossDist = math.Abs(candCY - curCY)
			}
		case "up", "top":
			if cand.Y+cand.H <= cur.Y+eps {
				valid = true
				dist = cur.Y - (cand.Y + cand.H)
				overlap = intervalOverlap(cur.X, cur.X+cur.W, cand.X, cand.X+cand.W)
				crossDist = math.Abs(candCX - curCX)
			}
		case "down", "bottom":
			if cand.Y >= cur.Y+cur.H-eps {
				valid = true
				dist = cand.Y - (cur.Y + cur.H)
				overlap = intervalOverlap(cur.X, cur.X+cur.W, cand.X, cand.X+cand.W)
				crossDist = math.Abs(candCX - curCX)
			}
		default:
			return 0, fmt.Errorf("unknown focus direction %q", dir)
		}
		if !valid {
			continue
		}
		// Prefer overlapping neighbors over non-overlapping ones; among those,
		// prefer smaller primary distance, larger cross-axis overlap, and smaller
		// center-to-center cross-axis distance.
		candHasOverlap := overlap > eps
		bestHasOverlap := bestOverlap > eps
		better := false
		switch {
		case bestID == 0:
			better = true
		case candHasOverlap != bestHasOverlap:
			better = candHasOverlap
		case math.Abs(dist-bestDist) > eps:
			better = dist < bestDist
		case math.Abs(overlap-bestOverlap) > eps:
			better = overlap > bestOverlap
		default:
			better = crossDist < bestCrossDist
		}
		if better {
			bestID = cand.GroupID
			bestDist = dist
			bestOverlap = overlap
			bestCrossDist = crossDist
		}
	}
	if bestID == 0 {
		return 0, fmt.Errorf("%w: %s of pane %d", ErrNoPaneInDir, dir, fromGroupID)
	}
	return bestID, nil
}

func intervalOverlap(a0, a1, b0, b1 float64) float64 {
	lo := max(a0, b0)
	hi := min(a1, b1)
	if hi <= lo {
		return 0
	}
	return hi - lo
}

// SplitPane splits targetGroupID along edge (left, right, top, bottom), placing
// tabs into the newly created pane with split ratio in [0.1, 0.9]. It removes
// tabs from any existing panes first (refusing if that would empty targetGroupID)
// and returns the pruned root and the new pane's Group.ID.
func SplitPane(root *PaneNode, targetGroupID int, tabs []string, active string, edge PaneEdge, ratio float64) (*PaneNode, int, error) {
	if root == nil {
		root = NewPaneTree()
	}
	if err := ValidateSplitRatio(ratio); err != nil {
		return nil, 0, err
	}
	switch edge {
	case PaneEdgeLeft, PaneEdgeRight, PaneEdgeTop, PaneEdgeBottom:
	default:
		return nil, 0, fmt.Errorf("%w %q", ErrInvalidPosition, edge)
	}

	cleanTabs := dedupeNonEmpty(tabs)
	if len(cleanTabs) == 0 {
		return nil, 0, errors.New("split requires at least one session tab")
	}

	next := root.Clone()
	target := next.FindGroup(targetGroupID)
	if target == nil {
		return nil, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, targetGroupID)
	}

	dropSet := make(map[string]bool, len(cleanTabs))
	for _, t := range cleanTabs {
		dropSet[t] = true
	}
	hasRemainingInTarget := false
	for _, t := range target.Tabs {
		if !dropSet[t] {
			hasRemainingInTarget = true
			break
		}
	}
	if !hasRemainingInTarget {
		return nil, 0, fmt.Errorf("%w (pane %d)", ErrSelfSplit, targetGroupID)
	}

	if active == "" || !slices.Contains(cleanTabs, active) {
		active = cleanTabs[0]
	}
	next.RemoveTabSet(dropSet)
	next = next.Prune()

	// Locate target leaf after pruning any other emptied panes.
	leaves := next.Leaves()
	idx := slices.IndexFunc(leaves, func(l *PaneNode) bool {
		return l.Group != nil && l.Group.ID == targetGroupID
	})
	if idx < 0 {
		return nil, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, targetGroupID)
	}
	leaf := leaves[idx]

	id := next.MaxID() + 1
	newGroupID := id + 1
	fresh := &PaneNode{
		ID: id,
		Group: &PaneGroup{
			ID:     newGroupID,
			Tabs:   cleanTabs,
			Active: active,
		},
	}
	old := &PaneNode{
		ID:    id + 2,
		Group: leaf.Group,
	}
	vertical := edge == PaneEdgeTop || edge == PaneEdgeBottom
	*leaf = PaneNode{
		ID:       leaf.ID,
		Vertical: vertical,
		Ratio:    clampRatio(ratio),
	}
	if edge == PaneEdgeLeft || edge == PaneEdgeTop {
		leaf.First, leaf.Second = fresh, old
	} else {
		leaf.First, leaf.Second = old, fresh
	}
	next.Focused = newGroupID
	// Splitting changes the pane topology and focuses the new pane, so exit zoom.
	next.Zoomed = 0
	return next, newGroupID, nil
}

// MoveToPane moves tabs to dstGroupID either as tabs (PaneEdgeTab) or as a new
// split along an edge (left, right, top, bottom).
func MoveToPane(root *PaneNode, tabs []string, active string, dstGroupID int, edge PaneEdge, ratio float64) (*PaneNode, int, error) {
	if root == nil {
		return nil, 0, ErrPaneNotFound
	}
	cleanTabs := dedupeNonEmpty(tabs)
	if len(cleanTabs) == 0 {
		return nil, 0, errors.New("move requires at least one tab")
	}
	if edge != PaneEdgeTab {
		return SplitPane(root, dstGroupID, cleanTabs, active, edge, ratio)
	}

	origGroups := len(root.Groups())
	next := root.Clone()
	dst := next.FindGroup(dstGroupID)
	if dst == nil {
		return nil, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, dstGroupID)
	}
	dropSet := make(map[string]bool, len(cleanTabs))
	for _, t := range cleanTabs {
		dropSet[t] = true
	}
	if active == "" || !slices.Contains(cleanTabs, active) {
		active = cleanTabs[0]
	}
	next.RemoveTabSet(dropSet)
	dst.Tabs = append(dst.Tabs, cleanTabs...)
	dst.Active = active
	next = next.Prune()
	if next.FindGroup(dstGroupID) != nil {
		next.Focused = dstGroupID
	} else if g := next.GroupOf(active); g != nil {
		next.Focused = g.ID
	}
	if next.Zoomed != 0 && (len(next.Groups()) != origGroups || next.Zoomed != next.Focused) {
		next.Zoomed = 0
	}
	return next, next.Focused, nil
}

// SwapPanes swaps the tab lists and active selections of two panes in place.
func SwapPanes(root *PaneNode, groupAID, groupBID int) (*PaneNode, error) {
	if root == nil {
		return nil, ErrPaneNotFound
	}
	next := root.Clone()
	ga := next.FindGroup(groupAID)
	if ga == nil {
		return nil, fmt.Errorf("%w: %d", ErrPaneNotFound, groupAID)
	}
	gb := next.FindGroup(groupBID)
	if gb == nil {
		return nil, fmt.Errorf("%w: %d", ErrPaneNotFound, groupBID)
	}
	if ga.ID == gb.ID {
		return next, nil
	}
	ga.Tabs, gb.Tabs = gb.Tabs, ga.Tabs
	ga.Active, gb.Active = gb.Active, ga.Active
	return next, nil
}

// SwapTabs swaps two individual session/tab IDs at their exact indices, whether
// in the same pane or across two different panes.
func SwapTabs(root *PaneNode, tabA, tabB string) (*PaneNode, error) {
	if root == nil {
		return nil, ErrPaneNotFound
	}
	next := root.Clone()
	ga := next.GroupOf(tabA)
	if ga == nil {
		return nil, fmt.Errorf("%w: %s", ErrPaneNotFound, tabA)
	}
	gb := next.GroupOf(tabB)
	if gb == nil {
		return nil, fmt.Errorf("%w: %s", ErrPaneNotFound, tabB)
	}
	if tabA == tabB {
		return next, nil
	}
	ia := slices.Index(ga.Tabs, tabA)
	ib := slices.Index(gb.Tabs, tabB)
	ga.Tabs[ia], gb.Tabs[ib] = tabB, tabA
	if ga.ID == gb.ID {
		switch ga.Active {
		case tabA:
			ga.Active = tabB
		case tabB:
			ga.Active = tabA
		}
	} else {
		wasActiveA := ga.Active == tabA
		wasActiveB := gb.Active == tabB
		if wasActiveA {
			ga.Active = tabB
		}
		if wasActiveB {
			gb.Active = tabA
		}
	}
	return next, nil
}

// ZoomPane updates root.Zoomed according to mode (toggle, on, off).
func ZoomPane(root *PaneNode, targetGroupID int, mode ZoomMode) (*PaneNode, int, error) {
	if root == nil {
		return nil, 0, ErrPaneNotFound
	}
	next := root.Clone()
	switch mode {
	case ZoomOff:
		if targetGroupID != 0 && next.FindGroup(targetGroupID) == nil {
			return nil, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, targetGroupID)
		}
		next.Zoomed = 0
		return next, 0, nil
	case ZoomOn:
		if next.FindGroup(targetGroupID) == nil {
			return nil, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, targetGroupID)
		}
		next.Zoomed = targetGroupID
		next.Focused = targetGroupID
		return next, targetGroupID, nil
	case ZoomToggle, "":
		if next.FindGroup(targetGroupID) == nil {
			return nil, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, targetGroupID)
		}
		if next.Zoomed == targetGroupID {
			next.Zoomed = 0
			return next, 0, nil
		}
		next.Zoomed = targetGroupID
		next.Focused = targetGroupID
		return next, targetGroupID, nil
	default:
		return nil, 0, fmt.Errorf("unknown zoom mode %q", mode)
	}
}

// ResizeSplit adjusts an internal split node's First share directly.
func ResizeSplit(root *PaneNode, splitID int, ratio, delta *float64) (*PaneNode, float64, error) {
	if root == nil {
		return nil, 0, ErrSplitNotFound
	}
	if root.Group != nil {
		return nil, 0, ErrNoSplits
	}
	if (ratio == nil) == (delta == nil) {
		return nil, 0, errors.New("resize requires either --ratio or --delta")
	}
	next := root.Clone()
	sp := next.SplitNode(splitID)
	if sp == nil {
		return nil, 0, fmt.Errorf("%w: %d", ErrSplitNotFound, splitID)
	}
	var target float64
	if ratio != nil {
		if err := ValidateSplitRatio(*ratio); err != nil {
			return nil, 0, err
		}
		target = clampRatio(*ratio)
	} else {
		if math.IsNaN(*delta) || math.IsInf(*delta, 0) {
			return nil, 0, fmt.Errorf("%w (got %v)", ErrInvalidRatio, *delta)
		}
		target = clampRatio(effectiveRatio(sp.Ratio) + *delta)
	}
	sp.Ratio = target
	return next, target, nil
}

// ResizePane adjusts the enclosing split ancestor of groupID so groupID's side
// takes ratio (or grows/shrinks by delta).
func ResizePane(root *PaneNode, groupID int, ratio, delta *float64) (*PaneNode, int, float64, error) {
	if root == nil {
		return nil, 0, 0, ErrPaneNotFound
	}
	if (ratio == nil) == (delta == nil) {
		return nil, 0, 0, errors.New("resize requires either --ratio or --delta")
	}
	if next := root.FindGroup(groupID); next == nil {
		return nil, 0, 0, fmt.Errorf("%w: %d", ErrPaneNotFound, groupID)
	}
	if root.Group != nil {
		return nil, 0, 0, ErrNoSplits
	}

	next := root.Clone()
	parent, inFirst := findEnclosingSplit(next, groupID)
	if parent == nil {
		return nil, 0, 0, ErrNoSplits
	}
	curFirstRatio := effectiveRatio(parent.Ratio)
	var newFirstRatio float64
	if ratio != nil {
		if err := ValidateSplitRatio(*ratio); err != nil {
			return nil, 0, 0, err
		}
		if inFirst {
			newFirstRatio = clampRatio(*ratio)
		} else {
			newFirstRatio = clampRatio(1 - *ratio)
		}
	} else {
		if math.IsNaN(*delta) || math.IsInf(*delta, 0) {
			return nil, 0, 0, fmt.Errorf("%w (got %v)", ErrInvalidRatio, *delta)
		}
		if inFirst {
			newFirstRatio = clampRatio(curFirstRatio + *delta)
		} else {
			newFirstRatio = clampRatio(curFirstRatio - *delta)
		}
	}
	parent.Ratio = newFirstRatio
	return next, parent.ID, newFirstRatio, nil
}

func findEnclosingSplit(n *PaneNode, groupID int) (parent *PaneNode, inFirst bool) {
	if n == nil || n.Group != nil {
		return nil, false
	}
	// Prefer the deepest (closest) split parent above the target leaf.
	if p, ok := findEnclosingSplit(n.First, groupID); p != nil {
		return p, ok
	}
	if p, ok := findEnclosingSplit(n.Second, groupID); p != nil {
		return p, ok
	}
	if n.First != nil && n.First.FindGroup(groupID) != nil {
		return n, true
	}
	if n.Second != nil && n.Second.FindGroup(groupID) != nil {
		return n, false
	}
	return nil, false
}

func dedupeNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func sameLayoutHLC(a, b *protocol.HLC) bool {
	return a.GetWallTime() == b.GetWallTime() &&
		a.GetLogical() == b.GetLogical() &&
		a.GetNodeId() == b.GetNodeId()
}

// ExpectedLayoutClock returns a non-nil HLC token representing the current
// revision of key in st.Layouts (an empty &protocol.HLC{} when key is absent),
// suitable for setting on a delta LayoutEntry.Clock to request optimistic CAS.
func ExpectedLayoutClock(st *protocol.WorkspaceState, key string) *protocol.HLC {
	if raw := st.GetLayouts()[key]; raw != nil && raw.GetClock() != nil {
		return proto.CloneOf(raw.GetClock())
	}
	return &protocol.HLC{}
}

// CheckLayoutCAS returns a state check enforcing optimistic concurrency for any
// LayoutEntry or WindowLayouts entry in delta that carries a non-nil Clock
// (ifRev). Entries with Clock == nil remain unconditional LWW writes.
func CheckLayoutCAS(delta *protocol.WorkspaceState) func(*protocol.WorkspaceState) error {
	if delta == nil {
		return nil
	}
	type expected struct {
		window bool
		key    string
		clock  *protocol.HLC
	}
	var checks []expected
	for key, entry := range delta.GetLayouts() {
		if entry != nil && entry.Clock != nil {
			checks = append(checks, expected{key: key, clock: proto.CloneOf(entry.Clock)})
		}
	}
	for name, entry := range delta.GetWindowLayouts() {
		if entry != nil && entry.Clock != nil {
			checks = append(checks, expected{window: true, key: name, clock: proto.CloneOf(entry.Clock)})
		}
	}
	if len(checks) == 0 {
		return nil
	}
	return func(cur *protocol.WorkspaceState) error {
		for _, chk := range checks {
			var curClock *protocol.HLC
			if chk.window {
				curClock = cur.GetWindowLayouts()[chk.key].GetClock()
			} else {
				curClock = cur.GetLayouts()[chk.key].GetClock()
			}
			if !sameLayoutHLC(curClock, chk.clock) {
				return &protocol.CodedError{
					Code:    protocol.CodeChanged,
					Message: fmt.Sprintf("layout %q changed concurrently", chk.key),
				}
			}
		}
		return nil
	}
}
