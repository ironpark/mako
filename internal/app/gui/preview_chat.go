package gui

import (
	"encoding/json"
	"image"
	"image/color"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// chatPreview is a session's chat with a turn of an agent's work in it,
// for MAKO_PREVIEW_CHAT: edits of two files, a search, reads, a command
// whose output holds a table, subagents and agents spawned.
func chatPreview(m *model) ggui.Widget {
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "preview", Agent: "claude", Name: "GUI: page the model picker", Project: "/workspace/mako", State: protocol.StateRunning,
		Branch: "main", Repo: "/workspace/mako", GitStamp: "1",
		Tasks:  []*protocol.BackgroundTask{{Id: "bg1", Command: "go test ./internal/app/gui/...", Description: "Run the GUI tests", Running: true, Started: time.Now().Add(-2 * time.Minute).Unix()}},
		Status: protocol.AgentWorking, StatusAt: timestamppb.New(time.Now().Add(-10*time.Minute - 33*time.Second))},
		{Id: "peer-claude", Agent: "claude", Name: "review", Project: "/workspace/mako", State: protocol.StateRunning, Status: protocol.AgentWorking, ParentSessionId: "preview"},
		{Id: "peer-codex", Agent: "codex", Name: "e2e probe", Project: "/workspace/mako", State: protocol.StateRunning, Status: protocol.AgentWaiting, ParentSessionId: "preview",
			Approval: &protocol.Approval{Id: "q1", Tool: "AskUserQuestion", Questions: []*protocol.Question{{
				Question: "Pin the probe's test server to port 3000? If it is taken, I'll use a free port.",
				Options:  []*protocol.QuestionOption{{Label: "Pin 3000"}, {Label: "Use a free port"}},
			}}}},
	})
	for kid, u := range map[string]*protocol.Usage{"peer-claude": {Context: 212_000, Window: 1_000_000}, "peer-codex": {Context: 68_000, Window: 400_000}} {
		st := m.usageState(kid)
		st.loading = true // no daemon to read it from
		signal.Set(st.usage, u)
	}
	state := m.chatState("preview")
	state.loading = true // no daemon to read it from
	args := func(kv ...string) string {
		in := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			in[kv[i]] = kv[i+1]
		}
		b, _ := json.Marshal(in)
		return string(b)
	}
	command := `D="$HOME/Library/Application Support/mako/diag"; ls "$D" | grep footprint | sort | while read f; do p="$D/$f"; echo "$(echo $f | cut -c11-23) $(grep -m1 -o 'Footprint: [0-9.]* [KMG]B' "$p") gfx=$(grep -m1 'graphics' "$p" | awk '{print $1$2}')"; done; echo; ps -o lstart= -p 99872`
	output := strings.Join([]string{
		"20261212-2140 Footprint: 412.3 MB gfx=96.0M untagged=48.2M iosurf=71.5M pid=[99872]",
		"20261212-2155 Footprint: 538.9 MB gfx=221.4M untagged=50.1M iosurf=74.0M pid=[99872]",
		"20261212-2210 Footprint: 701.4 MB gfx=380.2M untagged=52.0M iosurf=75.2M pid=[99872]",
		"20261212-2225 Footprint: 948.7 MB gfx=560.9M untagged=55.4M iosurf=77.9M pid=[99872]",
		"20261212-2240 Footprint: 1.2 GB gfx=708.3M untagged=61.0M iosurf=80.3M pid=[99872]",
		"",
		"Sat Dec 12 21:38:02 2026",
	}, "\n")
	exit := int32(0)
	chat := &protocol.Chat{Supported: true, Conversation: "preview",
		Agents: []*protocol.SubAgent{
			{Id: "a1", CallId: "t1", Description: "NativeBridge", Running: true},
			{Id: "a2", CallId: "t2", Description: "NativeLaunch", Running: true},
			{Id: "a3", CallId: "t3", Description: "NativeRoutes"},
		},
		Messages: []*protocol.ChatMessage{
			{Role: "user", Id: "u1", Text: "The model picker pulls the whole catalog at once and the toolbar stalls. Add limit-based paging, and update the usage and protocol docs."},
			{Role: "assistant", Id: "a1", Text: "Docs first. I split the native path across three subagents, and had mako start claude to review the `limit` contract and codex to write the e2e probe."},
			{Role: "tool", Id: "p1", Tool: "TodoWrite", Kind: protocol.ToolTodo, Result: "ok", Text: `{"items":[` +
				`{"text":"Settle the OMP RPC event schema","status":"completed"},{"text":"Draft the native route table","status":"completed"},` +
				`{"text":"Bring OMP RPC's lifecycle in","status":"in_progress"},{"text":"Page the model picker","status":"pending"},` +
				`{"text":"Check the toolbar comes back in an e2e probe","status":"pending"}]}`},
			{Role: "tool", Id: "e1", Tool: "Edit", Kind: protocol.ToolEdit, Result: "ok", Text: args("path", "docs/usage.md",
				"old", "agent also opens it manually.\nFor `omp` with ACP enabled, type `/skill` in a new-session or Chat composer\nto search the skills available in that folder. Choosing a skill inserts\n`/skill:<name>` in the draft so you can add instructions before sending it.\nIn an open OMP session, `/btw` opens the side chat.\n",
				"new", "agent also opens it manually.\nFor `omp` sessions, type `/skill` in any composer to search the skills\navailable in that folder. Choosing one inserts `/skill:<name>` into the\ndraft, so you can add instructions before sending.\nIn an open OMP session, `/btw` opens the side chat.\n")},
			{Role: "tool", Id: "e2", Tool: "Edit", Kind: protocol.ToolEdit, Result: "ok", Text: args("path", "docs/protocol.md",
				"old", "### `get_model_picker`\nReturns every model in the catalog.\n",
				"new", "### `get_model_picker`\nReturns up to `limit` models matching `query`.\n`limit` must be a positive integer. When more models remain,\nthe reply carries `next_cursor`.\n")},
			{Role: "tool", Id: "g1", Tool: "Grep", Kind: protocol.ToolSearch, Text: args("pattern", "model.?picker", "path", "src/modes/rpc/rpc-mode.ts", "mode", "content"),
				Result: "102:import { DEFAULT_MODEL_PICKER_LIMIT, RpcModelPicker } from \"./rpc-model-picker\";\n2912:  case \"get_model_picker\": {\n2913:    const limit = command.limit ?? DEFAULT_MODEL_PICKER_LIMIT;\n2918:    return success(id, \"get_model_picker\", modelPicker.query(command.query ?? \"\", limit));"},
			{Role: "tool", Id: "g2", Tool: "Grep", Kind: protocol.ToolSearch, Text: args("pattern", "isOMPRPCSession", "path", "internal/app/gui", "mode", "content"),
				Result: "internal/app/gui/commands.go:214:\treturn s.GetAgent() == \"omp\" && (s.GetHeadless() || isOMPRPCSession(s))"},
			{Role: "tool", Id: "r1", Tool: "Read", Kind: protocol.ToolRead, Text: `{"path":"cmd/mako-gui/main.go","limit":55}`, Result: "package main\n\nfunc main() {}\n"},
			{Role: "tool", Id: "r2", Tool: "Read", Kind: protocol.ToolRead, Text: `{"path":"release/toolchain.env"}`, Result: "GO_VERSION=1.27.4\n"},
			{Role: "tool", Id: "r3", Tool: "Read", Kind: protocol.ToolRead, Text: `{"path":"docs/shots/picker.png"}`, Result: "[image]"},
			{Role: "tool", Id: "v1", Tool: "mcp__mako__browser_screenshot", Text: "{}", Result: "Screenshot of http://localhost:3000", Images: []string{"/workspace/mako/shot.png"}},
			{Role: "tool", Id: "b1", Tool: "Bash", Kind: protocol.ToolShell, Text: args("command", command, "description", "Compare the window's footprint snapshots"), Result: output, ExitCode: &exit},
			{Role: "tool", Id: "b2", Tool: "Bash", Kind: protocol.ToolShell, Text: args("command", "sed -n 2910,2917p src/modes/rpc/rpc-mode.ts", "description", "Read the picker's RPC case"), ExitCode: &exit,
				Result: "      break;\n    }\n    case \"get_model_picker\": {\n      const limit = command.limit ?? DEFAULT_MODEL_PICKER_LIMIT; // the page size the toolbar asks for, capped by the catalog's own\n      if (!(limit > 0)) {\n        return error(id, \"get_model_picker\", \"`limit` must be a positive integer.\");\n      }\n      return success(id, \"get_model_picker\", modelPicker.query(command.query ?? \"\", limit));"},
			{Role: "tool", Id: "t1", Tool: "Task", Kind: protocol.ToolTask, Text: args("description", "NativeBridge", "prompt", "Move OMP RPC events onto mako's"), Pending: true},
			{Role: "tool", Id: "t2", Tool: "Task", Kind: protocol.ToolTask, Text: args("description", "NativeLaunch", "prompt", "Find the native binary"), Pending: true},
			{Role: "tool", Id: "t3", Tool: "Task", Kind: protocol.ToolTask, Text: args("description", "NativeRoutes", "prompt", "Route daemon work"), Result: "done"},
			{Role: "tool", Id: "s1", Tool: "mcp__mako__spawn_agent", Kind: protocol.ToolSpawn, Text: args("agent", "claude", "name", "review", "prompt", "Review the limit contract"), Result: `{"id":"peer-claude","agent":"claude","name":"review"}`},
			{Role: "tool", Id: "s2", Tool: "mcp__mako__spawn_agent", Kind: protocol.ToolSpawn, Text: args("agent", "codex", "name", "e2e probe", "prompt", "Write the e2e probe"), Result: `{"id":"peer-codex","agent":"codex","name":"e2e probe"}`},
			{Role: "assistant", Id: "a2", Text: "Adding the integer check from claude's review and matching `next_cursor` to the docs. codex has the probe's skeleton and waits on the port."},
		}}
	// Each call a little after the last, taking what its sort takes.
	at := time.Date(2026, 12, 12, 21, 38, 0, 0, time.UTC).UnixMilli()
	took := map[string]int64{protocol.ToolEdit: 120, protocol.ToolSearch: 340, protocol.ToolRead: 60, protocol.ToolShell: 1800, protocol.ToolSpawn: 900}
	for _, msg := range chat.Messages {
		msg.At, at = at, at+400
		if msg.GetRole() == "tool" {
			msg.Detail = agent.Detail(msg.GetKind(), toolArgs(msg)) // as a driver says it
			if !msg.GetPending() {
				msg.Took = took[msg.GetKind()]
				at += msg.Took
			}
		}
	}
	// The screenshots read and taken, as their node would give it: a wash of colour.
	shot := image.NewRGBA(image.Rect(0, 0, 480, 300))
	for y := range 300 {
		for x := range 480 {
			shot.Set(x, y, color.RGBA{uint8(40 + x/4), uint8(60 + y/3), 160, 255})
		}
	}
	for _, p := range []string{"docs/shots/picker.png", "shot.png"} {
		m.cachedImage("\x00/workspace/mako/"+p, func(done func(decodedImage, error)) {
			done(decodedImage{Img: shot}, nil)
		})
	}
	chat.Usage = &protocol.Usage{Input: 118_200_000, Output: 185_000, Context: 290_000, Window: 500_000,
		Limits: []*protocol.RateLimit{{Minutes: protocol.Week, Used: 8, Resets: time.Now().Add(4*24*time.Hour + 17*time.Hour).Unix()}}}
	signal.Set(state.live, []*protocol.LiveBlock{{Index: 0, Kind: "thinking", Text: "Adding the limit integer check"}})
	signal.Set(state.result, chatResult{Loaded: true, Chat: chat})
	peerThreadPreview(m, args)
	signal.Set(m.layout.Selected, "preview")
	s, _ := m.session("preview")
	m.treeLines = &treeLines{counts: ggui.State(map[string]treeCount{"preview": {stamp: s.GetNodeId() + "\x00" + s.GetProject() + "\x00" + s.GetGitStamp(), added: 17, removed: 10}})}
	return widget.Column(workspaceHeader(m), widget.Expanded(chatView(m, "preview", 1))).Stretch()
}

