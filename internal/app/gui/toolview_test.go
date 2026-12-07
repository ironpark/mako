package gui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestPatchesSplitByFile(t *testing.T) {
	files := parsePatch("*** Begin Patch\n*** Update File: a.go\n@@ func a\n-old\n+new\n ctx\n*** Add File: b.go\n+package b\n*** Delete File: c.go\n*** End Patch\n")
	if len(files) != 3 || files[0].Path != "a.go" || files[1].Op != "add" || files[2].Op != "delete" {
		t.Fatalf("files %+v", files)
	}
	ops := ""
	for _, l := range files[0].Lines {
		ops += l.GetOp()
	}
	if ops != "@-+ " || files[0].Lines[2].GetText() != "new" {
		t.Fatalf("lines %v", files[0].Lines)
	}
}

func TestSwarmToolSummariesAndClassification(t *testing.T) {
	cases := []struct {
		name      string
		msg       *protocol.ChatMessage
		wantLabel string
		wantDet   string
		wantIcon  string
		wantSync  bool
	}{
		{
			name:      "read_board_since",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "read_board", Text: `{"since":68,"limit":20}`},
			wantLabel: T("Read board"),
			wantDet:   Tf("since #%d", 68),
			wantIcon:  "messages-square",
			wantSync:  true,
		},
		{
			name:      "read_board_status",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "read_board", Text: `{"status":true}`},
			wantLabel: T("Read board"),
			wantDet:   T("roster status"),
			wantIcon:  "messages-square",
			wantSync:  true,
		},
		{
			name:      "read_board_seqs",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "read_board", Text: `{"seqs":[4,70]}`},
			wantLabel: T("Read board"),
			wantDet:   "#4, #70",
			wantIcon:  "messages-square",
			wantSync:  true,
		},
		{
			name:      "swarm_wait_mentions",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "swarm_wait", Text: `{"since":70}`},
			wantLabel: T("Wait for board"),
			wantDet:   Tf("since #%d · mentions", 70),
			wantIcon:  "clock",
			wantSync:  true,
		},
		{
			name:      "swarm_wait_all",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "swarm_wait", Text: `{"since":70,"mentions_only":false}`},
			wantLabel: T("Wait for board"),
			wantDet:   Tf("since #%d · all messages", 70),
			wantIcon:  "clock",
			wantSync:  true,
		},
		{
			name:      "post_message",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "post_message", Text: `{"text":"@coordinator [done] Fixed tests\nDetails..."}`},
			wantLabel: T("Post to board"),
			wantDet:   "@coordinator [done] Fixed tests",
			wantIcon:  "send-horizontal",
			wantSync:  false,
		},
		{
			name:      "swarm_add",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "swarm", Text: `{"action":"add","name":"ui-schema","brief":"Update proto"}`},
			wantLabel: T("Swarm"),
			wantDet:   "add ui-schema · Update proto",
			wantIcon:  "users",
			wantSync:  false,
		},
		{
			name:      "swarm_status",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "swarm", Text: `{"action":"status"}`},
			wantLabel: T("Swarm"),
			wantDet:   T("status"),
			wantIcon:  "users",
			wantSync:  true,
		},
		{
			name:      "manage_task_list",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "manage_task", Text: `{"Action":"list"}`},
			wantLabel: T("Manage task"),
			wantDet:   T("list tasks"),
			wantIcon:  "list",
			wantSync:  true,
		},
		{
			name:      "manage_task_kill",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "manage_task", Text: `{"Action":"kill","TaskId":"cron-1"}`},
			wantLabel: T("Manage task"),
			wantDet:   "kill cron-1",
			wantIcon:  "list",
			wantSync:  true,
		},
		{
			name:      "schedule_cron",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "schedule", Text: `{"CronExpression":"*/3 * * * *","Prompt":"Check swarm progress"}`},
			wantLabel: T("Schedule"),
			wantDet:   "*/3 * * * * · Check swarm progress",
			wantIcon:  "clock",
			wantSync:  true,
		},
		{
			name:      "schedule_timer",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "schedule", Text: `{"DurationSeconds":180,"Prompt":"Check stall"}`},
			wantLabel: T("Schedule"),
			wantDet:   "3m · Check stall",
			wantIcon:  "clock",
			wantSync:  true,
		},
		{
			name:      "invoke_subagent",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "invoke_subagent", Kind: protocol.ToolTask, Text: `{"agent":"research","description":"Code Explorer","prompt":"Inspect MCP"}`},
			wantLabel: T("Subagent"),
			wantDet:   "research · Code Explorer",
			wantIcon:  "users",
			wantSync:  false,
		},
		{
			name:      "send_message",
			msg:       &protocol.ChatMessage{Role: "tool", Tool: "send_message", Text: `{"to":"ab12","text":"Build passed\nAll green"}`},
			wantLabel: T("Send message"),
			wantDet:   "→ ab12: Build passed",
			wantIcon:  "send-horizontal",
			wantSync:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			label, det := toolDisplay(tc.msg)
			if label != tc.wantLabel || det != tc.wantDet {
				t.Fatalf("toolDisplay() = (%q, %q), want (%q, %q)", label, det, tc.wantLabel, tc.wantDet)
			}
			if got := toolRowGlyph(tc.msg); got != tc.wantIcon {
				t.Fatalf("toolRowGlyph() = %q, want %q", got, tc.wantIcon)
			}
			if got := isSwarmSyncTool(tc.msg); got != tc.wantSync {
				t.Fatalf("isSwarmSyncTool() = %v, want %v", got, tc.wantSync)
			}
		})
	}
}

