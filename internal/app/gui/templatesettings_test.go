package gui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	prompttmpl "github.com/ironpark/mako/internal/agent/prompttmpl/spec"
	"github.com/ironpark/mako/internal/wire/config"
)

// The page saves a template to its file as the composer reads it, refuses
// one that would not read, renames the file with the template, and
// deletes it.
func TestTemplateSettingsSaveRenameAndDelete(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	m := newModel(config.Default(), "")
	pg := newTemplatePage()
	if err := pg.add("bad name"); err == nil {
		t.Fatal("a name with a space was taken")
	}
	if err := pg.add("review"); err != nil {
		t.Fatal(err)
	}
	if err := pg.add("review"); err == nil {
		t.Fatal("a name taken twice")
	}
	id := ggui.Peek(pg.open)
	pg.update(id, func(d *templateDraft) {
		d.Description = "Review a file"
		d.Agents = "claude, codex:fast"
		d.Body = "Review {{file}} in {{tone}} tone as {{agent}}."
	})
	pg.addArg(id)
	pg.addArg(id)
	pg.update(id, func(d *templateDraft) {
		d.Args[0].Name, d.Args[0].Required = "file", true
		d.Args[1].Name, d.Args[1].Type, d.Args[1].Options, d.Args[1].Default = "tone", "choice", "kind, blunt", "kind"
	})
	pg.save(id)
	if e := ggui.Peek(pg.drafts)[0].Err; e != "" {
		t.Fatalf("save: %s", e)
	}
	got, broken := prompttmpl.LoadDirStatic(dir)
	if len(got) != 1 || len(broken) != 0 {
		t.Fatalf("read back %v, %v", got, broken)
	}
	tm := got[0]
	if tm.Name != "review" || strings.Join(tm.Agents, ",") != "claude,codex:fast" || tm.Usage() != "<file:string> [tone:kind|blunt=kind]" {
		t.Fatalf("saved %+v, usage %s", tm, tm.Usage())
	}
	if ggui.Peek(pg.drafts)[0].edited() {
		t.Fatal("a saved template reads as edited")
	}

	// A prompt naming what is neither an argument nor built in is not saved.
	pg.update(id, func(d *templateDraft) { d.Body = "{{nope}}" })
	pg.save(id)
	if e := ggui.Peek(pg.drafts)[0].Err; !strings.Contains(e, "nope") {
		t.Fatalf("saved a template that does not read: %q", e)
	}
	pg.revert(id)
	if d := ggui.Peek(pg.drafts)[0]; d.edited() || d.Body != "Review {{file}} in {{tone}} tone as {{agent}}." {
		t.Fatalf("revert left %+v", d)
	}

	pg.update(id, func(d *templateDraft) { d.Name = "check" })
	pg.save(id)
	if _, err := os.Stat(filepath.Join(dir, "review.md")); !os.IsNotExist(err) {
		t.Fatal("the old file stayed after a rename")
	}
	if _, err := os.Stat(filepath.Join(dir, "check.md")); err != nil {
		t.Fatal(err)
	}

	pg.remove(m, id)
	if got, _ := prompttmpl.LoadDirStatic(dir); len(got) != 0 || len(ggui.Peek(pg.drafts)) != 0 {
		t.Fatal("a deleted template stayed")
	}
}

// The page lays out with a template unfolded, and lists a file that does
// not read.
func TestTemplateSettingsRenders(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("---\nargs: [{name: x, type: choice, options: [p, q]}]\n---\n{{x}}\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "broken.md"), []byte("{{nope}}"), 0o600)
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "templates") }, ggui.Sz(760, 1400))
	defer p.Close()
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{Tf("%s template", "a"), "broken.md"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("no %q on the page:\n%s", want, sem)
		}
	}
	item, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s template", "a"))
	if !ok {
		t.Fatalf("no template item:\n%s", sem)
	}
	p.Click(item.Rect.Origin.Add(ggui.Pt(10, item.Rect.Size.H/2)))
	for range 30 {
		p.Frame()
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, T("Template prompt")); !ok {
		t.Fatalf("the editor did not unfold:\n%s", p.Semantics().String())
	}
}

