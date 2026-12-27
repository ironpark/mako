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

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
)

// Settings ▸ Add-ons (addons.go) lists the MCP servers (Zed's context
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
			m.post(func() { signal.Set(m.ext.MCPInfo, map[string]mcpInfo{}) })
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
			post(func() { signal.Set(m.ext.MCPInfo, info) })
		}
	}()
}

func isDefaultMCPServer(s mcp.Server) bool {
	return s.Enabled == nil && len(bytes.TrimSpace(s.Settings)) == 0 && s.Command == nil && !s.AllowExtensionExec
}

// saveMCPServer merges a server's configuration into config.json, where the
// daemon reads it for the next session.
func (m *model) saveMCPServer(id string, s mcp.Server) {
	baseSrv, hadBase := m.cfg.ContextServers[id]
	m.editConfig("context_servers", func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		diskSrv, hadDisk := doc.Config.ContextServers[id]
		hasOurs := !isDefaultMCPServer(s)
		merged, keep := config.MergeMCPServer(id, baseSrv, s, diskSrv, hadBase, hasOurs, hadDisk, &rep)
		if keep {
			if doc.Config.ContextServers == nil {
				doc.Config.ContextServers = map[string]mcp.Server{}
			}
			doc.Config.ContextServers[id] = merged
		} else {
			delete(doc.Config.ContextServers, id)
		}
		doc.MarkServer(id)
		return rep, nil
	}, takeContextServers, func(res config.EditResult, err error) {
		if _, open := m.ext.mcpTexts[id]; open && err == nil {
			m.ext.mcpTextBase[id] = bytes.Clone(res.Saved.ContextServers[id].Settings)
		}
		m.noteMCPSave(res, err)
	})
}

func (m *model) setMCPServerEnabled(id string, on bool) {
	signal.Update(m.ext.MCPServers, func(servers map[string]mcp.Server) map[string]mcp.Server {
		servers = maps.Clone(servers)
		if servers == nil {
			servers = map[string]mcp.Server{}
		}
		s := servers[id]
		s.Enabled = &on
		servers[id] = s
		return servers
	})
	m.editConfig("context_servers", func(doc *config.Document) (config.MergeReport, error) {
		cur := doc.Config.ContextServers[id]
		if on {
			cur.Enabled = nil
		} else {
			off := false
			cur.Enabled = &off
		}
		if isDefaultMCPServer(cur) {
			delete(doc.Config.ContextServers, id)
		} else {
			if doc.Config.ContextServers == nil {
				doc.Config.ContextServers = map[string]mcp.Server{}
			}
			doc.Config.ContextServers[id] = cur
		}
		doc.MarkServer(id)
		return config.MergeReport{}, nil
	}, takeContextServers, m.noteMCPSave)
}

// noteMCPSave tells, on the servers' page, how a write of them went.
func (m *model) noteMCPSave(res config.EditResult, err error) {
	if err != nil {
		signal.Set(m.ext.MCPNote, Tf("Could not save: %v", err))
		return
	}
	signal.Set(m.ext.MCPNote, formatMergeNote(T("Saved. Sessions of agents that take MCP servers use it from now on."), res.Report))
}

func (m *model) saveMCPServerSettings(id string, settings json.RawMessage) {
	baseRaw := bytes.Clone(m.ext.mcpTextBase[id])
	var typed string
	if t, ok := m.ext.mcpTexts[id]; ok {
		typed = signal.Peek(t)
	}
	m.editConfig("context_servers", func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		cur := doc.Config.ContextServers[id]
		mergedSettings, ov := mcp.MergeSettings(baseRaw, settings, cur.Settings)
		for _, sub := range ov {
			p := "context_servers." + id + ".settings"
			if sub != "" {
				p += "." + sub
			}
			rep.Overrode = append(rep.Overrode, p)
		}
		cur.Settings = mergedSettings
		if isDefaultMCPServer(cur) {
			delete(doc.Config.ContextServers, id)
		} else {
			if doc.Config.ContextServers == nil {
				doc.Config.ContextServers = map[string]mcp.Server{}
			}
			doc.Config.ContextServers[id] = cur
		}
		doc.MarkServer(id)
		return rep, nil
	}, takeContextServers, func(res config.EditResult, err error) {
		if err == nil {
			savedSettings := res.Saved.ContextServers[id].Settings
			m.ext.mcpTextBase[id] = bytes.Clone(savedSettings)
			// What was typed during the write stays, an edit of what was saved.
			if t, ok := m.ext.mcpTexts[id]; ok && signal.Peek(t) == typed {
				signal.Set(t, settingsText(savedSettings))
			}
		}
		m.noteMCPSave(res, err)
	})
}

// mcpText is the settings field of a server, kept across the section's
// rebuilds.
func (m *model) mcpText(id string) *ggui.StateValue[string] {
	if t, ok := m.ext.mcpTexts[id]; ok {
		return t
	}
	raw := m.cfg.ContextServers[id].Settings
	t := ggui.State(settingsText(raw))
	m.ext.mcpTexts[id] = t
	m.ext.mcpTextBase[id] = bytes.Clone(raw)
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
		conf := signal.Get(m.ext.MCPServers)[id]
		i := signal.Get(m.ext.MCPInfo)[id]
		on := ggui.Bind(func(read ggui.Read) bool { return signal.Peek(m.ext.MCPServers)[id].On() }, func(turn ggui.UI, v bool) {
			m.setMCPServerEnabled(id, v)
		})
		rows := []ggui.Widget{row(id, ext, ui.Switch(on, "").Name(Tf("%s enabled", id)))}
		if conf.Command != nil {
			rows = append(rows, row(T("Command"), strings.Join(append([]string{conf.Command.Path}, conf.Command.Args...), " "), widget.EmptyBox()))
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
			ui.Button(T("Save settings"), func(turn ggui.UI) {
				settings, err := mcp.ParseSettings(turn.Peek(text))
				if err != nil {
					turn.Set(m.ext.MCPNote, Tf("%s: the settings are not JSON: %v", id, err))
					return
				}
				m.saveMCPServerSettings(id, settings)
			}).Outline(),
		}
		if defaults != "" {
			buttons = append(buttons, ui.Button(T("Fill in defaults"), func(turn ggui.UI) { turn.Set(text, defaults) }).Ghost())
		}
		rows = append(rows, stackedRow(T("Settings"), hint,
			widget.Column(field, widget.Row(buttons...).Gap(8)).Gap(8).Stretch()))
		note := ggui.View(m.ext.MCPNote, func(s string) ggui.Widget {
			if s == "" {
				return widget.EmptyBox()
			}
			return muted(widget.Text(s).Size(12.5))
		})
		return widget.Column(card(rows...), note).Gap(6).Stretch()
	})
}
