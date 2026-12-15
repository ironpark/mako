package gui

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func newDaemonBackedModel(t *testing.T) (*model, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	signal.Set(m.sessions.Conn, connState{OK: true, Self: d.Self()})
	signal.Set(m.sessions.Nodes, []*protocol.Node{d.Self()})
	signal.Set(m.sessions.Agents, []string{"claude", "claude:reviewer", "codex"})
	t.Cleanup(func() { m.link.hangUp() })
	dir, _ := config.MetaPromptsDir()
	return m, dir
}

// Settings ▸ Meta Prompts saves, renames, reverts, and deletes through the
// daemon RPCs (SaveMetaPrompt / DeleteMetaPrompt / ListMetaPrompts), including
// v2 tags, mode: workflow, and domain arg types.
func TestMetaPromptSettingsDaemonCRUD(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	pg := newMetaPromptPage(m)
	if err := pg.add("bad name"); err == nil {
		t.Fatal("a name with a space was taken")
	}
	if err := pg.add("review"); err != nil {
		t.Fatal(err)
	}
	if err := pg.add("review"); err == nil {
		t.Fatal("a name taken twice")
	}
	id := signal.Peek(pg.open)
	pg.update(id, func(d *metaPromptDraft) {
		d.Description = "Review a file"
		d.Agents = "claude, codex:fast"
		d.Tags = "code, review"
		d.Mode = spec.ModeWorkflow
		d.Body = "Review {{file}} in {{tone}} tone as {{agent}}."
	})
	pg.addArg(id)
	pg.addArg(id)
	pg.update(id, func(d *metaPromptDraft) {
		d.Args[0].Name, d.Args[0].Type, d.Args[0].Required = "file", spec.File, true
		d.Args[1].Name, d.Args[1].Type, d.Args[1].Options, d.Args[1].Default = "tone", spec.Select, "kind, blunt", "kind"
	})
	pg.save(id)
	if e := signal.Peek(pg.drafts)[0].Err; e != "" {
		t.Fatalf("save: %s", e)
	}
	got, broken := spec.LoadDirStatic(dir)
	if len(got) != 1 || len(broken) != 0 {
		t.Fatalf("read back %v, %v", got, broken)
	}
	mp := got[0]
	if mp.Name != "review" || mp.Mode != spec.ModeWorkflow || strings.Join(mp.Tags, ",") != "code,review" || strings.Join(mp.Agents, ",") != "claude,codex:fast" || mp.Usage() != "<file:file> [tone:kind|blunt=kind]" {
		t.Fatalf("saved %+v, usage %s", mp, mp.Usage())
	}
	if signal.Peek(pg.drafts)[0].edited() {
		t.Fatal("a saved meta prompt reads as edited")
	}

	// Unknown variable is rejected before saving.
	pg.update(id, func(d *metaPromptDraft) { d.Body = "{{nope}}" })
	pg.save(id)
	if e := signal.Peek(pg.drafts)[0].Err; !strings.Contains(e, "nope") {
		t.Fatalf("saved an invalid meta prompt: %q", e)
	}
	pg.revert(id)
	if d := signal.Peek(pg.drafts)[0]; d.edited() || d.Body != "Review {{file}} in {{tone}} tone as {{agent}}." {
		t.Fatalf("revert left %+v", d)
	}

	// Rename writes new file and deletes old via daemon RPCs.
	pg.update(id, func(d *metaPromptDraft) { d.Name = "check" })
	pg.save(id)
	if _, err := os.Stat(filepath.Join(dir, "review.md")); !os.IsNotExist(err) {
		t.Fatal("the old file stayed after a rename")
	}
	if _, err := os.Stat(filepath.Join(dir, "check.md")); err != nil {
		t.Fatal(err)
	}

	pg.remove(m, id)
	if got, _ := spec.LoadDirStatic(dir); len(got) != 0 || len(signal.Peek(pg.drafts)) != 0 {
		t.Fatal("a deleted meta prompt stayed")
	}
}

func TestMetaPromptSettingsRenders(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("---\nargs: [{name: x, type: select, options: [p, q]}]\n---\n{{x}}\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "broken.md"), []byte("{{nope}}"), 0o600)

	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "metaprompts") }, ggui.Sz(760, 1400))
	defer p.Close()
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{Tf("%s meta prompt", "a"), "broken.md"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("no %q on the page:\n%s", want, sem)
		}
	}
	item, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s meta prompt", "a"))
	if !ok {
		t.Fatalf("no meta prompt item:\n%s", sem)
	}
	p.Click(item.Rect.Origin.Add(ggui.Pt(10, item.Rect.Size.H/2)))
	for range 30 {
		p.Frame()
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, T("Meta prompt body")); !ok {
		t.Fatalf("the editor did not unfold:\n%s", p.Semantics().String())
	}
}

