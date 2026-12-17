package layoutdoc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// homunTestCatalog wraps BuiltinCatalog and registers a plugin block with a
// structured props schema so CheckProps validation is exercised alongside
// unregistered plugin/agent blocks.
type homunTestCatalog struct {
	base Catalog
}

const (
	testSchemaBlock = "plugin:ci-status/ci"
	testFreePlugin  = "plugin:notes/board"
	testAltPlugin   = "plugin:metrics/cpu"
	testAgentBlock  = "agent:sess1/card"
	testAgentBlock2 = "agent:sess2/log-view"
)

func newHomunTestCatalog() Catalog {
	return homunTestCatalog{base: BuiltinCatalog()}
}

func (c homunTestCatalog) BlockProps(name string) (map[string]any, bool) {
	if name == testSchemaBlock {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"branch": map[string]any{"type": "string"},
				"lines":  map[string]any{"type": "integer"},
				"follow": map[string]any{"type": "boolean"},
			},
			"required":             []any{"branch"},
			"additionalProperties": false,
		}, true
	}
	return c.base.BlockProps(name)
}

var validNonRetiredBlocks = []string{
	BlockSidebar,
	BlockHeader,
	BlockFiles,
	BlockGit,
	BlockAgents,
	BlockAvatar,
	testSchemaBlock,
	testFreePlugin,
	testAltPlugin,
	testAgentBlock,
	testAgentBlock2,
}

func isBuiltinBlock(name string) bool {
	return strings.HasPrefix(name, "mako.")
}

func genValidSize() homun.Gen[float64] {
	return gen.OneOfGen(
		gen.OneOf(1.0, 48.0, 180.0, 272.0, 320.0, 640.0, float64(MaxNodeSize)),
		gen.IntRange(1, MaxNodeSize).Map(func(n int) float64 { return float64(n) }),
		gen.IntRange(1, MaxNodeSize*2-1).Map(func(n int) float64 { return float64(n) * 0.5 }),
	)
}

func genValidGrow() homun.Gen[float64] {
	return gen.OneOfGen(
		gen.OneOf(0.5, 1.0, 1.5, 2.0, 3.0),
		gen.IntRange(1, 20).Map(func(n int) float64 { return float64(n) * 0.25 }),
	)
}

func genValidGap() homun.Gen[float64] {
	return gen.OneOf(0.0, 0.0, 0.0, 2.0, 4.0, 8.0, 12.5, float64(MaxNodeSize))
}

func genPropsForBlock(block string) homun.Gen[map[string]any] {
	if block == testSchemaBlock {
		return homun.Custom(func(s *homun.Source) map[string]any {
			p := map[string]any{
				"branch": s.Draw(gen.OneOf("main", "dev", "release-1")),
			}
			if s.Draw(gen.Bool()) {
				p["lines"] = float64(s.Draw(gen.IntRange(1, 200)))
			}
			if s.Draw(gen.Bool()) {
				p["follow"] = s.Draw(gen.Bool())
			}
			return p
		})
	}
	if isBuiltinBlock(block) {
		return gen.Const[map[string]any](nil)
	}
	// Unregistered plugin or agent block: either no props or nested JSON props.
	return homun.Custom(func(s *homun.Source) map[string]any {
		if !s.Draw(gen.Bool()) {
			return nil
		}
		p := map[string]any{
			"title": s.Draw(gen.OneOf("overview", "logs", "diff")),
		}
		if s.Draw(gen.Bool()) {
			p["nested"] = map[string]any{
				"enabled": s.Draw(gen.Bool()),
				"count":   float64(s.Draw(gen.IntRange(0, 10))),
			}
		}
		if s.Draw(gen.Bool()) {
			p["tags"] = []any{
				s.Draw(gen.OneOf("alpha", "beta")),
				float64(s.Draw(gen.IntRange(1, 5))),
			}
		}
		return p
	})
}

func genBlockLeaf(allowShort bool) homun.Gen[*Node] {
	return homun.Custom(func(s *homun.Source) *Node {
		block := s.Draw(gen.OneOf(validNonRetiredBlocks...))
		props := s.Draw(genPropsForBlock(block))
		n := &Node{
			Kind:  KindBlock,
			Block: block,
			Props: props,
		}
		if allowShort && len(props) == 0 && s.Draw(gen.Bool()) {
			n.ID = block
			n.short = true
		}
		return n
	})
}

func genStackLeaf() homun.Gen[*Node] {
	return homun.Custom(func(s *homun.Source) *Node {
		nKids := s.Draw(gen.IntRange(1, 4))
		kids := make([]*Node, nKids)
		for i := range nKids {
			kids[i] = s.Draw(genBlockLeaf(true))
		}
		active := s.Draw(gen.IntRange(0, nKids-1))
		return &Node{
			Kind:     KindStack,
			Children: kids,
			Active:   active,
		}
	})
}

func applyChildPlacement(s *homun.Source, child *Node) {
	switch s.Draw(gen.IntRange(0, 3)) {
	case 0:
		// No explicit placement (keeps short flag if present).
	case 1:
		child.Size = s.Draw(genValidSize())
		child.Grow = 0
		child.Collapsible = child.Kind != KindPanes && s.Draw(gen.Bool())
		child.short = false
	case 2:
		child.Size = 0
		child.Grow = s.Draw(genValidGrow())
		child.Collapsible = false
		child.short = false
	default:
		// Sized and explicitly collapsible (when allowed).
		child.Size = s.Draw(genValidSize())
		child.Grow = 0
		child.Collapsible = child.Kind != KindPanes
		child.short = false
	}
}

func genRawTree(maxDepth int) homun.Gen[*Node] {
	base := gen.OneOfGen(
		genBlockLeaf(true),
		genStackLeaf(),
	)
	return gen.Recursive(maxDepth, base, func(sub homun.Gen[*Node]) homun.Gen[*Node] {
		return homun.Custom(func(s *homun.Source) *Node {
			kind := s.Draw(gen.OneOf(KindRow, KindColumn))
			gap := s.Draw(genValidGap())
			nKids := s.Draw(gen.IntRange(1, 3))
			kids := make([]*Node, nKids)
			for i := range nKids {
				c := s.Draw(sub)
				applyChildPlacement(s, c)
				kids[i] = c
			}
			return &Node{
				Kind:     kind,
				Gap:      gap,
				Children: kids,
			}
		})
	})
}

// trimNodeBudget ensures the tree has at most budget nodes and depth <= maxDepth
// by collapsing excess subtrees to simple block leaves before panes insertion.
func trimNodeBudget(n *Node, depth, maxDepth int, remaining *int) *Node {
	*remaining--
	if n.Kind == KindBlock || n.Kind == KindPanes {
		return n
	}
	if depth >= maxDepth || *remaining <= 0 {
		return &Node{
			Kind:        KindBlock,
			Block:       BlockGit,
			Size:        n.Size,
			Grow:        n.Grow,
			Collapsible: n.Collapsible,
		}
	}
	var kept []*Node
	for _, c := range n.Children {
		if *remaining <= 0 {
			break
		}
		if n.Kind == KindStack {
			// Stack children are always leaves.
			*remaining--
			kept = append(kept, c)
			continue
		}
		kept = append(kept, trimNodeBudget(c, depth+1, maxDepth, remaining))
	}
	if len(kept) == 0 {
		return &Node{
			Kind:        KindBlock,
			Block:       BlockGit,
			Size:        n.Size,
			Grow:        n.Grow,
			Collapsible: n.Collapsible,
		}
	}
	n.Children = kept
	if n.Kind == KindStack && n.Active >= len(n.Children) {
		n.Active = len(n.Children) - 1
	}
	return n
}

func collectRowColContainers(root *Node) []*Node {
	var out []*Node
	root.Walk(nil, func(path []*Node) bool {
		n := path[len(path)-1]
		if n.Kind == KindRow || n.Kind == KindColumn {
			out = append(out, n)
		}
		return true
	})
	return out
}

func insertMainPanes(s *homun.Source, root *Node) *Node {
	panes := &Node{Kind: KindPanes, ID: MainPanes, Panes: MainPanes}
	containers := collectRowColContainers(root)
	if len(containers) == 0 {
		// Choice 0: single-node panes root (minimal all-zero tape value).
		if !s.Draw(gen.Bool()) {
			return panes
		}
		kind := s.Draw(gen.OneOf(KindRow, KindColumn))
		applyChildPlacement(s, root)
		applyChildPlacement(s, panes)
		if s.Draw(gen.Bool()) {
			return &Node{Kind: kind, Gap: s.Draw(genValidGap()), Children: []*Node{root, panes}}
		}
		return &Node{Kind: kind, Gap: s.Draw(genValidGap()), Children: []*Node{panes, root}}
	}
	target := containers[s.Draw(gen.IntRange(0, len(containers)-1))]
	applyChildPlacement(s, panes)
	at := s.Draw(gen.IntRange(0, len(target.Children)))
	target.Children = append(target.Children[:at], append([]*Node{panes}, target.Children[at:]...)...)
	return root
}

