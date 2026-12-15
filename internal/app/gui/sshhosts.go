package gui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// sshModeLabels maps config.SSHHost.Mode values to English labels for T.
var sshModeLabels = map[string]string{
	config.SSHModeAuto:   "Auto",
	config.SSHModeDaemon: "Remote daemon",
	config.SSHModeDirect: "Direct SSH",
}

// sshHostAsk holds the Add / Edit SSH Host modal dialog state.
type sshHostAsk struct {
	Open         *ggui.StateValue[bool]
	Owner        *ggui.StateValue[string] // "" for main window, or a Space window's spaceID
	EditingID    *ggui.StateValue[string] // "" when adding a new host
	Name         *ggui.StateValue[string]
	Host         *ggui.StateValue[string]
	User         *ggui.StateValue[string]
	Port         *ggui.StateValue[string]
	IdentityFile *ggui.StateValue[string]
	ProxyJump    *ggui.StateValue[string]
	DefaultDir   *ggui.StateValue[string]
	Mode         *ggui.StateValue[string]
	RemoteBinary *ggui.StateValue[string]
	ExtraArgs    *ggui.StateValue[string]
	ShowAdvanced *ggui.StateValue[bool]

	ConfigHosts *ggui.StateValue[[]sshremote.ConfigHost]
	Testing     *ggui.StateValue[bool]
	TestOK      *ggui.StateValue[bool]
	TestMsg     *ggui.StateValue[string]
	Installing  *ggui.StateValue[bool]
	InstallOK   *ggui.StateValue[bool]
	InstallMsg  *ggui.StateValue[string]
	HasMakod    *ggui.StateValue[bool]
	Err         *ggui.StateValue[string]

	onSaved  func(nodeID string)
	onClose  func()
	baseHost *config.SSHHost
}

func newSSHHostAsk() *sshHostAsk {
	return &sshHostAsk{
		Open:         ggui.State(false),
		Owner:        ggui.State(""),
		EditingID:    ggui.State(""),
		Name:         ggui.State(""),
		Host:         ggui.State(""),
		User:         ggui.State(""),
		Port:         ggui.State(""),
		IdentityFile: ggui.State(""),
		ProxyJump:    ggui.State(""),
		DefaultDir:   ggui.State(""),
		Mode:         ggui.State(config.SSHModeAuto),
		RemoteBinary: ggui.State(""),
		ExtraArgs:    ggui.State(""),
		ShowAdvanced: ggui.State(false),
		ConfigHosts:  ggui.State([]sshremote.ConfigHost(nil)).WithEqual(slices.Equal),
		Testing:      ggui.State(false),
		TestOK:       ggui.State(false),
		TestMsg:      ggui.State(""),
		Installing:   ggui.State(false),
		InstallOK:    ggui.State(false),
		InstallMsg:   ggui.State(""),
		HasMakod:     ggui.State(false),
		Err:          ggui.State(""),
	}
}

func equalSSHHosts(a, b []config.SSHHost) bool {
	return slices.EqualFunc(a, b, func(x, y config.SSHHost) bool { return x.Equal(y) })
}

// openAddSSHHost opens the modal to configure a new SSH remote host.
// If onSaved is non-nil, it is called with the new host's node ID after saving.
func (m *model) openAddSSHHost(onSaved func(nodeID string)) {
	m.openAddSSHHostIn("", onSaved)
}

func (m *model) openAddSSHHostIn(owner string, onSaved func(nodeID string)) {
	a := m.settings.SSH
	a.onSaved = onSaved
	a.onClose = nil
	a.baseHost = nil
	signal.Set(a.Owner, owner)
	signal.Set(a.EditingID, "")
	signal.Set(a.Name, "")
	signal.Set(a.Host, "")
	signal.Set(a.User, "")
	signal.Set(a.Port, "")
	signal.Set(a.IdentityFile, "")
	signal.Set(a.ProxyJump, "")
	signal.Set(a.DefaultDir, "")
	signal.Set(a.Mode, config.SSHModeAuto)
	signal.Set(a.RemoteBinary, "")
	signal.Set(a.ExtraArgs, "")
	signal.Set(a.ShowAdvanced, false)
	signal.Set(a.Testing, false)
	signal.Set(a.TestOK, false)
	signal.Set(a.TestMsg, "")
	signal.Set(a.Installing, false)
	signal.Set(a.InstallOK, false)
	signal.Set(a.InstallMsg, "")
	signal.Set(a.HasMakod, false)
	signal.Set(a.Err, "")
	signal.Set(a.Open, true)
	m.scanSSHConfig()
}

// scanSSHConfig reads ~/.ssh/config off the UI goroutine into the dialog's
// ConfigHosts, for the import chips and for a connection name that names
// one of its Host aliases.
func (m *model) scanSSHConfig() {
	a := m.settings.SSH
	post := m.post
	go func() {
		found := sshremote.DiscoverConfigHosts()
		if post != nil {
			post(func() { signal.Set(a.ConfigHosts, found) })
		} else {
			signal.Set(a.ConfigHosts, found)
		}
	}()
}

