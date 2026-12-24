package gui

import (
	"math"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The settings' pages on devices: the others, this computer, what they
// share, and the network between them.

func hostField(m *model, f func(*hostDraft) *string) ggui.Binding[string] {
	return m.settings.Host.Field(f)
}

func hostSwitch(m *model, name string, f func(*hostDraft) *bool) ggui.Widget {
	return ui.Switch(m.settings.Host.Field(f), "").Name(name)
}

// saveBar is the foot of the settings while the draft of config.json holds
// anything to save, or something is to be said of the last save. It is under
// every page, since the draft is one, whichever page edited it.
func saveBar(m *model) ggui.Widget {
	// The saved configuration is no signal; reading the note, which every
	// save and revert writes, keeps the comparison current.
	dirty := ggui.Derived(func(read ggui.Read) bool {
		_ = read.Get(m.settings.HostNote)
		_ = read.Get(m.settings.HostSaves)
		return m.settings.dirty(read.Get(m.settings.Host), read.Get(m.settings.AgentDraft))
	})
	shown := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(dirty) || read.Get(m.settings.HostNote) != ""
	})
	return ggui.If(shown, func() ggui.Widget {
		note := ggui.View(m.settings.HostNote, func(s string) ggui.Widget {
			if s == "" {
				return muted(widget.Text(T("Not saved yet. Agents and the shell change for the next session, the rest when the daemon restarts.")).Size(12.5))
			}
			return widget.Text(s).Size(12.5).Color(skin.AccentBright)
		})
		restart := ggui.Derived(func(read ggui.Read) bool {
			return !read.Get(dirty) && canControlExternal(read.Get(m.settings.DaemonState)) && m.sessions.conn().OK
		})
		buttons := ggui.If(dirty, func() ggui.Widget {
			return widget.Row(
				ui.Button(T("Revert"), signal.Action(m.revertHost)).Outline(),
				ui.Button(T("Save"), signal.Action(m.saveHost)),
			).Gap(8)
		}).Else(func() ggui.Widget {
			return iconButton("x", T("Dismiss"), func() { signal.Set(m.settings.HostNote, "") })
		})
		bar := widget.Row(
			widget.Expanded(note),
			ggui.If(restart, func() ggui.Widget {
				return ui.Button(T("Restart daemon"), signal.Action(m.restartLocalDaemon)).Outline()
			}),
			buttons,
		).Gap(8).Align(widget.AlignCenter)
		return widget.Column(hline(), widget.Box(bar).Pad(10, 24).Fill(skin.Surface1)).Stretch()
	})
}

// Your devices ----------------------------------------------------------------

// deviceSettings is the other devices: those asking to use this one, the
// computers and servers this one uses, and who it lets in.
func deviceSettings(m *model) ggui.Widget {
	computers := ggui.View(m.sessions.Nodes, func(nodes []*protocol.Node) ggui.Widget {
		mesh := make([]*protocol.Node, 0, len(nodes))
		for _, n := range nodes {
			if n.GetSource() != "ssh" {
				mesh = append(mesh, n)
			}
		}
		return nodeList(m, mesh)
	})
	return page(
		requestsSection(m),
		accessNote(m),
		section(T("Computers"), computers),
		sshHostsSection(m),
		letInSections(m),
	)
}

// This computer ---------------------------------------------------------------

// computerSettings is this computer: its daemon, what others know it by, and
// the daemon's log.
func computerSettings(m *model) ggui.Widget {
	return page(
		twoColumns(
			[]ggui.Widget{daemonSection(m), identitySection(m)},
			[]int{0},
			[]int{1},
		),
		daemonLogSection(m),
	)
}

func daemonSection(m *model) ggui.Widget {
	mode := ui.ToggleGroup(signal.Bind(
		func() string { return signal.Get(m.Prefs).DaemonMode },
		m.setDaemonMode,
	)).Options([]string{"auto", "external"}).
		Format(func(s string) string { return T(daemonModeLabels[s]) }).Name(T("Daemon mode"))
	socket := prefField(m, func(p *prefs) *string { return &p.Daemon })
	return section(T("Daemon"), card(
		daemonStatus(m),
		row(T("Run the daemon"), T("Auto uses a daemon that is already running and otherwise starts one in the background, which keeps its sessions running after the app quits."), mode),
		row(T("External daemon"), T("The socket of the makod to use when the daemon does not run in the app. Empty is this machine's; it relays to the rest of the mesh."),
			widget.Box(ui.TextField(socket).Placeholder("daemon.sock").Name(T("External daemon"))).Width(220)),
	))
}