func assignUniqueIDs(root *Node) {
	used := map[string]bool{}
	seq := 0
	nextID := func(prefix string) string {
		for {
			cand := fmt.Sprintf("%s%d", prefix, seq)
			seq++
			if !used[cand] {
				used[cand] = true
				return cand
			}
		}
	}
	root.Walk(nil, func(path []*Node) bool {
		n := path[len(path)-1]
		switch n.Kind {
		case KindPanes:
			if !used[MainPanes] {
				n.ID = MainPanes
				used[MainPanes] = true
			} else {
				n.ID = nextID("panes-")
			}
		case KindBlock:
			if n.short && !used[n.Block] && n.Size == 0 && n.Grow == 0 && !n.Collapsible && len(n.Props) == 0 {
				n.ID = n.Block
				used[n.Block] = true
			} else {
				n.short = false
				n.ID = nextID("blk-")
			}
		case KindStack:
			n.ID = nextID("stk-")
		case KindRow:
			n.ID = nextID("row-")
		case KindColumn:
			n.ID = nextID("col-")
		}
		return true
	})
}

func normalizeRootPlacement(root *Node) {
	root.Size = 0
	root.Grow = 0
	root.Collapsible = false
}

func genValidDoc() homun.Gen[*Doc] {
	return homun.Custom(func(s *homun.Source) *Doc {
		rootBudget := 100
		root := trimNodeBudget(s.Draw(genRawTree(4)), 1, MaxDepth-2, &rootBudget)
		root = insertMainPanes(s, root)
		normalizeRootPlacement(root)
		assignUniqueIDs(root)

		var compact *Node
		if s.Draw(gen.Bool()) {
			compactBudget := 100
			c := trimNodeBudget(s.Draw(genRawTree(3)), 1, MaxDepth-2, &compactBudget)
			if s.Draw(gen.Bool()) {
				c = insertMainPanes(s, c)
			}
			normalizeRootPlacement(c)
			assignUniqueIDs(c)
			compact = c
		}

		// Exercise v1, v2, and future versions > Version.
		ver := s.Draw(gen.OneOf(1, 1, 2, 2, 3, 5))
		return &Doc{
			Version: ver,
			Root:    root,
			Compact: compact,
		}
	})
}

func treeFeatures(root *Node) (maxDepth, nodeCount, panesCount int, hasStack, hasShort, hasCollapsible, hasGrow, hasGap, hasProps bool) {
	if root == nil {
		return
	}
	root.Walk(nil, func(path []*Node) bool {
		if len(path) > maxDepth {
			maxDepth = len(path)
		}
		nodeCount++
		n := path[len(path)-1]
		switch n.Kind {
		case KindStack:
			hasStack = true
		case KindPanes:
			panesCount++
		}
		if n.short {
			hasShort = true
		}
		if n.Collapsible {
			hasCollapsible = true
		}
		if n.Grow > 0 {
			hasGrow = true
		}
		if n.Gap > 0 {
			hasGap = true
		}
		if len(n.Props) > 0 {
			hasProps = true
		}
		return true
	})
	return
}

func expectedPagesOracle(d *Doc) []Page {
	if d == nil {
		return nil
	}
	src := d.Compact
	if src == nil {
		src = d.Root
	}
	if src == nil {
		return nil
	}
	var want []Page
	var visit func(n *Node)
	visit = func(n *Node) {
		if n.Kind == KindBlock && n.Block != BlockSidebar && n.Block != BlockHeader {
			want = append(want, Page{ID: n.ID, Block: n.Block, Props: n.Props})
		}
		for _, c := range n.Children {
			visit(c)
		}
	}
	visit(src)
	return want
}

func mutateTreeInPlace(root *Node) {
	if root == nil {
		return
	}
	root.Walk(nil, func(path []*Node) bool {
		n := path[len(path)-1]
		n.ID = "mutated-" + n.ID
		n.Size += 13
		n.Gap += 7
		n.Active = 999
		if n.Props != nil {
			n.Props["__mutated__"] = true
			for k, v := range n.Props {
				if m, ok := v.(map[string]any); ok {
					m["__nested_mutated__"] = "yes"
				}
				if arr, ok := v.([]any); ok && len(arr) > 0 {
					arr[0] = "__elem_mutated__"
				}
				_ = k
			}
		}
		return true
	})
	root.Children = append(root.Children, Short(BlockGit))
}

func equalDoc(a, b *Doc) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Version == b.Version && equalNode(a.Root, b.Root) && equalNode(a.Compact, b.Compact)
}

func equalNode(a, b *Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.ID != b.ID || a.Block != b.Block || a.Panes != b.Panes ||
		a.Size != b.Size || a.Grow != b.Grow || a.Gap != b.Gap ||
		a.Collapsible != b.Collapsible || a.Active != b.Active || a.short != b.short {
		return false
	}
	if !equalProps(a.Props, b.Props) {
		return false
	}
	if len(a.Children) != len(b.Children) {
		return false
	}
	for i := range a.Children {
		if !equalNode(a.Children[i], b.Children[i]) {
			return false
		}
	}
	return true
}

func equalProps(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	if (a == nil) != (b == nil) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !equalJSONVal(va, vb) {
			return false
		}
	}
	return true
}

func equalJSONVal(a, b any) bool {
	switch va := a.(type) {
	case map[string]any:
		vb, ok := b.(map[string]any)
		return ok && equalProps(va, vb)
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !equalJSONVal(va[i], vb[i]) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}

func equalPages(a, b []Page) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Block != b[i].Block || !equalProps(a[i].Props, b[i].Props) {
			return false
		}
	}
	return true
}

