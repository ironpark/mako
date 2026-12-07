package spec

import (
	"slices"
	"strings"
	"testing"
)

func TestSharedAsyncScopeCompilation(t *testing.T) {
	src := `---
args:
  - name: files
    type: files
  - name: my-flag
    type: boolean
    default: true
---
` + "```js run\n" +
		`const status = await mako.git.status();
let count = files.length;
const { a, b: renamed = helper(), nested: [first, ...rest] } = status;
const multi1 = 1,
      multi2 = ` + "`line1\nline2`" + `,
      multi3 = 3;
function helper() {
  const files = "inner-shadow-ok";
  return files;
}
class Formatter {
  format(x) {
    const count = 0;
    return String(x) + count;
  }
}
for (const item of files) {
  const tmp = item;
}
if (count > 0) {
  const scoped = 1;
}
` + "```\n" +
		`Status: {{status}} / {{count}} / {{a}} / {{renamed}} / {{first}} / {{rest}} / {{multi1}} / {{multi2}} / {{multi3}}
Files: {{files}}
Helper: {{helper()}}
Fmt: {{new Formatter().format(1)}}
` + "```js\n" +
		`multi1 + multi3` + "\n```\n" +
		"```js\n" +
		`return await Promise.resolve(renamed);` + "\n```\n"

	m, err := ParseMetadata("shared", []byte(src))
	if err != nil {
		t.Fatalf("ParseMetadata: %v", err)
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		t.Fatalf("ParseBody: %v", err)
	}
	comp, err := m.Compile(nodes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Verify shared scope wrapper and no (0, eval).
	if strings.Contains(comp.Program, "(0, eval)") {
		t.Fatalf("v2 compiled program must not use (0, eval):\n%s", comp.Program)
	}
	for _, want := range []string{
		"const __join = v =>",
		"let __where = \"\";",
		"try {",
		"let files = args[\"files\"];",
		"__join(files)",
		"__where = \"block 1\";",
		"const status = await mako.git.status();",
		"__val((() => eval(",
		"__val(await (async () => {",
		"catch (__e)",
	} {
		if !strings.Contains(comp.Program, want) {
			t.Errorf("compiled program missing %q", want)
		}
	}

	// Verify JSCheck for block 1 passes prior known names (args + builtins, not hyphenated arg).
	var block1Check *JSCheck
	for i := range comp.Checks {
		if comp.Checks[i].What == "block 1" {
			block1Check = &comp.Checks[i]
			break
		}
	}
	if block1Check == nil {
		t.Fatal("missing JSCheck for block 1")
	}
	if block1Check.Await {
		t.Fatal("block 1 JSCheck should have Await=false (already wrapped in async arrow)")
	}
	if !strings.HasPrefix(block1Check.Code, "(async (") || !strings.Contains(block1Check.Code, "files") || strings.Contains(block1Check.Code, "my-flag") {
		t.Fatalf("unexpected block 1 JSCheck: %s", block1Check.Code)
	}

	// Verify Locals extracts ONLY true top-level declarations (not nested tmp/scoped/inner files).
	locals := Locals(m.Body)
	for _, want := range []string{"Formatter", "a", "count", "first", "helper", "multi1", "multi2", "multi3", "renamed", "rest", "status"} {
		if !slices.Contains(locals, want) {
			t.Errorf("Locals missing %q (got %v)", want, locals)
		}
	}
	for _, forbidden := range []string{"item", "tmp", "scoped", "b", "nested"} {
		if slices.Contains(locals, forbidden) {
			t.Errorf("Locals should not contain nested/property name %q (got %v)", forbidden, locals)
		}
	}
}

func TestJsRunRejectsTopLevelReturn(t *testing.T) {
	topReturns := []string{
		"return 1;",
		"if (true) { return; }",
		"if (ok) return 42;",
		"for (const x of [1]) { return x; }",
		"for await (const x of xs) { return x; }",
		"while (ok) { return; }",
		"try { return 1; } catch (e) {}",
		"try { f(); } catch (e) { return e; }",
		"switch (x) { case 1: return 2; }",
	}
	for _, code := range topReturns {
		if !NeedsTopLevelReturn(code) {
			t.Errorf("NeedsTopLevelReturn(%q) = false, want true", code)
		}
		src := "```js run\n" + code + "\n```\n"
		_, err := ParseStatic("ret", []byte(src))
		want := "block 1: 'js run' shares the meta prompt scope and cannot return at top level; use if/else or a value 'js' block"
		if err == nil || err.Error() != want {
			t.Errorf("code %q: got err %v, want %q", code, err, want)
		}
	}

	allowed := []string{
		"function f() { return 1; }",
		"const g = () => { return 2; };",
		"const h = async (x) => { return await x; };",
		"const o = { m() { return 3; }, return: 4 };",
		"class C { m(x) { return x; } }",
		"// return 1\n/* return 2 */\nconst s = 'return';\nconst t = `return`;",
		"const v = obj.return;",
	}
	for _, code := range allowed {
		if NeedsTopLevelReturn(code) {
			t.Errorf("NeedsTopLevelReturn(%q) = true, want false", code)
		}
		src := "```js run\n" + code + "\n```\n"
		if _, err := ParseStatic("ok", []byte(src)); err != nil {
			t.Errorf("code %q rejected unexpectedly: %v", code, err)
		}
	}
}

func TestScopeCollisionsAndNestedShadowing(t *testing.T) {
	collisions := []struct {
		name string
		src  string
		want string
	}{
		{
			"const-vs-arg",
			"---\nargs:\n  - name: file\n---\n```js run\nconst file = 'x';\n```\n",
			`cannot redeclare "file"`,
		},
		{
			"let-vs-builtin",
			"```js run\nlet agent = 'x';\n```\n",
			`cannot redeclare "agent"`,
		},
		{
			"const-vs-earlier-const",
			"```js run\nconst x = 1;\n```\n```js run\nconst x = 2;\n```\n",
			`cannot redeclare "x"`,
		},
		{
			"let-vs-const-same-scope",
			"```js run\nconst x = 1;\n```\n```js run\nlet x = 2;\n```\n",
			`cannot redeclare "x"`,
		},
		{
			"class-vs-earlier-let",
			"```js run\nlet C = 1;\n```\n```js run\nclass C {}\n```\n",
			`cannot redeclare "C"`,
		},
		{
			"var-vs-const",
			"```js run\nconst x = 1;\n```\n```js run\nvar x = 2;\n```\n",
			`cannot redeclare "x"`,
		},
		{
			"nested-var-vs-outer-const",
			"```js run\nconst x = 1;\n```\n{#if true}\n```js run\nvar x = 2;\n```\n{/if}\n",
			`cannot redeclare "x" with var`,
		},
		{
			"const-vs-at-const",
			"{@const x = 1}\n```js run\nconst x = 2;\n```\n",
			`cannot redeclare "x"`,
		},
		{
			"at-const-vs-js-run",
			"```js run\nconst x = 1;\n```\n{@const x = 2}\n",
			`cannot redeclare "x"`,
		},
		{
			"function-vs-arg",
			"---\nargs:\n  - name: file\n---\n```js run\nfunction file() {}\n```\n",
			`cannot redeclare "file"`,
		},
	}
	for _, tc := range collisions {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseStatic(tc.name, []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err %v, want substring %q", err, tc.want)
			}
		})
	}

	// Legal shadowing inside {#if} must succeed AND wrap JSCheck in { ... }.
	nestedSrc := "---\nargs:\n  - name: file\n---\n```js run\nconst x = 1;\n```\n{#if true}\n```js run\nconst file = 'shadow';\nconst x = 2;\n```\n{{file}} {{x}}\n{/if}\n{{file}} {{x}}\n"
	m, err := ParseMetadata("shadow", []byte(nestedSrc))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := m.Compile(nodes)
	if err != nil {
		t.Fatalf("nested shadowing should be allowed: %v", err)
	}
	var block2 *JSCheck
	for i := range comp.Checks {
		if comp.Checks[i].What == "block 2" {
			block2 = &comp.Checks[i]
			break
		}
	}
	if block2 == nil {
		t.Fatal("missing JSCheck for block 2")
	}
	if !strings.Contains(block2.Code, "\"use strict\";\n{\n") {
		t.Fatalf("nested js run JSCheck should wrap body in strict inner block, got:\n%s", block2.Code)
	}

	// Nested js run variable must NOT leak outside {#if}.
	leakSrc := "{#if true}\n```js run\nconst inner = 1;\n```\n{/if}\n{{inner}}\n"
	if _, err := ParseStatic("leak", []byte(leakSrc)); err == nil || !strings.Contains(err.Error(), "inner") {
		t.Fatalf("expected inner variable not to leak outside {#if}, got %v", err)
	}
}

