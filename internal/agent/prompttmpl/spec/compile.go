package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// prelude is what the compiled function uses.
const prelude = `const __s = v => v === undefined || v === null ? "" : typeof v === "string" ? v : typeof v === "object" ? JSON.stringify(v) : String(v);
const __num = v => v.trim() === "" ? NaN : Number(v);
const __list = v => v == null ? [] : typeof v === "number" ? Array.from({length: v}, (_, i) => i) : Array.from(v);
const __val = (v, nl) => { const s = __s(v); return s !== "" && nl ? s + "\n" : s; };
`

// Compiled is a prompt as the program that fills it in, and its pieces
// of JavaScript, each with what to call it should it not parse.
type Compiled struct {
	Program string
	Checks  []JSCheck
}

// JSCheck is one generated JavaScript snippet to syntax-check before running.
type JSCheck struct {
	What, Code string
	Await      bool // parsed where it may await
}

type compiler struct {
	t        *Template
	b        strings.Builder
	scopes   []map[string]bool
	checks   []JSCheck
	scripts  map[string]bool
	unshared map[string]string
}

// Compile writes the JavaScript program that fills nodes, checking static
// names, scopes, and match coverage along the way.
func (t *Template) Compile(nodes []*Node) (*Compiled, error) {
	c := &compiler{t: t, scopes: []map[string]bool{{}}, scripts: scriptNames(nodes), unshared: map[string]string{}}
	c.line(`let __o = "";`)
	var names []string
	for _, a := range t.Args {
		if jsName(a.Name) {
			c.line(fmt.Sprintf("let %s = args[%s];", a.Name, js(a.Name)))
			names = append(names, a.Name)
		}
	}
	for _, b := range Builtins {
		if t.ArgByName(b) == nil && jsName(b) {
			c.line(fmt.Sprintf("let %s = vars[%s];", b, js(b)))
			names = append(names, b)
		}
	}
	if hasRunScript(nodes) && len(names) > 0 {
		c.line("for (const [__k, __v] of Object.entries({" + strings.Join(names, ", ") + "})) if (!(__k in globalThis)) globalThis[__k] = __v;")
	}
	if err := c.nodes(nodes); err != nil {
		return nil, err
	}
	c.line("return __o;")
	return &Compiled{Program: prelude + "await (async () => {\n" + c.b.String() + "})()", Checks: c.checks}, nil
}

func (c *compiler) line(s string) { c.b.WriteString(s + "\n") }

func (c *compiler) check(what, code string, await bool) {
	c.checks = append(c.checks, JSCheck{What: what, Code: code, Await: await})
}

func (c *compiler) declare(names ...string) {
	for _, n := range names {
		c.scopes[len(c.scopes)-1][n] = true
	}
}

func (c *compiler) local(name string) bool {
	for _, s := range c.scopes {
		if s[name] {
			return true
		}
	}
	return c.scripts[name]
}

