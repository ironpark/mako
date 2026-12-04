package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	acp "github.com/ironpark/acp-go"
)

type turn struct {
	request                  json.RawMessage
	sid, userID, assistantID string
	prompt                   []json.RawMessage
	accepted, waitingReply   bool
}

func (a *agent) startTurn(id json.RawMessage, p params) error {
	a.nextTurn++
	a.active = &turn{request: id, sid: p.SessionID, userID: fmt.Sprintf("user-%d", a.nextTurn), assistantID: fmt.Sprintf("assistant-%d", a.nextTurn), prompt: p.Prompt}
	if a.scenario != "slow-prompt-orphan" {
		if err := a.acceptTurn(); err != nil {
			return err
		}
	}
	if a.scenario == "mid-turn-disconnect" {
		if err := a.delta("before-disconnect\n"); err != nil {
			return err
		}
	}
	if err := mark(a.ready); err != nil {
		return err
	}
	return a.afterFile(a.gate, a.runTurn)
}

func (a *agent) acceptTurn() error {
	t := a.active
	if a.version == 1 {
		return nil
	}
	if err := a.reply(t.request, object{"messageId": t.userID}); err != nil {
		return err
	}
	t.accepted = true
	if err := a.update(t.sid, object{"sessionUpdate": "user_message", "messageId": t.userID, "content": t.prompt}); err != nil {
		return err
	}
	return a.update(t.sid, object{"sessionUpdate": "state_update", "state": "running"})
}

func (a *agent) delta(text string) error {
	t := a.active
	return a.update(t.sid, object{"sessionUpdate": "agent_message_chunk", "messageId": t.assistantID, "content": object{"type": "text", "text": text}})
}

func (a *agent) runTurn() error {
	t := a.active
	switch a.scenario {
	case "stream-10k-deltas":
		for i := range 10000 {
			if err := a.delta(fmt.Sprintf("%05d\n", i)); err != nil {
				return err
			}
		}
	case "mid-turn-disconnect":
		// 1,025 indexed 4 KiB chunks exceed the coalescing threshold and
		// leave room under the 8 MiB offline limit, even before coalescing.
		padding := strings.Repeat("x", 4090)
		for i := range 1025 {
			if err := a.delta(fmt.Sprintf("%04d:%s\n", i, padding)); err != nil {
				return err
			}
		}
		if err := mark(a.streamed); err != nil {
			return err
		}
		return a.afterFile(a.resume, func() error {
			if err := a.delta("after-resume\n"); err != nil {
				return err
			}
			return a.finish("end_turn")
		})
	case "slow-prompt-orphan":
		if a.promptError {
			if err := a.reject(t.request, acp.InternalError("mock orphan prompt failure")); err != nil {
				return err
			}
			a.active = nil
			return mark(a.done)
		}
		if err := a.acceptTurn(); err != nil {
			return err
		}
		if err := a.delta("orphan complete"); err != nil {
			return err
		}
	case "ask-permission", "call-fs-read", "call-fs-write":
		return a.reverseRequest()
	case "controls-and-commands":
		var words []string
		for _, raw := range t.prompt {
			var block struct{ Type, Text string }
			if json.Unmarshal(raw, &block) == nil && block.Type == "text" {
				words = append(words, block.Text)
			}
		}
		reply := strings.Join(words, "")
		if strings.TrimSpace(reply) == "/review" {
			v := a.sessions[t.sid].values
			reply = fmt.Sprintf("review mode=%s model=%s effort=%s", v["mode"], v["model"], v["effort"])
		}
		if err := a.delta(reply); err != nil {
			return err
		}
	}
	return a.finish("end_turn")
}

func (a *agent) finish(reason string) error {
	t := a.active
	if a.version == 1 {
		if err := a.reply(t.request, object{"stopReason": reason}); err != nil {
			return err
		}
	} else if !t.accepted {
		if err := a.reject(t.request, acp.RequestCancelled("prompt cancelled")); err != nil {
			return err
		}
	} else if err := a.update(t.sid, object{"sessionUpdate": "state_update", "state": "idle", "stopReason": reason}); err != nil {
		return err
	}
	a.active, a.onGate = nil, nil
	return mark(a.done)
}

func (a *agent) reverseRequest() error {
	t := a.active
	p := object{"sessionId": t.sid}
	var method, marker string
	if a.scenario == "ask-permission" {
		method, marker = "session/request_permission", a.asked
		const title = "Run mock command"
		tool := object{"toolCallId": "mock-tool", "title": title, "kind": "execute", "rawInput": object{"command": "echo mockacp"}}
		if a.version == 1 {
			p["toolCall"] = tool
		} else {
			p["title"] = title
			p["subject"] = object{"type": "tool_call", "toolCall": tool}
		}
		p["options"] = []object{
			{"optionId": "allow-once", "kind": "allow_once", "name": "Allow once"},
			{"optionId": "reject-once", "kind": "reject_once", "name": "Reject once"},
		}
	} else {
		path := a.fsPath
		if !filepath.IsAbs(path) {
			path = filepath.Join(a.sessions[t.sid].cwd, path)
		}
		p["path"] = path
		method = "fs/read_text_file"
		if a.scenario == "call-fs-write" {
			method, marker = "fs/write_text_file", a.wrote
			p["content"] = a.fsContent
		}
	}
	t.waitingReply = true
	if err := a.out.Encode(object{"jsonrpc": "2.0", "id": json.RawMessage(a.reverseID), "method": method, "params": p}); err != nil {
		return err
	}
	return mark(marker)
}

func sameID(id json.RawMessage, expected string) bool {
	if string(id) == expected {
		return true
	}
	// Escaped and unescaped representations of the same string denote one ID.
	if len(id) == 0 || id[0] != '"' || expected[0] != '"' {
		return false
	}
	var got, want string
	return json.Unmarshal(id, &got) == nil && json.Unmarshal([]byte(expected), &want) == nil && got == want
}

func (a *agent) reverseResponse(msg envelope) error {
	t := a.active
	if t == nil || !t.waitingReply || !sameID(msg.ID, a.reverseID) {
		return nil
	}
	reply := "write ok"
	if msg.Error != nil {
		reply = fmt.Sprintf("error %d: %s", msg.Error.Code, msg.Error.Message)
	} else {
		var result struct {
			Content string
			Outcome struct{ Outcome, OptionID string }
		}
		if err := json.Unmarshal(msg.Result, &result); err != nil {
			return err
		}
		switch a.scenario {
		case "ask-permission":
			reply = result.Outcome.Outcome
			if reply == "selected" {
				reply += ":" + result.Outcome.OptionID
			}
		case "call-fs-read":
			reply = result.Content
		}
	}
	if err := a.delta(reply); err != nil {
		return err
	}
	return a.finish("end_turn")
}
