package spec

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestLexJSRegexVsDivisionAndComments(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		wantLit   []string // expected JSTokLiteral texts
		wantIdent []string // expected JSTokIdent texts
	}{
		{
			name:    "regex-with-escaped-slash-and-url",
			src:     `const a = /\//; const b = /^https?:\/\//i;`,
			wantLit: []string{`/\//`, `/^https?:\/\//i`},
		},
		{
			name:    "regex-with-quotes-comma-return",
			src:     `const a = /["']/g, b = /a,b/, c = /return/;`,
			wantLit: []string{`/["']/g`, `/a,b/`, `/return/`},
		},
		{
			name:    "regex-character-class-slash-and-escaped-bracket",
			src:     `const a = /[/]/, b = /[\]/]/g, c = /[\\]/;`,
			wantLit: []string{`/[/]/`, `/[\]/]/g`, `/[\\]/`},
		},
		{
			name:      "regex-after-control-paren-vs-division-after-expr-paren",
			src:       `if (x) /re/.test(y); const z = (a + b) / c / d;`,
			wantLit:   []string{`/re/`},
			wantIdent: []string{"if", "x", "test", "y", "const", "z", "a", "b", "c", "d"},
		},
		{
			name:      "regex-after-for-await-paren",
			src:       `for await (const x of xs) /foo/i.test(x);`,
			wantLit:   []string{`/foo/i`},
			wantIdent: []string{"for", "await", "const", "x", "of", "xs", "test", "x"},
		},
		{
			name:      "regex-after-stmt-block-vs-division-after-obj-literal",
			src:       `if (ok) { a(); } /re/.test(b); const n = { a: 1 } / 2;`,
			wantLit:   []string{`/re/`, `1`, `2`},
			wantIdent: []string{"if", "ok", "a", "test", "b", "const", "n", "a"},
		},
		{
			name:      "division-after-property-named-return",
			src:       `const x = obj.return / 2;`,
			wantLit:   []string{`2`},
			wantIdent: []string{"const", "x", "obj", "return"},
		},
		{
			name:    "regex-starting-with-equals",
			src:     `const r = /=foo/g;`,
			wantLit: []string{`/=foo/g`},
		},
		{
			name:      "comments-ignored-and-multiline-comment-sets-newline",
			src:       "const a = 1 // return /fake/\n/* return \n */ const b = 2;",
			wantLit:   []string{"1", "2"},
			wantIdent: []string{"const", "a", "const", "b"},
		},
		{
			name:    "string-line-continuation-and-nested-templates",
			src:     "const s = \"hello \\\nworld\"; const t = `a ${`b ${1 + 2} c`} d`;",
			wantLit: []string{"\"hello \\\nworld\"", "`a ", "`b ", "1", "2", " c`", " d`"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toks, err := LexJSWithErrors(tc.src)
			if err != nil {
				t.Fatalf("LexJSWithErrors(%q): unexpected err: %v", tc.src, err)
			}
			var lits, idents []string
			for _, tk := range toks {
				switch tk.Kind {
				case JSTokLiteral:
					lits = append(lits, tk.Text)
				case JSTokIdent:
					idents = append(idents, tk.Text)
				}
			}
			if tc.wantLit != nil && !slices.Equal(lits, tc.wantLit) {
				t.Errorf("literals = %q, want %q", lits, tc.wantLit)
			}
			if tc.wantIdent != nil && !slices.Equal(idents, tc.wantIdent) {
				t.Errorf("idents = %q, want %q", idents, tc.wantIdent)
			}
		})
	}
}

func TestValidateJSDelimiters(t *testing.T) {
	valid := []string{
		`const x = 1;`,
		"const s = \"a\\\nb\";",
		"const t = `hi ${ { a: [1, (2)] } } end`;",
		`const re = /["'({[]/g;`,
		`/* block comment with ( [ { " ' */ const ok = true;`,
	}
	for _, src := range valid {
		if err := ValidateJSDelimiters(src); err != nil {
			t.Errorf("ValidateJSDelimiters(%q) = %v, want nil", src, err)
		}
	}

	invalid := []struct {
		name string
		src  string
		want string
	}{
		{"escape-wrapper", `}); (async () => {`, "unexpected"},
		{"unclosed-double-quote", `const s = "hello`, "unclosed string"},
		{"unclosed-single-quote-newline", "const s = 'hello\nworld';", "unclosed string"},
		{"unclosed-template", "const t = `hello ${1}", "unclosed template"},
		{"unclosed-template-expr", "const t = `hello ${1 + 2", "unclosed template"},
		{"unclosed-block-comment", `/* oops`, "unclosed block comment"},
		{"unclosed-paren", `foo(1, 2`, "unclosed '('"},
		{"unclosed-bracket", `const a = [1, 2`, "unclosed '['"},
		{"unclosed-brace", `if (x) { a();`, "unclosed '{'"},
		{"mismatched-delim", `const a = (1 + 2];`, "mismatched"},
		{"extra-close-paren", `const a = 1);`, "unexpected"},
		{"extra-close-bracket", `const a = 1];`, "unexpected"},
		{"extra-close-brace", `const a = 1};`, "unexpected"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateJSDelimiters(tc.src)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateJSDelimiters(%q) = %v, want substring %q", tc.src, err, tc.want)
			}
		})
	}
}

