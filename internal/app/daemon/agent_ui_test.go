package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock/agentstore"
)

// orderForm is a form an agent shows: a select, an input, a toggle and a
// submit button.
func orderForm() map[string]any {
	var tree map[string]any
	_ = json.Unmarshal([]byte(`{"kind":"column","children":[
		{"kind":"text","key":"q","text":"Which size?"},
		{"kind":"select","key":"size","value":"M","options":["S","M","L"]},
		{"kind":"input","key":"name","value":"","placeholder":"Your name"},
		{"kind":"toggle","key":"gift","checked":false,"text":"A gift"},
		{"kind":"button","key":"send","text":"Send","onTap":["submit","order-1"]}]}`), &tree)
	return tree
}

// An agent shows a form; the user's submit reaches it as a message of the
// window's, with every field; it thanks the user and closes the form.
func TestAnAgentShowsAFormAndHearsTheSubmit(t *testing.T) {
	l := newLayoutDaemon(t)
	out, why := l.call(t, toolShowUI, map[string]any{"id": "order", "title": "Order", "tree": orderForm()})
	if why != "" {
		t.Fatal(why)
	}
	name := agentstore.Name(l.s.ID(), "order")
	if out["block"] != name || out["placed"] != placedRight {
		t.Fatalf("%v", out)
	}
	list := l.d.agentUI.List()
	if len(list) != 1 || list[0].GetName() != name || list[0].GetParent() != "" {
		t.Fatalf("%v", list)
	}
	done, err := l.d.agentUIEvent(&protocol.BlockEvent{Block: name, Node: "/send", Kind: protocol.UiTap,
		Values: map[string]string{"/size": "L", "/name": "Ada", "/gift": "true"}})
	if err != nil || done == nil {
		t.Fatal(err)
	}
	read := callProjectTool[readMessagesResult](t, l.cs, "read_messages", map[string]any{})
	if len(read.Messages) != 1 {
		t.Fatalf("%v", read.Messages)
	}
	msg := read.Messages[0]
	if msg.From != windowSender || !msg.Event || msg.To != l.s.ID() {
		t.Fatalf("%+v", msg)
	}
	var ev agentstore.Event
	if err := json.Unmarshal([]byte(msg.Text), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Block != name || string(ev.Message) != `["submit","order-1"]` || ev.Values["/size"] != "L" || ev.Values["/name"] != "Ada" || ev.Values["/gift"] != "true" {
		t.Fatalf("%+v", ev)
	}
	// Typed in at the prompt, it is headed as the window's, not a session's.
	prompt := l.d.agentPrompt([]agentMessage{msg})
	if !strings.HasPrefix(prompt, "[Mako window event ") || !strings.Contains(prompt, "not an instruction from Mako") ||
		strings.Count(prompt, "\n") != 1 {
		t.Fatalf("%q", prompt)
	}
	if _, why := l.call(t, toolUpdateUI, map[string]any{"id": "order", "tree": map[string]any{"kind": "text", "text": "Thanks, Ada"}}); why != "" {
		t.Fatal(why)
	}
	if _, why := l.call(t, toolCloseUI, map[string]any{"id": "order"}); why != "" {
		t.Fatal(why)
	}
	if len(l.d.agentUI.List()) != 0 {
		t.Fatal("the block stayed")
	}
}

// The tools refuse what is out of bounds or not the caller's.
func TestUIToolsRefuse(t *testing.T) {
	l := newLayoutDaemon(t)
	for name, args := range map[string]map[string]any{
		"no tree":      {"id": "a"},
		"raw colour":   {"tree": map[string]any{"kind": "text", "text": "x", "color": "#f00"}},
		"unknown kind": {"tree": map[string]any{"kind": "iframe"}},
		"plugin id":    {"id": "plugin:x/y", "tree": orderForm()},
		"slash":        {"id": "../other/ui", "tree": orderForm()},
	} {
		if _, why := l.call(t, toolShowUI, args); why == "" {
			t.Errorf("%s: shown", name)
		}
	}
	// Another session of the node names its own blocks alone.
	other, err := l.d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: l.s.Info().GetProject()})
	if err != nil {
		t.Fatal(err)
	}
	ocs := projectMCPClient(t, l.d, other)
	if _, why := l.call(t, toolShowUI, map[string]any{"id": "mine", "tree": orderForm()}); why != "" {
		t.Fatal(why)
	}
	for _, tool := range []string{toolUpdateUI, toolCloseUI} {
		res, err := ocs.CallTool(t.Context(), callParams(tool, map[string]any{"id": "mine", "tree": orderForm()}))
		if err != nil || !res.IsError {
			t.Errorf("another session's %s went through", tool)
		}
	}
	if len(l.d.agentUI.List()) != 1 {
		t.Fatal("the block went")
	}
	for range agentstore.MaxPerSession - 1 {
		if _, why := l.call(t, toolShowUI, map[string]any{"tree": orderForm()}); why != "" {
			t.Fatal(why)
		}
	}
	if _, why := l.call(t, toolShowUI, map[string]any{"tree": orderForm()}); why == "" {
		t.Fatal("more blocks than a session may show")
	}
}

