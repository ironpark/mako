package metaprompt_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/metaprompt/migrate"
)

type migrateTestHost struct {
	metaprompt.Host
	asks []metaprompt.AskRequest
}

func (h *migrateTestHost) Agents(context.Context, string, bool) (metaprompt.AgentCatalog, error) {
	return metaprompt.AgentCatalog{
		NodeID: "n1",
		Agents: []metaprompt.AgentEntry{
			{Name: "claude", AllowMetaPrompt: true},
			{Name: "codex", AllowMetaPrompt: false},
		},
	}, nil
}

func (h *migrateTestHost) Ask(_ context.Context, req metaprompt.AskRequest) (metaprompt.AskResult, error) {
	h.asks = append(h.asks, req)
	return metaprompt.AskResult{Format: "text", Output: "plan-for-" + req.Prompt}, nil
}

func TestMigrateWithQuickJSValidateAndExecute(t *testing.T) {
	t.Parallel()

	v1 := `---
description: Legacy review workflow
args:
  - name: tone
    type: choice
    options: [kind, strict]
    default: kind
---
` + "```js run\n" +
		`const eligible = (await mako.agents()).agents.filter(a => a.allowTemplate).map(a => a.name);` + "\n" +
		`globalThis.plan = await mako.prompt(eligible[0], "review:" + tone);` + "\n" +
		"```\n" +
		"Tone={{tone}} Plan={{plan}}\n" +
		"{#raw}\n" +
		"Example legacy text: type: choice, mako.prompt('x'), a.allowTemplate\n" +
		"{/raw}\n"

	res := migrate.MigrateContent("review", []byte(v1), metaprompt.Validate)
	if res.Status != migrate.StatusMigrated {
		t.Fatalf("status = %q, diags = %v\ncontent:\n%s", res.Status, res.Diagnostics, string(res.Content))
	}
	if !res.Changed {
		t.Fatal("expected Changed = true")
	}

	got := string(res.Content)
	for _, want := range []string{
		"type: select",
		"a.allowMetaPrompt",
		`const plan = await mako.ask(eligible[0], "review:" + tone);`,
		"Example legacy text: type: choice, mako.prompt('x'), a.allowTemplate",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("migrated output missing %q:\n%s", want, got)
		}
	}

	// Execute the migrated meta prompt end-to-end in QuickJS.
	mp, err := metaprompt.Parse("review", res.Content)
	if err != nil {
		t.Fatalf("metaprompt.Parse(migrated): %v", err)
	}
	host := &migrateTestHost{}
	out, err := mp.ExpandWith(t.Context(), "strict", nil, host)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	if !strings.Contains(out, "Tone=strict Plan=plan-for-review:strict") {
		t.Fatalf("unexpected expanded output:\n%s", out)
	}
	if len(host.asks) != 1 || host.asks[0].Target != "claude" {
		t.Fatalf("asks = %+v, want 1 ask targeting claude", host.asks)
	}
}

func TestMigrateWithQuickJSRejectsInvalidJS(t *testing.T) {
	t.Parallel()

	// Static parsing alone doesn't parse arbitrary JS syntax inside expressions,
	// whereas metaprompt.Validate catches QuickJS SyntaxError -> StatusNeedsAgent.
	badJS := "```js run\nconst x = (((;\n```\n{{x}}\n"
	res := migrate.MigrateContent("badjs", []byte(badJS), metaprompt.Validate)
	if res.Status != migrate.StatusNeedsAgent {
		t.Fatalf("expected StatusNeedsAgent for broken JS under QuickJS Validate, got %q", res.Status)
	}
	if len(res.Diagnostics) == 0 {
		t.Fatal("expected diagnostics explaining JS syntax error")
	}
}

func TestMigrateUserDirWithQuickJSValidate(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacyDir := filepath.Join(root, "templates")
	targetDir := filepath.Join(root, "meta-prompts")
	pluginsDir := filepath.Join(root, "plugins")

	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pluginsDir, "old-plug"), 0o755); err != nil {
		t.Fatal(err)
	}

	okSrc := "---\nargs:\n  - name: mode\n    type: choice\n    options: [fast, deep]\n    default: fast\n---\n```js run\nglobalThis.msg = await mako.prompt(\"claude\", mode);\n```\n{{msg}}\n"
	badSrc := "```js run\nconst broken = ;\n```\n{{broken}}\n"
	if err := os.WriteFile(filepath.Join(legacyDir, "ok.md"), []byte(okSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "bad.md"), []byte(badSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginsDir, "old-plug", "plugin.toml"), []byte("id = \"old-plug\"\napi = 1\nentry = \"main.js\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := migrate.MigrateUserDir(legacyDir, targetDir, pluginsDir, migrate.Options{
		Validate: metaprompt.Validate,
	})
	if err != nil {
		t.Fatalf("MigrateUserDir: %v", err)
	}

	byKey := map[string]migrate.Item{}
	for _, it := range rep.Items {
		byKey[string(it.Kind)+":"+it.Name] = it
	}
	if it, ok := byKey["meta-prompt:ok"]; !ok || it.Status != migrate.StatusMigrated {
		t.Fatalf("ok item = %+v, want StatusMigrated", it)
	}
	if it, ok := byKey["meta-prompt:bad"]; !ok || it.Status != migrate.StatusNeedsAgent || len(it.Diagnostics) == 0 {
		t.Fatalf("bad item = %+v, want StatusNeedsAgent with diagnostics", it)
	}
	if it, ok := byKey["plugin:old-plug"]; !ok || it.Status != migrate.StatusNeedsAgent {
		t.Fatalf("old-plug item = %+v, want StatusNeedsAgent", it)
	}

	// Migrated file on disk must pass full QuickJS metaprompt.Load.
	if _, err := metaprompt.Load(targetDir, "ok"); err != nil {
		t.Fatalf("metaprompt.Load(ok): %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "bad.md")); !os.IsNotExist(err) {
		t.Fatalf("bad.md should not be written to targetDir, stat err = %v", err)
	}
}