func TestClassifyBracesAndNeedsTopLevelReturn(t *testing.T) {
	// TypeScript annotations, object/class methods, getters/setters: NOT top-level return.
	noTopReturn := []struct {
		name string
		src  string
	}{
		{"ts-fn-simple-ret", `function f(x: number): string { return String(x); }`},
		{"ts-async-generic-ret", `async function f<T extends Foo>(x: T): Promise<Record<string, number>> { return { a: 1 }; }`},
		{"ts-async-arrow-ret", `const f = async (x: Foo): Promise<string> => { return x; };`},
		{"ts-arrow-object-param-and-ret", `const f = (x: { a: number }): { b: string } => { return { b: "ok" }; };`},
		{"ts-fn-object-ret", `function f(): { a: number } { return { a: 1 }; }`},
		{"ts-fn-func-type-ret", `function f(): (x: number) => { a: number } { return () => ({ a: 1 }); }`},
		{"ts-fn-union-obj-ret", `function f(): { a: number } | { b: string } { return { a: 1 }; }`},
		{"ts-fn-array-obj-ret", `function f(): { a: number }[] { return [{ a: 1 }]; }`},
		{"ts-fn-type-pred", `function isA(x: unknown): x is { a: number } { return true; }`},
		{"obj-return-method", `const o = { return() {} };`},
		{"obj-return-method-body", `const o = { return() { return 1; } };`},
		{"obj-getters-setters-ts", `const o = { get x(): number { return 1; }, set x(v: number) { return; } };`},
		{"obj-computed-method-ts", `const o = { [sym](x: number): { ok: boolean } { return { ok: true }; } };`},
		{"class-methods-ts", `class C { foo(x: string): void { return; } async *gen(): AsyncGenerator<number> { return 1; } }`},
		{"class-generic-extends-ts", `class C<T extends Foo> extends Base<T> { get x(): { a: number } { return { a: 1 }; } }`},
		{"class-return-field", `class C { return = 1; }`},
		{"class-static-return-field", `class C { static return = 2; }`},
		{"regex-containing-return", `const re = /return/; const re2 = /["']/g; const re3 = /a,b/;`},
	}
	for _, tc := range noTopReturn {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if NeedsTopLevelReturn(tc.src) {
				t.Fatalf("NeedsTopLevelReturn(%q) = true, want false", tc.src)
			}
		})
	}

	// Verify class fields named `return` also pass full ParseStatic in a `js run` block.
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"class-return-field", `class C { return = 1; }`},
		{"class-static-return-field", `class C { static return = 2; }`},
	} {
		t.Run("parse-static/"+tc.name, func(t *testing.T) {
			if NeedsTopLevelReturn(tc.src) {
				t.Fatalf("NeedsTopLevelReturn(%q) = true, want false", tc.src)
			}
			prompt := "```js run\n" + tc.src + "\n```\n"
			if _, err := ParseStatic(tc.name, []byte(prompt)); err != nil {
				t.Fatalf("ParseStatic(%q) failed unexpectedly: %v", tc.src, err)
			}
		})
	}

	// Standalone blocks after calls/expressions and top-level control flow: MUST detect top-level return!
	hasTopReturn := []struct {
		name string
		src  string
	}{
		{"standalone-after-call", "Math.abs(1)\n{ return 'early'; }"},
		{"standalone-after-ident-call", "foo()\n{ return 1; }"},
		{"standalone-after-semi", "Math.abs(1); { return 'early'; }"},
		{"standalone-at-start", "{ return 'early'; }"},
		{"labeled-block", "lbl: { return 1; }"},
		{"return-paren", "return (1);"},
		{"after-regex-in-if", "if (x) /re/.test(y); { return 1; }"},
		{"class-static-block-return", "class C { static { return; } }"},
	}
	for _, tc := range hasTopReturn {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			if !NeedsTopLevelReturn(tc.src) {
				t.Fatalf("NeedsTopLevelReturn(%q) = false, want true", tc.src)
			}
		})
	}

	// Directly verify ClassifyBraces on tricky TS + standalone cases.
	toks := LexJS("Math.abs(1)\n{ return 'early'; }")
	braces := ClassifyBraces(toks)
	braceIdx := -1
	for i, tk := range toks {
		if tk.Kind == JSTokPunct && tk.Text == "{" {
			braceIdx = i
			break
		}
	}
	if braceIdx < 0 || braces[braceIdx] != BraceBlock || IsFunctionBodyBrace(toks, braceIdx) {
		t.Fatalf("standalone block after call misclassified: idx=%d kind=%v", braceIdx, braces[braceIdx])
	}

	toks2 := LexJS(`function f(): { a: number } { return { a: 1 }; }`)
	braces2 := ClassifyBraces(toks2)
	var kinds []BraceKind
	for i, tk := range toks2 {
		if tk.Kind == JSTokPunct && tk.Text == "{" {
			kinds = append(kinds, braces2[i])
		}
	}
	wantKinds := []BraceKind{BraceObject, BraceFunction, BraceObject}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("function f(): { a: number } { return { a: 1 }; } brace kinds = %v, want %v", kinds, wantKinds)
	}
}

