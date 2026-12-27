package daemon

import (
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent told something by another, which it only takes note of, leaves
// its session read: the user finds nothing new in it. What the user may be
// waiting on still turns it unread.
func TestATurnOnlyForAnotherAgentsMessageIsNotUnread(t *testing.T) {
	d, s, socket := hookedDaemon(t)
	id := s.ID()
	messages := &d.projectAgents.messages
	seq := time.Now().UnixNano()
	send := func(event map[string]string) {
		t.Helper()
		seq++
		input, _ := json.Marshal(event)
		conn, err := sendHook(socket, hookMessage{Session: id, Token: d.hookToken(id), Seq: seq, Input: input})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.Copy(io.Discard, conn); err != nil {
			t.Fatal(err)
		}
	}
	// told is the prompt of a message from the agent from.
	told := func(from string) string {
		t.Helper()
		msg, err := messages.send(from, id, "New rule. No reply needed.", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := messages.delivered(id, msg.ID); err != nil {
			t.Fatal(err)
		}
		return d.agentPrompt([]agentMessage{msg})
	}
	// asks runs a turn for prompt, and reports whether its end asks for
	// the user.
	asks := func(prompt string, tools ...string) bool {
		t.Helper()
		before, turns := s.Info().GetAttentionSeq(), s.Turns()
		send(map[string]string{"hook_event_name": "UserPromptSubmit", "prompt": prompt})
		for _, tool := range tools {
			send(map[string]string{"hook_event_name": "PostToolUse", "tool_name": tool})
		}
		send(map[string]string{"hook_event_name": "Stop"})
		if s.Info().GetStatus() != protocol.AgentDone || s.Turns() != turns+1 {
			t.Fatalf("the turn did not end: %+v", s.Info())
		}
		return s.Info().GetAttentionSeq() > before
	}

	if !asks("Fix the parser") {
		t.Error("the user's own turn is not unread")
	}
	if asks(told("peer")) {
		t.Error("a turn that only took note of another agent's message is unread")
	}
	if !asks("Fix the parser") {
		t.Error("the user's turn after a quiet one is not unread")
	}
	if !asks(told("peer"), "Bash") {
		t.Error("work done for another agent's message is not unread")
	}
	if !asks(told("peer") + "\n\n" + told(userSender)) {
		t.Error("the user's message beside another agent's is not unread")
	}

	seedTestRecord(t, d, sessionstore.Record{ID: "child", Def: sessionstore.Definition{Agent: "claude", ParentID: id}})
	if !asks(told("child")) {
		t.Error("the report of an agent it started is not unread")
	}
	if _, err := messages.send(id, "asked", "Is main green?", ""); err != nil {
		t.Fatal(err)
	}
	if !asks(told("asked")) {
		t.Error("the answer of an agent it wrote to is not unread")
	}
}
