package gui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (m *model) ompRPCControls(id string) bool {
	s, _ := sessionIn(m.sessions.list(), id)
	return isOMPRPCSession(s) && s.GetState() == protocol.StateRunning &&
		nodeSupportsRevision(m.sessions.conn(), m.sessions.nodes(), s.GetNodeId(), protocol.RevisionOMPRPCControls)
}

func callOMPAction[R any](ctx context.Context, c *client.Client, nodeID, id, command string, input any) (R, error) {
	var result R
	var payload []byte
	if input != nil {
		var err error
		payload, err = json.Marshal(input)
		if err != nil {
			return result, err
		}
	}
	reply, err := c.OMPAction(ctx, &protocol.OMPAction{NodeId: nodeID, SessionId: id, Command: command, Input: payload})
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(reply.GetData(), &result)
	return result, err
}

func ompAction[R any](m *model, id, command string, input any, done func(R, error)) {
	s, ok := m.session(id)
	if !ok || !m.ompRPCControls(id) {
		var zero R
		done(zero, errors.New(T("This OMP session does not support the RPC controls.")))
		return
	}
	nodeID := m.remoteID(s.GetNodeId())
	timeout := 45 * time.Second
	switch command {
	case "work.compact", "tree.fork", "tree.navigate":
		timeout = 3 * time.Minute
	}
	fetch(m, timeout, func(ctx context.Context, c *client.Client) (R, error) {
		return callOMPAction[R](ctx, c, nodeID, id, command, input)
	}, done)
}

type ompDesktopCommand struct {
	name, panel, label string
}

func ompDesktopCommands() [10]ompDesktopCommand {
	return [...]ompDesktopCommand{
		{"rpc", "commands", T("OMP RPC controls")},
		{"queue", "queue", T("Manage OMP's message queue")},
		{"subagents", "subagents", T("View and manage OMP subagents")},
		{"tree", "tree", T("Browse conversation branches")},
		{"work", "work", T("Manage goals, tasks, and context")},
		{"slow", "models", T("Configure Slow Mode and context settings")},
		{"login", "models", T("Manage OMP provider accounts")},
		{"logout", "models", T("Manage OMP provider accounts")},
		{"voice", "media", T("Open OMP voice and dictation")},
		{"dictation", "media", T("Open OMP voice and dictation")},
	}
}

func (m *model) takeOMPRPCCommand(id string, state *chatState, draft string) bool {
	s, _ := m.session(id)
	if !isOMPRPCSession(s) {
		return false
	}
	name, ok := strings.CutPrefix(strings.TrimSpace(draft), "/")
	if !ok {
		return false
	}
	if strings.EqualFold(name, "live") {
		name = "voice"
	}
	for _, action := range ompDesktopCommands() {
		if !strings.EqualFold(name, action.name) {
			continue
		}
		if !m.ompRPCControls(id) {
			state.host.setSendNote(T("Open a live OMP RPC session on an updated Mako daemon to use this command."))
			return true
		}
		signal.Set(state.draft, "")
		signal.Set(state.ompPanel, action.panel)
		return true
	}
	return false
}

func (s *chatState) ompPanelOpen(panel string) ggui.Binding[bool] {
	return ggui.Bind(func(read ggui.Read) bool { return read.Get(s.ompPanel) == panel }, func(turn ggui.UI, open bool) {
		if open {
			turn.Set(s.ompPanel, panel)
		} else if turn.Peek(s.ompPanel) == panel {
			turn.Set(s.ompPanel, "")
		}
	})
}

func (m *model) ompDesktopPanels(id string, state *chatState) ggui.Widget {
	return ggui.If(ggui.Derived(func(read ggui.Read) bool { return m.ompRPCControls(id) }), func() ggui.Widget {
		open := state.ompPanelOpen
		return widget.Column(
			m.ompDesktopCommandPanel(id, state),
			m.ompQueuePanel(id, open("queue")),
			m.ompSubagentsPanel(id, open("subagents")),
			m.ompModelsPanel(id, open("models")),
			m.ompTreePanel(id, open("tree")),
			m.ompWorkPanel(id, open("work")),
			m.ompMediaPanel(id, open("media")),
		)
	})
}

func (m *model) ompDesktopCommandPanel(id string, state *chatState) ggui.Widget {
	query := ggui.State("")
	open := state.ompPanelOpen("commands")
	var items []ui.CommandEntry
	for _, action := range ompDesktopCommands() {
		switch action.name {
		case "rpc", "logout", "dictation":
			continue
		}
		items = append(items, ui.CommandItem(action.label, func(turn ggui.UI) { turn.Set(state.ompPanel, action.panel) }).Keywords("/"+action.name))
	}
	items = append(items,
		ui.CommandItem(T("Choose a model"), func(turn ggui.UI) { turn.Set(open, false); state.openModelPicker() }).Keywords("/model"),
		ui.CommandItem(T("Choose a skill"), func(turn ggui.UI) { turn.Set(open, false); state.openSkillPicker("") }).Keywords("/skill"),
		ui.CommandItem(T("Side questions"), func(turn ggui.UI) { turn.Set(open, false); m.openSideQuestion(id) }).Keywords("/btw"),
	)
	name := T("OMP RPC controls")
	return surface.Present(open, ui.Dialog(name, widget.AutoFocus(ui.Command(query, items...).Borderless().Placeholder(T("Search commands")).Name(name))).Width(540).OnDismiss(func() { signal.Set(query, "") }))
}
