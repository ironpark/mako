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

	"google.golang.org/protobuf/proto"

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

// panelsDaemon is a daemon of no peers, with its workspace, to list the
// panels of.
func panelsDaemon(t *testing.T) *Daemon {
	t.Helper()
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	d.workspace.load(d.dir, d.config().NodeID)
	return d
}

// Blocks of the direct-SSH session sshsess the documents of placeSSHBlocks
// place, and the plugin blocks, missing, each is placed ahead of.
const (
	sshDeploy  = "agent:sshsess/deploy" // in the default document's root
	sshLogs    = "agent:sshsess/logs"   // in the compact root of "side" alone
	deployNext = "plugin:gone/ui"
	logsNext   = "plugin:other/ui"
)

// placeSSHBlocks writes the window layout documents: the default one places
// sshDeploy in its root, ahead of deployNext; "side" places sshLogs in its
// compact root alone, ahead of logsNext. A placed block's panel comes before
// the one placed after it only if it is listed from its document.
func placeSSHBlocks(t *testing.T, d *Daemon) {
	t.Helper()
	def := layoutdoc.Default()
	details := def.Root.Children[len(def.Root.Children)-1]
	details.Children = append(details.Children,
		&layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "a1", Block: sshDeploy},
		&layoutdoc.Node{Kind: layoutdoc.KindBlock, ID: "p1", Block: deployNext})
	side := layoutdoc.Default()
	side.Compact = &layoutdoc.Node{ID: "phone", Kind: layoutdoc.KindColumn, Children: []*layoutdoc.Node{
		{ID: "main", Kind: layoutdoc.KindPanes, Panes: layoutdoc.MainPanes},
		{ID: "a2", Kind: layoutdoc.KindBlock, Block: sshLogs},
		{ID: "p2", Kind: layoutdoc.KindBlock, Block: logsNext},
	}}
	layouts := map[string]*protocol.LayoutEntry{}
	for name, doc := range map[string]*layoutdoc.Doc{layoutdoc.DefaultName: def, "side": side} {
		body, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		layouts[name] = &protocol.LayoutEntry{Doc: body}
	}
	// Inject legacy polluted WindowLayouts directly into workspace state to
	// test panels.go's defense-in-depth hiding (editWorkspace now strips
	// agent: blocks at the persistence boundary).
	d.workspace.mu.Lock()
	next := proto.CloneOf(d.workspace.state)
	if next == nil {
		next = &protocol.WorkspaceState{}
	}
	next.WindowLayouts = layouts
	d.workspace.setLocked(next)
	d.workspace.mu.Unlock()
}

// listPanels is d's list_panels, asked by a peer or by a front-end of its
// own, as panelsText.
func listPanels(t *testing.T, d *Daemon, peer bool) string {
	t.Helper()
	reply := streamRPC(t, d, peer, protocol.TypeListPanels, &protocol.ListPanels{})
	if reply.Type() != protocol.TypePanels {
		t.Fatalf("list_panels (peer %v) got %s: %v", peer, reply.Type(), reply.GetError())
	}
	return panelsText(reply.GetPanels())
}

// listAgentBlocks is the names of d's list_agent_blocks, asked as
// listPanels is.
func listAgentBlocks(t *testing.T, d *Daemon, peer bool) []string {
	t.Helper()
	reply := streamRPC(t, d, peer, protocol.TypeListAgentBlocks, &protocol.ListAgentBlocks{})
	if reply.Type() != protocol.TypeAgentBlocks {
		t.Fatalf("list_agent_blocks (peer %v) got %s: %v", peer, reply.Type(), reply.GetError())
	}
	var names []string
	for _, b := range reply.GetAgentBlocks().GetBlocks() {
		names = append(names, b.GetName())
	}
	return names
}

// before reports whether the listing names a ahead of b, both in it.
func before(text, a, b string) bool {
	i, j := strings.Index(text, a), strings.Index(text, b)
	return i >= 0 && j >= 0 && i < j
}

