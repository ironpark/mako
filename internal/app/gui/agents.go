package gui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func acpTransportBadge(transport string) string {
	switch normDraftACPTransport(transport) {
	case agentspec.ACPTransportHTTP:
		return "HTTP"
	case agentspec.ACPTransportWS:
		return "WS"
	case agentspec.ACPTransportUnix:
		return "UNIX"
	case agentspec.ACPTransportUnixHTTP:
		return "UNIX-HTTP"
	default:
		return "STDIO"
	}
}

func acpTransportOptionLabel(transport string) string {
	switch normDraftACPTransport(transport) {
	case "":
		return T("Stdio (local command)")
	case agentspec.ACPTransportHTTP:
		return "HTTP"
	case agentspec.ACPTransportWS:
		return "WebSocket"
	case agentspec.ACPTransportUnix:
		return T("Unix socket")
	case agentspec.ACPTransportUnixHTTP:
		return T("HTTP over Unix socket")
	default:
		return transport
	}
}

func acpEndpointPlaceholder(transport string) string {
	switch normDraftACPTransport(transport) {
	case agentspec.ACPTransportWS:
		return "ws://127.0.0.1:8080/acp"
	case agentspec.ACPTransportUnix, agentspec.ACPTransportUnixHTTP:
		return "/path/to/agent.sock"
	default:
		return "http://127.0.0.1:8080/acp"
	}
}

var agentMCPModeOptions = []string{
	agentspec.MCPModeTools,
	agentspec.MCPModeHybrid,
	agentspec.MCPModeCode,
}

func normDraftMCPMode(raw string) string {
	if norm, err := agentspec.NormalizeMCPMode(raw); err == nil {
		return norm
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

func agentMCPModeLabel(mode string) string {
	switch mode {
	case agentspec.MCPModeTools:
		return T("Tools (default)")
	case agentspec.MCPModeHybrid:
		return T("Hybrid (Tools + Code Mode)")
	case agentspec.MCPModeCode:
		return T("Code Mode")
	default:
		return mode
	}
}

func (m *model) setAgentMCPMode(mode string) {
	norm, err := agentspec.NormalizeMCPMode(mode)
	if err != nil || norm == "" {
		norm = agentspec.MCPModeTools
	}
	res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.AgentMCPMode = norm
		doc.MarkSection("agent_mcp_mode")
		return config.MergeReport{}, nil
	})
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not save settings"), fmt.Sprintf("%v", err)).Destructive())
		}
		return
	}
	m.applyImmediateSave(res)
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}
}

func builtinMCPCard(m *model) ggui.Widget {
	on := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(m.ext.MCPServers)["mako"].On()
	}, func(turn ggui.UI, v bool) {
		m.setMCPServerEnabled("mako", v)
	})
	modeBind := ggui.Bind(func(read ggui.Read) string {
		return agentspec.EffectiveMCPMode(read.Get(m.settings.AgentMCPMode), "", "")
	}, func(_ ggui.UI, v string) {
		m.setAgentMCPMode(v)
	})
	enabled := ggui.Map(m.ext.MCPServers, func(servers map[string]mcp.Server) bool { return servers["mako"].On() })
	return card(
		row(
			T("Mako tools"),
			T("Lets agents start teammates, message each other and show UI."),
			ui.Switch(on, "").Name(T("Mako tools")),
		),
		rowsUnder(enabled, row(
			T("Offered as"),
			T("Code Mode uses fewer tokens."),
			widget.Box(ui.Select(modeBind).Options(agentMCPModeOptions).Format(agentMCPModeLabel).Name(T("Offered as")).
				BindDisabled(ggui.Not(enabled))).Width(fieldWidth),
		)),
	)
}

// compactField is a field under its label, its hint as the label's
// tooltip, for the list's unfolded agent.
func compactField(label, hint string, field ggui.Widget) ggui.Widget {
	return widget.Column(
		ui.Tooltip(widget.Text(label).Size(12).Color(skin.Muted), hint),
		field,
	).Gap(4).Stretch()
}