// daemonStatus is the daemon's state, and the buttons that start and stop it.
func daemonStatus(m *model) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		s := signal.Get(m.settings.DaemonState)
		conn := m.sessions.conn()
		localExt := canControlExternal(s)
		var title, hint string
		state := skin.DotRunning
		switch {
		case s.Starting:
			title, state = T("Starting…"), skin.DotWaiting
		case s.Mode == "external" && (s.Stopped || (localExt && !conn.OK)):
			title, state = T("Stopped"), skin.DotDown
			hint = s.Addr
		case s.Mode == "external" && !conn.OK:
			title, state = T("Not connected"), skin.DotDown
			hint = joinNonEmpty(s.Addr, conn.Err)
		case s.Mode == "external":
			title = Tf("Connected to %s", conn.Self.GetName())
			hint = Tf("%s. Sessions keep running after the app quits.", s.Addr)
		default:
			title, state = T("Looking for a daemon…"), skin.DotWaiting
		}
		if s.Err != "" {
			state = skin.DotDown
			hint = s.Err
		}
		text := []ggui.Widget{widget.Row(dot(state), widget.Text(title).Size(13.5)).Gap(8)}
		if hint != "" {
			text = append(text, widget.Box(muted(widget.Text(hint).Size(12))).Pad(0, 0, 0, 15))
		}
		var actions ggui.Widget = widget.EmptyBox()
		if localExt && !s.Starting {
			if conn.OK && !s.Stopped {
				actions = widget.Row(
					ui.Button(T("Restart"), signal.Action(m.restartExternal)).Outline(),
					ui.Button(T("Stop"), signal.Action(m.guardStop)).Outline(),
				).Gap(8)
			} else {
				actions = ui.Button(T("Start"), signal.Action(m.startExternal))
			}
		}
		return widget.Box(widget.Row(widget.Expanded(widget.Column(text...).Gap(4).Stretch()), actions).Gap(16)).Pad(14, 16)
	})
}

// identitySection is what other devices know this computer by.
func identitySection(m *model) ggui.Widget {
	addresses := ggui.View(m.sessions.Conn, func(c connState) ggui.Widget {
		if addrs := c.Self.DialAddrs(); len(addrs) > 0 {
			return widget.Text(strings.Join(addrs, "\n")).Size(12).Color(skin.Muted).Selectable()
		}
		if p2pErr := strings.TrimSpace(c.Self.GetP2PError()); p2pErr != "" {
			return widget.Column(
				widget.Text(T("IVNP failed to start")).Size(12).Color(uitheme.Destructive),
				widget.Text(p2pErr).Size(11.5).Color(skin.Muted).Selectable(),
			).Gap(4)
		}
		return widget.Text(T("Not on IVNP")).Size(12).Color(skin.Muted).Selectable()
	})
	return section(T("Identity"),
		card(
			row(T("Name"), T("How this computer appears to the others."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Name })).Name(T("Computer name"))).Width(240)),
			stackedRow(T("Addresses"), T("Share the .b32.i2p address or a host:port for another device to connect to this one."), addresses),
			row(T("ID"), T("Generated once; the devices tell each other apart by it."),
				widget.Text(m.cfg.NodeID).Size(12).Color(skin.Muted).Selectable()),
		),
		keysCard(m),
	)
}

