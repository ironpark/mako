package gui

import (
	"cmp"
	"image/color"
	"math"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's team is the agents it had mako spawn, each a session of its
// own. The dock shows them in a row of capsules over its composer, which
// scrolls when they are more than it holds: the agent's avatar with its
// program's glyph on it, its name, how full its context is, what it is
// doing, and whether it waits on the user; its edge breathes while it is
// at a turn. A capsule opens its thread at the chat's side (peerthread.go),
// and is dragged along the row to another place (teamorder.go); the row's
// menu adds a team.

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
func dockTeam(m *model, id string, state *chatState) ggui.Widget {
	team := ggui.Derived(func(read ggui.Read) []string {
		var ids []string
		for _, s := range m.teamInOrder(id) {
			ids = append(ids, s.GetId())
		}
		return ids
	}).WithEqual(slices.Equal[[]string])
	// Another order of the same agents lays out the capsules there are, for
	// each reads its agent's usage as it is built.
	members := ggui.Derived(func(read ggui.Read) []string {
		return slices.Sorted(slices.Values(read.Get(team)))
	}).WithEqual(slices.Equal[[]string])
	drag := newCapsuleDrag()
	return ggui.View(members, func(ids []string) ggui.Widget {
		drag.keep(ids)
		if len(ids) == 0 {
			return widget.EmptyBox()
		}
		caps := make(map[string]ggui.Widget, len(ids))
		for _, kid := range ids {
			caps[kid] = teamCapsule(m, id, kid, capsuleKey{drag: drag, id: kid})
		}
		row := ggui.View(team, func(order []string) ggui.Widget {
			var children []ggui.Widget
			var kids []string
			for _, kid := range order {
				if c := caps[kid]; c != nil { // one new to the team has none until members follows
					children, kids = append(children, c), append(kids, kid)
				}
			}
			if len(kids) == 0 {
				return widget.EmptyBox()
			}
			return surface.Widget(newCapsuleRow(children, 220, 5, drag, kids, m.arrangeTeam))
		})
		head := widget.Row(
			widget.Text(T("Team")).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.Muted).NoWrap(),
			muted(widget.Text(pick(len(ids) == 1, T("1 agent through mako"), Tf("%d agents through mako", len(ids)))).Size(11).Font(ggui.DefaultMonoFont()).NoWrap()),
			widget.Spacer(),
			sonarButton(m, id, state),
			teamMenu(m, signal.Untrack(func() []ui.MenuEntry { return teamItems(m, id) })),
		).Gap(8).Align(widget.AlignCenter)
		return widget.Column(widget.Box(head).Pad(4, 2, 0, 1), row).Gap(6).Stretch()
	})
}

// teamCapsule is session kid of a team, as a capsule that opens it, whose
// button has key.
func teamCapsule(m *model, parent, kid string, key capsuleKey) ggui.Widget {
	usage := m.usageState(kid)
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		m.loadUsage(kid, usage)
		return m.every(10*time.Second, func() { m.loadUsage(kid, usage) })
	})
	sess := m.sessions.follow(kid)
	title := ggui.Map(m.sessions.Titles, func(titles map[string]string) string { return titles[kid] })
	live := ggui.Derived(func(read ggui.Read) bool {
		s := read.Get(sess)
		return s.GetState() == protocol.StateRunning && (s.GetStatus() == protocol.AgentWorking || s.GetStatus() == protocol.AgentCompacting)
	})
	body := ggui.Reactive(func() ggui.Widget {
		s := cmp.Or(signal.Get(sess), &protocol.SessionInfo{Id: kid})
		u := signal.Get(usage.usage)
		head := []ggui.Widget{
			widget.Shrinkable(widget.Text(sessionTitle(s, signal.Get(title))).Size(12.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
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
		text := widget.Column(
			widget.Row(head...).Gap(8).Align(widget.AlignCenter),
			widget.Text(statusLabel(s)).Size(11.5).Color(skin.Muted).NoWrap().Ellipsis(),
		).Gap(4).Stretch()
		row := widget.Row(agentBadged(m, s, 44, 20, "team:"+parent), widget.Expanded(text)).Gap(8).Align(widget.AlignCenter)
		return surface.Widget(&contextWash{child: widget.Box(row).Pad(4, 10, 4, 4), share: share, radius: capsuleRadius - 1})
	})
	face := widget.Box(body).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(capsuleRadius)
	label := ggui.Derived(func(read ggui.Read) string {
		return sessionTitle(cmp.Or(read.Get(sess), &protocol.SessionInfo{Id: kid}), read.Get(title))
	})
	button := ui.ButtonWith(surface.Widget(&dockFrame{child: face, working: live, radius: capsuleRadius}), func(ggui.UI) { m.openThread(parent, kid) }).
		Ghost().Pad(0).Radius(capsuleRadius).BindName(label).Key(key)
	return ui.Tooltip(button, T("Open its thread"))
}

// capsuleRadius rounds a team's capsules.
const capsuleRadius = 24

// agentBadged is session s's avatar on a tile of size rounded by radius,
// with its program's glyph, claude's or codex's, on a disc at its bottom
// right corner. The badge stays outside the inner bot SVG rect (0.78× of
// the tile, centered) so ggui's occlusion check does not demote the animated
// avatar from compositor offload back to CPU rendering.
func agentBadged(m *model, s *protocol.SessionInfo, size, radius float64, scope string) ggui.Widget {
	const disc = 16.0
	box := size + 4
	tile := min(size, math.Floor((box-disc)/0.89))
	badge := widget.Box(widget.Center(agentGlyph(s.GetAgent(), skin.Fg).Size(10))).
		Size(disc, disc).Radius(disc/2).Fill(skin.Surface2).Border(1, skin.BorderAccent)
	return widget.Box(widget.Stack(
		widget.Align(sessionAvatarTile(m, s, tile, min(radius, tile/2), scope)).At(0, 0),
		widget.Align(badge).At(1, 1),
	).Expand()).Size(box, box)
}

// contextWash is its child over the share of its width from the left filled in
// the accent, faintly: how full a capsule's agent's context is. Clipping the
// wash via a scissor rect around FillRounded avoids opening an offscreen
// ClipRoundedInset layer that would block compositor offload for child avatars.
type contextWash struct {
	child  ggui.Widget
	share  float64
	radius float64
	fill   color.Color
}

func (w *contextWash) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.fill = ggui.ResolveColor(skin.AccentBright.Alpha(.12), env)
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *contextWash) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if w.share > 0 {
		wash := ggui.Rct(r.Origin, ggui.Sz(r.Size.W*min(w.share, 1), r.Size.H))
		if w.radius > 0 {
			dst.Clip(wash).FillRounded(r, ggui.AllCorners(w.radius), w.fill)
		} else {
			dst.FillRect(wash, w.fill)
		}
	}
	dst.Paint(w.child, r)
}

