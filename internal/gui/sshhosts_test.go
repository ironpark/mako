package gui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/sshremote"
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
	m.Conn.Set(connState{OK: true, Self: self})
	m.Nodes.Set([]*protocol.Node{self, sshNode})
	m.SSHHosts.Set([]config.SSHHost{{ID: "gpu1", Name: "GPU Box", Host: "gpu.local", DefaultDir: "~/work"}})
	m.Agents.Set([]string{"claude"})

	l := m.openNew("studio", "/work/a")
	tabID := ggui.Peek(m.Selected)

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

	got := ggui.Peek(l.Form)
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
	m.SSH.ConfigHosts.Set([]sshremote.ConfigHost{
		{Alias: "dev-gpu", HostName: "10.0.0.9", User: "ubuntu", Port: 2222, IdentityFile: "~/.ssh/gpu"},
	})
	m.SSH.fillFromConfig(ggui.Peek(m.SSH.ConfigHosts)[0])
	m.SSH.DefaultDir.Set("~/ml")
	m.submitSSHHost()

	if ggui.Peek(m.SSH.Open) {
		t.Fatalf("dialog remained open with err=%q", ggui.Peek(m.SSH.Err))
	}
	if !config.IsSSHNodeID(savedNodeID) {
		t.Fatalf("savedNodeID = %q, want ssh:<id>", savedNodeID)
	}
	hosts := ggui.Peek(m.SSHHosts)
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

	// Verify Settings ▸ Nodes renders SSH hosts section cleanly.
	m.Nodes.Set([]*protocol.Node{
		{Id: "local", Name: "Mac", Source: "self"},
		{Id: hosts[0].NodeID(), Name: "dev-gpu", Source: "ssh", TrustsUs: true, Link: protocol.LinkUp, Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon}},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return nodeSettings(m) }, ggui.Sz(840, 600))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Add SSH host…")); !ok {
		t.Fatalf("nodeSettings missing Add SSH host button:\n%s", p.Semantics().String())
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
	probeUntil(t, p, "the ~/.ssh/config scan", func() bool { return len(ggui.Peek(m.SSH.ConfigHosts)) == 1 })
	addEnabled := func() bool {
		p.Frame()
		n, ok := p.Semantics().Find(ggui.RoleButton, T("Add host"))
		if !ok {
			t.Fatalf("sshHostForm missing Add host button:\n%s", p.Semantics().String())
		}
		return !n.Disabled
	}

	m.SSH.Name.Set("not-in-config")
	if addEnabled() {
		t.Fatal("Add host is enabled for a name that ~/.ssh/config does not declare and no Host")
	}
	m.SSH.Name.Set("dev-gpu")
	if !addEnabled() {
		t.Fatal("Add host is disabled for a ~/.ssh/config alias as the connection name")
	}
	m.submitSSHHost()
	if ggui.Peek(m.SSH.Open) {
		t.Fatalf("dialog remained open with err=%q", ggui.Peek(m.SSH.Err))
	}
	hosts := ggui.Peek(m.SSHHosts)
	if len(hosts) != 1 || hosts[0].Name != "dev-gpu" || hosts[0].Host != "dev-gpu" || hosts[0].User != "" {
		t.Fatalf("saved hosts = %+v, want one with Name and Host dev-gpu and no User", hosts)
	}
}

func TestHomeRelativePathAndIdentityBrowseDir(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "~"},
		{".", "~"},
		{"~", "~"},
		{"~/projects", "~/projects"},
		{"projects", "~/projects"},
		{"./work/app", "~/work/app"},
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
	if got := identityFileBrowseDir(""); got != sshDir {
		t.Fatalf("identityFileBrowseDir(\"\") = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir("~/.ssh/id_ed25519"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(~/.ssh/id_ed25519) = %q, want %q", got, sshDir)
	}
	if got := identityFileBrowseDir(".ssh/id_ed25519"); got != sshDir {
		t.Fatalf("identityFileBrowseDir(.ssh/id_ed25519) = %q, want %q", got, sshDir)
	}
}