// On a wide page the list has the template chosen beside it, the first
// until another is tapped.
func TestTemplateSettingsBesideTheList(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("{{date}}\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "b.md"), []byte("{{repo}}\n"), 0o600)
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "templates") }, ggui.Sz(1100, 1000))
	defer p.Close()
	p.Frame()
	name := func() string {
		f, ok := p.Semantics().Find(ggui.RoleTextField, T("Template name"))
		if !ok {
			t.Fatalf("no editor beside the list:\n%s", p.Semantics().String())
		}
		return f.Value
	}
	if got := name(); got != "a" {
		t.Fatalf("shown %q first, want a", got)
	}
	item, _ := p.Semantics().Find(ggui.RoleButton, Tf("%s template", "b"))
	p.Click(item.Rect.Origin.Add(ggui.Pt(10, item.Rect.Size.H/2)))
	for range 5 {
		p.Frame()
	}
	if got := name(); got != "b" {
		t.Fatalf("shown %q once b was tapped", got)
	}
}

// The agents a template is for are checked in a menu, kept in its list;
// Every agent clears it, and one the node does not run stays till unchecked.
func TestTemplateAgentsPicker(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.Agents.Set([]string{"claude", "claude:work", "codex"})
	agents := ggui.State("elsewhere")
	p := ggui.NewProbe(ggui.Provide(ggui.ReducedMotionKey, true, widget.Row(templateAgents(m, agents))), ggui.Sz(400, 500))
	defer p.Close()
	p.Tap(T("Template agents"))
	click := func(name string) {
		p.Tap(name)
	}
	click(targetLabel("claude:work"))
	click(targetLabel("codex"))
	if got := ggui.Peek(agents); got != "elsewhere, claude:work, codex" {
		t.Fatalf("checked %q", got)
	}
	click("elsewhere")
	if got := ggui.Peek(agents); got != "claude:work, codex" {
		t.Fatalf("unchecked to %q", got)
	}
	click(T("Every agent"))
	if got := ggui.Peek(agents); got != "" {
		t.Fatalf("every agent left %q", got)
	}
}

func TestSelectArgumentEditorRoundTripAndOptionChips(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "deploy.md"), []byte("---\nargs:\n  - name: env\n    type: select\n    options: [dev, fast mode, prod]\n    default: fast mode\n---\n{{env}}\n"), 0o600)

	m := newModel(config.Default(), "")
	pg := newTemplatePage()
	drafts := ggui.Peek(pg.drafts)
	if len(drafts) != 1 || drafts[0].Args[0].Type != prompttmpl.Select || drafts[0].Args[0].Default != "fast mode" {
		t.Fatalf("loaded drafts = %+v", drafts)
	}
	id := drafts[0].ID
	pg.open.Set(id)

	// Reordering arguments moves args up/down cleanly.
	pg.addArg(id)
	pg.update(id, func(d *templateDraft) { d.Args[1].Name = "region" })
	pg.moveArg(id, ggui.Peek(pg.drafts)[0].Args[1].ID, -1)
	if got := ggui.Peek(pg.drafts)[0].Args[0].Name; got != "region" {
		t.Fatalf("after moveArg up first = %q", got)
	}
	pg.moveArg(id, ggui.Peek(pg.drafts)[0].Args[0].ID, 1)
	pg.removeArg(id, ggui.Peek(pg.drafts)[0].Args[1].ID)

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(templateEditor(m, pg, pg.draft(id))) }, ggui.Sz(800, 1200))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Remove option %s", "fast mode")); !ok {
		t.Fatalf("missing interactive option chip remove button:\n%s", p.Semantics().String())
	}
}

// Language reference, beside a template's usage and by the templates
// folder, opens the language's reference over the page: the built-in
// //template's, word for word.
func TestTemplateSettingsOpenTheReference(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir, _ := config.MetaPromptsDir()
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("{{date}}\n"), 0o600)
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "templates") }, ggui.Sz(1100, 1000))
	defer p.Close()
	m.post = p.Post // the reference's code is highlighted off the frame
	p.Frame()
	if strings.Contains(p.Semantics().String(), T("Template language")) {
		t.Fatal("the reference shows before it is asked for")
	}
	open, ok := p.Semantics().Find(ggui.RoleButton, T("Language reference"))
	if !ok {
		t.Fatalf("no Language reference button:\n%s", p.Semantics().String())
	}
	p.Click(open.Rect.Center())
	for range 30 {
		p.Frame()
	}
	sem := p.Semantics().String()
	for _, want := range []string{T("Template language"), "globalThis.name = …", "mako.decide.choice"} {
		if !strings.Contains(sem, want) {
			t.Fatalf("no %q in the reference:\n%s", want, sem)
		}
	}
}