func TestLayoutDocRecursiveRoundTripAndCompactHomun(t *testing.T) {
	cat := newHomunTestCatalog()
	builtinCat := BuiltinCatalog()
	docGen := genValidDoc()

	homun.Check(t, func(t *homun.T) {
		d := t.Draw("doc", docGen)

		rootDepth, _, _, hasStack, hasShort, hasCollapsible, hasGrow, hasGap, hasProps := treeFeatures(d.Root)
		_, _, compactPanes, cStack, cShort, cCollapsible, cGrow, cGap, cProps := treeFeatures(d.Compact)

		// 1. Every generated Doc passes Check against both custom and builtin catalogs.
		if err := d.Check(cat); err != nil {
			t.Fatalf("generated doc failed Check(cat): %v", err)
		}
		if err := d.Check(builtinCat); err != nil {
			t.Fatalf("generated doc failed Check(BuiltinCatalog): %v", err)
		}

		// 2. Written() version contract.
		gotWritten := d.Written()
		switch {
		case d.Version > Version:
			if gotWritten != d.Version {
				t.Fatalf("Written() = %d for future version %d", gotWritten, d.Version)
			}
		case d.Compact != nil:
			if gotWritten != VersionVariants {
				t.Fatalf("Written() = %d with Compact, want %d", gotWritten, VersionVariants)
			}
		default:
			if gotWritten != 1 {
				t.Fatalf("Written() = %d without Compact (Version=%d), want 1", gotWritten, d.Version)
			}
		}

		// 3. Marshal -> Parse -> Marshal round-trip + Canonical equality.
		raw1, err := json.Marshal(d)
		if err != nil {
			t.Fatalf("Marshal(d): %v", err)
		}
		parsed, err := Parse(raw1, cat)
		if err != nil {
			t.Fatalf("Parse(Marshal(d)): %v\njson=%s", err, raw1)
		}
		if parsed.Version != gotWritten {
			t.Fatalf("parsed.Version = %d, want Written()=%d", parsed.Version, gotWritten)
		}
		raw2, err := json.Marshal(parsed)
		if err != nil {
			t.Fatalf("Marshal(parsed): %v", err)
		}
		if !bytes.Equal(raw1, raw2) {
			t.Fatalf("Marshal -> Parse -> Marshal mismatch:\n1: %s\n2: %s", raw1, raw2)
		}
		wantStruct := d.Clone()
		wantStruct.Version = gotWritten
		if !equalDoc(parsed, wantStruct) {
			t.Fatalf("structural round-trip mismatch:\nparsed=%+v\nwant=  %+v", parsed, wantStruct)
		}
		canon, canonDoc, err := Canonical(raw1, cat)
		if err != nil {
			t.Fatalf("Canonical(raw1): %v", err)
		}
		if !bytes.Equal(canon, raw1) {
			t.Fatalf("Canonical mismatch:\ncanon=%s\nraw1= %s", canon, raw1)
		}
		if !equalDoc(canonDoc, parsed) {
			t.Fatalf("Canonical doc != Parse doc")
		}

		// 4. Node(id) lookup finds every node in Root accurately.
		d.Root.Walk(nil, func(path []*Node) bool {
			n := path[len(path)-1]
			if got := d.Node(n.ID); got != n {
				t.Fatalf("d.Node(%q) = %p, want %p", n.ID, got, n)
			}
			return true
		})

		// 5. Clone() produces a deep independent copy.
		cloned := d.Clone()
		if !equalDoc(cloned, d) {
			t.Fatalf("Clone() != original")
		}
		cloned.Version = 999
		mutateTreeInPlace(cloned.Root)
		mutateTreeInPlace(cloned.Compact)
		afterMutRaw, err := json.Marshal(d)
		if err != nil {
			t.Fatalf("Marshal(d) after mutating clone: %v", err)
		}
		if !bytes.Equal(raw1, afterMutRaw) {
			t.Fatalf("mutating Clone() mutated original doc:\nbefore=%s\nafter= %s", raw1, afterMutRaw)
		}
		if err := d.Check(cat); err != nil {
			t.Fatalf("original doc failed Check after mutating clone: %v", err)
		}

		// 6. Pages(d) folds any valid Doc cleanly and preserves page invariants.
		pages := Pages(d)
		wantPages := expectedPagesOracle(d)
		if !equalPages(pages, wantPages) {
			t.Fatalf("Pages(d) mismatch:\ngot =%#v\nwant=%#v", pages, wantPages)
		}
		if !equalPages(pages, Pages(parsed)) {
			t.Fatalf("Pages(d) != Pages(parsed)")
		}
		seenPageIDs := make(map[string]bool, len(pages))
		for _, p := range pages {
			if !nodeIDPattern.MatchString(p.ID) {
				t.Fatalf("invalid page ID %q", p.ID)
			}
			if seenPageIDs[p.ID] {
				t.Fatalf("duplicate page ID %q", p.ID)
			}
			seenPageIDs[p.ID] = true
			if err := CheckBlockName(p.Block); err != nil {
				t.Fatalf("invalid page block %q: %v", p.Block, err)
			}
			if p.Block == BlockSidebar || p.Block == BlockHeader {
				t.Fatalf("Pages included frame block %q", p.Block)
			}
		}
		if _, err := json.Marshal(pages); err != nil {
			t.Fatalf("Marshal(Pages(d)): %v", err)
		}

		// Placement / active invariance of Pages.
		tweaked := d.Clone()
		tweakRoot := tweaked.Compact
		if tweakRoot == nil {
			tweakRoot = tweaked.Root
		}
		tweakRoot.Walk(nil, func(path []*Node) bool {
			n := path[len(path)-1]
			if len(path) > 1 && path[len(path)-2].Kind != KindStack {
				n.Size = 123
				n.Grow = 0
				n.Collapsible = n.Kind != KindPanes
			}
			if n.Kind == KindRow || n.Kind == KindColumn {
				n.Gap = 16
			}
			if n.Kind == KindStack && len(n.Children) > 0 {
				n.Active = len(n.Children) - 1
			}
			return true
		})
		if !equalPages(Pages(tweaked), pages) {
			t.Fatalf("Pages changed when only placement/gap/active were modified")
		}

		// 7. Apply contract with future versions and Compact preservation.
		if d.Version > Version {
			beforeApply := d.Clone()
			if _, err := Apply(d, []Op{{Op: "remove", ID: d.Root.ID}}, cat); err == nil {
				t.Fatalf("Apply succeeded on future version %d", d.Version)
			}
			if !equalDoc(d, beforeApply) {
				t.Fatalf("Apply mutated future-version doc on error")
			}
		} else if d.Compact != nil && isContainer(d.Root) {
			// Verify Apply updates Root while keeping Compact deeply intact.
			beforeApply := d.Clone()
			var op Op
			if d.Root.Kind == KindStack {
				z := 0
				op = Op{Op: "select", ID: d.Root.ID, Active: &z}
			} else {
				op = Op{Op: "insert", Parent: d.Root.ID, Node: mustRawNode(&Node{Kind: KindBlock, ID: "patch-compact-probe", Block: testFreePlugin})}
			}
			_, curNodes, _ := treeDepthNodesStacks(d.Root)
			_, cNodes, _ := treeDepthNodesStacks(d.Compact)
			if curNodes+cNodes+1 <= MaxNodes {
				patched, err := Apply(d, []Op{op}, cat)
				if err != nil {
					t.Fatalf("Apply on compact doc failed: %v", err)
				}
				if !equalDoc(d, beforeApply) {
					t.Fatalf("Apply mutated original compact doc")
				}
				if !equalNode(patched.Compact, d.Compact) {
					t.Fatalf("Apply altered Compact variant")
				}
				if patched.Compact == d.Compact {
					t.Fatalf("Apply aliased Compact root pointer")
				}
			}
		}

		// 8. Retired block (mako.forge) migration always yields a canonical,
		// re-parseable document without corrupting non-stack Active fields.
		if d.Version <= Version && (d.Root.Kind == KindRow || d.Root.Kind == KindColumn) && d.Node(BlockForge) == nil && d.Node(BlockGit) == nil {
			_, curNodes, _ := treeDepthNodesStacks(d.Root)
			_, cNodes, _ := treeDepthNodesStacks(d.Compact)
			if curNodes+cNodes+2 <= MaxNodes {
				withForge := d.Clone()
				// Place mako.forge at index 0 and mako.git at the end so
				// retireNode removes child 0 while its successor sits at index >= 1.
				withForge.Root.Children = append([]*Node{Short(BlockForge)}, withForge.Root.Children...)
				withForge.Root.Children = append(withForge.Root.Children, Short(BlockGit))
				forgeRaw, err := json.Marshal(withForge)
				if err != nil {
					t.Fatalf("Marshal(withForge): %v", err)
				}
				migrated, err := Parse(forgeRaw, cat)
				if err != nil {
					t.Fatalf("Parse(withForge): %v\njson=%s", err, forgeRaw)
				}
				if migrated.Root.Active != 0 {
					t.Fatalf("retireTree set Active=%d on non-stack root %q (%s)", migrated.Root.Active, migrated.Root.ID, migrated.Root.Kind)
				}
				migRaw, err := json.Marshal(migrated)
				if err != nil {
					t.Fatalf("Marshal(migrated): %v", err)
				}
				reparsed, err := Parse(migRaw, cat)
				if err != nil {
					t.Fatalf("re-Parse after retireTree failed: %v\njson=%s", err, migRaw)
				}
				if !equalDoc(reparsed, migrated) {
					t.Fatalf("migrated doc did not round-trip identically")
				}
			}
		}

		// Distribution guards.
		t.Cover("has_compact", 25, d.Compact != nil)
		t.Cover("no_compact", 25, d.Compact == nil)
		t.Cover("future_version", 15, d.Version > Version)
		t.Cover("has_stack", 25, hasStack || cStack)
		t.Cover("has_short_block", 25, hasShort || cShort)
		t.Cover("nested_depth_ge_3", 25, rootDepth >= 3)
		t.Cover("has_collapsible", 20, hasCollapsible || cCollapsible)
		t.Cover("has_grow", 20, hasGrow || cGrow)
		t.Cover("has_gap", 20, hasGap || cGap)
		t.Cover("has_props", 25, hasProps || cProps)
		t.Cover("compact_with_panes", 10, d.Compact != nil && compactPanes == 1)
		t.Cover("compact_without_panes", 10, d.Compact != nil && compactPanes == 0)
		t.Cover("pages_non_empty", 30, len(pages) > 0)
	}, homun.WithChecks(200), homun.WithPropID("layoutdoc_recursive_roundtrip_compact"))
}

// ---------------------------------------------------------------------------
// Stateful patch testing
// ---------------------------------------------------------------------------

type patchSUT struct {
	doc          *Doc
	cat          Catalog
	rev          uint64
	lastVerified uint64
}

type applyOutcome struct {
	next      *Doc
	err       error
	mutated   bool
	sharedPtr bool
}

func collectNodePtrs(root *Node) map[*Node]bool {
	out := map[*Node]bool{}
	if root == nil {
		return out
	}
	root.Walk(nil, func(path []*Node) bool {
		out[path[len(path)-1]] = true
		return true
	})
	return out
}

func (s *patchSUT) apply(ops []Op) applyOutcome {
	beforeClone := s.doc.Clone()
	beforePtrs := collectNodePtrs(s.doc.Root)
	if s.doc.Compact != nil {
		for p := range collectNodePtrs(s.doc.Compact) {
			beforePtrs[p] = true
		}
	}

	next, err := Apply(s.doc, ops, s.cat)

	// Immutability check (both on success and on error).
	mutated := !equalDoc(s.doc, beforeClone)

	sharedPtr := false
	if err == nil && next != nil {
		next.Root.Walk(nil, func(path []*Node) bool {
			if beforePtrs[path[len(path)-1]] {
				sharedPtr = true
				return false
			}
			return true
		})
		if next.Compact != nil && !sharedPtr {
			next.Compact.Walk(nil, func(path []*Node) bool {
				if beforePtrs[path[len(path)-1]] {
					sharedPtr = true
					return false
				}
				return true
			})
		}
		s.doc = next
		s.rev++
	}

	return applyOutcome{
		next:      next,
		err:       err,
		mutated:   mutated,
		sharedPtr: sharedPtr,
	}
}

