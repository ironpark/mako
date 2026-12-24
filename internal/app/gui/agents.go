package gui

import (
	"fmt"
	"image/color"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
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
	mcpDisabled := ggui.Derived(func(read ggui.Read) bool {
		return !read.Get(m.ext.MCPServers)["mako"].On()
	})
	return card(
		row(
			T("Built-in Mako MCP"),
			T("Give supported agents built-in tools to spawn teammates, exchange messages, show UI blocks and propose layouts. Changes apply immediately to running sessions unless a profile overrides MCP servers."),
			ui.Switch(on, "").Name(T("Built-in Mako MCP")),
		),
		row(
			T("Built-in Mako MCP mode"),
			T("Choose whether Mako exposes discrete MCP tools, both discrete tools and QuickJS Code Mode (hybrid), or only Code Mode (search_mako_api + run_mako_script) for lower token overhead and scripted multi-step workflows."),
			ui.Select(modeBind).Options(agentMCPModeOptions).Format(agentMCPModeLabel).Name(T("Built-in Mako MCP mode")).
				BindDisabled(mcpDisabled),
		),
	)
}

// agentEntry is an agent's row of the draft and its profiles' after it.
// compactField is a field under its label, its hint as the label's
// tooltip, for the list's unfolded agent.
func compactField(label, hint string, field ggui.Widget) ggui.Widget {
	return widget.Column(
		ui.Tooltip(widget.Text(label).Size(12).Color(skin.Muted), hint),
		field,
	).Gap(4).Stretch()
}

// advancedOptionsSection collapses Flags (with Append/Overwrite mode on
// profiles) and Environment behind a compact disclosure toggle.
func advancedOptionsSection(m *model, rowDraft agentDraft, target string, mono ggui.TextStyle, isProfile, showCommand bool, openMap *ggui.StateValue[map[int]bool]) ggui.Widget {
	id := rowDraft.ID
	var isOpen ggui.Readable[bool]
	var toggle func()
	if openMap != nil {
		isOpen = ggui.Map(openMap, func(cur map[int]bool) bool { return cur[id] })
		toggle = func() {
			next := maps.Clone(signal.Peek(openMap))
			if next == nil {
				next = map[int]bool{}
			}
			next[id] = !next[id]
			signal.Set(openMap, next)
		}
	} else {
		local := ggui.State(false)
		isOpen = local
		toggle = func() { signal.Set(local, !signal.Peek(local)) }
	}

	summary := ggui.Reactive(func() ggui.Widget {
		d := m.agentRow(id)
		var parts []string
		if isProfile && d.ReplaceArgs {
			parts = append(parts, Tf("Flags (%s)", T("Overwrite")))
		} else if strings.TrimSpace(d.Args) != "" {
			parts = append(parts, T("Flags"))
		}
		if strings.TrimSpace(d.Env) != "" {
			parts = append(parts, T("Environment"))
		}
		if len(parts) == 0 {
			return widget.EmptyBox()
		}
		return widget.Text(strings.Join(parts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()
	})

	head := ui.ButtonWith(widget.Row(
		icon("sliders-horizontal").Size(13).Color(skin.Muted),
		widget.Text(T("Advanced")).Size(12.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(summary),
		chevron(isOpen, 13, skin.ExtraMuted),
	).Gap(8).Align(widget.AlignCenter), signal.Action(toggle)).Ghost().Pad(9, 12).Radius(8).Name(Tf("%s advanced options", target))

	body := reveal(isOpen, func() ggui.Widget {
		var fields []ggui.Widget
		if !isProfile {
			cmdMode := ggui.Derived(func(read ggui.Read) string {
				d := m.agentRow(id)
				if d.Protocol == agentspec.ProtocolACP && normDraftACPTransport(d.ACPTransport) != "" {
					return "optional"
				}
				if showCommand {
					return "required"
				}
				return "hidden"
			})
			fields = append(fields, ggui.View(cmdMode, func(mode string) ggui.Widget {
				switch mode {
				case "optional":
					return compactField(
						T("Command"),
						T("Optional — leave empty to connect to an already-running endpoint."),
						ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Command })).
							Style(mono).Placeholder(T("Endpoint only (leave empty)")).Name(Tf("%s command", target)),
					)
				case "required":
					return compactField(
						T("Command"),
						T("The program and any arguments it always needs."),
						ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Command })).
							Style(mono).Name(Tf("%s command", target)),
					)
				default:
					return widget.EmptyBox()
				}
			}))
		}

		flagsInput := ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Args })).
			Style(mono).Placeholder("--flag value").Name(Tf("%s flags", target))
		if isProfile {
			flagsMode := ggui.Bind(func(read ggui.Read) string {
				if m.agentRow(id).ReplaceArgs {
					return "overwrite"
				}
				return "append"
			}, func(turn ggui.UI, v string) {
				rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
				for i := range rows {
					if rows[i].ID == id {
						rows[i].ReplaceArgs = v == "overwrite"
					}
				}
				turn.Set(m.settings.AgentDraft, rows)
			})
			modeToggle := ui.ToggleGroup(flagsMode).Options([]string{"append", "overwrite"}).
				Format(func(v string) string {
					if v == "overwrite" {
						return T("Overwrite")
					}
					return T("Append")
				}).Name(Tf("%s flags mode", target))
			flagsHint := ggui.Reactive(func() ggui.Widget {
				hint := T("Added after the agent's own.")
				if m.agentRow(id).ReplaceArgs {
					hint = T("Replaces the agent's base flags instead of appending to them.")
				}
				return muted(widget.Text(hint).Size(11.5))
			})
			fields = append(fields, widget.Column(
				widget.Row(
					widget.Text(T("Flags")).Size(12).Color(skin.Muted),
					widget.Spacer(),
					modeToggle,
				).Gap(8).Align(widget.AlignCenter),
				flagsInput,
				flagsHint,
			).Gap(5).Stretch())
		} else {
			fields = append(fields, compactField(T("Flags"), T("Added to every session of it, before a profile's. Quote as in a shell."), flagsInput))
		}

		envHint := T("One per line as NAME=value, added to the daemon's. $NAME, ${NAME} and a leading ~ expand when a session starts; $$ is a $.")
		if isProfile {
			envHint = T("NAME=value lines over the agent's own, which $NAME reads.")
		}
		fields = append(fields, compactField(T("Environment"), envHint,
			ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.Env })).
				Multiline().Lines(2).Style(mono).Name(Tf("%s environment", target))))

		return widget.Column(
			hline(),
			widget.Box(widget.Column(fields...).Gap(10).Stretch()).Pad(10, 12, 12, 12),
		).Stretch()
	})

	return widget.Box(widget.Column(widget.Box(head).Height(agentControlHeight+2*agentSettingPad), body).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8)
}