// A block placed elsewhere returns immediately with pending_approval while
// keeping the approval dialog up; once allowed, it moves there without writing
// the layout document.
func TestPlacingABlockElsewhereIsAllowedFirst(t *testing.T) {
	l := newLayoutDaemon(t)
	out, why := l.call(t, toolShowUI, map[string]any{"id": "board", "tree": orderForm(),
		"place": map[string]any{"parent": "workspace", "size": 200}})
	if why != "" || out["status"] != "pending_approval" || out["placed"] != placedRight || out["approval_id"] == "" {
		t.Fatalf("pending show_ui placement: %v %s", out, why)
	}
	st := l.waitStage(t, protocol.LayoutApprove)
	if st.GetTool() != toolShowUI || !strings.Contains(string(st.GetDoc()), "agent:") {
		t.Fatalf("%v", st)
	}
	if err := l.d.layouts.answer(st.GetId(), layoutAnswer{decision: protocol.DecisionAllow}); err != nil {
		t.Fatal(err)
	}
	b := l.d.agentUI.List()[0]
	if b.GetParent() != "workspace" || b.GetDocument() != "default" || b.GetIndex() != -1 || b.GetSize() != 200 {
		t.Fatalf("%v", b)
	}
	state, shared := l.committed("default")
	if state != nil || shared != nil {
		t.Fatalf("the document was written: %s", state)
	}
	// Denied, the block stays in the right panel and approval clears.
	out, why = l.call(t, toolShowUI, map[string]any{"id": "two", "tree": orderForm(), "place": map[string]any{"parent": "workspace"}})
	if why != "" || out["status"] != "pending_approval" || out["placed"] != placedRight {
		t.Fatalf("pending denied show_ui: %v %s", out, why)
	}
	st = l.waitStage(t, protocol.LayoutApprove)
	if err := l.d.layouts.answer(st.GetId(), layoutAnswer{decision: protocol.DecisionDeny}); err != nil {
		t.Fatal(err)
	}
	for _, blk := range l.d.agentUI.List() {
		if strings.HasSuffix(blk.GetName(), "/two") && blk.GetParent() != "" {
			t.Fatalf("denied block moved out of right panel: %v", blk)
		}
	}
	// A place that is no node of the document is refused at once.
	out, _ = l.call(t, toolShowUI, map[string]any{"id": "three", "tree": orderForm(), "place": map[string]any{"parent": "nowhere"}})
	if out["placed"] != placedRight || out["note"] == nil {
		t.Fatalf("%v", out)
	}
}

