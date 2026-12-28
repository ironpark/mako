package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// The plugin's two blocks: the map, and the inspector the window shows
// beside it (the map's aside).
const (
	agentMapBlock       = "plugin:agent-map/map"
	agentInspectorBlock = "plugin:agent-map/inspector"
)

// agentMapSelect picks a card of the map, as a click on it does.
func agentMapSelect(t *testing.T, r *rig, tree *protocol.UiNode, node string) {
	t.Helper()
	if _, err := r.event(agentMapBlock, findByKind(tree, "graph").GetId(), protocol.UiChange, node); err != nil {
		t.Fatalf("select %s: %v", node, err)
	}
}

// TestAgentMapTriageFollowsStatusEvents is the block's reason to be: an
// agent that stops to wait on the user moves to the queue of those that
// need them the moment it does, and what each agent was doing when is kept,
// so the timeline shows it later.
func TestAgentMapTriageFollowsStatusEvents(t *testing.T) {
	t.Parallel()
	started := timestamppb.New(time.Now().Add(-10 * time.Minute))
	worker := func(status string, approval *protocol.Approval) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: "s-work", Name: "Refactor", Agent: "claude", Project: "/work/app", State: protocol.StateRunning, Status: status, NodeId: "n", StartedAt: started, Approval: approval}
	}
	peer := &protocol.SessionInfo{Id: "s-peer", Name: "Reviewer", Agent: "codex", Project: "/work/app", State: protocol.StateRunning, Status: protocol.AgentIdle, NodeId: "n", StartedAt: started}
	sessions := &sessionList{list: []*protocol.SessionInfo{worker(protocol.AgentWorking, nil), peer}}
	r := startRig(t, Config{Limits: testLimits, Sessions: sessions.get})
	r.write("agent-map", loadAgentMapFiles(t))
	r.state("agent-map", protocol.PluginWaiting)
	r.grant("agent-map")

	w := watchViewForTest(t, t.Context(), r.m, agentMapBlock, "", "en", View{})
	wi := watchViewForTest(t, t.Context(), r.m, agentInspectorBlock, "", "en", View{})
	w.until("the map", func(n *protocol.UiNode) bool { return findByKind(n, "graph") != nil })
	wi.until("nothing needs the user", func(n *protocol.UiNode) bool {
		return findBySuffix(n, "ov-clear") != nil && findBySuffix(n, "ov-attention") == nil && hasText(findBySuffix(n, "ov-working"), "Refactor")
	})

	// The agent asks to run a command.
	sessions.mu.Lock()
	sessions.list = []*protocol.SessionInfo{worker(protocol.AgentWaiting, &protocol.Approval{Id: "ap", Tool: "Bash"}), peer}
	sessions.mu.Unlock()
	r.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: TopicSessionStatus, Session: sessions.get()[0], PreviousStatus: protocol.AgentWorking})
	wi.until("the agent is queued for the user", func(n *protocol.UiNode) bool {
		need := findBySuffix(n, "ov-attention")
		return need != nil && hasText(need, "Refactor") && hasText(need, "Approve Bash") && findBySuffix(n, "ov-working") == nil
	})

	// A message one agent sends another while the blocks are shown is an
	// edge of the map, and a line of the inspector.
	r.m.AgentMessage(1, "s-work", "s-peer", "please review the diff", false)
	tree := w.until("the message between the agents", func(n *protocol.UiNode) bool {
		return slices.ContainsFunc(findByKind(n, "graph").GetGraphEdges(), func(e *protocol.UiGraphEdge) bool {
			return e.GetKind() == "agentMessage" && e.GetFrom() == "sess:s-work" && e.GetTo() == "sess:s-peer" && e.GetLabel() == "message"
		})
	})
	wi.until("the message in the inspector", func(n *protocol.UiNode) bool {
		return hasText(findBySuffix(n, "ov-messages"), "please review the diff")
	})

	// The timeline has the agent's time as it went: what was before the
	// block saw it, then working, then waiting.
	if _, err := r.event(agentMapBlock, findBySuffix(tree, "view-tabs").GetId(), protocol.UiChange, "Timeline"); err != nil {
		t.Fatalf("switch to the timeline: %v", err)
	}
	timeline := w.until("the timeline", func(n *protocol.UiNode) bool { return findByKind(n, "timeline") != nil })
	var kinds []string
	for _, lane := range findByKind(timeline, "timeline").GetTimelineLanes() {
		if lane.GetId() != "sess:s-work" {
			continue
		}
		for _, sp := range lane.GetSpans() {
			if sp.GetEndMs() < sp.GetStartMs() {
				t.Fatalf("span %s ends before it starts: %v", sp.GetId(), sp)
			}
			kinds = append(kinds, sp.GetKind())
		}
	}
	if !slices.Equal(kinds, []string{"untracked", "working", "waiting"}) {
		t.Fatalf("the agent's spans are %v, want untracked, working, waiting", kinds)
	}

	// A span is the way to its agent: picked in one block, shown in the other.
	if _, err := r.event(agentMapBlock, findByKind(timeline, "timeline").GetId(), protocol.UiChange, "sess:s-work|2"); err != nil {
		t.Fatalf("select a span: %v", err)
	}
	wi.until("the agent's inspector", func(n *protocol.UiNode) bool {
		return findBySuffix(n, "insp-session") != nil && hasText(findBySuffix(n, "insp-attention"), "Approve Bash")
	})

	// The history is the plugin's, not the block's: it is kept where a
	// restart finds it.
	kept := readFile(t, filepath.Join(r.data, "agent-map", "storage.json"))
	if !strings.Contains(kept, "status-history-v1") || !strings.Contains(kept, "s-work") {
		t.Fatalf("the history is not kept: %s", kept)
	}
}