const (
	agentControlHeight = 40
	agentSettingPad    = 6
	agentOptionWidth   = 180
)

func agentSettingRow(items ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Row(items...).Gap(10).Align(widget.AlignCenter)).Height(agentControlHeight)
}

func agentSettingCard(rows ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Column(rows...).Gap(8).Stretch()).
		Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(agentSettingPad, 12)
}

func fastModeSection(m *model, id int, agentName, target string, isProfile bool) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), agentName)
		if caps&protocol.CapLaunchFastFlag == 0 {
			return nil
		}
		fastBind := agentField(m, id, func(d *agentDraft) *string { return &d.Fast })
		fastCtrl := ui.Select(fastBind).Options([]string{"", "on", "off"}).Format(func(s string) string {
			if s == "" {
				return m.unsetLabel(id, T("The agent's default"), func(a agentDraft) string { return pick(a.Fast == "", "", fastOptionLabel(a.Fast)) })
			}
			return fastOptionLabel(s)
		}).Name(Tf("%s fast mode", target))
		return agentSettingCard(widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Fast mode")).Size(12.5).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Start sessions with fast mode enabled or disabled, over the agent's default.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(fastCtrl).Width(200),
		).Gap(10).Align(widget.AlignCenter))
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
			}).Name(name)).Width(200)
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
		caps := draftAgentLaunchCaps(m.sessions.conn(), m.sessions.nodes(), signal.Get(m.settings.AgentDraft), agentName)
		hasCommitSig := caps&protocol.CapCommitSignature != 0
		hasAgentsMD := caps&protocol.CapAgentsMDFallback != 0
		hasAutoMemory := caps&protocol.CapAutoMemory != 0
		if !hasCommitSig && !hasAgentsMD && !hasAutoMemory {
			return nil
		}
		items := []ggui.Widget{
			widget.Text(T("Claude settings")).Size(12).Weight(ggui.WeightSemibold).Color(skin.Muted),
			hline(),
		}
		addRow := func(label, desc string, ctrl ggui.Widget) {
			items = append(items, widget.Row(
				widget.Expanded(widget.Column(
					widget.Text(label).Size(12.5).Weight(ggui.WeightMedium),
					muted(widget.Text(desc).Size(11.5)),
				).Gap(2).Stretch()),
				ctrl,
			).Gap(10).Align(widget.AlignCenter))
		}
		if hasCommitSig {
			desc := T("Include Claude's commit and PR attribution signatures (Co-Authored-By / Generated with Claude Code). Off by default.")
			if isProfile {
				desc = T("Include Claude's commit and PR attribution signatures (Co-Authored-By / Generated with Claude Code). Inherits from the agent by default.")
			}
			addRow(T("Commit signature"), desc, boolSettingControl(m, id, Tf("%s commit signature", target), isProfile, false,
				func(d *agentDraft) *string { return &d.ClaudeCommitSignature }))
		}
		if hasAgentsMD {
			desc := T("Read AGENTS.md as project instructions when no CLAUDE.md is present. On by default.")
			if isProfile {
				desc = T("Read AGENTS.md as project instructions when no CLAUDE.md is present. Inherits from the agent by default.")
			}
			addRow(T("AGENTS.md fallback"), desc, boolSettingControl(m, id, Tf("%s AGENTS.md fallback", target), isProfile, true,
				func(d *agentDraft) *string { return &d.ClaudeAgentsMDFallback }))
		}
		if hasAutoMemory {
			desc := T("Allow Claude to automatically save project memories across sessions. On by default.")
			if isProfile {
				desc = T("Allow Claude to automatically save project memories across sessions. Inherits from the agent by default.")
			}
			addRow(T("Auto memory"), desc, boolSettingControl(m, id, Tf("%s auto memory", target), isProfile, true,
				func(d *agentDraft) *string { return &d.ClaudeAutoMemory }))
		}
		return widget.Box(widget.Column(items...).Gap(8).Stretch()).
			Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(10, 12)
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
		label := T("Protocol")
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
		head = widget.Row(
			widget.Shrinkable(hintedLabel(label, T("Applies to new OMP sessions. Existing sessions keep their protocol."))),
			widget.Spacer(),
			widget.Box(protoSelect).Width(200),
		).Gap(10).Align(widget.AlignCenter)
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

		head = widget.Row(
			widget.Shrinkable(hintedLabel(T("Protocol"), T("How Mako talks to this agent: interactive terminal (PTY) or structured Agent Client Protocol (ACP) over stdio or an HTTP, WebSocket, or Unix endpoint."))),
			widget.Spacer(),
			widget.Box(protoSelect).Width(200),
		).Gap(10).Align(widget.AlignCenter)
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

		transportRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("ACP transport")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Connect over local stdio, or reach an HTTP, WebSocket, or Unix socket ACP endpoint.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(transportSelect).Width(184),
		).Gap(10).Align(widget.AlignCenter)

		transportState := ggui.Derived(func(read ggui.Read) string {
			return normDraftACPTransport(m.agentRow(id).ACPTransport)
		})
		endpointSection := ggui.View(transportState, func(t string) ggui.Widget {
			if t == "" {
				return nil
			}
			endpointField := compactField(
				T("ACP endpoint"),
				T("Target URL or Unix socket path. Stays local to this node and is not synced across nodes."),
				ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.ACPEndpoint })).
					Style(mono).Placeholder(acpEndpointPlaceholder(t)).Name(Tf("%s acp endpoint", target)),
			)
			cmdStatus := ggui.Reactive(func() ggui.Widget {
				d := m.agentRow(id)
				if strings.TrimSpace(d.Command) == "" {
					return muted(widget.Text(T("Endpoint only — no local command will be started.")).Size(11.5))
				}
				return widget.Row(
					widget.Expanded(muted(widget.Text(T("A local command is set. Clear it to connect endpoint-only.")).Size(11.5))),
					ui.Button(T("Endpoint only (clear command)"), func(turn ggui.UI) {
						rows := slices.Clone(turn.Peek(m.settings.AgentDraft))
						for i := range rows {
							if rows[i].ID == id {
								rows[i].Command = ""
								break
							}
						}
						turn.Set(m.settings.AgentDraft, rows)
					}).Ghost().Pad(4, 8).Radius(6).Name(Tf("%s clear command", target)),
				).Gap(8).Align(widget.AlignCenter)
			})
			return widget.Column(endpointField, cmdStatus).Gap(6).Stretch()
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

		verRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("ACP version")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Auto negotiates v2 and falls back to v1 automatically.")).Size(11.5)),
			).Gap(2).Stretch()),
			widget.Box(verSelect).Width(164),
		).Gap(10).Align(widget.AlignCenter)

		fsRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Allow client file access (v1)")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Handle ACP v1 fs/read_text_file and fs/write_text_file callbacks inside workspace roots, checked by Mako policies. Off by default.")).Size(11.5)),
			).Gap(2).Stretch()),
			ui.Switch(agentField(m, id, func(d *agentDraft) *bool { return &d.ACPAllowFS }), "").
				Name(Tf("%s acp allow fs", target)),
		).Gap(10).Align(widget.AlignCenter)

		termRow := widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Allow client terminals (v1)")).Size(12).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Handle ACP v1 terminal/* callbacks, wrapped in the session's workspace sandbox and checked by Mako policies. Off by default.")).Size(11.5)),
			).Gap(2).Stretch()),
			ui.Switch(agentField(m, id, func(d *agentDraft) *bool { return &d.ACPAllowTerminal }), "").
				Name(Tf("%s acp allow terminal", target)),
		).Gap(10).Align(widget.AlignCenter)

		authRow := compactField(
			T("ACP auth method"),
			T("Optional authentication method ID advertised by the ACP agent during initialization."),
			ui.TextField(agentField(m, id, func(d *agentDraft) *string { return &d.ACPAuthMethod })).
				Style(mono).Placeholder(T("Optional")).Name(Tf("%s acp auth method", target)),
		)

		return widget.Column(
			hline(),
			transportRow,
			endpointSection,
			hline(),
			verRow,
			hline(),
			fsRow,
			hline(),
			termRow,
			hline(),
			authRow,
		).Gap(8).Stretch()
	})

	return agentSettingCard(head, acpDetails)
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
		return widget.Box(widget.Row(
			icon("shield-alert").Size(14).Color(skin.DotWaiting),
			widget.Expanded(widget.Text(T("A sandbox cannot confine an endpoint-only ACP agent because Mako does not start a local process for it. Choose Off or add a local command.")).Size(11.5).Color(skin.DotWaiting)),
		).Gap(8).Align(widget.AlignStart)).Fill(skin.Surface1).Border(1, skin.DotWaiting).Radius(6).Pad(8, 10)
	})
	return agentSettingCard(
		agentSettingRow(
			widget.Shrinkable(hintedLabel(T("Workspace sandbox"), T("Run sessions in an OS sandbox that lets them write to their project but not to Mako's settings, git hooks, or agent settings, which would run code outside it. The agent keeps its own settings and sign-in for sandboxed sessions. With the SSH agent, sessions can also sign in to SSH hosts and push to git remotes over SSH, where what they run is outside the sandbox. A session keeps the sandbox it started in. macOS only: elsewhere, sandboxed sessions do not start."))),
			widget.Spacer(),
			widget.Box(choose).Width(240),
		),
		warnBanner,
	)
}