func TestMetaPromptSettingsBesideTheList(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("{{date}}\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "b.md"), []byte("{{repo}}\n"), 0o600)
	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "metaprompts") }, ggui.Sz(1100, 1000))
	defer p.Close()
	p.Frame()
	name := func() string {
		f, ok := p.Semantics().Find(ggui.RoleTextField, T("Meta prompt name"))
		if !ok {
			t.Fatalf("no editor beside the list:\n%s", p.Semantics().String())
		}
		return f.Value
	}
	if got := name(); got != "a" {
		t.Fatalf("shown %q first, want a", got)
	}
	item, _ := p.Semantics().Find(ggui.RoleButton, Tf("%s meta prompt", "b"))
	p.Click(item.Rect.Origin.Add(ggui.Pt(10, item.Rect.Size.H/2)))
	for range 5 {
		p.Frame()
	}
	if got := name(); got != "b" {
		t.Fatalf("shown %q once b was tapped", got)
	}
}

func TestMetaPromptAgentsPicker(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Agents, []string{"claude", "claude:work", "codex"})
	agents := ggui.State("elsewhere")
	p := ggui.NewProbe(ggui.Provide(ggui.ReducedMotionKey, true, widget.Row(metaPromptAgents(m, agents))), ggui.Sz(400, 500))
	defer p.Close()
	p.Tap(T("Meta prompt agents"))
	p.Tap(targetLabel("claude:work"))
	p.Tap(targetLabel("codex"))
	if got := signal.Peek(agents); got != "elsewhere, claude:work, codex" {
		t.Fatalf("checked %q", got)
	}
	p.Tap("elsewhere")
	if got := signal.Peek(agents); got != "claude:work, codex" {
		t.Fatalf("unchecked to %q", got)
	}
	p.Tap(T("Every agent"))
	if got := signal.Peek(agents); got != "" {
		t.Fatalf("every agent left %q", got)
	}
}

func TestSelectArgumentEditorRoundTripAndOptionChips(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "deploy.md"), []byte("---\nargs:\n  - name: env\n    type: select\n    options: [dev, fast mode, prod]\n    default: fast mode\n---\n{{env}}\n"), 0o600)

	pg := newMetaPromptPage(m)
	drafts := signal.Peek(pg.drafts)
	if len(drafts) != 1 || drafts[0].Args[0].Type != spec.Select || drafts[0].Args[0].Default != "fast mode" {
		t.Fatalf("loaded drafts = %+v", drafts)
	}
	id := drafts[0].ID
	signal.Set(pg.open, id)

	pg.addArg(id)
	pg.update(id, func(d *metaPromptDraft) { d.Args[1].Name = "region" })
	pg.moveArg(id, signal.Peek(pg.drafts)[0].Args[1].ID, -1)
	if got := signal.Peek(pg.drafts)[0].Args[0].Name; got != "region" {
		t.Fatalf("after moveArg up first = %q", got)
	}
	pg.moveArg(id, signal.Peek(pg.drafts)[0].Args[0].ID, 1)
	pg.removeArg(id, signal.Peek(pg.drafts)[0].Args[1].ID)

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(metaPromptEditor(m, pg, pg.draft(id))) }, ggui.Sz(800, 1200))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Remove option %s", "fast mode")); !ok {
		t.Fatalf("missing interactive option chip remove button:\n%s", p.Semantics().String())
	}
}

func TestMetaPromptSettingsOpenTheReference(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("{{date}}\n"), 0o600)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, settingsContent(m, "metaprompts"))
	}, ggui.Sz(1100, 1000))
	defer p.Close()
	m.post = p.Post
	probeUntil(t, p, "a meta prompt loaded", func() bool {
		_, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s meta prompt", "a"))
		return ok
	})
	if strings.Contains(p.Semantics().String(), T("Meta prompt language")) {
		t.Fatal("the reference shows before it is asked for")
	}
	open, ok := p.Semantics().Find(ggui.RoleButton, T("Language reference"))
	if !ok {
		t.Fatalf("no Language reference button:\n%s", p.Semantics().String())
	}
	p.Click(open.Rect.Center())
	probeUntil(t, p, "language reference dialog opens", func() bool {
		return strings.Contains(p.Semantics().String(), T("Meta prompt language"))
	})
	sem := p.Semantics().String()
	for _, want := range []string{T("Meta prompt language"), "mako.decide.choice", "@use"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("no %q in the reference:\n%s", want, sem)
		}
	}
}