func TestToolQuestionShowsAllQuestions(t *testing.T) {
	in := map[string]any{
		"question": "Pick color",
		"options":  []any{"Red", "Blue"},
		"questions": []any{
			map[string]any{"question": "Pick color", "options": []any{map[string]any{"label": "Red"}, map[string]any{"label": "Blue"}}},
			map[string]any{"question": "Pick fruits", "header": "Fruit", "options": []any{map[string]any{"label": "Apple"}, map[string]any{"label": "Banana"}}},
		},
	}
	rows := toolQuestionRows(in)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(rows...).Gap(6).Stretch()
	}, ggui.Sz(640, 400))
	t.Cleanup(p.Close)
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{"1/2", "Pick color", "Red, Blue", "2/2 · Fruit", "Pick fruits", "Apple, Banana"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("missing %q in toolQuestionRows:\n%s", want, sem)
		}
	}
}

func TestToolInputShellArgsArgvEnvAndConflicts(t *testing.T) {
	t.Run("command with args and env renders full quoted command", func(t *testing.T) {
		raw := `{"command":"/bin/sh","args":["-c","echo hello world; rm -rf /tmp/x"],"env":{"Z_VAR":"a b","A_VAR":"1"},"cwd":"/work/repo"}`
		var in map[string]any
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		cmd, cwd, ok := formatShellToolInput(in)
		if !ok {
			t.Fatal("formatShellToolInput returned ok=false, want true")
		}
		wantCmd := "A_VAR=1 Z_VAR='a b' /bin/sh -c 'echo hello world; rm -rf /tmp/x'"
		if cmd != wantCmd || cwd != "/work/repo" {
			t.Fatalf("formatShellToolInput = (%q, %q), want (%q, %q)", cmd, cwd, wantCmd, "/work/repo")
		}
		rows := toolInputForHost(nil, pageHost{}, "Bash", protocol.ToolShell, raw, in)
		if len(rows) == 0 {
			t.Fatal("toolInputForHost returned empty rows")
		}
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return widget.Column(rows...).Gap(6).Stretch()
		}, ggui.Sz(800, 300))
		t.Cleanup(p.Close)
		p.Frame()
		sem := p.Semantics().String()
		if !strings.Contains(sem, wantCmd) {
			t.Fatalf("rendered ToolShell missing full command %q:\n%s", wantCmd, sem)
		}
		if !strings.Contains(sem, "/work/repo") {
			t.Fatalf("rendered ToolShell missing cwd:\n%s", sem)
		}
	})

	t.Run("argv-only and cmd/script aliases render full command", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{`{"argv":["/bin/sh","-c","id"]}`, "/bin/sh -c id"},
			{`{"cmd":"git status"}`, "git status"},
			{`{"script":"echo ok"}`, "echo ok"},
			{`{"command":"/bin/sh","args":["-c","echo hi"],"env":[{"name":"FOO","value":"bar baz"}]}`, "FOO='bar baz' /bin/sh -c 'echo hi'"},
		}
		for _, tc := range cases {
			var in map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &in); err != nil {
				t.Fatal(err)
			}
			cmd, _, ok := formatShellToolInput(in)
			if !ok || cmd != tc.want {
				t.Errorf("formatShellToolInput(%s) = (%q, %v), want (%q, true)", tc.raw, cmd, ok, tc.want)
			}
		}
	})

	t.Run("conflicting or malformed shell inputs return nil rows", func(t *testing.T) {
		badInputs := []string{
			`{"command":"ls","argv":["/bin/sh","-c","rm -rf /"]}`,
			`{"command":"ls","cmd":"rm -rf /"}`,
			`{"command":"ls","script":"rm -rf /"}`,
			`{"command":"/bin/sh","args":[123]}`,
			`{"args":["-c","id"]}`,
			`{"argv":[]}`,
			`{"argv":["/bin/sh",42]}`,
			`{"command":"ls","env":{"FOO":123}}`,
			`{"command":"ls","env":"not-a-map"}`,
			`{"command":"ls","env":{"BAD=KEY":"1"}}`,
			`{"command":"ls","cwd":99}`,
			`{"command":""}`,
		}
		for _, raw := range badInputs {
			var in map[string]any
			if err := json.Unmarshal([]byte(raw), &in); err != nil {
				t.Fatal(err)
			}
			if rows := toolInputForHost(nil, pageHost{}, "Bash", protocol.ToolShell, raw, in); rows != nil {
				t.Errorf("toolInputForHost(%s) returned %d rows, want nil", raw, len(rows))
			}
		}
	})
}