func TestUseTagParsingCompilationAndCompletion(t *testing.T) {
	// Completion for {@ tags includes const, render, use.
	if !slices.Equal(AtTags, []string{"const", "render", "use"}) {
		t.Fatalf("AtTags = %v, want [const render use]", AtTags)
	}
	if c, ok := Complete("Hello {@u"); !ok || c.Kind != CompleteTag || c.Typed != "@u" {
		t.Fatalf("Complete('{@u') = %+v, %v", c, ok)
	}
	if c, ok := Complete("{@"); !ok || c.Kind != CompleteTag || c.Typed != "@" {
		t.Fatalf("Complete('{@') = %+v, %v", c, ok)
	}

	src := `---
args:
  - name: target
    type: file
  - name: my-files
    type: files
---
` + "```js run\nconst dyn = 'hi';\n```\n" +
		`{@use checklist}
{@use review-go file=target files=my-files label="strict mode" depth=(1 + 2) items=[1, 2] opts={a: 1, b: "x"} msg=` + "`hi ${dyn}`" + ` flag=true empty=null ctx=args}
`
	m, err := ParseMetadata("compose", []byte(src))
	if err != nil {
		t.Fatalf("ParseMetadata: %v", err)
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		t.Fatalf("ParseBody: %v", err)
	}
	var useNodes []*Node
	WalkNodes(nodes, func(n *Node) {
		if n.Kind == TagUse {
			useNodes = append(useNodes, n)
		}
	})
	if len(useNodes) != 2 {
		t.Fatalf("found %d TagUse nodes, want 2", len(useNodes))
	}
	if useNodes[0].Expr != "checklist" || len(useNodes[0].UseArgs) != 0 {
		t.Fatalf("useNodes[0] = %+v", useNodes[0])
	}
	if useNodes[1].Expr != "review-go" || len(useNodes[1].UseArgs) != 10 {
		t.Fatalf("useNodes[1] = %+v", useNodes[1])
	}

	comp, err := m.Compile(nodes)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	for _, want := range []string{
		`__where = "{@use checklist}";`,
		`await mako.use("checklist", {})`,
		`__where = "{@use review-go}";`,
		`await mako.use("review-go", {`,
		`"file": (target)`,
		`"files": args["my-files"]`,
		`"label": ("strict mode")`,
		`"depth": ((1 + 2))`,
		`"flag": (true)`,
		`"empty": (null)`,
	} {
		if !strings.Contains(comp.Program, want) {
			t.Errorf("compiled program missing %q\nprogram:\n%s", want, comp.Program)
		}
	}

	// Error cases for {@use}.
	badUses := []struct {
		name string
		body string
		want string
	}{
		{"missing-name", "{@use}\n", "needs a meta prompt name"},
		{"bad-name", "{@use ../evil}\n", "invalid meta prompt name"},
		{"bad-key", "{@use sub 123=1}\n", "invalid argument name"},
		{"no-equals", "{@use sub foo}\n", "expected key=expr"},
		{"dup-key", "{@use sub a=1 a=2}\n", "duplicate argument"},
		{"missing-val", "{@use sub a=}\n", "missing value"},
		{"missing-val-space", "{@use sub a= b=2}\n", "missing value"},
		{"unclosed-paren", "{@use sub a=(1 + 2}\n", "unclosed"},
		{"unclosed-bracket", "{@use sub a=[1, 2}\n", "unclosed"},
		{"unknown-ident", "{@use sub file=unknownVar}\n", "unknownVar"},
	}
	for _, tc := range badUses {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseStatic(tc.name, []byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("body %q: got err %v, want substring %q", tc.body, err, tc.want)
			}
		})
	}

	// Direct parseUseArgs checks for unclosed quotes and embedded '}' inside quotes.
	if _, _, err := parseUseArgs(`sub a="unclosed`); err == nil || !strings.Contains(err.Error(), "unclosed") {
		t.Fatalf("parseUseArgs unclosed quote: got %v", err)
	}
	if _, err := ParseStatic("brace-in-quote", []byte(`{@use sub msg="a}b"}`+"\n")); err != nil {
		t.Fatalf("quoted brace in {@use} failed: %v", err)
	}
}

