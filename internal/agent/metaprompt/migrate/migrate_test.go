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
description: Default {type:choice} example
# Top comment stays untouched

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
  - { name: extra, description: "모드 선택 🎯 Default {type:choice}", type: "choice", options: [a, b] }
  - name: note
    description: Default {type:choice} example
    type: 'choice'
    options: [x, y]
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
Mode={{mode}}, Style={{style}}, Format={{format}}, Tone={{tone}}, Extra={{extra}}, Note={{note}}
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
		"description: Default {type:choice} example\n# Top comment stays untouched\n\nargs:\n",
		"    type: select # pick a mode",
		"      type: choice should stay untouched here",
		"    type: select\n    options: [brief, detailed]",
		"    type: select\n    options: [md, json]",
		"  - { name: tone, options: [kind, blunt], type: select }",
		`  - { name: extra, description: "모드 선택 🎯 Default {type:choice}", type: select, options: [a, b] }`,
		"    description: Default {type:choice} example\n    type: select\n    options: [x, y]",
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

	src := "---\nargs: [{name: level, description: \"레벨 🚀\", type: choice, options: [low, high]}, {name: mode, description: \"모드\", type: \"choice\", options: [a, b]}]\n---\nLevel: {{level}} {{mode}}\n"
	res := MigrateContent("flow", []byte(src), nil)
	if res.Status != StatusMigrated || !res.Changed {
		t.Fatalf("unexpected result: status=%q changed=%v diags=%v", res.Status, res.Changed, res.Diagnostics)
	}
	want := "---\nargs: [{name: level, description: \"레벨 🚀\", type: select, options: [low, high]}, {name: mode, description: \"모드\", type: select, options: [a, b]}]\n---\nLevel: {{level}} {{mode}}\n"
	if string(res.Content) != want {
		t.Fatalf("unexpected migrated flow args:\ngot:  %q\nwant: %q", string(res.Content), want)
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
const firstAllowed = (await mako.agents()).agents[0].allowTemplate;
const profileAllowed = (await mako.agents()).agents[0].profiles[0].allowTemplate;
const anyProfileAllowed = (await mako.agents()).agents.some(a => a.profiles.some(p => p.allowTemplate));
const ignored1 = foo_mako.prompt("a", "b");
const ignored2 = obj.mako.prompt("a", "b");
const ignored3 = mako.promptFoo("a", "b");
const reply = await mako.prompt("claude:fast", "Review " + target);
` + "```" + `

{#if (await mako.agents()).agents.some(a => a.allowTemplate)}
  {@const check = await mako.prompt("claude", "ok")}
  {{await mako.prompt ("codex", target)}}
  {@render fmt(check)}
{:else if (await mako.agents()).agents[0]?.allowTemplate}
  fallback
{/if}

{#each (await mako.agents()).agents.filter(a => a.allowTemplate) as item}
  - {{item.name}}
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

{@use foo.allowTemplate note="mako.prompt(x)" who=(await mako.agents()).agents[0].allowTemplate val=(await mako.prompt("claude", target))}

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
		`const firstAllowed = (await mako.agents()).agents[0].allowMetaPrompt;`,
		`const profileAllowed = (await mako.agents()).agents[0].profiles[0].allowMetaPrompt;`,
		`const anyProfileAllowed = (await mako.agents()).agents.some(a => a.profiles.some(p => p.allowMetaPrompt));`,
		`const ignored1 = foo_mako.prompt("a", "b");`,
		`const ignored2 = obj.mako.prompt("a", "b");`,
		`const ignored3 = mako.promptFoo("a", "b");`,
		`const reply = await mako.ask("claude:fast", "Review " + target);`,
		`{#if (await mako.agents()).agents.some(a => a.allowMetaPrompt)}`,
		`{@const check = await mako.ask("claude", "ok")}`,
		`{{await mako.ask ("codex", target)}}`,
		`{:else if (await mako.agents()).agents[0]?.allowMetaPrompt}`,
		`{#each (await mako.agents()).agents.filter(a => a.allowMetaPrompt) as item}`,
		`{#match (await mako.ask("claude", "yes/no"))}`,
		`{@use foo.allowTemplate note="mako.prompt(x)" who=(await mako.agents()).agents[0].allowMetaPrompt val=(await mako.ask("claude", target))}`,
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

func TestMigrateContent_AllowTemplateUnprovableNeedsAgent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		src      string
		mustKeep string
	}{
		{
			name:     "arbitrary user object property",
			src:      "```js\nconst a = { allowTemplate: 7 };\nreturn a.allowTemplate;\n```\n",
			mustKeep: "return a.allowTemplate;",
		},
		{
			name:     "indirect variable from mako.agents",
			src:      "```js run\nconst list = (await mako.agents()).agents;\n```\n{{list[0].allowTemplate}}\n",
			mustKeep: "{{list[0].allowTemplate}}",
		},
		{
			name:     "map transforms agent entries into arbitrary object",
			src:      "```js\nreturn (await mako.agents()).agents.map(a => ({ allowTemplate: 7 }))[0].allowTemplate;\n```\n",
			mustKeep: "[0].allowTemplate;",
		},
		{
			name:     "shadowed callback parameter",
			src:      "```js run\nconst xs = (await mako.agents()).agents.filter(a => { const a = { allowTemplate: 1 }; return a.allowTemplate; });\n```\n",
			mustKeep: "return a.allowTemplate;",
		},
		{
			name:     "shadowed mako prevents mako.agents chain rewrite",
			src:      "```js run\nconst fn = (mako) => mako.agents().agents[0].allowTemplate;\n```\n",
			mustKeep: "mako.agents().agents[0].allowTemplate;",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := MigrateContent("allow", []byte(tc.src), nil)
			if res.Status != StatusNeedsAgent {
				t.Fatalf("expected StatusNeedsAgent, got %q (content:\n%s)", res.Status, res.Content)
			}
			if !strings.Contains(string(res.Content), tc.mustKeep) {
				t.Errorf("expected %q to stay untouched, got:\n%s", tc.mustKeep, res.Content)
			}
			foundDiag := false
			for _, d := range res.Diagnostics {
				if strings.Contains(d, ".allowTemplate") && strings.Contains(d, ".allowMetaPrompt") {
					foundDiag = true
					break
				}
			}
			if !foundDiag {
				t.Errorf("expected diagnostic explaining .allowTemplate -> .allowMetaPrompt, got %v", res.Diagnostics)
			}
		})
	}
}