// TestAgentMapLateMountedBlockAdoptsSharedMessages verifies that when the
// inspector mounts and receives a session.message before the map block finishes
// mounting (the exact scheduling order possible on a 2-core CI runner), the map
// block adopts the shared message log on load and renders the message edge.
func TestAgentMapLateMountedBlockAdoptsSharedMessages(t *testing.T) {
	t.Parallel()
	started := timestamppb.New(time.Now().Add(-5 * time.Minute))
	sessions := []*protocol.SessionInfo{
		{Id: "s-a", Name: "Alpha", Agent: "claude", Project: "/work/app", State: protocol.StateRunning, Status: protocol.AgentWorking, NodeId: "n", StartedAt: started},
		{Id: "s-b", Name: "Beta", Agent: "codex", Project: "/work/app", State: protocol.StateRunning, Status: protocol.AgentIdle, NodeId: "n", StartedAt: started},
	}
	r := startRig(t, Config{Limits: testLimits, Sessions: func() []*protocol.SessionInfo { return sessions }})
	r.write("agent-map", loadAgentMapFiles(t))
	r.state("agent-map", protocol.PluginWaiting)
	r.grant("agent-map")

	// Mount only the inspector first and deliver an inter-agent message before
	// the map block has subscribed.
	wi := watchViewForTest(t, t.Context(), r.m, agentInspectorBlock, "", "en", View{})
	wi.until("the inspector is ready", func(n *protocol.UiNode) bool {
		return hasText(findBySuffix(n, "ov-working"), "Alpha")
	})
	r.m.AgentMessage(1, "s-a", "s-b", "handoff ready", false)
	wi.until("the message in the inspector", func(n *protocol.UiNode) bool {
		return hasText(findBySuffix(n, "ov-messages"), "handoff ready")
	})

	// Now mount the map block: it must immediately show the message edge.
	w := watchViewForTest(t, t.Context(), r.m, agentMapBlock, "", "en", View{})
	w.until("the late-mounted map shows the message edge", func(n *protocol.UiNode) bool {
		return slices.ContainsFunc(findByKind(n, "graph").GetGraphEdges(), func(e *protocol.UiGraphEdge) bool {
			return e.GetKind() == "agentMessage" && e.GetFrom() == "sess:s-a" && e.GetTo() == "sess:s-b" && e.GetLabel() == "message"
		})
	})
}

