package gui

import (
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

// The team folds above the composer. Each row opens its own side thread.
// Only job progress fills the row, whole once its agent is done. Context usage is a separate readout.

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

const (
	teamListMaxHeight = 154.0
	teamListMinHeight = 52.0
)

type teamToggleKey struct{ session string }

// dockTeam is session id's team in its dock; nothing for none.
func dockTeam(m *model, id string, state *chatState) ggui.Widget {
	team := ggui.Derived(func(read ggui.Read) []string {
		var ids []string
		for _, s := range teamOf(m.sessions.list(), id) {
			ids = append(ids, s.GetId())
		}
		return ids
	}).WithEqual(slices.Equal[[]string])
	return ggui.View(team, func(ids []string) ggui.Widget {
		if len(ids) == 0 {
			return widget.EmptyBox()
		}
		countLabel := pick(len(ids) == 1, T("1 agent through mako"), Tf("%d agents through mako", len(ids)))
		toggle := ggui.View(state.teamCollapsed, func(folded bool) ggui.Widget {
			label := pick(folded, T("Expand team"), T("Collapse team"))
			btn := ui.ButtonWith(widget.Row(
				icon(pick(folded, "chevron-right", "chevron-down")).Size(13).Color(skin.Muted),
				widget.Text(T("Team")).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.Muted).NoWrap(),
				muted(widget.Text(countLabel).Size(11).NoWrap()),
			).Gap(6).Align(widget.AlignCenter), func(turn ggui.UI) {
				turn.Set(state.teamCollapsed, !turn.Peek(state.teamCollapsed))
			}).Ghost().Pad(3, 4).Name(label).Key(teamToggleKey{session: id})
			return ui.Tooltip(btn, label)
		})
		head := widget.Row(toggle, widget.Spacer(), sonarButton(m, id, state),
			teamMenu(m, signal.Untrack(func() []ui.MenuEntry { return teamItems(m, id) })),
		).Gap(8).Align(widget.AlignCenter)
		mainUsage := ggui.Distinct(ggui.Map(state.result, func(v chatResult) *protocol.Usage { return v.Chat.GetUsage() }), protocol.Same)
		mainFace := teamFace(m, id, id, mainUsage)
		children := ggui.View(state.teamCollapsed, func(folded bool) ggui.Widget {
			if folded {
				return widget.EmptyBox()
			}
			rows := make([]ggui.Widget, len(ids))
			for i, kid := range ids {
				rows[i] = teamRow(m, id, kid)
			}
			list := widget.Column(rows...).Gap(2).Stretch()
			divider := widget.Column(hline(), hline()).Gap(2).Stretch()
			return widget.Box(widget.Column(
				widget.Box(divider).Pad(2, 6),
				surface.Widget(&teamListCap{child: widget.HugY(skin.Scroll(list)), maxH: teamListMaxHeight, minH: teamListMinHeight}),
			).Gap(3).Stretch()).Pad(3, 0, 0, 0)
		})
		top := widget.Column(head, mainFace).Gap(3).Stretch()
		return widget.Box(widget.Column(top, children).Stretch()).Pad(4).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(13)
	})
}

// teamListCap bounds the expanded child list to at most maxH, yielding in short
// split panes so the feed and composer keep room.
type teamListCap struct {
	child      ggui.Widget
	maxH, minH float64
}

func (t *teamListCap) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	capH := t.maxH
	if c.MaxH > 0 && !math.IsInf(c.MaxH, 1) {
		capH = min(capH, max(min(t.minH, c.MaxH), math.Floor(c.MaxH*0.35)))
	}
	c.MaxH = min(c.MaxH, capH)
	return ggui.MeasureWidget(t.child, c, env)
}

func (t *teamListCap) Paint(dst *ggui.Canvas, r ggui.Rect) { dst.Paint(t.child, r) }

func teamRow(m *model, parent, kid string) ggui.Widget {
	usage := m.usageState(kid)
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		m.loadUsage(kid, usage)
		return m.every(10*time.Second, func() { m.loadUsage(kid, usage) })
	})
	face := teamFace(m, parent, kid, usage.usage)
	label := signal.Untrack(func() string { s, _ := m.session(kid); return sessionTitle(s, m.sessions.titles()[kid]) })
	button := ui.ButtonWith(face, func(ggui.UI) { m.openThread(parent, kid) }).
		Ghost().Pad(0).Radius(rowFillRadius).Name(label)
	return ui.Tooltip(button, T("Open its thread"))
}

// The main agent already owns this chat. Only its children open side threads.
func teamFace(m *model, parent, id string, usage ggui.Readable[*protocol.Usage]) ggui.Widget {
	sess := m.sessions.follow(id)
	title := ggui.Map(m.sessions.Titles, func(t map[string]string) string { return t[id] })
	showProgress := ggui.Map(m.Prefs, func(p prefs) bool { return p.AgentProgress })
	live := ggui.Derived(func(read ggui.Read) bool {
		s := read.Get(sess)
		if s.GetState() != protocol.StateRunning {
			return false
		}
		switch s.GetStatus() {
		case protocol.AgentWorking, protocol.AgentCompacting:
			return true
		}
		return id == parent && m.busy(id)
	})
	body := ggui.Reactive(func() ggui.Widget {
		s := signal.Get(sess)
		if s == nil {
			s = &protocol.SessionInfo{Id: id}
		}
		u := signal.Get(usage)
		head := []ggui.Widget{
			widget.Shrinkable(widget.Text(sessionTitle(s, signal.Get(title))).Size(12.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
			widget.Spacer(),
		}

		if u.GetContext() > 0 && u.GetWindow() > 0 {
			share := float64(u.GetContext()) / float64(u.GetWindow())
			head = append(head, widget.Text(Tf("Context %d%% · %s", int(share*100), tokens(u.GetContext()))).
				Size(11).Font(ggui.DefaultMonoFont()).Color(shareColor(share, skin.Fg)).NoWrap())
		}
		if waitsOnUser(s) {
			head = append(head, widget.Box(widget.Text(T("Needs you")).Size(10.5).Color(skin.DotWaiting).NoWrap()).
				Pad(0, 6).Radius(5).Border(1, skin.DotWaiting.Alpha(.45)))
		}
		status := statusLabel(s)
		if s.GetState() != "" && s.GetState() != protocol.StateRunning {
			status = stateLabel(s.GetState())
		} else if id == parent && s.GetStatus() != protocol.AgentWorking && s.GetStatus() != protocol.AgentCompacting && m.busy(id) {
			status = T("Working")
		}
		if id == parent {
			status = T("Main agent") + " · " + status
		}
		if signal.Get(showProgress) {
			m.sessions.minute()
			if left := jobLeft(s, m.sessions.jobWorked(id), ggui.ClockTime()); left != "" {
				status += " · " + left
			}
		}
		text := widget.Column(
			widget.Row(head...).Gap(8).Align(widget.AlignCenter),
			widget.Text(status).Size(11.5).Color(skin.Muted).NoWrap().Ellipsis(),
		).Gap(4).Stretch()
		row := widget.Row(agentBadged(m, s, 34, 15, "team:"+parent), widget.Expanded(text)).Gap(8).Align(widget.AlignCenter)
		return rowProgress(m, id, "team:"+parent, true, widget.Box(row).Pad(5, 10, 5, 5))
	})
	return surface.Widget(&dockFrame{child: body, working: live, radius: rowFillRadius})
}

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