// openEditSSHHost opens the modal pre-filled with an existing SSH host.
func (m *model) openEditSSHHost(h config.SSHHost) {
	m.openEditSSHHostIn("", h)
}

func (m *model) openEditSSHHostIn(owner string, h config.SSHHost) {
	a := m.settings.SSH
	a.onSaved = nil
	a.onClose = nil
	baseCopy := h.Clone()
	a.baseHost = &baseCopy
	signal.Set(a.Owner, owner)
	signal.Set(a.EditingID, h.ID)
	signal.Set(a.Name, h.Name)
	signal.Set(a.Host, h.Host)
	signal.Set(a.User, h.User)
	if h.Port > 0 {
		signal.Set(a.Port, strconv.Itoa(h.Port))
	} else {
		signal.Set(a.Port, "")
	}
	signal.Set(a.IdentityFile, h.IdentityFile)
	signal.Set(a.ProxyJump, h.ProxyJump)
	signal.Set(a.DefaultDir, h.DefaultDir)
	signal.Set(a.Mode, h.EffectiveMode())
	signal.Set(a.RemoteBinary, h.RemoteBinary)
	signal.Set(a.ExtraArgs, agentspec.JoinArgs(h.ExtraArgs))
	hasAdv := h.ProxyJump != "" || h.RemoteBinary != "" || len(h.ExtraArgs) > 0 || h.EffectiveMode() != config.SSHModeAuto
	signal.Set(a.ShowAdvanced, hasAdv)
	signal.Set(a.Testing, false)
	signal.Set(a.TestOK, false)
	signal.Set(a.TestMsg, "")
	signal.Set(a.Installing, false)
	signal.Set(a.InstallOK, false)
	signal.Set(a.InstallMsg, "")
	hasMakod := false
	if live, ok := nodeIn(m.sessions.peekNodes(), h.NodeID()); ok && live.HasFeature(sshremote.FeatureSSHDaemon) {
		hasMakod = true
	}
	signal.Set(a.HasMakod, hasMakod)
	signal.Set(a.Err, "")
	signal.Set(a.Open, true)
	m.scanSSHConfig()
}

// openAddSSHHostOverIn opens the Add SSH host modal in the window matching
// owner, calling hide before opening and restore when it closes.
func (m *model) openAddSSHHostOverIn(owner string, hide, restore func(), onSaved func(nodeID string)) {
	if hide != nil {
		hide()
	}
	m.openAddSSHHostIn(owner, onSaved)
	m.settings.SSH.onClose = restore
}

// openEditSSHHostOverIn opens the Edit SSH host modal in the window matching
// owner, calling hide before opening and restore when it closes.
func (m *model) openEditSSHHostOverIn(owner string, hide, restore func(), h config.SSHHost, onSaved func(nodeID string)) {
	if hide != nil {
		hide()
	}
	m.openEditSSHHostIn(owner, h)
	m.settings.SSH.onSaved = onSaved
	m.settings.SSH.onClose = restore
}

// sshTarget is the SSH target the dialog connects to: the Host field, or,
// when that is empty, the connection name if ~/.ssh/config declares it as
// a Host alias. OpenSSH then applies that alias's settings itself.
func sshTarget(name, host string, found []sshremote.ConfigHost) string {
	if host = strings.TrimSpace(host); host != "" {
		return host
	}
	if ch, ok := sshremote.FindConfigHost(found, name); ok {
		return ch.Alias
	}
	return ""
}

func (a *sshHostAsk) fillFromConfig(ch sshremote.ConfigHost) {
	signal.Set(a.Name, ch.Alias)
	signal.Set(a.Host, ch.Alias)
	signal.Set(a.User, ch.User)
	if ch.Port > 0 {
		signal.Set(a.Port, strconv.Itoa(ch.Port))
	} else {
		signal.Set(a.Port, "")
	}
	signal.Set(a.IdentityFile, ch.IdentityFile)
	signal.Set(a.ProxyJump, ch.ProxyJump)
	if ch.ProxyJump != "" {
		signal.Set(a.ShowAdvanced, true)
	}
	signal.Set(a.Err, "")
	signal.Set(a.TestMsg, "")
	signal.Set(a.InstallMsg, "")
	signal.Set(a.HasMakod, false)
}