// capsuleRow lays capsules in one row, each as wide as the row's share of
// the width, and no narrower than min: more than the width holds, the row
// scrolls sideways, also by a plain wheel. The user drags them into another
// order.
type capsuleRow struct {
	strip  *capsuleStrip
	scroll *widget.ScrollWidget
	hug    ggui.Widget // scroll, no wider than the capsules
}

// newCapsuleRow is a row of children, those of ids, which calls move with ids
// as reordered.
func newCapsuleRow(children []ggui.Widget, min, gap float64, drag *capsuleDrag, ids []string, move func(ids []string)) *capsuleRow {
	strip := &capsuleStrip{children: children, gap: gap, min: min, drag: drag, ids: ids, move: move}
	scroll := widget.Scroll(surface.Widget(strip)).Horizontal().Bar(nil).FadeEdges(16)
	return &capsuleRow{strip: strip, scroll: scroll, hug: widget.HugX(scroll)}
}

func (r *capsuleRow) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	n := float64(len(r.strip.children))
	r.strip.w = max(r.strip.min, (c.MaxW-r.strip.gap*(n-1))/n)
	return ggui.MeasureWidget(r.hug, c, env)
}

func (r *capsuleRow) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	dst.HitPointer(rect, r)
	dst.Paint(r.hug, rect)
}

// HandlePointer turns the row by a wheel turned up or down, which its Scroll
// leaves: that one takes a wheel only with Shift held. A trackpad scrolls
// sideways by itself. A wheel turned with another key held is not the row's,
// as ggui leaves one with Shift and that key.
func (r *capsuleRow) HandlePointer(ev ggui.PointerEvent) bool {
	if ev.Kind != ggui.PointerScroll || ev.ScrollPixels || ev.Scroll.X != 0 || ev.Scroll.Y == 0 || ev.Mods.Ctrl || ev.Mods.Alt || ev.Mods.Meta {
		return false
	}
	// How far the platform scrolls for the notches is in ScrollBy, which goes
	// by Scroll only for one in pixels.
	ev.Scroll, ev.ScrollPixels = ggui.Pt(ev.ScrollBy().Y, 0), true
	return r.scroll.HandlePointer(ev)
}

// capsuleStrip is the row a capsuleRow scrolls: its children w wide each,
// as tall as the tallest.
type capsuleStrip struct {
	children []ggui.Widget
	w        float64
	min, gap float64
	h        float64
	at       ggui.Rect // where it was last painted
	shown    ggui.Rect // what showed of that

	drag *capsuleDrag
	ids  []string
	move func(ids []string)
	env  ggui.Env
}

func (s *capsuleStrip) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	s.env, s.h = env, 0
	for _, child := range s.children {
		s.h = max(s.h, ggui.MeasureWidget(child, ggui.Constraints{MaxW: s.w, MaxH: c.MaxH}, env).H)
	}
	for _, child := range s.children {
		ggui.MeasureWidget(child, ggui.Tight(ggui.Sz(s.w, s.h)), env)
	}
	n := float64(len(s.children))
	return ggui.Sz(n*s.w+(n-1)*s.gap, s.h)
}