// commandSection is the program an agent runs, for one Mako does not know or
// that also has an endpoint.
func commandSection(m *model, id int, target string, mono ggui.TextStyle, required bool) ggui.Widget {
	field := agentField(m, id, func(d *agentDraft) *string { return &d.Command })
	remote := ggui.Derived(func(ggui.Read) bool {
		d := m.agentRow(id)
		return d.Protocol == agentspec.ProtocolACP && normDraftACPTransport(d.ACPTransport) != ""
	})
	return ggui.View(remote, func(remote bool) ggui.Widget {
		switch {
		case remote:
			return stackedRow(T("Command"), T("Optional — leave empty to connect to an already-running endpoint."),
				ui.TextField(field).Style(mono).Placeholder(T("Endpoint only (leave empty)")).Name(Tf("%s command", target)))
		case required:
			return stackedRow(T("Command"), T("The program and any arguments it always needs."),
				ui.TextField(field).Style(mono).Name(Tf("%s command", target)))
		}
		return nil
	})
}

// flagsSection is the flags and the environment of an agent, or a
// profile's, which go after the agent's or in their place.
func flagsSection(m *model, id int, target string, mono ggui.TextStyle, isProfile bool) ggui.Widget {
	flags := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Args })).
		Style(mono).Placeholder("--flag value").Name(Tf("%s flags", target))
	env := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Env })).
		Multiline().Lines(2).Style(mono).Name(Tf("%s environment", target))
	if !isProfile {
		return ruled(
			stackedRow(T("Flags"), T("Before a profile's own. Quote as in a shell."), flags),
			stackedRow(T("Environment"), T("One NAME=value per line. $NAME and ~ expand; $$ is a $."), env),
		)
	}
	mode := ggui.Bind(func(read ggui.Read) string { return pick(m.agentRow(id).ReplaceArgs, "overwrite", "append") },
		func(turn ggui.UI, v string) {
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID == id {
					rows[i].ReplaceArgs = v == "overwrite"
				}
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
	return ruled(
		row(T("Flags go"), "", segmented(ui.ToggleGroup(mode).Options([]string{"append", "overwrite"}).
			Format(func(v string) string {
				return pick(v == "overwrite", T("In place of the agent's"), T("After the agent's"))
			}).
			Name(Tf("%s flags mode", target)))),
		stackedRow(T("Flags"), "", flags),
		stackedRow(T("Environment"), T("NAME=value lines over the agent's own, which $NAME reads."), env),
	)
}

func fastModeSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		if m.draftCaps(agentName)&protocol.CapLaunchFastFlag == 0 {
			return nil
		}
		field := func(d *agentDraft) *string { return &d.Fast }
		control := ui.Select(agentField(m, id, field)).Options([]string{"", "on", "off"}).Format(func(s string) string {
			if s == "" {
				return m.unsetLabel(id, T("The agent's default"), func(a agentDraft) string { return pick(a.Fast == "", "", fastOptionLabel(a.Fast)) })
			}
			return fastOptionLabel(s)
		}).Name(Tf("%s fast mode", target))
		return row(T("Fast mode"), m.setApart(id, field), widget.Box(control).Width(fieldWidth))
	})
}

// boolSettingControl edits a draft field that is "on", "off" or unset. An
// agent's is a switch, which reads as def while unset; a profile's also offers
// taking the agent's.
func boolSettingControl(m *model, id int, name string, isProfile, def bool, field func(*agentDraft) *string) ggui.Widget {
	setting := agentField(m, id, field)
	if isProfile {
		onOff := func(on bool) string { return pick(on, T("On"), T("Off")) }
		return m.unsetChoice(id, "", func(a agentDraft) string {
			v := *field(&a)
			return onOff(v == "on" || v == "" && def)
		}, func(unset string) ggui.Widget {
			return widget.Box(ui.Select(setting).Options([]string{"", "on", "off"}).Format(func(v string) string {
				return pick(v == "", unset, onOff(v == "on"))
			}).Name(name)).Width(fieldWidth)
		})
	}
	on := ggui.Bind(func(read ggui.Read) bool {
		if v := read.Get(setting); v != "" {
			return v == "on"
		}
		return def
	}, func(turn ggui.UI, v bool) {
		turn.Set(setting, pick(v == def, "", pick(v, "on", "off")))
	})
	return ui.Switch(on, "").Name(name)
}

func claudeSettingsSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		caps := m.draftCaps(agentName)
		var rows []ggui.Widget
		if caps&protocol.CapCommitSignature != 0 {
			rows = append(rows, row(T("Commit signature"), T("Claude's lines in commits and pull requests."), boolSettingControl(m, id, Tf("%s commit signature", target), isProfile, false,
				func(d *agentDraft) *string { return &d.ClaudeCommitSignature })))
		}
		if caps&protocol.CapAgentsMDFallback != 0 {
			rows = append(rows, row(T("AGENTS.md fallback"), T("Read it where there is no CLAUDE.md."), boolSettingControl(m, id, Tf("%s AGENTS.md fallback", target), isProfile, true,
				func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback })))
		}
		if caps&protocol.CapAutoMemory != 0 {
			rows = append(rows, row(T("Auto memory"), T("Remember what it learns about a project."), boolSettingControl(m, id, Tf("%s auto memory", target), isProfile, true,
				func(d *agentDraft) *string { return &d.ClaudeAutoMemory })))
		}
		return ruled(rows...)
	})
}

// acpProtocolSection selects the launch protocol and shows the ACP options
// when ACP is enabled.
func acpProtocolSection(m *model, id int, target string, mono ggui.TextStyle) ggui.Widget {
	var head ggui.Widget
	if supportsOMPProtocol(target) {
		mode := ggui.Bind(func(read ggui.Read) string {
			return m.agentRow(id).Protocol
		}, func(turn ggui.UI, mode string) {
			rows := turn.Peek(m.settings.AgentDraft)
			for i, row := range rows {
				if row.ID != id {
					continue
				}
				if err := row.setOmpProtocol(mode); err != nil {
					turn.Set(m.settings.HostNote, Tf("%s, command: %v", target, err))
					return
				}
				next := slices.Clone(rows)
				next[i] = row
				turn.Set(m.settings.AgentDraft, next)
				return
			}
		})
		protoSelect := ui.Select(mode).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP, agentspec.ProtocolOMPRPC}).
			Format(func(mode string) string {
				switch mode {
				case agentspec.ProtocolACP:
					return T("ACP (Agent Client Protocol)")
				case agentspec.ProtocolOMPRPC:
					return T("OMP native RPC")
				default:
					return T("Terminal (PTY)")
				}
			}).Name(Tf("%s protocol", target))
		head = row(T("Protocol"), "", widget.Box(protoSelect).Width(fieldWidth))
	} else {
		protoBind := ggui.Bind(func(read ggui.Read) string {
			return m.agentRow(id).Protocol
		}, func(turn ggui.UI, mode string) {
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != id {
					continue
				}
				rows[i].Protocol = mode
				if mode != agentspec.ProtocolACP && strings.TrimSpace(rows[i].Command) == "" {
					if def, builtin := agentspec.Builtin[rows[i].Agent]; builtin {
						rows[i].Command = agentspec.JoinArgs(def)
					}
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		protoSelect := ui.Select(protoBind).Options([]string{agentspec.ProtocolPTY, agentspec.ProtocolACP}).Format(func(v string) string {
			if v == agentspec.ProtocolACP {
				return T("ACP (Agent Client Protocol)")
			}
			return T("Terminal (PTY)")
		}).Name(Tf("%s protocol", target))

		head = row(T("Protocol"), T("Its own screen in a terminal, or a chat over ACP."), widget.Box(protoSelect).Width(fieldWidth))
	}

	isACP := ggui.Derived(func(read ggui.Read) bool {
		return m.agentRow(id).Protocol == agentspec.ProtocolACP
	})
	acpDetails := ggui.View(isACP, func(show bool) ggui.Widget {
		if !show {
			return nil
		}

		transportBind := ggui.Bind(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		}, func(turn ggui.UI, v string) {
			t := normDraftACPTransport(v)
			rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
			for i := range rows {
				if rows[i].ID != id {
					continue
				}
				rows[i].ACPTransport = t
				if t == "" && strings.TrimSpace(rows[i].Command) == "" {
					if def, builtin := agentspec.Builtin[rows[i].Agent]; builtin {
						cmd := slices.Clone(def)
						if supportsOMPProtocol(rows[i].Agent) {
							cmd = agentspec.WithOMPACPSubcommand(cmd, true)
						}
						rows[i].Command = agentspec.JoinArgs(cmd)
					}
				}
				break
			}
			turn.Set(m.settings.AgentDraft, rows)
		})
		transportSelect := ui.Select(transportBind).Options([]string{
			"",
			agentspec.ACPTransportHTTP,
			agentspec.ACPTransportWS,
			agentspec.ACPTransportUnix,
			agentspec.ACPTransportUnixHTTP,
		}).Format(acpTransportOptionLabel).Name(Tf("%s acp transport", target))

		transportRow := row(T("ACP transport"), "", widget.Box(transportSelect).Width(fieldWidth))

		transportState := ggui.Derived(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		})
		endpointSection := ggui.View(transportState, func(t string) ggui.Widget {
			if t == "" {
				return nil
			}
			endpointField := stackedRow(
				T("ACP endpoint"),
				T("A URL or the path of a Unix socket. Never synced to other devices."),
				ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.ACPEndpoint })).
					Style(mono).Placeholder(acpEndpointPlaceholder(t)).Name(Tf("%s acp endpoint", target)),
			)
			cmdStatus := ggui.Reactive(func() ggui.Widget {
				d := m.agentRow(id)
				if strings.TrimSpace(d.Command) == "" {
					return widget.Padding(muted(widget.Text(T("Endpoint only — no local command will be started.")).Size(12)), 10, 16)
				}
				return widget.Box(widget.Row(
					widget.Expanded(muted(widget.Text(T("A local command is set. Clear it to connect endpoint-only.")).Size(12))),
					ui.Button(T("Endpoint only (clear command)"), func(turn ggui.UI) {
						rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
						for i := range rows {
							if rows[i].ID == id {
								rows[i].Command = ""
								break
							}
						}
						turn.Set(m.settings.AgentDraft, rows)
					}).Outline().Name(Tf("%s clear command", target)),
				).Gap(8).Align(widget.AlignCenter)).Pad(8, 16)
			})
			return ruled(endpointField, cmdStatus)
		})

		verBind := agentField(m, id, func(d *agentDraft) *string { return &d.ACPVersion })
		verSelect := ui.Select(verBind).Options([]string{"", agentspec.ACPVersion2, agentspec.ACPVersion1}).Format(func(v string) string {
			switch v {
			case agentspec.ACPVersion2:
				return T("ACP v2")
			case agentspec.ACPVersion1:
				return T("ACP v1")
			default:
				return T("Auto (v2 → v1)")
			}
		}).Name(Tf("%s acp version", target))

		return ruled(
			transportRow,
			endpointSection,
			row(T("ACP version"), T("Auto tries v2, then v1."), widget.Box(verSelect).Width(fieldWidth)),
			row(T("Allow client file access (v1)"), T("Read and write files in the workspace, as your rules allow."),
				ui.Switch(agentField(m, id, func(d *agentDraft) *bool { return &d.ACPAllowFS }), "").Name(Tf("%s acp allow fs", target))),
			row(T("Allow client terminals (v1)"), T("Run commands in the session's sandbox, as your rules allow."),
				ui.Switch(agentField(m, id, func(d *agentDraft) *bool { return &d.ACPAllowTerminal }), "").Name(Tf("%s acp allow terminal", target))),
			row(T("ACP auth method"), T("The ID of one the agent offers."),
				widget.Box(ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.ACPAuthMethod })).
					Style(mono).Placeholder(T("Optional")).Name(Tf("%s acp auth method", target))).Width(fieldWidth)),
		)
	})

	return ruled(head, acpDetails)
}