// dashedUnderlined paints a subtle dashed rule beneath its child, signaling
// that hovering the label reveals a tooltip explanation.
type dashedUnderlined struct {
	child    ggui.Widget
	color    color.Color
	resolved color.Color
	childSz  ggui.Size
}

func (d *dashedUnderlined) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	d.resolved = ggui.ResolveColor(d.color, env)
	const underPad = 2.0
	inner := c
	if inner.MaxH < math.Inf(1) {
		inner.MaxH = max(inner.MaxH-underPad, 0)
	}
	inner.MinH = max(inner.MinH-underPad, 0)
	d.childSz = ggui.MeasureWidget(d.child, inner, env)
	return c.Constrain(ggui.Sz(d.childSz.W, d.childSz.H+underPad))
}

func (d *dashedUnderlined) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(d.child, ggui.Rct(r.Origin, d.childSz))
	const (
		dash = 3.0
		gap  = 2.0
	)
	y := r.Origin.Y + r.Size.H - 1
	endX := r.Origin.X + min(d.childSz.W, r.Size.W)
	for x := r.Origin.X; x < endX; x += dash + gap {
		w := min(dash, endX-x)
		dst.FillRect(ggui.Rct(ggui.Pt(x, y), ggui.Sz(w, 1)), d.resolved)
	}
}

