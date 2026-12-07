package spec

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// prelude is what the compiled meta prompt program uses.
const prelude = `const __s = v => v === undefined || v === null ? "" : typeof v === "string" ? v : typeof v === "object" ? JSON.stringify(v) : String(v);
const __join = v => Array.isArray(v) ? v.map(__s).join(", ") : __s(v);
const __num = v => v.trim() === "" ? NaN : Number(v);
const __list = v => v == null ? [] : typeof v === "number" ? Array.from({length: v}, (_, i) => i) : Array.from(v);
const __val = (v, nl) => { const s = __s(v); return s !== "" && nl ? s + "\n" : s; };
const __tagged = new WeakSet();
const __tagErr = (__e, w) => { if (w && __e instanceof Error && !__tagged.has(__e)) { __tagged.add(__e); if (!__e.message.startsWith(w + ": ")) __e.message = w + ": " + __e.message; } return __e; };
`

var hostBindings = map[string]bool{
	"args": true,
	"vars": true,
	"mako": true,
}

var compilerInternalNames = map[string]bool{
	"__o":         true,
	"__where":     true,
	"__prevWhere": true,
	"__e":         true,
	"__s":         true,
	"__join":      true,
	"__num":       true,
	"__list":      true,
	"__val":       true,
	"__raw":       true,
	"__a":         true,
	"__i":         true,
	"__v":         true,
	"__n":         true,
	"__tagged":    true,
	"__tagErr":    true,
}

var stdJSGlobals = map[string]bool{
	"undefined": true, "NaN": true, "Infinity": true, "globalThis": true,
	"Object": true, "Function": true, "Boolean": true, "Symbol": true,
	"Error": true, "AggregateError": true, "EvalError": true, "RangeError": true,
	"ReferenceError": true, "SyntaxError": true, "TypeError": true, "URIError": true,
	"Number": true, "BigInt": true, "Math": true, "Date": true,
	"String": true, "RegExp": true, "Array": true,
	"Int8Array": true, "Uint8Array": true, "Uint8ClampedArray": true,
	"Int16Array": true, "Uint16Array": true, "Int32Array": true, "Uint32Array": true,
	"Float32Array": true, "Float64Array": true, "BigInt64Array": true, "BigUint64Array": true,
	"Map": true, "Set": true, "WeakMap": true, "WeakSet": true,
	"ArrayBuffer": true, "SharedArrayBuffer": true, "DataView": true, "Atomics": true,
	"JSON": true, "Promise": true, "Reflect": true, "Proxy": true, "Intl": true,
	"isFinite": true, "isNaN": true, "parseFloat": true, "parseInt": true,
	"decodeURI": true, "decodeURIComponent": true, "encodeURI": true, "encodeURIComponent": true,
	"escape": true, "unescape": true,
	"URL": true, "URLSearchParams": true, "TextEncoder": true, "TextDecoder": true,
	"console": true, "atob": true, "btoa": true, "structuredClone": true,
	"arguments": true,
}

func isHostBinding(name string) bool      { return hostBindings[name] }
func isCompilerInternal(name string) bool { return compilerInternalNames[name] }

// Compiled is a meta prompt as the JavaScript program that fills it in, and
// its pieces of JavaScript, each with what to call it should it not parse.
type Compiled struct {
	Program string
	Checks  []JSCheck
}

// JSCheck is one generated JavaScript snippet to syntax-check before running.
type JSCheck struct {
	What, Code string
	Await      bool // parsed where it may await
}

type binding struct {
	kind string // "arg", "builtin", "const", "let", "var", "function", "class", "snippet", "param", "each"
	what string // source description for collision errors
}

type scopeFrame struct {
	bindings   map[string]binding
	fnBoundary bool // true for outer async () => and snippet functions
}

type compiler struct {
	m        *MetaPrompt
	b        strings.Builder
	scopes   []scopeFrame
	globals  map[string]bool // names assigned via globalThis.<id> = ...
	checks   []JSCheck
	blockNum int
}

