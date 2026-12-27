package gui

import (
	"encoding/json"
	"fmt"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// keptNodes are the parts of the window built already, kept as its document
// changes: what a change leaves as it was is put where the new document has
// it, not built again, so the conversation, the sidebar and the other panels
// cost nothing as one opens, moves or closes.
type keptNodes struct {
	scope ggui.Scope
	kept  map[string]*keptNode // by node ID
	pass  int
}

type keptNode struct {
	key     string
	pass    int
	widget  ggui.Widget
	menu    func() []ui.MenuEntry // the block's own, once built
	dispose ggui.Cleanup

	// Live placement signals for panel blocks so a kept block survives
	// solo <-> tabbed transitions and cross-stack moves without rebuilding.
	solo      *ggui.StateValue[bool]
	stackNode *ggui.StateValue[*layoutdoc.Node]
	childNode *ggui.StateValue[*layoutdoc.Node]
}

// sameNodePlacement reports whether two layout nodes carry the same identity
// and chrome-relevant placement metadata (ignoring cloned pointer addresses).
func sameNodePlacement(a, b *layoutdoc.Node) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.ID == b.ID && a.Kind == b.Kind && a.Block == b.Block && len(a.Children) == len(b.Children)
}

// node is the part of n, built with build unless the one kept is of the same
// key: whatever of n and its place build reads.
func (k *keptNodes) node(n *layoutdoc.Node, key string, build func(kn *keptNode) ggui.Widget) *keptNode {
	kn := k.kept[n.ID]
	if kn != nil && kn.key == key {
		kn.pass = k.pass
		return kn
	}
	if kn != nil {
		kn.dispose()
	}
	kn = &keptNode{key: key, pass: k.pass}
	k.kept[n.ID] = kn
	kn.widget, kn.dispose = k.scope.Mount(func() ggui.Widget {
		return ggui.Component(func(ggui.Build) ggui.Widget { return build(kn) })
	})
	return kn
}

// panelBlock is node for a panel block whose placement signals (solo vs tabbed,
// enclosing stack, and child node) must be initialized eagerly before the lazy
// component mounts and updated on every document pass, even for unvisited tabs.
func (k *keptNodes) panelBlock(stackNode, child *layoutdoc.Node, solo bool, build func(kn *keptNode) ggui.Widget) *keptNode {
	key := leafKey(child)
	kn := k.kept[child.ID]
	if kn != nil && kn.key == key && kn.solo != nil {
		kn.pass = k.pass
		signal.Set(kn.solo, solo)
		signal.Set(kn.stackNode, stackNode)
		signal.Set(kn.childNode, child)
		return kn
	}
	if kn != nil {
		kn.dispose()
	}
	kn = &keptNode{
		key:       key,
		pass:      k.pass,
		solo:      ggui.State(solo),
		stackNode: ggui.State(stackNode).WithEqual(sameNodePlacement),
		childNode: ggui.State(child).WithEqual(sameNodePlacement),
	}
	k.kept[child.ID] = kn
	kn.widget, kn.dispose = k.scope.Mount(func() ggui.Widget {
		return ggui.Component(func(ggui.Build) ggui.Widget { return build(kn) })
	})
	return kn
}

// sweep drops what the document just drawn has no place for.
func (k *keptNodes) sweep() {
	for id, kn := range k.kept {
		if kn.pass != k.pass {
			delete(k.kept, id)
			kn.dispose()
		}
	}
}

func (k *keptNodes) disposeAll() {
	k.pass++
	k.sweep()
}

// leafKey is what a block's part is built from: the block, its props, and
// where it stands. Its size is its panel's, not its own.
func leafKey(n *layoutdoc.Node, place ...any) string {
	props, _ := json.Marshal(n.Props)
	return fmt.Sprintln(n.Kind, n.Block, string(props), place)
}
