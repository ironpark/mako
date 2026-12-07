package migrate

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

func TestMigrateContent_FrontMatterChoiceToSelect(t *testing.T) {
	t.Parallel()

	src := `---
description: "Keep type: choice in description"
args:
  - name: mode
    type: choice # pick a mode
    options: [fast, thorough]
    default: fast
    description: |
      Multiline note:
      type: choice should stay untouched here
  - name: style
    type: "choice"
    options: [brief, detailed]
  - name: format
    type: 'choice'
    options: [md, json]
  - { name: tone, options: [kind, blunt], type: choice }
  - { name: extra, description: "type: choice", type: "choice", options: [a, b] }
---
Body text mentioning type: choice stays unchanged.
{#raw}
---
args:
  - name: demo
    type: choice
    options: [x, y]
---
{/raw}
Mode={{mode}}, Style={{style}}, Format={{format}}, Tone={{tone}}, Extra={{extra}}
`

	res := MigrateContent("review", []byte(src), nil)
	if res.Status != StatusMigrated {
		t.Fatalf("expected StatusMigrated, got %q (diagnostics: %v)", res.Status, res.Diagnostics)
	}
	if !res.Changed {
		t.Fatalf("expected Changed=true")
	}

	got := string(res.Content)
	mustContain := []string{
		`description: "Keep type: choice in description"`,
		"    type: select # pick a mode",
		"      type: choice should stay untouched here",
		"    type: select\n    options: [brief, detailed]",
		"    type: select\n    options: [md, json]",
		"  - { name: tone, options: [kind, blunt], type: select }",
		`  - { name: extra, description: "type: choice", type: select, options: [a, b] }`,
		"Body text mentioning type: choice stays unchanged.",
		"    type: choice\n    options: [x, y]",
	}
	for _, want := range mustContain {
		if !strings.Contains(got, want) {
			t.Errorf("migrated output missing %q\n--- got ---\n%s", want, got)
		}
	}

	if _, err := spec.ParseStatic("review", res.Content); err != nil {
		t.Fatalf("spec.ParseStatic failed on migrated content: %v", err)
	}
}

func TestMigrateContent_FrontMatterFlowArgsLine(t *testing.T) {
	t.Parallel()

	src := "---\nargs: [{name: level, type: choice, options: [low, high]}]\n---\nLevel: {{level}}\n"
	res := MigrateContent("flow", []byte(src), nil)
	if res.Status != StatusMigrated || !res.Changed {
		t.Fatalf("unexpected result: status=%q changed=%v diags=%v", res.Status, res.Changed, res.Diagnostics)
	}
	if !strings.Contains(string(res.Content), "type: select") {
		t.Fatalf("expected type: select, got:\n%s", res.Content)
	}
}

