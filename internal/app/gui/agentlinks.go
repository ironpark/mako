package gui

import (
	"path"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// The pairs of projects whose agents the user always lets message each other,
// and those of which the agents of the first may start agents in the second.
// The card of an agent that asks adds one; Settings takes it back.

// showAgentLinks shows the pairs st holds.
func (m *model) showAgentLinks(st *protocol.WorkspaceState) {
	show := func(to *ggui.StateValue[[][2]string], pairs [][2]string) {
		if !slices.Equal(signal.Peek(to), pairs) {
			signal.Set(to, pairs)
		}
	}
	show(m.settings.AgentLinks, shared.MessageLinks(st))
	show(m.settings.AgentStarts, shared.StartLinks(st))
}

// removeAgentLink has the agents the entry key is of ask again. It is given
// apart from the window's document, which has no part of the pairs.
func (m *model) removeAgentLink(key string) {
	gen := m.ws.gen
	m.giveDaemon(&protocol.Workspace{State: &protocol.WorkspaceState{AgentLinks: map[string]*protocol.ElementMeta{
		key: {RemovedAt: &protocol.HLC{Logical: 1}},
	}}}, func(ws *protocol.Workspace, err error) {
		if gen != m.ws.gen {
			return // an answer of the daemon the window left
		}
		if err != nil {
			m.connErr(err)
			return
		}
		m.takeWorkspace(ws)
	})
}

// linkedProjectName is what the user knows a project of a pair by: its name,
// or its repository's or folder's, with the node a folder is on when that is
// another's.
func linkedProjectName(key string, defs projectDefsState, nodes []*protocol.Node, self string) string {
	if id, ok := strings.CutPrefix(key, "project:"); ok {
		for _, p := range defs.projects {
			if p.ID == id && p.Name != "" {
				return p.Name
			}
		}
		return id
	}
	if remote, ok := strings.CutPrefix(key, "repo:"); ok {
		return path.Base(remote)
	}
	node, folder, ok := strings.Cut(strings.TrimPrefix(key, "folder:"), ":")
	if !ok {
		return key
	}
	name := path.Base(strings.ReplaceAll(folder, `\`, "/"))
	if node == self {
		return name
	}
	for _, n := range nodes {
		if n.GetId() == node && n.GetName() != "" {
			node = n.GetName()
		}
	}
	return Tf("%s on %s", name, node)
}

// messageLinksCard lists the pairs that message each other, away while there
// are none.
func messageLinksCard(m *model) ggui.Widget {
	return linkCard(m, m.settings.AgentLinks, "↔", shared.MessageLink,
		func(a, b string) string { return Tf("Stop messages between %s and %s", a, b) },
		func() ggui.Widget {
			return row(T("Projects that message each other"),
				T("Their agents write to each other without asking. Removing a pair also ends what you allowed single sessions of the two."), widget.EmptyBox())
		})
}

// startLinksCard is messageLinksCard for the pairs of starts.
func startLinksCard(m *model) ggui.Widget {
	return linkCard(m, m.settings.AgentStarts, "→", shared.StartLink,
		func(a, b string) string { return Tf("Stop agents of %s from starting agents in %s", a, b) },
		func() ggui.Widget {
			return row(T("Projects that start agents in another"),
				T("Agents of the first start agents in the second without asking. Removing a pair also ends what you allowed single sessions."), widget.EmptyBox())
		})
}

// linkCard lists the pairs in of under head, each by arrow and with a button
// called stop that takes back its entry, key.
func linkCard(m *model, of *ggui.StateValue[[][2]string], arrow string, key, stop func(a, b string) string, head func() ggui.Widget) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		pairs := signal.Get(of)
		if len(pairs) == 0 {
			return widget.EmptyBox()
		}
		defs, nodes, self := signal.Get(m.projectDefs), m.sessions.nodes(), m.sessions.peekConn().Self.GetId()
		rows := make([]ggui.Widget, 0, len(pairs)+1)
		rows = append(rows, head())
		for _, pair := range pairs {
			a, b := linkedProjectName(pair[0], defs, nodes, self), linkedProjectName(pair[1], defs, nodes, self)
			rows = append(rows, row(a+" "+arrow+" "+b, "",
				ui.Button(T("Remove"), func(ggui.UI) { m.removeAgentLink(key(pair[0], pair[1])) }).Outline().Name(stop(a, b))))
		}
		return card(rows...)
	})
}
