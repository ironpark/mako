package gui

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The blocks agents show (show_ui) are their daemon's, which lists them
// with where each goes; the window lays them over the document it draws,
// never into it: by default as the last of the right panel's tabs, which
// the panel is for, and shown as the block comes; elsewhere where the
// user allowed it. Every window of the daemon lays them out alike, as
// the list is the daemon's, and a window of another node has none of
// them: agents' blocks are their node's alone.

// setAgentBlocks takes the daemon's listing in: the blocks registered,
// the document drawn again with them, and a block new to the window
// shown.
func (m *model) setAgentBlocks(list []*protocol.AgentBlock) {
	list = m.withoutClosing(list)
	prev := signal.Peek(m.layout.AgentBlocks)
	if slices.EqualFunc(prev, list, func(a, b *protocol.AgentBlock) bool { return proto.Equal(a, b) }) {
		return
	}
	m.layout.forgetMoves(prev, list)
	signal.Set(m.layout.AgentBlocks, list)
	m.cleanupClosedAgentBlockBrowsers(list)
	defs := make([]blockDef, 0, len(list))
	for _, b := range list {
		name, origin, title := b.GetName(), blockOrigin{session: b.GetSessionId(), agent: b.GetAgent()}, b.GetTitle()
		label := cmpTone(title, cmpTone(b.GetAgent(), T("Agent")))
		defs = append(defs, blockDef{Name: name, Title: label, Chrome: chromePanel, Icon: "bot",
			Build: func(m *model, _ map[string]any, at blockPlace) blockView {
				return treeBlockView(m, name, origin, title, "", nil, at)
			},
			OnClose: func(m *model, _ *spaceWindowState, _ *layoutdoc.Node) { m.closeAgentBlock(name) }})
	}
	m.layout.blocks.replaceOf("agent:", defs)
	// The window is laid out again only as a block comes, goes or moves:
	// a new title is the registry's.
	if !slices.EqualFunc(prev, list, samePlace) {
		m.setWindowDoc(m.keepTabs(m.overlaid(m.layout.winBase)))
	}
	for _, b := range list {
		if !slices.ContainsFunc(prev, func(p *protocol.AgentBlock) bool { return p.GetName() == b.GetName() }) {
			m.revealBlock(b.GetName())
		}
	}
}

// closeAgentBlock closes an agent's block as the user asks: gone from the
// window at once, and closed by the daemon, whose it is. One the daemon does
// not close comes back.
func (m *model) closeAgentBlock(name string) {
	m.hideAgentBlock(name, false)
	req := &protocol.BlockEvent{Block: name, Kind: protocol.UiClose, Locale: m.currentLocale()}
	fetch(m, 30*time.Second, func(ctx context.Context, c *client.Client) (*protocol.PluginDone, error) {
		return c.BlockEvent(ctx, req)
	}, func(_ *protocol.PluginDone, err error) {
		if err != nil {
			delete(m.layout.agentClosing, name)
			m.connErr(err)
		} else if _, ok := m.layout.agentClosing[name]; ok {
			m.layout.agentClosing[name] = true
		}
		m.listAgentBlocksAgain()
	})
}

// hideAgentBlock takes an agent's block away ahead of the listing without
// it; closed says the daemon has closed it already.
func (m *model) hideAgentBlock(name string, closed bool) {
	list := signal.Peek(m.layout.AgentBlocks)
	if !slices.ContainsFunc(list, func(b *protocol.AgentBlock) bool { return b.GetName() == name }) {
		return
	}
	if m.layout.agentClosing == nil {
		m.layout.agentClosing = map[string]bool{}
	}
	m.layout.agentClosing[name] = false
	m.setAgentBlocks(list)
	m.layout.agentClosing[name] = closed
}

// withoutClosing is the listing without the blocks being closed. One closed
// yet listed is of a listing made before, or shown anew under its name: the
// next listing says which.
func (m *model) withoutClosing(list []*protocol.AgentBlock) []*protocol.AgentBlock {
	if len(m.layout.agentClosing) == 0 {
		return list
	}
	listed := map[string]bool{}
	out := make([]*protocol.AgentBlock, 0, len(list))
	for _, b := range list {
		name := b.GetName()
		closed, closing := m.layout.agentClosing[name]
		if !closing {
			out = append(out, b)
			continue
		}
		listed[name] = !closed
		if closed {
			m.listAgentBlocksAgain()
		}
	}
	maps.DeleteFunc(m.layout.agentClosing, func(name string, _ bool) bool { return !listed[name] })
	return out
}