// sandboxOptionLabel names a Sandbox choice.
func sandboxOptionLabel(mode string) string {
	switch mode {
	case "", agentspec.SandboxOff:
		return T("Off")
	case agentspec.SandboxWorkspace:
		return T("Workspace")
	case agentspec.SandboxWorkspaceSSH:
		return T("Workspace with SSH agent")
	default:
		return mode
	}
}

// sandboxSection chooses the OS sandbox sessions run in.
func sandboxSection(m *model, id int, target string, isProfile bool) ggui.Widget {
	options := []string{"", agentspec.SandboxWorkspace, agentspec.SandboxWorkspaceSSH}
	if isProfile {
		options = append(options, agentspec.SandboxOff)
	}
	bind := agentField(m, id, func(d *agentDraft) *string { return &d.Sandbox })
	if v := signal.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := m.unsetChoice(id, sandboxOptionLabel(""), func(a agentDraft) string { return sandboxOptionLabel(a.Sandbox) }, func(unset string) ggui.Widget {
		return ui.Select(bind).Options(options).Format(func(s string) string {
			return pick(s == "", unset, sandboxOptionLabel(s))
		}).Name(Tf("%s sandbox", target))
	})
	unconfinable := ggui.Derived(func(read ggui.Read) bool {
		return draftSandboxUnconfinable(read.Get(m.settings.AgentDraft), id, isProfile)
	})
	warnBanner := ggui.View(unconfinable, func(show bool) ggui.Widget {
		if !show {
			return nil
		}
		return widget.Padding(widget.Row(
			icon("shield-alert").Size(14).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(T("A sandbox cannot confine an endpoint-only ACP agent because Mako does not start a local process for it. Choose Off or add a local command.")).Size(12).Color(skin.DotWaiting)),
		).Gap(8).Align(widget.AlignStart), 10, 16)
	})
	return ruled(
		row(T("Workspace sandbox"), T("It writes only to its project. With the SSH agent it can also push over SSH, outside the sandbox. macOS only."),
			widget.Box(choose).Width(fieldWidth)),
		warnBanner,
	)
}