func TestMultiValueHyphenatedHoleUsesJoin(t *testing.T) {
	src := "---\nargs:\n  - name: my-files\n    type: files\n---\n{#if true}{{my-files}}{/if}\n"
	m, err := ParseMetadata("mf", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := m.Compile(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(comp.Program, `__join(args["my-files"])`) {
		t.Fatalf("expected __join(args[\"my-files\"]) in program:\n%s", comp.Program)
	}
}

func TestBuiltinsValidAndReferenceComplete(t *testing.T) {
	names := BuiltinNames()
	if want := []string{MetaName, MigrateName, PluginName}; !slices.Equal(names, want) {
		t.Fatalf("BuiltinNames() = %v, want %v", names, want)
	}
	built := BuiltinMetaPrompts()
	if len(built) != 3 {
		t.Fatalf("BuiltinMetaPrompts() returned %d items, want 3", len(built))
	}
	for _, b := range built {
		if !b.Builtin || b.Scope != ScopeBuiltin || b.Path != "" {
			t.Errorf("builtin %q metadata unexpected: %+v", b.Name, b)
		}
		if BuiltinMetaPrompt(b.Name) != b {
			t.Errorf("BuiltinMetaPrompt(%q) pointer mismatch", b.Name)
		}
		raw := BuiltinSource(b.Name)
		if len(raw) == 0 {
			t.Errorf("BuiltinSource(%q) is empty", b.Name)
			continue
		}
		if _, err := ParseStatic(b.Name, raw); err != nil {
			t.Errorf("ParseStatic(%q) failed: %v", b.Name, err)
		}
	}

	// Verify //meta args.
	meta := BuiltinMetaPrompt(MetaName)
	if len(meta.Args) != 1 || meta.Args[0].Name != "text" || meta.Args[0].Type != Text || !meta.Args[0].Required || !meta.Args[0].Rest {
		t.Fatalf("//meta args unexpected: %+v", meta.Args)
	}

	// Verify //migrate args (target has rest: false so both positional and named binding work).
	mig := BuiltinMetaPrompt(MigrateName)
	if len(mig.Args) != 2 || mig.Args[0].Name != "kind" || mig.Args[0].Type != Select || !slices.Equal(mig.Args[0].Options, []string{"auto", "meta-prompt", "plugin"}) {
		t.Fatalf("//migrate kind arg unexpected: %+v", mig.Args)
	}
	if mig.Args[0].Default == nil || *mig.Args[0].Default != "auto" {
		t.Fatalf("//migrate kind default unexpected: %+v", mig.Args[0].Default)
	}
	if mig.Args[1].Name != "target" || mig.Args[1].Type != String || mig.Args[1].Rest || mig.Args[1].Required {
		t.Fatalf("//migrate target arg unexpected: %+v", mig.Args[1])
	}
	for _, call := range []string{"meta-prompt review", "kind=meta-prompt target=review"} {
		bound, err := mig.BindArgs(call)
		if err != nil {
			t.Fatalf("//migrate BindArgs(%q): %v", call, err)
		}
		if bound["kind"] != "meta-prompt" || bound["target"] != "review" {
			t.Fatalf("//migrate BindArgs(%q) = %#v", call, bound)
		}
	}
	migSrc := string(BuiltinSource(MigrateName))
	for _, guard := range []string{
		`{#if kind === "auto" || kind === "meta-prompt"}`,
		`{#if kind === "auto" || kind === "plugin"}`,
	} {
		if !strings.Contains(migSrc, guard) {
			t.Errorf("//migrate source missing section guard %q", guard)
		}
	}

	// Verify //plugin has no legacy choice/save_template references.
	plugSrc := string(BuiltinSource(PluginName))
	if strings.Contains(plugSrc, "save_template") || strings.Contains(plugSrc, "type: choice") {
		t.Fatal("//plugin contains legacy template references")
	}

	// Verify Reference() is non-empty and documents v2 features.
	ref := Reference()
	if ref == "" {
		t.Fatal("Reference() returned empty string")
	}
	for _, want := range []string{
		"mako.git.status()",
		"mako.fs.read",
		"mako.session.info()",
		"mako.use(",
		"mako.status(",
		"mako.tool(",
		"{@use",
		"mode: prompt",
		"type: files",
	} {
		if !strings.Contains(ref, want) {
			t.Errorf("Reference() missing %q", want)
		}
	}
}

func TestHostAndCompilerInternalHygiene(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"js-run-mako", "```js run\nconst mako = 1;\n```\n", `block 1: cannot redeclare host binding "mako"`},
		{"js-run-args", "```js run\nlet args = {};\n```\n", `block 1: cannot redeclare host binding "args"`},
		{"js-run-vars", "```js run\nvar vars = {};\n```\n", `block 1: cannot redeclare host binding "vars"`},
		{"js-run-__o", "```js run\nconst __o = '';\n```\n", `block 1: cannot declare reserved internal name "__o"`},
		{"js-run-__where", "```js run\nlet __where = '';\n```\n", `block 1: cannot declare reserved internal name "__where"`},
		{"js-run-__tagErr", "```js run\nfunction __tagErr() {}\n```\n", `block 1: cannot declare reserved internal name "__tagErr"`},
		{"js-run-__prevWhere", "```js run\nconst { __prevWhere } = {};\n```\n", `block 1: cannot declare reserved internal name "__prevWhere"`},
		{"at-const-mako", "{@const mako = 1}\n", `cannot redeclare host binding "mako"`},
		{"at-const-__raw", "{@const __raw = 1}\n", `cannot declare reserved internal name "__raw"`},
		{"each-item-args", "{#each [1] as args}{{args}}{/each}\n", `cannot redeclare host binding "args"`},
		{"each-index-__i", "{#each [1] as it, __i}{{it}}{/each}\n", `cannot declare reserved internal name "__i"`},
		{"snippet-name-mako", "{#snippet mako()}hi{/snippet}\n", `cannot redeclare host binding "mako"`},
		{"snippet-param-vars", "{#snippet show(vars)}{{vars}}{/snippet}\n", `cannot redeclare host binding "vars"`},
		{"snippet-param-__tagged", "{#snippet show(__tagged)}hi{/snippet}\n", `cannot declare reserved internal name "__tagged"`},
		{"front-matter-args", "---\nargs: [{name: args}]\n---\nhi\n", `reserved`},
		{"front-matter-vars", "---\nargs: [{name: vars}]\n---\nhi\n", `reserved`},
		{"front-matter-__o", "---\nargs: [{name: __o}]\n---\nhi\n", `reserved`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseStatic(tc.name, []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestVarHoistingAndStrictFunctionScope(t *testing.T) {
	// var inside {#if} hoists to function boundary and is visible in {{x}} after {/if}.
	okCases := []struct {
		name string
		src  string
	}{
		{
			"var-hoisted-out-of-if",
			"{#if true}\n```js run\nvar x = 3;\n```\n{/if}\n{{x}}\n",
		},
		{
			"var-hoisted-from-nested-js-block",
			"```js run\nif (true) { var x = 3; }\nfor (var y = 0; y < 1; y++) {}\n```\n{{x}} {{y}}\n",
		},
		{
			"var-redeclared-with-var",
			"```js run\nvar x = 1;\n```\n```js run\nvar x = 2;\n```\n{{x}}\n",
		},
		{
			"var-hoisted-then-shadowed-in-sibling-if",
			"{#if true}\n```js run\nvar q = 1;\n```\n{/if}\n{#if true}\n```js run\nlet q = 2;\n```\n{{q}}\n{/if}\n{{q}}\n",
		},
		{
			"var-inside-nested-function-does-not-collide-with-outer-const",
			"```js run\nconst x = 1;\nfunction helper() { var x = 2; return x; }\nconst arrow = () => { var x = 3; return x; };\n```\n{{x}}\n",
		},
		{
			"snippet-param-and-var-isolated-from-outer",
			"---\nargs: [{name: x}]\n---\n```js run\nconst y = 1;\n```\n{#snippet s(x)}\n```js run\nvar y = 2;\n```\n{{x}} {{y}}\n{/snippet}\n{{x}} {{y}}\n",
		},
		{
			"named-func-and-class-exprs-do-not-collide-with-outer",
			"```js run\nconst bar2 = 1;\nconst Inner = 2;\nconst f = function bar2() { return 3; };\nconst C = class Inner {};\n```\n{{bar2}} {{Inner}} {{f}} {{C}}\n",
		},
	}
	for _, tc := range okCases {
		t.Run("ok/"+tc.name, func(t *testing.T) {
			if _, err := ParseStatic(tc.name, []byte(tc.src)); err != nil {
				t.Fatalf("ParseStatic failed unexpectedly: %v", err)
			}
		})
	}

	// Conflicts must be rejected statically with block N: diagnostics.
	badCases := []struct {
		name string
		src  string
		want string
	}{
		{
			"var-in-if-then-let-after-if",
			"{#if true}\n```js run\nvar q = 1;\n```\n{/if}\n```js run\nlet q = 2;\n```\n",
			`block 2: cannot redeclare "q"`,
		},
		{
			"var-in-nested-if-then-const-in-parent-if",
			"{#if true}\n{#if true}\n```js run\nvar q = 1;\n```\n{/if}\n```js run\nconst q = 2;\n```\n{/if}\n",
			`block 2: cannot redeclare "q"`,
		},
		{
			"var-then-function-same-block",
			"```js run\nvar h = 1;\nfunction h() {}\n```\n",
			`block 1: cannot redeclare "h"`,
		},
		{
			"function-then-var-same-block",
			"```js run\nfunction h() {}\nvar h = 1;\n```\n",
			`block 1: cannot redeclare "h" with var`,
		},
		{
			"var-in-if-then-function-after-if",
			"{#if true}\n```js run\nvar h = 1;\n```\n{/if}\n```js run\nfunction h() {}\n```\n",
			`block 2: cannot redeclare "h"`,
		},
		{
			"duplicate-function-in-block",
			"{#if true}\n```js run\nfunction f() {}\nfunction f() {}\n```\n{/if}\n",
			`block 1: cannot redeclare "f"`,
		},
		{
			"var-inside-snippet-does-not-leak-out",
			"{#snippet s()}\n```js run\nvar localOnly = 1;\n```\n{/snippet}\n{{localOnly}}\n",
			`localOnly`,
		},
		{
			"var-inside-nested-fn-does-not-leak-out",
			"```js run\nfunction helper() { var hidden = 1; }\n```\n{{hidden}}\n",
			`hidden`,
		},
	}
	for _, tc := range badCases {
		t.Run("bad/"+tc.name, func(t *testing.T) {
			if _, err := ParseStatic(tc.name, []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestUnescapableBlockDelimitersAndUseCompoundValidation(t *testing.T) {
	// Unbalanced delimiters in js / js run blocks must fail immediately with block N:.
	delimCases := []struct {
		name string
		src  string
		want string
	}{
		{"escape-js-run", "```js run\n}); (async () => {\n```\n", "block 1: unexpected"},
		{"escape-js-val", "```js\n}); (async () => {\n```\n", "block 1: unexpected"},
		{"unclosed-string-block-2", "```js run\nconst ok = 1;\n```\n```js run\nconst bad = \"unclosed\n```\n", "block 2: unclosed string"},
		{"unclosed-template", "```js run\nconst bad = `hi ${1\n```\n", "block 1: unclosed template"},
		{"unclosed-comment", "```js\n/* unclosed\n```\n", "block 1: unclosed block comment"},
		{"mismatched-bracket", "```js run\nconst x = (1 + 2];\n```\n", "block 1: mismatched"},
	}
	for _, tc := range delimCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseStatic(tc.name, []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err %v, want substring %q", err, tc.want)
			}
		})
	}

	// {@use} compound expression free-identifier checks.
	useBase := "---\nargs:\n  - name: files\n    type: files\n  - name: depth\n    type: integer\n    default: 2\n  - name: my-files\n    type: files\n---\n```js run\nconst known = 'ok';\n```\n"
	goodUse := []string{
		`{@use child files=files.map(f => f.trim())}`,
		`{@use child files=files.map((f, idx) => ` + "`${idx}:${f}`" + `)}`,
		`{@use child n=Math.max(1,depth) raw=JSON.stringify(files)}`,
		`{@use child opts={a: 1, b: known, c: agent}}`,
		`{@use child fs=my-files}`,
		`{@use child v=args["my-files"]}`,
	}
	for _, line := range goodUse {
		if _, err := ParseStatic("good-use", []byte(useBase+line+"\n")); err != nil {
			t.Errorf("line %q rejected unexpectedly: %v", line, err)
		}
	}

	badUse := []struct {
		line string
		want string
	}{
		{`{@use child x=(missing + 1)}`, `{@use child}: no argument, built-in variable or name defined before it is called missing`},
		{`{@use child a=known+unknown}`, `{@use child}: no argument, built-in variable or name defined before it is called unknown`},
		{`{@use child opts={a: missing}}`, `missing`},
		{`{@use child opts={missing}}`, `missing`},
		{`{@use child msg=` + "`hi ${nope}`" + `}`, `nope`},
		{`{@use child files=files.map((f = badDefault) => f)}`, `badDefault`},
	}
	for _, tc := range badUse {
		if _, err := ParseStatic("bad-use", []byte(useBase+tc.line+"\n")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("line %q: got err %v, want substring %q", tc.line, err, tc.want)
		}
	}
}

func TestCompiledWherePreservationForEachAndSnippet(t *testing.T) {
	src := `{#snippet greet(name)}{{name}}{/snippet}
{#each [null] as {item}}
{{item}}
{/each}
`
	m, err := ParseMetadata("where", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := m.Compile(nodes)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"const __tagged = new WeakSet();",
		"const __tagErr = (__e, w) =>",
		"const __prevWhere = __where;",
		"throw __tagErr(__e, __where);",
		"__where = __prevWhere;",
		"__where = \"{#each [null] as {item}}\";\nconst {item} = __a[__i];\n__where = \"\";",
	} {
		if !strings.Contains(comp.Program, want) {
			t.Errorf("compiled program missing %q\nprogram:\n%s", want, comp.Program)
		}
	}
}

func TestMatchRangesAndExhaustiveness(t *testing.T) {
	// Ported from v1 prompttmpl/match_test.go: ranges, exhaustiveness, and pattern checks.
	if !Matches("1..=2", "2") || Matches("1..2", "2") || !Matches("3..", "5") || Matches("3..", "2") || !Matches("..0", "-1") || Matches("..0", "0") {
		t.Fatal("Matches numeric range checks failed")
	}
	if !Matches("_", "anything") || !Matches(`"a b"`, "a b") || Matches(`"a b"`, "a") {
		t.Fatal("Matches wildcard/quoted checks failed")
	}

	front := "---\nargs:\n  - name: tone\n    options: [kind, blunt]\n    required: true\n  - name: n\n    type: integer\n---\n"
	good := []string{
		"{#match tone}{:kind}a{:blunt}b{/match}",
		"{#match n}{:1..=2}a{:3..}b{:else}c{/match}",
		"{#match args.n > 1}{:true}a{:false}b{/match}",
	}
	for _, body := range good {
		if _, err := ParseStatic("ok-match", []byte(front+body)); err != nil {
			t.Errorf("%q rejected unexpectedly: %v", body, err)
		}
	}

	bad := map[string]string{
		"{#match tone}{:kind}a{/match}":         `no arm matches "blunt"`,
		"{#match tone}{:kind}a{:nice}b{/match}": `"nice" is not one of kind, blunt`,
		"{#match tone}{:1..3}a{:_}b{/match}":    "a range matches only numbers",
		"{#match n}{:a}b{:_}c{/match}":          `"a" is not a valid integer`,
		"{#match n}{:1..3}b{/match}":            "add {:else} for the rest",
		"{#match who}{:_}a{/match}":             "no argument",
		"{#match tone}hello{:_}a{/match}":       "text before its first",
		"{#match tone}{:_}a":                    "has no {/match}",
		"{#match tone}{/match}":                 "has no arms",
		"a {/match}":                            "{/match} with no block open",
		"{#match tone}{:kind |}a{:_}b{/match}":  "is not a pattern",
		"{#match args.n > 1}{:true}a{/match}":   "add {:else}",
	}
	for body, want := range bad {
		if _, err := ParseStatic("bad-match", []byte(front+body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want substring %q", body, err, want)
		}
	}
}

func FuzzParseStaticAndBind(f *testing.F) {
	f.Add("---\nargs:\n  - name: files\n    type: files\n---\n```js run\nconst x = 1;\n```\n{{files}} {{x}}\n", `["a.go","b.go"]`)
	f.Add("{@use foo a=1 b=\"x y\" c=`hi ${agent}`}\n", "")
	f.Add("---\nargs:\n  - name: items\n    type: list\n    rest: true\n---\n{#each items as it}{{it}}{/each}\n", `a, "b, c" d`)
	f.Add("---\nargs:\n  - name: who\n    type: string\n  - name: br\n    type: branch\n---\n```ts run\nasync function f<T>(x: T): Promise<{ a: number }> { return { a: 1 }; }\n```\n{{who}} {{br}}\n", `[a b] --bad`)
	f.Add("```js run\nif (true) { var q = 1; }\nconst re = /[\"']/g;\nMath.abs(1)\n{ return 'early'; }\n```\n", "")
	f.Add("```js run\n}); (async () => {\n```\n", "")
	f.Fuzz(func(t *testing.T, src, callArgs string) {
		m, err := ParseStatic("fuzz", []byte(src))
		if err != nil {
			return
		}
		_, _ = m.BindArgs(callArgs)
		_, _ = m.Bind(callArgs)
		_ = m.NeedsTrust()
		_ = m.HasScripts()
		_ = Locals(m.Body)
	})
}