func TestMigrateContent_TokenAwareAPIs(t *testing.T) {
	t.Parallel()

	src := `---
description: Token-aware upgrade test
args:
  - name: target
    type: string
    required: true
---
Plain prose: call mako.prompt("claude", "x") and check .allowTemplate.

` + "```js run" + `
// comment: mako.prompt("claude", "no") and a.allowTemplate
/* block comment: mako.prompt("claude", "no") and a.allowTemplate */
const s1 = "mako.prompt('claude', 'no') .allowTemplate";
const s2 = 'mako.prompt("claude", "no") .allowTemplate';
const re = /mako\.prompt\(/;
const allowTemplate = true;
const tpl = ` + "`literal mako.prompt(x) .allowTemplate ${await mako.prompt (\"claude\", target)}`" + `;
const list = (await mako.agents()).agents.filter(a => a.allowTemplate && !a.allowTemplateFoo && a?.allowTemplate);
const ignored1 = foo_mako.prompt("a", "b");
const ignored2 = obj.mako.prompt("a", "b");
const ignored3 = mako.promptFoo("a", "b");
const reply = await mako.prompt("claude:fast", "Review " + target);
` + "```" + `

{#if list.some(a => a.allowTemplate)}
  {@const check = await mako.prompt("claude", "ok")}
  {{await mako.prompt ("codex", target)}}
  {@render fmt(check)}
{:else if list.length > 0 && list[0].allowTemplate}
  fallback
{/if}

{#each list.filter(a => a.allowTemplate) as item}
  - {{item.allowTemplate}}
{/each}

{#match (await mako.prompt("claude", "yes/no"))}
{:yes}
  yes
{:else}
  no
{/match}

{#snippet fmt(v)}
  {{v}}
{/snippet}

{@use foo.allowTemplate note="mako.prompt(x)" who=list[0].allowTemplate val=(await mako.prompt("claude", target))}

{#raw}
` + "```js run" + `
const rawKeep = await mako.prompt("claude", "stay");
const rawFlag = a.allowTemplate;
` + "```" + `
{{mako.prompt("claude", "stay")}} {{a.allowTemplate}}
{/raw}
`

	res := MigrateContent("tokens", []byte(src), nil)
	if res.Status != StatusMigrated {
		t.Fatalf("expected StatusMigrated, got %q (diags: %v)", res.Status, res.Diagnostics)
	}
	if !res.Changed {
		t.Fatalf("expected Changed=true")
	}

	got := string(res.Content)
	mustContain := []string{
		`Plain prose: call mako.prompt("claude", "x") and check .allowTemplate.`,
		`// comment: mako.prompt("claude", "no") and a.allowTemplate`,
		`/* block comment: mako.prompt("claude", "no") and a.allowTemplate */`,
		`const s1 = "mako.prompt('claude', 'no') .allowTemplate";`,
		`const s2 = 'mako.prompt("claude", "no") .allowTemplate';`,
		`const re = /mako\.prompt\(/;`,
		`const allowTemplate = true;`,
		"`literal mako.prompt(x) .allowTemplate ${await mako.ask (\"claude\", target)}`",
		`a.allowMetaPrompt && !a.allowTemplateFoo && a?.allowMetaPrompt`,
		`const ignored1 = foo_mako.prompt("a", "b");`,
		`const ignored2 = obj.mako.prompt("a", "b");`,
		`const ignored3 = mako.promptFoo("a", "b");`,
		`const reply = await mako.ask("claude:fast", "Review " + target);`,
		`{#if list.some(a => a.allowMetaPrompt)}`,
		`{@const check = await mako.ask("claude", "ok")}`,
		`{{await mako.ask ("codex", target)}}`,
		`{:else if list.length > 0 && list[0].allowMetaPrompt}`,
		`{#each list.filter(a => a.allowMetaPrompt) as item}`,
		`{{item.allowMetaPrompt}}`,
		`{#match (await mako.ask("claude", "yes/no"))}`,
		`{@use foo.allowTemplate note="mako.prompt(x)" who=list[0].allowMetaPrompt val=(await mako.ask("claude", target))}`,
		`const rawKeep = await mako.prompt("claude", "stay");`,
		`const rawFlag = a.allowTemplate;`,
		`{{mako.prompt("claude", "stay")}} {{a.allowTemplate}}`,
	}
	for _, want := range mustContain {
		if !strings.Contains(got, want) {
			t.Errorf("migrated output missing %q\n--- got ---\n%s", want, got)
		}
	}
}

func TestMigrateContent_GlobalThisConstAndLet(t *testing.T) {
	t.Parallel()

	src := `---
description: Multi-step v1 workflow
args:
  - name: file
    type: string
    required: true
---
` + "```js run" + `
globalThis.plan = await mako.prompt("claude", ` + "`Plan review for ${file}`" + `)
globalThis.planFoo = "other"
globalThis.steps = 1
globalThis.cfg = { strict: true }
globalThis.cfg.strict = false
` + "```" + `

` + "```js run" + `
globalThis.steps += 2;
const combined = ` + "`${globalThis.plan} (${globalThis.steps}) ${globalThis.planFoo}`" + `;
` + "```" + `

` + "```js" + `
return globalThis.cfg.strict ? globalThis.plan : combined;
` + "```" + `

Plan: {{globalThis.plan}}
Steps: {{globalThis.steps}}
Other: {{globalThis.planFoo}}
Prose mentions globalThis.plan and globalThis.steps.
{#if globalThis.steps > 1}
  Many steps
{/if}
{#raw}
globalThis.plan = "raw";
{{globalThis.plan}}
{/raw}
`

	res := MigrateContent("workflow", []byte(src), nil)
	if res.Status != StatusMigrated {
		t.Fatalf("expected StatusMigrated, got %q (diags: %v)", res.Status, res.Diagnostics)
	}
	if !res.Changed {
		t.Fatalf("expected Changed=true")
	}

	got := string(res.Content)
	mustContain := []string{
		"const plan = await mako.ask(\"claude\", `Plan review for ${file}`)",
		`const planFoo = "other"`,
		`let steps = 1`,
		`const cfg = { strict: true }`,
		`cfg.strict = false`,
		`steps += 2;`,
		"const combined = `${plan} (${steps}) ${planFoo}`;",
		`return cfg.strict ? plan : combined;`,
		`Plan: {{plan}}`,
		`Steps: {{steps}}`,
		`Other: {{planFoo}}`,
		`Prose mentions globalThis.plan and globalThis.steps.`,
		`{#if steps > 1}`,
		`globalThis.plan = "raw";`,
		`{{globalThis.plan}}`,
	}
	for _, want := range mustContain {
		if !strings.Contains(got, want) {
			t.Errorf("migrated output missing %q\n--- got ---\n%s", want, got)
		}
	}
}