func mcpModeOptionLabel(mode string) string {
	switch mode {
	case "":
		return T("Global")
	case agentspec.MCPModeTools:
		return T("Tools")
	case agentspec.MCPModeHybrid:
		return T("Hybrid")
	case agentspec.MCPModeCode:
		return T("Code")
	default:
		return mode
	}
}

func mcpModeSection(m *model, id int, target string, isProfile bool) ggui.Widget {
	options := []string{"", agentspec.MCPModeTools, agentspec.MCPModeHybrid, agentspec.MCPModeCode}
	bind := agentField(m, id, func(d *agentDraft) *string { return &d.MCPMode })
	if v := signal.Peek(bind); v != "" && !slices.Contains(options, v) {
		options = append(options, v)
	}
	choose := m.unsetChoice(id, mcpModeOptionLabel(""), func(a agentDraft) string {
		return pick(a.MCPMode == "", "", mcpModeOptionLabel(a.MCPMode))
	}, func(unset string) ggui.Widget {
		return segmented(ui.ToggleGroup(bind).Options(options).Format(func(s string) string {
			return pick(s == "", unset, mcpModeOptionLabel(s))
		}).Name(Tf("%s MCP mode", target)))
	})
	return row(T("Mako tools"), T("How it is offered them: one by one, or as scripts in Code Mode, for fewer tokens."), choose)
}

