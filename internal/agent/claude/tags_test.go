package claude

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/protocol"
)

func TestTaggedTurnsReadAsTheUserSawThem(t *testing.T) {
	line := func(fields map[string]any) string {
		b, _ := json.Marshal(fields)
		return string(b) + "\n"
	}
	user := func(uuid string, content any, extra ...string) string {
		r := map[string]any{"type": "user", "uuid": uuid, "message": map[string]any{"role": "user", "content": content}}
		for _, k := range extra {
			r[k] = true
		}
		return line(r)
	}
	body := user("1", "<local-command-caveat>Caveat: run directly.</local-command-caveat>", "isMeta") +
		user("2", "<command-message>simplify</command-message>\n<command-name>/simplify</command-name>") +
		user("3", []map[string]any{{"type": "text", "text": "skill prompt"}}, "isMeta") +
		// /compact as typed, then the summary, then the command again.
		user("4", "/compact keep it short") +
		user("5", "This session is being continued from a previous conversation.\n\nSummary.", "isCompactSummary") +
		user("5a", "<local-command-caveat>Caveat: run directly.</local-command-caveat>", "isMeta") +
		user("5b", "<command-name>/compact</command-name>\n            <command-message>compact</command-message>\n            <command-args>keep it short</command-args>") +
		user("6", "<local-command-stdout>\x1b[2mCompacted (ctrl+o to see full summary)\x1b[22m</local-command-stdout>") +
		user("7", "<task-notification>\n<task-id>a1</task-id>\n<tool-use-id>toolu_1</tool-use-id>\n<status>completed</status>\n<summary>Agent \"Reuse review\" finished</summary>\n<result>Five findings.</result>\n</task-notification>") +
		user("8", "<system-reminder>\nToday's date is 2026-10-27.\n</system-reminder>") +
		user("9", []map[string]any{
			{"type": "tool_result", "tool_use_id": "t1", "content": "ok\n<system-reminder>\n" + midTurn + "also this\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
			{"type": "text", "text": "<system-reminder>\nnote\n</system-reminder>\nfix the tests"},
		}) +
		user("10", "look:\n<pasted_content id=\"1\">\n<command-name>/simplify</command-name>\n</pasted_content id=\"1\">")
	messages := decode(body)
	type row struct{ role, tool, detail, text string }
	want := []row{
		{"user", "", "", "/simplify"},
		{"user", "", "", "/compact keep it short"},
		{"tool", "Summary", "This session is being continued from a previous conversation.", "This session is being continued from a previous conversation.\n\nSummary."},
		{"tool", "/compact", "Compacted (ctrl+o to see full summary)", "Compacted (ctrl+o to see full summary)"},
		{"tool", "Task", `Agent "Reuse review" finished`, "Five findings."},
		{"tool", "", "", "ok\n<system-reminder>\n" + midTurn + "also this\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
		{"user", "", "", "also this"},
		{"user", "", "", "fix the tests"},
		{"user", "", "", "look:\n\n<command-name>/simplify</command-name>"},
	}
	var got []row
	for _, m := range messages {
		got = append(got, row{m.GetRole(), m.GetTool(), m.GetDetail(), m.GetText()})
	}
	if len(got) != len(want) {
		t.Fatalf("got %d messages, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message %d: got %q, want %q", i, got[i], want[i])
		}
	}
	if !messages[3].GetOutput() || !messages[4].GetOutput() {
		t.Error("command output and task notice are not output rows")
	}
}

// decode is what Claude's decoder reads of the lines of body.
func decode(body string) []*protocol.ChatMessage {
	dec := New().NewDecoder()
	var out []*protocol.ChatMessage
	for line := range strings.Lines(body) {
		out = append(out, dec.Line([]byte(line))...)
	}
	return out
}

func TestPluginPromptEnvelopeStripped(t *testing.T) {
	line := func(fields map[string]any) string {
		b, _ := json.Marshal(fields)
		return string(b) + "\n"
	}
	makoMsg := "[Mako message 623 from session ab12 (se-build). Answer with send_message to ab12 if it asks for one.]\nbuildx done."
	footer := "\n\nThis is how Claude Code surfaces a prompt a plugin submits between turns — it starts this turn in the user's place. Address the message above."
	body := line(map[string]any{
		"type":         "user",
		"uuid":         "p1",
		"message":      map[string]any{"role": "user", "content": "The mako-live plugin sent a message:\n" + makoMsg + footer},
		"pluginPrompt": map[string]any{"name": "mako-live", "text": makoMsg},
	}) + line(map[string]any{
		"type":    "user",
		"uuid":    "p2",
		"message": map[string]any{"role": "user", "content": "The mako-live plugin sent a message:\nplain prompt without metadata" + footer},
	}) + line(map[string]any{
		"type": "user",
		"uuid": "p3",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "t1", "content": "ok\n<system-reminder>\nThe mako-live plugin sent a message while you were working:\n" + makoMsg + "\n\nThis is how Claude Code surfaces a prompt a plugin submits while you are working.\n</system-reminder>"},
			},
		},
	}) + line(map[string]any{
		// Plain user text without Claude's plugin footer must not be altered.
		"type":    "user",
		"uuid":    "p4",
		"message": map[string]any{"role": "user", "content": "The mako-live plugin sent a message:\nliterally typed by user"},
	})
	msgs := decode(body)
	var users []string
	for _, m := range msgs {
		if m.GetRole() == "user" {
			users = append(users, m.GetText())
		}
	}
	want := []string{
		makoMsg,
		"plain prompt without metadata",
		makoMsg,
		"The mako-live plugin sent a message:\nliterally typed by user",
	}
	if len(users) != len(want) {
		t.Fatalf("got %d user messages, want %d: %q", len(users), len(want), users)
	}
	for i := range want {
		if users[i] != want[i] {
			t.Errorf("user[%d] = %q, want %q", i, users[i], want[i])
		}
	}
}