func TestMigrateContent_MakoPromptShadowedAndResidualNeedsAgent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		src      string
		mustKeep string
	}{
		{
			name:     "arrow param shadows mako",
			src:      "```js run\nconst run = (mako) => mako.prompt(\"claude\", \"hi\");\n```\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "single-ident arrow param shadows mako",
			src:      "```js run\nconst run = mako => mako.prompt(\"claude\", \"hi\");\n```\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "nested const shadows mako",
			src:      "```js run\n{\n  const mako = { prompt: () => \"ok\" };\n  mako.prompt(\"claude\", \"hi\");\n}\n```\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "catch param shadows mako",
			src:      "```js run\ntry {} catch (mako) { mako.prompt(\"claude\", \"hi\"); }\n```\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "each binding shadows mako",
			src:      "{#each [1] as mako}\n{{mako.prompt(\"claude\", \"hi\")}}\n{/each}\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "snippet param shadows mako",
			src:      "{#snippet run(mako)}\n{{mako.prompt(\"claude\", \"hi\")}}\n{/snippet}\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "const tag shadows mako",
			src:      "{#if true}\n{@const mako = { prompt: () => \"ok\" }}\n{{mako.prompt(\"claude\", \"hi\")}}\n{/if}\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "front-matter arg shadows mako",
			src:      "---\nargs:\n  - name: mako\n    type: string\n---\n{{mako.prompt(\"claude\", \"hi\")}}\n",
			mustKeep: `mako.prompt("claude", "hi")`,
		},
		{
			name:     "aliased mako.prompt without call",
			src:      "```js run\nconst p = mako.prompt;\n```\n",
			mustKeep: `const p = mako.prompt;`,
		},
		{
			name:     "optional-chained mako?.prompt",
			src:      "```js run\nconst r = await mako?.prompt(\"claude\", \"hi\");\n```\n",
			mustKeep: `mako?.prompt("claude", "hi")`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := MigrateContent("mako-shadow", []byte(tc.src), nil)
			if res.Status != StatusNeedsAgent {
				t.Fatalf("expected StatusNeedsAgent, got %q (content:\n%s)", res.Status, res.Content)
			}
			if !strings.Contains(string(res.Content), tc.mustKeep) {
				t.Errorf("expected %q to stay untouched, got:\n%s", tc.mustKeep, res.Content)
			}
			if len(res.Diagnostics) == 0 {
				t.Errorf("expected non-empty diagnostics")
			}
		})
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