func TestMigrateContent_GlobalThisBareReassignmentPromotesToLet(t *testing.T) {
	t.Parallel()

	src := "```js run\nglobalThis.total = 0;\n```\n```js run\n[1, 2, 3].forEach(n => { total += n; });\n```\nTotal: {{total}}\n"
	res := MigrateContent("sum", []byte(src), nil)
	if res.Status != StatusMigrated {
		t.Fatalf("expected StatusMigrated, got %q (diags: %v)", res.Status, res.Diagnostics)
	}
	if !strings.Contains(string(res.Content), "let total = 0;") {
		t.Fatalf("expected let total = 0;, got:\n%s", res.Content)
	}
}

func TestMigrateContent_GlobalThisAmbiguousLeftUntouched(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		src            string
		mustKeep       string
		expectNeedAgnt bool
	}{
		{
			name:           "dynamic bracket key",
			src:            "```js run\nconst k = \"foo\";\nglobalThis[k] = 42;\n```\n{{foo}}\n",
			mustKeep:       `globalThis[k] = 42;`,
			expectNeedAgnt: true,
		},
		{
			name:     "conditional block assignment",
			src:      "---\nargs:\n  - name: flag\n    type: boolean\n---\n```js run\nif (flag) {\n  globalThis.y = 1;\n}\n```\n{{y}}\n",
			mustKeep: `globalThis.y = 1;`,
		},
		{
			name:     "single-line if without braces",
			src:      "---\nargs:\n  - name: flag\n    type: boolean\n---\n```js run\nif (flag) globalThis.y = 1;\n```\n",
			mustKeep: `globalThis.y = 1;`,
		},
		{
			name:     "multiline if without braces",
			src:      "---\nargs:\n  - name: flag\n    type: boolean\n---\n```js run\nif (flag)\n  globalThis.y = 1;\n```\n",
			mustKeep: `globalThis.y = 1;`,
		},
		{
			name:     "template conditional js run",
			src:      "---\nargs:\n  - name: flag\n    type: boolean\n---\n{#if flag}\n```js run\nglobalThis.y = 1;\n```\n{/if}\n",
			mustKeep: `globalThis.y = 1;`,
		},
		{
			name:     "arg collision",
			src:      "---\nargs:\n  - name: file\n    type: string\n---\n```js run\nglobalThis.file = \"other.go\";\n```\n{{file}}\n",
			mustKeep: `globalThis.file = "other.go";`,
		},
		{
			name:     "builtin collision",
			src:      "```js run\nglobalThis.branch = \"override\";\n```\n{{branch}}\n",
			mustKeep: `globalThis.branch = "override";`,
		},
		{
			name:     "existing top-level const collision",
			src:      "```js run\nconst dup = 1;\nglobalThis.dup = 2;\n```\n{{dup}}\n",
			mustKeep: `globalThis.dup = 2;`,
		},
		{
			name:     "read before first assignment",
			src:      "{{globalThis.late}}\n```js run\nglobalThis.late = 1;\n```\n",
			mustKeep: `globalThis.late = 1;`,
		},
		{
			name:     "self-referencing initializer",
			src:      "```js run\nglobalThis.acc = globalThis.acc || [];\n```\n",
			mustKeep: `globalThis.acc = globalThis.acc || [];`,
		},
		{
			name:     "comma expression statement",
			src:      "```js run\nglobalThis.a = 1, globalThis.b = 2;\n```\n",
			mustKeep: `globalThis.a = 1, globalThis.b = 2;`,
		},
		{
			name:     "reserved word property",
			src:      "```js run\nglobalThis.class = \"x\";\n```\n",
			mustKeep: `globalThis.class = "x";`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := MigrateContent("ambig", []byte(tc.src), nil)
			if !strings.Contains(string(res.Content), tc.mustKeep) {
				t.Errorf("expected %q to stay untouched, got:\n%s", tc.mustKeep, res.Content)
			}
			if tc.expectNeedAgnt {
				if res.Status != StatusNeedsAgent {
					t.Errorf("expected StatusNeedsAgent, got %q", res.Status)
				}
				if len(res.Diagnostics) == 0 {
					t.Errorf("expected non-empty diagnostics")
				}
			}
		})
	}
}

