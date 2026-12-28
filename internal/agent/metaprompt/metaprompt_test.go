package metaprompt

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSharedJSRunScope(t *testing.T) {
	t.Parallel()
	t.Run("const let function class shared across blocks tags and holes", func(t *testing.T) {
		src := `---
args:
  - name: depth
    type: integer
    default: 2
  - name: tone
    type: select
    options: [kind, blunt]
    default: kind
---
` + "```js run\n" +
			"const prefix = tone === 'kind' ? 'please' : 'now';\n" +
			"let count = depth * 2;\n" +
			"function fmt(x) { return `${prefix}:${x}`; }\n" +
			"class Box { constructor(v) { this.v = v; } label() { return `[${this.v}]`; } }\n" +
			"```\n" +
			"```js run\n" +
			"count += 1;\n" +
			"const box = new Box(fmt(count));\n" +
			"const items = await Promise.resolve(['a', 'b']);\n" +
			"```\n" +
			"Hole={{box.label()}}\n" +
			"{#if count > 4}CountOK={{count}}{/if}\n" +
			"{#each items as it}<{{prefix}}-{{it}}>{/each}\n" +
			"{#match prefix}{:please}SOFT{:_}HARD{/match}\n" +
			"```js\nfmt(items.length)\n```\n" +
			"```js\nconst extra = await Promise.resolve(box.label());\nreturn extra + '!';\n```\n"
		m, err := Parse("shared", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if !m.HasScripts() || !m.NeedsTrust() {
			t.Fatalf("expected HasScripts=true NeedsTrust=true, got %v %v", m.HasScripts(), m.NeedsTrust())
		}
		got, err := m.Expand(t.Context(), "3", map[string]string{"agent": "claude"})
		if err != nil {
			t.Fatalf("Expand: %v", err)
		}
		want := "Hole=[please:7]\nCountOK=7\n<please-a><please-b>\nSOFT\nplease:2\n[please:7]!"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("top-level return in js run rejected", func(t *testing.T) {
		cases := []string{
			"```js run\nreturn 'early';\n```\n",
			"```js run\nif (true) { return 1; }\n```\n",
		}
		for _, src := range cases {
			_, err := Parse("bad-ret", []byte(src))
			if err == nil || !strings.Contains(err.Error(), "cannot return at top level") {
				t.Fatalf("src=%q: expected top-level return error, got %v", src, err)
			}
		}
	})

	t.Run("nested return inside function in js run allowed", func(t *testing.T) {
		src := "```js run\nfunction helper(n) { return n + 1; }\nconst fn = (x) => { return x * 2; };\n```\n{{helper(fn(3))}}"
		m, err := Parse("nested-ret", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		got, err := m.Expand(t.Context(), "", nil)
		if err != nil {
			t.Fatalf("Expand: %v", err)
		}
		if got != "7" {
			t.Fatalf("got %q, want 7", got)
		}
	})

	t.Run("duplicate top-level const rejected across js run blocks", func(t *testing.T) {
		src := "```js run\nconst x = 1;\n```\n```js run\nconst x = 2;\n```\n{{x}}"
		if _, err := Parse("dup-const", []byte(src)); err == nil {
			t.Fatal("expected compile error for duplicate top-level const across js run blocks")
		}
	})

	t.Run("duplicate const colliding with arg rejected", func(t *testing.T) {
		src := "---\nargs:\n  - name: file\n---\n```js run\nconst file = 'x';\n```\n{{file}}"
		if _, err := Parse("dup-arg", []byte(src)); err == nil {
			t.Fatal("expected compile error when js run redeclares arg with const")
		}
	})
}

func TestMultiValueFilesAndListArgs(t *testing.T) {
	t.Parallel()
	t.Run("scripted files arg is real JS array and renders comma-joined", func(t *testing.T) {
		src := `---
args:
  - name: files
    type: files
    required: true
---
Plain={{files}}
IsArr={{Array.isArray(files)}}
Count={{files.length}}
Items={#each files as f}[{{f}}]{/each}`
		m, err := Parse("review-files", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}

		got, err := m.Expand(t.Context(), `["a.go","dir/b,c.go"]`, nil)
		if err != nil {
			t.Fatalf("Expand JSON array: %v", err)
		}
		want := "Plain=a.go, dir/b,c.go\nIsArr=true\nCount=2\nItems=[a.go][dir/b,c.go]"
		if got != want {
			t.Fatalf("JSON array got:\n%s\nwant:\n%s", got, want)
		}

		got2, err := m.Expand(t.Context(), `a.go,"b,c.go"`, nil)
		if err != nil {
			t.Fatalf("Expand quoted comma: %v", err)
		}
		want2 := "Plain=a.go, b,c.go\nIsArr=true\nCount=2\nItems=[a.go][b,c.go]"
		if got2 != want2 {
			t.Fatalf("quoted comma got:\n%s\nwant:\n%s", got2, want2)
		}
	})

	t.Run("plain template with files arg renders without JS", func(t *testing.T) {
		src := "---\nargs:\n  - name: files\n    type: files\n    rest: true\n---\nReview: {{files}}\n"
		m, err := Parse("plain-files", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if m.HasScripts() || m.NeedsTrust() {
			t.Fatalf("expected plain template, got HasScripts=%v NeedsTrust=%v", m.HasScripts(), m.NeedsTrust())
		}
		got, err := m.Expand(t.Context(), "a.go b.go c.go", nil)
		if err != nil {
			t.Fatalf("Expand: %v", err)
		}
		if got != "Review: a.go, b.go, c.go" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("Fill accepts []string and []any directly", func(t *testing.T) {
		src := "---\nargs:\n  - name: items\n    type: list\n---\n{{items.join('|')}}"
		m, err := Parse("fill-list", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		got, err := m.Fill(t.Context(), map[string]any{"items": []any{"x", "y"}}, nil)
		if err != nil {
			t.Fatalf("Fill: %v", err)
		}
		if got != "x|y" {
			t.Fatalf("got %q, want x|y", got)
		}
	})
}

func TestFrontMatterV2AndValidate(t *testing.T) {
	t.Parallel()
	t.Run("choice rejected in v2", func(t *testing.T) {
		src := "---\nargs:\n  - name: mode\n    type: choice\n    options: [a, b]\n---\n{{mode}}"
		err := Validate("legacy", []byte(src))
		if err == nil || !strings.Contains(err.Error(), `type "choice" was removed`) {
			t.Fatalf("expected choice removal error, got %v", err)
		}
	})

	t.Run("tags mode and domain args round-trip", func(t *testing.T) {
		src := `---
description: Release checklist
tags: [Release, CI, release]
mode: workflow
args:
  - name: entry
    type: file
  - name: base
    type: branch
    default: main
  - name: reviewer
    type: agent
    default: claude:reviewer
---
Check {{entry}} against {{base}} with {{reviewer}}.
`
		m, err := Parse("release", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if m.Mode != ModeWorkflow {
			t.Fatalf("mode = %q, want workflow", m.Mode)
		}
		if len(m.Tags) != 2 || m.Tags[0] != "release" || m.Tags[1] != "ci" {
			t.Fatalf("tags = %v, want [release ci]", m.Tags)
		}
		if m.NeedsTrust() {
			t.Fatal("plain meta prompt should not require trust")
		}
		formatted := Format(m)
		m2, err := Parse("release", formatted)
		if err != nil {
			t.Fatalf("re-Parse formatted: %v", err)
		}
		got, err := m2.Expand(t.Context(), "cmd/main.go", nil)
		if err != nil {
			t.Fatalf("Expand: %v", err)
		}
		if got != "Check cmd/main.go against main with claude:reviewer." {
			t.Fatalf("got %q", got)
		}
	})
}

func TestLoadDirAndScriptErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "good.md"), []byte("Hello {{agent}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.md"), []byte("```js\nlet = ;\n```\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	good, broken := LoadDir(dir)
	if len(good) != 1 || good[0].Name != "good" || len(broken) != 1 || broken[0].Name != "bad" {
		t.Fatalf("LoadDir = (%d good, %d broken)", len(good), len(broken))
	}
	metaGood, metaBroken := LoadDirMetadata(dir)
	if len(metaGood) != 2 || len(metaBroken) != 0 {
		t.Fatalf("LoadDirMetadata = (%d good, %d broken)", len(metaGood), len(metaBroken))
	}

	// Runtime error attribution and CPU timeout.
	throws, err := Parse("throws", []byte("a\n```js\nthrow new Error('boom')\n```\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := throws.Expand(t.Context(), "", nil); err == nil || !strings.Contains(err.Error(), "block 1: boom") {
		t.Fatalf("expected block 1 error, got %v", err)
	}

	for _, code := range []string{
		"for (;;) {}",
		`Array.prototype.join.call({length: 2 ** 53 - 1}, "")`, // within one built-in
	} {
		loops, err := Parse("loops", []byte("```js run\n"+code+"\n```\n"))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if _, err := loops.Expand(ctx, "", nil); err == nil || !strings.Contains(err.Error(), "ran too long") {
			t.Fatalf("%s: expected timeout error, got %v", code, err)
		}
	}
}

func TestNeedsTrustUsesImmutableParseSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("demoted non-JS hole is plain after Parse", func(t *testing.T) {
		m, err := Parse("demoted", []byte("Hello {{not valid js ???}}"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if m.HasScripts() {
			t.Fatal("expected HasScripts() == false after hole demotion")
		}
		if m.NeedsTrust() {
			t.Fatal("expected NeedsTrust() == false for demoted plain snapshot")
		}
		got, err := m.Expand(t.Context(), "", nil)
		if err != nil || got != "Hello {{not valid js ???}}" {
			t.Fatalf("Expand = (%q, %v)", got, err)
		}
	})

	t.Run("mutating Body after Parse does not alter NeedsTrust or execution snapshot", func(t *testing.T) {
		m, err := Parse("plain-snap", []byte("Hello {{agent}}"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if m.NeedsTrust() {
			t.Fatal("expected NeedsTrust() == false")
		}
		// Mutate Body to inject a script after Parse; both NeedsTrust and Fill must stay on snapshot.
		m.Body = "```js\n1 + 1\n```"
		if m.NeedsTrust() {
			t.Fatal("NeedsTrust() drifted after m.Body mutation")
		}
		got, err := m.Expand(t.Context(), "", map[string]string{"agent": "claude"})
		if err != nil || got != "Hello claude" {
			t.Fatalf("Expand = (%q, %v), want (Hello claude, nil)", got, err)
		}

		// Empty body parsed via Parse also keeps an immutable non-nil snapshot.
		empty, err := Parse("empty-snap", nil)
		if err != nil {
			t.Fatalf("Parse empty: %v", err)
		}
		empty.Body = "```js\n1 + 1\n```"
		if empty.NeedsTrust() {
			t.Fatal("empty parsed snapshot drifted after m.Body mutation")
		}
	})

	t.Run("unparsed invalid body fails closed in NeedsTrust", func(t *testing.T) {
		for _, src := range []string{"{#if x}unclosed", "```js\nlet = ;\n```"} {
			m, err := ParseMetadata("broken-meta", []byte(src))
			if err != nil {
				t.Fatalf("ParseMetadata(%q): %v", src, err)
			}
			if !m.NeedsTrust() {
				t.Fatalf("src=%q: expected NeedsTrust() == true (fail closed) on unparsed broken body", src)
			}
		}
	})
}