// TestAgentMapQuickMessage sends a line to an agent from its inspector, and
// to one that runs without permission prompts hands the line to the user
// instead: such a session takes a plugin's message only where the user
// allowed it.
func TestAgentMapQuickMessage(t *testing.T) {
	t.Parallel()
	agents := &inspectableFakeAgents{yolo: map[string]bool{"s-yolo": true}}
	sessions := []*protocol.SessionInfo{
		{Id: "s-safe", Name: "Careful", Agent: "claude", Project: "/work/app", State: protocol.StateRunning, Status: protocol.AgentIdle, NodeId: "n"},
		{Id: "s-yolo", Name: "Unattended", Agent: "codex", Project: "/work/app", State: protocol.StateRunning, Status: protocol.AgentIdle, NodeId: "n"},
	}
	r := startRig(t, Config{Limits: testLimits, Sessions: func() []*protocol.SessionInfo { return sessions }, Agents: agents})
	r.write("agent-map", loadAgentMapFiles(t))
	r.state("agent-map", protocol.PluginWaiting)
	r.grant("agent-map")

	w := watchViewForTest(t, t.Context(), r.m, agentMapBlock, "", "en", View{})
	wi := watchViewForTest(t, t.Context(), r.m, agentInspectorBlock, "", "en", View{})
	tree := w.until("the map", func(n *protocol.UiNode) bool { return findByKind(n, "graph") != nil })
	send := func(what, session, text string) *protocol.PluginDone {
		t.Helper()
		agentMapSelect(t, r, tree, "sess:"+session)
		insp := wi.until(what, func(n *protocol.UiNode) bool {
			return findBySuffix(n, "quick-msg") != nil && agentMapShows(findBySuffix(n, "insp-details"), session)
		})
		done, err := r.m.Event(t.Context(), &protocol.BlockEvent{
			Block: agentInspectorBlock, Node: findBySuffix(insp, "btn-quick-send").GetId(), Kind: protocol.UiTap,
			Values: map[string]string{findBySuffix(insp, "quick-msg").GetId(): text},
		})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return done
	}
	sent := func() []string {
		agents.mu.Lock()
		defer agents.mu.Unlock()
		return slices.Clone(agents.sent)
	}

	done := send("the careful agent's inspector", "s-safe", "run the tests")
	if got := sent(); !slices.Equal(got, []string{"agent-map>s-safe: run the tests"}) || done.GetToast() != "Message sent." || len(done.GetOpen()) != 0 {
		t.Fatalf("sent %v, toast %q, opened %v", got, done.GetToast(), done.GetOpen())
	}
	// The field is a new one after a send: what was typed is not sent twice.
	wi.until("an empty composer", func(n *protocol.UiNode) bool { return findBySuffix(n, "compose-1") != nil })

	done = send("the unattended agent's inspector", "s-yolo", "delete the branch")
	if got := sent(); len(got) != 1 {
		t.Fatalf("a session without permission prompts took a plugin's message: %v", got)
	}
	open := done.GetOpen()
	if len(open) != 2 || open[0].GetKind() != "session" || open[0].GetKey() != "s-yolo" || open[1].GetKind() != "draft_message" || open[1].GetText() != "delete the branch" {
		t.Fatalf("the line was not handed to the user in the session's composer: %v", open)
	}
}

