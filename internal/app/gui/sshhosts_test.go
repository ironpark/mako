package gui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestLaunchTabEnvironmentPickerShowsAddSSHHost(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	self := &protocol.Node{
		Id: "studio", Name: "MacStudio", Source: "self",
		Agents: []*protocol.AgentInfo{{Name: "claude"}},
	}
	sshNode := &protocol.Node{
		Id: "ssh:gpu1", Name: "GPU Box", Source: "ssh",
		TrustsUs: true, Link: protocol.LinkUp,
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDirect},
		Agents:   []*protocol.AgentInfo{{Name: "claude"}, {Name: "shell"}},
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self, sshNode})
	signal.Set(m.settings.SSHHosts, []config.SSHHost{{ID: "gpu1", Name: "GPU Box", Host: "gpu.local", DefaultDir: "~/work"}})
	signal.Set(m.sessions.Agents, []string{"claude"})

	l := m.openNew("studio", "/work/a")
	tabID := m.layout.peekActiveTab()

	p := ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, tabID, l) }, ggui.Sz(760, 340))
	defer p.Close()
	p.Frame()

	envBtn, ok := p.Semantics().Find(ggui.RoleMenu, T("Environment"))
	if !ok {
		t.Fatalf("missing Environment picker button:\n%s", p.Semantics().String())
	}
	p.Click(envBtn.Rect.Origin.Add(ggui.Pt(envBtn.Rect.Size.W/2, envBtn.Rect.Size.H/2)))
	p.Frame()
	p.Frame()

	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, T("Add SSH host…")); !ok {
		t.Fatalf("Environment menu missing 'Add SSH host…':\n%s", p.Semantics().String())
	}
	sshItem, ok := p.Semantics().Find(ggui.RoleMenuItem, "GPU Box (SSH)")
	if !ok {
		t.Fatalf("Environment menu missing SSH host item:\n%s", p.Semantics().String())
	}
	p.Click(sshItem.Rect.Origin.Add(ggui.Pt(sshItem.Rect.Size.W/2, sshItem.Rect.Size.H/2)))
	p.Frame()

	got := signal.Peek(l.Form)
	if got.NodeID != "ssh:gpu1" || got.Project != "~/work" {
		t.Fatalf("after selecting SSH host: form = (%q, %q), want (ssh:gpu1, ~/work)", got.NodeID, got.Project)
	}
}

func TestSSHHostDialogFillAndSave(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")

	// The test supplies ConfigHosts itself: what the dialog's own scan of
	// ~/.ssh/config posts back is dropped, so it cannot overwrite them.
	m.post = func(func()) {}
	var savedNodeID string
	m.openAddSSHHost(func(id string) { savedNodeID = id })
	signal.Set(m.settings.SSH.ConfigHosts, []sshremote.ConfigHost{
		{Alias: "dev-gpu", HostName: "10.0.0.9", User: "ubuntu", Port: 2222, IdentityFile: "~/.ssh/gpu"},
	})
	m.settings.SSH.fillFromConfig(signal.Peek(m.settings.SSH.ConfigHosts)[0])
	signal.Set(m.settings.SSH.DefaultDir, "~/ml")
	m.submitSSHHost()
	m.persist.sync()

	if signal.Peek(m.settings.SSH.Open) {
		t.Fatalf("dialog remained open with err=%q", signal.Peek(m.settings.SSH.Err))
	}
	if !config.IsSSHNodeID(savedNodeID) {
		t.Fatalf("savedNodeID = %q, want ssh:<id>", savedNodeID)
	}
	hosts := signal.Peek(m.settings.SSHHosts)
	if len(hosts) != 1 || hosts[0].Name != "dev-gpu" || hosts[0].Port != 2222 || hosts[0].DefaultDir != "~/ml" {
		t.Fatalf("saved hosts = %+v", hosts)
	}

	// Verify persisted to config.json.
	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.SSHHosts) != 1 || reloaded.SSHHosts[0].Host != "dev-gpu" {
		t.Fatalf("reloaded SSHHosts = %+v", reloaded.SSHHosts)
	}

	// Verify Settings ▸ Your devices renders SSH hosts section cleanly.
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "local", Name: "Mac", Source: "self"},
		{Id: hosts[0].NodeID(), Name: "dev-gpu", Source: "ssh", TrustsUs: true, Link: protocol.LinkUp, Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon}},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return deviceSettings(m) }, ggui.Sz(840, 600))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Add SSH host…")); !ok {
		t.Fatalf("deviceSettings missing Add SSH host button:\n%s", p.Semantics().String())
	}

	// Verify Host Config modal exposes the Install makod action.
	m.openEditSSHHost(hosts[0])
	dp := ggui.ProbeBuilder(func() ggui.Widget { return sshHostForm(m, T("Save")) }, ggui.Sz(560, 620))
	defer dp.Close()
	dp.Frame()
	if _, ok := dp.Semantics().Find(ggui.RoleButton, T("Install makod")); !ok {
		t.Fatalf("sshHostForm missing Install makod button:\n%s", dp.Semantics().String())
	}
}