func (a *sshHostAsk) buildHost() (config.SSHHost, error) {
	port := 0
	if rawPort := strings.TrimSpace(signal.Peek(a.Port)); rawPort != "" {
		n, err := strconv.Atoi(rawPort)
		if err != nil || n < 1 || n > 65535 {
			return config.SSHHost{}, fmt.Errorf("%s", T("Port must be a number between 1 and 65535."))
		}
		port = n
	}
	var extra []string
	if rawExtra := strings.TrimSpace(signal.Peek(a.ExtraArgs)); rawExtra != "" {
		var err error
		extra, err = agentspec.SplitArgs(rawExtra)
		if err != nil {
			return config.SSHHost{}, fmt.Errorf(T("Extra SSH flags: %v"), err)
		}
	}
	id := signal.Peek(a.EditingID)
	if id == "" {
		id = config.NewSSHHostID()
	}
	name, host := signal.Peek(a.Name), signal.Peek(a.Host)
	found := signal.Peek(a.ConfigHosts)
	if strings.TrimSpace(host) == "" && found == nil {
		// The scan has not landed yet: read the file now.
		found = sshremote.DiscoverConfigHosts()
	}
	h := config.SSHHost{
		ID:           id,
		Name:         strings.TrimSpace(name),
		Host:         sshTarget(name, host, found),
		User:         strings.TrimSpace(signal.Peek(a.User)),
		Port:         port,
		IdentityFile: strings.TrimSpace(signal.Peek(a.IdentityFile)),
		ProxyJump:    strings.TrimSpace(signal.Peek(a.ProxyJump)),
		DefaultDir:   strings.TrimSpace(signal.Peek(a.DefaultDir)),
		Mode:         strings.TrimSpace(signal.Peek(a.Mode)),
		RemoteBinary: strings.TrimSpace(signal.Peek(a.RemoteBinary)),
		ExtraArgs:    extra,
	}
	if h.Name == "" {
		h.Name = h.Host
	}
	if err := h.Validate(); err != nil {
		return config.SSHHost{}, err
	}
	return h, nil
}

func sshHostToProto(h config.SSHHost) *protocol.SSHHostSpec {
	return &protocol.SSHHostSpec{
		Id:           h.ID,
		Name:         h.Name,
		Host:         h.Host,
		Port:         int32(h.Port),
		User:         h.User,
		IdentityFile: h.IdentityFile,
		ProxyJump:    h.ProxyJump,
		DefaultDir:   h.DefaultDir,
		Mode:         h.Mode,
		RemoteBinary: h.RemoteBinary,
	}
}

func (m *model) testSSHHostDraft() {
	a := m.settings.SSH
	if signal.Peek(a.Testing) {
		return
	}
	h, err := a.buildHost()
	if err != nil {
		signal.Set(a.Err, err.Error())
		return
	}
	signal.Set(a.Err, "")
	signal.Set(a.Testing, true)
	signal.Set(a.TestOK, false)
	signal.Set(a.TestMsg, T("Testing SSH connection…"))

	post := m.post
	useDaemon := m.link != nil && m.link.isLinked()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var res sshremote.ProbeResult
		var err error
		if useDaemon {
			var c *client.Client
			c, err = m.link.client(ctx)
			if err == nil {
				var out *protocol.SSHHostTestResult
				out, err = c.TestSSHHost(ctx, &protocol.TestSSHHost{Host: sshHostToProto(h)})
				if err == nil {
					res = sshremote.ProbeResult{
						OS:        out.GetOs(),
						Arch:      out.GetArch(),
						Hostname:  out.GetHostname(),
						Home:      out.GetHome(),
						Shell:     out.GetShell(),
						MakodPath: out.GetMakodPath(),
						Agents:    out.GetAgents(),
						Latency:   time.Duration(out.GetLatencyMs()) * time.Millisecond,
					}
				}
			}
		} else {
			res, err = sshremote.TestConnection(ctx, h)
		}
		finish := func() {
			signal.Set(a.Testing, false)
			if err != nil {
				signal.Set(a.TestOK, false)
				signal.Set(a.TestMsg, err.Error())
				return
			}
			signal.Set(a.TestOK, true)
			signal.Set(a.HasMakod, res.MakodPath != "")
			platform := (&protocol.Node{Os: res.OS, Arch: res.Arch}).Platform()
			modeLabel := T("Direct SSH")
			if res.MakodPath != "" && h.EffectiveMode() != config.SSHModeDirect {
				modeLabel = T("Remote daemon")
			}
			parts := []string{Tf("Connected in %dms", max(res.Latency.Milliseconds(), 1))}
			if platform != "" {
				parts = append(parts, platform)
			}
			parts = append(parts, modeLabel)
			if len(res.Agents) > 0 {
				parts = append(parts, Tf("Agents: %s", strings.Join(res.Agents, ", ")))
			}
			signal.Set(a.TestMsg, strings.Join(parts, " · "))
		}
		if post != nil {
			post(finish)
		} else {
			finish()
		}
	}()
}