func TestMigrateContent_PreservesCRLFAndUnchangedBytes(t *testing.T) {
	t.Parallel()

	unchanged := []byte("---\ndescription: Clean v2\n---\nHello {{branch}}\n")
	res := MigrateContent("clean", unchanged, nil)
	if res.Status != StatusMigrated {
		t.Fatalf("expected StatusMigrated, got %q (%v)", res.Status, res.Diagnostics)
	}
	if res.Changed {
		t.Fatalf("expected Changed=false for already-v2 content")
	}
	if !bytes.Equal(res.Content, unchanged) {
		t.Fatalf("expected exact byte preservation")
	}

	crlf := "---\r\nargs:\r\n  - name: tone\r\n    type: choice\r\n    options: [a, b]\r\n---\r\nTone: {{tone}}\r\n"
	resCRLF := MigrateContent("crlf", []byte(crlf), nil)
	if resCRLF.Status != StatusMigrated || !resCRLF.Changed {
		t.Fatalf("unexpected CRLF result: status=%q changed=%v diags=%v", resCRLF.Status, resCRLF.Changed, resCRLF.Diagnostics)
	}
	if !strings.Contains(string(resCRLF.Content), "type: select\r\n") {
		t.Fatalf("expected CRLF preserved, got %q", string(resCRLF.Content))
	}
}

func TestMigrateContent_CustomValidateFunc(t *testing.T) {
	t.Parallel()

	src := []byte("Hello {{branch}}\n")
	wantErr := errors.New("quickjs syntax check failed")
	res := MigrateContent("custom", src, func(name string, content []byte) error {
		return wantErr
	})
	if res.Status != StatusNeedsAgent {
		t.Fatalf("expected StatusNeedsAgent, got %q", res.Status)
	}
	if len(res.Diagnostics) != 1 || res.Diagnostics[0] != wantErr.Error() {
		t.Fatalf("unexpected diagnostics: %v", res.Diagnostics)
	}
}