// Compile writes the shared-scope async JavaScript program that fills nodes,
// checking static names, lexical scope collisions, top-level returns in
// `js run` blocks, and match coverage along the way.
func (m *MetaPrompt) Compile(nodes []*Node) (*Compiled, error) {
	c := &compiler{
		m: m,
		scopes: []scopeFrame{
			{bindings: map[string]binding{}, fnBoundary: true},
		},
		globals: map[string]bool{},
	}
	c.line(`let __o = "";`)
	c.line(`let __where = "";`)
	c.line(`try {`)
	for _, a := range m.Args {
		if jsName(a.Name) {
			c.line(fmt.Sprintf("let %s = args[%s];", a.Name, js(a.Name)))
			c.scopes[0].bindings[a.Name] = binding{kind: "arg", what: "argument"}
		}
	}
	for _, b := range Builtins {
		if m.ArgByName(b) == nil && jsName(b) {
			c.line(fmt.Sprintf("let %s = vars[%s];", b, js(b)))
			c.scopes[0].bindings[b] = binding{kind: "builtin", what: "built-in variable"}
		}
	}
	if err := c.compileNodes(nodes, false); err != nil {
		return nil, err
	}
	c.line(`return __o;`)
	c.line(`} catch (__e) {`)
	c.line(`throw __tagErr(__e, __where);`)
	c.line(`}`)
	return &Compiled{
		Program: prelude + "await (async () => {\n" + c.b.String() + "})()",
		Checks:  c.checks,
	}, nil
}

func (c *compiler) line(s string) { c.b.WriteString(s + "\n") }

func (c *compiler) check(what, code string, await bool) {
	c.checks = append(c.checks, JSCheck{What: what, Code: code, Await: await})
}

func (c *compiler) pushScope(fnBoundary bool) {
	c.scopes = append(c.scopes, scopeFrame{bindings: map[string]binding{}, fnBoundary: fnBoundary})
}

func (c *compiler) popScope() {
	c.scopes = c.scopes[:len(c.scopes)-1]
}

// declareBinding checks reserved names and lexical/var scope collisions, then
// registers name in the appropriate scope frame(s).
func (c *compiler) declareBinding(name, kind, what string) error {
	if isHostBinding(name) {
		return fmt.Errorf("%s: cannot redeclare host binding %q", what, name)
	}
	if isCompilerInternal(name) {
		return fmt.Errorf("%s: cannot declare reserved internal name %q", what, name)
	}

	if kind == "var" {
		// In strict-mode JS inside a block (including our top-level and snippet
		// try { ... } blocks), `var` hoists to the nearest enclosing function
		// boundary and collides with any non-var binding (including strict-mode
		// block-scoped `function`) in any frame along the hoisting path.
		fnIdx := len(c.scopes) - 1
		for fnIdx > 0 && !c.scopes[fnIdx].fnBoundary {
			fnIdx--
		}
		for i := len(c.scopes) - 1; i >= fnIdx; i-- {
			if prev, exists := c.scopes[i].bindings[name]; exists && prev.kind != "var" {
				return fmt.Errorf("%s: cannot redeclare %q with var (already declared in %s)", what, name, prev.what)
			}
		}
		// Record the hoisted var on every frame from fnIdx to the current frame
		// so both:
		//   1. `var` stays visible after inner blocks close (at fnIdx), and
		//   2. later lexical declarations in fnIdx or any intermediate block
		//      collide with the hoisted `var`, while sibling blocks may shadow it.
		for i := fnIdx; i < len(c.scopes); i++ {
			if _, exists := c.scopes[i].bindings[name]; !exists {
				c.scopes[i].bindings[name] = binding{kind: "var", what: what}
			}
		}
		return nil
	}

	cur := &c.scopes[len(c.scopes)-1]
	if prev, exists := cur.bindings[name]; exists {
		return fmt.Errorf("%s: cannot redeclare %q (already declared in %s)", what, name, prev.what)
	}
	cur.bindings[name] = binding{kind: kind, what: what}
	return nil
}