// A connection name alone is enough when ~/.ssh/config declares it as a Host
// alias: the alias becomes the target, and OpenSSH applies its settings.
func TestSSHHostDialogNameOnlyUsesConfigAlias(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host dev-gpu\n  HostName 10.0.0.9\n  User ubuntu\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return sshHostForm(m, T("Add host")) }, ggui.Sz(560, 620))
	defer p.Close()
	// The dialog reads ~/.ssh/config off the UI goroutine and posts what it
	// found, which the probe runs on its frames.
	m.post = p.Post
	m.openAddSSHHost(nil)
	probeUntil(t, p, "the ~/.ssh/config scan", func() bool { return len(signal.Peek(m.settings.SSH.ConfigHosts)) == 1 })
	addEnabled := func() bool {
		p.Frame()
		n, ok := p.Semantics().Find(ggui.RoleButton, T("Add host"))
		if !ok {
			t.Fatalf("sshHostForm missing Add host button:\n%s", p.Semantics().String())
		}
		return !n.Disabled
	}

	signal.Set(m.settings.SSH.Name, "not-in-config")
	if addEnabled() {
		t.Fatal("Add host is enabled for a name that ~/.ssh/config does not declare and no Host")
	}
	signal.Set(m.settings.SSH.Name, "dev-gpu")
	if !addEnabled() {
		t.Fatal("Add host is disabled for a ~/.ssh/config alias as the connection name")
	}
	m.submitSSHHost()
	m.persist.sync()
	if signal.Peek(m.settings.SSH.Open) {
		t.Fatalf("dialog remained open with err=%q", signal.Peek(m.settings.SSH.Err))
	}
	hosts := signal.Peek(m.settings.SSHHosts)
	if len(hosts) != 1 || hosts[0].Name != "dev-gpu" || hosts[0].Host != "dev-gpu" || hosts[0].User != "" {
		t.Fatalf("saved hosts = %+v, want one with Name and Host dev-gpu and no User", hosts)
	}
}

