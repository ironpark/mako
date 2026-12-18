package spec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func genJSFragment() homun.Gen[string] {
	parts := []string{
		"const x = 1;",
		"let s = `a ${b + `${c}`} d`;",
		"const r = /[a-z\\/]+/gi;",
		"/* block comment */",
		"// line comment\n",
		"async function f(a, b) { return await a?.b ?? 0; }",
		"if (x > 0) { x++; } else { x--; }",
		"\"escaped \\\" quote\"",
		"'single \\' quote'",
		"`unclosed template ${foo",
		"/* unclosed comment",
		"/{unclosed",
		"a / b / c",
		"globalThis.k = 42;",
	}
	return homun.Custom(func(s *homun.Source) string {
		n := s.Draw(gen.IntRange(1, 6))
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteString(s.Draw(gen.OneOf(" ", "\n", ";", "")))
			}
			if s.Draw(gen.Bool()) {
				b.WriteString(s.Draw(gen.OneOf(parts...)))
			} else {
				b.WriteString(s.Draw(gen.StringUTF8(0, 24)))
			}
		}
		return b.String()
	})
}

func checkLexJSInvariants(t *homun.T) {
	src := t.Draw("js_src", genJSFragment())
	toks := LexJS(src)
	prevEnd := 0
	for i, tok := range toks {
		if tok.Start < 0 || tok.End < tok.Start || tok.End > len(src) {
			t.Fatalf("token[%d] out of bounds [%d,%d] for len=%d: %+v", i, tok.Start, tok.End, len(src), tok)
		}
		if tok.Start < prevEnd {
			t.Fatalf("token[%d] overlaps previous end %d: %+v", i, prevEnd, tok)
		}
		if src[tok.Start:tok.End] != tok.Text {
			t.Fatalf("token[%d] slice %q != Text %q", i, src[tok.Start:tok.End], tok.Text)
		}
		prevEnd = tok.End
	}
	// Determinism + crash-freedom of NeedsFunction / NeedsTopLevelReturn.
	nf1 := NeedsFunction(src)
	nf2 := NeedsFunction(src)
	if nf1 != nf2 {
		t.Fatalf("NeedsFunction not deterministic on %q", src)
	}
	_ = NeedsTopLevelReturn(src)
}

func TestLexJSInvariantsHomun(t *testing.T) {
	homun.Check(t, checkLexJSInvariants,
		homun.WithChecks(300),
		homun.WithPropID("metaprompt_lexjs_invariants"),
	)
}

func FuzzLexJSInvariants(f *testing.F) {
	homun.Fuzz(f, checkLexJSInvariants, homun.WithPropID("metaprompt_lexjs_invariants"))
}

func checkMetaPromptParseCompile(t *homun.T) {
	// 1. Structured valid MetaPrompt v2 document must parse and compile deterministically.
	argVal := t.Draw("arg_val", gen.StringAlphaNum(1, 12))
	useIf := t.Draw("use_if", gen.Bool())
	useEach := t.Draw("use_each", gen.Bool())
	useMatch := t.Draw("use_match", gen.Bool())
	useRaw := t.Draw("use_raw", gen.Bool())
	useScript := t.Draw("use_script", gen.Bool())

	var body strings.Builder
	body.WriteString("---\n")
	body.WriteString("description: generated test prompt\n")
	body.WriteString("args:\n")
	body.WriteString("  - name: target\n    type: string\n")
	body.WriteString("  - name: mode\n    type: select\n    options: [fast, safe]\n    default: fast\n")
	body.WriteString("  - name: items\n    type: list\n    default: \"a, b\"\n")
	body.WriteString("---\n")
	if useScript {
		body.WriteString("```js\nconst tag = target + \"!\";\n```\n")
	}
	body.WriteString("Target: {{target}}\n")
	if useIf {
		body.WriteString("{#if target}\nYes {{target}}\n{:else}\nNo\n{/if}\n")
	}
	if useEach {
		body.WriteString("{#each items as it}\n- {{it}}\n{/each}\n")
	}
	if useMatch {
		body.WriteString("{#match mode}\n{:fast}\nFAST\n{:safe}\nSAFE\n{/match}\n")
	}
	if useRaw {
		body.WriteString("{#raw}\n{{#if not_parsed}}\n{/raw}\n")
	}

	rawDoc := []byte(body.String())
	mp1, err := ParseStatic("genprompt", rawDoc)
	if err != nil {
		t.Fatalf("ParseStatic valid doc failed: %v\n%s", err, rawDoc)
	}
	comp1, err := mp1.Compile(mp1.ParsedNodes())
	if err != nil {
		t.Fatalf("Compile #1 failed: %v\n%s", err, rawDoc)
	}
	mp2, err := ParseStatic("genprompt", rawDoc)
	if err != nil {
		t.Fatalf("ParseStatic #2 failed: %v", err)
	}
	comp2, err := mp2.Compile(mp2.ParsedNodes())
	if err != nil {
		t.Fatalf("Compile #2 failed: %v", err)
	}
	if comp1.Program != comp2.Program {
		t.Fatalf("Compile not deterministic:\n#1:\n%s\n#2:\n%s", comp1.Program, comp2.Program)
	}

	// 2. ParseCall + Bind round-trip on quoted/unquoted argument.
	draft := fmt.Sprintf("//genprompt target=%q mode=safe", argVal)
	call, ok := ParseCall(draft)
	if !ok || call.Name != "genprompt" {
		t.Fatalf("ParseCall(%q) failed: ok=%v call=%+v", draft, ok, call)
	}
	bound, err := mp1.Bind(call.Args)
	if err != nil {
		t.Fatalf("Bind(%q) failed: %v", call.Args, err)
	}
	if bound["target"] != argVal || bound["mode"] != "safe" {
		t.Fatalf("Bind mismatch: got=%v want target=%q mode=safe", bound, argVal)
	}

	// 3. Adversarial arbitrary template body must NEVER panic in ParseBody / Tags / Placeholders / Scripts.
	advParts := []string{"{#if x}", "{:else}", "{/if}", "{#each a as b}", "{/each}", "{@raw}", "{/raw}", "{{x}}", "```js\n", "\n```\n", "{", "}", "\\{"}
	nAdv := t.Draw("adv_n", gen.IntRange(1, 8))
	var adv strings.Builder
	for range nAdv {
		if t.Draw("adv_tok", gen.Bool()) {
			adv.WriteString(t.Draw("adv_p", gen.OneOf(advParts...)))
		} else {
			adv.WriteString(t.Draw("adv_s", gen.StringUTF8(0, 12)))
		}
	}
	advBody := adv.String()
	_, _ = ParseBody(advBody)
	_ = Tags(advBody)
	_ = Placeholders(advBody)
	_ = Scripts(advBody)

	active := 0
	for _, b := range []bool{useIf, useEach, useMatch, useRaw, useScript} {
		if b {
			active++
		}
	}
	t.Cover("metaprompt:multi_blocks", 15, active >= 4)
}

func TestMetaPromptParseCompileHomun(t *testing.T) {
	homun.Check(t, checkMetaPromptParseCompile,
		homun.WithChecks(150),
		homun.WithPropID("metaprompt_parse_compile"),
	)
}

func FuzzMetaPromptParseCompile(f *testing.F) {
	homun.Fuzz(f, checkMetaPromptParseCompile, homun.WithPropID("metaprompt_parse_compile"))
}