// installSSHHostMakod builds or uploads makod to the host configured in the
// SSH host dialog and verifies it remotely.
func (m *model) installSSHHostMakod() {
	a := m.settings.SSH
	if signal.Peek(a.Installing) || signal.Peek(a.Testing) {
		return
	}
	h, err := a.buildHost()
	if err != nil {
		signal.Set(a.Err, err.Error())
		return
	}
	signal.Set(a.Err, "")
	signal.Set(a.Installing, true)
	signal.Set(a.InstallOK, false)
	signal.Set(a.InstallMsg, T("Probing remote host…"))

	post := m.post
	editingID := signal.Peek(a.EditingID)
	useDaemon := m.link != nil && m.link.isLinked()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		setStep := func(step string) {
			update := func() { signal.Set(a.InstallMsg, step) }
			if post != nil {
				post(update)
			} else {
				update()
			}
		}
		var res sshremote.InstallResult
		var err error
		if useDaemon {
			var c *client.Client
			c, err = m.link.client(ctx)
			if err == nil {
				var out *protocol.SSHHostInstallEvent
				out, err = c.InstallSSHHost(ctx, &protocol.InstallSSHHost{Host: sshHostToProto(h)}, setStep)
				if err == nil {
					res = sshremote.InstallResult{
						RemotePath: out.GetRemotePath(),
						Version:    out.GetVersion(),
						Method:     out.GetMethod(),
					}
				}
			}
		} else {
			res, err = sshremote.InstallMakod(ctx, h, sshremote.InstallOptions{
				OnProgress: setStep,
			})
		}
		finish := func() {
			signal.Set(a.Installing, false)
			if err != nil {
				signal.Set(a.InstallOK, false)
				signal.Set(a.InstallMsg, err.Error())
				return
			}
			signal.Set(a.InstallOK, true)
			signal.Set(a.HasMakod, true)
			ver := res.Version
			if ver == "" {
				ver = "makod"
			}
			signal.Set(a.InstallMsg, Tf("Installed %s at %s", ver, res.RemotePath))
			// If editing an already-saved host, immediately reconnect so it
			// upgrades from direct SSH to remote makod daemon mode.
			if editingID != "" {
				if live, ok := nodeIn(m.sessions.peekNodes(), h.NodeID()); ok {
					m.relink(live)
				}
			}
		}
		if post != nil {
			post(finish)
		} else {
			finish()
		}
	}()
}

func (m *model) submitSSHHost() {
	a := m.settings.SSH
	h, err := a.buildHost()
	if err != nil {
		signal.Set(a.Err, err.Error())
		return
	}
	editing := signal.Peek(a.EditingID)
	cfgIDs := map[string]bool{}
	for _, ch := range m.cfg.SSHHosts {
		cfgIDs[ch.ID] = true
	}
	var inMemoryExtra []config.SSHHost
	for _, mh := range signal.Peek(m.settings.SSHHosts) {
		if !cfgIDs[mh.ID] && mh.ID != editing {
			inMemoryExtra = append(inMemoryExtra, mh.Clone())
		}
	}

	var savedNodeID string
	res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		hosts := config.CloneSSHHosts(doc.Config.SSHHosts)
		diskIDs := map[string]bool{}
		for _, dh := range hosts {
			diskIDs[dh.ID] = true
		}
		for _, extra := range inMemoryExtra {
			if !diskIDs[extra.ID] {
				hosts = append(hosts, extra)
				diskIDs[extra.ID] = true
			}
		}

		if editing != "" {
			idx := slices.IndexFunc(hosts, func(x config.SSHHost) bool { return x.ID == editing })
			if idx >= 0 {
				baseHost := hosts[idx]
				if a.baseHost != nil && a.baseHost.ID == editing {
					baseHost = *a.baseHost
				}
				h.Disabled = baseHost.Disabled
				merged := config.MergeSSHHostFields(baseHost, h, hosts[idx], &rep)
				if verr := merged.Validate(); verr != nil {
					return rep, verr
				}
				hosts[idx] = merged
				savedNodeID = merged.NodeID()
			} else {
				if a.baseHost != nil {
					h.Disabled = a.baseHost.Disabled
				}
				hosts = append(hosts, h)
				rep.Revived = append(rep.Revived, "ssh_hosts."+h.DisplayName())
				savedNodeID = h.NodeID()
			}
		} else {
			hosts = append(hosts, h)
		}

		norm := config.NormalizeSSHHosts(hosts)
		if savedNodeID == "" && len(norm) > 0 {
			savedNodeID = norm[len(norm)-1].NodeID()
		}
		doc.Config.SSHHosts = norm
		doc.MarkSection("ssh_hosts")
		return rep, nil
	})
	if err != nil {
		signal.Set(a.Err, err.Error())
		return
	}
	m.applyImmediateSave(res)
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}
	m.notifyMergeReportToast(res.Report)
	onSaved := a.onSaved
	a.onSaved = nil
	onClose := a.onClose
	a.onClose = nil
	a.baseHost = nil
	signal.Set(a.Open, false)
	if onSaved != nil {
		onSaved(savedNodeID)
	}
	if onClose != nil {
		onClose()
	}
}

func (m *model) setSSHHostDisabled(id string, disabled bool) {
	var baseHost config.SSHHost
	hadBase := false
	for _, h := range signal.Peek(m.settings.SSHHosts) {
		if h.ID == id {
			baseHost = h.Clone()
			hadBase = true
			break
		}
	}
	res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
		var rep config.MergeReport
		hosts := config.CloneSSHHosts(doc.Config.SSHHosts)
		idx := slices.IndexFunc(hosts, func(x config.SSHHost) bool { return x.ID == id })
		if idx >= 0 {
			hosts[idx].Disabled = disabled
		} else if hadBase && baseHost.Disabled != disabled {
			baseHost.Disabled = disabled
			hosts = append(hosts, baseHost)
			rep.Revived = append(rep.Revived, "ssh_hosts."+baseHost.DisplayName())
		}
		doc.Config.SSHHosts = config.NormalizeSSHHosts(hosts)
		doc.MarkSection("ssh_hosts")
		return rep, nil
	})
	if err != nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(Tf("Could not save: %v", err), "").Destructive())
		}
		return
	}
	m.applyImmediateSave(res)
	if res.Changed && m.link != nil {
		m.link.pollNow()
	}
	m.notifyMergeReportToast(res.Report)
}

