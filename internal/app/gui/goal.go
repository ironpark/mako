package gui

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type goalBannerState struct {
	goal           *protocol.GoalStatus
	supportsParity bool
	legacyOMP      bool
}

func sameGoalBannerState(a, b goalBannerState) bool {
	return a.supportsParity == b.supportsParity &&
		a.legacyOMP == b.legacyOMP &&
		protocol.Same(a.goal, b.goal)
}

// goalBanner shows the running session's goal and the actions its provider supports.
func goalBanner(m *model, id string) ggui.Widget {
	banner := ggui.Derived(func(read ggui.Read) goalBannerState {
		s, ok := sessionIn(m.sessions.list(), id)
		if !ok || s.GetState() != protocol.StateRunning || !s.GetGoal().Active() {
			return goalBannerState{}
		}
		conn, nodes := m.sessions.conn(), m.sessions.nodes()
		nodeID := s.GetNodeId()
		supportsParity := nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionProviderParity)
		legacyOMP := !supportsParity && isOMPRPCSession(s) &&
			nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionOMPRPCControls)
		return goalBannerState{
			goal:           s.GetGoal(),
			supportsParity: supportsParity,
			legacyOMP:      legacyOMP,
		}
	}).WithEqual(sameGoalBannerState)

	return ggui.View(banner, func(st goalBannerState) ggui.Widget {
		g := st.goal
		if g == nil {
			return widget.EmptyBox()
		}
		items := []ggui.Widget{
			icon("circle-dot").Size(13).Color(skin.AccentBright),
			widget.Text(goalLabel(g)).Size(12.5).Weight(ggui.WeightMedium).Color(skin.AccentBright).NoWrap(),
			widget.Expanded(ui.Tooltip(widget.Text(firstLine(g.GetText())).Size(12.5).NoWrap().Ellipsis(), g.GetText())),
		}
		if st.supportsParity {
			if g.GetCanPause() {
				action, glyph, label := protocol.GoalActionPause, "pause", T("Pause goal")
				if g.GetProviderStatus() == "paused" {
					action, glyph, label = protocol.GoalActionResume, "play", T("Resume goal")
				}
				items = append(items, goalActionButton(m, id, action, g.GetSourceRevision(), glyph, label))
			}
			if g.GetCanDrop() {
				items = append(items, goalActionButton(m, id, protocol.GoalActionDrop, g.GetSourceRevision(), "x", T("Drop goal")))
			}
			if g.GetCanEdit() {
				items = append(items, ui.Tooltip(
					ui.ButtonWith(icon("pencil").Size(13).Color(skin.Muted), func(ggui.UI) { m.askEditGoal(id) }).
						Ghost().Pad(4).Radius(6).Name(T("Edit goal")),
					T("Edit goal"),
				))
			}
			if g.GetCanClear() {
				items = append(items, ui.Tooltip(
					ui.ButtonWith(icon("x").Size(13).Color(skin.Muted), func(ggui.UI) { m.clearGoal(id) }).
						Ghost().Pad(4).Radius(6).Name(T("Clear goal")),
					T("Clear goal"),
				))
			}
		} else if st.legacyOMP {
			// Legacy <77 peer fallback via ompAction.
			if g.GetProviderStatus() != "budgetLimited" && g.GetProviderStatus() != "budget-limited" {
				label, op, glyph := T("Pause goal"), "pause_goal", "pause"
				if g.GetProviderStatus() == "paused" {
					label, op, glyph = T("Resume goal"), "resume_goal", "play"
				}
				items = append(items, ompWorkGoalButton(m, id, g.GetSourceRevision(), op, glyph, label))
			}
			items = append(items, ompWorkGoalButton(m, id, g.GetSourceRevision(), "drop_goal", "x", T("Drop goal")))
		} else {
			if g.GetCanEdit() {
				items = append(items, ui.Tooltip(
					ui.ButtonWith(icon("pencil").Size(13).Color(skin.Muted), func(ggui.UI) { m.askEditGoal(id) }).
						Ghost().Pad(4).Radius(6).Name(T("Edit goal")),
					T("Edit goal"),
				))
			}
			if g.GetCanClear() {
				items = append(items, ui.Tooltip(
					ui.ButtonWith(icon("x").Size(13).Color(skin.Muted), func(ggui.UI) { m.clearGoal(id) }).
						Ghost().Pad(4).Radius(6).Name(T("Clear goal")),
					T("Clear goal"),
				))
			}
		}
		row := widget.Row(items...).Gap(8).Align(widget.AlignCenter)
		return surface.Widget(&lane{child: widget.Box(row).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(6, 12)})
	})
}

