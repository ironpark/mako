package spec

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/ggrep/regexp"
	mpspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

// forbiddenPureIdents lists host, I/O, network, module, timer, and dynamic code
// execution identifiers that are statically rejected in instruction templates.
// Note: "os" is intentionally NOT forbidden here because it is one of the 14
// read-only instruction Context string variables ("darwin", "linux", "windows");
// any QuickJS globalThis.os module is stripped before evaluation.
var forbiddenPureIdents = map[string]bool{
	"mako":           true,
	"fetch":          true,
	"XMLHttpRequest": true,
	"WebSocket":      true,
	"EventSource":    true,
	"require":        true,
	"import":         true,
	"process":        true,
	"Deno":           true,
	"Bun":            true,
	"setTimeout":     true,
	"clearTimeout":   true,
	"setInterval":    true,
	"clearInterval":  true,
	"setImmediate":   true,
	"queueMicrotask": true,
	"std":            true,
	"eval":           true,
	"Function":       true,
	"AsyncFunction":  true,
}

var compilerInternalNames = map[string]bool{
	"__o":           true,
	"__where":       true,
	"__prevWhere":   true,
	"__ctx":         true,
	"__use":         true,
	"__e":           true,
	"__s":           true,
	"__val":         true,
	"__num":         true,
	"__list":        true,
	"__a":           true,
	"__i":           true,
	"__v":           true,
	"__n":           true,
	"__k":           true,
	"__tagged":      true,
	"__tagErr":      true,
	"__makoInstCtx": true,
	"__makoInstUse": true,
}

var pureRangeWord = regexp.MustCompile(`^(-?\d+(?:\.\d+)?)?\.\.(=)?(-?\d+(?:\.\d+)?)?$`)

// JSCheck is an individual JS expression or declaration snippet validated by
// QuickJS during full Parse.
type JSCheck struct {
	What string
	Code string
}

// CompiledProgram holds a compiled synchronous pure-JS template IIFE and its
// syntax check snippets.
type CompiledProgram struct {
	Program string
	Checks  []JSCheck
}

type scopeFrame struct {
	bindings   map[string]string // name -> source description
	fnBoundary bool
}

type pureCompiler struct {
	b         strings.Builder
	scopes    []scopeFrame
	checks    []JSCheck
	isPartial bool
}

const purePrelude = `"use strict";
(() => {
const __ctx = globalThis.__makoInstCtx;
const __use = globalThis.__makoInstUse;
delete globalThis.__makoInstCtx;
delete globalThis.__makoInstUse;
for (const __k of ["mako","fetch","XMLHttpRequest","WebSocket","EventSource","require","process","Deno","Bun","setTimeout","clearTimeout","setInterval","clearInterval","setImmediate","queueMicrotask","os","std","eval"]) {
  try { delete globalThis[__k]; } catch {}
}
const __s = v => v === undefined || v === null ? "" : typeof v === "string" ? v : typeof v === "object" ? JSON.stringify(v) : String(v);
const __val = (v, nl) => { const s = __s(v); return s !== "" && nl ? s + "\n" : s; };
const __num = v => v.trim() === "" ? NaN : Number(v);
const __list = v => v == null ? [] : typeof v === "number" ? Array.from({length: v}, (_, i) => i) : Array.from(v);
const __tagged = new WeakSet();
const __tagErr = (__e, w) => { if (w && __e instanceof Error && !__tagged.has(__e)) { __tagged.add(__e); if (!__e.message.startsWith(w + ": ")) __e.message = w + ": " + __e.message; } return __e; };
`