// daemonLogSection is the end of the local daemon's log, read while it shows.
func daemonLogSection(m *model) ggui.Widget {
	shown := ggui.Map(m.settings.DaemonState, func(s daemonState) bool { return canControlExternal(s) })
	logPath, _ := daemonctl.LogPath("")
	return ggui.If(shown, func() ggui.Widget {
		signal.Effect(func(read ggui.Read) ggui.Cleanup {
			if m.daemonLog.watch() {
				m.tailDaemonLogAsync()
			}
			return m.daemonLog.unwatch
		})
		hasLogs := ggui.Map(m.settings.DaemonLog, func(lines []string) bool { return len(lines) > 0 })
		logLines := keyedDaemonLog(m.settings.DaemonLog)
		mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5, Color: skin.Muted}
		logs := ggui.If(hasLogs, func() ggui.Widget {
			return widget.LinesKeyed(logLines, func(l daemonLogLine) int { return l.seq }, func(l daemonLogLine) []widget.TextSpan {
				return []widget.TextSpan{widget.Span(l.text)}
			}).Style(mono).Wrap(true)
		}).Else(func() ggui.Widget {
			return muted(widget.Text(T("Nothing logged yet.")).Size(12))
		})
		rows := []ggui.Widget{
			widget.Box(skin.Scroll(widget.Padding(logs, 12, 4, 12, 14)).FollowEnd().Gutter()).
				Height(320).Fill(skin.Surface1).Border(1, skin.Border).Radius(10),
		}
		if logPath != "" {
			rows = append(rows, widget.Text(logPath).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.ExtraMuted).Selectable())
		}
		return section(T("Log"), rows...)
	})
}

type daemonLogLine struct {
	seq  int
	text string
}

// keyedDaemonLog assigns monotonic sequence IDs to the sliding tail of daemon
// log lines so widget.LinesKeyed keeps selections pinned to the same log lines
// as older lines roll off the front, and safely distinguishes duplicate lines.
func keyedDaemonLog(src ggui.Readable[[]string]) ggui.Readable[[]daemonLogLine] {
	var prev []daemonLogLine
	nextSeq := 0
	return ggui.Derived(func(read ggui.Read) []daemonLogLine {
		lines := read.Get(src)
		if len(lines) == 0 {
			prev = nil
			return nil
		}
		if len(prev) > 0 {
			for drop := max(0, len(prev)-len(lines)); drop < len(prev); drop++ {
				n := len(prev) - drop
				match := true
				for i := range n {
					if prev[drop+i].text != lines[i] {
						match = false
						break
					}
				}
				if match {
					out := make([]daemonLogLine, len(lines))
					copy(out, prev[drop:])
					for i := n; i < len(lines); i++ {
						out[i] = daemonLogLine{seq: nextSeq, text: lines[i]}
						nextSeq++
					}
					prev = out
					return out
				}
			}
		}
		out := make([]daemonLogLine, len(lines))
		for i, text := range lines {
			out[i] = daemonLogLine{seq: nextSeq, text: text}
			nextSeq++
		}
		prev = out
		return out
	})
}

// Sync ------------------------------------------------------------------------

// syncSettings is what this computer shares with the devices it trusts both
// ways: the workspace, and with it the plugins and the agents.
func syncSettings(m *model) ggui.Widget {
	off := ggui.Not(m.settings.WorkspaceSync)
	return page(card(
		row(T("Sync with trusted devices"), T("Share the spaces, projects, pins, tabs and panes with the devices that let this one in and that it lets in. Off, this computer keeps its own."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.WorkspaceSync), m.setWorkspaceSync), "").Name(T("Sync with trusted devices"))),
		row(T("Plugins and their settings"), T("The registries, the plugins installed from them, which are on, and their settings. Permissions and secrets stay on each device."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.PluginSync), m.setPluginSync), "").Name(T("Plugins and their settings")).BindDisabled(off)),
		row(T("Agent profiles, MCP servers, skills and meta prompts"), T("What each agent starts with, and the prompts and skills you changed. Environment variables stay on each device."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.AgentSync), m.setAgentSync), "").Name(T("Agent profiles, MCP servers, skills and meta prompts")).BindDisabled(off)),
	))
}

// syncLink is a line on a page whose settings other devices may share,
// leading to where that is chosen.
func syncLink(m *model, synced ggui.Readable[bool]) ggui.Widget {
	on := ggui.Derived(func(read ggui.Read) bool { return read.Get(m.settings.WorkspaceSync) && read.Get(synced) })
	return ggui.View(on, func(on bool) ggui.Widget {
		return widget.Row(
			icon("refresh-cw").Size(13).Color(skin.ExtraMuted),
			muted(widget.Text(pick(on, T("Shared with your trusted devices."), T("Kept on this computer."))).Size(12.5)),
			ui.Button(T("Change in Sync"), func(ggui.UI) { m.settings.show("sync", "") }).Ghost().Pad(2, 6).Radius(5),
		).Gap(7).Align(widget.AlignCenter)
	})
}

