package daemon

import (
	"context"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
)

// A node let in, a phone, lists a computer's panels before it opens one,
// but may not list its plugins (plugins.go): what a plugin is, asks for
// and is allowed is the computer's own. list_panels is the narrowest
// listing that names them: the blocks the node's window layout documents
// place, and its agents' blocks, each by name, its title and a hint of
// its kind; nothing of permissions, settings or registries, and nothing
// of a plugin no document places. It lists only the blocks a node let in
// may already watch and tap (revision 30), so their titles give it nothing
// more: of the agents' blocks, none of a direct-SSH session's, which a
// peer may neither watch nor tap (hidesAgentBlock), and none a document
// places that is gone, whose name alone would tell of its session.

func (d *Daemon) handleListPanels(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypePanels, func(*protocol.ListPanels) (*protocol.Panels, error) {
		return &protocol.Panels{Panels: d.panels(ctx)}, nil
	})
}

// panels are the blocks the documents place, the default first and then
// by name, each depth first, its compact root after its root; then the
// agents' blocks; each block once, and only those the asker of ctx may
// see.
func (d *Daemon) panels(ctx context.Context) []*protocol.Panel {
	st := d.workspace.get(false).GetState()
	names := []string{layoutdoc.DefaultName}
	for n := range st.GetWindowLayouts() {
		if n != layoutdoc.DefaultName && workspace.WindowLayout(st, n) != nil {
			names = append(names, n)
		}
	}
	slices.Sort(names[1:])
	cat := d.blockCatalog()
	agents := d.agentBlocksFor(ctx)
	seen := map[string]bool{}
	var out []*protocol.Panel
	add := func(p *protocol.Panel) {
		if !seen[p.GetBlock()] {
			seen[p.GetBlock()] = true
			out = append(out, p)
		}
	}
	for _, name := range names {
		doc, _, _, err := d.layoutNow(name)
		if err != nil || doc == nil {
			continue
		}
		for _, root := range []*layoutdoc.Node{doc.Root, doc.Compact} {
			if root == nil {
				continue
			}
			root.Walk(nil, func(path []*layoutdoc.Node) bool {
				if n := path[len(path)-1]; n.Kind == layoutdoc.KindBlock && n.Block != "" {
					if p, ok := d.panelOf(ctx, n.Block, cat, agents); ok {
						add(p)
					}
				}
				return true
			})
		}
	}
	for _, b := range agents {
		add(agentPanel(b))
	}
	return out
}

// agentPanel is an agent's block as a panel.
func agentPanel(b *protocol.AgentBlock) *protocol.Panel {
	return &protocol.Panel{Block: b.GetName(), Title: protocol.Printable(b.GetTitle()), Kind: protocol.PanelAgent}
}

// panelOf is the block of the name a document places as a panel: its
// title as this node knows it, an agent's among agents, the agents' blocks
// the asker of ctx may see. A peer is told of an agent's block only as
// one of those: one it may not see, or one gone, as of a session closed
// or never on this node, is left out rather than listed as missing, as
// its name holds the session's ID; ok is false then.
func (d *Daemon) panelOf(ctx context.Context, name string, cat layoutdoc.Catalog, agents []*protocol.AgentBlock) (p *protocol.Panel, ok bool) {
	switch {
	case strings.HasPrefix(name, "plugin:"):
		if d.plugins != nil {
			for _, b := range d.plugins.Blocks() {
				if b.Name == name {
					return &protocol.Panel{Block: name, Title: b.Title, Kind: protocol.PanelPlugin}, true
				}
			}
		}
		return &protocol.Panel{Block: name, Kind: protocol.PanelMissing}, true
	case strings.HasPrefix(name, "agent:"):
		if i := slices.IndexFunc(agents, func(b *protocol.AgentBlock) bool { return b.GetName() == name }); i >= 0 {
			return agentPanel(agents[i]), true
		}
		if isFromPeer(ctx) {
			return nil, false
		}
		return &protocol.Panel{Block: name, Kind: protocol.PanelMissing}, true
	}
	for _, b := range layoutdoc.Builtin() {
		if b.Name == name {
			return &protocol.Panel{Block: name, Title: b.Title, Kind: protocol.PanelBuiltin}, true
		}
	}
	return &protocol.Panel{Block: name, Kind: protocol.PanelMissing}, true
}
