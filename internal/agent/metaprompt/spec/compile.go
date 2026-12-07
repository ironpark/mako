package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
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
`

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
	c.line(`if (__where && __e instanceof Error && !__e.message.startsWith(__where + ": ")) {`)
	c.line(`__e.message = __where + ": " + __e.message;`)
	c.line(`}`)
	c.line(`throw __e;`)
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

// isLexicalKind reports whether kind is a lexical (non-var/non-function) binding
// that cannot be redeclared in the same scope.
func isLexicalKind(kind string) bool {
	switch kind {
	case "arg", "builtin", "const", "let", "class", "each", "param", "snippet":
		return true
	}
	return false
}

// declareBinding checks for lexical scope collisions and registers name in the
// current scope frame.
func (c *compiler) declareBinding(name, kind, what string) error {
	cur := &c.scopes[len(c.scopes)-1]
	if kind == "var" {
		// In JS, var hoists to the nearest enclosing function boundary and
		// collides with any lexical binding along the way.
		for i := len(c.scopes) - 1; i >= 0; i-- {
			if prev, exists := c.scopes[i].bindings[name]; exists {
				if isLexicalKind(prev.kind) {
					return fmt.Errorf("%s: cannot redeclare %q with var (already declared in %s)", what, name, prev.what)
				}
			}
			if c.scopes[i].fnBoundary {
				break
			}
		}
		cur.bindings[name] = binding{kind: kind, what: what}
		return nil
	}

	if prev, exists := cur.bindings[name]; exists {
		// In JS, function declarations can only co-exist with var/function in
		// non-strict function scope; any collision involving lexical bindings
		// (const, let, class, arg, builtin, each, param, snippet) is illegal.
		if kind == "function" && (prev.kind == "function" || prev.kind == "var") {
			cur.bindings[name] = binding{kind: kind, what: what}
			return nil
		}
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
		for _, id := range extractBindingPattern(lhs) {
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
		c.line("const " + n.As + " = __a[__i];")
		for _, id := range extractBindingPattern(n.As) {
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
		c.line(`let __o = "";`)
		c.pushScope(true)
		for _, p := range topLevelParts(n.As, ",") {
			if eq := firstTopLevel(p, "="); eq >= 0 {
				p = p[:eq]
			}
			for _, id := range extractBindingPattern(p) {
				if err := c.declareBinding(id, "param", what); err != nil {
					c.popScope()
					return err
				}
			}
		}
		err := c.compileNodes(n.Body, false)
		c.popScope()
		if err != nil {
			return err
		}
		c.line("return __o;")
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

	if n.Run {
		if NeedsTopLevelReturn(n.Text) {
			return fmt.Errorf("block %d: 'js run' shares the meta prompt scope and cannot return at top level; use if/else or a value 'js' block", num)
		}
		priorParams := strings.Join(c.knownJSNames(), ", ")
		if len(c.scopes) == 1 {
			c.check(what, "(async ("+priorParams+") => {\n"+n.Text+"\n})", false)
		} else {
			c.check(what, "(async ("+priorParams+") => {\n{\n"+n.Text+"\n}\n})", false)
		}
		for _, d := range topLevelDeclarations(n.Text) {
			if err := c.declareBinding(d.name, d.kind, what); err != nil {
				return err
			}
		}
		for _, id := range globalThisAssigns(n.Text) {
			c.globals[id] = true
		}
		c.line("__where = " + js(what) + ";")
		c.line(n.Text)
		c.line(`__where = "";`)
		return nil
	}

	if NeedsFunction(n.Text) {
		c.check(what, "(async () => {\n"+n.Text+"\n})", false)
		c.line("__where = " + js(what) + ";")
		c.line("__o += __val(await (async () => {\n" + n.Text + "\n})(), " + nl + ");")
		c.line(`__where = "";`)
		return nil
	}

	c.check(what, n.Text, false)
	c.line("__where = " + js(what) + ";")
	c.line("__o += __val((() => eval(" + js(n.Text) + "))(), " + nl + ");")
	c.line(`__where = "";`)
	return nil
}

// NeedsFunction reports whether a script returns or awaits at top level.
func NeedsFunction(code string) bool { return scanTopLevelKeyword(code, true, true) }

// NeedsTopLevelReturn reports whether a script contains a return statement at
// top level (including inside top-level if/for/while/try/catch/switch blocks,
// but ignoring returns inside nested functions, arrows, methods, strings,
// comments, or property names).
func NeedsTopLevelReturn(code string) bool { return scanTopLevelKeyword(code, true, false) }

func scanTopLevelKeyword(code string, wantReturn, wantAwait bool) bool {
	s := codeOnly(code)
	var braces []bool
	inFunction := func() bool { return slices.Contains(braces, true) }
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '{':
			braces = append(braces, bodyBrace(s[:i]))
		case c == '}':
			if len(braces) > 0 {
				braces = braces[:len(braces)-1]
			}
		case isIdentStart(c) && (i == 0 || !isIdentByte(s[i-1])):
			j := i + 1
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			word := s[i:j]
			match := (wantReturn && word == "return") || (wantAwait && word == "await")
			if match && !isPrecededByDot(s, i) && !isFollowedByColon(s, j) && !inFunction() {
				return true
			}
			i = j - 1
		}
	}
	return false
}

func isPrecededByDot(s string, i int) bool {
	before := strings.TrimRight(s[:i], " \t\n\r")
	return strings.HasSuffix(before, ".") && !strings.HasSuffix(before, "...")
}

func isFollowedByColon(s string, j int) bool {
	after := strings.TrimLeft(s[j:], " \t\n\r")
	return strings.HasPrefix(after, ":")
}

var blockWords = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "with": true, "await": true}

func bodyBrace(before string) bool {
	before = strings.TrimRight(before, " \t\n\r")
	switch {
	case strings.HasSuffix(before, "=>"):
		return true
	case !strings.HasSuffix(before, ")"):
		return false
	}
	depth := 0
	for k := len(before) - 1; k >= 0; k-- {
		switch before[k] {
		case ')':
			depth++
		case '(':
			if depth--; depth == 0 {
				head := strings.TrimRight(before[:k], " \t\n\r")
				w := len(head)
				for w > 0 && isIdentByte(head[w-1]) {
					w--
				}
				return !blockWords[head[w:]]
			}
		}
	}
	return false
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isIdentByte(c byte) bool { return isIdentStart(c) || c >= '0' && c <= '9' }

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

var (
	jsNameRe           = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
	globalThisAssignRe = regexp.MustCompile(`\bglobalThis\.([A-Za-z_$][\w$]*)\s*=(?:[^=>]|$)`)
)

func jsName(name string) bool { return jsNameRe.MatchString(name) && !reserved[name] }

var (
	reserved  = map[string]bool{}
	jsKeyword = map[string]bool{}
)

func init() {
	const keywords = "break case catch class const continue debugger default delete do else enum export extends false finally for function if import in instanceof new null return super switch this throw true try typeof var void while with yield let static implements interface package private protected public await"
	for w := range strings.FieldsSeq(keywords) {
		jsKeyword[w] = true
		reserved[w] = true
	}
	for w := range strings.FieldsSeq("async arguments eval undefined NaN Infinity args vars mako") {
		reserved[w] = true
	}
}

type decl struct {
	name string
	kind string
}

// topLevelDeclarations extracts only true top-level (brace/paren/bracket depth 0)
// const, let, var, function, and class declarations from code.
func topLevelDeclarations(code string) []decl {
	s := codeOnly(code)
	var out []decl
	brace, paren, brack := 0, 0, 0
	for i := 0; i < len(s); {
		c := s[i]
		switch c {
		case '{':
			brace++
			i++
			continue
		case '}':
			if brace > 0 {
				brace--
			}
			i++
			continue
		case '(':
			paren++
			i++
			continue
		case ')':
			if paren > 0 {
				paren--
			}
			i++
			continue
		case '[':
			brack++
			i++
			continue
		case ']':
			if brack > 0 {
				brack--
			}
			i++
			continue
		}
		if brace != 0 || paren != 0 || brack != 0 {
			i++
			continue
		}
		if isIdentStart(c) && (i == 0 || !isIdentByte(s[i-1])) {
			j := i + 1
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			word := s[i:j]
			if isPrecededByDot(s, i) || isFollowedByColon(s, j) {
				i = j
				continue
			}
			switch word {
			case "function":
				k := skipWS(s, j)
				if k < len(s) && s[k] == '*' {
					k = skipWS(s, k+1)
				}
				if k < len(s) && isIdentStart(s[k]) {
					m := k + 1
					for m < len(s) && isIdentByte(s[m]) {
						m++
					}
					name := s[k:m]
					if !jsKeyword[name] {
						out = append(out, decl{name: name, kind: "function"})
					}
					i = m
				} else {
					i = j
				}
			case "class":
				k := skipWS(s, j)
				if k < len(s) && isIdentStart(s[k]) {
					m := k + 1
					for m < len(s) && isIdentByte(s[m]) {
						m++
					}
					name := s[k:m]
					if name != "extends" && !jsKeyword[name] {
						out = append(out, decl{name: name, kind: "class"})
					}
					i = m
				} else {
					i = j
				}
			case "const", "let", "var":
				decls, nextI := parseVarDeclList(s, j, word)
				out = append(out, decls...)
				if nextI > j {
					i = nextI
				} else {
					i = j
				}
			default:
				i = j
			}
			continue
		}
		i++
	}
	return out
}

func parseVarDeclList(s string, pos int, kind string) ([]decl, int) {
	var out []decl
	i := pos
	for i < len(s) {
		i = skipWS(s, i)
		if i >= len(s) {
			break
		}
		prevI := i
		switch {
		case isIdentStart(s[i]):
			j := i + 1
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			name := s[i:j]
			if !jsKeyword[name] {
				out = append(out, decl{name: name, kind: kind})
			}
			i = j
		case s[i] == '{':
			end := matchDelim(s, i, '{', '}')
			if end < 0 {
				return out, len(s)
			}
			for _, name := range extractObjectPattern(s[i+1 : end]) {
				out = append(out, decl{name: name, kind: kind})
			}
			i = end + 1
		case s[i] == '[':
			end := matchDelim(s, i, '[', ']')
			if end < 0 {
				return out, len(s)
			}
			for _, name := range extractArrayPattern(s[i+1 : end]) {
				out = append(out, decl{name: name, kind: kind})
			}
			i = end + 1
		default:
			return out, i
		}
		if i == prevI {
			break
		}

		i = skipHorizWS(s, i)
		if i < len(s) && s[i] == '=' && !(i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>')) {
			i = skipInitializer(s, i+1)
		}
		i = skipHorizWS(s, i)
		if i < len(s) && s[i] == ',' {
			i++
			continue
		}
		if i < len(s) && s[i] == ';' {
			i++
			break
		}
		// Check comma-first multiline declarator list.
		if k := skipWS(s, i); k < len(s) && s[k] == ',' {
			i = k + 1
			continue
		}
		break
	}
	return out, i
}

func skipInitializer(s string, from int) int {
	paren, brack, brace := 0, 0, 0
	inTemplate := false
	var tmplHoles []int
	for i := from; i < len(s); i++ {
		c := s[i]
		if inTemplate {
			switch {
			case c == '`':
				inTemplate = false
			case c == '$' && i+1 < len(s) && s[i+1] == '{':
				tmplHoles = append(tmplHoles, 0)
				inTemplate = false
				i++
			}
			continue
		}
		switch c {
		case '`':
			inTemplate = true
		case '(':
			paren++
		case ')':
			if paren == 0 {
				return i
			}
			paren--
		case '[':
			brack++
		case ']':
			if brack == 0 {
				return i
			}
			brack--
		case '{':
			if len(tmplHoles) > 0 {
				tmplHoles[len(tmplHoles)-1]++
			} else {
				brace++
			}
		case '}':
			if len(tmplHoles) > 0 {
				if tmplHoles[len(tmplHoles)-1] == 0 {
					tmplHoles = tmplHoles[:len(tmplHoles)-1]
					inTemplate = true
				} else {
					tmplHoles[len(tmplHoles)-1]--
				}
			} else {
				if brace == 0 {
					return i
				}
				brace--
			}
		case ',', ';':
			if paren == 0 && brack == 0 && brace == 0 && len(tmplHoles) == 0 {
				return i
			}
		case '\n':
			if paren == 0 && brack == 0 && brace == 0 && len(tmplHoles) == 0 {
				before := strings.TrimSpace(s[from:i])
				if before == "" || endsWithContinuation(before) {
					continue
				}
				after := strings.TrimLeft(s[i+1:], " \t\r\n")
				if startsWithContinuation(after) {
					continue
				}
				return i
			}
		}
	}
	return len(s)
}

