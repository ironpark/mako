package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	acp "github.com/ironpark/acp-go"
)

type session struct {
	cwd    string
	values map[string]string
}

var choices = []struct {
	id, category, name string
	values             []string
}{
	{"mode", "mode", "Mode", []string{"ask", "code"}},
	{"model", "model", "Model", []string{"model-alpha", "model-beta"}},
	{"effort", "thought_level", "Effort", []string{"low", "high"}},
}

func (a *agent) configOptions(s *session) []object {
	var opts []object
	for _, c := range choices {
		// Exercise the legacy session/set_mode path in v1.
		if a.version == 1 && c.id == "mode" {
			continue
		}
		var values []object
		for _, v := range c.values {
			values = append(values, object{"name": v, "value": v})
		}
		opt := object{"name": c.name, "category": c.category, "currentValue": s.values[c.id], "options": values, "type": "select"}
		if a.version == 1 {
			opt["id"] = c.id
		} else {
			opt["configId"] = c.id
		}
		opts = append(opts, opt)
	}
	return opts
}

func (a *agent) sessionReply(id json.RawMessage, sid string, create bool) error {
	s := a.sessions[sid]
	result := object{}
	if create {
		result["sessionId"] = sid
	}
	if a.scenario == "controls-and-commands" {
		command := object{"name": "review", "description": "Show the selected mode, model, and effort"}
		result["configOptions"] = a.configOptions(s)
		if a.version == 2 {
			command["type"] = "command"
			result["availableCommands"] = []object{command}
		} else {
			result["modes"] = object{"currentModeId": s.values["mode"], "availableModes": []object{{"id": "ask", "name": "Ask"}, {"id": "code", "name": "Code"}}}
			if err := a.update(sid, object{"sessionUpdate": "available_commands_update", "availableCommands": []object{command}}); err != nil {
				return err
			}
		}
	}
	return a.reply(id, result)
}

func (a *agent) sessionRequest(msg envelope, p params) error {
	switch msg.Method {
	case "session/new":
		a.nextSession++
		sid := fmt.Sprintf("mock-v%d-%d", a.version, a.nextSession)
		s := &session{cwd: p.Cwd, values: make(map[string]string)}
		for _, c := range choices {
			s.values[c.id] = c.values[0]
		}
		a.sessions[sid] = s
		return a.sessionReply(msg.ID, sid, true)
	case "session/list":
		list := []object{}
		for _, sid := range slices.Sorted(maps.Keys(a.sessions)) {
			s := a.sessions[sid]
			if p.Cwd == "" || p.Cwd == s.cwd {
				list = append(list, object{"sessionId": sid, "cwd": s.cwd})
			}
		}
		return a.reply(msg.ID, object{"sessions": list})
	}
	s := a.sessions[p.SessionID]
	if s == nil {
		return a.reject(msg.ID, acp.SessionNotFound(p.SessionID))
	}
	switch msg.Method {
	case "session/load", "session/resume":
		if msg.Method == "session/load" && a.version == 2 {
			break
		}
		return a.sessionReply(msg.ID, p.SessionID, false)
	case "session/close":
		if a.active != nil && a.active.sid == p.SessionID {
			if err := a.finish("cancelled"); err != nil {
				return err
			}
		}
		delete(a.sessions, p.SessionID)
		return a.reply(msg.ID, object{})
	case "session/prompt":
		if a.active != nil {
			return a.reject(msg.ID, acp.InvalidRequest("turn in progress"))
		}
		return a.startTurn(msg.ID, p)
	case "session/set_mode", "session/set_config_option":
		if a.scenario != "controls-and-commands" {
			break
		}
		legacy := msg.Method == "session/set_mode"
		if legacy {
			if a.version != 1 {
				break
			}
			p.ConfigID, p.Value = "mode", p.ModeID
		} else if a.version == 2 && p.Type != "id" {
			return a.reject(msg.ID, acp.InvalidParams("expected config value of type id"))
		}
		for _, c := range choices {
			if a.version == 1 && c.id == "mode" && !legacy {
				continue
			}
			if c.id != p.ConfigID || !slices.Contains(c.values, p.Value) {
				continue
			}
			s.values[c.id] = p.Value
			if legacy {
				if err := a.update(p.SessionID, object{"sessionUpdate": "current_mode_update", "currentModeId": p.Value}); err != nil {
					return err
				}
				return a.reply(msg.ID, object{})
			}
			options := a.configOptions(s)
			if err := a.update(p.SessionID, object{"sessionUpdate": "config_option_update", "configOptions": options}); err != nil {
				return err
			}
			return a.reply(msg.ID, object{"configOptions": options})
		}
		return a.reject(msg.ID, acp.InvalidParams("unknown configuration option or value"))
	}
	return a.reject(msg.ID, acp.MethodNotFound(msg.Method))
}