func TestMigrateContent_GlobalThisDestructuringAndForLoopPromotesToLet(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		src         string
		wantContain []string
	}{
		{
			name: "nested array destructuring globalThis",
			src:  "```js run\nglobalThis.x = 1;\n[[globalThis.x]] = [[2]];\n```\n{{globalThis.x}}\n",
			wantContain: []string{
				"let x = 1;",
				"[[x]] = [[2]];",
				"{{x}}",
			},
		},
		{
			name: "nested object destructuring globalThis",
			src:  "```js run\nglobalThis.x = 1;\n({ a: { b: globalThis.x } } = { a: { b: 2 } });\n```\n{{globalThis.x}}\n",
			wantContain: []string{
				"let x = 1;",
				"({ a: { b: x } } = { a: { b: 2 } });",
				"{{x}}",
			},
		},
		{
			name: "mixed array object destructuring bare ident",
			src:  "```js run\nglobalThis.x = 1;\n[{ a: x }] = [{ a: 2 }];\n```\n{{x}}\n",
			wantContain: []string{
				"let x = 1;",
				"[{ a: x }] = [{ a: 2 }];",
			},
		},
		{
			name: "multi-parenthesized destructuring bare ident",
			src:  "```js run\nglobalThis.x = 1;\n((({ a: x })) = { a: 2 });\n```\n{{x}}\n",
			wantContain: []string{
				"let x = 1;",
				"((({ a: x })) = { a: 2 });",
			},
		},
		{
			name: "for-of array destructuring globalThis",
			src:  "```js run\nglobalThis.x = 1;\nfor ([globalThis.x] of [[2]]) {}\n```\n{{globalThis.x}}\n",
			wantContain: []string{
				"let x = 1;",
				"for ([x] of [[2]]) {}",
			},
		},
		{
			name: "for-of object destructuring bare ident",
			src:  "```js run\nglobalThis.x = 1;\nfor ({ a: x } of [{ a: 2 }]) {}\n```\n{{x}}\n",
			wantContain: []string{
				"let x = 1;",
				"for ({ a: x } of [{ a: 2 }]) {}",
			},
		},
		{
			name: "for-of nested destructuring bare ident",
			src:  "```js run\nglobalThis.x = 1;\nfor ([{ a: { b: x } }] of [[{ a: { b: 2 } }]]) {}\n```\n{{x}}\n",
			wantContain: []string{
				"let x = 1;",
				"for ([{ a: { b: x } }] of [[{ a: { b: 2 } }]]) {}",
			},
		},
		{
			name: "for-await-of destructuring bare ident",
			src:  "```js run\nglobalThis.x = 1;\nasync function* gen() { yield [2]; }\nfor await ([x] of gen()) {}\n```\n{{x}}\n",
			wantContain: []string{
				"let x = 1;",
				"for await ([x] of gen()) {}",
			},
		},
		{
			name: "for-in destructuring bare ident",
			src:  "```js run\nglobalThis.x = \"\";\nconst obj = { a: 1 };\nfor ([x] in obj) {}\n```\n{{x}}\n",
			wantContain: []string{
				`let x = "";`,
				"for ([x] in obj) {}",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := MigrateContent("destr", []byte(tc.src), nil)
			if res.Status != StatusMigrated {
				t.Fatalf("expected StatusMigrated, got %q (diags: %v)\ncontent:\n%s", res.Status, res.Diagnostics, res.Content)
			}
			got := string(res.Content)
			if strings.Contains(got, "const x =") {
				t.Fatalf("must emit let x (not const x) for destructuring reassignment:\n%s", got)
			}
			for _, want := range tc.wantContain {
				if !strings.Contains(got, want) {
					t.Errorf("migrated output missing %q:\n%s", want, got)
				}
			}
		})
	}
}