// Dry-Run live preview executes scripted meta prompts via RunMetaPrompt(dry_run: true)
// and displays both rendered output and stubbed MetaPromptTrace entries.
func TestMetaPromptSettingsDryRunPreviewAndTrace(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	_ = os.MkdirAll(dir, 0o700)
	scripted := "---\ndescription: Ask helper\n---\n```js run\nconst ans = await mako.ask({ prompt: 'summarize' });\n```\nSummary: {{ans}}\n"
	if err := os.WriteFile(filepath.Join(dir, "askhelper.md"), []byte(scripted), 0o600); err != nil {
		t.Fatal(err)
	}

	pg := newMetaPromptPage(m)
	drafts := signal.Peek(pg.drafts)
	if len(drafts) != 1 {
		t.Fatalf("drafts = %+v", drafts)
	}
	id := drafts[0].ID
	open := ggui.State(true)
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Scroll(metaPromptPreviewCard(m, pg, id, open, mono))
	}, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{T("Dry run"), T("stubbed"), "mako.ask", "Summary:"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("dry-run preview missing %q:\n%s", want, sem)
		}
	}
}

// Regression test for M4: saving a draft (Saving=true/false) or toggling
// preview closed and open during debounce or an in-flight dry-run RPC must
// never leave "Running dry-run preview…" stuck.
func TestMetaPromptSettingsDryRunPreviewNeverStuckOnSaveOrToggle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	sockDir, err := os.MkdirTemp("", "mk-dry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "fake.sock")
	ln, err := transport.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu       sync.Mutex
		runCount int
		runStart = make(chan int, 8)
		release  = make(chan struct{}, 8)
		hungUp   = make(chan int, 8)
	)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				s := transport.NewStream(conn)
				defer s.Close()
				for {
					env, err := s.Recv()
					if err != nil {
						return
					}
					switch env.Type() {
					case protocol.TypeHello:
						_ = s.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
							Node: &protocol.Node{Id: "local", Name: "local", Revision: protocol.RevisionMetaPrompts},
						})
					case protocol.TypeListMetaPrompts:
						_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{})
					case protocol.TypeSaveMetaPrompt:
						req, _ := protocol.Body[*protocol.SaveMetaPrompt](env)
						_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
							Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope()},
						})
					case protocol.TypeRunMetaPrompt:
						mu.Lock()
						runCount++
						n := runCount
						mu.Unlock()
						runStart <- n

						// Race release vs client cancellation hangup.
						closed := make(chan struct{})
						go func() {
							_, _ = s.Recv()
							close(closed)
						}()
						select {
						case <-closed:
							hungUp <- n
							return
						case <-release:
							_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
								Done:   true,
								Output: "dry-run-ok-" + string(rune('0'+n)),
							})
						}
					}
				}
			}()
		}
	}()

	cfg := config.Default()
	cfg.NodeID = "local"
	m := newModel(cfg, sock)
	m.link.setEmbedded(sock)
	m.link.setLinked(true)
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	t.Cleanup(func() { m.link.hangUp() })

	pg := newMetaPromptPage(m)
	if err := pg.add("scripted"); err != nil {
		t.Fatal(err)
	}
	id := signal.Peek(pg.open)
	pg.update(id, func(d *metaPromptDraft) {
		d.Body = "```js run\nconst x = 1;\n```\nVal: {{x}}\n"
	})

	open := ggui.State(true)
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Scroll(metaPromptPreviewCard(m, pg, id, open, mono))
	}, ggui.Sz(800, 600))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	waitRun := func(want int, label string) {
		t.Helper()
		probeUntil(t, p, label, func() bool {
			select {
			case n := <-runStart:
				if n != want {
					t.Fatalf("%s: got dry-run #%d, want #%d", label, n, want)
				}
				return true
			default:
				return false
			}
		})
	}

	// 1. Trigger save() (mutates Saving=true/false in pg.drafts) during debounce.
	if !strings.Contains(p.Semantics().String(), T("Running dry-run preview…")) {
		t.Fatalf("expected initial loading indicator:\n%s", p.Semantics().String())
	}
	pg.save(id)
	p.Frame()

	// Debounce should still fire undisturbed and reach the server.
	waitRun(1, "dry-run #1 fired after save() during debounce")

	// Mutate unrelated draft metadata while RPC #1 is in flight.
	pg.update(id, func(d *metaPromptDraft) { d.Saving = true })
	p.Frame()
	pg.update(id, func(d *metaPromptDraft) { d.Saving = false })
	p.Frame()

	release <- struct{}{}
	probeUntil(t, p, "dry-run #1 completed after in-flight metadata mutations", func() bool {
		sem := p.Semantics().String()
		return strings.Contains(sem, "dry-run-ok-1") && !strings.Contains(sem, T("Running dry-run preview…"))
	})

	// 2. Edit body to start dry-run #2, then close and reopen preview while RPC #2 is in flight.
	pg.update(id, func(d *metaPromptDraft) {
		d.Body = "```js run\nconst x = 2;\n```\nVal: {{x}}\n"
	})
	p.Frame()
	waitRun(2, "dry-run #2 started")

	signal.Set(open, false)
	p.Frame()
	probeUntil(t, p, "closing preview canceled in-flight dry-run #2", func() bool {
		select {
		case n := <-hungUp:
			if n != 2 {
				t.Fatalf("expected dry-run #2 to cancel, got #%d", n)
			}
			return true
		default:
			return false
		}
	})

	// Reopen preview — must re-trigger dry-run #3 and complete, never stuck on loading.
	signal.Set(open, true)
	p.Frame()
	waitRun(3, "dry-run #3 started after reopen")
	release <- struct{}{}
	probeUntil(t, p, "dry-run #3 completed after close/reopen", func() bool {
		sem := p.Semantics().String()
		return strings.Contains(sem, "dry-run-ok-3") && !strings.Contains(sem, T("Running dry-run preview…"))
	})
}

