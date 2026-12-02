package claude

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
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

func TestQueuedCommandEdgeCases(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	line := func(fields map[string]any) string {
		b, _ := json.Marshal(fields)
		return string(b) + "\n"
	}
	queued := func(uuid string, attachment map[string]any, extra ...func(map[string]any)) string {
		attachment["type"] = "queued_command"
		r := map[string]any{"type": "attachment", "uuid": uuid, "attachment": attachment}
		for _, fn := range extra {
			fn(r)
		}
		return line(r)
	}
	userTexts := func(msgs []*protocol.ChatMessage) []*protocol.ChatMessage {
		var out []*protocol.ChatMessage
		for _, m := range msgs {
			if m.GetRole() == "user" {
				out = append(out, m)
			}
		}
		return out
	}

	t.Run("reverse order upgrades message id to source_uuid for rewind", func(t *testing.T) {
		body := line(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": "start"}}) +
			line(map[string]any{"type": "assistant", "uuid": "a1", "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "ls"}}}}}) +
			line(map[string]any{"type": "user", "uuid": "tool-rec", "message": map[string]any{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "t1", "content": "ok\n<system-reminder>\n" + midTurn + "steer first\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
			}}}) +
			queued("q-rec", map[string]any{"prompt": "steer first", "source_uuid": "src-steer"}, func(r map[string]any) {
				r["parentUuid"] = "tool-rec"
			})
		users := userTexts(decode(body))
		if len(users) != 2 {
			t.Fatalf("got %d user messages, want 2: %v", len(users), users)
		}
		if users[1].GetId() != "src-steer" || users[1].GetText() != "steer first" {
			t.Fatalf("steered user = %+v, want id=src-steer text=%q", users[1], "steer first")
		}
		var rawLines [][]byte
		for l := range strings.Lines(body) {
			rawLines = append(rawLines, []byte(strings.TrimRight(l, "\n")))
		}
		// Cut index should be right after tool-rec (index 2 -> 3), keeping tool-rec and dropping q-rec.
		if cut := findClaudeCutIndex(rawLines, users[1].GetId(), -1); cut != 3 {
			t.Fatalf("findClaudeCutIndex = %d, want 3", cut)
		}
	})

	t.Run("cross-turn isolation and symmetric pasted normalization", func(t *testing.T) {
		body := line(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": "turn 1"}}) +
			queued("q1", map[string]any{"prompt": "yes", "source_uuid": "s1"}) +
			line(map[string]any{"type": "assistant", "uuid": "a1", "message": map[string]any{"role": "assistant", "content": "ok"}}) +
			line(map[string]any{"type": "user", "uuid": "u2", "message": map[string]any{"role": "user", "content": "next"}}) +
			line(map[string]any{"type": "user", "uuid": "r2", "message": map[string]any{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "t1", "content": "<system-reminder>\n" + midTurn + "yes\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
			}}}) +
			queued("q2", map[string]any{"prompt": "<pasted_content>hello</pasted_content>", "source_uuid": "s2"}) +
			line(map[string]any{"type": "user", "uuid": "r3", "message": map[string]any{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "t2", "content": "<system-reminder>\n" + midTurn + "<pasted_content>hello</pasted_content>\n\nThis is how Claude Code surfaces messages.\n</system-reminder>"},
			}}})
		users := userTexts(decode(body))
		var got []string
		for _, u := range users {
			got = append(got, u.GetText())
		}
		want := []string{"turn 1", "yes", "next", "yes", "hello"}
		if len(got) != len(want) {
			t.Fatalf("got %q, want %q", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("user[%d] = %q, want %q", i, got[i], want[i])
			}
		}
	})

	t.Run("attachment mid-turn reminder does not self-cancel", func(t *testing.T) {
		body := queued("q1", map[string]any{
			"prompt":      "<system-reminder>\n" + midTurn + "inner\n\nThis is how Claude Code surfaces messages.\n</system-reminder>\nouter",
			"source_uuid": "s1",
		})
		users := userTexts(decode(body))
		if len(users) != 1 || users[0].GetText() != "outer" || users[0].GetId() != "s1" {
			t.Fatalf("got %v, want single outer message with id s1", users)
		}
	})

	t.Run("consecutive queued slash commands with distinct source_uuid preserved", func(t *testing.T) {
		body := queued("q1", map[string]any{"prompt": "/help", "source_uuid": "s1"}) +
			queued("q2", map[string]any{"prompt": "/help", "source_uuid": "s2"})
		users := userTexts(decode(body))
		if len(users) != 2 || users[0].GetId() != "s1" || users[1].GetId() != "s2" {
			t.Fatalf("got %v, want 2 /help messages with ids s1 and s2", users)
		}
	})

	t.Run("image-only and text+image queued blocks preserve Images", func(t *testing.T) {
		data := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nimage"))
		imgBlock := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": data}}
		body := queued("q1", map[string]any{"prompt": []any{imgBlock}, "source_uuid": "img-only"}) +
			queued("q2", map[string]any{"prompt": []any{map[string]any{"type": "text", "text": "describe"}, imgBlock}, "source_uuid": "img-text"})
		users := userTexts(decode(body))
		if len(users) != 2 {
			t.Fatalf("got %d user messages, want 2: %v", len(users), users)
		}
		if users[0].GetId() != "img-only" || users[0].GetText() != "" || len(users[0].GetImages()) != 1 {
			t.Fatalf("img-only = %+v", users[0])
		}
		if users[1].GetId() != "img-text" || users[1].GetText() != "describe" || len(users[1].GetImages()) != 1 {
			t.Fatalf("img-text = %+v", users[1])
		}
	})

	t.Run("duplicate source_uuid across attachments deduplicated", func(t *testing.T) {
		body := queued("q1", map[string]any{"prompt": "dup", "source_uuid": "same-src"}) +
			queued("q2", map[string]any{"prompt": "dup", "source_uuid": "same-src"})
		users := userTexts(decode(body))
		if len(users) != 1 || users[0].GetId() != "same-src" {
			t.Fatalf("got %v, want 1 deduplicated message", users)
		}
	})

	t.Run("sidechain decoder reads queued_command", func(t *testing.T) {
		body := queued("q1", map[string]any{"prompt": "side task", "source_uuid": "sc1"}, func(r map[string]any) {
			r["isSidechain"] = true
		})
		dec := New().NewAgentDecoder()
		msgs := dec.Line([]byte(strings.TrimSpace(body)))
		if len(msgs) != 1 || msgs[0].GetId() != "sc1" || msgs[0].GetText() != "side task" {
			t.Fatalf("sidechain msgs = %v", msgs)
		}
	})

	t.Run("mid-turn plugin envelope unwrapped in queued_command", func(t *testing.T) {
		msg := "build finished"
		wrapped := "The mako-live plugin sent a message while you were working:\n" + msg + "\n\nThis is how Claude Code surfaces a prompt a plugin submits while you are working."
		body := queued("q1", map[string]any{"prompt": wrapped, "source_uuid": "plg1"})
		users := userTexts(decode(body))
		if len(users) != 1 || users[0].GetText() != msg || users[0].GetId() != "plg1" {
			t.Fatalf("got %v, want %q with id plg1", users, msg)
		}
	})
}