func (m *model) removeSSHHost(h config.SSHHost) {
	nodeID := h.NodeID()
	snapshot := h.Clone()
	var active []string
	for _, s := range m.sessions.peekList() {
		if s.GetNodeId() == nodeID {
			active = append(active, s.GetId())
		}
	}
	doRemove := func() {
		res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
			var rep config.MergeReport
			hosts := config.CloneSSHHosts(doc.Config.SSHHosts)
			idx := slices.IndexFunc(hosts, func(x config.SSHHost) bool { return x.ID == snapshot.ID })
			if idx >= 0 {
				if config.SameSSHHost(hosts[idx], snapshot) {
					hosts = slices.Delete(hosts, idx, idx+1)
				} else {
					rep.Kept = append(rep.Kept, "ssh_hosts."+hosts[idx].DisplayName())
				}
			}
			doc.Config.SSHHosts = config.NormalizeSSHHosts(hosts)
			doc.MarkSection("ssh_hosts")
			return rep, nil
		})
		if err != nil {
			if m.toaster != nil {
				m.toaster.Push(ui.Toast(Tf("Could not save: %v", err), "").Destructive())
			}
			return
		}
		m.applyImmediateSave(res)
		if res.Changed && m.link != nil {
			m.link.pollNow()
		}
		m.notifyMergeReportToast(res.Report)
	}
	if len(active) == 0 {
		doRemove()
		return
	}
	m.askConfirm(confirmation{
		Title:  Tf("Remove SSH host %s?", h.DisplayName()),
		Body:   T("Its connection closes, and sessions on this host will no longer be reachable from this machine.") + "\n" + sessionList(m, active),
		Action: T("Remove"),
		Run:    doRemove,
	})
}

// sshHostFor returns the configured SSH host for nodeID, if any.
func (m *model) sshHostFor(nodeID string) (config.SSHHost, bool) {
	if !config.IsSSHNodeID(nodeID) {
		return config.SSHHost{}, false
	}
	for _, h := range signal.Peek(m.settings.SSHHosts) {
		if h.NodeID() == nodeID {
			return h, true
		}
	}
	return config.SSHHost{}, false
}

// sshHostDialog renders the Add / Edit SSH Host modal over the main window.
func sshHostDialog(m *model) ggui.Widget {
	return sshHostDialogFor(m, "")
}

// sshHostDialogFor renders the Add / Edit SSH Host modal only in the window
// matching owner ("" for the main window, or sw.spaceID for a Space window).
func sshHostDialogFor(m *model, owner string) ggui.Widget {
	a := m.settings.SSH
	open := ggui.Bind(func(read ggui.Read) bool {
		return read.Get(a.Open) && read.Get(a.Owner) == owner
	}, func(turn ggui.UI, v bool) {
		if !v && turn.Peek(a.Owner) == owner {
			turn.Set(a.Open, false)
		}
	})
	was := false
	signal.Watch(open, func(on bool) {
		if was && !on && signal.Peek(a.Owner) == owner && !signal.Peek(a.Open) {
			a.onSaved = nil
			if fn := a.onClose; fn != nil {
				a.onClose = nil
				fn()
			}
		}
		was = on
	})
	return ggui.If(open, func() ggui.Widget {
		title := T("Add SSH host")
		submitLabel := T("Add host")
		if signal.Peek(a.EditingID) != "" {
			title = T("Edit SSH host")
			submitLabel = T("Save")
		}
		return surface.Present(open, ui.Dialog(title, skin.ScrollControls(sshHostForm(m, submitLabel))).Width(560))
	})
}

