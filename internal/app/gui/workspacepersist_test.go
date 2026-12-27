package gui

import (
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
)

// uiQueue stands in for the window's Post: what is posted runs when the
// test runs the queue, as the UI goroutine would at its next frame.
type uiQueue struct {
	mu  sync.Mutex
	fns []func()
}

func (q *uiQueue) post(fn func()) { q.mu.Lock(); q.fns = append(q.fns, fn); q.mu.Unlock() }

// returnsWithin fails the test unless fn returns before d.
func returnsWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked", what)
	}
}

// Settings that write config.json do not wait, on the UI goroutine, for
// its lock, which the daemon may hold: the switch shows the change at
// once, and the file is written once the lock is let go. What is written
// takes in its own section alone, so a save of another landing meanwhile
// is not rolled back.
func TestWorkspaceConfigWritesWaitOffTheUIGoroutine(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	var ui uiQueue
	m.post = ui.post

	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := config.LockFile(path) // the daemon writing config.json
	if err != nil {
		t.Fatal(err)
	}
	returnsWithin(t, time.Second, "settings changed while config.json is locked", func() {
		m.setPluginSync(false)
		m.setAgentSync(false)
		m.addProjectDir("~/Work")
	})
	if signal.Peek(m.settings.PluginSync) || signal.Peek(m.settings.AgentSync) {
		t.Fatal("the switches did not show the change at once")
	}
	// A save of another section, the Settings form's, lands meanwhile.
	m.cfg.Name = "saved-meanwhile"
	unlock()
	m.persist.sync()

	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Workspace.PluginsEnabled() || loaded.Workspace.AgentsEnabled() || !slices.Contains(loaded.ProjectDirs, "~/Work") {
		t.Fatalf("config.json: workspace %+v, project dirs %v", loaded.Workspace, loaded.ProjectDirs)
	}
	if !slices.Contains(signal.Peek(m.settings.ProjectDirs), "~/Work") || m.cfg.Workspace.PluginsEnabled() {
		t.Fatalf("the window did not take in what was written: dirs %v, workspace %+v", signal.Peek(m.settings.ProjectDirs), m.cfg.Workspace)
	}
	if m.cfg.Name != "saved-meanwhile" {
		t.Fatalf("taking in the write rolled the name back to %q", m.cfg.Name)
	}
}

// The jobs of the persister run one at a time in the order asked for, and
// what they hand back runs on the UI goroutine in that order; a job waiting
// under a key is replaced by a later one under it.
func TestThemeWritesAreSerializedAndCoalesced(t *testing.T) {
	var ui uiQueue
	p := newPersister(func() func(func()) { return ui.post })
	gate := make(chan struct{})
	var mu sync.Mutex
	var ran, took []string
	job := func(name string) func() func() {
		return func() func() {
			mu.Lock()
			ran = append(ran, name)
			mu.Unlock()
			return func() { took = append(took, name) }
		}
	}
	returnsWithin(t, time.Second, "asking for writes while one is under way", func() {
		p.do("", func() func() { <-gate; return nil }) // under way
		p.do("theme:a", job("a1"))
		p.do("", job("x"))
		p.do("theme:a", job("a2"))
		p.do("theme:b", job("b"))
	})
	close(gate)
	p.sync()
	if want := []string{"a2", "x", "b"}; !slices.Equal(ran, want) {
		t.Fatalf("ran %v, want %v", ran, want)
	}
	if want := []string{"a2", "x", "b"}; !slices.Equal(took, want) {
		t.Fatalf("took in %v, want %v", took, want)
	}
}

// A theme's colours changed on the UI goroutine reach its file, and a
// theme deleted while a write of it waits is not written back.
func TestThemeFilesAreWrittenOffTheUIGoroutine(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	var ui uiQueue
	m.post = ui.post
	p := skin.Dark
	p.Name = "Mine"
	m.writeTheme("Mine", p)
	m.persist.sync()
	if _, ok := loadThemes()["Mine"]; !ok {
		t.Fatal("the theme was not written")
	}

	gate := make(chan struct{})
	m.persist.do("", func() func() { <-gate; return nil })
	m.writeTheme("Mine", p)
	deleted := false
	m.deleteThemeFile("Mine", func() { deleted = true })
	close(gate)
	m.persist.sync()
	if _, ok := loadThemes()["Mine"]; ok || !deleted {
		t.Fatalf("after the delete: theme on disk %v, deleted %v", ok, deleted)
	}
}

