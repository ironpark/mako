package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"maps"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
)

// Settings ▸ Extensions also lists the MCP servers (Zed's context
// servers) of the extensions installed, which this node's daemon gives its
// claude and codex sessions, and edits their settings in config.json.

type mcpExtensionConfig struct {
	InstallationInstructions string
	SettingsSchema           string
	DefaultSettings          string
}

// mcpInfo is what the page knows of a server: the extension that has it
// and what its wasm says about setting it up.
type mcpInfo struct {
	Extension string // its name
	Config    *mcpExtensionConfig
	Err       string
}

// loadMCPInfo asks the local daemon for each installed extension's MCP server
// configuration schema (the daemon executes the extension's wasm module).
func (m *model) loadMCPInfo(exts []zed.Extension) {
	hasServers := false
	for _, e := range exts {
		if len(e.ContextServerIDs()) > 0 {
			hasServers = true
			break
		}
	}
	if !hasServers {
		if m.post != nil {
			m.post(func() { m.ext.MCPInfo.Set(map[string]mcpInfo{}) })
		}
		return
	}
	if m.link == nil {
		return
	}
	post := m.post
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		c, err := m.link.client(ctx)
		if err != nil {
			return
		}
		res, err := c.ListMCPExtensionConfigs(ctx)
		if err != nil {
			log.Printf("mako: list mcp extension configs: %v", err)
			return
		}
		info := make(map[string]mcpInfo, len(res.GetConfigs()))
		for _, item := range res.GetConfigs() {
			var cfg *mcpExtensionConfig
			if item.GetDefaultSettings() != "" || item.GetSettingsSchema() != "" || item.GetInstallationInstructions() != "" {
				cfg = &mcpExtensionConfig{
					DefaultSettings:          item.GetDefaultSettings(),
					SettingsSchema:           item.GetSettingsSchema(),
					InstallationInstructions: item.GetInstallationInstructions(),
				}
			}
			info[item.GetId()] = mcpInfo{
				Extension: item.GetExtension(),
				Config:    cfg,
				Err:       item.GetError(),
			}
		}
		if post != nil {
			post(func() { m.ext.MCPInfo.Set(info) })
		}
	}()
}

// saveMCPServer writes a server's configuration to config.json, where the
// daemon reads it for the next session.
func (m *model) saveMCPServer(id string, s mcp.Server) {
	next := *m.cfg
	next.ContextServers = maps.Clone(m.cfg.ContextServers)
	if next.ContextServers == nil {
		next.ContextServers = map[string]mcp.Server{}
	}
	if s.Enabled == nil && len(s.Settings) == 0 && s.Command == nil {
		delete(next.ContextServers, id) // at its defaults, it needs no entry
	} else {
		next.ContextServers[id] = s
	}
	// The p2p section is written as the file has it, the window's left as
	// it read it, for the page's draft to be compared with.
	saved, err := withP2POnDisk(next)
	if err == nil {
		err = config.Save(&saved)
	}
	if err != nil {
		m.ext.MCPNote.Set(Tf("Could not save: %v", err))
		return
	}
	*m.cfg = next
	m.ext.MCPServers.Set(maps.Clone(next.ContextServers))
	if m.link != nil {
		m.link.pollNow()
	}
	m.ext.MCPNote.Set(T("Saved. Sessions of agents that take MCP servers use it from now on."))
}

// mcpText is the settings field of a server, kept across the section's
// rebuilds.
func (m *model) mcpText(id string) *ggui.StateValue[string] {
	if t, ok := m.ext.mcpTexts[id]; ok {
		return t
	}
	t := ggui.State(settingsText(m.cfg.ContextServers[id].Settings))
	m.ext.mcpTexts[id] = t
	return t
}

// settingsText is settings as the field shows them, indented.
func settingsText(settings json.RawMessage) string {
	if len(settings) == 0 || string(settings) == "null" {
		return ""
	}
	var b bytes.Buffer
	if json.Indent(&b, settings, "", "  ") != nil {
		return string(settings)
	}
	return b.String()
}

// mcpServerCard is an extension's MCP server: whether sessions get it,
// how it starts, and its settings.
func mcpServerCard(m *model, id, ext string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
		conf := m.ext.MCPServers.Get()[id]
		i := m.ext.MCPInfo.Get()[id]
		on := ggui.Bind(func() bool { return ggui.Peek(m.ext.MCPServers)[id].On() }, func(v bool) {
			next := ggui.Peek(m.ext.MCPServers)[id]
			next.Enabled = nil
			if !v {
				next.Enabled = &v
			}
			m.saveMCPServer(id, next)
		})
		rows := []ggui.Widget{row(id, ext, ui.Switch(on, "").Name(Tf("%s enabled", id)))}
		if conf.Command != nil {
			rows = append(rows, row(T("Command"), strings.Join(append([]string{conf.Command.Path}, conf.Command.Args...), " "), widget.Box()))
		}
		text := m.mcpText(id)
		defaults, placeholder, hint := "", "", ""
		if i.Config != nil {
			defaults = strings.TrimSpace(i.Config.DefaultSettings)
			hint = strings.TrimSpace(i.Config.InstallationInstructions)
			// A placeholder is one line: the defaults without their
			// comments, which the button fills in whole.
			if d, err := mcp.ParseSettings(defaults); err == nil {
				placeholder = string(d)
			}
		}
		if i.Err != "" {
			hint = i.Err
		}
		field := ui.TextField(text).Multiline().Lines(5).Style(mono).Placeholder(placeholder).Name(Tf("%s settings", id))
		buttons := []ggui.Widget{
			ui.Button(T("Save settings"), func() {
				settings, err := mcp.ParseSettings(ggui.Peek(text))
				if err != nil {
					m.ext.MCPNote.Set(Tf("%s: the settings are not JSON: %v", id, err))
					return
				}
				next := ggui.Peek(m.ext.MCPServers)[id]
				next.Settings = settings
				m.saveMCPServer(id, next)
			}).Outline(),
		}
		if defaults != "" {
			buttons = append(buttons, ui.Button(T("Fill in defaults"), func() { text.Set(defaults) }).Ghost())
		}
		rows = append(rows, stackedRow(T("Settings"), hint,
			widget.Column(field, widget.Row(buttons...).Gap(8)).Gap(8).Stretch()))
		note := ggui.View(m.ext.MCPNote, func(s string) ggui.Widget {
			if s == "" {
				return widget.Box()
			}
			return muted(widget.Text(s).Size(12.5))
		})
		return widget.Column(card(rows...), note).Gap(6).Stretch()
	})
}
