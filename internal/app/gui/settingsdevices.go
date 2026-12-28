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
	return saveBarRounded(m, 0)
}

func saveBarRounded(m *model, bottomRight float64) ggui.Widget {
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
		box := widget.Box(bar).Pad(10, 24).Fill(skin.Surface1)
		if bottomRight > 0 {
			box = box.Corners(ggui.Corners{BottomRight: bottomRight})
		}
		return widget.Column(hline(), box).Stretch()
	})
}

// Your devices ----------------------------------------------------------------

// deviceSettings is the other devices: those asking to use this one, the
// computers and servers this one uses, and who it lets in.
func deviceSettings(m *model) ggui.Widget {
	list := ggui.Reactive(func() ggui.Widget {
		nodes := m.sessions.nodes()
		mesh := make([]*protocol.Node, 0, len(nodes))
		for _, n := range nodes {
			if n.GetSource() != "ssh" {
				mesh = append(mesh, n)
			}
		}
		return ruled(append(nodeRows(m, mesh), sshHostRows(m, nodes)...)...)
	})
	return page(
		requestsSection(m),
		accessNote(m),
		card(list, addDevice(m)),
		letInSection(m),
	)
}

// This computer ---------------------------------------------------------------

// computerSettings is this computer: its daemon and what other devices call
// it first, then what they tell it by, and how the daemon is run.
func computerSettings(m *model) ggui.Widget {
	return page(
		card(
			daemonStatus(m),
			row(T("Name"), T("What your other devices call it."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Name })).Name(T("Computer name"))).Width(fieldWidth)),
			row(T("Addresses"), T("Give one of these to another computer to connect it."), computerAddresses(m)),
		),
		identitySection(m),
		daemonSection(m),
		daemonLogSection(m),
	)
}

func daemonSection(m *model) ggui.Widget {
	mode := segmented(ui.ToggleGroup(signal.Bind(
		func() string { return signal.Get(m.Prefs).DaemonMode },
		m.setDaemonMode,
	)).Options([]string{"auto", "external"}).
		Format(func(s string) string { return T(daemonModeLabels[s]) }).Name(T("Daemon mode")))
	socket := prefField(m, func(p *prefs) *string { return &p.Daemon })
	external := ggui.Map(m.Prefs, func(p prefs) bool { return p.DaemonMode == "external" })
	return section(T("Daemon"), card(
		row(T("Run the daemon"), T("Auto uses the one running, or starts one that outlasts the app."), mode),
		rowsUnder(external, row(T("Socket"), T("Its socket. Empty is this computer's."),
			widget.Box(ui.TextField(socket).Placeholder("daemon.sock").Name(T("Socket"))).Width(fieldWidth))),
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
		return widget.Box(widget.Row(widget.Expanded(widget.Column(text...).Gap(3).Stretch()), actions).Gap(16).Align(widget.AlignCenter)).Pad(12, 16)
	})
}

// computerAddresses are where other devices reach this computer.
func computerAddresses(m *model) ggui.Widget {
	return ggui.View(m.sessions.Conn, func(c connState) ggui.Widget {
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
}

// identitySection is what other devices tell this computer by.
func identitySection(m *model) ggui.Widget {
	return section(T("Identity"),
		card(
			row(T("ID"), "",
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
	return page(section("", card(
		row(T("Sync with trusted devices"), T("Spaces, projects, pins, tabs and panes. Only devices that trust each other both ways."),
			ui.Switch(signal.Bind(signal.Getter(m.settings.WorkspaceSync), m.setWorkspaceSync), "").Name(T("Sync with trusted devices"))),
		rowsUnder(m.settings.WorkspaceSync,
			row(T("Add-ons and their settings"), "",
				ui.Switch(signal.Bind(signal.Getter(m.settings.PluginSync), m.setPluginSync), "").Name(T("Add-ons and their settings")).BindDisabled(off)),
			row(T("Agent profiles, MCP servers, skills and meta prompts"), "",
				ui.Switch(signal.Bind(signal.Getter(m.settings.AgentSync), m.setAgentSync), "").Name(T("Agent profiles, MCP servers, skills and meta prompts")).BindDisabled(off)),
		),
	), footnote(T("API keys, plugin permissions, secrets and environment variables never leave this computer."))))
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
	return page(connectSection(m), discoverySection(m), meshSection(m))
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
	linked := ggui.Map(m.settings.Host, func(d hostDraft) bool { return d.P2P })
	return card(
		row(T("Connect to other devices"), T("How your devices reach each other. Off, this computer works alone."),
			hostSwitch(m, T("Connect to other devices"), func(d *hostDraft) *bool { return &d.P2P })),
		rowsUnder(linked,
			row(T("Connect directly on the same network"), T("Devices on the same network or tailnet talk without leaving it."),
				hostSwitch(m, T("Connect directly on the same network"), func(d *hostDraft) *bool { return &d.LAN })),
			row(T("Fall back to public I2P"), T("When no faster path is available."),
				hostSwitch(m, T("Fall back to public I2P"), func(d *hostDraft) *bool { return &d.I2PFallback })),
			row(T("Relay everything"), T("Hides your address from the other side, and is slower."),
				hostSwitch(m, T("Relay everything"), func(d *hostDraft) *bool { return &d.RelayedOnly })),
			row(T("Help carry others' traffic"), T("How much of others' traffic this computer carries."),
				widget.Row(
					widget.Box(ui.Slider(participation, 0, 3).Step(1).Name(T("Help carry others' traffic"))).Width(150),
					widget.Box(ggui.View(m.settings.Host, level)).Width(84),
				).Gap(10)),
			row(T("Listen address"), T("Empty listens on port 4243 of the local network."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Listen })).Placeholder(":4243").Name(T("Listen address"))).Width(fieldWidth)),
		),
	)
}

// discoverySection is how the daemon finds devices no one named.
func discoverySection(m *model) ggui.Widget {
	tailnet := ggui.Map(m.settings.Host, func(d hostDraft) bool { return d.Tailscale })
	return section(T("Finding devices"), card(
		row(T("On this network (Bonjour)"), T("Devices on the same local network."),
			hostSwitch(m, T("Bonjour"), func(d *hostDraft) *bool { return &d.MDNS })),
		row(T("On your tailnet (Tailscale)"), T("The machines on your tailnet, by their MagicDNS names."),
			hostSwitch(m, T("On your tailnet (Tailscale)"), func(d *hostDraft) *bool { return &d.Tailscale })),
		rowsUnder(tailnet, stackedRow(T("Only these tailnet hosts"), T("Only these names, one per line. Empty asks the tailscale CLI."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.TailnetHosts })).Multiline().Lines(2).Name(T("Only these tailnet hosts")))),
		stackedRow(T("Always connect to"), T("Always connected to. One address per line: .b32.i2p, a host, or host:port."),
			ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.Peers })).Multiline().Lines(2).Name(T("Always connect to"))),
	))
}