func endsWithContinuation(s string) bool {
	if s == "" {
		return false
	}
	for _, suf := range []string{"=>", "&&", "||", "??", "==", "!=", "<=", ">=", "++", "--"} {
		if strings.HasSuffix(s, suf) {
			if suf == "++" || suf == "--" {
				return false
			}
			return true
		}
	}
	last := s[len(s)-1]
	if strings.IndexByte("=+-*/%&|^?:,.~!", last) >= 0 {
		return true
	}
	// Check trailing continuation keyword (e.g. await, new, typeof, void, in, instanceof).
	w := len(s)
	for w > 0 && isIdentByte(s[w-1]) {
		w--
	}
	switch s[w:] {
	case "await", "new", "typeof", "void", "delete", "in", "instanceof", "yield":
		return true
	}
	return false
}

func startsWithContinuation(s string) bool {
	if s == "" {
		return false
	}
	for _, pref := range []string{"?.", "&&", "||", "??", "==", "!=", "<=", ">="} {
		if strings.HasPrefix(s, pref) {
			return true
		}
	}
	switch s[0] {
	case '.', '?', ':', '*', '/', '%', '&', '|', '^', '<', '>':
		return true
	case '+':
		return !strings.HasPrefix(s, "++")
	case '-':
		return !strings.HasPrefix(s, "--")
	}
	return false
}

func skipWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func skipHorizWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
		i++
	}
	return i
}

func matchDelim(s string, from int, open, close byte) int {
	depth := 0
	for i := from; i < len(s); i++ {
		if s[i] == open {
			depth++
		} else if s[i] == close {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractBindingPattern(p string) []string {
	p = strings.TrimSpace(p)
	if p == "" {
		return nil
	}
	if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
		return extractObjectPattern(p[1 : len(p)-1])
	}
	if strings.HasPrefix(p, "[") && strings.HasSuffix(p, "]") {
		return extractArrayPattern(p[1 : len(p)-1])
	}
	if jsNameRe.MatchString(p) && !jsKeyword[p] {
		return []string{p}
	}
	return nil
}

func extractObjectPattern(inner string) []string {
	var out []string
	for _, part := range topLevelParts(inner, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(part, "..."); ok {
			out = append(out, extractBindingPattern(rest)...)
			continue
		}
		colon := firstTopLevel(part, ":")
		eq := firstTopLevel(part, "=")
		if colon >= 0 && (eq < 0 || colon < eq) {
			target := strings.TrimSpace(part[colon+1:])
			if teq := firstTopLevel(target, "="); teq >= 0 {
				target = strings.TrimSpace(target[:teq])
			}
			out = append(out, extractBindingPattern(target)...)
		} else {
			if eq >= 0 {
				part = strings.TrimSpace(part[:eq])
			}
			out = append(out, extractBindingPattern(part)...)
		}
	}
	return out
}

func extractArrayPattern(inner string) []string {
	var out []string
	for _, part := range topLevelParts(inner, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(part, "..."); ok {
			out = append(out, extractBindingPattern(rest)...)
			continue
		}
		if eq := firstTopLevel(part, "="); eq >= 0 {
			part = strings.TrimSpace(part[:eq])
		}
		out = append(out, extractBindingPattern(part)...)
	}
	return out
}

func globalThisAssigns(code string) []string {
	s := codeOnly(code)
	var out []string
	for _, m := range globalThisAssignRe.FindAllStringSubmatch(s, -1) {
		if m[1] != "" && !jsKeyword[m[1]] {
			out = append(out, m[1])
		}
	}
	return out
}

func codeOnly(code string) string {
	b := []byte(code)
	var holes []int
	inTemplate := false
	blank := func(from, to int) {
		for k := from; k < to && k < len(b); k++ {
			if b[k] != '\n' {
				b[k] = ' '
			}
		}
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inTemplate {
			switch {
			case c == '\\':
				blank(i, i+2)
				i++
			case c == '`':
				inTemplate = false
			case c == '$' && i+1 < len(b) && b[i+1] == '{':
				holes = append(holes, 0)
				inTemplate = false
				i++
			default:
				blank(i, i+1)
			}
			continue
		}
		switch {
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			end := strings.IndexByte(string(b[i:]), '\n')
			if end < 0 {
				end = len(b) - i
			}
			blank(i, i+end)
			i += end - 1
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			end := strings.Index(string(b[i+2:]), "*/")
			if end < 0 {
				blank(i, len(b))
				i = len(b) - 1
			} else {
				blank(i, i+2+end+2)
				i += 2 + end + 1
			}
		case c == '\'' || c == '"':
			j := i + 1
			for ; j < len(b) && b[j] != c && b[j] != '\n'; j++ {
				if b[j] == '\\' && j+1 < len(b) {
					j++
				}
			}
			blank(i+1, j)
			i = j
		case c == '`':
			inTemplate = true
		case c == '{' && len(holes) > 0:
			holes[len(holes)-1]++
		case c == '}' && len(holes) > 0:
			if holes[len(holes)-1] == 0 {
				holes = holes[:len(holes)-1]
				inTemplate = true
			} else {
				holes[len(holes)-1]--
			}
		}
	}
	return string(b)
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

func topLevelParts(s, sep string) []string {
	var out []string
	for {
		i := firstTopLevel(s, sep)
		if i < 0 {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
			return out
		}
		out = append(out, strings.TrimSpace(s[:i]))
		s = s[i+len(sep):]
	}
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
				for _, d := range topLevelDeclarations(n.Text) {
					set[d.name] = true
				}
				for _, id := range globalThisAssigns(n.Text) {
					set[id] = true
				}
			}
		case TagEach:
			for _, id := range extractBindingPattern(n.As) {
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
			for _, id := range extractBindingPattern(lhs) {
				set[id] = true
			}
		case TagSnippet:
			set[n.Expr] = true
			for _, p := range topLevelParts(n.As, ",") {
				if eq := firstTopLevel(p, "="); eq >= 0 {
					p = p[:eq]
				}
				for _, id := range extractBindingPattern(p) {
					set[id] = true
				}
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