func TestSpaceAddFolderAllowsSSHHostConfigAndSelection(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	m.post = func(func()) {}
	self := &protocol.Node{Id: "local-mac", Name: "Mac", Source: "self"}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{{ID: "sp-1", Name: "Work"}, {ID: "sp-2", Name: "Lab"}},
	})

	// Clicking Space + -> "Add folder…" opens the Add folder dialog (not a
	// local-only picker) with target space preserved.
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(
			widget.Box(addProjectMenuFor(m, "sp-2")).Pad(8),
			addFolderDialog(m),
			sshHostDialog(m),
			folderPickerDialog(m),
		).Expand()
	}, ggui.Sz(840, 640))
	defer p.Close()
	p.Frame()

	plusBtn, ok := p.Semantics().Find(ggui.RoleMenu, T("Add a project"))
	if !ok {
		t.Fatalf("missing Add a project menu button:\n%s", p.Semantics().String())
	}
	p.Click(plusBtn.Rect.Origin.Add(ggui.Pt(plusBtn.Rect.Size.W/2, plusBtn.Rect.Size.H/2)))
	p.Frame()
	p.Frame()

	addFolderItem, ok := p.Semantics().Find(ggui.RoleMenuItem, T("Add folder…"))
	if !ok {
		t.Fatalf("missing Add folder… menu item:\n%s", p.Semantics().String())
	}
	p.Click(addFolderItem.Rect.Origin.Add(ggui.Pt(addFolderItem.Rect.Size.W/2, addFolderItem.Rect.Size.H/2)))
	p.Frame()
	p.Frame()

	if !signal.Peek(m.Proj.AddOpen) || !signal.Peek(m.Proj.AddStandalone) {
		t.Fatalf("expected Add folder dialog open in standalone mode, got open=%v standalone=%v",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.Proj.AddStandalone))
	}

	// Add folder dialog exposes "Add SSH host…".
	addSSHBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Add SSH host…"))
	if !ok {
		t.Fatalf("Add folder dialog missing 'Add SSH host…' button:\n%s", p.Semantics().String())
	}
	p.Click(addSSHBtn.Rect.Origin.Add(ggui.Pt(addSSHBtn.Rect.Size.W/2, addSSHBtn.Rect.Size.H/2)))
	p.Frame()

	if signal.Peek(m.Proj.AddOpen) || !signal.Peek(m.settings.SSH.Open) {
		t.Fatalf("expected SSH host dialog open over Add folder dialog, got addOpen=%v sshOpen=%v",
			signal.Peek(m.Proj.AddOpen), signal.Peek(m.settings.SSH.Open))
	}

	// Cancelling SSH host dialog restores the Add folder dialog.
	signal.Set(m.settings.SSH.Open, false)
	p.Frame()
	if !signal.Peek(m.Proj.AddOpen) {
		t.Fatal("closing SSH host dialog did not restore Add folder dialog")
	}

	// Open SSH host dialog again, save a host, and confirm Add folder selects it.
	addSSHBtn, ok = p.Semantics().Find(ggui.RoleButton, T("Add SSH host…"))
	if !ok {
		t.Fatalf("missing 'Add SSH host…' after restoring dialog:\n%s", p.Semantics().String())
	}
	p.Click(addSSHBtn.Rect.Origin.Add(ggui.Pt(addSSHBtn.Rect.Size.W/2, addSSHBtn.Rect.Size.H/2)))
	p.Frame()

	signal.Set(m.settings.SSH.Name, "GPU Box")
	signal.Set(m.settings.SSH.Host, "gpu.local")
	signal.Set(m.settings.SSH.DefaultDir, "/srv/ml")
	m.submitSSHHost()
	m.persist.sync()
	p.Frame()

	if signal.Peek(m.settings.SSH.Open) || !signal.Peek(m.Proj.AddOpen) {
		t.Fatalf("after saving SSH host: sshOpen=%v addOpen=%v err=%q",
			signal.Peek(m.settings.SSH.Open), signal.Peek(m.Proj.AddOpen), signal.Peek(m.settings.SSH.Err))
	}
	hosts := signal.Peek(m.settings.SSHHosts)
	if len(hosts) != 1 {
		t.Fatalf("saved SSHHosts = %+v, want 1", hosts)
	}
	wantNode := hosts[0].NodeID()
	if got := signal.Peek(m.Proj.AddNode); got != wantNode {
		t.Fatalf("AddNode = %q, want %q", got, wantNode)
	}
	if got := signal.Peek(m.Proj.AddPath); got != "/srv/ml" {
		t.Fatalf("AddPath = %q, want /srv/ml", got)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Edit SSH host")); !ok {
		t.Fatalf("Add folder dialog missing 'Edit SSH host' button for selected SSH host:\n%s", p.Semantics().String())
	}

	// Verify the folder picker view (opened via Browse…) has NO SSH config UI.
	signal.Set(m.Proj.AddOpen, false)
	m.Pick.Node = wantNode
	m.Pick.Home = "/home/ubuntu"
	m.Pick.reset("/srv/ml")
	signal.Set(m.Pick.On, true)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Add SSH host…")); ok {
		t.Fatalf("folderPickerDialog must not expose 'Add SSH host…':\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Edit SSH host")); ok {
		t.Fatalf("folderPickerDialog must not expose 'Edit SSH host':\n%s", p.Semantics().String())
	}
	signal.Set(m.Pick.On, false)
	signal.Set(m.Proj.AddOpen, true)
	p.Frame()

	// Submitting keeps the remote folder in the sidebar under the target space.
	m.submitAddFolder()
	if signal.Peek(m.Proj.AddOpen) {
		t.Fatalf("Add folder dialog stayed open with err=%q", signal.Peek(m.Proj.AddErr))
	}
	projects := signal.Peek(m.Prefs).Projects
	if len(projects) != 1 || projects[0].Node != wantNode || projects[0].Path != "/srv/ml" {
		t.Fatalf("Prefs.Projects = %+v, want [{%s /srv/ml}]", projects, wantNode)
	}
	sp2 := signal.Peek(m.Spaces).Spaces[1]
	if len(sp2.Projects) != 1 {
		t.Fatalf("target space sp-2 projects = %v, want 1 placed project", sp2.Projects)
	}
}

