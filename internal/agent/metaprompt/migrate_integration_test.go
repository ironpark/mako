package metaprompt_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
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
			{
				Name:            "claude",
				AllowMetaPrompt: true,
				Profiles: []metaprompt.ProfileEntry{
					{Name: "fast", AllowMetaPrompt: true},
					{Name: "slow", AllowMetaPrompt: false},
				},
			},
			{
				Name:            "codex",
				AllowMetaPrompt: false,
				Profiles: []metaprompt.ProfileEntry{
					{Name: "default", AllowMetaPrompt: false},
				},
			},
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

// runV1Semantics executes a v1 template under QuickJS with a v1 compatibility
// host shim (`__v1mako.prompt`, `__v1mako.agents()` exposing `.allowTemplate`)
// while keeping all `globalThis.*` statements and references intact.
func runV1Semantics(t *testing.T, name, v1Src, callArgs string) (string, []metaprompt.AskRequest) {
	t.Helper()

	shim := "```js run\n" +
		"const __v1mako = {\n" +
		"  prompt: (...a) => mako.ask(...a),\n" +
		"  agents: async (...a) => {\n" +
		"    const cat = await mako.agents(...a);\n" +
		"    return {\n" +
		"      ...cat,\n" +
		"      agents: cat.agents.map(ag => ({\n" +
		"        ...ag,\n" +
		"        allowTemplate: ag.allowMetaPrompt,\n" +
		"        profiles: (ag.profiles || []).map(p => ({ ...p, allowTemplate: p.allowMetaPrompt })),\n" +
		"      })),\n" +
		"    };\n" +
		"  },\n" +
		"};\n" +
		"```\n"

	// Split front matter (upgrading only type: choice -> select so v2 parser accepts args),
	// then prepend the v1 host shim and redirect `mako.` calls inside the body to `__v1mako.`.
	front := ""
	body := v1Src
	if strings.HasPrefix(v1Src, "---\n") {
		if end := strings.Index(v1Src[4:], "\n---\n"); end >= 0 {
			front = strings.ReplaceAll(v1Src[:4+end+5], "type: choice", "type: select")
			body = v1Src[4+end+5:]
		}
	}
	v1ExecSrc := front + shim + strings.ReplaceAll(body, "mako.", "__v1mako.")

	mp, err := metaprompt.Parse(name, []byte(v1ExecSrc))
	if err != nil {
		t.Fatalf("v1 shim Parse(%s): %v\nsrc:\n%s", name, err, v1ExecSrc)
	}
	host := &migrateTestHost{}
	out, err := mp.ExpandWith(t.Context(), callArgs, map[string]string{"branch": "main"}, host)
	if err != nil {
		t.Fatalf("v1 shim ExpandWith(%s): %v", name, err)
	}
	return out, host.asks
}

