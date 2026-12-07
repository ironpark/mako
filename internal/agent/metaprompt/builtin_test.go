package metaprompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

func TestBuiltinsRead(t *testing.T) {
	got := BuiltinMetaPrompts()
	if len(got) != len(spec.BuiltinNames()) {
		t.Fatalf("%d of %d built-in meta prompts read", len(got), len(spec.BuiltinNames()))
	}
	for _, b := range got {
		if !b.Builtin || b.Scope != ScopeBuiltin || b.Path != "" || BuiltinMetaPrompt(b.Name) != b {
			t.Errorf("%s: %+v", b.Name, b)
		}
		if _, err := Parse(b.Name, BuiltinSource(b.Name)); err != nil {
			t.Errorf("%s: %v", b.Name, err)
		}
	}

	meta := BuiltinMetaPrompt(MetaName)
	if meta == nil || len(meta.Args) != 1 || meta.Args[0].Name != "text" || meta.Args[0].Type != Text || !meta.Args[0].Required || !meta.Args[0].Rest {
		t.Fatalf("//%s takes %+v", MetaName, meta)
	}
	mig := BuiltinMetaPrompt(MigrateName)
	if mig == nil || len(mig.Args) != 2 || mig.Args[0].Name != "kind" || mig.Args[0].Type != Select || mig.Args[1].Name != "target" || mig.Args[1].Rest {
		t.Fatalf("//%s takes %+v", MigrateName, mig)
	}
	pm := BuiltinMetaPrompt(PluginName)
	if pm == nil || len(pm.Args) != 1 || pm.Args[0].Name != "text" || pm.Args[0].Type != Text || !pm.Args[0].Required || !pm.Args[0].Rest {
		t.Fatalf("//%s takes %+v", PluginName, pm)
	}
}

func TestMetaBuiltinExpands(t *testing.T) {
	m := BuiltinMetaPrompt(MetaName)
	if m == nil {
		t.Fatal("missing //meta built-in")
	}
	ref := Reference()
	if ref == "" {
		t.Fatal("Reference() is empty")
	}
	desc := `review a Go file for races; don't nitpick, "strict" as an option`
	got, err := m.Expand(t.Context(), desc, map[string]string{"agent": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"save_meta_prompt", "\n" + desc + "\n", strings.TrimRight(ref, "\n")} {
		if !strings.Contains(got, want) {
			t.Errorf("//meta output missing %.60q", want)
		}
	}
	if strings.Contains(got, "{{text}}") || strings.HasSuffix(got, "{/raw}") {
		t.Errorf("//meta was not filled in properly")
	}
	if _, err := m.BindArgs(""); err == nil {
		t.Fatal("//meta accepted empty description")
	}
}

func TestMigrateBuiltinExpands(t *testing.T) {
	m := BuiltinMetaPrompt(MigrateName)
	if m == nil {
		t.Fatal("missing //migrate built-in")
	}
	got, err := m.Expand(t.Context(), "", map[string]string{"agent": "claude"})
	if err != nil {
		t.Fatalf("Expand default //migrate: %v", err)
	}
	for _, want := range []string{"list_meta_prompts", "save_meta_prompt", "list_blocks", "Plugin API v2"} {
		if !strings.Contains(got, want) {
			t.Errorf("//migrate auto output missing %q", want)
		}
	}

	gotPlugin, err := m.Expand(t.Context(), "plugin my-plugin", map[string]string{"agent": "claude"})
	if err != nil {
		t.Fatalf("Expand //migrate plugin: %v", err)
	}
	if !strings.Contains(gotPlugin, "my-plugin") || !strings.Contains(gotPlugin, "Plugin API v2") {
		t.Errorf("//migrate plugin output missing target or plugin section:\n%s", gotPlugin)
	}
	if strings.Contains(gotPlugin, "Migrating v1 Prompt Templates") {
		t.Errorf("//migrate plugin output should not include meta-prompt migration section:\n%s", gotPlugin)
	}

	for _, callArgs := range []string{"meta-prompt review", "kind=meta-prompt target=review"} {
		gotMP, err := m.Expand(t.Context(), callArgs, map[string]string{"agent": "claude"})
		if err != nil {
			t.Fatalf("Expand //migrate %s: %v", callArgs, err)
		}
		if !strings.Contains(gotMP, "Focus specifically on target: `review`.") || !strings.Contains(gotMP, "Migrating v1 Prompt Templates") {
			t.Errorf("//migrate %s output missing target or meta-prompt section:\n%s", callArgs, gotMP)
		}
		if strings.Contains(gotMP, "Migrating `api = 1` Plugins") {
			t.Errorf("//migrate %s output should not include plugin migration section:\n%s", callArgs, gotMP)
		}
	}
}

func TestPluginBuiltinExpands(t *testing.T) {
	m := BuiltinMetaPrompt(PluginName)
	if m == nil {
		t.Fatal("missing //plugin built-in")
	}
	desc := `build a project-scoped bookmark manager plugin with Korean i18n`
	got, err := m.Expand(t.Context(), desc, map[string]string{"agent": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mako-plugin", "\n" + desc + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("//plugin output missing %.60q", want)
		}
	}
	if strings.Contains(got, "{{text}}") || strings.HasSuffix(got, "{/raw}") {
		t.Errorf("//plugin was not filled in properly")
	}
	if _, err := m.BindArgs(""); err == nil {
		t.Fatal("//plugin accepted empty description")
	}
}

func TestUserFileOverridesBuiltin(t *testing.T) {
	dir := t.TempDir()
	names := func(ms []*MetaPrompt) (out []string) {
		for _, x := range ms {
			if x.Builtin {
				out = append(out, x.Name+"*")
			} else {
				out = append(out, x.Name)
			}
		}
		return out
	}
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ := LoadAll(dir)
	if strings.Join(names(got), " ") != "a "+MetaName+"* "+MigrateName+"* "+PluginName+"*" {
		t.Fatalf("listed %v", names(got))
	}
	if f, err := Find(dir, MetaName); err != nil || !f.Builtin || f.Scope != ScopeBuiltin {
		t.Fatalf("found %+v %v", f, err)
	}
	if _, err := Find(dir, "none"); err == nil {
		t.Fatal("found a meta prompt no one has")
	}

	if err := os.WriteFile(filepath.Join(dir, MetaName+".md"), []byte("Mine: {{nope}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, broken := LoadAll(dir)
	if strings.Join(names(got), " ") != "a "+MigrateName+"* "+PluginName+"*" || len(broken) != 1 {
		t.Fatalf("with a broken copy: %v %v", names(got), broken)
	}
	if _, err := Find(dir, MetaName); err == nil {
		t.Fatal("a broken copy fell back to the built-in")
	}

	if err := os.WriteFile(filepath.Join(dir, MetaName+".md"), []byte("Mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ = LoadAll(dir)
	if strings.Join(names(got), " ") != "a "+MetaName+" "+MigrateName+"* "+PluginName+"*" {
		t.Fatalf("with a copy: %v", names(got))
	}
	if f, err := Find(dir, MetaName); err != nil || f.Builtin || f.Body != "Mine" {
		t.Fatalf("found %+v %v", f, err)
	}
	if BuiltinMetaPrompt(MetaName).Body == "Mine" {
		t.Fatal("the copy changed the built-in")
	}
}