func TestMigrateContent_GlobalThisObjectKeysAndLabelsStillMigrated(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "object literal key before globalThis.x",
			src:  "```js run\nconst o = { x: 1 };\nglobalThis.x = 2;\n```\n{{o.x}} {{globalThis.x}}\n",
			want: "const x = 2;",
		},
		{
			name: "object literal key after computed ternary key",
			src:  "```js run\nconst o = { [true ? \"a\" : \"b\"]: 1, x: 2 };\nglobalThis.x = 3;\n```\n{{o.x}} {{globalThis.x}}\n",
			want: "const x = 3;",
		},
		{
			name: "object literal key after parenthesized ternary value",
			src:  "```js run\nconst o = { a: (true ? 1 : 2), x: 3 };\nglobalThis.x = 4;\n```\n{{o.x}} {{globalThis.x}}\n",
			want: "const x = 4;",
		},
		{
			name: "object literal key inside RHS",
			src:  "```js run\nglobalThis.x = { x: 1 };\n```\n{{globalThis.x.x}}\n",
			want: "const x = { x: 1 };",
		},
		{
			name: "top-level statement label before globalThis.x",
			src:  "```js run\nx: while (false) {}\nglobalThis.x = 1;\n```\n{{globalThis.x}}\n",
			want: "const x = 1;",
		},
		{
			name: "statement label with break before globalThis.x",
			src:  "```js run\nx: while (false) { break x; }\nglobalThis.x = 1;\n```\n{{globalThis.x}}\n",
			want: "const x = 1;",
		},
		{
			name: "block-nested statement label before globalThis.x",
			src:  "```js run\n{ x: while (false) { break x; } }\nglobalThis.x = 1;\n```\n{{globalThis.x}}\n",
			want: "const x = 1;",
		},
		{
			name: "expression region object literal key before globalThis.x",
			src:  "{{ { x: 1 }.x }}\n```js run\nglobalThis.x = 2;\n```\n{{globalThis.x}}\n",
			want: "const x = 2;",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := MigrateContent("objlabel", []byte(tc.src), nil)
			if res.Status != StatusMigrated {
				t.Fatalf("expected StatusMigrated, got %q (diags: %v)\ncontent:\n%s", res.Status, res.Diagnostics, res.Content)
			}
			if !strings.Contains(string(res.Content), tc.want) {
				t.Errorf("expected %q, got:\n%s", tc.want, res.Content)
			}
		})
	}
}