// lockedConfig is a window on the config.json given, which the daemon is
// writing until unlock.
func lockedConfig(t *testing.T, cfg *config.Config) (m *model, ui *uiQueue, unlock func()) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m, ui = newModel(cfg, ""), &uiQueue{}
	m.post = ui.post
	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	release, err := config.LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock = sync.OnceFunc(release)
	t.Cleanup(func() { unlock(); m.persist.wait() })
	return m, ui, unlock
}

// whileLocked fails the test if fn, run on the test's goroutine as the UI
// goroutine runs it, waits for config.json, which unlock lets go of then.
func whileLocked(t *testing.T, unlock func(), what string, fn func()) {
	t.Helper()
	letGo := time.AfterFunc(5*time.Second, unlock)
	fn()
	if !letGo.Stop() {
		t.Fatalf("%s waited for config.json", what)
	}
}

// No setting saved at once has the UI goroutine wait for config.json, and
// each reaches it, with none rolling another back.
func TestEverySettingIsSavedOffTheUIGoroutine(t *testing.T) {
	useEnglish(t)
	cfg := config.Default()
	cfg.SSHHosts = config.NormalizeSSHHosts([]config.SSHHost{{Name: "held", Host: "held.example"}, {Name: "gone", Host: "gone.example"}})
	cfg.JSRuntime.Plugin.MemoryMiB = 64
	held, gone := cfg.SSHHosts[0], cfg.SSHHosts[1]
	m, _, unlock := lockedConfig(t, cfg)

	click := func(w func(*model) ggui.Widget, role ggui.Role, label string) func() {
		p := ggui.ProbeBuilder(func() ggui.Widget { return w(m) }, ggui.Sz(900, 900))
		t.Cleanup(p.Close)
		p.Frame()
		return func() {
			n, ok := p.Semantics().Find(role, label)
			if !ok {
				t.Errorf("no %s:\n%s", label, p.Semantics())
				return
			}
			p.Click(n.Rect.Center())
		}
	}
	profiles := click(daemonProfiling, ggui.RoleSwitch, T("Serve daemon profiles"))
	plugins := click(jsRuntimeSettingsCard, ggui.RoleButton, T("Reset to defaults"))
	for _, c := range []struct {
		what string
		save func()
	}{
		{"the handoff budget", func() { m.setHandoffBudget(8000) }},
		{"the agents' MCP mode", func() { m.setAgentMCPMode(agentspec.MCPModeCode) }},
		{"the isolated home", func() { m.persistIsolateHome(!cfg.IsolateHome) }},
		{"an MCP server's switch", func() { m.setMCPServerEnabled("lsp", false) }},
		{"an MCP server's settings", func() { m.saveMCPServerSettings("lsp", []byte(`{"a":1}`)) }},
		{"an SSH host's switch", func() { m.setSSHHostDisabled(held.ID, true) }},
		{"an SSH host removed", func() { m.removeSSHHost(gone) }},
		{"a new SSH host", func() {
			m.openAddSSHHost(nil)
			signal.Set(m.settings.SSH.Host, "new.example")
			m.submitSSHHost()
			m.submitSSHHost() // as a second Enter
		}},
		{"the daemon's profiles", profiles},
		{"the runtime's limits", plugins},
		{"the Settings form", func() {
			signal.Update(m.settings.Host, func(d hostDraft) hostDraft { d.Name = "renamed"; return d })
			m.saveHostMerged()
		}},
	} {
		whileLocked(t, unlock, c.what, c.save)
	}
	if signal.Peek(m.settings.HandoffBudget) != 8000 || signal.Peek(m.ext.MCPServers)["lsp"].On() {
		t.Error("what was set does not show before it is written")
	}
	if !signal.Peek(m.settings.SSH.Open) {
		t.Error("the host's dialog closed before the host was written")
	}
	unlock()
	m.persist.sync()

	got, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	for _, h := range got.SSHHosts {
		hosts = append(hosts, h.Host)
		if h.ID == held.ID && !h.Disabled {
			t.Error("the host is not disabled in config.json")
		}
	}
	if !slices.Equal(hosts, []string{"held.example", "new.example"}) {
		t.Errorf("hosts in config.json: %q", hosts)
	}
	srv := got.ContextServers["lsp"]
	if got.Handoff.BudgetTokens != 8000 || got.AgentMCPMode != agentspec.MCPModeCode || got.IsolateHome == config.Default().IsolateHome ||
		srv.On() || len(srv.Settings) == 0 || got.PprofAddr == "" || got.JSRuntime.Plugin.MemoryMiB != 0 || got.Name != "renamed" {
		t.Errorf("config.json is %+v", got)
	}
	if m.cfg.Name != "renamed" || m.cfg.Handoff.BudgetTokens != 8000 || len(m.cfg.SSHHosts) != 2 || m.cfg.PprofAddr != got.PprofAddr {
		t.Errorf("the window holds %+v", m.cfg)
	}
	if signal.Peek(m.settings.SSH.Open) {
		t.Error("the host's dialog is open after it was written")
	}
}