func TestExtractJSDecls(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []JSDecl
	}{
		{
			name: "named-func-and-class-expressions-do-not-leak",
			src: `const f = function bar2() {};
(function bar3() {});
x = function bar4() {};
const C = class Inner {};
const g = async function bar5() {};`,
			want: []JSDecl{
				{Name: "f", Kind: "const"},
				{Name: "C", Kind: "const"},
				{Name: "g", Kind: "const"},
			},
		},
		{
			name: "statement-position-functions-and-classes",
			src: `function foo() {}
async function foo2() {}
function* gen() {}
class Foo {}
Math.abs(1)
function afterASI() {}`,
			want: []JSDecl{
				{Name: "foo", Kind: "function"},
				{Name: "foo2", Kind: "function"},
				{Name: "gen", Kind: "function"},
				{Name: "Foo", Kind: "class"},
				{Name: "afterASI", Kind: "function"},
			},
		},
		{
			name: "var-hoists-from-blocks-not-functions",
			src: `if (true) { var hoisted = 1; const scoped = 2; }
for (var loopVar = 0; loopVar < 1; loopVar++) {}
function fn() { var inner = 3; }
const arrow = () => { var inner2 = 4; };
class C { m() { var inner3 = 5; } static { var inner4 = 6; } }`,
			want: []JSDecl{
				{Name: "hoisted", Kind: "var"},
				{Name: "loopVar", Kind: "var"},
				{Name: "fn", Kind: "function"},
				{Name: "arrow", Kind: "const"},
				{Name: "C", Kind: "class"},
			},
		},
		{
			name: "destructuring-and-ts-annotations",
			src:  `const { a, [computed]: local = fn(z), nested: [first, ...rest] }: MyType = obj, second: number = 2;`,
			want: []JSDecl{
				{Name: "a", Kind: "const"},
				{Name: "local", Kind: "const"},
				{Name: "first", Kind: "const"},
				{Name: "rest", Kind: "const"},
				{Name: "second", Kind: "const"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractJSDecls(LexJS(tc.src))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ExtractJSDecls = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestFreeJSIdentifiers(t *testing.T) {
	cases := []struct {
		expr string
		want []string
	}{
		{`missing + 1`, []string{"missing"}},
		{`files.map(f => f.trim())`, []string{"files"}},
		{`files.map((f, idx) => ` + "`${idx}:${f}`" + `)`, []string{"files"}},
		{`files.map((f = fallback) => f)`, []string{"files", "fallback"}},
		{`{ a: 1, b: known, c: missing }`, []string{"known", "missing"}},
		{`{ shorthand, a: 1 }`, []string{"shorthand"}},
		{`{ [compKey]: val }`, []string{"compKey", "val"}},
		{`{ m(x) { return x + outer; } }`, []string{"outer"}},
		{`cond ? a : b`, []string{"cond", "a", "b"}},
		{`(() => { const x = 1; return x + y; })()`, []string{"y"}},
		{`Math.max(1, depth)`, []string{"Math", "depth"}},
	}
	for _, tc := range cases {
		got := FreeJSIdentifiers(LexJS(tc.expr))
		if !slices.Equal(got, tc.want) {
			t.Errorf("FreeJSIdentifiers(%q) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}

func FuzzLexJS(f *testing.F) {
	seeds := []string{
		`if (x) /re/.test(y); const z = (a + b) / c;`,
		`async function f<T extends Foo>(x: T): Promise<Record<string, number>> { return { a: 1 }; }`,
		`const f = (x: { a: number }): { b: string } => { return { b: "ok" }; };`,
		"Math.abs(1)\n{ return 'early'; }",
		`{ return() {}, get x(): number { return 1; }, set x(v: number) { return; } }`,
		`}); (async () => {`,
		"const t = `a ${`b ${/[/]/g}`} c`;",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		toks, _ := LexJSWithErrors(src)
		_ = ClassifyBraces(toks)
		_ = ExtractJSDecls(toks)
		_ = FreeJSIdentifiers(toks)
		_ = ExtractBindingIdents(toks)
		_ = NeedsTopLevelReturn(src)
		_ = NeedsFunction(src)
	})
}
