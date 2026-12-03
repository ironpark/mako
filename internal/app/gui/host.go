package gui

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/config"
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
	// The dedicated mesh (p2p.mesh): its network ID as typed, empty for
	// none, and its lists one entry per line.
	MeshNetID, MeshAdvertise                                     string
	MeshFloodfills, MeshReseedURLs, MeshReseedCerts, MeshAllowed string
	MeshAllowlist, MeshExclusive                                 bool
	// The shell's program and flags as command lines, and its environment
	// as NAME=value lines.
	ShellCommand, ShellArgs, ShellEnv string
}

func draftFrom(cfg *config.Config) hostDraft {
	return hostDraft{
		Name: cfg.Name, Listen: cfg.P2P.Listen, SSHKey: cfg.SSHKey,
		MDNS: cfg.Discovery.MDNS, Tailscale: cfg.Discovery.Tailscale,
		TailnetHosts:    strings.Join(cfg.Discovery.TailnetHosts, "\n"),
		Peers:           strings.Join(cfg.Peers, "\n"),
		P2P:             !cfg.P2P.Disabled,
		LAN:             cfg.P2P.LANEnabled(),
		I2PFallback:     cfg.P2P.I2PFallbackEnabled(),
		RelayedOnly:     cfg.P2P.RelayedOnly,
		Participation:   participationIndex(cfg.P2P.EffectiveParticipation()),
		MeshNetID:       cfg.P2P.Mesh.NetIDText(),
		MeshAdvertise:   cfg.P2P.Mesh.Advertise,
		MeshFloodfills:  strings.Join(oneLineFloodfills(cfg.P2P.Mesh.Floodfills), "\n"),
		MeshReseedURLs:  strings.Join(cfg.P2P.Mesh.ReseedURLs, "\n"),
		MeshReseedCerts: strings.Join(cfg.P2P.Mesh.ReseedCerts, "\n"),
		MeshAllowed:     strings.Join(routerHashLines(cfg.P2P.Mesh.AllowRouters), "\n"),
		MeshAllowlist:   meshAllowlistShown(cfg.P2P.Mesh.Admission),
		MeshExclusive:   cfg.P2P.Mesh.Exclusive,
		ShellCommand:    agentspec.JoinArgs(cfg.Shell.Command),
		ShellArgs:       agentspec.JoinArgs(cfg.Shell.Args),
		ShellEnv:        envText(cfg.Shell.Env),
	}
}

// live is the draft without what the daemon follows as config.json
// changes, the shell, as the rest is read when it starts.
func (d hostDraft) live() hostDraft {
	d.ShellCommand, d.ShellArgs, d.ShellEnv = "", "", ""
	return d
}

// apply returns cfg with the draft written over it, or the first line the
// draft cannot be read from. It is applyEdited with the mesh edited as the
// draft differs from cfg:
// for a draft read from cfg itself, as the tests make one. A save into
// config.json as it is now goes through applyEdited, knowing it against
// what the page read.
func (d hostDraft) apply(cfg config.Config) (config.Config, error) {
	read := draftFrom(&cfg)
	return d.applyEdited(cfg, d.meshPart() != read.meshPart(), netIDEdited(d, read))
}