// A node let in names no block of a direct-SSH session's, by either
// listing: list_panels keeps from it what list_agent_blocks does, the
// blocks it may neither watch nor tap, whether an agent shows one or a
// document places it, in a root or a compact root, of the default
// document or another; and, once the session is closed, a block a
// document still places, whose name alone holds the session's ID. It
// lists the other agents' blocks as before. A front-end on the node's own
// socket lists them all, and a placed block gone as missing.
func TestPeerListingsHideDirectSSHAgentBlocks(t *testing.T) {
	d := panelsDaemon(t)
	start := func(sessionID, node string) {
		t.Helper()
		s, err := session.StartHeadless(session.Spec{ID: sessionID, NodeID: node, Agent: "claude", Project: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		d.sessions.add(s)
	}
	show := func(sessionID, id, title string) {
		t.Helper()
		if _, err := d.agentUI.Show(sessionID, "claude", id, title, []byte(`{"kind":"text","text":"x"}`)); err != nil {
			t.Fatal(err)
		}
	}
	start("sshsess", "ssh:bastion")
	start("localsess", d.config().NodeID)
	show("sshsess", "deploy", "Bastion deploy")
	show("sshsess", "logs", "Bastion logs")
	show("localsess", "board", "Local board")
	localBlock := agentstore.Name("localsess", "board")
	localPanel := localBlock + "=Local board:agent"
	placeSSHBlocks(t, d)

	peer := listPanels(t, d, true)
	if strings.Contains(peer, "sshsess") || strings.Contains(peer, "Bastion") {
		t.Errorf("a peer's list_panels names the direct-SSH session's blocks: %s", peer)
	}
	for _, want := range []string{localPanel, deployNext + "=:missing", logsNext + "=:missing"} {
		if !strings.Contains(peer, want) {
			t.Errorf("a peer's list_panels lacks %s: %s", want, peer)
		}
	}
	local := listPanels(t, d, false)
	if !before(local, sshDeploy+"=Bastion deploy:agent", deployNext) || !before(local, sshLogs+"=Bastion logs:agent", logsNext) || !strings.Contains(local, localPanel) {
		t.Errorf("the node's own list_panels lacks an agent's block where its document places it: %s", local)
	}
	if got := listAgentBlocks(t, d, true); !slices.Equal(got, []string{localBlock}) {
		t.Errorf("a peer's list_agent_blocks = %v, want [%s]", got, localBlock)
	}
	if got, want := listAgentBlocks(t, d, false), []string{sshDeploy, sshLogs, localBlock}; !slices.Equal(got, want) {
		t.Errorf("the node's own list_agent_blocks = %v, want %v", got, want)
	}

	// Closed, the session is no longer this node's, direct-SSH or not;
	// the documents place its blocks still.
	d.sessions.remove("sshsess")
	d.agentUI.CloseSession("sshsess")
	if d.isLocalSSHSession("sshsess") {
		t.Fatal("a closed session is still a direct-SSH one of this node's")
	}
	if peer := listPanels(t, d, true); strings.Contains(peer, "sshsess") || !strings.Contains(peer, localPanel) {
		t.Errorf("a peer's list_panels after the close: %s", peer)
	}
	if local := listPanels(t, d, false); !before(local, sshDeploy+"=:missing", deployNext) || !before(local, sshLogs+"=:missing", logsNext) {
		t.Errorf("the node's own list_panels lists no placed block gone as missing: %s", local)
	}
}

// A node the documents reach, as a workspace's do every node of it, but
// that never had the direct-SSH session their agent blocks are of, names
// none of them to a peer either; its own front-ends see them missing.
func TestPeerListsNoAgentBlockOfASessionNeverHere(t *testing.T) {
	d := panelsDaemon(t)
	placeSSHBlocks(t, d)
	if peer := listPanels(t, d, true); strings.Contains(peer, "sshsess") || !strings.Contains(peer, deployNext+"=:missing") {
		t.Errorf("a peer's list_panels: %s", peer)
	}
	if local := listPanels(t, d, false); !before(local, sshDeploy+"=:missing", deployNext) || !before(local, sshLogs+"=:missing", logsNext) {
		t.Errorf("the node's own list_panels: %s", local)
	}
}

// A peer may not list the panels or agent blocks of an SSH host itself,
// as it may not watch or tap them: the request is refused, not relayed.
func TestPeerListingsOfAnSSHHostAreRefused(t *testing.T) {
	d := panelsDaemon(t)
	for _, tc := range []struct {
		typ  protocol.Type
		body proto.Message
	}{
		{protocol.TypeListPanels, &protocol.ListPanels{NodeId: "ssh:bastion"}},
		{protocol.TypeListAgentBlocks, &protocol.ListAgentBlocks{NodeId: "ssh:bastion"}},
		{protocol.TypeListPanels, &protocol.ListPanels{NodeId: " ssh:bastion\t"}},
	} {
		reply := peerRPC(t, d, tc.typ, tc.body)
		if reply.Type() != protocol.TypeError || !strings.Contains(reply.GetError().GetMessage(), errPeerSSHHostDenied.Error()) {
			t.Errorf("a peer's %s of %v: %s %v, want %q", tc.typ, tc.body, reply.Type(), reply.GetError(), errPeerSSHHostDenied)
		}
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
