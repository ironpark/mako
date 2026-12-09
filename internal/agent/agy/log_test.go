package agy

import (
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func scanTurnState(lines ...string) agent.TurnState {
	scan := New().NewTurnStateScanner()
	var offset int64
	for _, line := range lines {
		scan.Line([]byte(line), offset)
		offset += int64(len(line)) + 1
	}
	return scan.State()
}

func TestTurnStateScanner(t *testing.T) {
	const (
		user1        = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nFirst prompt\n</USER_REQUEST>"}`
		user2        = `{"step_index":10,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nSecond prompt\n</USER_REQUEST>"}`
		replyDone    = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"First reply"}`
		replyRunning = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"RUNNING","content":"Partial"}`
		replyError   = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"ERROR","content":""}`
		replyTools   = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Checking...","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`
		genericDone  = `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","content":"ok"}`
		systemWakeup = `{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] background task finished"}`
		errorMsg     = `{"step_index":3,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"ERROR","content":"A response attempt was discarded"}`
		replyWakeup  = `{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Wakeup reply"}`
		checkpoint   = `{"step_index":5,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","content":"# Summary"}`
	)

	for _, tc := range []struct {
		name     string
		lines    []string
		want     agent.TurnState
		wantAtGe int64 // minimum expected LastUserAt (-1 for exact -1)
	}{
		{
			name:     "empty_log",
			want:     agent.TurnState{LastUserAt: -1},
			wantAtGe: -1,
		},
		{
			name:     "planner_without_user_input_never_complete",
			lines:    []string{genericDone, replyDone},
			want:     agent.TurnState{LastAssistant: "First reply", LastUserAt: -1, AwaitingReply: false, Complete: false},
			wantAtGe: -1,
		},
		{
			name:  "user_awaiting_reply",
			lines: []string{user1},
			want:  agent.TurnState{LastUser: "First prompt", AwaitingReply: true, Complete: false},
		},
		{
			name:  "toolless_done_completes_turn",
			lines: []string{user1, replyDone},
			want:  agent.TurnState{LastAssistant: "First reply", LastUser: "First prompt", AwaitingReply: false, Complete: true},
		},
		{
			name:  "running_planner_not_complete",
			lines: []string{user1, replyRunning},
			want:  agent.TurnState{LastAssistant: "Partial", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "error_planner_not_complete",
			lines: []string{user1, replyError},
			want:  agent.TurnState{LastUser: "First prompt", AwaitingReply: true, Complete: false},
		},
		{
			name:  "tool_call_planner_not_complete",
			lines: []string{user1, replyTools},
			want:  agent.TurnState{LastAssistant: "Checking...", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "tool_call_then_generic_not_complete",
			lines: []string{user1, replyTools, genericDone},
			want:  agent.TurnState{LastAssistant: "Checking...", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "multi_step_tool_turn_completes_on_final_done",
			lines: []string{user1, replyTools, genericDone, replyWakeup},
			want:  agent.TurnState{LastAssistant: "Wakeup reply", LastUser: "First prompt", AwaitingReply: false, Complete: true},
		},
		{
			name:  "reactive_wakeup_system_message_reopens_turn",
			lines: []string{user1, replyDone, systemWakeup},
			want:  agent.TurnState{LastAssistant: "First reply", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "reactive_wakeup_completes_after_followup_reply",
			lines: []string{user1, replyDone, systemWakeup, replyWakeup},
			want:  agent.TurnState{LastAssistant: "Wakeup reply", LastUser: "First prompt", AwaitingReply: false, Complete: true},
		},
		{
			name:  "error_message_after_done_reopens_turn",
			lines: []string{user1, replyDone, errorMsg},
			want:  agent.TurnState{LastAssistant: "First reply", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "generic_after_done_reopens_turn",
			lines: []string{user1, replyDone, genericDone},
			want:  agent.TurnState{LastAssistant: "First reply", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "running_planner_after_done_reopens_turn",
			lines: []string{user1, replyDone, replyRunning},
			want:  agent.TurnState{LastAssistant: "Partial", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "tool_planner_after_done_reopens_turn",
			lines: []string{user1, replyDone, replyTools},
			want:  agent.TurnState{LastAssistant: "Checking...", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:  "checkpoint_preserves_completed_state",
			lines: []string{user1, replyDone, checkpoint},
			want:  agent.TurnState{LastAssistant: "First reply", LastUser: "First prompt", AwaitingReply: false, Complete: true},
		},
		{
			name:  "checkpoint_preserves_incomplete_state",
			lines: []string{user1, replyTools, genericDone, checkpoint},
			want:  agent.TurnState{LastAssistant: "Checking...", LastUser: "First prompt", AwaitingReply: false, Complete: false},
		},
		{
			name:     "new_user_input_preserves_last_assistant_and_resets_complete",
			lines:    []string{user1, replyDone, user2},
			want:     agent.TurnState{LastAssistant: "First reply", LastUser: "Second prompt", AwaitingReply: true, Complete: false},
			wantAtGe: int64(len(user1) + 1 + len(replyDone) + 1),
		},
		{
			name:  "malformed_json_ignored",
			lines: []string{user1, "not json", replyDone, "{truncated"},
			want:  agent.TurnState{LastAssistant: "First reply", LastUser: "First prompt", AwaitingReply: false, Complete: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanTurnState(tc.lines...)
			if tc.wantAtGe == -1 {
				if got.LastUserAt != -1 {
					t.Errorf("LastUserAt = %d, want -1", got.LastUserAt)
				}
			} else if got.LastUserAt < tc.wantAtGe {
				t.Errorf("LastUserAt = %d, want >= %d", got.LastUserAt, tc.wantAtGe)
			}
			got.LastUserAt = tc.want.LastUserAt
			if got != tc.want {
				t.Errorf("State() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