func sshHostForm(m *model, submitLabel string) ggui.Widget {
	a := m.settings.SSH
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}

	// Quick import chips from ~/.ssh/config when adding a new host.
	importSection := ggui.Reactive(func() ggui.Widget {
		if signal.Get(a.EditingID) != "" {
			return widget.EmptyBox()
		}
		hosts := signal.Get(a.ConfigHosts)
		if len(hosts) == 0 {
			return widget.EmptyBox()
		}
		existing := map[string]bool{}
		for _, h := range signal.Get(m.settings.SSHHosts) {
			existing[h.Host] = true
		}
		chips := make([]ggui.Widget, 0, min(len(hosts), 12))
		for _, ch := range hosts[:min(len(hosts), 12)] {
			item := ch
			label := item.Alias
			if existing[item.Alias] {
				label += " ✓"
			}
			var chip ggui.Widget = ui.ButtonWith(
				widget.Row(icon("server").Size(12).Color(skin.Muted), widget.Text(label).Size(12).NoWrap()).Gap(5).Align(widget.AlignCenter),
				func(ggui.UI) { a.fillFromConfig(item) },
			).Outline().Pad(4, 8).Radius(6).Name(item.Alias)
			if sum := item.Summary(); sum != "" && sum != item.Alias {
				chip = ui.Tooltip(chip, sum)
			}
			chips = append(chips, chip)
		}
		return widget.Column(
			muted(widget.Text(T("From ~/.ssh/config")).Size(11.5)),
			widget.Wrap(chips...).Gap(6).RunGap(6),
		).Gap(6).Stretch()
	})

	browseKey := browseButton(a.IdentityFile, func(d platform.Dialogs) (string, error) {
		return d.OpenFile(platform.FileDialog{Title: T("Identity file"), Directory: identityFileBrowseDir(signal.Peek(a.IdentityFile))})
	})

	fieldLabel := func(text string) ggui.Widget {
		return widget.Text(text).Size(12).Color(skin.Muted)
	}

	nameField := widget.Column(
		fieldLabel(T("Connection name")),
		ui.TextField(a.Name).Placeholder("gpu-box").Name(T("Connection name")),
	).Gap(4).Stretch()

	// A connection name that is a ~/.ssh/config Host alias is the target
	// when Host is left empty, and Host's hint says so.
	alias := ggui.Derived(func(read ggui.Read) string { return sshTarget(read.Get(a.Name), "", read.Get(a.ConfigHosts)) })
	hostField := ggui.View(alias, func(alias string) ggui.Widget {
		hint := T("user@host or ~/.ssh/config alias")
		if alias != "" {
			hint = Tf("%s (from ~/.ssh/config)", alias)
		}
		return ui.TextField(a.Host).Style(mono).Placeholder(hint).Name(T("Host")).
			OnSubmit(func(string) { m.submitSSHHost() })
	})
	noTarget := ggui.Derived(func(read ggui.Read) bool {
		return sshTarget(read.Get(a.Name), read.Get(a.Host), read.Get(a.ConfigHosts)) == ""
	})

	hostPortRow := widget.Row(
		widget.Expanded(widget.Column(
			fieldLabel(T("Host")),
			hostField,
		).Gap(4).Stretch()),
		widget.Box(widget.Column(
			fieldLabel(T("Port")),
			ui.TextField(a.Port).Style(mono).Placeholder("22").Name(T("Port")).
				OnSubmit(func(string) { m.submitSSHHost() }),
		).Gap(4).Stretch()).Width(88),
	).Gap(10)

	userDirRow := widget.Row(
		widget.Box(widget.Column(
			fieldLabel(T("User")),
			ui.TextField(a.User).Style(mono).Placeholder(T("Optional")).Name(T("User")),
		).Gap(4).Stretch()).Width(160),
		widget.Expanded(widget.Column(
			fieldLabel(T("Default folder")),
			ui.TextField(a.DefaultDir).Style(mono).Placeholder("~/projects").Name(T("Default folder")),
		).Gap(4).Stretch()),
	).Gap(10)

	keyRow := widget.Column(
		fieldLabel(T("Identity file")),
		widget.Row(
			widget.Expanded(ui.TextField(a.IdentityFile).Style(mono).Placeholder("~/.ssh/id_ed25519").Name(T("Identity file"))),
			browseKey,
		).Gap(8),
	).Gap(4).Stretch()

	advToggle := ui.ButtonWith(ggui.View(a.ShowAdvanced, func(open bool) ggui.Widget {
		chev := pick(open, "chevron-down", "chevron-right")
		return widget.Row(icon(chev).Size(13).Color(skin.Muted), widget.Text(T("Advanced options")).Size(12.5).Color(skin.Muted)).Gap(5).Align(widget.AlignCenter)
	}), func(turn ggui.UI) { turn.Toggle(a.ShowAdvanced) }).Ghost().Pad(4, 6).Radius(6).Name(T("Advanced options"))

	advBody := ggui.If(a.ShowAdvanced, func() ggui.Widget {
		modeGroup := ui.ToggleGroup(a.Mode).
			Options([]string{config.SSHModeAuto, config.SSHModeDaemon, config.SSHModeDirect}).
			Format(func(v string) string { return T(sshModeLabels[v]) }).
			Name(T("Connection mode"))
		return widget.Box(widget.Column(
			widget.Column(
				fieldLabel(T("Connection mode")),
				modeGroup,
				muted(widget.Text(T("Auto uses remote makod over an SSH tunnel when installed, and falls back to direct SSH otherwise.")).Size(11.5)),
			).Gap(5).Stretch(),
			widget.Column(
				fieldLabel(T("Jump host (ProxyJump)")),
				ui.TextField(a.ProxyJump).Style(mono).Placeholder("bastion.example.com").Name(T("Jump host (ProxyJump)")),
			).Gap(4).Stretch(),
			widget.Column(
				fieldLabel(T("Remote makod path")),
				ui.TextField(a.RemoteBinary).Style(mono).Placeholder("~/.local/bin/makod").Name(T("Remote makod path")),
			).Gap(4).Stretch(),
			widget.Column(
				fieldLabel(T("Extra SSH flags")),
				ui.TextField(a.ExtraArgs).Style(mono).Placeholder("-o ForwardAgent=yes").Name(T("Extra SSH flags")),
			).Gap(4).Stretch(),
		).Gap(10).Stretch()).Pad(12).Fill(skin.Surface1).Border(1, skin.Border).Radius(8)
	})

	canAction := ggui.Derived(func(read ggui.Read) bool {
		return !read.Get(a.Testing) && !read.Get(a.Installing) && !read.Get(noTarget)
	})

	installBtn := ui.ButtonWith(ggui.Reactive(func() ggui.Widget {
		busy := signal.Get(a.Installing)
		installed := signal.Get(a.HasMakod)
		label := T("Install makod")
		if busy {
			label = T("Installing…")
		} else if installed {
			label = T("Update makod")
		}
		return widget.Row(icon("cloud-download").Size(14), widget.Text(label).Size(12.5).NoWrap()).Gap(6).Align(widget.AlignCenter)
	}), signal.Action(m.installSSHHostMakod)).Outline().BindDisabled(ggui.Not(canAction)).Name(T("Install makod"))

	makodBox := widget.Box(widget.Column(
		widget.Row(
			widget.Expanded(widget.Column(
				widget.Text(T("Remote makod daemon")).Size(12.5).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Install makod to ~/.mako/bin/makod on the remote host for full chat, hooks, approvals, MCP, and persistent sessions.")).Size(11.5)),
			).Gap(2).Stretch()),
			installBtn,
		).Gap(12).Align(widget.AlignCenter),
		ggui.Reactive(func() ggui.Widget {
			msg := signal.Get(a.InstallMsg)
			if msg == "" {
				return widget.EmptyBox()
			}
			busy := signal.Get(a.Installing)
			ok := signal.Get(a.InstallOK)
			col := skin.DotDown
			ic := "circle-x"
			if busy {
				col = skin.Muted
				ic = "clock"
			} else if ok {
				col = skin.DotRunning
				ic = "circle-check"
			}
			return widget.Row(
				iconColored(ic, col).Size(14),
				widget.Expanded(widget.Text(msg).Size(12).Color(col)),
			).Gap(8).Align(widget.AlignCenter)
		}),
	).Gap(8).Stretch()).Pad(10, 12).Fill(skin.Surface1).Border(1, skin.Border).Radius(8)

	testBanner := ggui.Reactive(func() ggui.Widget {
		msg := signal.Get(a.TestMsg)
		if msg == "" {
			return widget.EmptyBox()
		}
		testing := signal.Get(a.Testing)
		ok := signal.Get(a.TestOK)
		col := skin.DotDown
		ic := "circle-x"
		if testing {
			col = skin.Muted
			ic = "clock"
		} else if ok {
			col = skin.DotRunning
			ic = "circle-check"
		}
		return widget.Box(widget.Row(
			iconColored(ic, col).Size(14),
			widget.Expanded(widget.Text(msg).Size(12).Color(col)),
		).Gap(8).Align(widget.AlignCenter)).Pad(8, 10).Fill(skin.Surface1).Border(1, skin.Border).Radius(7)
	})

	errLine := ggui.View(a.Err, func(s string) ggui.Widget {
		if s == "" {
			return widget.EmptyBox()
		}
		return widget.Text(s).Size(12).Color(skin.DotDown)
	})

	testBtn := ui.ButtonWith(ggui.View(a.Testing, func(busy bool) ggui.Widget {
		return widget.Text(pick(busy, T("Testing…"), T("Test connection"))).Size(13).NoWrap()
	}), signal.Action(m.testSSHHostDraft)).Outline().BindDisabled(ggui.Not(canAction)).Name(T("Test connection"))

	footer := widget.Row(
		testBtn,
		widget.Spacer(),
		ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(a.Open, false) }).Outline(),
		ui.Button(submitLabel, signal.Action(m.submitSSHHost)).BindDisabled(noTarget),
	).Gap(8)

	return widget.Column(
		muted(widget.Text(T("Connect to a remote server over OpenSSH using your ~/.ssh/config, SSH agent, and keys.")).Size(12.5)),
		importSection,
		nameField,
		hostPortRow,
		userDirRow,
		keyRow,
		makodBox,
		advToggle,
		advBody,
		testBanner,
		errLine,
		footer,
	).Gap(12).Stretch()
}

