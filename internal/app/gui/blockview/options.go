package blockview

import (
	"strings"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Option is one of the few things a block shows one at a time.
type Option struct {
	ID, Label string
	Disabled  bool
	// Pick shows it, as a click on it does.
	Pick func()
}

// Options are the options a block of the tree root offers, and which is
// picked: its tabs, or the buttons of its toolbar of which one is filled.
// It has none where picked is below 0.
func (v *treeView) Options(root *protocol.UiNode) (opts []Option, picked int) {
	bar, rest := liftToolbar(root)
	if opts, picked = v.optionsIn(bar); picked >= 0 {
		return opts, picked
	}
	for _, c := range rest.GetChildren() {
		if c.GetKind() == "tabs" {
			return v.tabOptions(c)
		}
	}
	return nil, -1
}

func (v *treeView) optionsIn(row *protocol.UiNode) ([]Option, int) {
	var run []*protocol.UiNode
	children := row.GetChildren()
	for i := 0; i <= len(children); i++ {
		if i < len(children) && isChoice(children[i]) {
			run = append(run, children[i])
			continue
		}
		if opts, picked := v.buttonOptions(run); picked >= 0 {
			return opts, picked
		}
		run = nil
		if i == len(children) {
			break
		}
		switch c := children[i]; c.GetKind() {
		case "tabs":
			return v.tabOptions(c)
		case "row":
			if opts, picked := v.optionsIn(c); picked >= 0 {
				return opts, picked
			}
		}
	}
	return nil, -1
}

func isChoice(n *protocol.UiNode) bool {
	return n.GetKind() == "button" && n.GetTap() && n.GetText() != "" && (n.GetVariant() == "primary" || n.GetVariant() == "ghost")
}

// buttonOptions are the buttons of run, if they are a choice: one filled,
// and all keyed alike, as filter-all and filter-unread. Save beside Cancel
// looks the same and is none.
func (v *treeView) buttonOptions(run []*protocol.UiNode) ([]Option, int) {
	if len(run) < 2 {
		return nil, -1
	}
	key := func(n *protocol.UiNode) string { return n.GetId()[strings.LastIndex(n.GetId(), "/")+1:] }
	group, _, ok := strings.Cut(key(run[0]), "-")
	picked := -1
	opts := make([]Option, len(run))
	for i, n := range run {
		if g, _, _ := strings.Cut(key(n), "-"); !ok || g != group {
			return nil, -1
		}
		if n.GetVariant() == "primary" {
			if picked >= 0 {
				return nil, -1
			}
			picked = i
		}
		id := n.GetId()
		opts[i] = Option{ID: id, Label: n.GetText(), Disabled: n.GetDisabled(), Pick: func() { v.send(id, protocol.UiTap, "") }}
	}
	return opts, picked
}

func (v *treeView) tabOptions(n *protocol.UiNode) ([]Option, int) {
	id, active, picked := n.GetId(), n.GetValue(), -1
	field := v.form.fields[id]
	if field != nil {
		active = signal.Peek(field)
	}
	opts := make([]Option, len(n.GetOptions()))
	for i, o := range n.GetOptions() {
		if o == active {
			picked = i
		}
		opts[i] = Option{ID: id + "#" + o, Label: o, Disabled: n.GetDisabled(), Pick: func() {
			if field != nil {
				signal.Set(field, o)
			}
			if n.GetChange() {
				v.send(id, protocol.UiChange, o)
			}
		}}
	}
	return opts, picked
}