func (c *compiler) nodes(nodes []*Node) error {
	c.scopes = append(c.scopes, map[string]bool{})
	defer func() { c.scopes = c.scopes[:len(c.scopes)-1] }()
	for _, n := range nodes {
		if n.Kind == TagSnippet {
			c.declare(n.Expr)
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
	err := c.nodes(nodes)
	c.line("}")
	return err
}

func (c *compiler) node(n *Node) error {
	switch n.Kind {
	case "text":
		c.line("__o += " + js(n.Text) + ";")
	case "hole":
		if !n.Name {
			if err := c.reads("{{"+n.Text+"}}", n.Text, nil); err != nil {
				return err
			}
			c.check("{{"+n.Text+"}}", "("+n.Text+")", true)
			c.guard("{{"+n.Text+"}}", "__o += __s(await ("+n.Text+"));")
			return nil
		}
		v, err := c.name(n.Text, "{{"+n.Text+"}}")
		if err != nil {
			return err
		}
		c.line("__o += " + v + ";")
	case "script":
		return c.script(n)
	case TagConst:
		lhs, rhs := n.Text, ""
		if eq := firstTopLevel(lhs, "="); eq >= 0 {
			lhs, rhs = lhs[:eq], lhs[eq+1:]
		}
		if err := c.reads("{@const "+n.Text+"}", rhs, nil); err != nil {
			return err
		}
		c.check("{@const "+n.Text+"}", "{ const "+n.Text+"; }", true)
		c.line("const " + n.Text + ";")
		c.declare(identifiers(lhs)...)
	case TagRender:
		if err := c.reads("{@render "+n.Text+"}", n.Text, nil); err != nil {
			return err
		}
		c.check("{@render "+n.Text+"}", "("+n.Text+")", true)
		c.guard("{@render "+n.Text+"}", "__o += __s(await ("+n.Text+"));")
	case TagIf:
		for i, br := range n.Branches {
			if br.Cond != "" {
				what := "{#if " + br.Cond + "}"
				if i > 0 {
					what = "{:else if " + br.Cond + "}"
				}
				if err := c.reads(what, br.Cond, nil); err != nil {
					return err
				}
			}
			switch {
			case i == 0:
				c.check("{#if "+br.Cond+"}", "("+br.Cond+")", true)
				c.b.WriteString("if (" + br.Cond + ") ")
			case br.Cond != "":
				c.check("{:else if "+br.Cond+"}", "("+br.Cond+")", true)
				c.b.WriteString("else if (" + br.Cond + ") ")
			default:
				c.b.WriteString("else ")
			}
			if err := c.block(br.Body); err != nil {
				return err
			}
		}
	case TagEach:
		what := "{#each " + n.Expr + " as " + n.As + "}"
		if err := c.reads(what, n.Expr, nil); err != nil {
			return err
		}
		c.check(what, "("+n.Expr+")", true)
		c.check(what, "{ const "+n.As+" = 0; }", false)
		c.line("{ const __a = __list(" + n.Expr + ");")
		c.line("if (__a.length > 0) for (let __i = 0; __i < __a.length; __i++) {")
		c.scopes = append(c.scopes, map[string]bool{})
		c.line("const " + n.As + " = __a[__i];")
		c.declare(identifiers(n.As)...)
		if n.At != "" {
			c.line("const " + n.At + " = __i;")
			c.declare(n.At)
		}
		err := c.nodes(n.Body)
		c.scopes = c.scopes[:len(c.scopes)-1]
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
		c.check("{#snippet "+n.Expr+"("+n.As+")}", "(async function "+n.Expr+"("+n.As+") {})", false)
		c.line("async function " + n.Expr + "(" + n.As + ") {")
		c.line(`let __o = "";`)
		c.scopes = append(c.scopes, map[string]bool{})
		for _, p := range topLevelParts(n.As, ",") {
			if eq := firstTopLevel(p, "="); eq >= 0 {
				p = p[:eq]
			}
			c.declare(identifiers(p)...)
		}
		err := c.nodes(n.Body)
		c.scopes = c.scopes[:len(c.scopes)-1]
		if err != nil {
			return err
		}
		c.line("return __o;")
		c.line("}")
	}
	return nil
}

func (c *compiler) name(name, what string) (string, error) {
	switch {
	case c.local(name):
		return "__s(" + name + ")", nil
	case c.t.ArgByName(name) != nil:
		return "__s(__raw[" + js(name) + "])", nil
	case IsBuiltin(name):
		return "__s(vars[" + js(name) + "])", nil
	}
	if why, ok := c.unshared[name]; ok {
		return "", fmt.Errorf("%s: %s", what, why)
	}
	return "", fmt.Errorf("%s: no argument, built-in variable or name defined before it is called %s", what, name)
}

func (c *compiler) reads(what, code string, skip map[string]bool) error {
	if len(c.unshared) == 0 {
		return nil
	}
	own := boundNames(code)
	for _, id := range readNames(code) {
		why, ok := c.unshared[id]
		if !ok || skip[id] || own[id] || c.local(id) || c.t.ArgByName(id) != nil || IsBuiltin(id) {
			continue
		}
		return fmt.Errorf("%s: %s", what, why)
	}
	return nil
}

func (c *compiler) script(n *Node) error {
	nl := strconv.FormatBool(n.NL)
	what := fmt.Sprintf("block %d", len(c.scriptChecks())+1)
	fn := needsFunction(n.Text)
	decls := declarations(n.Text)
	if err := c.reads(what, n.Text, nil); err != nil {
		return err
	}
	if n.Run {
		for _, d := range decls {
			switch {
			case c.scripts[d.name]:
			case fn:
				c.unshared[d.name] = fmt.Sprintf("%s awaits or returns, so it runs as a function and its %s %s is its own; set globalThis.%s = … in it to share it", what, d.kind, d.name, d.name)
			case d.kind != "var" && d.kind != "function":
				c.unshared[d.name] = fmt.Sprintf("%s defines %s with %s, which only that block sees; define it with var, or set globalThis.%s = …", what, d.name, d.kind, d.name)
			}
		}
	}
	if fn {
		c.check(what, "(async () => {\n"+n.Text+"\n})", false)
	} else {
		c.check(what, n.Text, false)
	}
	switch {
	case n.Run && fn:
		c.guard(what, "await (0, eval)("+js("(async () => {\n"+n.Text+"\n})()")+");")
	case n.Run:
		c.guard(what, "(0, eval)("+js(n.Text)+");")
	case fn:
		c.guard(what, "__o += __val(await (async () => {\n"+n.Text+"\n})(), "+nl+");")
	default:
		c.guard(what, "__o += __val(eval("+js(n.Text)+"), "+nl+");")
	}
	return nil
}

func (c *compiler) guard(what, stmt string) {
	c.line("try { " + stmt + " } catch (__e) { if (__e instanceof Error) __e.message = " + js(what+": ") + " + __e.message; throw __e; }")
}

func (c *compiler) scriptChecks() []JSCheck {
	var out []JSCheck
	for _, ch := range c.checks {
		if strings.HasPrefix(ch.What, "block ") {
			out = append(out, ch)
		}
	}
	return out
}

// NeedsFunction reports whether a script returns or awaits at top level.
func NeedsFunction(code string) bool { return needsFunction(code) }

func needsFunction(code string) bool {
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
			if (word == "return" || word == "await") && !strings.HasSuffix(strings.TrimRight(s[:i], " \t\n"), ".") && !inFunction() {
				return true
			}
			i = j - 1
		}
	}
	return false
}

