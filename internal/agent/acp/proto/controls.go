package proto

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// ConfigCategoryMode identifies the session permission/execution mode option.
	ConfigCategoryMode = "mode"
	// ConfigCategoryModel identifies the model selection option.
	ConfigCategoryModel = "model"
	// ConfigCategoryThoughtLevel identifies the reasoning/effort level option.
	ConfigCategoryThoughtLevel = "thought_level"
)

// SelectItem is one value/label pair inside an ACP select config option.
type SelectItem struct {
	Value string
	Name  string
}

// ConfigChoice stores the active selection and available values for one
// categorized ACP select config option (mode, model, or effort).
type ConfigChoice struct {
	ConfigID string
	Current  string
	Items    []SelectItem
	Values   []string
}

// ConfigOption is a version-neutral ACP select config option normalized from
// either acp1.SessionConfigOption or acp2.SessionConfigOption.
type ConfigOption struct {
	ID       string
	Category string
	Current  string
	Items    []SelectItem
	Values   []string
}

// Command is a version-neutral slash command advertised by an ACP agent.
type Command struct {
	Name        string
	Description string
	Args        string
}

// ExtractSelectItems decodes the JSON payload of an ACP select option list,
// supporting both flat ([{value, name}]) and grouped ([{options: [{value, name}]}])
// representations.
func ExtractSelectItems(raw []byte) ([]SelectItem, []string) {
	if len(raw) == 0 {
		return nil, nil
	}
	var flat []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	}
	if json.Unmarshal(raw, &flat) == nil {
		var items []SelectItem
		var vals []string
		for _, item := range flat {
			if item.Value != "" {
				items = append(items, SelectItem{Value: item.Value, Name: item.Name})
				vals = append(vals, item.Value)
			}
		}
		if len(vals) > 0 {
			return items, vals
		}
	}
	var grouped []struct {
		Options []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &grouped) == nil {
		var items []SelectItem
		var vals []string
		for _, g := range grouped {
			for _, item := range g.Options {
				if item.Value != "" {
					items = append(items, SelectItem{Value: item.Value, Name: item.Name})
					vals = append(vals, item.Value)
				}
			}
		}
		return items, vals
	}
	return nil, nil
}

// NormalizeV1ConfigOptions extracts version-neutral select config options from
// ACP v1 SessionConfigOptions. Non-select options are skipped.
func NormalizeV1ConfigOptions(opts []acp1.SessionConfigOption) []ConfigOption {
	if len(opts) == 0 {
		return nil
	}
	out := make([]ConfigOption, 0, len(opts))
	for _, opt := range opts {
		sel, ok := opt.Variant().(acp1.SessionConfigOptionSelect)
		if !ok {
			continue
		}
		items, vals := ExtractSelectItems(sel.Options.RawJSON())
		out = append(out, ConfigOption{
			ID:       string(sel.ID),
			Category: string(sel.GetCategory()),
			Current:  string(sel.CurrentValue),
			Items:    items,
			Values:   vals,
		})
	}
	return out
}

// NormalizeV2ConfigOptions extracts version-neutral select config options from
// ACP v2 SessionConfigOptions. Non-select options are skipped.
func NormalizeV2ConfigOptions(opts []acp2.SessionConfigOption) []ConfigOption {
	if len(opts) == 0 {
		return nil
	}
	out := make([]ConfigOption, 0, len(opts))
	for _, opt := range opts {
		sel, ok := opt.Variant().(acp2.SessionConfigOptionSelect)
		if !ok {
			continue
		}
		items, vals := ExtractSelectItems(sel.Options.RawJSON())
		out = append(out, ConfigOption{
			ID:       string(sel.ConfigID),
			Category: string(sel.GetCategory()),
			Current:  string(sel.CurrentValue),
			Items:    items,
			Values:   vals,
		})
	}
	return out
}

