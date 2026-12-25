package gui

import (
	"encoding/json"
	"fmt"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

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
