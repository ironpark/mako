package gui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

// Settings ▸ Meta Prompts lists the v2 built-ins (meta, migrate, plugin),
// blocks creating a new meta prompt with a built-in's name, and lets Copy to
// edit create a user override via SaveMetaPrompt that stands in until deleted.
func TestMetaPromptSettingsBuiltins(t *testing.T) {
	m, dir := newDaemonBackedModel(t)
	pg := newMetaPromptPage(m)
	shown := func() []string {
		var out []string
		for _, l := range signal.Untrack(pg.shownBuiltins) {
			out = append(out, l.MP.Name)
		}
		return out
	}
	if got := shown(); strings.Join(got, ",") != spec.MetaName+","+spec.MigrateName+","+spec.PluginName {
		t.Fatalf("built-ins listed: %v", got)
	}
	if err := pg.add(spec.MetaName); err == nil {
		t.Fatal("a new meta prompt took a built-in's name")
	}

	pg.copyBuiltin(spec.BuiltinMetaPrompt(spec.MetaName))
	if got := shown(); strings.Join(got, ",") != spec.MigrateName+","+spec.PluginName {
		t.Fatalf("a copy left the built-in listed: %v", got)
	}
	id := signal.Peek(pg.open)
	if d := pg.draft(id); d.From != spec.MetaName || d.File != "" || !d.edited() || len(d.Args) != 1 || !d.Args[0].Rest {
		t.Fatalf("the copy: %+v", d)
	}
	pg.save(id)
	if e := pg.draft(id).Err; e != "" {
		t.Fatalf("save: %s", e)
	}
	saved, err := spec.LoadStatic(dir, spec.MetaName)
	if err != nil || saved.Builtin || !saved.Args[0].Rest || saved.Body != spec.BuiltinMetaPrompt(spec.MetaName).Body {
		t.Fatalf("saved %+v, %v", saved, err)
	}

	// Reload from daemon: the user file still stands in for the built-in.
	pg.reload()
	if got := shown(); strings.Join(got, ",") != spec.MigrateName+","+spec.PluginName {
		t.Fatalf("after reload: %v", got)
	}
	id = signal.Peek(pg.drafts)[0].ID
	pg.remove(m, id)
	if _, err := os.Stat(filepath.Join(dir, spec.MetaName+".md")); !os.IsNotExist(err) {
		t.Fatal("the copy's file stayed")
	}
	if got := shown(); strings.Join(got, ",") != spec.MetaName+","+spec.MigrateName+","+spec.PluginName {
		t.Fatalf("deleting the copy did not give the built-in back: %v", got)
	}
}

func TestMetaPromptSettingsShowsABuiltin(t *testing.T) {
	m, _ := newDaemonBackedModel(t)
	p := ggui.ProbeBuilder(func() ggui.Widget { return settingsContent(m, "metaprompts") }, ggui.Sz(1200, 1400))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	p.Tap(Tf("%s meta prompt", spec.MetaName))
	p.Frame()
	sem := p.Semantics().String()
	for _, want := range []string{"//" + spec.MetaName, T("Built in"), T("Copy to edit"), "save_meta_prompt"} {
		if !strings.Contains(sem, want) {
			t.Errorf("the page has no %q", want)
		}
	}
	p.Tap(T("Copy to edit"))
	probeUntil(t, p, "copy editor shown", func() bool {
		return strings.Contains(p.Semantics().String(), Tf("Stands in for the built-in //%s; deleting it brings the built-in back.", spec.MetaName))
	})
}