// hintedLabel renders a compact setting title with a subtle dashed underline
// whose full explanation appears on hover.
func hintedLabel(label, hint string) ggui.Widget {
	text := widget.Text(label).Size(12.5).Weight(ggui.WeightMedium).NoWrap()
	if hint == "" {
		return text
	}
	return ui.Tooltip(surface.Widget(&dashedUnderlined{child: text, color: skin.ExtraMuted}), hint)
}

func hintedLabelMuted(label, hint string) ggui.Widget {
	text := widget.Text(label).Size(12).Color(skin.Muted).NoWrap()
	if hint == "" {
		return text
	}
	return ui.Tooltip(surface.Widget(&dashedUnderlined{child: text, color: skin.ExtraMuted}), hint)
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
		return ui.ToggleGroup(bind).Options(options).Format(func(s string) string {
			return pick(s == "", unset, mcpModeOptionLabel(s))
		}).Name(Tf("%s MCP mode", target))
	})
	hint := T("Choose how Mako provides its built-in MCP tools to this agent's sessions. Global follows the global setting; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
	if isProfile {
		hint = T("Choose how Mako provides its built-in MCP tools to this profile's sessions. The first choice follows the agent's; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
	}
	return agentSettingCard(agentSettingRow(
		widget.Shrinkable(hintedLabel(T("Mako tools"), hint)),
		widget.Spacer(),
		choose,
	))
}

// executionSwitches lets agents and meta prompts run an agent or profile: an
// agent's two switches share a row, and a profile's choices take one each.
func executionSwitches(m *model, id int, target string, isProfile bool) ggui.Widget {
	title := func() ggui.Widget {
		return widget.Text(T("Allow execution")).Size(12.5).Weight(ggui.WeightMedium).NoWrap()
	}
	agentCtrl := boolSettingControl(m, id, Tf("%s allow agent spawning", target), isProfile, true,
		func(d *agentDraft) *string { return &d.AllowAgent })
	metaCtrl := boolSettingControl(m, id, Tf("%s allow meta prompts", target), isProfile, true,
		func(d *agentDraft) *string { return &d.AllowMetaPrompt })
	if isProfile {
		row := func(label, hint string, ctrl ggui.Widget) ggui.Widget {
			return agentSettingCard(agentSettingRow(title(), hintedLabelMuted(label, hint), widget.Spacer(), ctrl))
		}
		return widget.Column(
			row(T("Agents / Models"), T("Let AI models discover and spawn this profile via MCP. Inherits from the agent by default."), agentCtrl),
			row(T("Meta Prompts"), T("Let meta prompts execute this profile via mako.ask or mako.spawn. Inherits from the agent by default."), metaCtrl),
		).Gap(12).Stretch()
	}
	return agentSettingCard(agentSettingRow(
		title(),
		widget.Spacer(),
		widget.Row(
			hintedLabelMuted(T("Agents / Models"), T("Let AI models discover and spawn this agent's default configuration via MCP.")),
			agentCtrl,
		).Gap(8).Align(widget.AlignCenter),
		widget.Box(vline()).Height(16),
		widget.Row(
			hintedLabelMuted(T("Meta Prompts"), T("Let meta prompts execute this agent's default configuration via mako.ask or mako.spawn.")),
			metaCtrl,
		).Gap(8).Align(widget.AlignCenter),
	))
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
		rows := []ggui.Widget{agentSettingRow(
			widget.Expanded(hintedLabel(T("Choose its MCP servers"), hint)),
			ui.Switch(pick, "").Name(Tf("%s chooses its MCP servers", name)),
		)}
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
			rows = append(rows, widget.Column(boxes...).Gap(8).Stretch())
		}
		return agentSettingCard(rows...)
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