// FuzzAgentMapRendersWhateverItIsGiven feeds the block what it does not
// control: the names a session carries, written by agents and repositories,
// and what an earlier version of the plugin, or a hand, left in its storage.
// Whatever they are, every view and every inspector is a tree the host
// takes, with nothing in it that reorders or hides text.
func FuzzAgentMapRendersWhateverItIsGiven(f *testing.F) {
	rlo, zwj, bom := string(rune(0x202e)), string(rune(0x200d)), string(rune(0xfeff))
	f.Add("Plugin Architect", "/work/oss/mako", "feat/graph-v2", "Bash", `[["s-1","working",1700000000000],["s-1","waiting",1700000060000]]`, `{"view":"table","facet":"all","layout":"radial","inspector":false,"windowHours":24}`, `{"sess:s-1":{"x":240,"y":120}}`)
	f.Add("", "", "", "", "", "", "")
	f.Add(rlo+"\x00"+bom, "/work/"+rlo+"\x1b[31m", zwj+"\x07", "\x00"+rlo, "not json", "[]", "null")
	f.Add(strings.Repeat("한", 400), "/"+strings.Repeat("프/", 300), strings.Repeat("🚀", 200), strings.Repeat("B", 5000), `[[1,2,3],["s-1"],["s-1","working","soon"],null,{"s":"s-1"}]`, `{"view":"nowhere","facet":7,"windowHours":-1,"inspector":"yes"}`, `{"sess:s-1":{"x":"NaN","y":null},"proj:x":[1,2]}`)
	f.Add("a/b#c", "relative/path", "refs/heads/"+strings.Repeat("x", 300), "mcp__server__tool", `[["s-1","working",9e99],["s-2","ended",-1]]`, `{"view":"timeline","windowHours":1}`, `{"sess:s-1":{"x":1e308,"y":-1e308}}`)
	f.Fuzz(func(t *testing.T, name, project, branch, tool, history, prefs, positions string) {
		for _, s := range []string{name, project, branch, tool, history, prefs, positions} {
			// A session's fields reach the plugin over protobuf, and its storage as JSON: both are UTF-8.
			if !utf8.ValidString(s) {
				t.Skip()
			}
		}
		base := t.TempDir()
		store, err := json.Marshal(map[string]string{"status-history-v1": history, "prefs-v1": prefs, "node-positions-v3": positions, "spawned-sessions-v1": history})
		if err != nil {
			t.Fatal(err)
		}
		data := filepath.Join(base, "plugin-data", "agent-map")
		if err := os.MkdirAll(data, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data, "storage.json"), store, 0o600); err != nil {
			t.Fatal(err)
		}
		sessions := []*protocol.SessionInfo{
			{Id: "s-1", Name: name, Agent: tool, Project: project, State: protocol.StateRunning, Status: protocol.AgentWaiting, NodeId: "n", Branch: branch, Profile: name, Approval: &protocol.Approval{Id: "ap", Tool: tool}},
			{Id: "s-2", Title: name, Agent: "claude", Project: project, State: protocol.StateRunning, Status: protocol.AgentWorking, NodeId: name, Branch: branch, ParentSessionId: "s-1"},
			{Id: "s-3", Name: branch, Agent: name, Project: tool, State: protocol.StateStopped, Status: protocol.AgentIdle, NodeId: "n", ParentSessionId: "s-3"},
		}
		nodes := []*protocol.Node{{Id: "n", Name: name, Os: tool, Arch: branch, Source: "self", Link: protocol.LinkUp, Trusted: true}}
		r := startRigIn(t, base, Config{
			Limits:   testLimits,
			NodeID:   "n",
			Sessions: func() []*protocol.SessionInfo { return sessions },
			Nodes:    func() []*protocol.Node { return nodes },
		})
		r.write("agent-map", loadAgentMapFiles(t))
		r.state("agent-map", protocol.PluginWaiting)
		r.grant("agent-map")

		w := watchViewForTest(t, t.Context(), r.m, agentMapBlock, "", "en", View{})
		wi := watchViewForTest(t, t.Context(), r.m, agentInspectorBlock, "", "en", View{})
		shown := func(tabs, label string) *protocol.UiNode {
			return w.until(label, func(n *protocol.UiNode) bool { return findBySuffix(n, tabs).GetValue() == label })
		}
		// Whatever the stored preferences were, the block opens on a view it has.
		tree := w.until("a view", func(n *protocol.UiNode) bool {
			return slices.Contains([]string{"Map", "Board", "Timeline", "Sessions"}, findBySuffix(n, "view-tabs").GetValue())
		})
		assertNoSpoofingInTree(t, tree)
		if _, err := r.event(agentMapBlock, findBySuffix(tree, "facet-tabs").GetId(), protocol.UiChange, "All"); err != nil {
			t.Fatalf("show every session: %v", err)
		}
		shown("facet-tabs", "All")
		for _, view := range []string{"Board", "Timeline", "Sessions", "Map"} {
			if _, err := r.event(agentMapBlock, findBySuffix(tree, "view-tabs").GetId(), protocol.UiChange, view); err != nil {
				t.Fatalf("switch to %s: %v", view, err)
			}
			tree = shown("view-tabs", view)
			assertNoSpoofingInTree(t, tree)
		}
		// Each session has its inspector, the one whose parent is itself too.
		for _, id := range []string{"s-1", "s-2", "s-3"} {
			agentMapSelect(t, r, tree, "sess:"+id)
			assertNoSpoofingInTree(t, wi.until("the inspector of "+id, func(n *protocol.UiNode) bool {
				return agentMapShows(findBySuffix(n, "insp-details"), id)
			}))
		}
	})
}

