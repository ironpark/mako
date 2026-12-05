package gui

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// shouldDropConnOnTransition reports whether a session's state change invalidates
// its existing terminal attachment: entering stopped (daemon restart or sleep)
// or leaving exited (in-place resume from this window, another window, or CLI).
func shouldDropConnOnTransition(prev, next protocol.SessionState) bool {
	if next == protocol.StateStopped && prev != protocol.StateStopped {
		return true
	}
	return prev == protocol.StateExited && next != protocol.StateExited
}

// nodeSupportsRevision reports whether both the local daemon (which forwards
// RPCs to peers) and nodeID's daemon advertise at least revision, using
// reactive snapshots of Conn and Nodes.
func nodeSupportsRevision(conn connState, nodes []*protocol.Node, nodeID string, revision int64) bool {
	if conn.Self == nil || conn.Self.GetRevision() < revision {
		return false
	}
	if conn.Self.GetId() == nodeID {
		return true
	}
	for _, n := range nodes {
		if n.GetId() == nodeID {
			return n.GetRevision() >= revision
		}
	}
	return false
}

func (m *model) canResumeSession(s *protocol.SessionInfo) bool {
	return s != nil && s.GetState() == protocol.StateExited &&
		nodeSupportsRevision(ggui.Peek(m.Conn), ggui.Peek(m.Nodes), s.GetNodeId(), protocol.RevisionResumeSession)
}

// canResume reports whether session id is exited and both the local daemon and
// the session's host daemon support in-place ResumeSession.
func (m *model) canResume(id string) bool {
	s, ok := m.session(id)
	return ok && m.canResumeSession(s)
}

func (m *model) setResuming(id string, active bool) {
	m.Resuming.Update(func(v map[string]bool) map[string]bool {
		v = maps.Clone(v)
		if v == nil {
			v = map[string]bool{}
		}
		if active {
			v[id] = true
		} else {
			delete(v, id)
		}
		return v
	})
}

// resumeSession restarts an exited session in place via ResumeSession, keeping
// its session ID, tab, worktree, sandbox, and native conversation when available.
func (m *model) resumeSession(id string) {
	s, ok := m.session(id)
	if !ok || !m.canResumeSession(s) {
		return
	}
	if ggui.Peek(m.Resuming)[id] {
		return
	}
	m.setResuming(id, true)
	req := &protocol.ResumeSession{SessionId: id, NodeId: m.remoteID(s.GetNodeId())}
	fetch(m, 30*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		return c.Resume(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		m.setResuming(id, false)
		if err != nil {
			if m.toaster != nil {
				m.toaster.Push(ui.Toast(T("Could not resume session"), err.Error()))
			}
			return
		}
		if info != nil {
			m.applyResumedSession(info)
		}
	})
}

// applyResumedSession drops the exited terminal connection, applies the resumed
// SessionInfo to the model, and immediately re-attaches visible panes.
func (m *model) applyResumedSession(info *protocol.SessionInfo) {
	id := info.GetId()
	if id == "" {
		return
	}
	if m.dropConn(id) {
		m.Attached.Set(slices.DeleteFunc(slices.Clone(ggui.Peek(m.Attached)), func(tab string) bool { return tab == id }))
	}
	delete(m.redials, id)
	next := proto.CloneOf(info)
	next.LastOutput, next.LastMessage = nil, nil
	next.Title = protocol.BareTitle(next.GetTitle())
	sessions := slices.Clone(ggui.Peek(m.Sessions))
	replaced := false
	for i, s := range sessions {
		if s.GetId() == id {
			sessions[i] = next
			replaced = true
			break
		}
	}
	if !replaced {
		sessions = append(sessions, next)
	}
	m.Sessions.Set(sessions)
	m.attachVisible()
}

func resumeActionLabel(s *protocol.SessionInfo, resuming bool) string {
	hasConv := s.GetConversationId() != ""
	if resuming {
		if hasConv {
			return T("Resuming…")
		}
		return T("Restarting…")
	}
	if hasConv {
		return T("Resume session")
	}
	return T("Restart session")
}