// IsPlainNodes reports whether nodes consist solely of literal text, simple
// known context variable placeholders ({{var}}), and argument-free {@use name}
// inclusions, which can execute in pure Go without QuickJS.
func IsPlainNodes(nodes []*mpspec.Node) bool {
	for _, n := range nodes {
		switch n.Kind {
		case "text":
		case "hole":
			if !n.Name || !IsContextVar(n.Text) {
				return false
			}
		case mpspec.TagUse:
			if len(n.UseArgs) > 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// CompilePure statically validates purity and compiles nodes into a synchronous,
// host-free JavaScript IIFE program. extraVars lists optional {@use} argument
// keys bound in the top scope when rendering a partial.
func CompilePure(nodes []*mpspec.Node, isPartial bool, extraVars []string) (*CompiledProgram, error) {
	c := &pureCompiler{
		scopes: []scopeFrame{
			{bindings: map[string]string{}, fnBoundary: true},
		},
		isPartial: isPartial,
	}
	c.line(`let __o = "";`)
	c.line(`let __where = "";`)
	c.line(`try {`)
	for _, name := range ContextVarNames {
		c.line(fmt.Sprintf("const %s = __ctx[%s];", name, jsQuote(name)))
		c.scopes[0].bindings[name] = "context variable"
	}
	for _, name := range extraVars {
		if IsContextVar(name) {
			continue
		}
		if !mpspec.IsJSIdent(name) || mpspec.IsJSReserved(name) {
			return nil, fmt.Errorf("{@use} argument %q is not a valid identifier", name)
		}
		if err := c.declareBinding(name, "{@use} argument"); err != nil {
			return nil, err
		}
		c.line(fmt.Sprintf("const %s = __ctx[%s];", name, jsQuote(name)))
	}
	if err := c.compileNodes(nodes, false); err != nil {
		return nil, err
	}
	c.line(`return __o;`)
	c.line(`} catch (__e) {`)
	c.line(`throw __tagErr(__e, __where);`)
	c.line(`}`)
	return &CompiledProgram{
		Program: purePrelude + c.b.String() + "})()",
		Checks:  c.checks,
	}, nil
}

func (c *pureCompiler) line(s string) { c.b.WriteString(s + "\n") }

func (c *pureCompiler) check(what, code string) {
	c.checks = append(c.checks, JSCheck{What: what, Code: code})
}

func (c *pureCompiler) pushScope(fnBoundary bool) {
	c.scopes = append(c.scopes, scopeFrame{bindings: map[string]string{}, fnBoundary: fnBoundary})
}

func (c *pureCompiler) popScope() {
	c.scopes = c.scopes[:len(c.scopes)-1]
}

func (c *pureCompiler) declareBinding(name, what string) error {
	if forbiddenPureIdents[name] {
		return fmt.Errorf("%s: %q is forbidden in pure instruction templates", what, name)
	}
	if compilerInternalNames[name] {
		return fmt.Errorf("%s: cannot declare reserved internal name %q", what, name)
	}
	cur := &c.scopes[len(c.scopes)-1]
	if prev, exists := cur.bindings[name]; exists {
		return fmt.Errorf("%s: cannot redeclare %q (already declared in %s)", what, name, prev)
	}
	cur.bindings[name] = what
	return nil
}

func (c *pureCompiler) isBound(name string) bool {
	for _, f := range slices.Backward(c.scopes) {
		if _, ok := f.bindings[name]; ok {
			return true
		}
	}
	return false
}

func (c *pureCompiler) compileNodes(nodes []*mpspec.Node, newScope bool) error {
	if newScope {
		c.pushScope(false)
		defer c.popScope()
	}
	for _, n := range nodes {
		if n.Kind == mpspec.TagSnippet {
			if err := c.declareBinding(n.Expr, "{#snippet "+n.Expr+"("+n.As+")}"); err != nil {
				return err
			}
		}
	}
	for _, n := range nodes {
		if err := c.compileNode(n); err != nil {
			return err
		}
	}
	return nil
}

func (c *pureCompiler) block(nodes []*mpspec.Node) error {
	c.line("{")
	err := c.compileNodes(nodes, true)
	c.line("}")
	return err
}

func (c *pureCompiler) compileNode(n *mpspec.Node) error {
	switch n.Kind {
	case "text":
		c.line("__o += " + jsQuote(n.Text) + ";")
		return nil

	case "script":
		return fmt.Errorf("JavaScript/TypeScript fenced blocks are not allowed in instructions (use {#raw}...{/raw} for literal code examples)")

	case "hole":
		what := "{{" + n.Text + "}}"
		if err := checkPureExpr(what, n.Text); err != nil {
			return err
		}
		if n.Name {
			if err := c.checkSimpleName(n.Text, what); err != nil {
				return err
			}
			c.line("__o += __s(" + n.Text + ");")
			return nil
		}
		c.check(what, "("+n.Text+")")
		c.line("__where = " + jsQuote(what) + ";")
		c.line("__o += __s((" + n.Text + "));")
		c.line(`__where = "";`)
		return nil

	case mpspec.TagConst:
		what := "{@const " + n.Text + "}"
		if err := checkPureExpr(what, n.Text); err != nil {
			return err
		}
		lhs := n.Text
		if eq := firstTopLevelEq(lhs); eq >= 0 {
			lhs = lhs[:eq]
		}
		c.check(what, "{ const "+n.Text+"; }")
		for _, id := range mpspec.ExtractBindingIdents(mpspec.LexJS(lhs)) {
			if err := c.declareBinding(id, what); err != nil {
				return err
			}
		}
		c.line("__where = " + jsQuote(what) + ";")
		c.line("const " + n.Text + ";")
		c.line(`__where = "";`)
		return nil

	case mpspec.TagRender:
		what := "{@render " + n.Text + "}"
		if err := checkPureExpr(what, n.Text); err != nil {
			return err
		}
		c.check(what, "("+n.Text+")")
		c.line("__where = " + jsQuote(what) + ";")
		nl := "false"
		if n.NL {
			nl = "true"
		}
		c.line("__o += __val((" + n.Text + "), " + nl + ");")
		c.line(`__where = "";`)
		return nil

	case mpspec.TagUse:
		what := "{@use " + n.Expr + "}"
		if !ValidName(n.Expr) {
			return fmt.Errorf("%s: invalid instruction name %q", what, n.Expr)
		}
		parts := make([]string, 0, len(n.UseArgs))
		for _, ua := range n.UseArgs {
			expr := strings.TrimSpace(ua.Expr)
			if err := checkPureExpr(what, expr); err != nil {
				return err
			}
			if mpspec.IsName(expr) && !isJSLiteralName(expr) {
				if err := c.checkSimpleName(expr, what); err != nil {
					return err
				}
			}
			jsExpr := "(" + expr + ")"
			c.check(what, jsExpr)
			parts = append(parts, jsQuote(ua.Key)+": "+jsExpr)
		}
		obj := "{}"
		if len(parts) > 0 {
			obj = "{ " + strings.Join(parts, ", ") + " }"
		}
		nl := "false"
		if n.NL {
			nl = "true"
		}
		c.line("__where = " + jsQuote(what) + ";")
		c.line("__o += __val(__use(" + jsQuote(n.Expr) + ", JSON.stringify(" + obj + ")), " + nl + ");")
		c.line(`__where = "";`)
		return nil

	case mpspec.TagIf:
		for i, br := range n.Branches {
			switch {
			case i == 0:
				what := "{#if " + br.Cond + "}"
				if err := checkPureExpr(what, br.Cond); err != nil {
					return err
				}
				c.check(what, "("+br.Cond+")")
				c.line("__where = " + jsQuote(what) + ";")
				c.b.WriteString("if (" + br.Cond + ") {\n__where = \"\";\n")
				if err := c.compileNodes(br.Body, true); err != nil {
					return err
				}
				c.line("}")
			case br.Cond != "":
				what := "{:else if " + br.Cond + "}"
				if err := checkPureExpr(what, br.Cond); err != nil {
					return err
				}
				c.check(what, "("+br.Cond+")")
				c.b.WriteString("else if ((__where = " + jsQuote(what) + ", (" + br.Cond + "))) {\n__where = \"\";\n")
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
		return nil

	case mpspec.TagEach:
		what := "{#each " + n.Expr + " as " + n.As + "}"
		if err := checkPureExpr(what, n.Expr); err != nil {
			return err
		}
		if err := checkPureExpr(what, n.As); err != nil {
			return err
		}
		if n.At != "" {
			if err := checkPureExpr(what, n.At); err != nil {
				return err
			}
		}
		c.check(what, "("+n.Expr+")")
		c.check(what, "{ const "+n.As+" = 0; }")
		c.line("{")
		c.line("__where = " + jsQuote(what) + ";")
		c.line("const __a = __list(" + n.Expr + ");")
		c.line(`__where = "";`)
		c.line("if (__a.length > 0) for (let __i = 0; __i < __a.length; __i++) {")
		c.pushScope(false)
		c.line("__where = " + jsQuote(what) + ";")
		c.line("const " + n.As + " = __a[__i];")
		for _, id := range mpspec.ExtractBindingIdents(mpspec.LexJS(n.As)) {
			if err := c.declareBinding(id, what); err != nil {
				c.popScope()
				return err
			}
		}
		if n.At != "" {
			c.line("const " + n.At + " = __i;")
			if err := c.declareBinding(n.At, what); err != nil {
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
		return nil

	case mpspec.TagMatch:
		return c.compileMatch(n)

	case mpspec.TagSnippet:
		what := "{#snippet " + n.Expr + "(" + n.As + ")}"
		if err := checkPureExpr(what, n.As); err != nil {
			return err
		}
		c.check(what, "(function "+n.Expr+"("+n.As+") {})")
		c.line("function " + n.Expr + "(" + n.As + ") {")
		c.line(`const __prevWhere = __where;`)
		c.line(`let __o = "";`)
		c.line(`try {`)
		c.pushScope(true)
		for _, id := range mpspec.ExtractBindingIdents(mpspec.LexJS(n.As)) {
			if err := c.declareBinding(id, what); err != nil {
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
		return nil
	}
	return fmt.Errorf("unsupported template node kind %q", n.Kind)
}

func (c *pureCompiler) compileMatch(n *mpspec.Node) error {
	what := "{#match " + n.Expr + "}"
	if err := checkPureExpr(what, n.Expr); err != nil {
		return err
	}
	if mpspec.IsName(n.Expr) && !isJSLiteralName(n.Expr) {
		if err := c.checkSimpleName(n.Expr, what); err != nil {
			return err
		}
	} else {
		c.check(what, "("+n.Expr+")")
	}
	var covered []string
	for _, a := range n.Arms {
		covered = append(covered, a.Patterns...)
	}
	if !slices.Contains(covered, "_") {
		if !(slices.Contains(covered, "true") && slices.Contains(covered, "false")) {
			return fmt.Errorf("%s: not every value is matched; add {:else} for the rest", what)
		}
	}
	c.line("{")
	c.line("__where = " + jsQuote(what) + ";")
	c.line("const __v = __s((" + n.Expr + ")), __n = __num(__v);")
	c.line(`__where = "";`)
	for i, a := range n.Arms {
		preds := make([]string, len(a.Patterns))
		for j, p := range a.Patterns {
			preds[j] = matchPatternJS(p)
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

func (c *pureCompiler) checkSimpleName(name, what string) error {
	if forbiddenPureIdents[name] {
		return fmt.Errorf("%s: %q is forbidden in pure instruction templates", what, name)
	}
	if compilerInternalNames[name] {
		return fmt.Errorf("%s: reserved internal name %q", what, name)
	}
	if c.isBound(name) || isJSLiteralName(name) {
		return nil
	}
	if c.isPartial {
		// Partials may reference arguments supplied by a caller's {@use _partial key=val}.
		return nil
	}
	return fmt.Errorf("%s: unknown variable %q", what, name)
}

// checkPureExpr lexes expr and rejects forbidden host/I/O/async constructs
// statically before any QuickJS compilation or execution occurs.
func checkPureExpr(what, expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	toks, err := mpspec.LexJSWithErrors(expr)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	for i, tok := range toks {
		switch tok.Kind {
		case mpspec.JSTokIdent:
			if tok.Text == "await" || tok.Text == "import" {
				return fmt.Errorf("%s: %q is not allowed in pure instruction templates", what, tok.Text)
			}
			// Reject direct property access to forbidden host globals such as globalThis.mako.
			if i >= 2 && toks[i-1].Kind == mpspec.JSTokPunct && (toks[i-1].Text == "." || toks[i-1].Text == "?.") &&
				toks[i-2].Kind == mpspec.JSTokIdent && toks[i-2].Text == "globalThis" {
				if forbiddenPureIdents[tok.Text] || tok.Text == "os" {
					return fmt.Errorf("%s: globalThis.%s is forbidden in pure instruction templates", what, tok.Text)
				}
			}
		case mpspec.JSTokLiteral:
			// Reject obvious bracket access like globalThis["mako"] / globalThis['fetch'].
			if i >= 2 && toks[i-1].Kind == mpspec.JSTokPunct && toks[i-1].Text == "[" &&
				toks[i-2].Kind == mpspec.JSTokIdent && toks[i-2].Text == "globalThis" {
				unq := unquoteSimpleJSString(tok.Text)
				if forbiddenPureIdents[unq] || unq == "os" {
					return fmt.Errorf("%s: globalThis[%q] is forbidden in pure instruction templates", what, unq)
				}
			}
		}
	}
	for _, id := range mpspec.FreeJSIdentifiers(toks) {
		if forbiddenPureIdents[id] {
			return fmt.Errorf("%s: %q is forbidden in pure instruction templates", what, id)
		}
		if compilerInternalNames[id] {
			return fmt.Errorf("%s: reserved internal name %q", what, id)
		}
	}
	return nil
}

func unquoteSimpleJSString(lit string) string {
	if len(lit) < 2 {
		return ""
	}
	q := lit[0]
	if (q == '"' || q == '\'' || q == '`') && lit[len(lit)-1] == q {
		return lit[1 : len(lit)-1]
	}
	return ""
}

func isJSLiteralName(s string) bool {
	switch s {
	case "true", "false", "null", "undefined", "NaN", "Infinity":
		return true
	}
	return false
}

func matchPatternJS(p string) string {
	switch {
	case p == "_":
		return "true"
	case len(p) >= 2 && p[0] == '"':
		return "__v === " + jsQuote(p[1:len(p)-1])
	}
	if m := pureRangeWord.FindStringSubmatch(p); m != nil {
		test := []string{"!isNaN(__n)"}
		if m[1] != "" {
			test = append(test, "__n >= "+m[1])
		}
		if m[3] != "" {
			op := "<"
			if m[2] == "=" {
				op = "<="
			}
			test = append(test, "__n "+op+" "+m[3])
		}
		return "(" + strings.Join(test, " && ") + ")"
	}
	return "__v === " + jsQuote(p)
}

func jsQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func firstTopLevelEq(s string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case c == '=' && depth == 0:
			if (i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>')) ||
				(i > 0 && strings.IndexByte("=!<>", s[i-1]) >= 0) {
				continue
			}
			return i
		}
	}
	return -1
}