// peerThreadPreview gives the agent codex, which the preview's session
// spawned, a conversation of its own and a message left for it, for the
// thread the preview opens.
func peerThreadPreview(m *model, args func(...string) string) {
	at := func(ago time.Duration) int64 { return time.Now().Add(-ago).UnixMilli() }
	// A node new enough to write to the agent from its thread.
	signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Revision: protocol.Revision}})
	peer := m.chatState("peer-codex")
	peer.loading = true // no daemon to read it from
	signal.Set(peer.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "peer", Messages: []*protocol.ChatMessage{
		{Role: "user", Id: "p1", At: at(4 * time.Minute), Text: "[Mako message 3 from session preview (GUI: page the model picker). Answer with send_message to preview if it asks for one.]\nWrite an e2e probe that checks the toolbar comes back. Scroll the model picker to page 2 and check `next_cursor`."},
		{Role: "tool", Id: "p2", Tool: "apply_patch", Kind: protocol.ToolEdit, Text: args("path", "probe/toolbar_restore.e2e.ts"), Result: "Success. Updated the following files:\nA probe/toolbar_restore.e2e.ts"},
		{Role: "tool", Id: "p3", Tool: "shell", Kind: protocol.ToolShell, Text: args("command", "pnpm e2e --list"), Result: "1 probe found"},
		{Role: "assistant", Id: "p4", At: at(time.Minute), Text: "The probe's skeleton is in place. It only needs to know how to start the server."},
	}}})
	signal.Set(m.chatState("preview").thread.messages, []*protocol.AgentMessage{
		{Id: 9, FromSessionId: "user", ToSessionId: "peer-codex", Text: "Read the port from the env first.", State: "pending"},
	})
	sonarPreview(m)
}