// executionSwitches lets agents and meta prompts run an agent or profile.
func executionSwitches(m *model, id int, target string, isProfile bool) ggui.Widget {
	return ruled(
		row(T("Agents may start it"), T("To hand work to it."), boolSettingControl(m, id, Tf("%s allow agent spawning", target), isProfile, true,
			func(d *agentDraft) *string { return &d.AllowAgent })),
		row(T("Meta prompts may start it"), T("From their scripts."), boolSettingControl(m, id, Tf("%s allow meta prompts", target), isProfile, true,
			func(d *agentDraft) *string { return &d.AllowMetaPrompt })),
	)
}

// mcpServerIDs are the MCP servers this node has: the built-in mako server,
// installed extensions' servers, and those configured with a command, sorted.
func (m *model) mcpServerIDs() []string {
	ids := []string{"mako"}
	for _, e := range signal.Get(m.ext.Installed) {
		ids = append(ids, e.ContextServerIDs()...)
	}
	for id, s := range signal.Get(m.ext.MCPServers) {
		if s.Command != nil && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// profileServers chooses the MCP servers a profile's sessions get: every
// one enabled, or those ticked. It shows only when there are servers.
func profileServers(m *model, id int, name string) ggui.Widget {
	draft := func() agentDraft {
		for _, r := range signal.Peek(m.settings.AgentDraft) {
			if r.ID == id {
				return r
			}
		}
		return agentDraft{}
	}
	update := func(f func(*agentDraft)) {
		rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
		for i := range rows {
			if rows[i].ID == id {
				f(&rows[i])
			}
		}
		signal.Set(m.settings.AgentDraft, rows)
	}
	return ggui.Reactive(func() ggui.Widget {
		signal.Get(m.settings.AgentDraft)
		d := draft()
		ids := m.mcpServerIDs()
		picked := lines(d.Servers)
		for _, p := range picked { // one since removed stays, to untick
			if !slices.Contains(ids, p) {
				ids = append(ids, p)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		pick := ggui.Bind(func(read ggui.Read) bool { return draft().PickServers }, func(turn ggui.UI, v bool) {
			update(func(d *agentDraft) {
				d.PickServers = v
				if v && d.Servers == "" { // start from what it gets now
					var on []string
					servers := signal.Peek(m.ext.MCPServers)
					for _, s := range m.mcpServerIDs() {
						if servers[s].On() {
							on = append(on, s)
						}
					}
					d.Servers = strings.Join(on, "\n")
				}
			})
		})
		hint := T("Every MCP server enabled for this node.")
		if d.PickServers {
			hint = T("Only the servers ticked, even one turned off for the node.")
		}
		rows := []ggui.Widget{row(T("Choose its MCP servers"), hint, ui.Switch(pick, "").Name(Tf("%s chooses its MCP servers", name)))}
		if d.PickServers {
			boxes := make([]ggui.Widget, 0, len(ids))
			for _, s := range ids {
				on := ggui.Bind(func(read ggui.Read) bool { return slices.Contains(lines(draft().Servers), s) }, func(turn ggui.UI, v bool) {
					update(func(d *agentDraft) {
						cur := slices.DeleteFunc(lines(d.Servers), func(x string) bool { return x == s })
						if v {
							cur = append(cur, s)
							slices.Sort(cur)
						}
						d.Servers = strings.Join(cur, "\n")
					})
				})
				boxes = append(boxes, ui.Checkbox(on, s))
			}
			rows = append(rows, widget.Padding(widget.Column(boxes...).Gap(8).Stretch(), 12, 16))
		}
		return ruled(rows...)
	})
}

// permissionOptionLabel names a startup permission, YOLO among them.
func permissionOptionLabel(mode string) string {
	switch mode {
	case "", agentspec.PermissionDefault:
		return T("The agent's default")
	case "manual":
		return T("Ask first")
	case agentspec.PermissionYOLO:
		return T("YOLO")
	default:
		return modeLabel(mode)
	}
}

func fastOptionLabel(mode string) string {
	switch mode {
	case "on":
		return T("On")
	case "off":
		return T("Off")
	default:
		return mode
	}
}
