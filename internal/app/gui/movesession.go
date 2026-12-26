package gui

import (
	"cmp"
	"context"
	"image/color"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// moveSession moves session id to section g: the same session and its
// conversation, its agent now working in g's folder. A shell, which has no
// conversation to take along, and a session of another host start again
// there instead, and the old one stays.
func (m *model) moveSession(id string, g sessionGroup) {
	s, ok := m.session(id)
	if !ok || slices.ContainsFunc(g.Sessions, func(o *protocol.SessionInfo) bool { return o.GetId() == id }) {
		return // gone, or where it already is
	}
	dir := g.Project
	if dir == "" {
		dir = s.GetProject()
	}
	windowID := m.windowOwnerForSession(id)
	set := m.spacesNow()
	o := origin{window: m.dialogOwnerForSpace(windowID), shown: set.spaceID(set.Space)}
	o.space = cmp.Or(o.window, o.shown)
	if o.space == allSpaceID { // which keeps none: it goes where g is
		home, _ := set.placeOf(g.Key, groupOwners(g))
		if g.None { // which is no space's: it stays where it is
			home = m.whereabouts().of(s)
		}
		o.space = set.spaceID(home)
	}
	if s.GetNodeId() == g.NodeID && s.GetProject() == dir {
		m.moveTo(o.space, nil, []*protocol.SessionInfo{s}) // from another space
		return
	}
	if s.GetNodeId() != g.NodeID || s.GetAgent() == agentspec.ShellName {
		m.startSessionFrom(o, newSession{Agent: agentspec.Target(s.GetAgent(), s.GetProfile()), NodeID: g.NodeID, Project: dir}, outgoing{})
		return
	}
	fail := func(why string) {
		m.toastIn(windowID, ui.Toast(Tf("Could not move %s", sessionLabel(s)), why).Destructive())
	}
	if why := m.cannotMove(s); why != "" {
		fail(why)
		return
	}
	req := &protocol.SwitchSessionAgent{
		NodeId:    m.remoteID(s.GetNodeId()),
		SessionId: id,
		Agent:     s.GetAgent(),
		Profile:   s.GetProfile(),
		Project:   dir,
	}
	signal.Async(func() (*protocol.SwitchSessionAgentResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return nil, err
		}
		return c.SwitchSessionAgent(ctx, req)
	}, func(res *protocol.SwitchSessionAgentResult, err error) {
		if err != nil {
			fail(nodeErr(err))
			return
		}
		was := m.whereabouts()
		from := was.set.spaceID(was.of(s))
		m.showSwitchedSession(id, res)
		if now, ok := m.session(id); ok {
			m.moveTo(o.space, nil, []*protocol.SessionInfo{now})
			cur := m.whereabouts()
			m.moveSessionTab(now, from, cur.set.spaceID(cur.of(now)))
		}
		detail := ""
		if h := res.GetHandoff(); h != nil {
			detail = handoffDetail(h)
		}
		title := Tf("Moved to %s", groupName(g))
		if g.None {
			title = T("Took out of project")
		}
		m.toastIn(windowID, ui.Toast(title, detail))
	})
}

// cannotMove is why s cannot move to another folder now, "" if it can.
func (m *model) cannotMove(s *protocol.SessionInfo) string {
	switch {
	case config.IsSSHNodeID(s.GetNodeId()):
		return T("Sessions over direct SSH cannot be moved.")
	case !m.nodeHas(s.GetId(), protocol.RevisionMoveSession):
		return T("Update this node's daemon to move sessions.")
	case m.sessionConfiguredSandboxed(s):
		return T("Sandboxed sessions cannot be moved.")
	case s.GetState() != protocol.StateRunning:
		return ""
	case s.GetApproval() != nil || s.GetDialog() != nil || s.GetStatus() == protocol.AgentWaiting:
		return T("It is waiting for you. Answer it, then move it.")
	case protocol.AtWork(s.GetStatus()) || s.GetBusy():
		return T("It is working. Move it once it is done.")
	}
	return ""
}

// agentGroupDrop moves an agent dropped anywhere on w, the group of project
// g in the agents list, to g. The group's own agents only reorder.
func agentGroupDrop(m *model, w ggui.Widget, g sessionGroup) ggui.Widget {
	over := ggui.State(false)
	return widget.DropZone(surface.Widget(&dropOutline{child: w, over: over}), func(d widget.Dropped[tabDrag]) {
		signal.Set(over, false)
		m.endDrag()
		m.moveSession(d.Value.ID, g)
	}).Accept(func(d tabDrag) bool {
		_, ok := m.session(d.ID)
		return ok && !slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == d.ID })
	}).OnHover(signal.Setter(over))
}

// dropOutline outlines its child while a drag is over it, taking no room.
type dropOutline struct {
	child ggui.Widget
	over  *ggui.StateValue[bool]
	line  color.Color
}

func (w *dropOutline) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.line = ggui.ResolveColor(skin.AccentBright, env)
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *dropOutline) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(w.child, r)
	if signal.Get(w.over) {
		dst.StrokeRoundRect(r, 8, 1, w.line)
	}
}