type exitedViewState struct {
	exited      bool
	hasExitCode bool
	exitCode    int64
	hasConv     bool
	canResume   bool
	resuming    bool
}

func (m *model) exitedViewOfSession(id string) ggui.Readable[exitedViewState] {
	return ggui.Derived(func() exitedViewState {
		s, ok := sessionIn(m.Sessions.Get(), id)
		if !ok {
			return exitedViewState{}
		}
		resuming := m.Resuming.Get()[id]
		st := s.GetState()
		if st != protocol.StateExited && !(resuming && st == protocol.StateStopped) {
			return exitedViewState{}
		}
		return exitedViewState{
			exited:      true,
			hasExitCode: s.ExitCode != nil,
			exitCode:    s.GetExitCode(),
			hasConv:     s.GetConversationId() != "",
			canResume:   nodeSupportsRevision(m.Conn.Get(), m.Nodes.Get(), s.GetNodeId(), protocol.RevisionResumeSession),
			resuming:    resuming,
		}
	})
}

func (st exitedViewState) title() string {
	if st.hasExitCode {
		return Tf("Process exited with code %d", st.exitCode)
	}
	return T("Session exited")
}

func (st exitedViewState) buttonLabel() string {
	if st.resuming {
		if st.hasConv {
			return T("Resuming…")
		}
		return T("Restarting…")
	}
	if st.hasConv {
		return T("Resume session")
	}
	return T("Restart session")
}

// exitedCard surfaces an exited session at the foot of Chat with a one-click
// in-place resume/restart action.
func exitedCard(m *model, id string) ggui.Widget {
	return ggui.View(m.exitedViewOfSession(id), func(st exitedViewState) ggui.Widget {
		if !st.exited {
			return widget.Box()
		}
		head := widget.Row(
			icon("refresh-cw").Size(15).Color(skin.Muted),
			widget.Expanded(widget.Text(st.title()).Size(13.5).Weight(ggui.WeightMedium)),
		).Gap(8).Align(widget.AlignCenter)
		note := T("Restart to start a fresh process in the same tab.")
		if st.hasConv {
			note = T("Resume to continue this conversation in the same tab.")
		}
		var actions []ggui.Widget
		if st.canResume {
			btn := ui.Button(st.buttonLabel(), func() { m.resumeSession(id) })
			if st.resuming {
				btn = btn.Disabled(true)
			}
			actions = append(actions, btn)
		}
		if m.canSwitchSessionView(id) {
			actions = append(actions, ui.Button(T("Show terminal"), func() { m.setChatMode(id, false) }).Ghost())
		}
		rows := []ggui.Widget{head, muted(widget.Text(note).Size(12.5))}
		if len(actions) > 0 {
			rows = append(rows, widget.Wrap(actions...).Gap(8).RunGap(8).Align(widget.AlignCenter))
		}
		card := widget.Box(widget.Column(rows...).Gap(10).Stretch()).
			Fill(skin.Surface1).Border(1, skin.Border).Radius(12).Pad(12, 14)
		return &lane{child: arrive(widget.Box(card).Pad(0, 0, 8, 0))}
	})
}

// exitedBar surfaces an exited session in one line over the terminal view with
// a one-click in-place resume/restart button.
func exitedBar(m *model, id string) ggui.Widget {
	return ggui.View(m.exitedViewOfSession(id), func(st exitedViewState) ggui.Widget {
		if !st.exited {
			return widget.Box()
		}
		row := []ggui.Widget{
			icon("refresh-cw").Size(14).Color(skin.Muted),
			widget.Expanded(widget.Text(st.title()).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
		}
		if st.canResume {
			btn := ui.Button(st.buttonLabel(), func() { m.resumeSession(id) }).Outline()
			if st.resuming {
				btn = btn.Disabled(true)
			}
			row = append(row, btn)
		}
		return widget.Column(
			widget.Box(widget.Row(row...).Gap(10).Align(widget.AlignCenter)).Pad(6, 12).Fill(skin.Surface2),
			hline(),
		).Stretch()
	})
}