func (m *model) listAgentBlocksAgain() {
	m.link.agentBlocksStale.Store(true)
	m.link.pollNow()
}

// keepTabs is d with each stack showing the tab it shows now, as agents'
// blocks come and go: where that went, the tab it came over. A block that
// came is noted with the tab it will cover.
func (m *model) keepTabs(d *layoutdoc.Doc) *layoutdoc.Doc {
	was := m.layout.peekWinDoc()
	shown := map[string]bool{}
	eachStack(was, func(n *layoutdoc.Node) {
		name := n.Children[layoutdoc.StackIndex(n, signal.Peek(m.nodeState(n).active))].Block
		for range len(m.layout.agentCover) + 1 {
			if d.BlockPath(name) != nil {
				break
			}
			name = m.layout.agentCover[name]
		}
		shown[name] = true
	})
	d = d.Clone()
	cover := map[string]string{}
	eachStack(d, func(n *layoutdoc.Node) {
		if i := slices.IndexFunc(n.Children, func(c *layoutdoc.Node) bool { return shown[c.Block] }); i >= 0 {
			n.Active = i
		}
		for _, c := range n.Children {
			if agentBlockSessionID(c.Block) == "" {
				continue
			}
			if over, ok := m.layout.agentCover[c.Block]; ok {
				cover[c.Block] = over
			} else if over := n.ActiveBlock(); over != c.Block {
				cover[c.Block] = over
			}
		}
	})
	m.layout.agentCover = cover
	return d
}

func eachStack(d *layoutdoc.Doc, fn func(n *layoutdoc.Node)) {
	d.Root.Walk(nil, func(path []*layoutdoc.Node) bool {
		if n := path[len(path)-1]; n.Kind == layoutdoc.KindStack && len(n.Children) > 0 {
			fn(n)
		}
		return true
	})
}

// arrangedDoc holds a user-rearranged overlay of agent blocks over a saved
// document JSON snapshot.
type arrangedDoc struct {
	doc  *layoutdoc.Doc
	over string // docKey(saved)
}

// layoutToEdit is the document a move of the user's edits: the saved document
// (never an unapproved staged layout), overlaid with active agent blocks and
// any per-document user arrangement when no stage targets that document.
// commitLayoutDoc saves it without agent blocks.
func (m *model) layoutToEdit() (string, *layoutdoc.Doc) { return m.layoutToEditIn(nil) }

func (m *model) layoutToEditIn(sw *spaceWindowState) (string, *layoutdoc.Doc) {
	if sw != nil {
		name := m.spacesNow().layoutNameOf(sw.spaceID)
		saved := m.savedLayoutDoc(name)
		// Never edit or persist an unapproved staged layout document.
		if st := m.layout.peekStage(); st != nil && st.GetDocument() == name {
			return name, saved
		}
		if len(signal.Peek(m.layout.AgentBlocks)) > 0 {
			return name, m.layout.overlayAgentBlocks(saved, name).Clone()
		}
		return name, saved
	}
	name, saved := m.activeLayoutDoc()
	if st := m.layout.peekStage(); st != nil && st.GetDocument() == name {
		return name, saved
	}
	if len(signal.Peek(m.layout.AgentBlocks)) > 0 {
		if m.spacesNow().shownLayoutName() == name && docKey(m.layout.winBase) == docKey(saved) {
			return name, m.layout.peekWinDoc().Clone()
		}
		return name, m.layout.overlayAgentBlocks(saved, name).Clone()
	}
	return name, saved
}