func TestMigrateDifferentialV1VsV2Execution(t *testing.T) {
	t.Parallel()

	migratedCases := []struct {
		name     string
		callArgs string
		v1       string
		wantOut  string
	}{
		{
			name:     "globalThis const let mutation and bare reassignment",
			callArgs: "deep",
			v1: `---
description: Default {type:choice} example
args:
  - name: depth
    type: choice
    options: [quick, deep]
    default: quick
---
` + "```js run\n" +
				`globalThis.total = 1;` + "\n" +
				`globalThis.cfg = { mode: depth };` + "\n" +
				`globalThis.cfg.mode = depth + "-checked";` + "\n" +
				`globalThis.reply = await mako.prompt("claude", globalThis.cfg.mode);` + "\n" +
				"```\n" +
				"```js run\n" +
				`globalThis.total += 2;` + "\n" +
				`[3, 4].forEach(n => { total += n; });` + "\n" +
				"```\n" +
				"```js\n" +
				`return globalThis.cfg.mode + ":" + globalThis.total;` + "\n" +
				"```\n" +
				"Reply={{globalThis.reply}} Total={{total}} Branch={{branch}}\n" +
				"{#if globalThis.total === 10}\n" +
				"EXACT\n" +
				"{/if}\n",
			wantOut: "deep-checked:10\nReply=plan-for-deep-checked Total=10 Branch=main\nEXACT",
		},
		{
			name:     "mako.agents catalog and profile allowTemplate chains",
			callArgs: "",
			v1: "```js run\n" +
				`const names = (await mako.agents()).agents.filter(a => a.allowTemplate).map(a => a.name);` + "\n" +
				`const firstAgent = (await mako.agents()).agents[0].allowTemplate;` + "\n" +
				`const firstProfile = (await mako.agents()).agents[0].profiles[0].allowTemplate;` + "\n" +
				`const secondProfile = (await mako.agents()).agents[0].profiles[1].allowTemplate;` + "\n" +
				`const anyProfile = (await mako.agents()).agents.some(a => a.profiles.some(p => p.allowTemplate));` + "\n" +
				`globalThis.summary = names.join(",") + "|" + firstAgent + "|" + firstProfile + "|" + secondProfile + "|" + anyProfile;` + "\n" +
				"```\n" +
				"{{globalThis.summary}}\n",
			wantOut: "claude|true|true|false|true",
		},
		{
			name:     "typescript run block with globalThis and mako.prompt",
			callArgs: "target.go",
			v1: `---
args:
  - name: file
    type: string
    required: true
---
` + "```ts run\n" +
				`const prefix: string = "ts:";` + "\n" +
				`globalThis.res = await mako.prompt("claude", prefix + file);` + "\n" +
				"```\n" +
				"{{globalThis.res}}\n",
			wantOut: "plan-for-ts:target.go",
		},
		{
			name:     "valid object literal keys and statement label with globalThis",
			callArgs: "",
			v1: "```js run\n" +
				`const o = { [true ? "a" : "b"]: 1, x: 2 };` + "\n" +
				`x: while (false) { break x; }` + "\n" +
				`globalThis.x = { x: o.x + o.a };` + "\n" +
				"```\n" +
				"{{globalThis.x.x}}\n",
			wantOut: "3",
		},
		{
			name:     "nested destructuring reassignments emit let",
			callArgs: "",
			v1: "```js run\n" +
				`globalThis.a = 1;` + "\n" +
				`[[globalThis.a]] = [[2]];` + "\n" +
				`globalThis.b = 1;` + "\n" +
				`({ p: { q: globalThis.b } } = { p: { q: 3 } });` + "\n" +
				`globalThis.c = 1;` + "\n" +
				`[{ k: c }] = [{ k: 4 }];` + "\n" +
				"```\n" +
				"{{globalThis.a}}|{{globalThis.b}}|{{c}}\n",
			wantOut: "2|3|4",
		},
		{
			name:     "for-of for-in and for-await-of destructuring reassignments emit let",
			callArgs: "",
			v1: "```js run\n" +
				`globalThis.a = 0;` + "\n" +
				`for ([globalThis.a] of [[10], [20]]) {}` + "\n" +
				`globalThis.b = 0;` + "\n" +
				`for ({ v: b } of [{ v: 30 }, { v: 40 }]) {}` + "\n" +
				`globalThis.c = "";` + "\n" +
				`const obj = { z: 1 };` + "\n" +
				`for ([c] in obj) {}` + "\n" +
				`globalThis.d = 0;` + "\n" +
				`async function* gen() { yield [50]; }` + "\n" +
				`for await ([d] of gen()) {}` + "\n" +
				"```\n" +
				"{{globalThis.a}}|{{b}}|{{c}}|{{d}}\n",
			wantOut: "20|40|z|50",
		},
		{
			name:     "ASI-separated class methods x and globalThis after field initializer migrate cleanly",
			callArgs: "",
			v1: "```js run\n" +
				"class C {\n" +
				"  a = 1\n" +
				"  x() { return 2; }\n" +
				"  globalThis() { return 3; }\n" +
				"}\n" +
				"globalThis.x = 10;\n" +
				"```\n" +
				"{{new C().x()}}|{{new C().globalThis()}}|{{globalThis.x}}\n",
			wantOut: "2|3|10",
		},
		{
			name:     "ternary assignment consequent with prefix increment across newline promotes to let",
			callArgs: "",
			v1: "```js run\n" +
				"globalThis.x = 1;\n" +
				"let a = 0;\n" +
				"const t = true ? a = ++\n" +
				"  x : 0;\n" +
				"```\n" +
				"{{globalThis.x}}|{{a}}|{{t}}\n",
			wantOut: "2|2|2",
		},
		{
			name:     "postfix update on keyword property across newline triggers ASI and migrates cleanly",
			callArgs: "",
			v1: "```js run\n" +
				"const obj = { default: 5 };\n" +
				"obj.default++\n" +
				"globalThis.x = obj.default;\n" +
				"```\n" +
				"{{globalThis.x}}\n",
			wantOut: "6",
		},
	}

	for _, tc := range migratedCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res := migrate.MigrateContent("diff", []byte(tc.v1), metaprompt.Validate)
			if res.Status != migrate.StatusMigrated {
				t.Fatalf("expected StatusMigrated, got %q (diags: %v)\ncontent:\n%s", res.Status, res.Diagnostics, res.Content)
			}
			if len(res.Diagnostics) != 0 {
				t.Fatalf("expected empty diagnostics, got %v", res.Diagnostics)
			}

			// Execute migrated v2 prompt directly in QuickJS.
			mp, err := metaprompt.Parse("diff", res.Content)
			if err != nil {
				t.Fatalf("metaprompt.Parse(v2): %v\ncontent:\n%s", err, res.Content)
			}
			v2Host := &migrateTestHost{}
			v2Out, err := mp.ExpandWith(t.Context(), tc.callArgs, map[string]string{"branch": "main"}, v2Host)
			if err != nil {
				t.Fatalf("ExpandWith(v2): %v", err)
			}

			// Execute original v1 template under v1 semantics in QuickJS.
			v1Out, v1Asks := runV1Semantics(t, "diff", tc.v1, tc.callArgs)

			if v2Out != v1Out {
				t.Fatalf("v1 vs v2 output mismatch!\nv1:\n%q\nv2:\n%q\nmigrated:\n%s", v1Out, v2Out, res.Content)
			}
			if !reflect.DeepEqual(v2Host.asks, v1Asks) {
				t.Fatalf("v1 vs v2 asks mismatch!\nv1: %+v\nv2: %+v", v1Asks, v2Host.asks)
			}
			if v2Out != tc.wantOut {
				t.Fatalf("output = %q, want %q", v2Out, tc.wantOut)
			}
		})
	}

	// Verify unsafe cases that would silently diverge from v1 semantics are
	// NEVER returned as StatusMigrated under full QuickJS Validate.
	unsafeCases := []struct {
		name     string
		v1       string
		mustKeep string
	}{
		{
			name:     "shadowed local const with globalThis read",
			v1:       "```js run\nglobalThis.x = 1;\nlet out = 0;\n{\n  const x = 2;\n  out = globalThis.x * 10 + x;\n}\n```\n{{out}}\n",
			mustKeep: "globalThis.x",
		},
		{
			name:     "shadowed arrow param with globalThis read",
			v1:       "```js run\nglobalThis.x = 1;\nconst f = (x) => globalThis.x + x;\n```\n{{f(5)}}\n",
			mustKeep: "globalThis.x",
		},
		{
			name:     "arbitrary user object allowTemplate",
			v1:       "```js\nconst a = { allowTemplate: 7 };\nreturn a.allowTemplate;\n```\n",
			mustKeep: "return a.allowTemplate;",
		},
		{
			name:     "shadowed mako.prompt",
			v1:       "```js run\nconst fn = (mako) => mako.prompt(\"a\", \"b\");\n```\n{{fn({ prompt: () => \"local\" })}}\n",
			mustKeep: `mako.prompt("a", "b")`,
		},
		{
			name:     "dynamic globalThis bracket access",
			v1:       "```js run\nglobalThis.x = 1;\nglobalThis[\"x\"] = 2;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "conditional globalThis assignment",
			v1:       "---\nargs:\n  - name: flag\n    type: boolean\n    default: \"false\"\n---\n```js run\nif (flag) { globalThis.y = 1; }\n```\n{{typeof globalThis.y}}\n",
			mustKeep: `globalThis.y = 1;`,
		},
		{
			name:     "ternary consequent before globalThis assignment avoids TDZ",
			v1:       "```js run\nconst t = true ? typeof x : \"\";\nglobalThis.x = 1;\n```\n{{t}}|{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent inside RHS avoids TDZ",
			v1:       "```js run\nglobalThis.x = true ? typeof x : \"\";\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = true ? typeof x : "";`,
		},
		{
			name:     "ternary consequent inside object value before globalThis assignment avoids TDZ",
			v1:       "```js run\nconst o = { a: true ? typeof x : \"\" };\nglobalThis.x = 1;\n```\n{{o.a}}|{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "ternary consequent inside object value in RHS avoids TDZ",
			v1:       "```js run\nglobalThis.x = { a: true ? typeof x : \"\" };\n```\n{{globalThis.x.a}}\n",
			mustKeep: `globalThis.x = { a: true ? typeof x : "" };`,
		},
		{
			name:     "object spread ternary consequent before globalThis assignment avoids TDZ",
			v1:       "```js run\nconst o = { ...true ? typeof x : \"\" };\nglobalThis.x = 1;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "object spread ternary consequent inside RHS avoids TDZ",
			v1:       "```js run\nglobalThis.x = { ...true ? typeof x : \"\" };\n```\n{{typeof globalThis.x}}\n",
			mustKeep: `globalThis.x = { ...true ? typeof x : "" };`,
		},
		{
			name:     "object spread bare globalThis alias disqualifies migration",
			v1:       "```js run\nglobalThis.x = 1;\nconst o = { ...true ? globalThis : {} };\n```\n{{o.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "object spread globalThis call disqualifies migration",
			v1:       "```js run\nglobalThis.x = 1;\nconst o = { ...false && globalThis() };\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field initializer with object literal before ternary avoids TDZ",
			v1:       "```js run\nclass C { static a = { b: 1 } ? typeof x : \"\"; }\nglobalThis.x = 1;\n```\n{{C.a}}|{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field initializer with function expr before ternary avoids TDZ",
			v1:       "```js run\nclass C { static a = function() {} ? typeof x : \"\"; }\nglobalThis.x = 1;\n```\n{{C.a}}|{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field initializer in RHS with object literal before ternary avoids TDZ",
			v1:       "```js run\nglobalThis.x = class C { static a = { b: 1 } ? typeof x : \"\"; };\n```\n{{globalThis.x.a}}\n",
			mustKeep: `globalThis.x = class C`,
		},
		{
			name:     "class field initializer bare globalThis alias after object literal disqualifies migration",
			v1:       "```js run\nclass C { static a = { b: 1 } ? globalThis : null; }\nglobalThis.x = 1;\n```\n{{C.a.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "arrow expression inside ternary consequent before globalThis assignment avoids TDZ",
			v1:       "```js run\nconst fn = true ? () => x : null;\nglobalThis.x = 7;\n```\n{{fn()}}\n",
			mustKeep: `globalThis.x = 7;`,
		},
		{
			name:     "object spread call before ternary arrow calling globalThis disqualifies migration",
			v1:       "```js run\nconst f = () => ({});\nglobalThis.x = 1;\nconst o = { ...false ? f() : () => { globalThis() } };\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field call after object literal before ternary arrow calling globalThis disqualifies migration",
			v1:       "```js run\nconst f = () => ({});\nglobalThis.x = 1;\nclass C { static a = !{ b: 1 } ? f() : () => { globalThis() }; }\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field call after object literal before ternary arrow referencing x before assignment",
			v1:       "```js run\nconst f = () => (() => 0);\nclass C { static a = !{ b: 1 } ? f() : () => { return x(); }; }\nglobalThis.x = () => 1;\n```\n{{C.a()}}\n",
			mustKeep: `globalThis.x = () => 1;`,
		},
		{
			name:     "object spread in RHS with ternary arrow self-referencing x",
			v1:       "```js run\nconst f = () => ({});\nglobalThis.x = { ...false ? f() : () => { return x(); } };\n```\n{{typeof globalThis.x}}\n",
			mustKeep: `globalThis.x = {`,
		},
		{
			name:     "ternary assignment consequent with prefix increment on globalThis across newline",
			v1:       "```js run\nglobalThis.x = 1;\nlet a = 0;\nconst t = false ? a = ++\n  globalThis : 0;\n```\n{{globalThis.x}}|{{t}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field multiline compound assignment += typeof x before assignment avoids TDZ",
			v1:       "```js run\nlet s = \"\";\nclass C {\n  static a = s\n    += typeof x < \"z\"\n}\nglobalThis.x = 1;\n```\n{{C.a}}|{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "RHS multiline compound assignment += typeof x avoids self-TDZ",
			v1:       "```js run\nlet s = \"\";\nglobalThis.x = s\n  += typeof x;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = s`,
		},
		{
			name:     "class field multiline logical assignment &&= globalThis() disqualifies migration",
			v1:       "```js run\nlet f = false;\nclass C {\n  static a = f\n    &&= globalThis()\n}\nglobalThis.x = 1;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "RHS prefix increment across newline before typeof x avoids self-TDZ",
			v1:       "```js run\nlet a = 0;\nglobalThis.x = ++\n  a + typeof x;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = ++`,
		},
		{
			name:     "declarator list prefix increment across newline detects shadowed x",
			v1:       "```js run\nlet b = 0;\nglobalThis.x = 1;\nlet out = 0;\n{\n  const a = ++\n    b, x = 2;\n  out = globalThis.x * 10 + x;\n}\n```\n{{out}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "class field prefix increment across newline before ternary arrow calling globalThis",
			v1:       "```js run\nlet a = 0;\nconst g = () => ({});\nglobalThis.x = 1;\nclass C {\n  static f = ++\n    a ? g() : () => { globalThis() }\n}\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "RHS function expression tagged template across newline avoids self-TDZ",
			v1:       "```js run\nglobalThis.x = function() { return \"tagged:\" + arguments[1]; }\n  `${typeof x}`;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = function()`,
		},
		{
			name:     "class field function expression tagged template across newline before ternary arrow calling globalThis",
			v1:       "```js run\nconst f = () => ({});\nglobalThis.x = 1;\nclass C {\n  static a = function() { return false; }\n    `t` ? f() : () => { globalThis() }\n}\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "declarator list function expression tagged template across newline detects shadowed x",
			v1:       "```js run\nglobalThis.x = 1;\nlet out = 0;\n{\n  const f = function() { return 1; }\n    `a`, x = 2;\n  out = globalThis.x * 10 + x;\n}\n```\n{{out}}\n",
			mustKeep: `globalThis.x = 1;`,
		},
		{
			name:     "RHS dead-branch literal tagged template across newline avoids self-TDZ",
			v1:       "```js run\nglobalThis.x = false ? 1\n  `t` : typeof x;\n```\n{{globalThis.x}}\n",
			mustKeep: `globalThis.x = false ? 1`,
		},
	}

	for _, tc := range unsafeCases {
		t.Run("rejects_unsafe/"+tc.name, func(t *testing.T) {
			t.Parallel()
			res := migrate.MigrateContent("unsafe", []byte(tc.v1), metaprompt.Validate)
			if res.Status != migrate.StatusNeedsAgent {
				t.Fatalf("expected StatusNeedsAgent, got %q\ncontent:\n%s", res.Status, res.Content)
			}
			if !strings.Contains(string(res.Content), tc.mustKeep) {
				t.Errorf("expected %q untouched, got:\n%s", tc.mustKeep, res.Content)
			}
			if len(res.Diagnostics) == 0 {
				t.Errorf("expected non-empty diagnostics")
			}
		})
	}
}