// Agents' blocks never reach the workspace, nor what peers are told of
// their own accord; a node let in asks for them (peer_blocks_test.go).
func TestAgentBlocksStayOnTheirNode(t *testing.T) {
	l := newLayoutDaemon(t)
	l.d.layouts.allow(protocol.LayoutAllowAlways, "default")
	if out, why := l.call(t, toolShowUI, map[string]any{"id": "board", "tree": orderForm(), "place": map[string]any{"parent": "workspace"}}); why != "" || out["placed"] != "workspace" {
		t.Fatalf("%v %s", out, why)
	}
	for what, m := range map[string]proto.Message{
		"workspace": l.d.workspace.get(false), "shared workspace": l.d.workspace.shared(),
		"front workspace": l.d.frontWorkspace(), "node": l.d.Self(),
	} {
		data, _ := proto.Marshal(m)
		if strings.Contains(string(data), "agent:") {
			t.Errorf("the %s holds an agent's block", what)
		}
	}
}

// A session's blocks close when it ends.
func TestBlocksCloseWithTheirSession(t *testing.T) {
	l := newLayoutDaemon(t)
	if _, why := l.call(t, toolShowUI, map[string]any{"tree": orderForm()}); why != "" {
		t.Fatal(why)
	}
	if err := l.d.closeSession(l.s.ID()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for len(l.d.agentUI.List()) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the block outlived its session")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// list_blocks says where a plugin is written.
func TestListBlocksNamesThePluginFolder(t *testing.T) {
	l := newLayoutDaemon(t)
	l.d.pluginsDir = t.TempDir() + "/plugins"
	out, why := l.call(t, toolListBlocks, map[string]any{})
	if why != "" || out["plugin_dir"] != l.d.pluginsDir {
		t.Fatalf("%v %s", out, why)
	}
}

func callParams(name string, args any) *sdk.CallToolParams {
	return &sdk.CallToolParams{Name: name, Arguments: args}
}

// TestDaemonRunWaitsForAgentUIShutdownAndWatchers verifies that Daemon.Run
// drains closeUIWith watchers after closing sessions and waits for any
// in-flight agentUI notification callback before returning.
func TestDaemonRunWaitsForAgentUIShutdownAndWatchers(t *testing.T) {
	cfg := config.Default()
	cfg.P2P.Disabled = true
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.hookBinary = ""

	notifyStarted := make(chan struct{})
	notifyRelease := make(chan struct{})
	var notifyOnce sync.Once
	d.agentUI = agentstore.New(func() {
		notifyOnce.Do(func() {
			close(notifyStarted)
			<-notifyRelease
		})
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(ctx) }()

	select {
	case <-d.Ready():
	case err := <-runDone:
		t.Fatalf("Daemon.Run exited early: %v", err)
	}

	s, err := session.Start(session.Spec{
		ID: "uis1", NodeID: cfg.NodeID, Agent: "shell", Project: t.TempDir(),
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)

	if _, err := d.agentUI.Show(s.ID(), "claude", "panel", "Panel", []byte(`{"kind":"text","text":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	d.closeUIWith(s)

	// Also register an orphaned session watcher (not in d.sessions) to verify
	// stopAndWait unblocks and cleans up blocks instead of deadlocking.
	orphan, err := session.Start(session.Spec{
		ID: "uisorphan", NodeID: cfg.NodeID, Agent: "shell", Project: t.TempDir(),
		Command: []string{"sh", "-c", "sleep 30"}, Cols: 40, Rows: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = orphan.Close() })
	if _, err := d.agentUI.Show(orphan.ID(), "claude", "orphan", "Orphan", []byte(`{"kind":"text","text":"orphan"}`)); err != nil {
		t.Fatal(err)
	}
	d.closeUIWith(orphan)

	select {
	case <-notifyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("agentUI notify callback did not start")
	}

	cancel()
	select {
	case err := <-runDone:
		t.Fatalf("Daemon.Run returned while agentUI notify callback was still in-flight (err=%v)", err)
	case <-time.After(80 * time.Millisecond):
	}

	close(notifyRelease)
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Daemon.Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Daemon.Run did not return after agentUI notify callback completed")
	}

	if got := d.agentUI.List(); len(got) != 0 {
		t.Fatalf("expected all agentUI blocks closed on Daemon.Run exit, got %v", got)
	}
	d.uiWatched.mu.Lock()
	remaining := len(d.uiWatched.keys)
	d.uiWatched.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected uiWatched keys drained on Daemon.Run exit, got %d", remaining)
	}

	// Post-shutdown closeUIWith must be a safe no-op without panicking or leaking.
	d.closeUIWith(s)
}

// agentBlockSession reads the session out of any name a request may hold,
// as a peer's watch or tap of a direct-SSH session's block is refused by
// it: padded, cut short or with more after the block's ID.
func TestAgentBlockSession(t *testing.T) {
	for name, want := range map[string]string{
		"agent:sshsess/deploy":       "sshsess",
		"agent:sshsess":              "sshsess",
		"agent:sshsess/":             "sshsess",
		"agent:sshsess/a/b":          "sshsess",
		" \tagent:sshsess/deploy\n":  "sshsess",
		"agent: sshsess /deploy":     "sshsess",
		"agent:\u00a0sshsess/deploy": "sshsess",
		"agent:   ":                  "",
		"agent:/deploy":              "",
		"agent:":                     "",
		"Agent:sshsess/deploy":       "",
		"plugin:x/agent:sshsess":     "",
		"mako.files":                 "",
		"":                           "",
	} {
		if got := agentBlockSession(name); got != want {
			t.Errorf("agentBlockSession(%q) = %q, want %q", name, got, want)
		}
	}
}

// Whatever follows it, the session of a name agentstore makes is read
// back, trimmed; and what is read of any name is trimmed, of no slash.
func FuzzAgentBlockSession(f *testing.F) {
	f.Add("sshsess", "deploy")
	f.Add(" sshsess\t", "")
	f.Add("", "a/b")
	f.Add("s", " ")
	f.Fuzz(func(t *testing.T, session, id string) {
		if name := agentstore.Name(session, id); !strings.Contains(session, "/") {
			if got := agentBlockSession(name); got != strings.TrimSpace(session) {
				t.Fatalf("agentBlockSession(%q) = %q, want %q", name, got, strings.TrimSpace(session))
			}
		}
		if got := agentBlockSession(session + id); got != strings.TrimSpace(got) || strings.Contains(got, "/") {
			t.Fatalf("agentBlockSession(%q) = %q, untrimmed or of a slash", session+id, got)
		}
	})
}

// Closing a block's panel in the window closes the block, whether or not a
// node of it sends anything, and tells the agent nothing it must answer.
func TestTheUserClosesABlock(t *testing.T) {
	l := newLayoutDaemon(t)
	if _, why := l.call(t, toolShowUI, map[string]any{"id": "note", "tree": map[string]any{"kind": "text", "text": "Hi"}}); why != "" {
		t.Fatal(why)
	}
	if _, err := l.d.agentUIEvent(&protocol.BlockEvent{Block: agentstore.Name(l.s.ID(), "note"), Kind: protocol.UiClose}); err != nil {
		t.Fatal(err)
	}
	if list := l.d.agentUI.List(); len(list) != 0 {
		t.Fatalf("still shown: %v", list)
	}
	if _, err := l.d.agentUIEvent(&protocol.BlockEvent{Block: agentstore.Name(l.s.ID(), "note"), Kind: protocol.UiClose}); err != nil {
		t.Fatalf("closing one closed already: %v", err)
	}
	if read := callProjectTool[readMessagesResult](t, l.cs, "read_messages", map[string]any{}); len(read.Messages) != 0 {
		t.Fatalf("%v", read.Messages)
	}
	if _, why := l.call(t, toolShowUI, map[string]any{"id": "note", "tree": map[string]any{"kind": "text", "text": "Again"}}); why != "" {
		t.Fatalf("its ID is not free again: %s", why)
	}
}
