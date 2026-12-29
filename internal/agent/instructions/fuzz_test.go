package instructions

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzParse(f *testing.F) {
	f.Add("chat-tex.md", string(BuiltinSource(BuiltinChatTex)))
	f.Add("korean.md", "---\nname: Korean\nenabled: true\norder: 10\nagents: [claude, codex:deep]\nexclude_agents: [codex:fast]\n---\n안녕 {{project}} ({{os}})\n")
	f.Add("_common.md", "{#if mcp_enabled}MCP on{:else}MCP off{/if}\n{#raw}{{x}}{/raw}")
	f.Add("bad.md", "```js\nmako.ask('hi')\n```")
	f.Add("../escape.md", "body")
	f.Add("match.md", "{#match agent}{:\"claude\"}C{:else}O{/match}")
	f.Add("each.md", "{@const xs = [1,2]}{#each xs as x, i}{{i}}:{{x}}{/each}")
	f.Add("snippet.md", "{#snippet hi(n)}Hi {{n}}{/snippet}{@render hi(agent)}")
	f.Add("bom.md", "\xef\xbb\xbf---\nenabled: false\nagents: [claude]\n---\nBody\n")
	f.Add("bom-crlf.md", "\xef\xbb\xbf---\r\nenabled: false\r\n---\r\nBody\r\n")
	f.Add("bad-utf8.md", string([]byte{0xff, 0xfe, 'a'}))

	f.Fuzz(func(t *testing.T, filename, raw string) {
		inst, err := ParseStatic(filename, []byte(raw))
		if err != nil {
			return
		}
		if !utf8.ValidString(raw) {
			t.Fatalf("ParseStatic accepted invalid UTF-8 input")
		}
		if !utf8.ValidString(inst.Body) {
			t.Fatalf("ParseStatic produced invalid UTF-8 body")
		}
		if !ValidFilename(inst.Filename) {
			t.Fatalf("ParseStatic accepted invalid filename %q", inst.Filename)
		}
		if len(raw) > MaxFileBytes {
			t.Fatalf("ParseStatic accepted oversized file (%d bytes)", len(raw))
		}
		// Ensure formatted output round-trips through ParseStatic cleanly.
		formatted := Format(inst)
		if len(formatted) <= MaxFileBytes {
			if _, err := ParseStatic(inst.Filename, formatted); err != nil {
				t.Fatalf("Format output failed ParseStatic: %v\nraw:\n%s\nformatted:\n%s", err, raw, formatted)
			}
		}
	})
}

func FuzzRender(f *testing.F) {
	f.Add("Hello {{agent}} in {{project}} on {{os}}", "claude", "review", "mako", true)
	f.Add("{#if mcp_enabled}MCP:{{mcp_mode}}{:else}NO-MCP{/if}", "agy", "", "app", false)
	f.Add("{#match agent}{:\"claude\"}C{:\"codex\"}X{:else}Other{/match}", "codex", "fast", "repo", true)
	f.Add("{#raw}$x^2 + y^2 = z^2${/raw} \\frac{a}{b}", "pi", "", "math", false)
	f.Add("{@use _part}", "claude", "", "demo", true)
	f.Add("{@use _disabled}", "claude", "", "demo", true)
	f.Add("```js\nreturn 1;\n```", "claude", "", "demo", true)
	f.Add("{{mako.ask('x')}}", "claude", "", "demo", true)

	part, err := ParseStatic("_part.md", []byte("Partial: {{project}}"))
	if err != nil {
		f.Fatal(err)
	}
	disabledPart, err := ParseStatic("_disabled.md", []byte("---\nenabled: false\n---\nSECRET_DISABLED"))
	if err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, body, agentName, profile, project string, mcpEnabled bool) {
		// Keep fuzz runtime fast by skipping huge inputs and non-plain QuickJS
		// loops that would burn 100ms per input; validate static parsing on all
		// inputs and exercise full Render/Compose on valid plain & small inputs.
		if len(body) > 4096 {
			return
		}
		inst, err := ParseStatic("fuzz.md", []byte(body))
		if err != nil {
			return
		}
		ctx := Context{
			Agent:      agentName,
			Profile:    profile,
			Mode:       "main",
			Project:    project,
			OS:         "darwin",
			Arch:       "arm64",
			Date:       "2026-12-29",
			MCPEnabled: mcpEnabled,
			MCPMode:    "tools",
			Delivery:   "system",
		}
		if inst.IsPlain() {
			res := Compose([]*Instruction{inst, part, disabledPart}, ctx)
			if res.Bytes > MaxComposedBytes {
				t.Fatalf("Compose exceeded MaxComposedBytes: %d", res.Bytes)
			}
			if !strings.Contains(body, "SECRET_DISABLED") && strings.Contains(res.Text, "SECRET_DISABLED") {
				t.Fatalf("Compose leaked disabled partial via {@use}")
			}
			if utf8.ValidString(body) && utf8.ValidString(agentName) && utf8.ValidString(profile) && utf8.ValidString(project) && !utf8.ValidString(res.Text) {
				t.Fatalf("Compose produced invalid UTF-8: %q", res.Text)
			}
			return
		}
		// For non-plain inputs, verify QuickJS compile/render never panics or exceeds cap
		// on inputs without unbounded loops.
		if strings.Contains(body, "while") || strings.Contains(body, "for") || strings.Contains(body, "repeat") {
			return
		}
		out, err := Render(context.Background(), inst, ctx, map[string]*Instruction{
			part.Filename:         part,
			disabledPart.Filename: disabledPart,
		})
		if err == nil {
			if len(out) > MaxComposedBytes {
				t.Fatalf("Render exceeded MaxComposedBytes: %d", len(out))
			}
			if !strings.Contains(body, "SECRET_DISABLED") && strings.Contains(out, "SECRET_DISABLED") {
				t.Fatalf("Render leaked disabled partial via {@use}")
			}
		}
	})
}