// sonarPreview is what the preview's team runs, as its node would say.
func sonarPreview(m *model) {
	ago := func(d time.Duration) int64 { return time.Now().Add(-d).Unix() }
	const mb = 1 << 20
	signal.Set(m.chatState("preview").sonar.procs, map[string][]*protocol.SessionProcess{
		"preview": {
			{Pid: 48211, Ppid: 48190, Name: "claude", Command: "/opt/homebrew/bin/claude --resume", Cpu: 4.2, Rss: 412 * mb, StartedAt: ago(42 * time.Minute), Leader: true},
			{Pid: 48302, Ppid: 48211, Name: "zsh", Command: "/bin/zsh -c go test ./internal/app/gui/...", Cpu: 0.1, Rss: 6 * mb, StartedAt: ago(2 * time.Minute)},
			{Pid: 48303, Ppid: 48302, Name: "go", Command: "/usr/local/go/bin/go test ./internal/app/gui/...", Cpu: 12.4, Rss: 220 * mb, StartedAt: ago(2 * time.Minute)},
			{Pid: 48340, Ppid: 48303, Name: "gui.test", Command: "/var/folders/T/go-build/b001/gui.test -test.paniconexit0", Cpu: 96.8, Rss: 1340 * mb, StartedAt: ago(90 * time.Second)},
			{Pid: 47120, Ppid: 1, Name: "node", Command: "/usr/local/bin/node node_modules/.bin/vite --port 5173", Cpu: 0.6, Rss: 180 * mb, StartedAt: ago(38 * time.Minute)},
		},
		"peer-claude": {
			{Pid: 48410, Ppid: 48190, Name: "claude", Command: "/opt/homebrew/bin/claude", Cpu: 2.1, Rss: 380 * mb, StartedAt: ago(12 * time.Minute), Leader: true},
			{Pid: 48455, Ppid: 48410, Name: "rg", Command: "/opt/homebrew/bin/rg -n limit src/modes/rpc", Cpu: 31.0, Rss: 18 * mb, StartedAt: ago(3 * time.Second)},
		},
		"peer-codex": {
			{Pid: 48500, Ppid: 48190, Name: "codex", Command: "/opt/homebrew/bin/codex", Cpu: 0.3, Rss: 96 * mb, StartedAt: ago(9 * time.Minute), Leader: true},
			{Pid: 48520, Ppid: 48500, Name: "pnpm", Command: "/usr/local/bin/pnpm e2e --list", Cpu: 0, Rss: 64 * mb, StartedAt: ago(4 * time.Minute)},
		},
	})
}
