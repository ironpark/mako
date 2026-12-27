//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func bashLine(uuid, command string) string {
	return line(map[string]any{"type": "assistant", "uuid": uuid, "message": map[string]any{"role": "assistant", "model": "m", "stop_reason": "tool_use",
		"content": []any{map[string]any{"type": "tool_use", "id": "t-" + uuid, "name": "Bash", "input": map[string]any{"command": command}}}}})
}

func TestMarkOf(t *testing.T) {
	for _, tt := range []struct {
		name, log string
		want      mark
	}{
		{"none", userLine("u1", "Fix it") + bashLine("a1", "ls"), mark{}},
		{"the last", userLine("u1", "Fix it") + bashLine("a1", ": mako-progress 0/4 9\nls") + resultLine("r1", "t-a1", "x") +
			bashLine("a2", ": mako-progress 1/4 6; go test ./...") + resultLine("r2", "t-a2", "x") + bashLine("a3", "ls"), mark{uuid: "a2", done: 1, total: 4, minutes: 6}},
		{"no estimate", bashLine("a1", ": mako-progress 4/4"), mark{uuid: "a1", done: 4, total: 4}},
		{"of the turn before", bashLine("a1", ": mako-progress 4/4 0") + userLine("u2", "And this"), mark{}},
		{"only named", bashLine("a1", "grep ': mako-progress 1/2 3' notes"), mark{}},
	} {
		if got := markOf(records([]byte(tt.log))); got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

func TestOldMarksHaveLessLeft(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		minutes int
		ago     time.Duration
		want    string
	}{{12, 0, "3/8/12"}, {12, 5 * time.Minute, "3/8/7"}, {12, time.Hour, "3/8/1"}, {0, time.Hour, "3/8/0"}, {12, -time.Hour, "3/8/12"}} {
		if got := (mark{done: 3, total: 8, minutes: tt.minutes, at: now.Add(-tt.ago)}).job(now); got != tt.want {
			t.Errorf("%d minutes, %s ago: %s, want %s", tt.minutes, tt.ago, got, tt.want)
		}
	}
}

func TestWithoutProgress(t *testing.T) {
	for in, want := range map[string]string{
		": mako-progress 3/8 12\ngo test ./...\necho hi": "go test ./...\necho hi",
		": mako-progress 3/8 12; go vet":                 "go vet",
		": mako-progress 3/8 && go vet":                  "go vet",
		": mako-progress 8/8 0":                          ": mako-progress 8/8 0",
		"go vet":                                         "go vet",
	} {
		if got := withoutProgress(in); got != want {
			t.Errorf("%q shows as %q, want %q", in, got, want)
		}
	}
}

// A cloud session is asked for its progress once, mako is told of it, and
// the chat shows neither.
func TestProgressReachesMako(t *testing.T) {
	home, log := fake(t)
	write(t, log+".cloud", userLine("u1", progressNote+contextStart+"\nBe brief.\n"+contextEnd+"\n\nFix it")+
		bashLine("a1", ": mako-progress 1/4 6\ngo test"))
	state := t.TempDir()
	s := open(t, state, "--session-id=conv1", "--prompt=Fix it")
	s.until("state=blocked:kind=permission")
	s.typed("yes\r")
	s.until("state=working:job=1/4/6\x1b")
	s.until("state=working\x1b") // and not again
	s.typed("And this\r")
	s.until("Sent.")
	write(t, log+".cloud", userLine("u1", "Fix it")+bashLine("a1", ": mako-progress 1/4 6\ngo test")+userLine("u2", "And this")+
		bashLine("a2", ": mako-progress 4/4 0")+replyLine("a3", "end_turn", "Fixed."))
	s.until("state=done:job=4/4/0\x1b")
	s.close()

	if first, _ := os.ReadFile(log + ".first"); !strings.HasPrefix(string(first), progressNote) {
		t.Errorf("first message %q", first)
	}
	if calls, _ := os.ReadFile(log); !strings.Contains(string(calls), "send --cloud=session_1 And this\n") {
		t.Errorf("asked again: %q", calls)
	}
	chat, _ := os.ReadFile(filepath.Join(home, ".mako", "cloud-logs", "conv1.jsonl"))
	if strings.Contains(string(chat), progressStart) || strings.Contains(string(chat), "mako-progress 1/4") || !strings.Contains(string(chat), "go test") {
		t.Errorf("the chat has %s", chat)
	}
}

// One started before mako asked is asked with the next message, but not in
// front of a command.
func TestSessionsAlreadyThereAreAsked(t *testing.T) {
	_, log := fake(t)
	write(t, log+".cloud", replyLine("a1", "end_turn", "Fixed."))
	state := t.TempDir()
	write(t, filepath.Join(state, "conv1.json"), `{"id":"session_1"}`)
	s := open(t, state, "--session-id=conv1")
	s.until(idle)
	for _, text := range []string{"/compact", "One", "Two"} {
		s.typed(text + "\r")
		s.until("Sent.")
	}
	s.close()
	calls, _ := os.ReadFile(log)
	if want := "send --cloud=session_1 /compact\nsend --cloud=session_1 " + progressNote + "One\nsend --cloud=session_1 Two\n"; string(calls) != want {
		t.Errorf("sent %q, want %q", calls, want)
	}
}
