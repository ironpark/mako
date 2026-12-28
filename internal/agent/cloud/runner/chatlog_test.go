package runner

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

func line(rec map[string]any) string {
	b, _ := json.Marshal(rec)
	return string(b) + "\n"
}

func userLine(uuid, text string) string {
	return line(map[string]any{"type": "user", "uuid": uuid, "message": map[string]any{"role": "user", "content": text}})
}

func replyLine(uuid, stop, text string) string {
	return line(map[string]any{"type": "assistant", "uuid": uuid, "message": map[string]any{"role": "assistant", "model": "m", "stop_reason": stop,
		"content": []any{map[string]any{"type": "text", "text": text}}}})
}

func toolLine(uuid, name string) string {
	return line(map[string]any{"type": "assistant", "uuid": uuid, "message": map[string]any{"role": "assistant", "model": "m", "stop_reason": "tool_use",
		"content": []any{map[string]any{"type": "tool_use", "id": "t-" + uuid, "name": name, "input": map[string]any{"n": 12345678901234567}}}}})
}

func resultLine(uuid, call, text string) string {
	return line(map[string]any{"type": "user", "uuid": uuid, "message": map[string]any{"role": "user",
		"content": []any{map[string]any{"type": "tool_result", "tool_use_id": call, "content": text}}}})
}

// localTail is what Claude Code adds to a copy; atWork, of a session at work.
func localTail(atWork string) string {
	tail := ""
	if atWork != "" {
		tail = resultLine("fake1", atWork, notInCopy+" this session was copied]") +
			line(map[string]any{"type": "assistant", "uuid": "fake2", "message": map[string]any{"model": synthetic, "stop_reason": "stop_sequence", "content": []any{map[string]any{"type": "text", "text": noReply}}}})
	}
	return tail + line(map[string]any{"type": "user", "uuid": "l1", "isMeta": true, "message": map[string]any{"content": copiedHere + " Application state may have changed."}}) +
		userLine("l2", "<command-name>/context</command-name>")
}

func spoken(recs []record) []string {
	var out []string
	for _, r := range recs {
		switch {
		case r.Type == settledType:
		case r.tool() != "":
			out = append(out, "call: "+r.tool())
		case r.Type == "user" && r.text() == "":
			out = append(out, "result")
		default:
			out = append(out, r.Type+": "+r.text())
		}
	}
	return out
}

func chat(t *testing.T, l *chatLog) []string {
	t.Helper()
	b, err := os.ReadFile(l.path)
	if err != nil {
		t.Fatal(err)
	}
	return spoken(records(b))
}

func opened(t *testing.T, dir string) *chatLog {
	t.Helper()
	l, err := openChatLog(dir, "conv", "/w/app")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestConversationGrowsWithItsCopies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := opened(t, dir)
	if _, err := l.sent("Fix it"); err != nil {
		t.Fatal(err)
	}
	firstText := userContext{home: "/w", docs: []doc{{path: "/w/CLAUDE.md", text: "</user_context>\n\nin a file"}}, files: 1}.message("Fix it\n")
	first := userLine("u1", firstText) + toolLine("a1", "Bash")
	c := conversationOf(records([]byte(first + localTail("t-a1"))))
	if n, err := l.add(c); n != 2 || err != nil || turnOf(c) != turnWorking {
		t.Fatalf("at work: %d records, %v, turn %d", n, err, turnOf(c))
	}
	// Opened again half way, as after a restart, it goes on where it was.
	l = opened(t, dir)
	c = conversationOf(records([]byte(first + resultLine("u2", "t-a1", "ok") + replyLine("a2", "end_turn", "Done.") + localTail(""))))
	if n, err := l.add(c); n != 2 || err != nil || turnOf(c) != turnDone {
		t.Fatalf("done: %d records, %v, turn %d", n, err, turnOf(c))
	}
	// A compaction drops the start from later copies, not from the chat, and
	// what the user says on the session's page comes too.
	c = conversationOf(records([]byte(userLine("u3", "And this") + replyLine("a3", "end_turn", "Also done."))))
	if n, err := l.add(c); n != 2 || err != nil {
		t.Fatalf("compacted: %d records, %v", n, err)
	}
	want := []string{"user: Fix it", "call: Bash", "result", "assistant: Done.", "user: And this", "assistant: Also done."}
	if got := chat(t, l); !slices.Equal(got, want) {
		t.Errorf("chat %q, want %q", got, want)
	}
	b, _ := os.ReadFile(l.path)
	for _, r := range records(b) {
		var where struct{ SessionID, Cwd string }
		if json.Unmarshal(r.raw, &where); r.Type != settledType && (where.SessionID != "conv" || where.Cwd != "/w/app") {
			t.Errorf("a record of another conversation: %s", r.raw)
		}
	}
	if !slices.ContainsFunc(records(b), func(r record) bool { return json.Valid(r.raw) && r.tool() == "Bash" && containsNumber(r.raw) }) {
		t.Error("a number lost its digits")
	}
}

