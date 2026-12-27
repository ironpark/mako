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
		return ggui.View(state.teamCollapsed, func(folded bool) ggui.Widget {
			label := pick(folded, T("Expand team"), T("Collapse team"))
			toggle := ui.ButtonWith(widget.Row(
				icon(pick(folded, "chevron-right", "chevron-down")).Size(13).Color(skin.Muted),
				widget.Text(T("Team")).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.Muted).NoWrap(),
				muted(widget.Text(Tf("%d agents through mako", len(ids))).Size(11).NoWrap()),
			).Gap(6).Align(widget.AlignCenter), func(ggui.UI) { signal.Set(state.teamCollapsed, !folded) }).Ghost().Pad(3, 4).Name(label)
			head := widget.Row(ui.Tooltip(toggle, label), widget.Spacer(), sonarButton(m, id, state),
				teamMenu(m, signal.Untrack(func() []ui.MenuEntry { return teamItems(m, id) })),
			).Gap(8).Align(widget.AlignCenter)
			mainUsage := ggui.Map(state.result, func(v chatResult) *protocol.Usage { return v.Chat.GetUsage() })
			parts := []ggui.Widget{head, teamFace(m, id, id, mainUsage)}
			if !folded {
				rows := make([]ggui.Widget, len(ids))
				for i, kid := range ids {
					rows[i] = teamRow(m, id, kid)
				}
				list := widget.Column(rows...).Gap(2).Stretch()
				divider := widget.Column(hline(), hline()).Gap(2).Stretch()
				parts = append(parts, widget.Box(divider).Pad(2, 6), widget.Box(widget.HugY(skin.Scroll(list))).MaxHeight(154))
			}
			return widget.Box(widget.Column(parts...).Gap(3).Stretch()).Pad(4).Fill(skin.Surface2).Border(1, skin.BorderAccent).Radius(13).Clip()
		})
	})
}

func teamRow(m *model, parent, kid string) ggui.Widget {
	usage := m.usageState(kid)
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		m.loadUsage(kid, usage)
		return m.every(10*time.Second, func() { m.loadUsage(kid, usage) })
	})
	face := teamFace(m, parent, kid, usage.usage)
	label := signal.Untrack(func() string { s, _ := m.session(kid); return sessionTitle(s, m.sessions.titles()[kid]) })
	button := ui.ButtonWith(face, func(ggui.UI) { m.openThread(parent, kid) }).
		Ghost().Pad(0).Radius(9).Name(label)
	return ui.Tooltip(button, T("Open its thread"))
}

// The main agent already owns this chat. Only its children open side threads.
func teamFace(m *model, parent, id string, usage ggui.Readable[*protocol.Usage]) ggui.Widget {
	live := ggui.Derived(func(read ggui.Read) bool {
		s, _ := m.session(id)
		return s.GetState() == protocol.StateRunning && (s.GetStatus() == protocol.AgentWorking || s.GetStatus() == protocol.AgentCompacting)
	})
	body := ggui.Reactive(func() ggui.Widget {
		s, _ := m.session(id)
		u := signal.Get(usage)
		head := []ggui.Widget{
			widget.Shrinkable(widget.Text(sessionTitle(s, m.sessions.titles()[id])).Size(12.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis()),
			widget.Spacer(),
		}

		if u.GetContext() > 0 && u.GetWindow() > 0 {
			share := float64(u.GetContext()) / float64(u.GetWindow())
			head = append(head, widget.Text(Tf("Context %d%% · %s", u.GetContext()*100/u.GetWindow(), tokens(u.GetContext()))).
				Size(11).Font(ggui.DefaultMonoFont()).Color(shareColor(share, skin.Fg)).NoWrap())
		}
		if waitsOnUser(s) {
			head = append(head, widget.Box(widget.Text(T("Needs you")).Size(10.5).Color(skin.DotWaiting).NoWrap()).
				Pad(0, 6).Radius(5).Border(1, skin.DotWaiting.Alpha(.45)))
		}
		status := statusLabel(s)
		if id == parent {
			status = T("Main agent") + " · " + status
		}
		if signal.Get(ggui.Map(m.Prefs, func(p prefs) bool { return p.AgentProgress })) {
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
		return rowProgress(m, id, true, widget.Box(row).Pad(5, 10, 5, 5))
	})
	face := widget.Box(body).Radius(9).Clip()
	return surface.Widget(&dockFrame{child: face, working: live, radius: 9})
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