// applyEdited is apply with whether the page edited the mesh said, as a
// save into config.json as it is now knows it (against what the page
// read), not as the draft compares with the file: a mesh edited to what
// the file says otherwise (42 for "42") is still the page's to write.
// netIDEdited says the page edited the network ID: one the user cleared
// leaves the mesh, though the file's has none to read since; one left as
// it was, blank as the file's now is, does not.
func (d hostDraft) applyEdited(cfg config.Config, meshEdited, netIDEdited bool) (config.Config, error) {
	listenBefore := cfg.P2P.Listen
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
	// A mesh whose fields on the page were not edited is kept as written
	// when it does not decode, so saving the shell does not rewrite it, and
	// when IVNP is turned off, which reads no mesh: a mistake it held then
	// blocks no save. Otherwise it is written from the page and checked.
	unedited := !meshEdited
	if !unedited || (d.P2P && cfg.P2P.Mesh.DecodeError() == nil) {
		// A floodfill written on lines in config.json (two paths run
		// together, or base64 wrapped) the page shows otherwise, a line
		// each or joined: a save of anything but the mesh checks and
		// writes it back as written, as the daemon reads it, not split or
		// joined by the page. A save that edits the mesh writes the
		// floodfills as the page shows them, a line each.
		var written []string
		if unedited && slices.ContainsFunc(cfg.P2P.Mesh.Floodfills, func(f string) bool {
			return strings.ContainsAny(strings.TrimSpace(f), "\r\n")
		}) {
			written = cfg.P2P.Mesh.Floodfills
		}
		// The files the mesh names are read only when its fields were
		// edited: a certificate gone for a moment blocks no save of the
		// shell.
		mesh, err := d.mesh(cfg.P2P.Listen, !unedited, written)
		// A mesh whose fields were not edited holds no save of anything
		// else back for a mistake it held before: it is kept as written,
		// unless the save itself makes the mistake, as clearing the listen
		// address its advertised address needs.
		if err != nil && unedited {
			was := config.P2P{Listen: listenBefore, Mesh: cfg.P2P.Mesh}
			if cfg.P2P.Listen == listenBefore || was.ValidateMesh() != nil {
				mesh, err = cfg.P2P.Mesh, nil
			}
		}
		if err != nil {
			return cfg, err
		}
		// A mesh that did not read, its network ID among what did not, is
		// not turned off by a save of its other fields: what it is to be
		// is the user's to say, by giving its ID.
		// So with IVNP turned off in the same save: the mesh written would
		// read, of no ID, and open the public overlays once IVNP is on.
		if cfg.P2P.Mesh.DecodeError() != nil && !mesh.Enabled() && strings.TrimSpace(d.MeshNetID) == "" &&
			!netIDEdited {
			return cfg, errors.New(T("p2p.mesh in config.json has no network ID that reads: give it one, or fix the file"))
		}
		if !mesh.Exclusive && cfg.P2P.Mesh.SaysNotExclusive() {
			mesh.SayNotExclusive()
		}
		cfg.P2P.Mesh = mesh
	}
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

// meshAllowlistShown is how the Allowlist switch shows p2p.mesh.admission.
// An admission it cannot name, a mistyped one, shows as the allowlist, so
// that saving the page never opens a mesh that was meant to be closed: the
// switch shows what will be saved, and turning it off is the user's call.
func meshAllowlistShown(admission string) bool {
	switch strings.ToLower(strings.TrimSpace(admission)) {
	case "", config.MeshAdmissionOpen:
		return false
	default:
		return true
	}
}

// mesh is the draft's dedicated mesh, checked with the listen address it
// would have. An empty network ID leaves the mesh off but keeps the rest of
// it, to turn back on. Floodfills, when given, are the mesh's floodfills
// as written, in place of the page's.
func (d hostDraft) mesh(listen string, readFiles bool, floodfills []string) (config.Mesh, error) {
	if floodfills == nil {
		floodfills = lines(d.MeshFloodfills)
	}
	m := config.Mesh{
		Advertise:    strings.TrimSpace(d.MeshAdvertise),
		Floodfills:   floodfills,
		ReseedURLs:   lines(d.MeshReseedURLs),
		ReseedCerts:  lines(d.MeshReseedCerts),
		AllowRouters: lines(d.MeshAllowed),
		Exclusive:    d.MeshExclusive,
	}
	if d.MeshAllowlist {
		m.Admission = config.MeshAdmissionAllowlist
	}
	if id := strings.TrimSpace(d.MeshNetID); id != "" {
		n, err := strconv.ParseUint(id, 10, 32)
		if err != nil || n == 0 || n > 255 {
			return m, errors.New(T("the mesh's network ID is a number from 1 to 255; clear it to leave the mesh off"))
		}
		m.NetID = int(n)
	}
	if err := (config.P2P{Listen: listen, Mesh: m}).ValidateMesh(); err != nil {
		return m, fmt.Errorf(T("the dedicated mesh: %v"), err)
	}
	// The mesh's entries are read as the daemon reads them, on this node
	// that shares its paths: a floodfill it would refuse at start (an
	// address in place of one, base64 cut short) or a certificate it cannot
	// read is refused now. A file not there yet passes, as it does there.
	// A file named by a relative path is the daemon's to find, from where
	// it runs: it is left out here, the rest checked. What only IVNP tells
	// (a RouterInfo's signature and network, a certificate's signer) the
	// daemon checks at start, as Settings links no IVNP.
	if checked := m.WithoutRelativeFiles(); m.Enabled() && readFiles && (config.P2P{Listen: listen, Mesh: checked}).ValidateMesh() == nil {
		if _, _, err := checked.LoadFloodfills(); err != nil {
			return m, fmt.Errorf(T("the dedicated mesh: %v"), err)
		}
		if len(checked.ReseedURLs) > 0 {
			if _, err := checked.LoadReseedCerts(); err != nil {
				return m, fmt.Errorf(T("the dedicated mesh: %v"), err)
			}
		}
	}
	return m, nil
}

// sameP2P reports whether two p2p settings start the daemon's IVNP alike:
// equal once the defaults left out are spelled out, as a save spells them.
func sameP2P(a, b config.P2P) bool {
	// Entries are compared as the daemon reads them: trimmed, a
	// floodfill's wrapped base64 joined, and a blank one kept, as the
	// daemon fails on it. Reseed URLs, which it takes only exactly, are
	// compared as written.
	list := func(s []string, each func(string) string) []string {
		var out []string
		for _, v := range s {
			out = append(out, each(v))
		}
		return out
	}
	norm := func(p config.P2P) config.P2P {
		lan, i2p := p.LANEnabled(), p.I2PFallbackEnabled()
		p.LAN, p.I2PFallback = &lan, &i2p
		p.Participation, p.Relay = p.EffectiveParticipation(), false
		m := p.Mesh.Clone()
		// An admission the switch shows is saved as the switch writes it;
		// one it cannot name is kept apart, so settling it counts.
		if !meshAllowlistShown(m.Admission) || strings.EqualFold(strings.TrimSpace(m.Admission), config.MeshAdmissionAllowlist) {
			m.Admission = m.AdmissionPolicy()
		}
		m.Advertise = strings.TrimSpace(m.Advertise)
		m.Floodfills, m.ReseedCerts = list(m.Floodfills, config.OneLineFloodfill), list(m.ReseedCerts, strings.TrimSpace)
		if len(m.AllowRouters) > 0 {
			m.AllowRouters = routerHashLines(m.AllowRouters)
		} else {
			m.AllowRouters = nil
		}
		if len(m.ReseedURLs) == 0 {
			m.ReseedURLs = nil
		}
		p.Mesh = m
		return p
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

// withoutP2P is the draft without its p2p fields, which sameP2P compares as
// the daemon reads them.
func (d hostDraft) withoutP2P() hostDraft {
	d.Listen, d.P2P, d.LAN, d.I2PFallback, d.RelayedOnly, d.Participation = "", false, false, false, false, 0
	d.MeshNetID, d.MeshAdvertise, d.MeshFloodfills, d.MeshReseedURLs, d.MeshReseedCerts, d.MeshAllowed = "", "", "", "", "", ""
	d.MeshAllowlist, d.MeshExclusive = false, false
	return d
}

// withMesh is d with the mesh fields of from.
func (d hostDraft) withMesh(from hostDraft) hostDraft {
	d.MeshNetID, d.MeshAdvertise, d.MeshFloodfills = from.MeshNetID, from.MeshAdvertise, from.MeshFloodfills
	d.MeshReseedURLs, d.MeshReseedCerts, d.MeshAllowed = from.MeshReseedURLs, from.MeshReseedCerts, from.MeshAllowed
	d.MeshAllowlist, d.MeshExclusive = from.MeshAllowlist, from.MeshExclusive
	return d
}

// meshPart is the draft's mesh fields alone.
func (d hostDraft) meshPart() hostDraft {
	return hostDraft{
		MeshNetID: d.MeshNetID, MeshAdvertise: d.MeshAdvertise,
		MeshFloodfills: d.MeshFloodfills, MeshReseedURLs: d.MeshReseedURLs, MeshReseedCerts: d.MeshReseedCerts, MeshAllowed: d.MeshAllowed,
		MeshAllowlist: d.MeshAllowlist, MeshExclusive: d.MeshExclusive,
	}
}

// routerHash is a router hash as the page writes it, one line of I2P
// base64, or the entry trimmed when it is none.
func routerHash(entry string) string {
	if h, err := config.ParseRouterHash(entry); err == nil {
		return config.EncodeRouterHash(h)
	}
	return strings.TrimSpace(entry)
}

// routerHashLines is the allowed routers each on one line, for the page's
// one-entry-per-line list: a hash written across lines, which the daemon
// reads whole, stays one entry.
func routerHashLines(entries []string) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = routerHash(e)
	}
	return out
}

// oneLineFloodfills is the floodfills each on one line, for the page's
// one-entry-per-line list.
func oneLineFloodfills(entries []string) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = config.OneLineFloodfill(e)
	}
	return out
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
	read := draftFrom(m.cfg)
	page := p2pAsRead(ggui.Peek(m.Host), read)
	// The p2p section is saved into config.json's as it is now: each of
	// its fields the page did not edit takes what the file holds, though
	// it was changed there since the window read it (the mesh made
	// exclusive, removed, or written so it no longer reads; the listen
	// address it advertises from set), and the save is checked with it.
	base, d := *m.cfg, page
	disk, ok, err := diskP2P()
	if err != nil {
		m.HostNote.Set(Tf("Could not save: %v", err))
		return
	}
	meshEdited := page.meshPart() != read.meshPart()
	if ok {
		// A mesh that came not to read in the file since the window read
		// it is not written over by the page's edits of it, which the page
		// shows over a mesh that read: what the file holds is to be seen
		// first, as a revert shows it. Clearing its network ID, to leave
		// the mesh, is the user's to do whatever the file holds.
		leaving := netIDEdited(page, read) && strings.TrimSpace(page.MeshNetID) == ""
		brokenSinceRead := disk.Mesh.DecodeError() != nil && !sameMeshWritten(disk.Mesh, m.cfg.P2P.Mesh)
		heldOverABreak := m.meshEditsOverABreak && stillHeld(p2pAsRead(page, m.meshHeldFrom).meshPart(), m.meshHeld, m.meshHeldFrom)
		if meshEdited && !leaving && disk.Mesh.DecodeError() != nil && (brokenSinceRead || heldOverABreak) {
			m.HostNote.Set(T("p2p.mesh in config.json no longer reads since Settings read it: revert to see it, then edit it again"))
			return
		}
		base.P2P = disk
		d = mergedP2P(page, read, draftFrom(&base))
	}
	next, err := d.applyEdited(base, meshEdited, netIDEdited(page, read))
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
	// The daemon follows only agents and the shell as config.json changes:
	// a save that changes anything else of the file, even what the page
	// shows unchanged (a mistyped admission settled as the allowlist),
	// needs it restarted.
	agentsOnly := draftFrom(&next).live().withoutP2P() == draftFrom(&base).live().withoutP2P() && sameP2P(next.P2P, base.P2P)
	*m.cfg = next
	clear(m.catalogAsked)
	m.meshEditsOverABreak = false
	m.HostSaves.Set(ggui.Peek(m.HostSaves) + 1)
	// The page shows what was saved, as config.json reads it back: a
	// network ID of 042 as 42, a pasted list without its last newline.
	m.Host.Set(draftFrom(m.cfg))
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
	// The p2p section shown is the file's now, as a refused save asks the
	// user to revert to see it. A file that does not read leaves the
	// window's, the drafts put back all the same, and says so; a save is
	// refused until it reads.
	disk, ok, err := diskP2P()
	if ok {
		m.cfg.P2P = disk
	}
	m.meshEditsOverABreak = false
	m.Host.Set(draftFrom(m.cfg))
	m.AgentDraft.Set(draftAgents(m.cfg.Agents))
	m.HostNote.Set("")
	if err != nil {
		m.HostNote.Set(Tf("Could not read config.json: %v", err))
	}
	m.HostSaves.Set(ggui.Peek(m.HostSaves) + 1)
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

// netIDEdited reports whether the page edited the mesh's network ID from
// what it read: as the ID reads, spaces about it aside, so that spaces
// typed into a blank one edit nothing.
func netIDEdited(page, read hostDraft) bool {
	return strings.TrimSpace(page.MeshNetID) != strings.TrimSpace(read.MeshNetID)
}