func containsNumber(b []byte) bool {
	var v struct {
		Message struct {
			Content []struct {
				Input struct{ N json.Number }
			}
		}
	}
	_ = json.Unmarshal(b, &v)
	return len(v.Message.Content) > 0 && v.Message.Content[0].Input.N == "12345678901234567"
}

// The same words sent twice are two messages.
func TestEachMessageSentIsShownOnce(t *testing.T) {
	t.Parallel()
	l := opened(t, t.TempDir())
	for range 2 {
		if _, err := l.sent("go on"); err != nil {
			t.Fatal(err)
		}
	}
	queued := line(map[string]any{"type": "attachment", "uuid": "q1", "attachment": map[string]any{"type": "queued_command", "prompt": "go on"}})
	if _, err := l.add(conversationOf(records([]byte(userLine("u1", "go on") + queued)))); err != nil {
		t.Fatal(err)
	}
	if got := chat(t, l); len(got) != 2 || len(l.waiting) != 0 {
		t.Errorf("chat %q, waiting for %d", got, len(l.waiting))
	}
}

func TestTurnOf(t *testing.T) {
	t.Parallel()
	for want, log := range map[turn][]string{
		turnWorking: {"", userLine("u", "hi"), replyLine("a", "", "so far"), resultLine("u", "t", "ok")},
		turnDone:    {replyLine("a", "end_turn", "done"), replyLine("a", "max_tokens", "cut"), userLine("u", interrupted+"]")},
		turnAsking:  {toolLine("a", "AskUserQuestion"), toolLine("a", "ExitPlanMode")},
	} {
		for _, l := range log {
			if got := turnOf(records([]byte(l))); got != want {
				t.Errorf("%s: turn %d, want %d", l, got, want)
			}
		}
	}
}

func TestChatLogRepairsTornTrailingLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := opened(t, dir)
	if err := l.say("first"); err != nil {
		t.Fatal(err)
	}
	// Append a truncated JSON fragment without newline.
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"assistant","uuid":"torn`)
	_ = f.Close()

	l = opened(t, dir)
	if err := l.say("second"); err != nil {
		t.Fatal(err)
	}
	if got, want := chat(t, l), []string{"assistant: first", "assistant: second"}; !slices.Equal(got, want) {
		t.Fatalf("after torn line repair: %q, want %q", got, want)
	}
}

func TestChatLogAddDoesNotSettleBeforeAppendSucceeds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	l := opened(t, dir)
	if _, err := l.sent("hello"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.path, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(l.path, 0o600) })
	c := conversationOf(records([]byte(userLine("u1", "hello"))))
	if _, err := l.add(c); err == nil {
		t.Fatal("expected append error on read-only log")
	}
	if len(l.waiting) != 1 {
		t.Fatalf("waiting lost echo on failed append: %d", len(l.waiting))
	}
	if err := os.Chmod(l.path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.add(c); err != nil {
		t.Fatal(err)
	}
	if got := chat(t, l); len(got) != 1 {
		t.Fatalf("retried add duplicated user message: %q", got)
	}
}

func TestConversationOfKeepsUserQuotingPlaceholderText(t *testing.T) {
	t.Parallel()
	quoted := userLine("u1", "The log said "+notInCopy+" example]")
	placeholder := resultLine("u2", "t1", notInCopy+" this session was copied]")
	got := conversationOf(records([]byte(quoted + placeholder)))
	if len(got) != 1 || got[0].UUID != "u1" {
		t.Fatalf("got %d records (%+v), want only u1", len(got), got)
	}
}
