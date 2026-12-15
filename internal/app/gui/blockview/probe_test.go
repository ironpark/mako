package blockview

import (
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// NewUiTreeProbe renders an arbitrary protocol.UiNode tree headlessly with theme
// tokens, persistent blockForm state, and an event callback for unit tests.
func NewUiTreeProbe(tree *protocol.UiNode, onEvent func(id, kind, value string), size ggui.Size) *ggui.Probe {
	if size.W <= 0 || size.H <= 0 {
		size = ggui.Sz(800, 600)
	}
	form := newBlockForm()
	p := ggui.ProbeBuilder(func() ggui.Widget {
		form.redraw()
		v := newTreeView(nil, "e2e:probe", "", form, tree)
		v.onEvent = func(_, id, kind, value string, _ map[string]string) {
			if onEvent != nil {
				onEvent(id, kind, value)
			}
		}
		if tree == nil {
			return ggui.Widget(v.node(&protocol.UiNode{Kind: "column"}, false))
		}
		return surface.Widget(probeTreeRoot{
			child: v.Node(tree, false),
			fill:  tree.GetFill(),
		})
	}, size)
	p.SetEnv(skin.Theme(skin.Light).Apply(ggui.Env{}))
	p.Frame()
	return p
}

type probeTreeRoot struct {
	child ggui.Widget
	fill  bool
}

func (p probeTreeRoot) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if p.fill {
		return ggui.MeasureWidget(p.child, c, env)
	}
	c.MinH = 0
	return ggui.MeasureWidget(p.child, c, env)
}

func (p probeTreeRoot) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(p.child, r)
}

type mockHost struct {
	Base
	bundled   map[string]bool
	sessions  map[string]bool
	opened    []string
	sent      []string
	subagents []string
	killed    []string
}

func (h *mockHost) IsBundledPlugin(id string) bool {
	if h.bundled != nil {
		if v, ok := h.bundled[id]; ok {
			return v
		}
	}
	return h.Base.IsBundledPlugin(id)
}

func (h *mockHost) HasSession(sid string) bool { return h.sessions[sid] }
func (h *mockHost) OpenSession(sid string)     { h.opened = append(h.opened, sid) }
func (h *mockHost) SendSessionMessage(sid string) {
	h.sent = append(h.sent, sid)
}
func (h *mockHost) RunSubagent(sid string) { h.subagents = append(h.subagents, sid) }
func (h *mockHost) KillSession(sid string) { h.killed = append(h.killed, sid) }
