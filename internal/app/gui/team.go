package gui

import (
	"image/color"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's team is the agents it had mako spawn, each a session of its
// own. The dock shows them as capsules over its composer: the agent's
// avatar, its name, how full its context is, what it is doing, and
// whether it waits on the user; its edge breathes while it is at a turn.
// A capsule opens its session.

// teamOf is the agents session id had mako spawn that still run.
func teamOf(sessions []*protocol.SessionInfo, id string) []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	for _, s := range sessions {
		if s.GetParentSessionId() == id && s.GetState() != protocol.StateExited {
			out = append(out, s)
		}
	}
	return out
}

// waitsOnUser reports whether session s's agent asks something of the
// user: a question, a dialog or an approval.
func waitsOnUser(s *protocol.SessionInfo) bool {
	return s.GetStatus() == protocol.AgentWaiting || s.GetDialog() != nil || s.GetApproval() != nil
}

// dockTeam is session id's team in its dock; nothing for none.
func dockTeam(m *model, id string) ggui.Widget {
	team := ggui.Derived(func() []string {
		var ids []string
		for _, s := range teamOf(m.sessions.list(), id) {
			ids = append(ids, s.GetId())
		}
		return ids
	}).WithEqual(slices.Equal[[]string])
	return ggui.View(team, func(ids []string) ggui.Widget {
		if len(ids) == 0 {
			return widget.Box()
		}
		caps := make([]ggui.Widget, len(ids))
		for i, kid := range ids {
			caps[i] = teamCapsule(m, kid)
		}
		head := widget.Row(
			widget.Text(T("Team")).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.Muted).NoWrap(),
			muted(widget.Text(Tf("%d agents through mako", len(ids))).Size(11).Font(ggui.DefaultMonoFont()).NoWrap()),
		).Gap(8).Align(widget.AlignCenter)
		return widget.Column(widget.Box(head).Pad(4, 2, 0, 1), &capsuleGrid{children: caps, min: 220, gap: 5}).Gap(6).Stretch()
	})
}

// teamCapsule is session kid of a team, as a capsule that opens it.
func teamCapsule(m *model, kid string) ggui.Widget {
	usage := m.usageState(kid)
	ggui.Effect(func() ggui.Cleanup {
		m.loadUsage(kid, usage)
		return m.every(10*time.Second, func() { m.loadUsage(kid, usage) })
	})
	live := ggui.Derived(func() bool {
		s, _ := m.session(kid)
		return s.GetState() == protocol.StateRunning && (s.GetStatus() == protocol.AgentWorking || s.GetStatus() == protocol.AgentCompacting)
	})
	body := ggui.Reactive(func() ggui.Widget {
		s, _ := m.session(kid)
		u := usage.usage.Get()
		head := []ggui.Widget{
			widget.Shrinkable(widget.Text(sessionTitle(s, m.sessions.titles()[kid])).Size(12.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
			widget.Spacer(),
		}
		var share float64
		if u.GetContext() > 0 && u.GetWindow() > 0 {
			share = float64(u.GetContext()) / float64(u.GetWindow())
			head = append(head, widget.Text(Tf("%d%% · %s", u.GetContext()*100/u.GetWindow(), tokens(u.GetContext()))).
				Size(11).Font(ggui.DefaultMonoFont()).Color(shareColor(share, skin.Fg)).NoWrap())
		}
		if waitsOnUser(s) {
			head = append(head, widget.Box(widget.Text(T("Needs you")).Size(10.5).Color(skin.DotWaiting).NoWrap()).
				Pad(0, 6).Radius(5).Border(1, skin.DotWaiting.Alpha(.45)))
		}
		line := []ggui.Widget{
			agentGlyph(s.GetAgent(), skin.Muted).Size(12),
			muted(widget.Text(s.GetAgent()).Size(11.5).NoWrap()),
			widget.Shrinkable(widget.Text(statusLabel(s)).Size(11.5).Color(skin.Muted).NoWrap().Ellipsis()),
		}
		text := widget.Column(
			widget.Row(head...).Gap(8).Align(widget.AlignCenter),
			widget.Row(line...).Gap(6).Align(widget.AlignCenter),
		).Gap(4).Stretch()
		row := widget.Row(sessionAvatarTile(m, s, 44, 12), widget.Expanded(text)).Gap(8).Align(widget.AlignCenter)
		return &contextWash{child: widget.Box(row).Pad(4, 10, 4, 4), share: share}
	})
	face := widget.Box(body).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(capsuleRadius).Clip()
	label := ggui.Untrack(func() string { s, _ := m.session(kid); return sessionTitle(s, m.sessions.titles()[kid]) })
	button := ui.ButtonWith(&dockFrame{child: face, working: live, radius: capsuleRadius}, func() { m.showTab(kid) }).
		Ghost().Pad(0).Radius(capsuleRadius).Name(label)
	return ui.Tooltip(button, T("Open its session"))
}

// capsuleRadius rounds a team's capsules.
const capsuleRadius = 14

// contextWash is its child over the share of its width from the left filled in
// the accent, faintly: how full a capsule's agent's context is.
type contextWash struct {
	child ggui.Widget
	share float64
	fill  color.Color
}

func (w *contextWash) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.fill = ggui.ResolveColor(skin.AccentBright.Alpha(.12), env)
	return w.child.Layout(c, env)
}

func (w *contextWash) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if w.share > 0 {
		dst.FillRect(ggui.Rct(r.Origin, ggui.Sz(r.Size.W*min(w.share, 1), r.Size.H)), w.fill)
	}
	dst.Paint(w.child, r)
}

// capsuleGrid lays its children in rows, as many to a row as are min wide
// or wider, each as wide as the rest of its row, and its rows each as tall
// as their tallest.
type capsuleGrid struct {
	children []ggui.Widget
	min, gap float64
	rects    []ggui.Rect
}

func (g *capsuleGrid) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	per := max(1, min(len(g.children), int((c.MaxW+g.gap)/(g.min+g.gap))))
	w := (c.MaxW - g.gap*float64(per-1)) / float64(per)
	g.rects = make([]ggui.Rect, len(g.children))
	y := 0.0
	for start := 0; start < len(g.children); start += per {
		end := min(start+per, len(g.children))
		h := 0.0
		for i := start; i < end; i++ {
			h = max(h, g.children[i].Layout(ggui.Constraints{MaxW: w, MaxH: c.MaxH}, env).H)
		}
		for i := start; i < end; i++ {
			g.children[i].Layout(ggui.Tight(ggui.Sz(w, h)), env)
			g.rects[i] = ggui.Rct(ggui.Pt(float64(i-start)*(w+g.gap), y), ggui.Sz(w, h))
		}
		y += h + g.gap
	}
	return c.Constrain(ggui.Sz(c.MaxW, max(y-g.gap, 0)))
}

func (g *capsuleGrid) Paint(dst *ggui.Canvas, r ggui.Rect) {
	for i, child := range g.children {
		dst.Paint(child, ggui.Rct(g.rects[i].Origin.Add(r.Origin), g.rects[i].Size))
	}
}