// arrange keeps d as where the user has the agents' blocks for docName, and
// returns d without them, the document to save.
func (l *layoutState) arrange(docName string, d *layoutdoc.Doc) *layoutdoc.Doc {
	saved := d.Clone()
	if !dropAgentBlocks(saved, func(string) bool { return true }) {
		if _, had := l.arranged[docName]; had {
			delete(l.arranged, docName)
			if l.arrangedRev != nil {
				signal.Add(l.arrangedRev, 1)
			}
		}
		return d
	}
	if l.arranged == nil {
		l.arranged = map[string]arrangedDoc{}
	}
	l.arranged[docName] = arrangedDoc{doc: d, over: docKey(saved)}
	if l.arrangedRev != nil {
		signal.Add(l.arrangedRev, 1)
	}
	return saved
}

// forgetMoves lets go of where the user moved the agents' blocks which are not
// in list, or which their agent has placed anew since prev, as the user allowed.
func (l *layoutState) forgetMoves(prev, list []*protocol.AgentBlock) {
	if len(l.arranged) == 0 {
		return
	}
	of := func(list []*protocol.AgentBlock, name string) *protocol.AgentBlock {
		if i := slices.IndexFunc(list, func(b *protocol.AgentBlock) bool { return b.GetName() == name }); i >= 0 {
			return list[i]
		}
		return nil
	}
	changed := false
	for name, a := range l.arranged {
		if a.doc == nil {
			delete(l.arranged, name)
			continue
		}
		d := a.doc.Clone()
		if dropAgentBlocks(d, func(block string) bool {
			was, is := of(prev, block), of(list, block)
			return is == nil || was != nil && !samePlace(was, is)
		}) {
			a.doc = d
			l.arranged[name] = a
			changed = true
		}
	}
	if changed && l.arrangedRev != nil {
		signal.Add(l.arrangedRev, 1)
	}
}

// dropAgentBlocks takes the agents' blocks which names out of d, and says
// whether there were any.
func dropAgentBlocks(d *layoutdoc.Doc, which func(name string) bool) bool {
	var ids []string
	d.Root.Walk(nil, func(path []*layoutdoc.Node) bool {
		if n := path[len(path)-1]; agentBlockSessionID(n.Block) != "" && which(n.Block) {
			ids = append(ids, n.ID)
		}
		return true
	})
	for _, id := range ids {
		removeNodeAndCollapse(d, id)
	}
	return len(ids) > 0
}

// docKey tells documents apart by what they hold.
func docKey(d *layoutdoc.Doc) string {
	body, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(body)
}

// drawWindowDoc draws d, with the agents' blocks over it.
func (m *model) drawWindowDoc(d *layoutdoc.Doc) {
	m.layout.drawWindowDoc(d, m.shownLayoutNameNow(), signal.Peek(m.Prefs), false)
}

// overlaid is d with the agents' blocks placed over it; d itself, with
// none. A block d places already, as a change staged to place it does,
// stays where d has it.
func (m *model) overlaid(d *layoutdoc.Doc) *layoutdoc.Doc {
	return m.layout.overlayAgentBlocks(d, m.shownLayoutNameNow())
}

// placeOp is where block b goes in d, the document named shown: where
// the user allowed it, when that is in d; else the right panel's last
// tab; else, with no right panel, the root's last child.
func placeOp(d *layoutdoc.Doc, b *protocol.AgentBlock, shown string) layoutdoc.Op {
	name := b.GetName()
	if p := b.GetParent(); p != "" && b.GetDocument() == shown && d.Node(p) != nil {
		node := map[string]any{"id": name, "block": name}
		if b.GetSize() > 0 {
			node["size"] = b.GetSize()
		}
		op := layoutdoc.Op{Op: "insert", Parent: p, Node: node}
		if i := int(b.GetIndex()); i >= 0 {
			op.Index = &i
		}
		return op
	}
	if st := firstStackIn(d.Node(layoutdoc.DetailsNode)); st != nil {
		return layoutdoc.Op{Op: "insert", Parent: st.ID, Node: name}
	}
	return layoutdoc.Op{Op: "insert", Parent: d.Root.ID, Node: map[string]any{"id": name, "block": name, "size": layoutdoc.DefaultDetailsSize}}
}

// samePlace says a and b are one block, placed alike.
func samePlace(a, b *protocol.AgentBlock) bool {
	return a.GetName() == b.GetName() && a.GetDocument() == b.GetDocument() && a.GetParent() == b.GetParent() &&
		a.GetIndex() == b.GetIndex() && a.GetSize() == b.GetSize()
}