// Network ---------------------------------------------------------------------

func networkSettings(m *model) ggui.Widget {
	return page(
		twoColumns(
			[]ggui.Widget{connectSection(m), discoverySection(m), meshSection(m)},
			[]int{0, 1},
			[]int{2},
		),
	)
}

// connectSection is how the daemon reaches the other devices, over IVNP.
func connectSection(m *model) ggui.Widget {
	participation := ggui.Bind(
		func(read ggui.Read) float64 { return float64(read.Get(m.settings.Host).Participation) },
		func(turn ggui.UI, v float64) {
			d := turn.Peek(m.settings.Host)
			d.Participation = max(0, min(len(participationLevels)-1, int(math.Round(v))))
			turn.Set(m.settings.Host, d)
		},
	)
	level := func(d hostDraft) ggui.Widget {
		label := T("Light")
		switch d.Participation {
		case 0:
			label = T("Off")
		case 2:
			label = T("Warm")
		case 3:
			label = T("Contributor")
		}
		return muted(widget.Text(label).Size(12.5))
	}
	return section(T("Connecting"), card(
		row(T("Link over IVNP"), T("Daemons link to each other over IVNP (LAN direct, IVNP overlay, optional I2P fallback, and an optional dedicated mesh) and let in those whose keys they have (Settings ▸ Your devices). Off, this computer connects to no other."),
			hostSwitch(m, T("Link over IVNP"), func(d *hostDraft) *bool { return &d.P2P })),
		row(T("Local LAN direct mode"), T("Connect directly to peers on the same local network or Tailscale without leaving the LAN."),
			hostSwitch(m, T("Local LAN direct mode"), func(d *hostDraft) *bool { return &d.LAN })),
		row(T("Public I2P fallback"), T("Use the public I2P network as an automatic fallback when LAN and IVNP overlay paths are unavailable."),
			hostSwitch(m, T("Public I2P fallback"), func(d *hostDraft) *bool { return &d.I2PFallback })),
		row(T("Relayed-only mode"), T("Always route overlay traffic through 1-hop IVNP tunnels and disable direct 0-hop paths and LAN roaming."),
			hostSwitch(m, T("Relayed-only mode"), func(d *hostDraft) *bool { return &d.RelayedOnly })),
		row(T("Network participation"), T("How much this node contributes to the IVNP overlay: Off (no transit), Light (bounded transit), Warm (transit), or Contributor (transit and floodfill)."),
			widget.Row(
				widget.Box(ui.Slider(participation, 0, 3).Step(1).Name(T("Network participation"))).Width(150),
				widget.Box(ggui.View(m.settings.Host, level)).Width(84),
			).Gap(10)),
		row(T("Listen address"), T("Where other daemons reach this one over IVNP, as host:port. Empty binds LAN on port 4243 and uses a random overlay port."),
			widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Listen })).Placeholder(":4243").Name(T("Listen address"))).Width(200)),
	))
}

// discoverySection is how the daemon finds devices no one named.
func discoverySection(m *model) ggui.Widget {
	return section(T("Finding devices"), card(
		row(T("Bonjour (mDNS)"), T("Find daemons on the same local network."),
			hostSwitch(m, T("Bonjour"), func(d *hostDraft) *bool { return &d.MDNS })),
		row(T("Tailscale"), T("Probe the machines on your tailnet by their MagicDNS names."),
			hostSwitch(m, T("Tailscale"), func(d *hostDraft) *bool { return &d.Tailscale })),
		stackedRow(T("Tailnet hosts"), T("MagicDNS names to probe, one per line. Empty asks the tailscale CLI."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.TailnetHosts })).Multiline().Lines(3).Name(T("Tailnet hosts"))),
		stackedRow(T("Peers"), T("Addresses always dialed, one per line: an IVNP .b32.i2p address, host, or host:port."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Peers })).Multiline().Lines(4).Name(T("Peers"))),
	))
}