// ApplyConfigOptions classifies normalized config options into mode, model,
// and effort choices by explicit category first and well-known ID fallback
// second. Updating the mode choice also updates currentMode.
func ApplyConfigOptions(opts []ConfigOption, modeOpt, modelOpt, effortOpt *ConfigChoice, currentMode *string) {
	for _, opt := range opts {
		choice := ConfigChoice{
			ConfigID: opt.ID,
			Current:  opt.Current,
			Items:    opt.Items,
			Values:   opt.Values,
		}
		switch opt.Category {
		case ConfigCategoryMode:
			*modeOpt = choice
			if currentMode != nil {
				*currentMode = choice.Current
			}
		case ConfigCategoryModel:
			*modelOpt = choice
		case ConfigCategoryThoughtLevel:
			*effortOpt = choice
		default:
			lowerID := strings.ToLower(opt.ID)
			switch {
			case lowerID == "mode" && modeOpt.ConfigID == "":
				*modeOpt = choice
				if currentMode != nil {
					*currentMode = choice.Current
				}
			case lowerID == "model" && modelOpt.ConfigID == "":
				*modelOpt = choice
			case (lowerID == "effort" || lowerID == "thought_level" || lowerID == "reasoning_effort") && effortOpt.ConfigID == "":
				*effortOpt = choice
			}
		}
	}
}

// NormalizeV1Modes extracts the legacy mode ID list and current mode from an
// ACP v1 SessionModeState. Returns ok=false when modes is nil.
func NormalizeV1Modes(modes *acp1.SessionModeState) (ids []string, current string, ok bool) {
	if modes == nil {
		return nil, "", false
	}
	ids = make([]string, 0, len(modes.AvailableModes))
	for _, m := range modes.AvailableModes {
		if id := string(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, string(modes.CurrentModeID), true
}

// BuildModelInfos converts normalized model and effort config choices into
// Mako's agent.ModelInfo catalog entries.
func BuildModelInfos(modelOpt, effortOpt ConfigChoice) []agent.ModelInfo {
	if len(modelOpt.Items) == 0 && len(modelOpt.Values) == 0 {
		return nil
	}
	efforts := slices.Clone(effortOpt.Values)
	if len(modelOpt.Items) > 0 {
		out := make([]agent.ModelInfo, 0, len(modelOpt.Items))
		seen := make(map[string]bool, len(modelOpt.Items))
		for _, item := range modelOpt.Items {
			if item.Value == "" || seen[item.Value] {
				continue
			}
			seen[item.Value] = true
			out = append(out, agent.ModelInfo{
				ID:      item.Value,
				Name:    cmp.Or(item.Name, item.Value),
				Efforts: slices.Clone(efforts),
			})
		}
		return out
	}
	out := make([]agent.ModelInfo, 0, len(modelOpt.Values))
	seen := make(map[string]bool, len(modelOpt.Values))
	for _, id := range modelOpt.Values {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, agent.ModelInfo{
			ID:      id,
			Name:    id,
			Efforts: slices.Clone(efforts),
		})
	}
	return out
}

// NormalizeV1Commands converts ACP v1 AvailableCommands into version-neutral
// Command entries with leading "/" stripped.
func NormalizeV1Commands(cmds []acp1.AvailableCommand) []Command {
	out := make([]Command, 0, len(cmds))
	for _, c := range cmds {
		if c.Name == "" {
			continue
		}
		args := ""
		if in := c.GetInput(); in != nil {
			args = in.Hint
		}
		out = append(out, Command{
			Name:        strings.TrimPrefix(c.Name, "/"),
			Description: c.Description,
			Args:        args,
		})
	}
	return out
}

// NormalizeV2Commands converts ACP v2 AvailableCommands into version-neutral
// Command entries with leading "/" stripped.
func NormalizeV2Commands(cmds []acp2.AvailableCommand) []Command {
	out := make([]Command, 0, len(cmds))
	for _, c := range cmds {
		cmd, ok := c.Variant().(acp2.AvailableCommandCommand)
		if !ok || cmd.Name == "" {
			continue
		}
		args := ""
		if in, ok := cmd.Input.Variant().(acp2.AvailableCommandInputText); ok {
			args = in.Hint
		}
		out = append(out, Command{
			Name:        strings.TrimPrefix(cmd.Name, "/"),
			Description: cmd.Description,
			Args:        args,
		})
	}
	return out
}

// ToProtocolCommands converts normalized ACP commands to Mako wire protocol
// Command protos tagged with Source "acp".
func ToProtocolCommands(cmds []Command) []*protocol.Command {
	out := make([]*protocol.Command, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, &protocol.Command{
			Name:        c.Name,
			Description: c.Description,
			Args:        c.Args,
			Source:      "acp",
		})
	}
	return out
}
