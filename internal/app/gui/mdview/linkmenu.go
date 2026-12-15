package mdview

import (
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
)

// ensureSemantics enables the host's semantics tree lazily when running in a
// Window so link nodes are already published before the user's first
// right-click. Probe always builds semantics on every Frame() and running
// Probe.Semantics() during build/Paint would recurse into Frame().
func ensureSemantics() {
	if h, ok := ggui.LookupHost(); ok && h != nil {
		if _, isProbe := h.(*ggui.Probe); !isProbe {
			_ = h.Semantics()
		}
	}
}

// WithLinkMenu wraps a RichTextWidget with a context menu that opens only when
// the user right-clicks a link span inside rt, querying host.LinkMenu(dest)
// with the link span's semantic Name (its destination URL/path). Right-clicking
// plain non-link text suppresses the menu. Returns rt unchanged when host is
// nil.
func WithLinkMenu(rt *widget.RichTextWidget, host LinkMenuHost) ggui.Widget {
	if host == nil || rt == nil {
		return rt
	}
	ensureSemantics()
	scope := &linkScope{child: rt}
	return ui.ContextMenuAt(surface.Widget(scope), func(localAt ggui.Point) []ui.MenuEntry {
		dest := scope.linkAt(localAt)
		if dest == "" {
			return nil
		}
		return host.LinkMenu(dest)
	})
}

// linkScope wraps a RichTextWidget inside a named semantic group so that a
// local right-click offset from ui.ContextMenuAt can be mapped back into exact
// unclipped window coordinates (scopeNode.Full.Origin.Add(localAt)) even when
// the paragraph sits inside scrolled viewports.
type linkScope struct {
	child ggui.Widget
}

func (s *linkScope) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(s.child, cs, env)
}

func (s *linkScope) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	ensureSemantics()
	dst.DescribeNode(rect, s, func(d *ggui.Canvas) {
		d.Paint(s.child, rect)
	})
}

func (s *linkScope) Describe() ggui.SemanticsNode {
	return ggui.SemanticsNode{Role: ggui.RoleGroup}
}

func (s *linkScope) HitID() any { return s }

func (s *linkScope) Baseline() (float64, bool) {
	return ggui.BaselineOf(s.child)
}

// linkAt finds the destination of the RoleLink descendant under s containing
// the right-click at localAt (in s's local coordinates). When multiple links
// contain the point, it picks the smallest by area.
func (s *linkScope) linkAt(localAt ggui.Point) string {
	h, ok := ggui.LookupHost()
	if !ok || h == nil {
		return ""
	}
	sem := h.Semantics()
	if sem == nil {
		return ""
	}
	scopeIdx := -1
	var scopeNode ggui.SemNode
	for i, n := range sem.All() {
		if n.ID.ID == s {
			scopeIdx = i
			scopeNode = n
			break
		}
	}
	if scopeIdx < 0 {
		return ""
	}
	winPt := scopeNode.Full.Origin.Add(localAt)
	bestDest := ""
	bestArea := math.Inf(1)
	var walk func(idx int)
	walk = func(idx int) {
		n := sem.Ref(idx)
		if n.Role == ggui.RoleLink && !n.Offscreen && n.Name != "" && n.Rect.Contains(winPt) {
			area := n.Rect.Size.W * n.Rect.Size.H
			if area < bestArea {
				bestArea = area
				bestDest = n.Name
			}
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	for _, c := range scopeNode.Children {
		walk(c)
	}
	return bestDest
}
