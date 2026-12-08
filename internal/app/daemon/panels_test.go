package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock/agentstore"
)

// panelsText is panels as name=title:kind, joined by spaces.
func panelsText(p *protocol.Panels) string {
	var out []string
	for _, x := range p.GetPanels() {
		out = append(out, fmt.Sprintf("%s=%s:%s", x.GetBlock(), x.GetTitle(), x.GetKind()))
	}
	return strings.Join(out, " ")
}

// A phone lists a computer's panels by name and title, through its own
// daemon: the blocks the computer's documents place, a plugin's by its
// manifest's title and one it lacks as missing, then its agents'; and
// nothing of a plugin no document places. A node not let in lists none.
func TestANodeLetInListsTheComputersPanels(t *testing.T) {
	p := newBlockPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server := p.server
	plugin := func(id, title string) map[string]string {
		return map[string]string{
			"plugin.toml": "id = \"" + id + "\"\nversion = \"1.0.0\"\npublisher = \"test\"\napi = 2\nentry = \"main.js\"\npermissions = [\"storage\"]\n\n[[contributes.block]]\nid = \"ui\"\ntitle = \"" + title + "\"\n",
			"main.js":     `export default { activate(m) { m.blocks.register("ui", { state: {}, render: (s, ui) => ui.text("x") }) } }`,
		}
	}
	writePlugin(t, server, "placed", plugin("placed", "Placed block"))
	writePlugin(t, server, "hidden", plugin("hidden", "Secret project tracker"))
	waitForWithin(t, 20*time.Second, "the plugins listed", func() bool {
		list := server.plugins.List()
		return findPlugin(list, "placed") != nil && findPlugin(list, "hidden") != nil
	})
	doc := layoutdoc.Default()
	details := doc.Root.Children[len(doc.Root.Children)-1]
	details.Children = append(details.Children,
		&layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "p1", Block: "plugin:placed/ui"},
		&layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "p2", Block: "plugin:gone/ui"})
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.editWorkspace(&protocol.WorkspaceState{WindowLayouts: map[string]*protocol.LayoutEntry{"default": {Doc: body}}}, nil, true); err != nil {
		t.Fatal(err)
	}
	addSessionOf(t, server, "s1", "claude")
	if _, err := server.agentUI.Show("s1", "claude", "board", "Board", []byte(`{"kind":"text","text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	got, err := p.c.Panels(ctx, server.config().NodeID)
	if err != nil {
		t.Fatal(err)
	}
	text := panelsText(got)
	for _, want := range []string{"mako.files=Files:builtin", "plugin:placed/ui=Placed block:plugin", "plugin:gone/ui=:missing", "agent:s1/board=Board:agent"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %s in %s", want, text)
		}
	}
	if strings.Contains(text, "hidden") || strings.Contains(text, "Secret") {
		t.Fatalf("a plugin no document places was named: %s", text)
	}
	if strings.Index(text, "agent:s1/board") < strings.Index(text, "plugin:gone/ui") {
		t.Fatalf("the agents' blocks come before the documents': %s", text)
	}
	// Only names, titles and kinds cross: nothing more of a plugin.
	for _, x := range got.GetPanels() {
		if len(x.ProtoReflect().GetUnknown()) > 0 {
			t.Fatalf("a panel carries more: %v", x)
		}
	}
	// The phone's own daemon answers for itself, with no node named.
	own, err := p.c.Panels(ctx, "")
	if err != nil || strings.Contains(panelsText(own), "plugin:") {
		t.Fatalf("the phone's own panels: %v %v", own, err)
	}
}

// A node let in names no block of a direct-SSH session's, by either
// listing: list_panels keeps from it what list_agent_blocks does, the
// blocks it may neither watch nor tap, whether an agent shows one or a
// document places it, and lists the other agents' blocks as before. A
// front-end on the node's own socket lists them all.
func TestPeerListingsHideDirectSSHAgentBlocks(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	d.workspace.load(d.dir, d.config().NodeID)
	show := func(sessionID, node, id, title string) string {
		t.Helper()
		s, err := session.StartHeadless(session.Spec{ID: sessionID, NodeID: node, Agent: "claude", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		d.sessions.add(s)
		if _, err := d.agentUI.Show(sessionID, "claude", id, title, []byte(`{"kind":"text","text":"x"}`)); err != nil {
			t.Fatal(err)
		}
		return agentstore.Name(sessionID, id)
	}
	sshBlock := show("sshsess", "ssh:bastion", "deploy", "Bastion deploy")
	localBlock := show("localsess", d.config().NodeID, "board", "Local board")

	// A document places the direct-SSH session's block ahead of a missing
	// plugin's, so its panel comes from the document, not the agents' list.
	doc := layoutdoc.Default()
	details := doc.Root.Children[len(doc.Root.Children)-1]
	details.Children = append(details.Children,
		&layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "a1", Block: sshBlock},
		&layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "p1", Block: "plugin:gone/ui"})
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.editWorkspace(&protocol.WorkspaceState{WindowLayouts: map[string]*protocol.LayoutEntry{"default": {Doc: body}}}, nil, true); err != nil {
		t.Fatal(err)
	}

	panels := func(reply *protocol.Envelope) string {
		t.Helper()
		if reply.Type() != protocol.TypePanels {
			t.Fatalf("list_panels got %s: %v", reply.Type(), reply.GetError())
		}
		return panelsText(reply.GetPanels())
	}
	agentBlocks := func(reply *protocol.Envelope) []string {
		t.Helper()
		if reply.Type() != protocol.TypeAgentBlocks {
			t.Fatalf("list_agent_blocks got %s: %v", reply.Type(), reply.GetError())
		}
		var names []string
		for _, b := range reply.GetAgentBlocks().GetBlocks() {
			names = append(names, b.GetName())
		}
		return names
	}

	sshPanel := sshBlock + "=Bastion deploy:agent"
	localPanel := localBlock + "=Local board:agent"

	peer := panels(peerRPC(t, d, protocol.TypeListPanels, &protocol.ListPanels{}))
	if strings.Contains(peer, "sshsess") || strings.Contains(peer, "Bastion") {
		t.Errorf("a peer's list_panels names the direct-SSH session's block: %s", peer)
	}
	if !strings.Contains(peer, localPanel) || !strings.Contains(peer, "plugin:gone/ui=:missing") {
		t.Errorf("a peer's list_panels lacks what it may see: %s", peer)
	}

	local := panels(localRPC(t, d, protocol.TypeListPanels, &protocol.ListPanels{}))
	if !strings.Contains(local, sshPanel) || !strings.Contains(local, localPanel) {
		t.Errorf("the node's own list_panels lacks an agent's block: %s", local)
	}
	if strings.Index(local, sshPanel) > strings.Index(local, "plugin:gone/ui") {
		t.Errorf("the placed direct-SSH block was not listed from the document: %s", local)
	}

	if got := agentBlocks(peerRPC(t, d, protocol.TypeListAgentBlocks, &protocol.ListAgentBlocks{})); !slices.Equal(got, []string{localBlock}) {
		t.Errorf("a peer's list_agent_blocks = %v, want [%s]", got, localBlock)
	}
	if got := agentBlocks(localRPC(t, d, protocol.TypeListAgentBlocks, &protocol.ListAgentBlocks{})); !slices.Equal(got, []string{sshBlock, localBlock}) {
		t.Errorf("the node's own list_agent_blocks = %v, want [%s %s]", got, sshBlock, localBlock)
	}
}

func TestANodeNotLetInListsNoPanels(t *testing.T) {
	phone := meshDaemon(t, "phone")
	stranger := meshDaemon(t, "stranger", p2pAddr(phone))
	waitFor(t, "the stranger among the phone's peers", func() bool { _, ok := phone.peers.get(stranger.config().NodeID); return ok })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if list, err := dialDaemon(t, phone).Panels(ctx, stranger.config().NodeID); err == nil {
		t.Fatalf("listed a stranger's panels: %v", list)
	}
}