var blockWords = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "with": true, "await": true}

func bodyBrace(before string) bool {
	before = strings.TrimRight(before, " \t\n")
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
				head := strings.TrimRight(before[:k], " \t\n")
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
			arg = c.t.ArgByName(n.Expr)
		}
	} else {
		if err := c.reads(what, n.Expr, nil); err != nil {
			return err
		}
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
	c.line("{ const __v = " + value + ", __n = __num(__v);")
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
	identifierRe = regexp.MustCompile(`[A-Za-z_$][\w$]*`)
	jsNameRe     = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
	scriptVarRe  = regexp.MustCompile(`\b(?:var|function)\s+([A-Za-z_$][\w$]*)|\bglobalThis\.([A-Za-z_$][\w$]*)\s*=`)
)

func jsName(name string) bool { return jsNameRe.MatchString(name) && !reserved[name] }

var reserved = map[string]bool{}

func init() {
	for w := range strings.FieldsSeq("break case catch class const continue debugger default delete do else enum export extends false finally for function if import in instanceof new null return super switch this throw true try typeof var void while with yield let static implements interface package private protected public await async arguments eval undefined NaN Infinity args vars mako") {
		reserved[w] = true
	}
}

func identifiers(pattern string) []string {
	var out []string
	for _, m := range identifierRe.FindAllStringIndex(pattern, -1) {
		rest := strings.TrimLeft(pattern[m[1]:], " \t")
		if strings.HasPrefix(rest, ":") {
			continue
		}
		out = append(out, pattern[m[0]:m[1]])
	}
	return out
}

func scriptNames(nodes []*Node) map[string]bool {
	out := map[string]bool{}
	var walk func([]*Node)
	walk = func(ns []*Node) {
		for _, n := range ns {
			if n.Kind == "script" && n.Run {
				fn := needsFunction(n.Text)
				for _, m := range scriptVarRe.FindAllStringSubmatch(codeOnly(n.Text), -1) {
					if m[2] != "" || !fn {
						out[m[1]+m[2]] = true
					}
				}
			}
			for _, b := range n.Branches {
				walk(b.Body)
			}
			for _, a := range n.Arms {
				walk(a.Body)
			}
			walk(n.Body)
			walk(n.Empty)
		}
	}
	walk(nodes)
	return out
}