func TestMigrateContent_GlobalThisAmbiguousLeftUntouched(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		src      string
		mustKeep string
	}{
		{
			name:     "dynamic bracket key",
			src:      "```js run\nconst k = \"foo\";\nglobalThis[k] = 42;\n```\n{{foo}}\n",
			mustKeep: `globalThis[k] = 42;`,
		},
		{
			name:     "dynamic bracket disqualifies sibling globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst k = \"x\";\nconst v = globalThis[k];\n```\n{{v}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "bare globalThis aliasing disqualifies globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst g = globalThis;\nconst v = g.x;\n```\n{{v}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "Object.keys(globalThis) disqualifies globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst ks = Object.keys(globalThis);\n```\n{{ks}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "optional chaining globalThis?.x disqualifies",
			src:      "```js run\nglobalThis.x = 1;\nconst v = globalThis?.x;\n```\n{{v}}\n",
			mustKeep: `globalThis.x = 1;`,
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
			name:     "ternary assignment",
			src:      "---\nargs:\n  - name: flag\n    type: boolean\n---\n```js run\nflag ? globalThis.y = 1 : 0;\n```\n",
			mustKeep: `globalThis.y = 1`,
		},
		{
			name:     "short-circuit assignment",
			src:      "---\nargs:\n  - name: flag\n    type: boolean\n---\n```js run\nflag && (globalThis.y = 1);\n```\n",
			mustKeep: `globalThis.y = 1`,
		},
		{
			name:     "compound assignment first mutation",
			src:      "```js run\nglobalThis.y += 1;\n```\n",
			mustKeep: `globalThis.y += 1;`,
		},
		{
			name:     "postfix increment first mutation",
			src:      "```js run\nglobalThis.y++;\n```\n",
			mustKeep: `globalThis.y++;`,
		},
		{
			name:     "prefix increment first mutation",
			src:      "```js run\n++globalThis.y;\n```\n",
			mustKeep: `++globalThis.y;`,
		},
		{
			name:     "delete globalThis property",
			src:      "```js run\nglobalThis.y = 1;\ndelete globalThis.y;\n```\n",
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
			name:     "compiler internal name collision",
			src:      "```js run\nglobalThis.__o = \"bad\";\n```\n",
			mustKeep: `globalThis.__o = "bad";`,
		},
		{
			name:     "existing top-level const collision",
			src:      "```js run\nconst dup = 1;\nglobalThis.dup = 2;\n```\n{{dup}}\n",
			mustKeep: `globalThis.dup = 2;`,
		},
		{
			name:     "nested block const shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n{\n  const x = 2;\n  const v = globalThis.x + x;\n}\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested function declaration shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n{\n  function x() { return globalThis.x; }\n}\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested class declaration shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n{\n  class x {}\n}\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "for-loop let binding shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nfor (let x = 0; x < 1; x++) { void globalThis.x; }\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "js value block local shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n```\n```js\nconst x = 2;\nreturn globalThis.x + x;\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "single-ident arrow param shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst f = x => globalThis.x + x;\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "destructured arrow params shadow globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst f = (a, { b: x = 2 }, ...rest) => globalThis.x + x;\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "rest arrow param shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst f = (...x) => globalThis.x;\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "function param shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nfunction f(a, x) { return globalThis.x + x; }\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "object method and setter param shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\nconst o = { set p(x) { void globalThis.x; } };\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "catch param shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\ntry {} catch (x) { void globalThis.x; }\n```\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested each item shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n```\n{#if true}\n{#each [2] as x}\n{{globalThis.x}} {{x}}\n{/each}\n{/if}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested each index shadows globalThis.idx",
			src:      "```js run\nglobalThis.idx = 99;\n```\n{#if true}\n{#each [2] as item, idx}\n{{globalThis.idx}} {{idx}}\n{/each}\n{/if}\n",
			mustKeep: `globalThis.idx = 99;`,
		},
		{
			name:     "nested snippet name shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n```\n{#if true}\n{#snippet x()}hi{/snippet}\n{{globalThis.x}}\n{/if}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested snippet param shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n```\n{#if true}\n{#snippet show(x)}{{globalThis.x}} {{x}}{/snippet}\n{/if}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested const tag shadows globalThis.x",
			src:      "```js run\nglobalThis.x = 1;\n```\n{#if true}\n{@const x = 2}\n{{globalThis.x}} {{x}}\n{/if}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "read before first assignment",
			src:      "{{globalThis.late}}\n```js run\nglobalThis.late = 1;\n```\n",
			mustKeep: `globalThis.late = 1;`,
		},
		{
			name:     "bare read before first assignment",
			src:      "```js run\nconst before = late;\nglobalThis.late = 1;\n```\n",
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
		{
			name:     "ternary consequent typeof before globalThis assignment",
			src:      "```js run\nconst t = true ? typeof x : \"\";\nglobalThis.x = 1;\n```\n{{t}} {{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent bare ident before globalThis assignment",
			src:      "```js run\nconst t = false ? x : \"\";\nglobalThis.x = 1;\n```\n{{t}} {{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent inside RHS of globalThis assignment",
			src:      "```js run\nglobalThis.x = true ? typeof x : \"\";\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = true ? typeof x : "";`,
		},
		{
			name:     "ternary consequent inside object literal value before globalThis assignment",
			src:      "```js run\nconst o = { a: true ? typeof x : \"\" };\nglobalThis.x = 1;\n```\n{{o.a}} {{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent inside parenthesized object literal value before globalThis assignment",
			src:      "```js run\nconst o = { a: (true ? typeof x : \"\") };\nglobalThis.x = 1;\n```\n{{o.a}} {{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent inside computed object key before globalThis assignment",
			src:      "```js run\nconst o = { [true ? typeof x : \"k\"]: 1 };\nglobalThis.x = 1;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "nested ternary alternate before globalThis assignment",
			src:      "```js run\nconst t = true ? false ? \"a\" : typeof x : \"b\";\nglobalThis.x = 1;\n```\n{{t}} {{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent inside object literal value in RHS",
			src:      "```js run\nglobalThis.x = { a: true ? typeof x : \"\" };\n```\n{{globalThis.x.a}}\n",
			mustKeep: `globalThis.x = { a: true ? typeof x : "" };`,
		},
		{
			name:     "ternary consequent inside computed key in RHS",
			src:      "```js run\nglobalThis.x = { [true ? typeof x : \"k\"]: 1 };\n```\n{{globalThis.x.undefined}}\n",
			mustKeep: `globalThis.x = { [true ? typeof x : "k"]: 1 };`,
		},
		{
			name:     "ternary aliased globalThis inside object literal value",
			src:      "```js run\nglobalThis.x = 1;\nconst o = { a: true ? globalThis : null };\n```\n{{o.a.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := MigrateContent("ambig", []byte(tc.src), nil)
			if !strings.Contains(string(res.Content), tc.mustKeep) {
				t.Errorf("expected %q to stay untouched, got:\n%s", tc.mustKeep, res.Content)
			}
			if res.Status != StatusNeedsAgent {
				t.Errorf("expected StatusNeedsAgent, got %q (content:\n%s)", res.Status, res.Content)
			}
			if len(res.Diagnostics) == 0 {
				t.Errorf("expected non-empty diagnostics")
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

func TestMigrateUserDir_InvalidFilenamesBothPasses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacyDir := filepath.Join(root, "templates")
	targetDir := filepath.Join(root, "meta-prompts")

	badFiles := []string{
		"리뷰.md",
		"_draft.md",
		"a+b.md",
		strings.Repeat("a", 65) + ".md",
	}
	body := "Hello {{branch}}\n"
	for _, fname := range badFiles {
		writeFile(t, filepath.Join(legacyDir, fname), body)
	}
	writeFile(t, filepath.Join(legacyDir, "valid.md"), body)

	// Pass 1 (initial)
	rep1, err := MigrateUserDir(legacyDir, targetDir, "", Options{})
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	checkBad := func(pass string, rep Report, wantCount int) {
		t.Helper()
		byName := map[string]Item{}
		for _, it := range rep.Items {
			byName[it.Name] = it
		}
		if len(rep.Items) != wantCount {
			t.Fatalf("%s: expected %d items, got %d: %+v", pass, wantCount, len(rep.Items), rep.Items)
		}
		for _, fname := range badFiles {
			name := strings.TrimSuffix(fname, ".md")
			it, ok := byName[name]
			if !ok {
				t.Errorf("%s: missing report item for invalid filename %q", pass, fname)
				continue
			}
			if it.Status != StatusNeedsAgent {
				t.Errorf("%s: %q status = %q, want StatusNeedsAgent", pass, fname, it.Status)
			}
			if it.Path != filepath.Join(legacyDir, fname) {
				t.Errorf("%s: %q path = %q, want %q", pass, fname, it.Path, filepath.Join(legacyDir, fname))
			}
			if len(it.Diagnostics) == 0 || !strings.Contains(it.Diagnostics[0], "rename") {
				t.Errorf("%s: %q diagnostics = %v, want rename guidance", pass, fname, it.Diagnostics)
			}
			if _, err := os.Stat(filepath.Join(targetDir, fname)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: invalid filename %q must never be written to targetMetaDir (stat err=%v)", pass, fname, err)
			}
		}
	}

	checkBad("pass 1", rep1, len(badFiles)+1)

	// Pass 2 (marker exists)
	rep2, err := MigrateUserDir(legacyDir, targetDir, "", Options{})
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	checkBad("pass 2", rep2, len(badFiles))

	// Force run must ALSO never write invalid filenames
	repForce, err := MigrateUserDir(legacyDir, targetDir, "", Options{Force: true})
	if err != nil {
		t.Fatalf("force pass: %v", err)
	}
	checkBad("force pass", repForce, len(badFiles)+1)
}

func TestMigrateUserDir_DirectoryAliasingGuard(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacyDir := filepath.Join(root, "templates")
	writeFile(t, filepath.Join(legacyDir, "hello.md"), "Hello {{branch}}\n")

	symlinkTarget := filepath.Join(root, "meta-link")
	if err := os.Symlink(legacyDir, symlinkTarget); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	symlinkRoot := filepath.Join(root, "root-link")
	if err := os.Symlink(root, symlinkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	cases := []struct {
		name   string
		legacy string
		target string
		force  bool
	}{
		{name: "identical path", legacy: legacyDir, target: legacyDir, force: false},
		{name: "identical path with Force", legacy: legacyDir, target: legacyDir, force: true},
		{name: "target symlink to legacy", legacy: legacyDir, target: symlinkTarget, force: false},
		{name: "target symlink to legacy with Force", legacy: legacyDir, target: symlinkTarget, force: true},
		{name: "legacy symlink to target", legacy: symlinkTarget, target: legacyDir, force: true},
		{name: "nonexistent aliased via symlinked parent", legacy: filepath.Join(root, "missing"), target: filepath.Join(symlinkRoot, "missing"), force: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := MigrateUserDir(tc.legacy, tc.target, "", Options{Force: tc.force}); err == nil {
				t.Fatalf("expected error for aliased directories (%q vs %q, force=%v)", tc.legacy, tc.target, tc.force)
			}
		})
	}
}

func TestMigrateUserDir_BrokenExistingTargetBothPasses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacyDir := filepath.Join(root, "templates")
	targetDir := filepath.Join(root, "meta-prompts")

	validLegacy := "Hello {{branch}}\n"
	brokenTarget := "---\nargs:\n  - name: mode\n    type: choice\n    options: [a, b]\n---\n{{mode}}\n"

	writeFile(t, filepath.Join(legacyDir, "clash.md"), validLegacy)
	writeFile(t, filepath.Join(targetDir, "clash.md"), brokenTarget)

	// Pass 1: broken existing target must be reported as StatusNeedsAgent (not StatusSkipped) and untouched.
	rep1, err := MigrateUserDir(legacyDir, targetDir, "", Options{})
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if len(rep1.Items) != 1 {
		t.Fatalf("pass 1: expected 1 item, got %+v", rep1.Items)
	}
	if rep1.Items[0].Status != StatusNeedsAgent || rep1.Items[0].Path != filepath.Join(targetDir, "clash.md") || len(rep1.Items[0].Diagnostics) == 0 {
		t.Fatalf("pass 1: unexpected item: %+v", rep1.Items[0])
	}
	if got := readFile(t, filepath.Join(targetDir, "clash.md")); got != brokenTarget {
		t.Fatalf("pass 1 must not clobber existing target without Force")
	}

	// Pass 2 (marker exists): must agree with pass 1 -> StatusNeedsAgent with same path and diagnostic.
	rep2, err := MigrateUserDir(legacyDir, targetDir, "", Options{})
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if len(rep2.Items) != 1 {
		t.Fatalf("pass 2: expected 1 item, got %+v", rep2.Items)
	}
	if rep2.Items[0].Status != StatusNeedsAgent || rep2.Items[0].Path != filepath.Join(targetDir, "clash.md") || len(rep2.Items[0].Diagnostics) == 0 {
		t.Fatalf("pass 2: unexpected item: %+v", rep2.Items[0])
	}
}

func TestWriteFileAtomicExclusive_NoClobber(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "prompt.md")

	if err := writeFileAtomicExclusive(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("first writeFileAtomicExclusive: %v", err)
	}
	if got := readFile(t, path); got != "first" {
		t.Fatalf("got %q, want %q", got, "first")
	}

	err := writeFileAtomicExclusive(path, []byte("second"), 0o600)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("second writeFileAtomicExclusive err = %v, want os.ErrExist", err)
	}
	if got := readFile(t, path); got != "first" {
		t.Fatalf("existing file was clobbered: got %q, want %q", got, "first")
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
		"---\ndescription: Default {type:choice} example\nargs:\n  - { name: m, description: \"한글\", type: \"choice\", options: [a, b] }\n---\n{{m}}\n",
		"```js run\nglobalThis.x = await mako.prompt(\"claude\", \"hi\");\n```\n{{globalThis.x}}\n",
		"```js run\nglobalThis.c = 0;\nglobalThis.c++;\n```\n{{globalThis.c}}\n",
		"```js run\nif (true) { globalThis.y = 1; }\n```\n{{y}}\n",
		"```js run\nconst a = (await mako.agents()).agents.filter(x => x.allowTemplate);\n```\n",
		"```js\nconst a = { allowTemplate: 7 };\nreturn a.allowTemplate;\n```\n",
		"{#raw}\n```js run\nglobalThis.x = mako.prompt('a', 'b');\n```\n{/raw}\n",
		"---\nargs: [{name: t, type: \"choice\", options: [x]}]\n---\n{@use child a=globalThis.x b=\"mako.prompt(\"}\n",
		"---\nunclosed front matter\ntype: choice\n",
		"```js run\nconst r = /mako\\.prompt\\(/g; const s = `hello ${await mako.prompt('a', `nested ${globalThis.k}`)}`;\n```\n",
		"---\r\nargs:\r\n  - name: a\r\n    type: 'choice'\r\n    options: [one, two]\r\n---\r\n{{a}}\r\n",
		"",
		"{{{",
		"```ts run\nconst x: number = 1;\nglobalThis.y = x + 1;\n```\n{{y}}",
		"```js run\nconst t = true ? typeof x : \"\";\nglobalThis.x = 1;\n```\n{{t}} {{globalThis.x}}\n",
		"```js run\nglobalThis.x = true ? typeof x : \"\";\n```\n{{globalThis.x}}\n",
		"```js run\nglobalThis.x = 1;\n[[globalThis.x]] = [[2]];\nfor ([globalThis.x] of [[3]]) {}\n```\n{{globalThis.x}}\n",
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
			if len(res.Diagnostics) != 0 {
				t.Fatalf("StatusMigrated must have empty Diagnostics, got %v", res.Diagnostics)
			}
			if _, err := spec.ParseStatic("fuzz", res.Content); err != nil {
				t.Fatalf("StatusMigrated but spec.ParseStatic failed: %v\ninput=%q\noutput=%q", err, input, string(res.Content))
			}
			// Idempotency: migrating an already-migrated output must stay valid and stable.
			res2 := MigrateContent("fuzz", res.Content, nil)
			if res2.Status != StatusMigrated {
				t.Fatalf("second migration pass failed: status=%q diags=%v\npass1=%q", res2.Status, res2.Diagnostics, string(res.Content))
			}
			if res2.Changed {
				t.Fatalf("second migration pass reported Changed=true\npass1=%q\npass2=%q", string(res.Content), string(res2.Content))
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