func TestMigrateUserDir_EndToEndAndIdempotency(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacyDir := filepath.Join(root, "templates")
	targetDir := filepath.Join(root, "meta-prompts")
	pluginsDir := filepath.Join(root, "plugins")

	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}

	goodLegacy := `---
description: Legacy review
args:
  - name: depth
    type: choice
    options: [quick, deep]
    default: quick
---
` + "```js run" + `
globalThis.note = await mako.prompt("claude", "Review " + depth);
` + "```" + `
Result: {{globalThis.note}}
`
	brokenLegacy := `---
description: Broken template with unknown placeholder and return
---
` + "```js run" + `
return "not allowed at top level in js run";
` + "```" + `
{{nonexistent_var}}
`
	existingV2 := "---\ndescription: Already migrated manually\n---\nKeep me {{branch}}\n"

	writeFile(t, filepath.Join(legacyDir, "good.md"), goodLegacy)
	writeFile(t, filepath.Join(legacyDir, "broken.md"), brokenLegacy)
	writeFile(t, filepath.Join(legacyDir, "existing.md"), goodLegacy)
	writeFile(t, filepath.Join(targetDir, "existing.md"), existingV2)

	// Plugins: one legacy api=1, one modern api=2, and a stray non-dir file.
	v1Plugin := "id = \"old-clock\"\nversion = \"0.1.0\"\napi = 1\nentry = \"main.js\"\n"
	v2Plugin := "id = \"new-clock\"\nversion = \"0.2.0\"\napi = 2\nentry = \"main.js\"\n"
	writeFile(t, filepath.Join(pluginsDir, "old-clock", "plugin.toml"), v1Plugin)
	writeFile(t, filepath.Join(pluginsDir, "new-clock", "plugin.toml"), v2Plugin)
	writeFile(t, filepath.Join(pluginsDir, "README.md"), "not a plugin dir")

	// 1. DryRun writes nothing and creates no marker.
	dryRep, err := MigrateUserDir(legacyDir, targetDir, pluginsDir, Options{DryRun: true})
	if err != nil {
		t.Fatalf("DryRun MigrateUserDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, MarkerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DryRun must not write marker file, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "good.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DryRun must not write good.md, stat err=%v", err)
	}
	if len(dryRep.Items) != 4 {
		t.Fatalf("DryRun expected 4 items (broken, existing, good, old-clock), got %d: %+v", len(dryRep.Items), dryRep.Items)
	}

	// 2. Real first run migrates good.md, skips existing.md, leaves broken.md out, writes marker.
	rep1, err := MigrateUserDir(legacyDir, targetDir, pluginsDir, Options{})
	if err != nil {
		t.Fatalf("first MigrateUserDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetDir, MarkerFile)); err != nil {
		t.Fatalf("expected marker file to exist: %v", err)
	}

	// Verify legacy directory files were NEVER deleted or modified.
	if got := readFile(t, filepath.Join(legacyDir, "good.md")); got != goodLegacy {
		t.Fatalf("legacy good.md was mutated")
	}
	if got := readFile(t, filepath.Join(legacyDir, "broken.md")); got != brokenLegacy {
		t.Fatalf("legacy broken.md was mutated")
	}

	// Verify target directory state.
	gotGood := readFile(t, filepath.Join(targetDir, "good.md"))
	if !strings.Contains(gotGood, "type: select") || !strings.Contains(gotGood, "const note = await mako.ask(") || !strings.Contains(gotGood, "{{note}}") {
		t.Fatalf("migrated good.md unexpected:\n%s", gotGood)
	}
	if got := readFile(t, filepath.Join(targetDir, "existing.md")); got != existingV2 {
		t.Fatalf("existing.md should not have been overwritten without Force")
	}
	if _, err := os.Stat(filepath.Join(targetDir, "broken.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("broken.md must not be written to targetMetaDir")
	}

	byKey := map[string]Item{}
	for _, it := range rep1.Items {
		byKey[string(it.Kind)+":"+it.Name] = it
	}
	if it := byKey["meta-prompt:good"]; it.Status != StatusMigrated || it.Path != filepath.Join(targetDir, "good.md") {
		t.Errorf("unexpected good item: %+v", it)
	}
	if it := byKey["meta-prompt:existing"]; it.Status != StatusSkipped {
		t.Errorf("unexpected existing item: %+v", it)
	}
	if it := byKey["meta-prompt:broken"]; it.Status != StatusNeedsAgent || it.Original != brokenLegacy || len(it.Diagnostics) == 0 || it.Path != filepath.Join(legacyDir, "broken.md") {
		t.Errorf("unexpected broken item: %+v", it)
	}
	if it := byKey["plugin:old-clock"]; it.Status != StatusNeedsAgent || it.Original != v1Plugin || len(it.Diagnostics) == 0 {
		t.Errorf("unexpected plugin item: %+v", it)
	}
	if _, ok := byKey["plugin:new-clock"]; ok {
		t.Errorf("api=2 plugin should not appear in report")
	}

	// 3. Second run with marker present: idempotent, omits good/existing, still reports broken & old-clock.
	rep2, err := MigrateUserDir(legacyDir, targetDir, pluginsDir, Options{})
	if err != nil {
		t.Fatalf("second MigrateUserDir: %v", err)
	}
	if len(rep2.Items) != 2 {
		t.Fatalf("second run expected 2 unresolved items (broken + old-clock), got %d: %+v", len(rep2.Items), rep2.Items)
	}
	if rep2.Items[0].Kind != KindMetaPrompt || rep2.Items[0].Name != "broken" || rep2.Items[0].Status != StatusNeedsAgent {
		t.Errorf("unexpected item[0] on second run: %+v", rep2.Items[0])
	}
	if rep2.Items[1].Kind != KindPlugin || rep2.Items[1].Name != "old-clock" || rep2.Items[1].Status != StatusNeedsAgent {
		t.Errorf("unexpected item[1] on second run: %+v", rep2.Items[1])
	}

	// 4. Force run overwrites existing.md even when marker exists.
	repForce, err := MigrateUserDir(legacyDir, targetDir, pluginsDir, Options{Force: true})
	if err != nil {
		t.Fatalf("force MigrateUserDir: %v", err)
	}
	foundExistingMigrated := false
	for _, it := range repForce.Items {
		if it.Kind == KindMetaPrompt && it.Name == "existing" && it.Status == StatusMigrated {
			foundExistingMigrated = true
		}
	}
	if !foundExistingMigrated {
		t.Fatalf("expected existing.md to be migrated with Force=true, items=%+v", repForce.Items)
	}
	if got := readFile(t, filepath.Join(targetDir, "existing.md")); !strings.Contains(got, "type: select") {
		t.Fatalf("expected existing.md overwritten by Force=true, got:\n%s", got)
	}
}

func TestMigrateUserDir_MissingDirs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	rep, err := MigrateUserDir(
		filepath.Join(root, "no-templates"),
		filepath.Join(root, "no-meta"),
		filepath.Join(root, "no-plugins"),
		Options{},
	)
	if err != nil {
		t.Fatalf("missing dirs should not error: %v", err)
	}
	if len(rep.Items) != 0 {
		t.Fatalf("expected empty report, got %+v", rep.Items)
	}
}

func FuzzMigrateMetaPrompt(f *testing.F) {
	seeds := []string{
		"---\ndescription: Simple\nargs:\n  - name: mode\n    type: choice\n    options: [a, b]\n---\nMode: {{mode}}\n",
		"```js run\nglobalThis.x = await mako.prompt(\"claude\", \"hi\");\n```\n{{globalThis.x}}\n",
		"```js run\nglobalThis.c = 0;\nglobalThis.c++;\n```\n{{globalThis.c}}\n",
		"```js run\nif (true) { globalThis.y = 1; }\n```\n{{y}}\n",
		"```js run\nconst a = (await mako.agents()).agents.filter(x => x.allowTemplate);\n```\n",
		"{#raw}\n```js run\nglobalThis.x = mako.prompt('a', 'b');\n```\n{/raw}\n",
		"---\nargs: [{name: t, type: \"choice\", options: [x]}]\n---\n{@use child a=globalThis.x b=\"mako.prompt(\"}\n",
		"---\nunclosed front matter\ntype: choice\n",
		"```js run\nconst r = /mako\\.prompt\\(/g; const s = `hello ${await mako.prompt('a', `nested ${globalThis.k}`)}`;\n```\n",
		"---\r\nargs:\r\n  - name: a\r\n    type: 'choice'\r\n    options: [one, two]\r\n---\r\n{{a}}\r\n",
		"",
		"{{{",
		"```ts run\nconst x: number = 1;\nglobalThis.y = x + 1;\n```\n{{y}}",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		res := MigrateContent("fuzz", []byte(input), nil)
		if res.Status != StatusMigrated && res.Status != StatusNeedsAgent {
			t.Fatalf("unexpected status %q", res.Status)
		}
		if res.Status == StatusMigrated {
			if _, err := spec.ParseStatic("fuzz", res.Content); err != nil {
				t.Fatalf("StatusMigrated but spec.ParseStatic failed: %v\ninput=%q\noutput=%q", err, input, string(res.Content))
			}
			// Idempotency: migrating an already-migrated output must stay valid and stable.
			res2 := MigrateContent("fuzz", res.Content, nil)
			if res2.Status != StatusMigrated {
				t.Fatalf("second migration pass failed: status=%q diags=%v\npass1=%q", res2.Status, res2.Diagnostics, string(res.Content))
			}
			if !bytes.Equal(res2.Content, res.Content) {
				t.Fatalf("migration not idempotent:\npass1=%q\npass2=%q", string(res.Content), string(res2.Content))
			}
		}
	})
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
