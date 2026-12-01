package gui

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agentspec"
	"github.com/ironpark/mako/internal/config"
)

var participationLevels = []string{
	config.ParticipationOff,
	config.ParticipationLight,
	config.ParticipationWarm,
	config.ParticipationContributor,
}

func participationIndex(mode string) int {
	switch mode {
	case config.ParticipationOff:
		return 0
	case config.ParticipationWarm:
		return 2
	case config.ParticipationContributor:
		return 3
	default:
		return 1
	}
}

func participationName(idx int) string {
	if idx < 0 || idx >= len(participationLevels) {
		return config.ParticipationLight
	}
	return participationLevels[idx]
}

// hostDraft is the settings page's copy of this node's daemon configuration
// (config.json). Lists are edited as text, one entry per line, so the struct
// stays comparable and a field edit is one signal write. The agents have a
// draft of their own, agentDraft rows.
type hostDraft struct {
	Name, Listen, SSHKey string
	MDNS, Tailscale      bool
	TailnetHosts, Peers  string // one per line
	P2P                  bool
	LAN, I2PFallback     bool
	RelayedOnly          bool
	Participation        int // 0=off, 1=light, 2=warm, 3=contributor
	// The shell's program and flags as command lines, and its environment
	// as NAME=value lines.
	ShellCommand, ShellArgs, ShellEnv string
}

func draftFrom(cfg *config.Config) hostDraft {
	return hostDraft{
		Name: cfg.Name, Listen: cfg.P2P.Listen, SSHKey: cfg.SSHKey,
		MDNS: cfg.Discovery.MDNS, Tailscale: cfg.Discovery.Tailscale,
		TailnetHosts:  strings.Join(cfg.Discovery.TailnetHosts, "\n"),
		Peers:         strings.Join(cfg.Peers, "\n"),
		P2P:           !cfg.P2P.Disabled,
		LAN:           cfg.P2P.LANEnabled(),
		I2PFallback:   cfg.P2P.I2PFallbackEnabled(),
		RelayedOnly:   cfg.P2P.RelayedOnly,
		Participation: participationIndex(cfg.P2P.EffectiveParticipation()),
		ShellCommand:  agentspec.JoinArgs(cfg.Shell.Command),
		ShellArgs:     agentspec.JoinArgs(cfg.Shell.Args),
		ShellEnv:      envText(cfg.Shell.Env),
	}
}

// live is the draft without what the daemon follows as config.json
// changes, the shell, as the rest is read when it starts.
func (d hostDraft) live() hostDraft {
	d.ShellCommand, d.ShellArgs, d.ShellEnv = "", "", ""
	return d
}

// apply returns cfg with the draft written over it, or the first line the
// draft cannot be read from.
func (d hostDraft) apply(cfg config.Config) (config.Config, error) {
	if strings.TrimSpace(d.Name) == "" {
		return cfg, errors.New(T("the node needs a name"))
	}
	if _, _, err := (config.P2P{Listen: strings.TrimSpace(d.Listen)}).HostPort(); err != nil {
		return cfg, fmt.Errorf(T("the listen address is a host and a port, such as :%d"), config.DefaultP2PPort)
	}
	cfg.Name = strings.TrimSpace(d.Name)
	cfg.P2P.Listen = strings.TrimSpace(d.Listen)
	cfg.SSHKey = strings.TrimSpace(d.SSHKey)
	cfg.Discovery.MDNS = d.MDNS
	cfg.Discovery.Tailscale = d.Tailscale
	cfg.Discovery.TailnetHosts = lines(d.TailnetHosts)
	cfg.Peers = lines(d.Peers)
	lan, i2pFallback := d.LAN, d.I2PFallback
	cfg.P2P.Disabled = !d.P2P
	cfg.P2P.LAN = &lan
	cfg.P2P.I2PFallback = &i2pFallback
	cfg.P2P.RelayedOnly = d.RelayedOnly
	cfg.P2P.Participation = participationName(d.Participation)
	cfg.P2P.Relay = false
	var err error
	if cfg.Shell.Command, err = agentspec.SplitArgs(d.ShellCommand); err != nil {
		return cfg, fmt.Errorf(T("the shell's program: %v"), err)
	}
	if cfg.Shell.Args, err = agentspec.SplitArgs(d.ShellArgs); err != nil {
		return cfg, fmt.Errorf(T("the shell's flags: %v"), err)
	}
	if cfg.Shell.Env, err = parseEnv(d.ShellEnv); err != nil {
		return cfg, fmt.Errorf(T("the shell's environment: %v"), err)
	}
	return cfg, nil
}

// lines splits text into its non-blank, trimmed lines.
func lines(s string) []string {
	var out []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// saveHost writes the drafts to config.json. The daemon follows the agents
// in it as they change but reads the rest when it starts, so the note says
// which.
func (m *model) saveHost() {
	next, err := ggui.Peek(m.Host).apply(*m.cfg)
	if err != nil {
		m.HostNote.Set(err.Error())
		return
	}
	if next.Agents, err = applyAgents(ggui.Peek(m.AgentDraft)); err != nil {
		m.HostNote.Set(err.Error())
		return
	}
	if err := config.Save(&next); err != nil {
		m.HostNote.Set(Tf("Could not save: %v", err))
		return
	}
	agentsOnly := ggui.Peek(m.Host).live() == draftFrom(m.cfg).live()
	*m.cfg = next
	m.Agents.Set(agentspec.Targets(next.Agents))
	m.AgentDraft.Set(draftAgents(next.Agents))
	if m.link != nil {
		m.link.pollNow()
	}
	if agentsOnly {
		m.HostNote.Set(T("Saved. Sessions started from now on use it."))
		return
	}
	m.HostNote.Set(T("Saved. Restart makod for the daemon to use it."))
}

// revertHost drops the draft's edits.
func (m *model) revertHost() {
	m.Host.Set(draftFrom(m.cfg))
	m.AgentDraft.Set(draftAgents(m.cfg.Agents))
	m.HostNote.Set("")
}

// shellSettings is how this node starts its shell, which is not an agent:
// a session of it is a terminal of the user's own.
func shellSettings(m *model) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	return widePage(T("Shell"), T("The shell a new terminal starts on this node. Changes apply to the next shell started."),
		responsiveGrid(settingsTwoCol, 2, settingsColumnGap, pageGap,
			section(T("Program"), card(
				stackedRow(T("Program"), Tf("The shell and any arguments it always needs; empty runs your login shell, %s.", agentspec.DefaultShell()),
					ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellCommand })).
						Style(mono).Placeholder(agentspec.DefaultShell()).Name(T("Shell program"))),
				stackedRow(T("Flags"), T("Added to every shell started, such as -l for a login shell. Quote as in a shell."),
					ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellArgs })).
						Style(mono).Placeholder("-l").Name(T("Shell flags"))),
			)),
			section(T("Environment"), card(
				widget.Box(widget.Column(
					muted(widget.Text(T("One per line as NAME=value, added to the daemon's. $NAME, ${NAME} and a leading ~ expand when a shell starts; $$ is a $.")).Size(12)),
					ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.ShellEnv })).
						Multiline().Lines(5).Style(mono).Name(T("Shell environment")),
				).Gap(8).Stretch()).Pad(14, 16),
			)),
		),
		saveBar(m),
	)
}