// Claude Code logs a message the user sends while it works, and a
// background task's notice that comes in then, as a queued command: an
// attachment record, not a user turn.
func TestQueuedCommandsReadAsMidTurnMessages(t *testing.T) {
	line := func(fields map[string]any) string {
		b, _ := json.Marshal(fields)
		return string(b) + "\n"
	}
	queued := func(uuid string, attachment map[string]any) string {
		attachment["type"] = "queued_command"
		return line(map[string]any{"type": "attachment", "uuid": uuid, "attachment": attachment})
	}
	notice := "<task-notification>\n<task-id>b1</task-id>\n<status>failed</status>\n<summary>Background command \"Run the logger\" failed with exit code 1</summary>\n</task-notification>"
	body := line(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": "start"}}) +
		line(map[string]any{"type": "assistant", "uuid": "a1", "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "ls"}}}}}) +
		queued("q1", map[string]any{"prompt": "also this", "source_uuid": "s1", "commandMode": "prompt", "origin": map[string]any{"kind": "human"}, "humanTurn": true}) +
		queued("q2", map[string]any{"prompt": notice, "commandMode": "task-notification", "origin": map[string]any{"kind": "task-notification"}}) +
		queued("q3", map[string]any{"prompt": "origin/main moved", "origin": map[string]any{"kind": "coordinator"}, "isMeta": true}) +
		queued("q4", map[string]any{"prompt": []map[string]any{{"type": "text", "text": "and blocks"}}, "commandMode": "prompt"}) +
		// The same message once more, as a reminder in a tool's result.
		line(map[string]any{"type": "user", "uuid": "r1", "message": map[string]any{"role": "user", "content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t1", "content": "ok\n<system-reminder>\n" + midTurn + "also this\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
		}}}) +
		// Sent twice, so shown twice.
		queued("q5", map[string]any{"prompt": "again", "source_uuid": "s5", "commandMode": "prompt"}) +
		queued("q6", map[string]any{"prompt": "again", "source_uuid": "s6", "commandMode": "prompt"})
	type row struct{ id, role, tool, detail, text string }
	want := []row{
		{"u1", "user", "", "", "start"},
		{"t1", "tool", "Bash", "ls", ""},
		{"s1", "user", "", "", "also this"},
		{"q2", "tool", "Task", `Background command "Run the logger" failed with exit code 1`, `Background command "Run the logger" failed with exit code 1`},
		{"q4", "user", "", "", "and blocks"},
		{"t1", "tool", "", "", "ok\n<system-reminder>\n" + midTurn + "also this\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
		{"s5", "user", "", "", "again"},
		{"s6", "user", "", "", "again"},
	}
	messages := decode(body)
	var got []row
	for _, m := range messages {
		text := m.GetText()
		if m.GetTool() == "Bash" {
			text = ""
		}
		got = append(got, row{m.GetId(), m.GetRole(), m.GetTool(), m.GetDetail(), text})
	}
	if len(got) != len(want) {
		t.Fatalf("got %d messages, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message %d: got %q, want %q", i, got[i], want[i])
		}
	}
	if !messages[3].GetError() {
		t.Error("a failed task's notice is not an error")
	}
}