type patchModel struct {
	doc     *Doc
	nextSeq int

	// Coverage trackers for unbiased ModeCheck iterations.
	insertOK                    bool
	removeOK                    bool
	moveOK                      bool
	resizeOK                    bool
	selectByIndexOK             bool
	selectByBlockOK             bool
	stackInsertBeforeOrAtActive bool
	stackInsertAfterActive      bool
	stackRemoveBeforeActive     bool
	stackRemoveAfterActive      bool
	stackRemoveActive           bool
	cycleSelfRejected           bool
	cycleDescendantRejected     bool
	invalidDupID                bool
	invalidRemoveRootOrPanes    bool
	invalidResize               bool
	invalidOutOfRange           bool
	multiOpOK                   bool
	multiOpRollback             bool
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneOp(op Op) Op {
	c := op
	c.Index = cloneIntPtr(op.Index)
	c.Size = cloneFloatPtr(op.Size)
	c.Grow = cloneFloatPtr(op.Grow)
	c.Active = cloneIntPtr(op.Active)
	switch v := op.Node.(type) {
	case json.RawMessage:
		c.Node = json.RawMessage(bytes.Clone(v))
	case *Node:
		c.Node = v.clone()
	default:
		c.Node = cloneAny(v)
	}
	return c
}

func cloneOps(ops []Op) []Op {
	if ops == nil {
		return nil
	}
	out := make([]Op, len(ops))
	for i, op := range ops {
		out[i] = cloneOp(op)
	}
	return out
}

type nodeInfo struct {
	node   *Node
	parent *Node
	index  int
	depth  int
	height int
	hasPan bool
}

func inspectTree(root *Node) []nodeInfo {
	var infos []nodeInfo
	var walk func(n, parent *Node, idx, depth int) (height int, hasPanes bool)
	walk = func(n, parent *Node, idx, depth int) (int, bool) {
		pos := len(infos)
		infos = append(infos, nodeInfo{
			node:   n,
			parent: parent,
			index:  idx,
			depth:  depth,
		})
		h := 1
		hp := n.Kind == KindPanes
		for i, c := range n.Children {
			ch, chp := walk(c, n, i, depth+1)
			if ch+1 > h {
				h = ch + 1
			}
			hp = hp || chp
		}
		infos[pos].height = h
		infos[pos].hasPan = hp
		return h, hp
	}
	if root != nil {
		walk(root, nil, -1, 1)
	}
	return infos
}

func isContainer(n *Node) bool {
	return n.Kind == KindRow || n.Kind == KindColumn || n.Kind == KindStack
}

func treeDepthNodesStacks(root *Node) (depth, nodes, stacks int) {
	if root == nil {
		return 0, 0, 0
	}
	root.Walk(nil, func(path []*Node) bool {
		nodes++
		if len(path) > depth {
			depth = len(path)
		}
		if path[len(path)-1].Kind == KindStack {
			stacks++
		}
		return true
	})
	return
}

func isDescendant(anc, cand *Node) bool {
	found := false
	anc.Walk(nil, func(path []*Node) bool {
		if path[len(path)-1] == cand {
			found = true
			return false
		}
		return true
	})
	return found
}

func verifyNoCyclesAndUniqueIDs(root *Node) error {
	if root == nil {
		return fmt.Errorf("nil root")
	}
	visitedPtrs := map[*Node]bool{}
	seenIDs := map[string]bool{}
	var walk func(n *Node) error
	walk = func(n *Node) error {
		if visitedPtrs[n] {
			return fmt.Errorf("pointer cycle detected at node %q", n.ID)
		}
		visitedPtrs[n] = true
		if seenIDs[n.ID] {
			return fmt.Errorf("duplicate node ID %q", n.ID)
		}
		seenIDs[n.ID] = true
		for _, c := range n.Children {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

func mustRawNode(n *Node) json.RawMessage {
	b, err := json.Marshal(n)
	if err != nil {
		panic(err)
	}
	return json.RawMessage(b)
}

type insertArgs struct {
	op          Op
	addedNodes  int
	addedHeight int
	parentDepth int
	seqAdvance  int
}

func cloneInsertArgs(a insertArgs) insertArgs {
	a.op = cloneOp(a.op)
	return a
}

type invalidArgs struct {
	ops  []Op
	kind string
}

func cloneInvalidArgs(a invalidArgs) invalidArgs {
	a.ops = cloneOps(a.ops)
	return a
}

type multiOpArgs struct {
	ops        []Op
	expectErr  bool
	seqAdvance int
}

func cloneMultiOpArgs(a multiOpArgs) multiOpArgs {
	a.ops = cloneOps(a.ops)
	return a
}

func TestLayoutDocPatchStatefulHomun(t *testing.T) {
	cat := newHomunTestCatalog()

	// Rule 1: Valid Insert (blocks, short blocks, stacks, rows, columns).
	insertRule := stateful.Rule("Insert", 7,
		func(m patchModel) homun.Gen[insertArgs] {
			infos := inspectTree(m.doc.Root)
			var stackContainers, boxContainers []nodeInfo
			for _, inf := range infos {
				if !isContainer(inf.node) || inf.depth >= MaxDepth {
					continue
				}
				if inf.node.Kind == KindStack {
					stackContainers = append(stackContainers, inf)
				} else {
					boxContainers = append(boxContainers, inf)
				}
			}
			return homun.Custom(func(s *homun.Source) insertArgs {
				var target nodeInfo
				switch {
				case len(stackContainers) > 0 && len(boxContainers) > 0:
					if s.Draw(gen.Bool()) {
						target = stackContainers[s.Draw(gen.IntRange(0, len(stackContainers)-1))]
					} else {
						target = boxContainers[s.Draw(gen.IntRange(0, len(boxContainers)-1))]
					}
				case len(stackContainers) > 0:
					target = stackContainers[s.Draw(gen.IntRange(0, len(stackContainers)-1))]
				case len(boxContainers) > 0:
					target = boxContainers[s.Draw(gen.IntRange(0, len(boxContainers)-1))]
				default:
					return insertArgs{}
				}
				var idx *int
				if target.node.Kind == KindStack {
					// Deliberately cover before/at Active, after Active, and nil (append).
					switch s.Draw(gen.IntRange(0, 2)) {
					case 0:
						v := s.Draw(gen.IntRange(0, target.node.Active))
						idx = &v
					case 1:
						v := s.Draw(gen.IntRange(target.node.Active+1, len(target.node.Children)))
						idx = &v
					default:
						idx = nil
					}
				} else if s.Draw(gen.Bool()) {
					v := s.Draw(gen.IntRange(0, len(target.node.Children)))
					idx = &v
				}
				seq := m.nextSeq
				freshID := func(prefix string) string {
					id := fmt.Sprintf("%s%d", prefix, seq)
					seq++
					return id
				}
				var nodeVal any
				addedNodes := 1
				addedHeight := 1
				if target.node.Kind == KindStack {
					block := s.Draw(gen.OneOf(validNonRetiredBlocks...))
					props := s.Draw(genPropsForBlock(block))
					if len(props) == 0 && m.doc.Node(block) == nil && s.Draw(gen.Bool()) {
						nodeVal = block // bare short block name
					} else {
						nodeVal = mustRawNode(&Node{
							Kind:  KindBlock,
							ID:    freshID("sb-"),
							Block: block,
							Props: props,
						})
					}
				} else {
					maxKind := 3
					if target.depth >= MaxDepth-1 {
						maxKind = 0 // only leaves fit under MaxDepth
					}
					switch s.Draw(gen.IntRange(0, maxKind)) {
					case 0: // Block
						block := s.Draw(gen.OneOf(validNonRetiredBlocks...))
						props := s.Draw(genPropsForBlock(block))
						if len(props) == 0 && m.doc.Node(block) == nil && s.Draw(gen.Bool()) {
							nodeVal = block
						} else {
							n := &Node{Kind: KindBlock, ID: freshID("b-"), Block: block, Props: props}
							applyChildPlacement(s, n)
							nodeVal = mustRawNode(n)
						}
					case 1: // Stack of 1..3 blocks
						nKids := s.Draw(gen.IntRange(1, 3))
						kids := make([]*Node, nKids)
						for i := range nKids {
							blk := s.Draw(gen.OneOf(validNonRetiredBlocks...))
							kids[i] = &Node{
								Kind:  KindBlock,
								ID:    freshID("stkb-"),
								Block: blk,
								Props: s.Draw(genPropsForBlock(blk)),
							}
						}
						st := &Node{
							Kind:     KindStack,
							ID:       freshID("stk-"),
							Children: kids,
							Active:   s.Draw(gen.IntRange(0, nKids-1)),
						}
						applyChildPlacement(s, st)
						nodeVal = mustRawNode(st)
						addedNodes = 1 + nKids
						addedHeight = 2
					default: // Row or Column with 1..2 block children
						kind := s.Draw(gen.OneOf(KindRow, KindColumn))
						nKids := s.Draw(gen.IntRange(1, 2))
						kids := make([]*Node, nKids)
						for i := range nKids {
							blk := s.Draw(gen.OneOf(validNonRetiredBlocks...))
							c := &Node{
								Kind:  KindBlock,
								ID:    freshID("subb-"),
								Block: blk,
								Props: s.Draw(genPropsForBlock(blk)),
							}
							applyChildPlacement(s, c)
							kids[i] = c
						}
						box := &Node{
							Kind:     kind,
							ID:       freshID("box-"),
							Gap:      s.Draw(genValidGap()),
							Children: kids,
						}
						applyChildPlacement(s, box)
						nodeVal = mustRawNode(box)
						addedNodes = 1 + nKids
						addedHeight = 2
					}
				}
				return insertArgs{
					op:          Op{Op: "insert", Parent: target.node.ID, Index: idx, Node: nodeVal},
					addedNodes:  addedNodes,
					addedHeight: addedHeight,
					parentDepth: target.depth,
					seqAdvance:  seq - m.nextSeq,
				}
			})
		},
		func(sut *patchSUT, a insertArgs) applyOutcome {
			return sut.apply([]Op{a.op})
		},
		func(m *patchModel, a insertArgs, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on insert %+v", a.op)
			}
			_, curNodes, _ := treeDepthNodesStacks(m.doc.Root)
			withinBounds := curNodes+a.addedNodes <= MaxNodes && a.parentDepth+a.addedHeight <= MaxDepth
			if !withinBounds {
				if got.err == nil {
					return fmt.Errorf("expected bounds error on insert, got nil")
				}
				return nil
			}
			if got.err != nil {
				return fmt.Errorf("valid insert failed: %v (op=%+v)", got.err, a.op)
			}
			if got.sharedPtr {
				return fmt.Errorf("Apply output shares Node pointers with input")
			}

			// Verify Stack.Active preservation contract.
			oldParent := m.doc.Node(a.op.Parent)
			newParent := got.next.Node(a.op.Parent)
			if oldParent.Kind == KindStack {
				at := len(oldParent.Children)
				if a.op.Index != nil {
					at = *a.op.Index
				}
				oldActiveID := oldParent.Children[oldParent.Active].ID
				wantActive := oldParent.Active
				if at <= oldParent.Active {
					wantActive++
					m.stackInsertBeforeOrAtActive = true
				} else {
					m.stackInsertAfterActive = true
				}
				if newParent.Active != wantActive {
					return fmt.Errorf("stack %q active after insert at %d (was %d): got %d, want %d",
						oldParent.ID, at, oldParent.Active, newParent.Active, wantActive)
				}
				if newParent.Children[newParent.Active].ID != oldActiveID {
					return fmt.Errorf("stack %q active child changed on insert: got %q, want %q",
						oldParent.ID, newParent.Children[newParent.Active].ID, oldActiveID)
				}
			}

			m.doc = got.next.Clone()
			m.nextSeq += a.seqAdvance
			m.insertOK = true
			return nil
		},
		stateful.RuleOpts[patchModel, insertArgs]{
			Pre: func(m patchModel, _ insertArgs) bool {
				_, nodes, _ := treeDepthNodesStacks(m.doc.Root)
				return nodes < 64
			},
			CloneArgs: cloneInsertArgs,
		},
	)

	// Rule 2: Valid Remove (leaves or subtrees not containing panes, keeping parent non-empty).
	removeRule := stateful.Rule("Remove", 6,
		func(m patchModel) homun.Gen[Op] {
			infos := inspectTree(m.doc.Root)
			var stackBeforeActive, stackOther, otherRemovable []string
			for _, inf := range infos {
				if inf.parent == nil || inf.hasPan || len(inf.parent.Children) < 2 {
					continue
				}
				if inf.parent.Kind == KindStack {
					if inf.index < inf.parent.Active {
						stackBeforeActive = append(stackBeforeActive, inf.node.ID)
					} else {
						stackOther = append(stackOther, inf.node.ID)
					}
				} else {
					otherRemovable = append(otherRemovable, inf.node.ID)
				}
			}
			return homun.Custom(func(s *homun.Source) Op {
				// Bias toward stack children (especially before Active when available)
				// so all stack-active adjustment branches are exercised thoroughly.
				var pools [][]string
				if len(stackBeforeActive) > 0 {
					pools = append(pools, stackBeforeActive)
				}
				if len(stackOther) > 0 {
					pools = append(pools, stackOther)
				}
				if len(otherRemovable) > 0 {
					pools = append(pools, otherRemovable)
				}
				if len(pools) == 0 {
					return Op{Op: "remove", ID: ""}
				}
				pool := pools[s.Draw(gen.IntRange(0, len(pools)-1))]
				id := pool[s.Draw(gen.IntRange(0, len(pool)-1))]
				return Op{Op: "remove", ID: id}
			})
		},
		func(sut *patchSUT, op Op) applyOutcome {
			return sut.apply([]Op{op})
		},
		func(m *patchModel, op Op, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on remove %+v", op)
			}
			if got.err != nil {
				return fmt.Errorf("valid remove %q failed: %v", op.ID, got.err)
			}
			if got.sharedPtr {
				return fmt.Errorf("Apply output shares Node pointers with input")
			}
			if got.next.Node(op.ID) != nil {
				return fmt.Errorf("removed node %q still present", op.ID)
			}

			// Verify Stack.Active contract when removing from a stack.
			path := m.doc.PathTo(func(n *Node) bool { return n.ID == op.ID })
			oldParent := path[len(path)-2]
			if oldParent.Kind == KindStack {
				removedIdx := slices.IndexFunc(oldParent.Children, func(c *Node) bool { return c.ID == op.ID })
				oldActive := oldParent.Active
				oldActiveID := oldParent.Children[oldActive].ID
				wantActive := oldActive
				if oldActive >= removedIdx && oldActive > 0 {
					wantActive--
				}
				newParent := got.next.Node(oldParent.ID)
				if newParent.Active != wantActive {
					return fmt.Errorf("stack %q active after removing idx %d (was %d): got %d, want %d",
						oldParent.ID, removedIdx, oldActive, newParent.Active, wantActive)
				}
				switch {
				case removedIdx < oldActive:
					m.stackRemoveBeforeActive = true
					if newParent.Children[newParent.Active].ID != oldActiveID {
						return fmt.Errorf("stack %q active child changed after removing before active: got %q, want %q",
							oldParent.ID, newParent.Children[newParent.Active].ID, oldActiveID)
					}
				case removedIdx > oldActive:
					m.stackRemoveAfterActive = true
					if newParent.Children[newParent.Active].ID != oldActiveID {
						return fmt.Errorf("stack %q active child changed after removing after active: got %q, want %q",
							oldParent.ID, newParent.Children[newParent.Active].ID, oldActiveID)
					}
				default:
					m.stackRemoveActive = true
				}
			}

			m.doc = got.next.Clone()
			m.removeOK = true
			return nil
		},
		stateful.RuleOpts[patchModel, Op]{
			Pre: func(m patchModel, _ Op) bool {
				for _, inf := range inspectTree(m.doc.Root) {
					if inf.parent != nil && !inf.hasPan && len(inf.parent.Children) >= 2 {
						return true
					}
				}
				return false
			},
			CloneArgs: cloneOp,
		},
	)

	// Rule 3: Valid Move (reordering within a parent or moving across containers).
	moveRule := stateful.Rule("Move", 5,
		func(m patchModel) homun.Gen[Op] {
			infos := inspectTree(m.doc.Root)
			type moveCand struct {
				targetID string
				destID   string
				maxIndex int
			}
			var cands []moveCand
			for _, src := range infos {
				if src.parent == nil {
					continue
				}
				for _, dst := range infos {
					if !isContainer(dst.node) {
						continue
					}
					if isDescendant(src.node, dst.node) {
						continue
					}
					if src.parent != dst.node && len(src.parent.Children) < 2 {
						continue
					}
					if dst.node.Kind == KindStack {
						if src.node.Kind != KindBlock || src.node.Size > 0 || src.node.Grow > 0 || src.node.Collapsible {
							continue
						}
					}
					if dst.depth+src.height > MaxDepth {
						continue
					}
					maxIdx := len(dst.node.Children)
					if src.parent == dst.node {
						maxIdx-- // length after removal before re-insert
					}
					cands = append(cands, moveCand{
						targetID: src.node.ID,
						destID:   dst.node.ID,
						maxIndex: maxIdx,
					})
				}
			}
			return homun.Custom(func(s *homun.Source) Op {
				if len(cands) == 0 {
					return Op{Op: "move"}
				}
				c := cands[s.Draw(gen.IntRange(0, len(cands)-1))]
				var idx *int
				if s.Draw(gen.Bool()) {
					v := s.Draw(gen.IntRange(0, c.maxIndex))
					idx = &v
				}
				return Op{Op: "move", ID: c.targetID, Parent: c.destID, Index: idx}
			})
		},
		func(sut *patchSUT, op Op) applyOutcome {
			return sut.apply([]Op{op})
		},
		func(m *patchModel, op Op, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on move %+v", op)
			}
			if got.err != nil {
				return fmt.Errorf("valid move %+v failed: %v", op, got.err)
			}
			if got.sharedPtr {
				return fmt.Errorf("Apply output shares Node pointers with input")
			}

			// Verify moved node landed in destination at expected index with short cleared.
			oldPath := m.doc.PathTo(func(n *Node) bool { return n.ID == op.ID })
			oldSrc := oldPath[len(oldPath)-2]
			oldDst := m.doc.Node(op.Parent)
			srcIdx := slices.IndexFunc(oldSrc.Children, func(c *Node) bool { return c.ID == op.ID })

			newDst := got.next.Node(op.Parent)
			dstLenAfterRemove := len(oldDst.Children)
			if oldSrc == oldDst {
				dstLenAfterRemove--
			}
			wantIdx := dstLenAfterRemove
			if op.Index != nil {
				wantIdx = *op.Index
			}
			if wantIdx < 0 || wantIdx >= len(newDst.Children) || newDst.Children[wantIdx].ID != op.ID {
				return fmt.Errorf("moved node %q not at expected index %d of %q", op.ID, wantIdx, op.Parent)
			}
			if newDst.Children[wantIdx].short {
				return fmt.Errorf("moved node %q retained short=true", op.ID)
			}

			// Verify Stack.Active tracking for source and destination stacks.
			if oldSrc == oldDst && oldSrc.Kind == KindStack {
				wantActive := oldSrc.Active
				if wantActive >= srcIdx && wantActive > 0 {
					wantActive--
				}
				if wantIdx <= wantActive && dstLenAfterRemove > 0 {
					wantActive++
				}
				if newDst.Active != wantActive {
					return fmt.Errorf("intra-stack move %q active = %d, want %d", oldSrc.ID, newDst.Active, wantActive)
				}
			} else {
				if oldSrc.Kind == KindStack {
					wantSrcActive := oldSrc.Active
					if wantSrcActive >= srcIdx && wantSrcActive > 0 {
						wantSrcActive--
					}
					if newSrc := got.next.Node(oldSrc.ID); newSrc.Active != wantSrcActive {
						return fmt.Errorf("move-out stack %q active = %d, want %d", oldSrc.ID, newSrc.Active, wantSrcActive)
					}
				}
				if oldDst.Kind == KindStack {
					oldDstActiveID := oldDst.Children[oldDst.Active].ID
					wantDstActive := oldDst.Active
					if wantIdx <= oldDst.Active {
						wantDstActive++
					}
					if newDst.Active != wantDstActive || newDst.Children[newDst.Active].ID != oldDstActiveID {
						return fmt.Errorf("move-in stack %q active = %d (%q), want %d (%q)",
							oldDst.ID, newDst.Active, newDst.Children[newDst.Active].ID, wantDstActive, oldDstActiveID)
					}
				}
			}

			m.doc = got.next.Clone()
			m.moveOK = true
			return nil
		},
		stateful.RuleOpts[patchModel, Op]{
			Pre: func(m patchModel, _ Op) bool {
				infos := inspectTree(m.doc.Root)
				for _, src := range infos {
					if src.parent == nil {
						continue
					}
					for _, dst := range infos {
						if !isContainer(dst.node) || isDescendant(src.node, dst.node) {
							continue
						}
						if src.parent != dst.node && len(src.parent.Children) < 2 {
							continue
						}
						if dst.node.Kind == KindStack && (src.node.Kind != KindBlock || src.node.Size > 0 || src.node.Grow > 0 || src.node.Collapsible) {
							continue
						}
						if dst.depth+src.height <= MaxDepth {
							return true
						}
					}
				}
				return false
			},
			CloneArgs: cloneOp,
		},
	)

	// Rule 4: Valid Resize (switch between Size and Grow on row/column children).
	resizeRule := stateful.Rule("Resize", 5,
		func(m patchModel) homun.Gen[Op] {
			var resizable []string
			for _, inf := range inspectTree(m.doc.Root) {
				if inf.parent != nil && inf.parent.Kind != KindStack {
					resizable = append(resizable, inf.node.ID)
				}
			}
			return homun.Custom(func(s *homun.Source) Op {
				if len(resizable) == 0 {
					return Op{Op: "resize"}
				}
				id := resizable[s.Draw(gen.IntRange(0, len(resizable)-1))]
				if s.Draw(gen.Bool()) {
					sz := s.Draw(genValidSize())
					return Op{Op: "resize", ID: id, Size: &sz}
				}
				gr := s.Draw(genValidGrow())
				return Op{Op: "resize", ID: id, Grow: &gr}
			})
		},
		func(sut *patchSUT, op Op) applyOutcome {
			return sut.apply([]Op{op})
		},
		func(m *patchModel, op Op, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on resize %+v", op)
			}
			if got.err != nil {
				return fmt.Errorf("valid resize %+v failed: %v", op, got.err)
			}
			oldNode := m.doc.Node(op.ID)
			newNode := got.next.Node(op.ID)
			if newNode.short {
				return fmt.Errorf("resized node %q retained short=true", op.ID)
			}
			if op.Size != nil {
				if newNode.Size != *op.Size || newNode.Grow != 0 || newNode.Collapsible != oldNode.Collapsible {
					return fmt.Errorf("resize size mismatch on %q: got %+v", op.ID, newNode)
				}
			} else {
				if newNode.Size != 0 || newNode.Grow != *op.Grow || newNode.Collapsible {
					return fmt.Errorf("resize grow mismatch on %q: got %+v", op.ID, newNode)
				}
			}
			m.doc = got.next.Clone()
			m.resizeOK = true
			return nil
		},
		stateful.RuleOpts[patchModel, Op]{
			Pre: func(m patchModel, _ Op) bool {
				for _, inf := range inspectTree(m.doc.Root) {
					if inf.parent != nil && inf.parent.Kind != KindStack {
						return true
					}
				}
				return false
			},
			CloneArgs: cloneOp,
		},
	)

	// Rule 5: Valid Select (by index or by block name).
	selectRule := stateful.Rule("Select", 5,
		func(m patchModel) homun.Gen[Op] {
			var stacks []*Node
			for _, inf := range inspectTree(m.doc.Root) {
				if inf.node.Kind == KindStack && len(inf.node.Children) > 0 {
					stacks = append(stacks, inf.node)
				}
			}
			return homun.Custom(func(s *homun.Source) Op {
				if len(stacks) == 0 {
					return Op{Op: "select"}
				}
				st := stacks[s.Draw(gen.IntRange(0, len(stacks)-1))]
				var idx int
				if len(st.Children) > 1 && s.Draw(gen.IntRange(0, 2)) != 0 {
					// Bias toward non-zero indices so subsequent removals hit before-active cases.
					idx = s.Draw(gen.IntRange(1, len(st.Children)-1))
				} else {
					idx = s.Draw(gen.IntRange(0, len(st.Children)-1))
				}
				if s.Draw(gen.Bool()) {
					return Op{Op: "select", ID: st.ID, Active: &idx}
				}
				return Op{Op: "select", ID: st.ID, Block: st.Children[idx].Block}
			})
		},
		func(sut *patchSUT, op Op) applyOutcome {
			return sut.apply([]Op{op})
		},
		func(m *patchModel, op Op, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on select %+v", op)
			}
			if got.err != nil {
				return fmt.Errorf("valid select %+v failed: %v", op, got.err)
			}
			oldSt := m.doc.Node(op.ID)
			newSt := got.next.Node(op.ID)
			if op.Block != "" {
				wantIdx := StackIndex(oldSt, op.Block)
				if newSt.Active != wantIdx || newSt.ActiveBlock() != op.Block {
					return fmt.Errorf("select by block %q: got active=%d (%q), want %d",
						op.Block, newSt.Active, newSt.ActiveBlock(), wantIdx)
				}
				m.selectByBlockOK = true
			} else {
				if newSt.Active != *op.Active {
					return fmt.Errorf("select by index %d: got active=%d", *op.Active, newSt.Active)
				}
				m.selectByIndexOK = true
			}
			m.doc = got.next.Clone()
			return nil
		},
		stateful.RuleOpts[patchModel, Op]{
			Pre: func(m patchModel, _ Op) bool {
				for _, inf := range inspectTree(m.doc.Root) {
					if inf.node.Kind == KindStack && len(inf.node.Children) > 0 {
						return true
					}
				}
				return false
			},
			CloneArgs: cloneOp,
		},
	)

	// Rule 6: Cycle Move Rejection (moving a container into itself or any descendant).
	cycleMoveRule := stateful.Rule("CycleMove", 4,
		func(m patchModel) homun.Gen[Op] {
			infos := inspectTree(m.doc.Root)
			type pair struct{ anc, desc string }
			var selfPairs, descPairs []pair
			for _, anc := range infos {
				if !isContainer(anc.node) {
					continue
				}
				selfPairs = append(selfPairs, pair{anc: anc.node.ID, desc: anc.node.ID})
				for _, d := range infos {
					if d.node != anc.node && isContainer(d.node) && isDescendant(anc.node, d.node) {
						descPairs = append(descPairs, pair{anc: anc.node.ID, desc: d.node.ID})
					}
				}
			}
			return homun.Custom(func(s *homun.Source) Op {
				var p pair
				if len(descPairs) > 0 && s.Draw(gen.Bool()) {
					p = descPairs[s.Draw(gen.IntRange(0, len(descPairs)-1))]
				} else if len(selfPairs) > 0 {
					p = selfPairs[s.Draw(gen.IntRange(0, len(selfPairs)-1))]
				}
				var idx *int
				if s.Draw(gen.Bool()) {
					v := 0
					idx = &v
				}
				return Op{Op: "move", ID: p.anc, Parent: p.desc, Index: idx}
			})
		},
		func(sut *patchSUT, op Op) applyOutcome {
			return sut.apply([]Op{op})
		},
		func(m *patchModel, op Op, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on cycle move %+v", op)
			}
			if got.err == nil {
				return fmt.Errorf("cycle move %q -> %q unexpectedly succeeded", op.ID, op.Parent)
			}
			if !strings.Contains(got.err.Error(), "inside itself") {
				return fmt.Errorf("cycle move %q -> %q error = %v, want 'inside itself'", op.ID, op.Parent, got.err)
			}
			if op.ID == op.Parent {
				m.cycleSelfRejected = true
			} else {
				m.cycleDescendantRejected = true
			}
			return nil
		},
		stateful.RuleOpts[patchModel, Op]{
			Pre: func(m patchModel, _ Op) bool {
				for _, inf := range inspectTree(m.doc.Root) {
					if isContainer(inf.node) {
						return true
					}
				}
				return false
			},
			CloneArgs: cloneOp,
		},
	)

	// Rule 7: Invalid Ops (duplicate IDs, removing root/last panes, invalid size/grow, out-of-range index/active).
	invalidOpRule := stateful.Rule("InvalidOp", 6,
		func(m patchModel) homun.Gen[invalidArgs] {
			infos := inspectTree(m.doc.Root)
			var containers, stacks []*Node
			var panesID string
			for _, inf := range infos {
				if isContainer(inf.node) {
					containers = append(containers, inf.node)
				}
				if inf.node.Kind == KindStack {
					stacks = append(stacks, inf.node)
				}
				if inf.node.Kind == KindPanes {
					panesID = inf.node.ID
				}
			}
			return homun.Custom(func(s *homun.Source) invalidArgs {
				switch s.Draw(gen.IntRange(0, 6)) {
				case 0: // Duplicate ID insert
					if len(containers) == 0 {
						return invalidArgs{ops: []Op{{Op: "remove", ID: m.doc.Root.ID}}, kind: "remove_root"}
					}
					parent := containers[s.Draw(gen.IntRange(0, len(containers)-1))]
					existing := infos[s.Draw(gen.IntRange(0, len(infos)-1))].node
					node := mustRawNode(&Node{Kind: KindBlock, ID: existing.ID, Block: BlockGit})
					return invalidArgs{
						ops:  []Op{{Op: "insert", Parent: parent.ID, Node: node}},
						kind: "dup_id",
					}
				case 1: // Remove root
					return invalidArgs{
						ops:  []Op{{Op: "remove", ID: m.doc.Root.ID}},
						kind: "remove_root",
					}
				case 2: // Remove last panes
					return invalidArgs{
						ops:  []Op{{Op: "remove", ID: panesID}},
						kind: "remove_panes",
					}
				case 3: // Invalid size / grow (<= 0, > MaxNodeSize, NaN, +Inf, both, or neither)
					target := infos[s.Draw(gen.IntRange(0, len(infos)-1))].node
					switch s.Draw(gen.IntRange(0, 6)) {
					case 0:
						v := s.Draw(gen.OneOf(0.0, -1.0, -250.5, float64(MaxNodeSize+1), math.NaN(), math.Inf(1)))
						return invalidArgs{ops: []Op{{Op: "resize", ID: target.ID, Size: &v}}, kind: "resize"}
					case 1:
						v := s.Draw(gen.OneOf(0.0, -0.1, -5.0, math.NaN(), math.Inf(1)))
						return invalidArgs{ops: []Op{{Op: "resize", ID: target.ID, Grow: &v}}, kind: "resize"}
					case 2:
						// NaN/Inf resize followed by valid resize in the same patch must still fail!
						bad := s.Draw(gen.OneOf(math.NaN(), math.Inf(1), math.Inf(-1)))
						good := 120.0
						return invalidArgs{ops: []Op{
							{Op: "resize", ID: target.ID, Size: &bad},
							{Op: "resize", ID: target.ID, Size: &good},
						}, kind: "resize"}
					case 3:
						sz, gr := 100.0, 1.0
						return invalidArgs{ops: []Op{{Op: "resize", ID: target.ID, Size: &sz, Grow: &gr}}, kind: "resize"}
					case 4:
						return invalidArgs{ops: []Op{{Op: "resize", ID: target.ID}}, kind: "resize"}
					case 5: // Resize root with otherwise valid size
						sz := 100.0
						return invalidArgs{ops: []Op{{Op: "resize", ID: m.doc.Root.ID, Size: &sz}}, kind: "resize"}
					default: // Resize a stack child if any, else root
						id := m.doc.Root.ID
						if len(stacks) > 0 && len(stacks[0].Children) > 0 {
							id = stacks[0].Children[0].ID
						}
						sz := 120.0
						return invalidArgs{ops: []Op{{Op: "resize", ID: id, Size: &sz}}, kind: "resize"}
					}
				case 4: // Out-of-range insert index
					if len(containers) == 0 {
						return invalidArgs{ops: []Op{{Op: "insert", Parent: m.doc.Root.ID, Node: BlockGit}}, kind: "out_of_range"}
					}
					parent := containers[s.Draw(gen.IntRange(0, len(containers)-1))]
					badIdx := s.Draw(gen.OneOf(-1, -5, len(parent.Children)+1, len(parent.Children)+10))
					node := mustRawNode(&Node{Kind: KindBlock, ID: fmt.Sprintf("oor-%d", m.nextSeq), Block: BlockGit})
					return invalidArgs{
						ops:  []Op{{Op: "insert", Parent: parent.ID, Index: &badIdx, Node: node}},
						kind: "out_of_range",
					}
				case 5: // Out-of-range select active or missing block
					if len(stacks) == 0 {
						z := 0
						return invalidArgs{ops: []Op{{Op: "select", ID: m.doc.Root.ID, Active: &z}}, kind: "out_of_range"}
					}
					st := stacks[s.Draw(gen.IntRange(0, len(stacks)-1))]
					if s.Draw(gen.Bool()) {
						badAct := s.Draw(gen.OneOf(-1, -3, len(st.Children), len(st.Children)+5))
						return invalidArgs{ops: []Op{{Op: "select", ID: st.ID, Active: &badAct}}, kind: "out_of_range"}
					}
					return invalidArgs{ops: []Op{{Op: "select", ID: st.ID, Block: "plugin:missing/none"}}, kind: "out_of_range"}
				default: // Empty ops, unknown op, invalid props, or invalid stack child
					switch s.Draw(gen.IntRange(0, 3)) {
					case 0:
						return invalidArgs{ops: nil, kind: "other"}
					case 1:
						return invalidArgs{ops: []Op{{Op: "rename", ID: m.doc.Root.ID}}, kind: "other"}
					case 2:
						if len(containers) > 0 {
							p := containers[0]
							badProps := mustRawNode(&Node{
								Kind:  KindBlock,
								ID:    fmt.Sprintf("badp-%d", m.nextSeq),
								Block: testSchemaBlock,
								Props: map[string]any{"lines": 1.5}, // missing required "branch" & non-integer "lines"
							})
							return invalidArgs{ops: []Op{{Op: "insert", Parent: p.ID, Node: badProps}}, kind: "other"}
						}
						return invalidArgs{ops: []Op{{Op: "insert", Parent: m.doc.Root.ID, Node: nil}}, kind: "other"}
					default:
						if len(stacks) > 0 {
							st := stacks[0]
							badChild := mustRawNode(&Node{Kind: KindBlock, ID: fmt.Sprintf("badst-%d", m.nextSeq), Block: BlockGit, Size: 100})
							return invalidArgs{ops: []Op{{Op: "insert", Parent: st.ID, Node: badChild}}, kind: "other"}
						}
						return invalidArgs{ops: []Op{{Op: "insert", Parent: m.doc.Root.ID, Node: nil}}, kind: "other"}
					}
				}
			})
		},
		func(sut *patchSUT, a invalidArgs) applyOutcome {
			return sut.apply(a.ops)
		},
		func(m *patchModel, a invalidArgs, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on invalid op (%s): %+v", a.kind, a.ops)
			}
			if got.err == nil {
				return fmt.Errorf("invalid op (%s) unexpectedly succeeded: %+v", a.kind, a.ops)
			}
			switch a.kind {
			case "dup_id":
				m.invalidDupID = true
			case "remove_root", "remove_panes":
				m.invalidRemoveRootOrPanes = true
			case "resize":
				m.invalidResize = true
			case "out_of_range":
				m.invalidOutOfRange = true
			}
			return nil
		},
		stateful.RuleOpts[patchModel, invalidArgs]{
			CloneArgs: cloneInvalidArgs,
		},
	)

	// Rule 8: Multi-op atomic patches (valid compound patches + failing rollback patches).
	multiOpRule := stateful.Rule("MultiOp", 4,
		func(m patchModel) homun.Gen[multiOpArgs] {
			infos := inspectTree(m.doc.Root)
			var rowCols, stacks []nodeInfo
			for _, inf := range infos {
				if (inf.node.Kind == KindRow || inf.node.Kind == KindColumn) && inf.depth < MaxDepth {
					rowCols = append(rowCols, inf)
				}
				if inf.node.Kind == KindStack && inf.depth < MaxDepth {
					stacks = append(stacks, inf)
				}
			}
			return homun.Custom(func(s *homun.Source) multiOpArgs {
				_, curNodes, _ := treeDepthNodesStacks(m.doc.Root)
				canInsert := curNodes+2 <= MaxNodes && (len(rowCols) > 0 || len(stacks) > 0)
				if !canInsert || s.Draw(gen.Bool()) {
					// Rollback batch: valid first op followed by a failing second op.
					var op1 Op
					if len(rowCols) > 0 {
						p := rowCols[s.Draw(gen.IntRange(0, len(rowCols)-1))].node
						id := fmt.Sprintf("rb-%d", m.nextSeq)
						op1 = Op{Op: "insert", Parent: p.ID, Node: mustRawNode(&Node{Kind: KindBlock, ID: id, Block: BlockGit})}
					} else if len(stacks) > 0 {
						st := stacks[0].node
						z := 0
						op1 = Op{Op: "select", ID: st.ID, Active: &z}
					} else {
						op1 = Op{Op: "remove", ID: m.doc.Root.ID}
					}
					op2 := Op{Op: "remove", ID: m.doc.Root.ID}
					return multiOpArgs{ops: []Op{op1, op2}, expectErr: true}
				}
				// Valid 2-op batch.
				if len(stacks) > 0 && s.Draw(gen.Bool()) {
					st := stacks[s.Draw(gen.IntRange(0, len(stacks)-1))].node
					id := fmt.Sprintf("ms-%d", m.nextSeq)
					blk := s.Draw(gen.OneOf(testFreePlugin, testAltPlugin, testAgentBlock))
					zero := 0
					return multiOpArgs{
						ops: []Op{
							{Op: "insert", Parent: st.ID, Index: &zero, Node: mustRawNode(&Node{Kind: KindBlock, ID: id, Block: blk})},
							{Op: "select", ID: st.ID, Block: blk},
						},
						expectErr:  false,
						seqAdvance: 1,
					}
				}
				p := rowCols[s.Draw(gen.IntRange(0, len(rowCols)-1))].node
				id := fmt.Sprintf("mr-%d", m.nextSeq)
				sz := s.Draw(genValidSize())
				return multiOpArgs{
					ops: []Op{
						{Op: "insert", Parent: p.ID, Node: mustRawNode(&Node{Kind: KindBlock, ID: id, Block: BlockGit})},
						{Op: "resize", ID: id, Size: &sz},
					},
					expectErr:  false,
					seqAdvance: 1,
				}
			})
		},
		func(sut *patchSUT, a multiOpArgs) applyOutcome {
			return sut.apply(a.ops)
		},
		func(m *patchModel, a multiOpArgs, got applyOutcome) error {
			if got.mutated {
				return fmt.Errorf("Apply mutated input doc on multi-op %+v", a.ops)
			}
			if a.expectErr {
				if got.err == nil {
					return fmt.Errorf("rollback multi-op unexpectedly succeeded: %+v", a.ops)
				}
				m.multiOpRollback = true
				return nil
			}
			if got.err != nil {
				return fmt.Errorf("valid multi-op failed: %v (ops=%+v)", got.err, a.ops)
			}
			if got.sharedPtr {
				return fmt.Errorf("Apply output shares Node pointers with input")
			}
			m.doc = got.next.Clone()
			m.nextSeq += a.seqAdvance
			m.multiOpOK = true
			return nil
		},
		stateful.RuleOpts[patchModel, multiOpArgs]{
			CloneArgs: cloneMultiOpArgs,
		},
	)

	stateful.Run(t, stateful.Config[*patchSUT, patchModel]{
		MaxSteps: 26,
		NewSUT: func() *patchSUT {
			return &patchSUT{doc: Default(), cat: cat, rev: 1}
		},
		NewModel: func() patchModel {
			return patchModel{doc: Default(), nextSeq: 1}
		},
		Actions: []stateful.ActionSpec[*patchSUT, patchModel]{
			insertRule,
			removeRule,
			moveRule,
			resizeRule,
			selectRule,
			cycleMoveRule,
			invalidOpRule,
			multiOpRule,
		},
		CheckInvariant: func(sut *patchSUT, m patchModel) error {
			if err := sut.doc.Check(sut.cat); err != nil {
				return fmt.Errorf("Check(cat) failed: %w", err)
			}
			if err := verifyNoCyclesAndUniqueIDs(sut.doc.Root); err != nil {
				return err
			}
			if !equalDoc(sut.doc, m.doc) {
				return fmt.Errorf("SUT doc diverged from model")
			}
			if sut.lastVerified != sut.rev {
				raw1, err := json.Marshal(sut.doc)
				if err != nil {
					return fmt.Errorf("Marshal failed: %w", err)
				}
				parsed, err := Parse(raw1, sut.cat)
				if err != nil {
					return fmt.Errorf("Parse(Marshal(doc)) failed: %w\njson=%s", err, raw1)
				}
				raw2, err := json.Marshal(parsed)
				if err != nil {
					return fmt.Errorf("Marshal(parsed) failed: %w", err)
				}
				if !bytes.Equal(raw1, raw2) {
					return fmt.Errorf("round-trip JSON mismatch:\n1: %s\n2: %s", raw1, raw2)
				}
				want := sut.doc.Clone()
				want.Version = sut.doc.Written()
				if !equalDoc(parsed, want) {
					return fmt.Errorf("round-trip structural mismatch")
				}
				if !equalPages(Pages(sut.doc), Pages(parsed)) {
					return fmt.Errorf("Pages mismatch after round-trip")
				}
				sut.lastVerified = sut.rev
			}
			return nil
		},
		AfterStep: func(t *homun.T, sut *patchSUT, m patchModel) {
			depth, nodes, stacks := treeDepthNodesStacks(sut.doc.Root)
			t.TargetNamed("tree_depth", float64(depth))
			t.TargetNamed("tree_complexity", float64(nodes+stacks*4))

			t.Cover("insert_ok", 35, m.insertOK)
			t.Cover("remove_ok", 35, m.removeOK)
			t.Cover("move_ok", 35, m.moveOK)
			t.Cover("resize_ok", 35, m.resizeOK)
			t.Cover("select_by_index_ok", 20, m.selectByIndexOK)
			t.Cover("select_by_block_ok", 20, m.selectByBlockOK)
			t.Cover("stack_insert_before_or_at_active", 15, m.stackInsertBeforeOrAtActive)
			t.Cover("stack_insert_after_active", 15, m.stackInsertAfterActive)
			t.Cover("stack_remove_before_active", 10, m.stackRemoveBeforeActive)
			t.Cover("stack_remove_after_active", 10, m.stackRemoveAfterActive)
			t.Cover("cycle_self_rejected", 15, m.cycleSelfRejected)
			t.Cover("cycle_descendant_rejected", 15, m.cycleDescendantRejected)
			t.Cover("invalid_dup_id", 10, m.invalidDupID)
			t.Cover("invalid_remove_root_or_panes", 15, m.invalidRemoveRootOrPanes)
			t.Cover("invalid_resize", 10, m.invalidResize)
			t.Cover("invalid_out_of_range", 15, m.invalidOutOfRange)
			t.Cover("multi_op_ok", 15, m.multiOpOK)
			t.Cover("multi_op_rollback", 15, m.multiOpRollback)
		},
	}, homun.WithChecks(150), homun.WithPropID("layoutdoc_patch_stateful"))
}
