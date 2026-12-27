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

func TestProgressOnlyConsumesValidLeadingLine(t *testing.T) {
	const heredoc = "cat <<'EOF'\n: mako-progress 8/8 0\nEOF"
	const valid = ": mako-progress 1/3 5\n"
	for _, command := range []string{heredoc, ": mako-progress 5/4 3\nls", ": mako-progress 0/0\nls", ": mako-progress 1/1001\nls", ": mako-progress 2/4 10081\nls"} {
		if got := withoutProgress(command); got != command {
			t.Errorf("changed %q to %q", command, got)
		}
		log := bashLine("a1", valid+"ls") + bashLine("a2", command)
		if got := markOf(records([]byte(log))); got.uuid != "a1" {
			t.Errorf("%q masked previous mark: %+v", command, got)
		}
	}
	if got := withoutProgress(valid + heredoc); got != heredoc {
		t.Errorf("heredoc changed: %q", got)
	}
	if got := markOf(records([]byte(bashLine("a1", valid+heredoc)))); got.done != 1 {
		t.Errorf("wrong leading mark: %+v", got)
	}
}

func TestCopiedProgressNote(t *testing.T) {
	log, err := openChatLog(t.TempDir(), "conv1", "/work")
	if err != nil {
		t.Fatal(err)
	}
	const literal = "<mako_progress>example</mako_progress>\n\nTask"
	queued := line(map[string]any{"type": "attachment", "uuid": "q", "attachment": map[string]any{"type": "queued_command", "prompt": progressNote + "Next"}})
	if got := markOf(conversationOf(records([]byte(bashLine("a", ": mako-progress 4/4") + queued)))); got.uuid != "" {
		t.Fatalf("queued request inherited progress: %+v", got)
	}
	blocks := []any{map[string]any{"type": "image", "source": "picture"}, map[string]any{"type": "text", "text": progressNote + "First"}, map[string]any{"type": "text", "text": progressNote + "Second"}}
	multi := line(map[string]any{"type": "user", "uuid": "u", "message": map[string]any{"content": blocks}})
	if _, err := log.add(records([]byte(queued + multi + userLine("literal", literal)))); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log.path)
	if err != nil {
		t.Fatal(err)
	}
	got := records(data)
	if len(got) != 3 || got[0].text() != "Next" || got[1].text() != "First\n"+progressNote+"Second" || !strings.Contains(string(got[1].Message.Content), "picture") || got[2].text() != literal {
		t.Fatalf("unexpected copied chat: %s", data)
	}
	log.waiting = []echo{{uuid: "plain", text: "Task"}, {uuid: "exact", text: progressNote + "Task"}}
	if id, ok := log.echoOfUnmatched(progressNote+"Task", nil); !ok || id != "exact" {
		t.Fatalf("matched %q instead of literal echo", id)
	}
}

func TestCopiedCompletion(t *testing.T) {
	old := copied{records: records([]byte(userLine("u", "First") + bashLine("a", ": mako-progress 4/4") + replyLine("end", "end_turn", "Finished")))}
	for _, tc := range []struct {
		name                     string
		sending, waiting, failed bool
		want                     string
	}{
		{"sending", true, false, false, "state=working"},
		{"restart", false, true, false, "state=working"},
		{"recovered", false, false, true, "state=done:job=4/4/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, err := openChatLog(t.TempDir(), "conv1", "/work")
			if err != nil {
				t.Fatal(err)
			}
			if tc.waiting || tc.failed {
				if _, err := log.add(old.records); err != nil {
					t.Fatal(err)
				}
			}
			if tc.waiting {
				if _, err := log.sent("Next"); err != nil {
					t.Fatal(err)
				}
			}
			out, err := os.CreateTemp(t.TempDir(), "reports")
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			r := runner{out: out, st: &state{}, sending: tc.sending, f: follower{log: log, at: turnDone, readFailed: tc.failed}}
			if tc.waiting {
				r.f.at = turnWorking // restart with a persisted pending echo
			}
			r.take(old)
			data, err := os.ReadFile(out.Name())
			if err != nil || string(data) != "\x1b]7501;"+tc.want+"\x1b\\" || r.f.marked != "a" {
				t.Fatalf("report %q, mark %q, err %v", data, r.f.marked, err)
			}
		})
	}
}

func TestProgressWithoutContext(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		t.Run(map[bool]string{false: "fits", true: "deferred"}[overflow], func(t *testing.T) {
			_, log := fake(t)
			task, wantFirst, wantNext := "Task", progressNote+"Task", "Next"
			if overflow {
				task = strings.Repeat("x", maxArgBytes-len("--cloud=")-len(progressNote)+1)
				wantFirst, wantNext = task, progressNote+"Next"
			}
			write(t, log+".cloud", userLine("u", wantFirst))
			s := open(t, t.TempDir(), "--session-id=conv1", "--no-context", "--prompt="+task)
			s.until("state=blocked:kind=permission")
			s.typed("yes\r")
			s.until("state=working")
			s.typed("Next\r")
			s.until("Sent.")
			s.close()
			if first, err := os.ReadFile(log + ".first"); err != nil || string(first) != wantFirst {
				t.Errorf("first message length %d, want %d, err %v", len(first), len(wantFirst), err)
			}
			if calls, err := os.ReadFile(log); err != nil || string(calls) != "start\nsend --cloud=session_1 "+wantNext+"\n" {
				t.Errorf("calls %q, err %v", calls, err)
			}
		})
	}
}