func goalLabel(g *protocol.GoalStatus) string {
	switch g.GetProviderStatus() {
	case "paused":
		return T("Goal") + " · " + T("Paused")
	case "blocked":
		return T("Goal") + " · " + T("Blocked")
	case "usageLimited":
		return T("Goal") + " · " + T("Usage limited")
	case "budgetLimited", "budget-limited":
		return T("Goal") + " · " + T("Budget limited")
	default:
		return T("Goal")
	}
}

// askEditGoal opens the goal editor dialog over session id.
func (m *model) askEditGoal(id string) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	m.overlays.openGoal(id, s.GetGoal().GetText())
}

// submitGoal applies the edited goal objective to the active goal dialog target.
func (m *model) submitGoal() {
	id := m.overlays.goalTarget()
	s, ok := m.session(id)
	if !ok {
		m.overlays.closeGoal()
		return
	}
	objective := strings.TrimSpace(signal.Peek(m.overlays.GoalText))
	if objective == "" {
		signal.Set(m.overlays.GoalErr, T("Goal objective cannot be empty"))
		return
	}
	action := protocol.GoalActionSet
	if s.GetGoal().Active() {
		action = protocol.GoalActionEdit
	}
	req := &protocol.GoalAction{
		NodeId:    m.remoteID(s.GetNodeId()),
		SessionId: id,
		Action:    action,
		Objective: objective,
	}
	signal.Async(func() (*protocol.SessionInfo, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.GoalAction(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		if err != nil {
			signal.Set(m.overlays.GoalErr, err.Error())
			return
		}
		m.overlays.closeGoal()
		m.editSession(id, func(cur *protocol.SessionInfo) { cur.Goal = info.GetGoal() })
		m.link.pollNow()
	})
}

// clearGoal clears the active goal of session id.
func (m *model) clearGoal(id string) {
	rev := ""
	if s, ok := m.session(id); ok && nodeSupportsRevision(m.sessions.peekConn(), m.sessions.peekNodes(), s.GetNodeId(), protocol.RevisionProviderParity) {
		rev = s.GetGoal().GetSourceRevision()
	}
	m.runGoalAction(id, protocol.GoalActionClear, rev)
}

// runGoalAction executes a non-objective GoalAction ("clear", "pause", "resume",
// or "drop") against session id, forwarding targetRevision when set.
func (m *model) runGoalAction(id, action, targetRevision string) {
	info, ok := m.session(id)
	if !ok {
		return
	}
	req := &protocol.GoalAction{
		NodeId:         m.remoteID(info.GetNodeId()),
		SessionId:      id,
		Action:         action,
		TargetRevision: targetRevision,
	}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.GoalAction(ctx, req)
	}, func(updated *protocol.SessionInfo, err error) {
		if err != nil {
			m.connErr(err)
			return
		}
		m.editSession(id, func(cur *protocol.SessionInfo) { cur.Goal = updated.GetGoal() })
		m.link.pollNow()
	})
}

func goalActionButton(m *model, id, action, targetRevision, glyph, label string) ggui.Widget {
	return ui.Tooltip(
		ui.ButtonWith(icon(glyph).Size(13).Color(skin.Muted), func(ggui.UI) {
			m.runGoalAction(id, action, targetRevision)
		}).Ghost().Pad(4).Radius(6).Name(label),
		label,
	)
}

func goalDialog(m *model) ggui.Widget {
	return nameDialog(nameAsk{
		Open: m.overlays.GoalOpen, Text: m.overlays.GoalText, Err: m.overlays.GoalErr,
		Title: T("Edit goal"), Label: T("Goal"), Field: T("Goal objective"), Action: T("Save"),
		Placeholder: T("Describe the objective to work toward"), Submit: m.submitGoal,
	})
}
