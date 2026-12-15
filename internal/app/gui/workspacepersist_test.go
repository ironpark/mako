package gui

import (
	"slices"
	"sync"
	"testing"
	"time"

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