func hasRunScript(nodes []*Node) bool {
	found := false
	WalkNodes(nodes, func(n *Node) { found = found || n.Kind == "script" && n.Run })
	return found
}

type decl struct{ name, kind string }

var declRe = regexp.MustCompile(`\b(var|let|const|function|class)\b\s*\*?\s*([A-Za-z_$][\w$]*|\{[^{}]*\}|\[[^\[\]]*\])`)

func declarations(code string) []decl {
	var out []decl
	for _, m := range declRe.FindAllStringSubmatch(codeOnly(code), -1) {
		names := []string{m[2]}
		if m[2][0] == '{' || m[2][0] == '[' {
			names = identifiers(strings.Trim(m[2], "{}[]"))
		}
		for _, n := range names {
			if !reserved[n] {
				out = append(out, decl{n, m[1]})
			}
		}
	}
	return out
}

var (
	arrowParam   = regexp.MustCompile(`([A-Za-z_$][\w$]*)\s*=>`)
	arrowParams  = regexp.MustCompile(`\(([^()]*)\)\s*=>`)
	headedParams = regexp.MustCompile(`\b(?:function\b\s*\*?\s*[\w$]*|catch)\s*\(([^()]*)\)`)
)

func boundNames(code string) map[string]bool {
	s := codeOnly(code)
	out := map[string]bool{}
	for _, d := range declarations(s) {
		out[d.name] = true
	}
	for _, m := range arrowParam.FindAllStringSubmatch(s, -1) {
		out[m[1]] = true
	}
	for _, re := range []*regexp.Regexp{arrowParams, headedParams} {
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			for _, p := range topLevelParts(m[1], ",") {
				if eq := firstTopLevel(p, "="); eq >= 0 {
					p = p[:eq]
				}
				for _, id := range identifiers(p) {
					out[id] = true
				}
			}
		}
	}
	return out
}

func readNames(code string) []string {
	s := codeOnly(code)
	var out []string
	for _, m := range identifierRe.FindAllStringIndex(s, -1) {
		before := strings.TrimRight(s[:m[0]], " \t\n")
		after := strings.TrimLeft(s[m[1]:], " \t\n")
		switch {
		case m[0] > 0 && s[m[0]-1] >= '0' && s[m[0]-1] <= '9':
			continue
		case strings.HasSuffix(before, ".") && !strings.HasSuffix(before, "..."):
			continue
		case (strings.HasSuffix(before, "{") || strings.HasSuffix(before, ",")) && strings.HasPrefix(after, ":"):
			continue
		}
		out = append(out, s[m[0]:m[1]])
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
				end = len(b) - i - 2
			}
			blank(i, i+2+end+2)
			i += 2 + end + 1
		case c == '\'' || c == '"':
			j := i + 1
			for ; j < len(b) && b[j] != c && b[j] != '\n'; j++ {
				if b[j] == '\\' {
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
// snippets and their parameters, and what its scripts define; for an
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
	set := scriptNames(nodes)
	var walk func([]*Node)
	walk = func(ns []*Node) {
		for _, n := range ns {
			switch n.Kind {
			case TagEach:
				for _, id := range identifiers(n.As) {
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
				for _, id := range identifiers(lhs) {
					set[id] = true
				}
			case TagSnippet:
				set[n.Expr] = true
				for _, p := range topLevelParts(n.As, ",") {
					if eq := firstTopLevel(p, "="); eq >= 0 {
						p = p[:eq]
					}
					for _, id := range identifiers(p) {
						set[id] = true
					}
				}
			}
			for _, b := range n.Branches {
				walk(b.Body)
			}
			for _, a := range n.Arms {
				walk(a.Body)
			}
			walk(n.Body)
			walk(n.Empty)
		}
	}
	walk(nodes)
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Plain reports whether nodes are text and known variable names alone, which
// need no JavaScript runtime to fill in.
func Plain(nodes []*Node, t *Template) bool {
	for _, n := range nodes {
		if n.Kind != "text" && (n.Kind != "hole" || !n.Name || (t.ArgByName(n.Text) == nil && !IsBuiltin(n.Text))) {
			return false
		}
	}
	return true
}