// TestAgentInspectorFollowsTheMap is the two blocks as one view: what is
// picked on the map is what the inspector shows, and what is picked in the
// inspector is what the map marks, though each block has a state of its
// own. With nothing picked the inspector is the queue, whole.
func TestAgentInspectorFollowsTheMap(t *testing.T) {
	t.Parallel()
	sessions := []*protocol.SessionInfo{
		{Id: "s-wait", Name: "Migration", Agent: "claude", Project: "/work/app", State: protocol.StateRunning, Status: protocol.AgentWaiting, NodeId: "n", Approval: &protocol.Approval{Id: "ap", Tool: "Bash"}},
	}
	for i := range 30 {
		sessions = append(sessions, &protocol.SessionInfo{
			Id: "s-idle-" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Name: "Idle " + string(rune('A'+i%26)) + string(rune('a'+i/26)),
			Agent: "codex", Project: "/work/p" + string(rune('a'+i%7)), State: protocol.StateRunning, Status: protocol.AgentIdle, NodeId: "n",
		})
	}
	r := startRig(t, Config{Limits: testLimits, Sessions: func() []*protocol.SessionInfo { return sessions }})
	r.write("agent-map", loadAgentMapFiles(t))
	r.state("agent-map", protocol.PluginWaiting)
	r.grant("agent-map")

	// The window is told which block stands beside the map.
	for _, p := range r.m.List() {
		if p.GetId() != "agent-map" {
			continue
		}
		for _, b := range p.GetBlocks() {
			if want := map[string]string{agentMapBlock: agentInspectorBlock, agentInspectorBlock: ""}[b.GetName()]; b.GetAside() != want {
				t.Fatalf("%s names the aside %q, want %q", b.GetName(), b.GetAside(), want)
			}
		}
	}

	w := watchViewForTest(t, t.Context(), r.m, agentMapBlock, "", "en", View{})
	wi := watchViewForTest(t, t.Context(), r.m, agentInspectorBlock, "", "en", View{})
	tree := w.until("the map", func(n *protocol.UiNode) bool { return findByKind(n, "graph") != nil })
	if findBySuffix(tree, "ov-attention") != nil || findBySuffix(tree, "insp-overview") != nil {
		t.Fatalf("the map draws an inspector of its own: %v", texts(tree))
	}
	queue := wi.until("the queue", func(n *protocol.UiNode) bool {
		return hasText(findBySuffix(n, "ov-attention"), "Migration") && findBySuffix(n, "ov-idle") != nil
	})
	if findByKind(queue, "graph") != nil || findBySuffix(queue, "view-tabs") != nil {
		t.Fatalf("the inspector draws more than the queue: %v", texts(queue))
	}
	// The queue is all the inspector shows: the thirtieth idle agent is on it.
	idle := findBySuffix(queue, "ov-idle")
	for _, s := range sessions[1:] {
		if !hasText(idle, s.GetName()) {
			t.Fatalf("%s is not on the queue: %v", s.GetName(), texts(idle))
		}
	}

	// A row of the queue picks its agent: the inspector shows it, and the
	// map marks its card.
	if _, err := r.event(agentInspectorBlock, findBySuffix(queue, "ov-need-s-wait").GetId(), protocol.UiTap, ""); err != nil {
		t.Fatal(err)
	}
	wi.until("the picked agent's inspector", func(n *protocol.UiNode) bool {
		return findBySuffix(n, "insp-session") != nil && agentMapShows(findBySuffix(n, "insp-details"), "s-wait")
	})
	tree = w.until("the picked agent's card", func(n *protocol.UiNode) bool { return findByKind(n, "graph").GetValue() == "sess:s-wait" })

	// A card of the map picks another, and a search in the map's toolbar
	// narrows the queue as it narrows the map.
	agentMapSelect(t, r, tree, "sess:s-idle-aa")
	insp := wi.until("the other agent's inspector", func(n *protocol.UiNode) bool {
		return agentMapShows(findBySuffix(n, "insp-details"), "s-idle-aa")
	})
	if _, err := r.event(agentInspectorBlock, findBySuffix(insp, "btn-insp-back").GetId(), protocol.UiTap, ""); err != nil {
		t.Fatal(err)
	}
	w.until("no card picked", func(n *protocol.UiNode) bool { return findByKind(n, "graph").GetValue() == "" })
	if _, err := r.event(agentMapBlock, findBySuffix(tree, "search-input").GetId(), protocol.UiChange, "Migration"); err != nil {
		t.Fatal(err)
	}
	wi.until("the queue, searched", func(n *protocol.UiNode) bool {
		return hasText(findBySuffix(n, "ov-attention"), "Migration") && findBySuffix(n, "ov-idle") == nil
	})
}
