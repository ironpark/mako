package instructions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	instspec "github.com/ironpark/mako/internal/agent/instructions/spec"
)

func TestValidFilenameAndPartial(t *testing.T) {
	validRegular := []string{
		"a.md",
		"chat-tex.md",
		"korean.md",
		"v2.0_beta.md",
		"01-first.md",
		strings.Repeat("a", 64) + ".md",
	}
	for _, name := range validRegular {
		if !ValidFilename(name) {
			t.Errorf("ValidFilename(%q) = false, want true", name)
		}
		if IsPartialFilename(name) {
			t.Errorf("IsPartialFilename(%q) = true, want false", name)
		}
	}

	validPartials := []string{
		"_a.md",
		"_common.md",
		"_style-rules.md",
		"_0.v1_x.md",
		"_" + strings.Repeat("a", 63) + ".md",
	}
	for _, name := range validPartials {
		if !ValidFilename(name) {
			t.Errorf("ValidFilename(%q) = false, want true", name)
		}
		if !IsPartialFilename(name) {
			t.Errorf("IsPartialFilename(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		".md",
		"_.md",
		"__double.md",
		"_-.md",
		"_.hidden.md",
		"noext",
		"chat-tex.txt",
		"Upper.md",
		"_Upper.md",
		".hidden.md",
		"-dash.md",
		"../evil.md",
		"sub/dir.md",
		`sub\dir.md`,
		"space name.md",
		"colon:name.md",
		strings.Repeat("a", 65) + ".md",
		"_" + strings.Repeat("a", 64) + ".md",
	}
	for _, name := range invalid {
		if ValidFilename(name) {
			t.Errorf("ValidFilename(%q) = true, want false", name)
		}
		if IsPartialFilename(name) {
			t.Errorf("IsPartialFilename(%q) = true, want false", name)
		}
	}
}

func TestBuiltinChatTex(t *testing.T) {
	if !IsBuiltin(BuiltinChatTex) {
		t.Fatalf("IsBuiltin(%q) = false", BuiltinChatTex)
	}
	if len(BuiltinSource(BuiltinChatTex)) == 0 {
		t.Fatalf("BuiltinSource(%q) is empty", BuiltinChatTex)
	}
	b := Builtin(BuiltinChatTex)
	if b == nil {
		t.Fatalf("Builtin(%q) = nil", BuiltinChatTex)
	}
	if !b.Builtin || b.Overridden || !b.Enabled || b.Order != 0 {
		t.Fatalf("unexpected builtin flags: %+v", b)
	}
	if b.Name != "TeX math in Chat" {
		t.Fatalf("Name = %q, want %q", b.Name, "TeX math in Chat")
	}
	if !b.IsPlain() {
		t.Fatalf("chat-tex.md should take the pure-Go fast path (IsPlain=true)")
	}

	res := Compose([]*Instruction{b}, Context{Agent: "claude", Delivery: "system"})
	if len(res.Errors) != 0 {
		t.Fatalf("Compose errors: %v", res.Errors)
	}
	if len(res.Sections) != 1 {
		t.Fatalf("got %d sections, want 1", len(res.Sections))
	}
	if !strings.Contains(res.Text, "$…$ inline, $$…$$ on lines of its own") {
		t.Fatalf("unexpected rendered chat-tex text: %q", res.Text)
	}
	if strings.Contains(res.Text, "{#raw}") || strings.Contains(res.Text, "{/raw}") {
		t.Fatalf("raw tags leaked into rendered output: %q", res.Text)
	}
}

func TestParseFrontMatterAndRoundTrip(t *testing.T) {
	// Default enabled=true when omitted.
	plain, err := Parse("simple.md", []byte("Always write idiomatic Go.\n"))
	if err != nil {
		t.Fatalf("Parse plain: %v", err)
	}
	if !plain.Enabled {
		t.Fatalf("Enabled = false, want default true")
	}
	if plain.DisplayName() != "simple" {
		t.Fatalf("DisplayName = %q, want %q", plain.DisplayName(), "simple")
	}

	// Full frontmatter round-trip.
	src := `---
name: Korean & concise
description: 한국어 간결 답변
enabled: true
order: 10
agents: [claude, codex, "claude:review"]
exclude_agents: ["codex:fast"]
---
항상 한국어로 답변하세요.
현재 프로젝트: {{project}} ({{os}})
`
	inst, err := Parse("korean.md", []byte(src))
	if err != nil {
		t.Fatalf("Parse korean: %v", err)
	}
	if !inst.IsPlain() {
		t.Fatalf("expected IsPlain=true for simple {{var}} template")
	}
	formatted := Format(inst)
	reparsed, err := Parse("korean.md", formatted)
	if err != nil {
		t.Fatalf("re-Parse formatted: %v\n%s", err, formatted)
	}
	if reparsed.Name != inst.Name || reparsed.Description != inst.Description ||
		reparsed.Enabled != inst.Enabled || reparsed.Order != inst.Order ||
		strings.Join(reparsed.Agents, ",") != strings.Join(inst.Agents, ",") ||
		strings.Join(reparsed.ExcludeAgents, ",") != strings.Join(inst.ExcludeAgents, ",") ||
		reparsed.Body != inst.Body {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", reparsed, inst)
	}

	// Error cases.
	badCases := []struct {
		name string
		body string
		want string
	}{
		{"BadName.md", "hi", "invalid instruction filename"},
		{"oversize.md", strings.Repeat("a", MaxFileBytes+1), "exceeds maximum size"},
		{"unclosed.md", "---\nname: x\nbody", "no closing ---"},
		{"unknown-field.md", "---\nunknown_key: 1\n---\nhi", "front matter"},
		{"bad-target.md", "---\nagents: [\"claude:\"]\n---\nhi", "invalid profile"},
		{"empty-target.md", "---\nexclude_agents: [\"\"]\n---\nhi", "empty target"},
		{"unknown-var.md", "Hello {{does_not_exist}}", "unknown variable"},
		{"bad-js.md", "Hello {{1 + * 2}}", "{{1 + * 2}}"},
	}
	for _, tc := range badCases {
		if _, err := Parse(tc.name, []byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%q) err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestTargetMatching(t *testing.T) {
	all, err := Parse("all.md", []byte("---\nexclude_agents: [codex:fast]\n---\nAll"))
	if err != nil {
		t.Fatal(err)
	}
	if !all.Matches("claude", "") || !all.Matches("codex", "") || !all.Matches("codex", "deep") {
		t.Fatalf("expected all.md to match claude, codex, codex:deep")
	}
	if all.Matches("codex", "fast") {
		t.Fatalf("expected exclude_agents codex:fast to exclude codex:fast")
	}

	scoped, err := Parse("scoped.md", []byte("---\nagents: [claude, codex:deep]\nexclude_agents: [claude:review]\n---\nScoped"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		agent, profile string
		want           bool
	}{
		{"claude", "", true},
		{"claude", "plan", true},
		{"claude", "review", false}, // exclude overrides agent inclusion
		{"codex", "", false},
		{"codex", "deep", true},
		{"agy", "", false},
	}
	for _, tc := range cases {
		if got := scoped.Matches(tc.agent, tc.profile); got != tc.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", tc.agent, tc.profile, got, tc.want)
		}
	}
}

func TestLoadAllOverridesAndBroken(t *testing.T) {
	// Non-existent dir returns built-ins only.
	files, broken := LoadAll(filepath.Join(t.TempDir(), "missing"))
	if len(broken) != 0 {
		t.Fatalf("missing dir broken = %v", broken)
	}
	if len(files) != 1 || files[0].Filename != BuiltinChatTex || !files[0].Builtin || files[0].Overridden {
		t.Fatalf("missing dir files = %+v", files)
	}

	dir := t.TempDir()
	// Override built-in chat-tex.md with enabled: false.
	if err := os.WriteFile(filepath.Join(dir, BuiltinChatTex), []byte("---\nenabled: false\n---\nDisabled\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Add valid user file + partial + broken file + oversized file + bad filename.
	if err := os.WriteFile(filepath.Join(dir, "korean.md"), []byte("---\norder: 10\n---\n한국어\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "_common.md"), []byte("Shared rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.md"), []byte("---\nunknown: true\n---\nbody"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.md"), []byte(strings.Repeat("x", MaxFileBytes+10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "UpperCase.md"), []byte("bad name"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Non-markdown files should be ignored silently.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignore me"), 0o600); err != nil {
		t.Fatal(err)
	}

	files, broken = LoadAll(dir)
	if len(broken) != 3 {
		t.Fatalf("got %d broken (%+v), want 3", len(broken), broken)
	}
	if len(files) != 3 {
		t.Fatalf("got %d loaded files, want 3", len(files))
	}
	var foundTex, foundPartial bool
	for _, f := range files {
		if f.Filename == BuiltinChatTex {
			foundTex = true
			if !f.Builtin || !f.Overridden || f.Enabled {
				t.Fatalf("overridden chat-tex flags wrong: %+v", f)
			}
		}
		if f.Filename == "_common.md" {
			foundPartial = true
			if !f.Partial {
				t.Fatalf("_common.md should have Partial=true")
			}
		}
	}
	if !foundTex || !foundPartial {
		t.Fatalf("expected overridden chat-tex.md and _common.md in LoadAll result")
	}

	// Compose must skip disabled chat-tex.md and skip partial _common.md as top-level section.
	res := Compose(files, Context{Agent: "claude"})
	if len(res.Sections) != 1 || res.Sections[0].Filename != "korean.md" || res.Text != "한국어" {
		t.Fatalf("unexpected Compose result: %+v", res)
	}
}

func TestTemplateSyntaxAndContextVariables(t *testing.T) {
	src := `---
name: Full template
order: 5
---
Agent={{agent}} Profile={{profile}} Target={{target}} Mode={{mode}}
Project={{project}} Path={{project_path}} Space={{space}} Node={{node}}
OS={{os}} Arch={{arch}} Date={{date}} MCP={{mcp_enabled}} Mode={{mcp_mode}} Deliv={{delivery}}
{#if mcp_enabled}
MCP is ON ({{mcp_mode}})
{:else if delivery == "hook"}
Hook without MCP
{:else}
No MCP
{/if}
{#match agent}
{:"claude" | "pi"}
Matched Claude/Pi
{:"codex"}
Matched Codex
{:else}
Other agent
{/match}
{@const tags = ["go", "ts"]}
{#each tags as tag, i}
- {{i}}: {{tag.toUpperCase()}}
{/each}
{#snippet badge(label)}[{{label}}]{/snippet}
{@render badge(project || "none")}
{#raw}Literal {{not_a_var}} and \frac{a}{b} and ` + "```js\nmako.ask(\"ignored inside raw\")\n```" + `{/raw}
Plain TeX: \frac{a}{b} and $x_1 + x_2$
`
	inst, err := Parse("full.md", []byte(src))
	if err != nil {
		t.Fatalf("Parse full.md: %v", err)
	}
	if inst.IsPlain() {
		t.Fatalf("expected IsPlain=false for control-flow template")
	}

	ctx := Context{
		Agent:       "claude",
		Profile:     "review",
		Mode:        "subagent",
		Project:     "mako",
		ProjectPath: "/work/mako",
		Space:       "oss",
		Node:        "macbook",
		OS:          "darwin",
		Arch:        "arm64",
		Date:        "2026-12-29",
		MCPEnabled:  true,
		MCPMode:     "tools",
		Delivery:    "system",
	}
	res := Compose([]*Instruction{inst}, ctx)
	if len(res.Errors) != 0 {
		t.Fatalf("Compose errors: %v", res.Errors)
	}
	wantSubstrings := []string{
		"Agent=claude Profile=review Target=claude:review Mode=subagent",
		"Project=mako Path=/work/mako Space=oss Node=macbook",
		"OS=darwin Arch=arm64 Date=2026-12-29 MCP=true Mode=tools Deliv=system",
		"MCP is ON (tools)",
		"Matched Claude/Pi",
		"- 0: GO",
		"- 1: TS",
		"[mako]",
		`Literal {{not_a_var}} and \frac{a}{b}`,
		`mako.ask("ignored inside raw")`,
		`Plain TeX: \frac{a}{b} and $x_1 + x_2$`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(res.Text, want) {
			t.Errorf("rendered text missing %q\ngot:\n%s", want, res.Text)
		}
	}

	// Verify boolean mcp_enabled=false takes the else-if branch.
	ctx2 := Context{Agent: "agy", OS: "linux", MCPEnabled: false, Delivery: "hook"}
	res2 := Compose([]*Instruction{inst}, ctx2)
	if len(res2.Errors) != 0 {
		t.Fatalf("Compose ctx2 errors: %v", res2.Errors)
	}
	if !strings.Contains(res2.Text, "Hook without MCP") || !strings.Contains(res2.Text, "Other agent") || !strings.Contains(res2.Text, "[none]") {
		t.Fatalf("unexpected ctx2 render:\n%s", res2.Text)
	}
}

func TestUsePartialsCycleAndDepth(t *testing.T) {
	// Plain {@use} fast path + partial exclusion from top-level sections.
	common, err := Parse("_common.md", []byte("Shared for {{project}} on {{os}}."))
	if err != nil {
		t.Fatal(err)
	}
	mainInst, err := Parse("main.md", []byte("Header\n{@use _common}\nFooter"))
	if err != nil {
		t.Fatal(err)
	}
	if !mainInst.IsPlain() || !common.IsPlain() {
		t.Fatalf("expected plain {@use} files to stay on pure-Go fast path")
	}
	res := Compose([]*Instruction{mainInst, common}, Context{Agent: "claude", Project: "mako", OS: "darwin"})
	if len(res.Errors) != 0 {
		t.Fatalf("Compose errors: %v", res.Errors)
	}
	if len(res.Sections) != 1 || res.Sections[0].Filename != "main.md" {
		t.Fatalf("expected only main.md section (partial excluded), got %+v", res.Sections)
	}
	if res.Text != "Header\nShared for mako on darwin.\nFooter" {
		t.Fatalf("got %q", res.Text)
	}

	// {@use} inside JS control flow with arguments.
	greet, err := Parse("_greet.md", []byte("Hello {{who}} from {{agent}}!"))
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := Parse("dyn.md", []byte("{#if project}{@use _greet who=project.toUpperCase()}{/if}"))
	if err != nil {
		t.Fatal(err)
	}
	res = Compose([]*Instruction{dyn, greet}, Context{Agent: "codex", Project: "mako"})
	if len(res.Errors) != 0 {
		t.Fatalf("Compose dyn errors: %v", res.Errors)
	}
	if res.Text != "Hello MAKO from codex!" {
		t.Fatalf("got %q", res.Text)
	}

	// Cycle detection (a -> b -> a) — fails open without blocking healthy sibling.
	cycA, err := Parse("cyc-a.md", []byte("A {@use _cyc-b}"))
	if err != nil {
		t.Fatal(err)
	}
	cycB, err := Parse("_cyc-b.md", []byte("B {@use cyc-a}"))
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := Parse("healthy.md", []byte("---\norder: 20\n---\nHealthy!"))
	if err != nil {
		t.Fatal(err)
	}
	res = Compose([]*Instruction{cycA, cycB, healthy}, Context{Agent: "claude"})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %+v", res.Errors)
	}
	if res.Text != "Healthy!" {
		t.Fatalf("fail-open should still emit healthy.md, got %q", res.Text)
	}

	// Depth guard: depth 8 succeeds, depth 9 fails.
	buildChain := func(depth int) []*Instruction {
		var list []*Instruction
		root, _ := Parse("root.md", []byte("{@use _p1}"))
		list = append(list, root)
		for i := 1; i < depth; i++ {
			name := "_p" + string(rune('0'+i)) + ".md"
			next := "_p" + string(rune('0'+i+1))
			f, _ := Parse(name, []byte("{@use "+next+"}"))
			list = append(list, f)
		}
		leafName := "_p" + string(rune('0'+depth)) + ".md"
		leaf, _ := Parse(leafName, []byte("LEAF"))
		list = append(list, leaf)
		return list
	}
	okChain := Compose(buildChain(MaxUseDepth), Context{Agent: "claude"})
	if len(okChain.Errors) != 0 || okChain.Text != "LEAF" {
		t.Fatalf("depth %d should succeed, got text=%q errs=%v", MaxUseDepth, okChain.Text, okChain.Errors)
	}
	tooDeep := Compose(buildChain(MaxUseDepth+1), Context{Agent: "claude"})
	if len(tooDeep.Errors) != 1 || !strings.Contains(tooDeep.Errors[0].Err.Error(), "depth") {
		t.Fatalf("depth %d should fail with depth error, got %+v", MaxUseDepth+1, tooDeep.Errors)
	}
}

func TestPureSideEffectFreeEnforcement(t *testing.T) {
	rejected := []struct {
		name string
		src  string
		want string
	}{
		{"js-fence", "```js\nreturn 1;\n```\n", "fenced blocks are not allowed"},
		{"js-run-fence", "```js run\nconst x = 1;\n```\n", "fenced blocks are not allowed"},
		{"ts-fence", "```ts\nconst x: number = 1;\nreturn x;\n```\n", "fenced blocks are not allowed"},
		{"mako-ask", `{{mako.ask("hi")}}`, `"mako" is forbidden`},
		{"mako-spawn", `{#if mako.spawn}x{/if}`, `"mako" is forbidden`},
		{"mako-fs", `{{mako.fs.read("a")}}`, `"mako" is forbidden`},
		{"global-mako-dot", `{{globalThis.mako}}`, "globalThis.mako is forbidden"},
		{"global-mako-bracket", `{{globalThis["mako"]}}`, `globalThis["mako"] is forbidden`},
		{"global-os-dot", `{{globalThis.os}}`, "globalThis.os is forbidden"},
		{"fetch", `{{fetch("https://example.com")}}`, `"fetch" is forbidden`},
		{"setTimeout", `{{setTimeout(() => {}, 1)}}`, `"setTimeout" is forbidden`},
		{"require", `{{require("fs")}}`, `"require" is forbidden`},
		{"eval", `{{eval("1+1")}}`, `"eval" is forbidden`},
		{"Function", `{{Function("return 1")()}}`, `"Function" is forbidden`},
		{"await", `{{await Promise.resolve(1)}}`, `"await" is not allowed`},
		{"std", `{{std.open("/etc/passwd")}}`, `"std" is forbidden`},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse("test.md", []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse(%q) err = %v, want substring %q", tc.src, err, tc.want)
			}
		})
	}

	// Runtime check: host globals are stripped and `os` is the read-only context string.
	probe, err := Parse("probe.md", []byte(`os={{os}} gMako={{typeof globalThis["ma"+"ko"]}} gOs={{typeof globalThis["o"+"s"]}} gTimer={{typeof globalThis["set"+"Timeout"]}}`))
	if err != nil {
		t.Fatalf("Parse probe: %v", err)
	}
	out, err := Render(context.Background(), probe, Context{OS: "darwin"}, nil)
	if err != nil {
		t.Fatalf("Render probe: %v", err)
	}
	if out != "os=darwin gMako=undefined gOs=undefined gTimer=undefined" {
		t.Fatalf("unexpected probe output: %q", out)
	}
}

func TestRuntimeTimeoutAndMemoryGuards(t *testing.T) {
	// Infinite loop must be interrupted within timeout (~100ms) and Compose fails open.
	inf, err := Parse("inf.md", []byte(`{{(() => { for (;;) {} })()}}`))
	if err != nil {
		t.Fatalf("Parse inf: %v", err)
	}
	okFile, err := Parse("ok.md", []byte("---\norder: 10\n---\nStill delivered"))
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	res := Compose([]*Instruction{inf, okFile}, Context{Agent: "claude"})
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("infinite loop took %v, expected fast interruption near %v", elapsed, DefaultEvalTimeout)
	}
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %+v", res.Errors)
	}
	if res.Text != "Still delivered" {
		t.Fatalf("expected fail-open text %q, got %q", "Still delivered", res.Text)
	}

	// Memory bomb (> 8 MiB allocation) must fail cleanly without crashing the process.
	memBomb, err := Parse("mem.md", []byte(`{{"x".repeat(20 * 1024 * 1024)}}`))
	if err != nil {
		t.Fatalf("Parse memBomb: %v", err)
	}
	if _, err := Render(context.Background(), memBomb, Context{Agent: "claude"}, nil); err == nil {
		t.Fatalf("expected memory bomb to fail")
	}
}

func TestComposedSizeCapAndWithDraft(t *testing.T) {
	// Create three 28 KiB files (each under 32 KiB MaxFileBytes, total 84 KiB > 64 KiB MaxComposedBytes).
	chunk := strings.Repeat("가", 9000) // 27,000 bytes (< 32 KiB), multi-byte UTF-8!
	a, err := Parse("a.md", []byte("---\norder: 1\n---\n"+chunk))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse("b.md", []byte("---\norder: 2\n---\n"+chunk))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse("c.md", []byte("---\norder: 3\n---\n"+chunk))
	if err != nil {
		t.Fatal(err)
	}
	res := Compose([]*Instruction{a, b, c}, Context{Agent: "claude"})
	if !res.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if res.Bytes > MaxComposedBytes {
		t.Fatalf("composed bytes %d > MaxComposedBytes %d", res.Bytes, MaxComposedBytes)
	}
	if len(res.Errors) == 0 || !errors.Is(res.Errors[0].Err, ErrComposedSizeLimit) {
		t.Fatalf("expected ErrComposedSizeLimit, got %+v", res.Errors)
	}
	// Ensure truncation preserved valid UTF-8.
	for i, r := range res.Text {
		if r == '\uFFFD' {
			t.Fatalf("invalid UTF-8 rune after truncation at byte %d", i)
		}
	}
	if res.EstimatedTokens <= 0 {
		t.Fatalf("EstimatedTokens = %d, want > 0", res.EstimatedTokens)
	}

	// WithDraft replaces built-in cleanly for preview.
	draft, err := Parse(BuiltinChatTex, []byte("---\nname: Custom TeX\nenabled: true\n---\nCustom TeX body"))
	if err != nil {
		t.Fatal(err)
	}
	merged := WithDraft(Builtins(), draft)
	preview := Compose(merged, Context{Agent: "claude"})
	if preview.Text != "Custom TeX body" || len(preview.Sections) != 1 || !preview.Sections[0].Builtin || !preview.Sections[0].Overridden {
		t.Fatalf("unexpected WithDraft preview: %+v", preview)
	}
}

func TestBOMFrontMatterAndInvalidUTF8(t *testing.T) {
	// UTF-8 BOM before LF and CRLF frontmatter must not drop frontmatter directives.
	bomLF := "\xef\xbb\xbf---\nname: BOM Test\nenabled: false\nagents: [claude]\nexclude_agents: [claude:review]\n---\nShould stay disabled\n"
	inst, err := Parse("bom-lf.md", []byte(bomLF))
	if err != nil {
		t.Fatalf("Parse BOM LF: %v", err)
	}
	if inst.Enabled {
		t.Fatalf("Enabled = true, want false (BOM must not drop frontmatter)")
	}
	if inst.Name != "BOM Test" {
		t.Fatalf("Name = %q, want %q", inst.Name, "BOM Test")
	}
	if len(inst.Agents) != 1 || inst.Agents[0] != "claude" {
		t.Fatalf("Agents = %v, want [claude]", inst.Agents)
	}
	if len(inst.ExcludeAgents) != 1 || inst.ExcludeAgents[0] != "claude:review" {
		t.Fatalf("ExcludeAgents = %v, want [claude:review]", inst.ExcludeAgents)
	}
	if inst.Body != "Should stay disabled\n" {
		t.Fatalf("Body = %q, want %q", inst.Body, "Should stay disabled\n")
	}
	if res := Compose([]*Instruction{inst}, Context{Agent: "claude"}); len(res.Sections) != 0 || res.Text != "" {
		t.Fatalf("disabled BOM file should not compose, got %+v", res)
	}

	bomCRLF := "\xef\xbb\xbf---\r\nenabled: false\r\nagents: [codex]\r\n---\r\nCRLF body\r\n"
	instCRLF, err := Parse("bom-crlf.md", []byte(bomCRLF))
	if err != nil {
		t.Fatalf("Parse BOM CRLF: %v", err)
	}
	if instCRLF.Enabled || len(instCRLF.Agents) != 1 || instCRLF.Agents[0] != "codex" || instCRLF.Body != "CRLF body\n" {
		t.Fatalf("unexpected BOM CRLF parse: %+v", instCRLF)
	}

	// Plain body with leading BOM strips the BOM cleanly.
	bomPlain, err := Parse("bom-plain.md", []byte("\xef\xbb\xbfHello {{agent}}"))
	if err != nil {
		t.Fatalf("Parse BOM plain: %v", err)
	}
	if bomPlain.Body != "Hello {{agent}}" {
		t.Fatalf("Body = %q, want %q", bomPlain.Body, "Hello {{agent}}")
	}

	// Invalid UTF-8 bytes must be rejected by ParseStatic/Parse and fail-open in LoadDir.
	invalidSamples := [][]byte{
		{0xff, 0xfe, 'a'},
		[]byte("---\nname: bad\n---\nhello \x80world"),
		[]byte("bad \xc3\x28 sequence"),
	}
	for i, sample := range invalidSamples {
		if _, err := ParseStatic("bad.md", sample); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("sample %d: ParseStatic err = %v, want UTF-8 error", i, err)
		}
		if _, err := Parse("bad.md", sample); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("sample %d: Parse err = %v, want UTF-8 error", i, err)
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad-utf8.md"), []byte{0xff, 0xfe, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "good.md"), []byte("Healthy"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, broken := LoadDir(dir)
	if len(broken) != 1 || broken[0].Filename != "bad-utf8.md" || !strings.Contains(broken[0].Err.Error(), "UTF-8") {
		t.Fatalf("expected bad-utf8.md in broken with UTF-8 error, got %+v", broken)
	}
	if len(files) != 1 || files[0].Filename != "good.md" {
		t.Fatalf("expected good.md loaded despite invalid UTF-8 sibling, got %+v", files)
	}
}

func TestUseFilteringDisabledAndExcluded(t *testing.T) {
	disabled, err := Parse("_disabled.md", []byte("---\nenabled: false\n---\nDISABLED"))
	if err != nil {
		t.Fatal(err)
	}
	claudeOnly, err := Parse("_claude.md", []byte("---\nagents: [claude]\n---\nCLAUDE_ONLY"))
	if err != nil {
		t.Fatal(err)
	}
	noReview, err := Parse("_no-review.md", []byte("---\nexclude_agents: [claude:review]\n---\nNO_REVIEW {{who}}"))
	if err != nil {
		t.Fatal(err)
	}
	disabledFile, err := Parse("off.md", []byte("---\nenabled: false\n---\nOFF_FILE"))
	if err != nil {
		t.Fatal(err)
	}

	// Plain fast-path {@use} must skip disabled and non-matching partials/files.
	plainRoot, err := Parse("plain.md", []byte("Start\n{@use _disabled}\n{@use _claude}\n{@use off}\nEnd"))
	if err != nil {
		t.Fatal(err)
	}
	if !plainRoot.IsPlain() {
		t.Fatalf("expected plain.md to take pure-Go fast path")
	}
	allFiles := []*Instruction{plainRoot, disabled, claudeOnly, noReview, disabledFile}

	resClaude := Compose(allFiles, Context{Agent: "claude"})
	if len(resClaude.Errors) != 0 {
		t.Fatalf("Compose claude errors: %v", resClaude.Errors)
	}
	if resClaude.Text != "Start\nCLAUDE_ONLY\nEnd" {
		t.Fatalf("claude plain render = %q, want %q", resClaude.Text, "Start\nCLAUDE_ONLY\nEnd")
	}

	resCodex := Compose(allFiles, Context{Agent: "codex"})
	if len(resCodex.Errors) != 0 {
		t.Fatalf("Compose codex errors: %v", resCodex.Errors)
	}
	if resCodex.Text != "Start\nEnd" {
		t.Fatalf("codex plain render = %q, want %q", resCodex.Text, "Start\nEnd")
	}

	// JS {@use} path (with args & control flow) must also skip disabled and excluded partials.
	jsRoot, err := Parse("js.md", []byte("{#if true}A\n{@use _disabled}\n{@use _no-review who=agent}\nB{/if}"))
	if err != nil {
		t.Fatal(err)
	}
	if jsRoot.IsPlain() {
		t.Fatalf("expected js.md to take QuickJS path")
	}
	jsFiles := []*Instruction{jsRoot, disabled, noReview}

	resAllowed := Compose(jsFiles, Context{Agent: "claude", Profile: "default"})
	if len(resAllowed.Errors) != 0 {
		t.Fatalf("Compose js allowed errors: %v", resAllowed.Errors)
	}
	if resAllowed.Text != "A\nNO_REVIEW claude\nB" {
		t.Fatalf("js allowed render = %q, want %q", resAllowed.Text, "A\nNO_REVIEW claude\nB")
	}

	resExcluded := Compose(jsFiles, Context{Agent: "claude", Profile: "review"})
	if len(resExcluded.Errors) != 0 {
		t.Fatalf("Compose js excluded errors: %v", resExcluded.Errors)
	}
	if resExcluded.Text != "A\nB" {
		t.Fatalf("js excluded render = %q, want %q", resExcluded.Text, "A\nB")
	}
}

func TestNestedUseSharedDeadline(t *testing.T) {
	// Each call to _burn spins for 35ms (< 100ms DefaultEvalTimeout individually),
	// so a single call succeeds, but 8 chained/repeated hops (280ms total) must
	// hit the single shared DefaultEvalTimeout deadline instead of getting a fresh
	// 100ms budget per hop.
	burn, err := Parse("_burn.md", []byte(`{{(() => { const end = Date.now() + 35; while (Date.now() < end) {} return "ok"; })()}}`))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := Render(context.Background(), burn, Context{Agent: "claude"}, nil); err != nil || out != "ok" {
		t.Fatalf("single _burn render failed: out=%q err=%v", out, err)
	}

	// Repeated {@use} inside JS loop sharing one deadline in Render.
	loopRoot, err := Parse("loop.md", []byte(`{#each [1, 2, 3, 4, 5, 6, 7, 8] as _}{@use _burn}{/each}`))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = Render(context.Background(), loopRoot, Context{Agent: "claude"}, map[string]*Instruction{
		burn.Filename: burn,
	})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected shared deadline timeout error, got err=%v (elapsed=%v)", err, elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("nested {@use} loop took %v, expected interruption near %v", elapsed, DefaultEvalTimeout)
	}

	// Nested hop chain (root -> _h1 -> _h2 -> _h3 -> _h4) in ComposeWithContext.
	h4, err := Parse("_h4.md", []byte(`{{(() => { const end = Date.now() + 45; while (Date.now() < end) {} return "4"; })()}}`))
	if err != nil {
		t.Fatal(err)
	}
	h3, err := Parse("_h3.md", []byte(`{{(() => { const end = Date.now() + 45; while (Date.now() < end) {} return ""; })()}}{@use _h4}`))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := Parse("_h2.md", []byte(`{{(() => { const end = Date.now() + 45; while (Date.now() < end) {} return ""; })()}}{@use _h3}`))
	if err != nil {
		t.Fatal(err)
	}
	h1, err := Parse("_h1.md", []byte(`{{(() => { const end = Date.now() + 45; while (Date.now() < end) {} return ""; })()}}{@use _h2}`))
	if err != nil {
		t.Fatal(err)
	}
	chainRoot, err := Parse("chain.md", []byte(`{@use _h1}`))
	if err != nil {
		t.Fatal(err)
	}
	okSibling, err := Parse("ok.md", []byte("---\norder: 10\n---\nOK"))
	if err != nil {
		t.Fatal(err)
	}

	res := ComposeWithContext(context.Background(), []*Instruction{chainRoot, h1, h2, h3, h4, okSibling}, Context{Agent: "claude"})
	if len(res.Errors) != 1 || res.Errors[0].Filename != "chain.md" || !strings.Contains(res.Errors[0].Err.Error(), "timed out") {
		t.Fatalf("expected chain.md timeout error, got %+v", res.Errors)
	}
	if res.Text != "OK" {
		t.Fatalf("expected fail-open ok.md after chain timeout, got %q", res.Text)
	}

	// Already-canceled context is checked immediately at renderPlain and resolveUse entry.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	plainUse, err := Parse("plain-use.md", []byte("{@use _p}"))
	if err != nil {
		t.Fatal(err)
	}
	part, err := Parse("_p.md", []byte("hi"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Render(canceledCtx, plainUse, Context{Agent: "claude"}, map[string]*Instruction{part.Filename: part}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled plain render err = %v, want context.Canceled", err)
	}
}

func TestReadBoundedFileNonRegular(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "subdir.md")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := instspec.ReadBoundedFile(subDir, MaxFileBytes); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("ReadBoundedFile(dir) err = %v, want not a regular file", err)
	}
}