func TestHomeRelativePathAndIdentityBrowseDir(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "~"},
		{".", "~"},
		{"./", "~"},
		{`.\`, "~"},
		{"~", "~"},
		{"~/", "~"},
		{`~\`, "~"},
		{"~/projects", "~/projects"},
		{`~\projects`, "~/projects"},
		{`~\work\app`, "~/work/app"},
		{"projects", "~/projects"},
		{"./work/app", "~/work/app"},
		{`.\work\app`, "~/work/app"},
		{`a\b`, `~/a\b`},
	} {
		if got := homeRelativePath(tc.in); got != tc.want {
			t.Errorf("homeRelativePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(keyFile, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Put a shadowing file and directory in CWD to verify identityFileBrowseDir never reads CWD.
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "id_ed25519"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, "cwd_only_dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)

	if got := identityFileBrowseDir(""); got != sshDir {
		t.Fatalf("identityFileBrowseDir(\"\") = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir("~/.ssh/id_ed25519"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(~/.ssh/id_ed25519) = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir(`~\.ssh\id_ed25519`); got != sshDir {
		t.Fatalf("identityFileBrowseDir(~\\.ssh\\id_ed25519) = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir(".ssh/id_ed25519"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(.ssh/id_ed25519) = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir("id_ed25519"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(id_ed25519) = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir(".ssh"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(.ssh) = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir("cwd_only_dir"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(cwd_only_dir) = %q, want %q (not CWD)", got, sshDir)
	}
}

func TestOpenBrowserNonAbsoluteResolveDoesNotRecurse(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	for _, bad := range []string{"", "relative/dir", "~", "."} {
		m := newModel(config.Default(), "")
		calls := 0
		opened := ""
		m.resolveBrowserPath("ssh:gpu1", "projects", func(node, path string, done, fail func(string)) {
			calls++
			if calls > 1 {
				t.Fatalf("resolveBrowserPath(%q) recursed (%d calls)", bad, calls)
			}
			done(bad)
		}, func(absPath string) {
			opened = absPath
		})
		if calls != 1 {
			t.Fatalf("resolveBrowserPath(%q) calls = %d, want 1", bad, calls)
		}
		if opened != "" {
			t.Fatalf("resolveBrowserPath(%q) opened %q, want empty", bad, opened)
		}
		if m.toaster.Len() != 1 {
			t.Fatalf("resolveBrowserPath(%q) toasts = %d, want 1", bad, m.toaster.Len())
		}
	}

	// Valid absolute path opens once with no error toast.
	m := newModel(config.Default(), "")
	opened := ""
	m.resolveBrowserPath("ssh:gpu1", "projects", func(node, path string, done, fail func(string)) {
		if path != "~/projects" {
			t.Fatalf("resolved query path = %q, want ~/projects", path)
		}
		done("/home/dev/projects")
	}, func(absPath string) {
		opened = absPath
	})
	if opened != "/home/dev/projects" {
		t.Fatalf("opened = %q, want /home/dev/projects", opened)
	}
	if m.toaster.Len() != 0 {
		t.Fatalf("unexpected error toast on valid resolved path: %d", m.toaster.Len())
	}
}

// What a test of a host says shows only in the dialog it was begun in, and
// only while its fields still name that host.
func TestSSHHostTestAnswersItsOwnDialog(t *testing.T) {
	hostA := config.SSHHost{ID: "a", Name: "A", Host: "a.example"}
	for name, then := range map[string]func(m *model){
		"another host opened": func(m *model) { m.openEditSSHHost(config.SSHHost{ID: "b", Name: "B", Host: "b.example"}) },
		"opened again":        func(m *model) { m.openEditSSHHost(hostA) },
		"host changed":        func(m *model) { signal.Set(m.settings.SSH.Host, "c.example") },
	} {
		t.Run(name, func(t *testing.T) {
			answer := make(chan struct{})
			m, run := answeredModel(t, func(a asked) {
				if a.GetTestSshHost() != nil {
					<-answer
					a.reply(protocol.TypeSSHHostTestResult, &protocol.SSHHostTestResult{Os: "linux", Arch: "amd64", MakodPath: "/usr/bin/makod"})
				}
			})
			post, ran := m.post, 0
			m.post = func(fn func()) { post(func() { fn(); ran++ }) }
			a := m.settings.SSH
			m.openEditSSHHost(hostA)
			run("the scan of ~/.ssh/config", func() bool { return ran == 1 })
			m.testSSHHostDraft()
			then(m)
			want := 2 // the test's end
			if name != "host changed" {
				want++ // and the scan of the dialog opened since
			}
			close(answer)
			run("the test's end", func() bool { return ran == want })
			if signal.Peek(a.Testing) || signal.Peek(a.TestOK) || signal.Peek(a.HasMakod) || signal.Peek(a.TestMsg) != "" {
				t.Fatalf("host %s: testing=%v ok=%v makod=%v msg=%q", signal.Peek(a.Host),
					signal.Peek(a.Testing), signal.Peek(a.TestOK), signal.Peek(a.HasMakod), signal.Peek(a.TestMsg))
			}
		})
	}
}

// An install goes on as its dialog closes, showing in no other host's, and
// again in the next for its own host, which starts no second one.
func TestSSHHostInstallShowsOnlyForItsHost(t *testing.T) {
	useEnglish(t)
	steps := make(chan *protocol.SSHHostInstallEvent)
	begun := make(chan struct{}, 8)
	m, run := answeredModel(t, func(a asked) {
		if a.GetInstallSshHost() != nil {
			begun <- struct{}{}
			for ev := range steps {
				a.reply(protocol.TypeSSHHostInstallEvent, ev)
			}
		}
	})
	a := m.settings.SSH
	hostA, hostB := config.SSHHost{ID: "a", Name: "A", Host: "a.example"}, config.SSHHost{ID: "b", Name: "B", Host: "b.example"}
	msg := func(want string) func() bool { return func() bool { return signal.Peek(a.InstallMsg) == want } }
	post, ran := m.post, 0
	m.post = func(fn func()) { post(func() { fn(); ran++ }) }
	open := func(h config.SSHHost) {
		t.Helper()
		m.openEditSSHHost(h)
		want := ran + 1
		run("the scan of ~/.ssh/config", func() bool { return ran == want })
	}

	open(hostA)
	m.installSSHHostMakod()
	<-begun
	steps <- &protocol.SSHHostInstallEvent{Step: "Building"}
	run("the first step", msg("Building"))

	open(hostB)
	if signal.Peek(a.Installing) || signal.Peek(a.InstallMsg) != "" {
		t.Fatalf("B opened: installing=%v msg=%q", signal.Peek(a.Installing), signal.Peek(a.InstallMsg))
	}
	steps <- &protocol.SSHHostInstallEvent{Step: "Uploading"}
	want := ran + 1
	run("the second step", func() bool { return ran == want })
	if signal.Peek(a.Installing) || signal.Peek(a.InstallMsg) != "" {
		t.Fatalf("B's dialog shows A's install: msg=%q", signal.Peek(a.InstallMsg))
	}

	open(hostA)
	if !signal.Peek(a.Installing) || !msg("Uploading")() {
		t.Fatalf("A opened again: installing=%v msg=%q", signal.Peek(a.Installing), signal.Peek(a.InstallMsg))
	}
	m.installSSHHostMakod() // no second one
	steps <- &protocol.SSHHostInstallEvent{Done: true, RemotePath: "/opt/makod", Version: "v9"}
	run("the install's end", func() bool { return !signal.Peek(a.Installing) })
	if got := signal.Peek(a.InstallMsg); !signal.Peek(a.InstallOK) || !strings.Contains(got, "/opt/makod") {
		t.Fatalf("installed: ok=%v msg=%q", signal.Peek(a.InstallOK), got)
	}
	close(steps)
	if len(begun) != 0 {
		t.Fatalf("%d more installs begun", len(begun))
	}
	if open(hostA); signal.Peek(a.Installing) {
		t.Fatal("an install that ended still shows")
	}
}

// A test uses the host's extra flags, through the daemon if it takes them,
// and from the window itself if it is too old to.
func TestSSHHostTestKeepsExtraFlags(t *testing.T) {
	flags := []string{"-o", "HostKeyAlias=box"}
	for name, revision := range map[string]int64{"daemon": protocol.Revision, "older daemon": protocol.RevisionSSHExtraArgs - 1} {
		t.Run(name, func(t *testing.T) {
			ran := filepath.Join(t.TempDir(), "args")
			ssh := filepath.Join(t.TempDir(), "ssh")
			if err := os.WriteFile(ssh, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+ran+"'\nexit 255\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			old := sshremote.SSHBinary
			sshremote.SSHBinary = ssh
			t.Cleanup(func() { sshremote.SSHBinary = old })
			daemonGot := make(chan []string, 1)
			m, run := answeredModel(t, func(a asked) {
				if req := a.GetTestSshHost(); req != nil {
					daemonGot <- req.GetHost().GetExtraArgs()
					a.reply(protocol.TypeError, &protocol.Error{Message: "no route to host"})
				}
			})
			signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Revision: revision}})
			m.openEditSSHHost(config.SSHHost{ID: "a", Name: "A", Host: "a.example", ExtraArgs: flags})
			m.testSSHHostDraft()
			run("the test's end", func() bool { return !signal.Peek(m.settings.SSH.Testing) })
			var got []string
			if revision == protocol.Revision {
				got = <-daemonGot
			} else {
				body, err := os.ReadFile(ran)
				if err != nil {
					t.Fatal(err)
				}
				got = strings.Fields(string(body))
			}
			if !slices.Contains(got, flags[1]) {
				t.Fatalf("ran with %q, want %q among them", got, flags)
			}
		})
	}
}