// sshHostsSection renders the Remote SSH hosts card in Settings ▸ Nodes.
func sshHostsSection(m *model) ggui.Widget {
	addBtn := ui.ButtonWith(
		widget.Row(icon("plus").Size(14), widget.Text(T("Add SSH host…")).Size(12.5)).Gap(6).Align(widget.AlignCenter),
		func(ggui.UI) { m.openAddSSHHost(nil) },
	).Outline().Name(T("Add SSH host…"))

	head := widget.Row(
		widget.Expanded(widget.Text(T("Remote SSH hosts")).Size(12.5).Weight(ggui.WeightSemibold).Color(skin.Muted)),
		addBtn,
	).Align(widget.AlignCenter)

	list := ggui.Reactive(func() ggui.Widget {
		hosts := signal.Get(m.settings.SSHHosts)
		nodes := m.sessions.nodes()
		if len(hosts) == 0 {
			return card(row(
				T("No SSH hosts configured yet."),
				T("Add a remote server over SSH to run agents, browse files, inspect git diffs, and forward ports without configuring IVNP."),
				ui.Button(T("Add SSH host…"), func(ggui.UI) { m.openAddSSHHost(nil) }).Outline(),
			))
		}
		rows := make([]ggui.Widget, 0, len(hosts))
		for _, h := range hosts {
			host := h
			live, hasLive := nodeIn(nodes, host.NodeID())
			rows = append(rows, sshHostCardRow(m, host, live, hasLive))
		}
		return widget.Column(rows...).Gap(8).Stretch()
	})
	return widget.Column(head, list).Gap(10).Stretch()
}