// local reports whether name is locally defined (shadowing args/builtins or
// declared by a script, {@const}, {#each}, {#snippet}, or globalThis assignment).
func (c *compiler) local(name string) bool {
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if b, ok := c.scopes[i].bindings[name]; ok {
			return b.kind != "arg" && b.kind != "builtin"
		}
	}
	return c.globals[name]
}

// knownJSNames returns the sorted list of JS-valid identifier names currently
// bound in the lexical scope stack (used to build JSCheck parameter lists).
func (c *compiler) knownJSNames() []string {
	set := map[string]bool{}
	for _, f := range c.scopes {
		for name := range f.bindings {
			if jsName(name) {
				set[name] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (c *compiler) compileNodes(nodes []*Node, newScope bool) error {
	if newScope {
		c.pushScope(false)
		defer c.popScope()
	}
	for _, n := range nodes {
		if n.Kind == TagSnippet {
			if err := c.declareBinding(n.Expr, "snippet", "{#snippet "+n.Expr+"("+n.As+")}"); err != nil {
				return err
			}
		}
	}
	for _, n := range nodes {
		if err := c.node(n); err != nil {
			return err
		}
	}
	return nil
}

func (c *compiler) block(nodes []*Node) error {
	c.line("{")
	err := c.compileNodes(nodes, true)
	c.line("}")
	return err
}

func (c *compiler) node(n *Node) error {
	switch n.Kind {
	case "text":
		c.line("__o += " + js(n.Text) + ";")
	case "hole":
		what := "{{" + n.Text + "}}"
		if !n.Name {
			c.check(what, "("+n.Text+")", true)
			c.line("__where = " + js(what) + ";")
			c.line("__o += __s(await (" + n.Text + "));")
			c.line(`__where = "";`)
			return nil
		}
		v, err := c.name(n.Text, what)
		if err != nil {
			return err
		}
		c.line("__o += " + v + ";")
	case "script":
		return c.script(n)
	case TagConst:
		what := "{@const " + n.Text + "}"
		lhs := n.Text
		if eq := firstTopLevel(lhs, "="); eq >= 0 {
			lhs = lhs[:eq]
		}
		c.check(what, "{ const "+n.Text+"; }", true)
		for _, id := range ExtractBindingIdents(LexJS(lhs)) {
			if err := c.declareBinding(id, "const", what); err != nil {
				return err
			}
		}
		c.line("__where = " + js(what) + ";")
		c.line("const " + n.Text + ";")
		c.line(`__where = "";`)
	case TagRender:
		what := "{@render " + n.Text + "}"
		c.check(what, "("+n.Text+")", true)
		c.line("__where = " + js(what) + ";")
		c.line("__o += __s(await (" + n.Text + "));")
		c.line(`__where = "";`)
	case TagUse:
		return c.useTag(n)
	case TagIf:
		for i, br := range n.Branches {
			switch {
			case i == 0:
				what := "{#if " + br.Cond + "}"
				c.check(what, "("+br.Cond+")", true)
				c.line("__where = " + js(what) + ";")
				c.b.WriteString("if (" + br.Cond + ") {\n__where = \"\";\n")
				if err := c.compileNodes(br.Body, true); err != nil {
					return err
				}
				c.line("}")
			case br.Cond != "":
				what := "{:else if " + br.Cond + "}"
				c.check(what, "("+br.Cond+")", true)
				c.b.WriteString("else if ((__where = " + js(what) + ", (" + br.Cond + "))) {\n__where = \"\";\n")
				if err := c.compileNodes(br.Body, true); err != nil {
					return err
				}
				c.line("}")
			default:
				c.b.WriteString("else {\n__where = \"\";\n")
				if err := c.compileNodes(br.Body, true); err != nil {
					return err
				}
				c.line("}")
			}
		}
		c.line(`__where = "";`)
	case TagEach:
		what := "{#each " + n.Expr + " as " + n.As + "}"
		c.check(what, "("+n.Expr+")", true)
		c.check(what, "{ const "+n.As+" = 0; }", false)
		c.line("{")
		c.line("__where = " + js(what) + ";")
		c.line("const __a = __list(" + n.Expr + ");")
		c.line(`__where = "";`)
		c.line("if (__a.length > 0) for (let __i = 0; __i < __a.length; __i++) {")
		c.pushScope(false)
		c.line("__where = " + js(what) + ";")
		c.line("const " + n.As + " = __a[__i];")
		for _, id := range ExtractBindingIdents(LexJS(n.As)) {
			if err := c.declareBinding(id, "each", what); err != nil {
				c.popScope()
				return err
			}
		}
		if n.At != "" {
			c.line("const " + n.At + " = __i;")
			if err := c.declareBinding(n.At, "each", what); err != nil {
				c.popScope()
				return err
			}
		}
		c.line(`__where = "";`)
		err := c.compileNodes(n.Body, false)
		c.popScope()
		if err != nil {
			return err
		}
		c.line("} else")
		if err := c.block(n.Empty); err != nil {
			return err
		}
		c.line("}")
	case TagMatch:
		return c.match(n)
	case TagSnippet:
		what := "{#snippet " + n.Expr + "(" + n.As + ")}"
		c.check(what, "(async function "+n.Expr+"("+n.As+") {})", false)
		c.line("async function " + n.Expr + "(" + n.As + ") {")
		c.line(`const __prevWhere = __where;`)
		c.line(`let __o = "";`)
		c.line(`try {`)
		c.pushScope(true)
		for _, id := range ExtractBindingIdents(LexJS(n.As)) {
			if err := c.declareBinding(id, "param", what); err != nil {
				c.popScope()
				return err
			}
		}
		err := c.compileNodes(n.Body, false)
		c.popScope()
		if err != nil {
			return err
		}
		c.line("return __o;")
		c.line("} catch (__e) {")
		c.line("throw __tagErr(__e, __where);")
		c.line("} finally {")
		c.line("__where = __prevWhere;")
		c.line("}")
		c.line("}")
	}
	return nil
}

func (c *compiler) useTag(n *Node) error {
	what := "{@use " + n.Expr + "}"
	parts := make([]string, 0, len(n.UseArgs))
	for _, ua := range n.UseArgs {
		expr := strings.TrimSpace(ua.Expr)
		jsExpr := "(" + expr + ")"
		if IsName(expr) && !useLiteralOrHost(expr) {
			if _, err := c.name(expr, what); err != nil {
				return err
			}
			if !c.local(expr) && !jsName(expr) {
				if c.m.ArgByName(expr) != nil {
					jsExpr = "args[" + js(expr) + "]"
				} else if IsBuiltin(expr) {
					jsExpr = "vars[" + js(expr) + "]"
				}
			}
		} else {
			toks, err := LexJSWithErrors(expr)
			if err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
			for _, id := range FreeJSIdentifiers(toks) {
				if !c.isKnownUseIdent(id) {
					return fmt.Errorf("%s: no argument, built-in variable or name defined before it is called %s", what, id)
				}
			}
		}
		c.check(what, jsExpr, true)
		parts = append(parts, js(ua.Key)+": "+jsExpr)
	}
	obj := "{}"
	if len(parts) > 0 {
		obj = "{ " + strings.Join(parts, ", ") + " }"
	}
	c.line("__where = " + js(what) + ";")
	c.line("__o += __s(await mako.use(" + js(n.Expr) + ", " + obj + "));")
	c.line(`__where = "";`)
	return nil
}

func (c *compiler) isKnownUseIdent(id string) bool {
	if c.local(id) || c.m.ArgByName(id) != nil || IsBuiltin(id) {
		return true
	}
	return IsJSKeyword(id) || isHostBinding(id) || stdJSGlobals[id]
}

func useLiteralOrHost(s string) bool {
	switch s {
	case "true", "false", "null", "undefined", "NaN", "Infinity", "args", "vars", "mako":
		return true
	}
	return false
}

func (c *compiler) name(name, what string) (string, error) {
	switch {
	case c.local(name):
		return "__s(" + name + ")", nil
	case c.m.ArgByName(name) != nil:
		a := c.m.ArgByName(name)
		if a.Type.IsMulti() {
			if jsName(name) {
				return "__join(" + name + ")", nil
			}
			return "__join(args[" + js(name) + "])", nil
		}
		return "__s(__raw[" + js(name) + "])", nil
	case IsBuiltin(name):
		return "__s(vars[" + js(name) + "])", nil
	}
	return "", fmt.Errorf("%s: no argument, built-in variable or name defined before it is called %s", what, name)
}

func (c *compiler) script(n *Node) error {
	c.blockNum++
	num := c.blockNum
	what := fmt.Sprintf("block %d", num)
	nl := strconv.FormatBool(n.NL)

	toks, err := LexJSWithErrors(n.Text)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	if n.Run {
		if hasTopLevelKeyword(toks, true, false) {
			return fmt.Errorf("block %d: 'js run' shares the meta prompt scope and cannot return at top level; use if/else or a value 'js' block", num)
		}
		priorParams := strings.Join(c.knownJSNames(), ", ")
		if len(c.scopes) == 1 {
			c.check(what, "(async ("+priorParams+") => {\n\"use strict\";\ntry {\n"+n.Text+"\n} catch {}\n})", false)
		} else {
			c.check(what, "(async ("+priorParams+") => {\n\"use strict\";\n{\n"+n.Text+"\n}\n})", false)
		}
		for _, d := range ExtractJSDecls(toks) {
			if err := c.declareBinding(d.Name, d.Kind, what); err != nil {
				return err
			}
		}
		for _, id := range globalThisAssigns(toks) {
			c.globals[id] = true
		}
		c.line("__where = " + js(what) + ";")
		c.line(n.Text)
		c.line(`__where = "";`)
		return nil
	}

	if hasTopLevelKeyword(toks, true, true) {
		c.check(what, "(async () => {\n\"use strict\";\n"+n.Text+"\n})", false)
		c.line("__where = " + js(what) + ";")
		c.line("__o += __val(await (async () => {\n" + n.Text + "\n})(), " + nl + ");")
		c.line(`__where = "";`)
		return nil
	}

	c.check(what, "\"use strict\";\n"+n.Text, false)
	c.line("__where = " + js(what) + ";")
	c.line("__o += __val((() => eval(" + js(n.Text) + "))(), " + nl + ");")
	c.line(`__where = "";`)
	return nil
}

// NeedsFunction reports whether a script returns or awaits at top level.
func NeedsFunction(code string) bool { return hasTopLevelKeyword(LexJS(code), true, true) }

// NeedsTopLevelReturn reports whether a script contains a return statement at
// top level (including inside top-level if/for/while/try/catch/switch/standalone
// blocks, while ignoring returns inside nested functions, arrows, methods,
// strings, regexes, comments, or property/method names).
func NeedsTopLevelReturn(code string) bool { return hasTopLevelKeyword(LexJS(code), true, false) }

func (c *compiler) match(n *Node) error {
	what := "{#match " + n.Expr + "}"
	var value string
	var arg *Arg
	if IsName(n.Expr) {
		var err error
		if value, err = c.name(n.Expr, what); err != nil {
			return err
		}
		if !c.local(n.Expr) {
			arg = c.m.ArgByName(n.Expr)
		}
	} else {
		c.check(what, "("+n.Expr+")", true)
		value = "__s(await (" + n.Expr + "))"
	}
	var covered []string
	for _, a := range n.Arms {
		for _, p := range a.Patterns {
			if err := CheckPattern(arg, p); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		covered = append(covered, a.Patterns...)
	}
	if err := covers(what, arg, covered); err != nil {
		return err
	}
	c.line("{")
	c.line("__where = " + js(what) + ";")
	c.line("const __v = " + value + ", __n = __num(__v);")
	c.line(`__where = "";`)
	for i, a := range n.Arms {
		preds := make([]string, len(a.Patterns))
		for j, p := range a.Patterns {
			preds[j] = patternJS(p)
		}
		if i > 0 {
			c.b.WriteString("else ")
		}
		c.b.WriteString("if (" + strings.Join(preds, " || ") + ") ")
		if err := c.block(a.Body); err != nil {
			return err
		}
	}
	c.line("}")
	return nil
}

func covers(what string, arg *Arg, covered []string) error {
	if slices.Contains(covered, "_") {
		return nil
	}
	values := arg.Values()
	if values == nil {
		if slices.Contains(covered, "true") && slices.Contains(covered, "false") {
			return nil
		}
		return fmt.Errorf("%s: not every value is matched; add {:else} for the rest", what)
	}
	for _, v := range values {
		if !slices.ContainsFunc(covered, func(p string) bool { return Matches(p, v) }) {
			return fmt.Errorf("%s: no arm matches %q; add one, or {:else} for the rest", what, v)
		}
	}
	return nil
}

func patternJS(p string) string {
	switch {
	case p == "_":
		return "true"
	case len(p) >= 2 && p[0] == '"':
		return "__v === " + js(p[1:len(p)-1])
	}
	if m := rangeWord.FindStringSubmatch(p); m != nil {
		test := []string{"!isNaN(__n)"}
		if m[1] != "" {
			test = append(test, "__n >= "+m[1])
		}
		if m[3] != "" {
			test = append(test, "__n "+map[bool]string{true: "<=", false: "<"}[m[2] == "="]+" "+m[3])
		}
		return "(" + strings.Join(test, " && ") + ")"
	}
	return "__v === " + js(p)
}

func js(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func jsName(name string) bool { return IsJSIdent(name) && !IsJSReserved(name) }

func globalThisAssigns(toks []JSToken) []string {
	var out []string
	for i := 0; i+3 < len(toks); i++ {
		if toks[i].Kind == JSTokIdent && toks[i].Text == "globalThis" &&
			(i == 0 || !isDotPunct(toks[i-1])) &&
			toks[i+1].Kind == JSTokPunct && toks[i+1].Text == "." &&
			toks[i+2].Kind == JSTokIdent &&
			toks[i+3].Kind == JSTokPunct && toks[i+3].Text == "=" {
			if name := toks[i+2].Text; !IsJSKeyword(name) {
				out = append(out, name)
			}
		}
	}
	return out
}

func firstTopLevel(s, sep string) int {
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] != sep || !topLevel(s, i) {
			continue
		}
		if sep == "=" && (i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>') || i > 0 && strings.IndexByte("=!<>", s[i-1]) >= 0) {
			continue
		}
		return i
	}
	return -1
}

// Locals are the names body defines: each's items and indexes, consts,
// snippets and their parameters, and what its `js run` scripts define; for an
// editor to colour.
func Locals(body string) []string {
	nodes, err := ParseBody(body)
	if err != nil {
		return nil
	}
	return LocalsFromNodes(nodes)
}

// LocalsFromNodes extracts local variable names defined across parsed AST nodes.
func LocalsFromNodes(nodes []*Node) []string {
	set := map[string]bool{}
	WalkNodes(nodes, func(n *Node) {
		switch n.Kind {
		case "script":
			if n.Run {
				toks := LexJS(n.Text)
				for _, d := range ExtractJSDecls(toks) {
					set[d.Name] = true
				}
				for _, id := range globalThisAssigns(toks) {
					set[id] = true
				}
			}
		case TagEach:
			for _, id := range ExtractBindingIdents(LexJS(n.As)) {
				set[id] = true
			}
			if n.At != "" {
				set[n.At] = true
			}
		case TagConst:
			lhs := n.Text
			if eq := firstTopLevel(lhs, "="); eq >= 0 {
				lhs = lhs[:eq]
			}
			for _, id := range ExtractBindingIdents(LexJS(lhs)) {
				set[id] = true
			}
		case TagSnippet:
			set[n.Expr] = true
			for _, id := range ExtractBindingIdents(LexJS(n.As)) {
				set[id] = true
			}
		}
	})
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Plain reports whether nodes are text and known variable names alone, which
// need no JavaScript runtime to fill in.
func Plain(nodes []*Node, m *MetaPrompt) bool {
	for _, n := range nodes {
		if n.Kind != "text" && (n.Kind != "hole" || !n.Name || (m.ArgByName(n.Text) == nil && !IsBuiltin(n.Text))) {
			return false
		}
	}
	return true
}