// What is typed into the Settings form while it is being written stays
// typed, to be saved next, and what was written is no edit any more.
func TestTheFormTypedInDuringItsSaveKeepsIt(t *testing.T) {
	m, _, unlock := lockedConfig(t, config.Default())
	set := func(edit func(*hostDraft)) {
		signal.Update(m.settings.Host, func(d hostDraft) hostDraft { edit(&d); return d })
	}
	set(func(d *hostDraft) { d.Name = "first" })
	whileLocked(t, unlock, "the form's save", m.saveHostMerged)
	set(func(d *hostDraft) { d.SSHKey = "~/.ssh/typed" })
	unlock()
	m.persist.sync()
	if d := signal.Peek(m.settings.Host); d.Name != "first" || d.SSHKey != "~/.ssh/typed" {
		t.Fatalf("the form holds name %q, key %q", d.Name, d.SSHKey)
	}
	if got, err := config.Load(); err != nil || got.Name != "first" || got.SSHKey != config.Default().SSHKey {
		t.Fatalf("config.json has name %q, key %q (%v)", got.Name, got.SSHKey, err)
	}
	m.saveHostMerged()
	m.persist.sync()
	if got, err := config.Load(); err != nil || got.Name != "first" || got.SSHKey != "~/.ssh/typed" {
		t.Fatalf("saved again: name %q, key %q (%v)", got.Name, got.SSHKey, err)
	}
}

// A write that failed is told of, and what was shown ahead of it goes back;
// the host's dialog stays open with what was typed.
func TestASettingNotWrittenGoesBack(t *testing.T) {
	useEnglish(t)
	cfg := config.Default()
	m, _, unlock := lockedConfig(t, cfg)
	was := signal.Peek(m.settings.HandoffBudget)
	whileLocked(t, unlock, "the saves", func() {
		m.setHandoffBudget(was + 1000)
		m.openAddSSHHost(nil)
		signal.Set(m.settings.SSH.Host, "new.example")
		m.submitSSHHost()
	})
	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"name":`), 0o600); err != nil {
		t.Fatal(err)
	}
	unlock()
	m.persist.sync()
	if got := signal.Peek(m.settings.HandoffBudget); got != was {
		t.Errorf("the budget shows %d, want %d back", got, was)
	}
	if a := m.settings.SSH; !signal.Peek(a.Open) || signal.Peek(a.Err) == "" || signal.Peek(a.Host) != "new.example" || a.saving != nil {
		t.Errorf("the dialog: open %v, err %q, host %q", signal.Peek(a.Open), signal.Peek(a.Err), signal.Peek(a.Host))
	}
}
