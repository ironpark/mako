package gui

import (
	"context"
	"slices"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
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
	if s.GetNodeId() == g.NodeID && s.GetProject() == dir {
		return
	}
	if s.GetNodeId() != g.NodeID || s.GetAgent() == agentspec.ShellName {
		m.launch(agentspec.Target(s.GetAgent(), s.GetProfile()), g.NodeID, dir)
		return
	}
	windowID := m.windowOwnerForSession(id)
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
		m.showSwitchedSession(id, res)
		detail := ""
		if h := res.GetHandoff(); h != nil {
			detail = handoffDetail(h)
		}
		m.toastIn(windowID, ui.Toast(Tf("Moved to %s", groupName(g)), detail))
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