func sshHostCardRow(m *model, h config.SSHHost, live *protocol.Node, hasLive bool) ggui.Widget {
	var statusDot ggui.Widget
	var modeBadge string
	switch {
	case h.Disabled:
		statusDot = dot(skin.Muted)
		modeBadge = T("Disabled")
	case hasLive && live.GetLink() == protocol.LinkUp:
		statusDot = dot(skin.DotRunning)
		if live.HasFeature(sshremote.FeatureSSHDaemon) {
			modeBadge = T("SSH · makod")
		} else {
			modeBadge = T("SSH · direct")
		}
	case hasLive && live.GetLink() == protocol.LinkLinking:
		statusDot = dot(skin.DotWaiting)
		modeBadge = T("SSH")
	default:
		statusDot = dot(skin.DotDown)
		modeBadge = T("SSH")
	}

	badge := widget.Box(widget.Text(modeBadge).Size(11).Color(skin.Muted)).Pad(1, 6).Radius(4).Border(1, skin.Border)
	var metaParts []string
	metaParts = append(metaParts, h.DisplayAddr())
	if hasLive && live.Platform() != "" {
		metaParts = append(metaParts, live.Platform())
	}
	if h.DefaultDir != "" {
		metaParts = append(metaParts, h.DefaultDir)
	}
	if h.ProxyJump != "" {
		metaParts = append(metaParts, Tf("via %s", h.ProxyJump))
	}

	var actions []ggui.Widget
	if !h.Disabled && hasLive && reachable(live) {
		id := hostID(h)
		if !live.HasFeature(sshremote.FeatureSSHDaemon) {
			actions = append(actions, iconButton("cloud-download", T("Install makod"), func() {
				m.openEditSSHHost(h)
				m.installSSHHostMakod()
			}))
		}
		actions = append(actions,
			iconButton("hard-drive", T("Browse files"), func() { m.openBrowser(id, cmpOr(h.DefaultDir, "~"), "") }),
			iconButton("arrow-right-left", T("Forward a port…"), func() { m.askTunnel(id) }),
		)
	}
	if h.Disabled {
		actions = append(actions, ui.Button(T("Connect"), func(ggui.UI) { m.setSSHHostDisabled(h.ID, false) }).Outline())
	} else {
		if hasLive && linkDown(live) {
			actions = append(actions, relinkButton(m, live))
		}
		actions = append(actions, ui.Button(T("Disconnect"), func(ggui.UI) { m.setSSHHostDisabled(h.ID, true) }).Outline())
	}
	actions = append(actions,
		iconButton("pencil", T("Edit SSH host"), func() { m.openEditSSHHost(h) }),
		iconButton("trash-2", T("Remove SSH host"), func() { m.removeSSHHost(h) }),
	)

	cols := []ggui.Widget{
		widget.Row(widget.Text(h.DisplayName()).Size(13).Weight(ggui.WeightMedium), statusDot, badge).Gap(8).Align(widget.AlignCenter),
		widget.Text(strings.Join(metaParts, " · ")).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis(),
	}
	if !h.Disabled && hasLive && linkDown(live) {
		cols = append(cols, nodeLinkLine(m, live))
	}

	return widget.Box(widget.Row(
		icon("server").Size(16),
		widget.Expanded(widget.Column(cols...).Gap(3).Stretch()),
		widget.Row(actions...).Gap(4).Align(widget.AlignCenter),
	).Gap(12).Align(widget.AlignCenter)).Pad(10).Radius(8).Fill(skin.Surface1).Border(1, skin.Border)
}

func hostID(h config.SSHHost) string { return h.NodeID() }

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// identityFileBrowseDir resolves a typed identity file path (which may be a
// file path, relative path, or start with ~) into a starting directory for the
// local file picker, aligned with sshremote.ResolveLocalIdentityFile (never
// reading the process working directory).
func identityFileBrowseDir(raw string) string {
	p := strings.TrimSpace(raw)
	home, _ := os.UserHomeDir()
	if p == "" {
		if home != "" {
			sshDir := filepath.Join(home, ".ssh")
			if fi, err := os.Stat(sshDir); err == nil && fi.IsDir() {
				return sshDir
			}
			return home
		}
		return ""
	}
	if p == "~" {
		return home
	}
	resolved := sshremote.ResolveLocalIdentityFile(p)
	if !filepath.IsAbs(resolved) {
		return ""
	}
	if fi, err := os.Stat(resolved); err == nil {
		if fi.IsDir() {
			return resolved
		}
		return filepath.Dir(resolved)
	}
	if !filepath.IsAbs(p) && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) && home != "" {
		for _, cand := range []string{filepath.Join(home, ".ssh", p), filepath.Join(home, p)} {
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				return cand
			}
		}
	}
	dir := filepath.Dir(resolved)
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return dir
	}
	return ""
}
