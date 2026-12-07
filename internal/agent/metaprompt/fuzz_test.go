package metaprompt

import (
	"bytes"
	"context"
	"testing"

	"github.com/ironpark/mako/internal/agent/metaprompt/migrate"
	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

func FuzzParseAndCompileMetaPrompt(f *testing.F) {
	seeds := []string{
		"Hello {{agent}}",
		"---\ndescription: hi\ntags: [review, go]\nmode: prompt\nargs:\n  - name: files\n    type: files\n    default: a.go,b.go\n---\nReview {{files}}\n",
		"---\nmode: workflow\nargs:\n  - name: env\n    type: select\n    options: [dev, prod]\n    default: dev\n---\n{#match env}{:dev}local{:_}remote{/match}\n",
		"```js run\nconst x = 1;\n```\n{{x + 1}}\n",
		"```js run\nreturn 1;\n```\n",
		"```ts run\nconst n: number = 2;\n```\n{{n}}\n",
		"{@use child a=1 b=\"hi\"}\n",
		"{#if true}{@const a = 1}{{a}}{/if}\n",
		"{#each [1, 2] as x, i}{{i}}:{{x}}{/each}\n",
		"{#snippet greet(who)}hi {{who}}{/snippet}{@render greet('world')}\n",
		"{#raw}{{not_a_hole}}{#if}```js\n}{/raw}\n",
		"---\nargs:\n  - name: bad\n    type: choice\n    options: [a]\n---\n{{bad}}",
		"Literal {{.NotJS}} text",
	}
	for _, s := range seeds {
		f.Add("fuzz", []byte(s))
	}

	f.Fuzz(func(t *testing.T, name string, data []byte) {
		if len(data) > 8192 {
			return
		}
		if !ValidName(name) {
			name = "fuzz"
		}

		// Must never panic on arbitrary inputs.
		_, _ = ParseMetadata(name, data)
		_ = Tags(string(data))
		_ = Placeholders(string(data))
		_ = Scripts(string(data))
		_ = Locals(string(data))

		m, err := Parse(name, data)
		if err != nil {
			return
		}

		// Whenever Parse succeeds, static parsing must also succeed unless
		// QuickJS demoted an invalid JS expression hole to literal text.
		hasExprHole := false
		for _, h := range Placeholders(m.Body) {
			if h.Expr != "" {
				hasExprHole = true
				break
			}
		}
		if !hasExprHole {
			if _, staticErr := spec.ParseStatic(name, data); staticErr != nil {
				t.Fatalf("Parse succeeded but spec.ParseStatic failed: %v\ninput:\n%s", staticErr, string(data))
			}
		}

		// Plain meta prompts must expand without panicking when all args are optional.
		if !m.HasScripts() {
			allOptional := true
			for _, a := range m.Args {
				if a.Required && a.Default == nil {
					allOptional = false
					break
				}
			}
			if allOptional {
				_, _ = m.Expand(context.Background(), "", map[string]string{"agent": "claude"})
			}
		}
	})
}

func FuzzMigrateWithFullValidate(f *testing.F) {
	seeds := []string{
		"---\ndescription: Simple\nargs:\n  - name: mode\n    type: choice\n    options: [a, b]\n---\nMode: {{mode}}\n",
		"---\ndescription: Default {type:choice} example\nargs:\n  - { name: m, description: \"한글\", type: \"choice\", options: [x, y] }\n---\n{{m}}\n",
		"```js run\nglobalThis.x = await mako.prompt(\"claude\", \"hi\");\n```\n{{globalThis.x}}\n",
		"```js run\nglobalThis.c = 0;\nglobalThis.c++;\n```\n{{globalThis.c}}\n",
		"```js run\nif (true) { globalThis.y = 1; }\n```\n{{y}}\n",
		"```js run\nconst a = (await mako.agents()).agents.filter(x => x.allowTemplate);\n```\n",
		"```js run\nconst a = { allowTemplate: 7 };\n```\n{{a.allowTemplate}}\n",
		"```js run\nconst f = (mako) => mako.prompt('a', 'b');\n```\n",
		"```ts run\nconst n: number = 1;\nglobalThis.y = n + 1;\n```\n{{y}}\n",
		"{#raw}\n```js run\nglobalThis.x = mako.prompt('a', 'b');\n```\n{/raw}\n",
		"```js run\nconst broken = (((;\n```\n",
		"---\nunclosed\ntype: choice\n",
	}
	for _, s := range seeds {
		f.Add("fuzz", []byte(s))
	}

	f.Fuzz(func(t *testing.T, name string, data []byte) {
		if len(data) > 8192 {
			return
		}
		if !ValidName(name) {
			name = "fuzz"
		}

		res := migrate.MigrateContent(name, data, Validate)
		if res.Status != migrate.StatusMigrated && res.Status != migrate.StatusNeedsAgent {
			t.Fatalf("unexpected status %q", res.Status)
		}
		if res.Status == migrate.StatusMigrated {
			if len(res.Diagnostics) != 0 {
				t.Fatalf("StatusMigrated must have empty Diagnostics, got %v", res.Diagnostics)
			}
			if _, err := Parse(name, res.Content); err != nil {
				t.Fatalf("StatusMigrated but Parse failed: %v\ninput=%q\noutput=%q", err, string(data), string(res.Content))
			}
			res2 := migrate.MigrateContent(name, res.Content, Validate)
			if res2.Status != migrate.StatusMigrated {
				t.Fatalf("second MigrateContent pass failed: status=%q diags=%v\npass1=%q", res2.Status, res2.Diagnostics, string(res.Content))
			}
			if res2.Changed {
				t.Fatalf("second MigrateContent pass reported Changed=true\npass1=%q\npass2=%q", string(res.Content), string(res2.Content))
			}
			if !bytes.Equal(res2.Content, res.Content) {
				t.Fatalf("migration not idempotent:\npass1=%q\npass2=%q", string(res.Content), string(res2.Content))
			}
		}
	})
}