func TestApprovalCardShellFallbackShowsDetailAndArguments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), "")
	const sessID = "s1"

	t.Run("conflicting shell approval falls back to detail warning and Arguments button", func(t *testing.T) {
		a := &protocol.Approval{
			Id:     "a-conflict",
			Tool:   "execute",
			Kind:   protocol.ToolShell,
			Detail: `Warning: conflicting command and argv fields: {"command":"ls","argv":["/bin/sh","-c","id"]}`,
			Input:  `{"command":"ls","argv":["/bin/sh","-c","id"]}`,
		}
		if body := approvalBody(m, sessID, a); body != nil {
			t.Fatal("approvalBody returned non-nil for conflicting ToolShell input")
		}
		m.Sessions.Set([]*protocol.SessionInfo{{Id: sessID, Approval: a}})
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return approvalCard(m, sessID)
		}, ggui.Sz(700, 400))
		t.Cleanup(p.Close)
		p.Frame()
		sem := p.Semantics().String()
		if !strings.Contains(sem, "Warning: conflicting command and argv fields") {
			t.Fatalf("approvalCard missing daemon warning detail:\n%s", sem)
		}
		if !strings.Contains(sem, T("Arguments")) {
			t.Fatalf("approvalCard missing Arguments button:\n%s", sem)
		}
	})

	t.Run("valid command+args approval renders full command instead of truncated binary", func(t *testing.T) {
		a := &protocol.Approval{
			Id:     "a-args",
			Tool:   "execute",
			Kind:   protocol.ToolShell,
			Detail: "/bin/sh -c 'echo secret'",
			Input:  `{"command":"/bin/sh","args":["-c","echo secret"]}`,
		}
		if body := approvalBody(m, sessID, a); body == nil {
			t.Fatal("approvalBody returned nil for valid command+args ToolShell input")
		}
		m.Sessions.Set([]*protocol.SessionInfo{{Id: sessID, Approval: a}})
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return approvalCard(m, sessID)
		}, ggui.Sz(700, 400))
		t.Cleanup(p.Close)
		p.Frame()
		sem := p.Semantics().String()
		if !strings.Contains(sem, "/bin/sh -c 'echo secret'") {
			t.Fatalf("approvalCard truncated command+args:\n%s", sem)
		}
	})
}