// Legacy v1 templates needing agent migration surface in Settings ▸ Meta Prompts
// with diagnostics and a 1-click "Migrate with Agent" button; local api = 1
// plugins surface the same button in Settings ▸ Plugins.
func TestMigrateWithAgentBannersInMetaPromptsAndPlugins(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	legacyDir, _ := config.TemplatesLegacyDir()
	_ = os.MkdirAll(legacyDir, 0o700)
	// Top-level return inside `js run` cannot be deterministically migrated -> needs_agent.
	legacySrc := "---\ndescription: Broken legacy script\n---\n```js run\nreturn 'early';\n```\nDone\n"
	if err := os.WriteFile(filepath.Join(legacyDir, "oldscript.md"), []byte(legacySrc), 0o600); err != nil {
		t.Fatal(err)
	}

	d, cfg := startTestMetaDaemon(t, nil)
	m := newModel(cfg, d.Socket())
	m.link.setEmbedded(d.Socket())
	m.link.setLinked(true)
	signal.Set(m.sessions.Conn, connState{OK: true, Self: d.Self()})
	signal.Set(m.sessions.Nodes, []*protocol.Node{d.Self()})
	signal.Set(m.sessions.Agents, []string{"claude"})
	t.Cleanup(func() { m.link.hangUp() })

	// 1. Settings ▸ Meta Prompts renders migration banner + diagnostics + Migrate with Agent button.
	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "metaprompts") }, ggui.Sz(1100, 1000))
	defer p.Close()
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{
		T("Legacy templates need agent migration"),
		"//oldscript",
		Tf("Migrate %s with Agent", "oldscript"),
	} {
		if !strings.Contains(sem, want) {
			t.Fatalf("meta prompts migration banner missing %q:\n%s", want, sem)
		}
	}

	// 2. Settings ▸ Plugins renders Migrate with Agent for a local api = 1 plugin card.
	signal.Set(m.plugins.List, []*protocol.PluginInfo{
		{
			Id:        "my-legacy-plugin",
			Version:   "0.1.0",
			Publisher: "me",
			State:     protocol.PluginFailed,
			LegacyApi: &protocol.PluginLegacyApi{
				Got:           1,
				Want:          2,
				MigrationHint: "Update plugin.toml to api = 2",
			},
		},
	})
	p2 := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "plugins") }, ggui.Sz(1100, 1000))
	defer p2.Close()
	p2.Frame()
	sem2 := p2.Semantics().String()
	for _, want := range []string{
		"my-legacy-plugin",
		"Update plugin.toml to api = 2",
		Tf("Migrate %s with Agent", "my-legacy-plugin"),
	} {
		if !strings.Contains(sem2, want) {
			t.Fatalf("plugin settings missing %q:\n%s", want, sem2)
		}
	}
}
