package spec

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// JSTokKind classifies tokens produced by LexJS.
type JSTokKind int

const (
	JSTokIdent   JSTokKind = iota // identifier or keyword
	JSTokPunct                    // operator or punctuator (including `${`)
	JSTokLiteral                  // string, number, regex, or template literal chunk
)

// JSToken is a single JavaScript/TypeScript token with byte offsets into the
// source string.
type JSToken struct {
	Kind          JSTokKind
	Start, End    int
	Text          string
	NewlineBefore bool
}

// BraceKind classifies an opening `{` (or `${`) token in JavaScript/TypeScript.
type BraceKind int

const (
	BraceBlock    BraceKind = iota // statement block: { ... }, if (...) { ... }, try { ... }
	BraceFunction                  // function, arrow, method, getter, setter, constructor body
	BraceClass                     // class C { ... } body
	BraceObject                    // object literal, destructuring pattern, or TS object type
	BraceTemplate                  // template literal interpolation `${ ... }`
)

// JSDecl is a variable, function, or class binding declared by a JS/TS snippet
// that is visible in its enclosing scope (including hoisted `var` bindings at
// function-nesting depth 0).
type JSDecl struct {
	Name string
	Kind string // "const", "let", "var", "function", "class"
}

var (
	jsKeywords = map[string]bool{}
	jsReserved = map[string]bool{}

	regexAfterKeywords = map[string]bool{
		"return": true, "throw": true, "case": true, "delete": true, "void": true,
		"typeof": true, "in": true, "instanceof": true, "new": true, "of": true,
		"yield": true, "await": true, "do": true, "else": true, "default": true,
	}

	nonStmtStartKeywords = map[string]bool{
		"else": true, "do": true, "return": true, "throw": true, "yield": true,
		"await": true, "typeof": true, "void": true, "delete": true, "new": true,
		"in": true, "of": true, "instanceof": true, "case": true, "const": true,
		"let": true, "var": true, "export": true, "import": true, "extends": true,
		"default": true,
	}

	tsPrefixTypeKeywords = map[string]bool{
		"readonly": true, "keyof": true, "typeof": true, "unique": true,
		"infer": true, "asserts": true, "new": true, "abstract": true,
	}

	tsInfixTypeKeywords = map[string]bool{
		"extends": true, "is": true,
	}
)

func init() {
	const keywords = "break case catch class const continue debugger default delete do else enum export extends false finally for function if import in instanceof new null return super switch this throw true try typeof var void while with yield let static implements interface package private protected public await"
	for w := range strings.FieldsSeq(keywords) {
		jsKeywords[w] = true
		jsReserved[w] = true
	}
	for w := range strings.FieldsSeq("async arguments eval undefined NaN Infinity args vars mako") {
		jsReserved[w] = true
	}
}

// IsJSKeyword reports whether s is a JavaScript keyword or literal keyword.
func IsJSKeyword(s string) bool { return jsKeywords[s] }

// IsJSReserved reports whether s is a JavaScript keyword or reserved runtime/host
// identifier (including args, vars, mako, async, arguments, eval, undefined, NaN, Infinity).
func IsJSReserved(s string) bool { return jsReserved[s] }

// IsJSIdent reports whether s is a syntactically valid ASCII JS identifier
// (regardless of whether it is a keyword).
func IsJSIdent(s string) bool {
	if s == "" {
		return false
	}
	if !isJSIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isJSIdentPart(s[i]) {
			return false
		}
	}
	return true
}

// IsAssignOp reports whether s is a JavaScript assignment operator.
func IsAssignOp(s string) bool {
	switch s {
	case "=", "+=", "-=", "*=", "/=", "%=", "**=", "<<=", ">>=", ">>>=", "&=", "^=", "|=", "&&=", "||=", "??=":
		return true
	default:
		return false
	}
}

// IsPostfixUpdate reports whether toks[opIdx] (`++` or `--`) is a postfix
// update operator attached to a preceding primary/member expression on the same
// line, rather than a prefix update operator continuing into the following
// operand.
func IsPostfixUpdate(toks []JSToken, opIdx int) bool {
	if opIdx <= 0 || opIdx >= len(toks) || toks[opIdx].NewlineBefore {
		return false
	}
	if toks[opIdx].Kind != JSTokPunct || (toks[opIdx].Text != "++" && toks[opIdx].Text != "--") {
		return false
	}
	prev := toks[opIdx-1]
	switch prev.Kind {
	case JSTokIdent:
		if opIdx >= 2 && isDotPunct(toks[opIdx-2]) {
			return true
		}
		return !nonStmtStartKeywords[prev.Text] && prev.Text != "break" && prev.Text != "continue"
	case JSTokPunct:
		return prev.Text == ")" || prev.Text == "]"
	default:
		return false
	}
}

// ContinuesExpr reports whether a newline before toks[currIdx] does not trigger
// automatic semicolon insertion (ASI) in an expression context and instead
// continues the expression from toks[currIdx-1].
func ContinuesExpr(toks []JSToken, currIdx int) bool {
	if currIdx <= 0 || currIdx >= len(toks) {
		return false
	}
	prev, curr := toks[currIdx-1], toks[currIdx]
	if prev.Kind == JSTokPunct {
		switch prev.Text {
		case ";", ")", "]", "}":
		case "++", "--":
			if !IsPostfixUpdate(toks, currIdx-1) {
				return true
			}
		default:
			return true
		}
	}
	if prev.Kind == JSTokIdent && !(currIdx >= 2 && isDotPunct(toks[currIdx-2])) {
		switch prev.Text {
		case "return", "throw", "break", "continue", "yield":
			return false
		default:
			if nonStmtStartKeywords[prev.Text] {
				return true
			}
		}
	}
	if curr.Kind == JSTokPunct {
		if IsAssignOp(curr.Text) {
			return true
		}
		switch curr.Text {
		case ".", "?.", "+", "-", "*", "/", "%", "**", "&&", "||", "??", "?", ":", "(", "[", "==", "===", "!=", "!==", "<", ">", "<=", ">=", "&", "|", "^", "<<", ">>", ">>>", ",":
			return true
		}
	}
	if curr.Kind == JSTokLiteral && strings.HasPrefix(curr.Text, "`") {
		switch prev.Kind {
		case JSTokIdent:
			if currIdx < 2 || !isDotPunct(toks[currIdx-2]) {
				switch prev.Text {
				case "return", "throw", "break", "continue", "yield":
					return false
				}
			}
			return true
		case JSTokPunct:
			if prev.Text == ")" || prev.Text == "]" || prev.Text == "}" {
				return true
			}
		case JSTokLiteral:
			return true
		}
	}
	if curr.Kind == JSTokIdent && (curr.Text == "in" || curr.Text == "instanceof") {
		return true
	}
	return false
}

// IsControlParen reports whether toks[openIdx] is the opening `(` of a
// statement-introducing control-flow construct (`if`, `for`, `for await`,
// `while`, `with`).
func IsControlParen(toks []JSToken, openIdx int) bool {
	if openIdx <= 0 || openIdx >= len(toks) || toks[openIdx].Kind != JSTokPunct || toks[openIdx].Text != "(" {
		return false
	}
	prev := toks[openIdx-1]
	if prev.Kind != JSTokIdent {
		return false
	}
	if openIdx >= 2 && isDotPunct(toks[openIdx-2]) {
		return false
	}
	switch prev.Text {
	case "if", "for", "while", "with":
		return true
	case "await":
		return openIdx >= 2 &&
			toks[openIdx-2].Kind == JSTokIdent && toks[openIdx-2].Text == "for" &&
			(openIdx < 3 || !isDotPunct(toks[openIdx-3]))
	default:
		return false
	}
}

func isBlockHeaderParen(toks []JSToken, openIdx int) bool {
	if IsControlParen(toks, openIdx) {
		return true
	}
	if openIdx <= 0 || openIdx >= len(toks) || toks[openIdx].Kind != JSTokPunct || toks[openIdx].Text != "(" {
		return false
	}
	prev := toks[openIdx-1]
	if prev.Kind != JSTokIdent {
		return false
	}
	if openIdx >= 2 && isDotPunct(toks[openIdx-2]) {
		return false
	}
	return prev.Text == "switch" || prev.Text == "catch"
}

func isDotPunct(t JSToken) bool {
	return t.Kind == JSTokPunct && (t.Text == "." || t.Text == "?.")
}

// LexJS tokenizes JavaScript/TypeScript source into tokens, ignoring comments
// and whitespace while distinguishing regex literals from division and tracking
// nested template literal interpolations.
func LexJS(src string) []JSToken {
	toks, _ := LexJSWithErrors(src)
	return toks
}

// ValidateJSDelimiters checks that src has no unclosed strings, template
// literals, block comments, or unbalanced/mismatched `()`, `[]`, `{}`, `${}`
// delimiters.
func ValidateJSDelimiters(src string) error {
	_, err := LexJSWithErrors(src)
	return err
}

type lexDelimKind int

const (
	lexDelimParen lexDelimKind = iota
	lexDelimBracket
	lexDelimBrace
	lexDelimTemplate
)

type lexDelim struct {
	kind      lexDelimKind
	control   bool // for '(': if/for/while/with/for await
	blockHead bool // for '(': control or switch/catch
	stmtBlock bool // for '{': statement/function-decl/class-decl block (allows regex after '}')
}

func (k lexDelimKind) closeChar() string {
	switch k {
	case lexDelimParen:
		return ")"
	case lexDelimBracket:
		return "]"
	case lexDelimBrace, lexDelimTemplate:
		return "}"
	default:
		return ""
	}
}

func (k lexDelimKind) openName() string {
	switch k {
	case lexDelimParen:
		return "'('"
	case lexDelimBracket:
		return "'['"
	case lexDelimBrace:
		return "'{'"
	case lexDelimTemplate:
		return "template literal"
	default:
		return "delimiter"
	}
}

// LexJSWithErrors tokenizes JavaScript/TypeScript source and returns the first
// lexical or delimiter balance error encountered (unclosed string, unclosed
// template literal, unclosed block comment, or unbalanced/mismatched delimiters).
func LexJSWithErrors(src string) ([]JSToken, error) {
	var tokens []JSToken
	var stack []lexDelim
	var firstErr error
	setErr := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}

	newline := false
	lastClosedControlParen := false
	lastClosedBlockHeadParen := false
	lastClosedStmtBlock := false

	scanTemplateChunk := func(start int, afterDollarBrace bool) (end int, openedExpr bool, closed bool) {
		i := start
		for i < len(src) {
			c := src[i]
			if c == '\\' {
				if i+1 >= len(src) {
					return len(src), false, false
				}
				if src[i+1] == '\r' && i+2 < len(src) && src[i+2] == '\n' {
					i += 3
				} else {
					i += 2
				}
				continue
			}
			if c == '`' {
				return i + 1, false, true
			}
			if c == '$' && i+1 < len(src) && src[i+1] == '{' {
				return i, true, false
			}
			i++
		}
		_ = afterDollarBrace
		return len(src), false, false
	}

	canStartRegex := func() bool {
		if len(tokens) == 0 {
			return true
		}
		prev := tokens[len(tokens)-1]
		switch prev.Kind {
		case JSTokPunct:
			switch prev.Text {
			case ")":
				return lastClosedControlParen
			case "}":
				return lastClosedStmtBlock
			case "]", "++", "--", ".", "?.":
				return false
			default:
				return true
			}
		case JSTokIdent:
			if len(tokens) >= 2 && isDotPunct(tokens[len(tokens)-2]) {
				return false
			}
			return regexAfterKeywords[prev.Text]
		default:
			return false
		}
	}

	isOpeningStmtBlock := func() bool {
		if len(stack) > 0 {
			top := stack[len(stack)-1]
			if top.kind == lexDelimParen || top.kind == lexDelimBracket || top.kind == lexDelimTemplate {
				return false
			}
		}
		if len(tokens) == 0 {
			return true
		}
		prev := tokens[len(tokens)-1]
		switch prev.Kind {
		case JSTokPunct:
			switch prev.Text {
			case ";":
				return true
			case "}":
				return lastClosedStmtBlock || newline
			case ")":
				return lastClosedBlockHeadParen || newline || isDeclHeaderBeforeOpenBrace(tokens)
			case ":":
				// Label or switch case/default vs object literal or ternary.
				return isSwitchOrLabelColon(tokens, stack)
			default:
				return false
			}
		case JSTokIdent:
			switch prev.Text {
			case "else", "try", "finally", "do", "catch":
				return true
			case "return", "throw", "yield", "break", "continue":
				return newline
			default:
				return newline || isClassHeaderBeforeOpenBrace(tokens)
			}
		case JSTokLiteral:
			return newline
		default:
			return false
		}
	}

	for i := 0; i < len(src); {
		c := src[i]
		switch c {
		case ' ', '\t', '\v', '\f':
			i++
			continue
		case '\n':
			newline = true
			i++
			continue
		case '\r':
			newline = true
			if i+1 < len(src) && src[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}

		// Handle non-ASCII whitespace / line terminators (\u00A0, \uFEFF, \u2028, \u2029).
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(src[i:])
			if r == '\u2028' || r == '\u2029' {
				newline = true
				i += sz
				continue
			}
			if unicode.IsSpace(r) || r == '\uFEFF' {
				i += sz
				continue
			}
		}

		// Line comment `//...`
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' && src[i] != '\r' {
				if src[i] >= utf8.RuneSelf {
					r, sz := utf8.DecodeRuneInString(src[i:])
					if r == '\u2028' || r == '\u2029' {
						break
					}
					i += sz
					continue
				}
				i++
			}
			continue
		}

		// Block comment `/*...*/`
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			closed := false
			for i < len(src) {
				if src[i] == '\n' || src[i] == '\r' {
					newline = true
				} else if src[i] >= utf8.RuneSelf {
					r, sz := utf8.DecodeRuneInString(src[i:])
					if r == '\u2028' || r == '\u2029' {
						newline = true
					}
					i += sz
					continue
				}
				if src[i] == '*' && i+1 < len(src) && src[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				setErr(fmt.Errorf("unclosed block comment"))
			}
			continue
		}

		// String literal `'...'` or `"..."`
		if c == '\'' || c == '"' {
			start := i
			quote := c
			i++
			closed := false
			for i < len(src) {
				if src[i] == '\\' {
					if i+1 >= len(src) {
						i = len(src)
						break
					}
					if src[i+1] == '\r' && i+2 < len(src) && src[i+2] == '\n' {
						i += 3
					} else if src[i+1] >= utf8.RuneSelf {
						_, sz := utf8.DecodeRuneInString(src[i+1:])
						i += 1 + sz
					} else {
						i += 2
					}
					continue
				}
				if src[i] == quote {
					i++
					closed = true
					break
				}
				if src[i] == '\n' || src[i] == '\r' {
					break
				}
				i++
			}
			if !closed {
				setErr(fmt.Errorf("unclosed string literal"))
			}
			tokens = append(tokens, JSToken{Kind: JSTokLiteral, Start: start, End: i, Text: src[start:i], NewlineBefore: newline})
			newline = false
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
			continue
		}

		// Template literal `` `...` ``
		if c == '`' {
			start := i
			end, openedExpr, closed := scanTemplateChunk(i+1, false)
			tokens = append(tokens, JSToken{Kind: JSTokLiteral, Start: start, End: end, Text: src[start:end], NewlineBefore: newline})
			newline = false
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
			i = end
			if openedExpr {
				tokens = append(tokens, JSToken{Kind: JSTokPunct, Start: i, End: i + 2, Text: "${"})
				stack = append(stack, lexDelim{kind: lexDelimTemplate})
				i += 2
			} else if !closed {
				setErr(fmt.Errorf("unclosed template literal"))
			}
			continue
		}

		// Template interpolation closing `}`
		if c == '}' && len(stack) > 0 && stack[len(stack)-1].kind == lexDelimTemplate {
			stack = stack[:len(stack)-1]
			tokens = append(tokens, JSToken{Kind: JSTokPunct, Start: i, End: i + 1, Text: "}", NewlineBefore: newline})
			newline = false
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
			i++
			contStart := i
			end, openedExpr, closed := scanTemplateChunk(contStart, true)
			tokens = append(tokens, JSToken{Kind: JSTokLiteral, Start: contStart, End: end, Text: src[contStart:end]})
			i = end
			if openedExpr {
				tokens = append(tokens, JSToken{Kind: JSTokPunct, Start: i, End: i + 2, Text: "${"})
				stack = append(stack, lexDelim{kind: lexDelimTemplate})
				i += 2
			} else if !closed {
				setErr(fmt.Errorf("unclosed template literal"))
			}
			continue
		}

		// Regex literal vs division `/`
		if c == '/' && canStartRegex() {
			if end, ok := scanRegexLiteral(src, i); ok {
				tokens = append(tokens, JSToken{Kind: JSTokLiteral, Start: i, End: end, Text: src[i:end], NewlineBefore: newline})
				newline = false
				lastClosedControlParen = false
				lastClosedBlockHeadParen = false
				lastClosedStmtBlock = false
				i = end
				continue
			}
		}

		// Numeric literal
		if isASCIIDigit(c) || (c == '.' && i+1 < len(src) && isASCIIDigit(src[i+1])) {
			start := i
			i++
			for i < len(src) {
				ch := src[i]
				if isASCIIDigit(ch) || isASCIILetter(ch) || ch == '_' || ch == '.' {
					if (ch == 'e' || ch == 'E') && i+1 < len(src) && (src[i+1] == '+' || src[i+1] == '-') {
						i += 2
						continue
					}
					i++
					continue
				}
				break
			}
			tokens = append(tokens, JSToken{Kind: JSTokLiteral, Start: start, End: i, Text: src[start:i], NewlineBefore: newline})
			newline = false
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
			continue
		}

		// Identifier or keyword (ASCII or Unicode letter)
		if isJSIdentStart(c) || (c >= utf8.RuneSelf && isUnicodeIdentStart(src[i:])) {
			start := i
			if c < utf8.RuneSelf {
				i++
			} else {
				_, sz := utf8.DecodeRuneInString(src[i:])
				i += sz
			}
			for i < len(src) {
				if src[i] < utf8.RuneSelf {
					if isJSIdentPart(src[i]) {
						i++
						continue
					}
					break
				}
				r, sz := utf8.DecodeRuneInString(src[i:])
				if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$' || r == '\u200C' || r == '\u200D' {
					i += sz
					continue
				}
				break
			}
			tokens = append(tokens, JSToken{Kind: JSTokIdent, Start: start, End: i, Text: src[start:i], NewlineBefore: newline})
			newline = false
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
			continue
		}

		// Punctuator / operator (longest match, UTF-8 safe for unknown chars)
		start := i
		var plen int
		if c >= utf8.RuneSelf {
			_, plen = utf8.DecodeRuneInString(src[i:])
		} else {
			plen = matchPunctLen(src[i:])
		}
		tokText := src[start : start+plen]
		tok := JSToken{Kind: JSTokPunct, Start: start, End: start + plen, Text: tokText, NewlineBefore: newline}

		switch tokText {
		case "(":
			tokens = append(tokens, tok)
			openIdx := len(tokens) - 1
			stack = append(stack, lexDelim{
				kind:      lexDelimParen,
				control:   IsControlParen(tokens, openIdx),
				blockHead: isBlockHeaderParen(tokens, openIdx),
			})
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
		case "[":
			tokens = append(tokens, tok)
			stack = append(stack, lexDelim{kind: lexDelimBracket})
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
		case "{":
			stmt := isOpeningStmtBlock()
			tokens = append(tokens, tok)
			stack = append(stack, lexDelim{kind: lexDelimBrace, stmtBlock: stmt})
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
		case ")", "]", "}":
			tokens = append(tokens, tok)
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
			wantKind := lexDelimBrace
			if tokText == ")" {
				wantKind = lexDelimParen
			} else if tokText == "]" {
				wantKind = lexDelimBracket
			}
			if len(stack) == 0 {
				setErr(fmt.Errorf("unexpected %q", tokText))
			} else if top := stack[len(stack)-1]; top.kind != wantKind {
				setErr(fmt.Errorf("mismatched %q: expected %q", tokText, top.kind.closeChar()))
				// Pop matching entry if present deeper to keep scanning sanely.
				for k := len(stack) - 1; k >= 0; k-- {
					if stack[k].kind == wantKind {
						top = stack[k]
						stack = stack[:k]
						break
					}
				}
			} else {
				stack = stack[:len(stack)-1]
				if wantKind == lexDelimParen {
					lastClosedControlParen = top.control
					lastClosedBlockHeadParen = top.blockHead
				} else if wantKind == lexDelimBrace {
					lastClosedStmtBlock = top.stmtBlock
				}
			}
		default:
			tokens = append(tokens, tok)
			lastClosedControlParen = false
			lastClosedBlockHeadParen = false
			lastClosedStmtBlock = false
		}

		newline = false
		i += plen
	}

	if len(stack) > 0 {
		top := stack[len(stack)-1]
		setErr(fmt.Errorf("unclosed %s", top.kind.openName()))
	}

	return tokens, firstErr
}

// isDeclHeaderBeforeOpenBrace checks whether tokens immediately before `{`
// end a statement-position `function ... (...)` header (for regex-after-`}` disambiguation).
func isDeclHeaderBeforeOpenBrace(tokens []JSToken) bool {
	if len(tokens) == 0 || tokens[len(tokens)-1].Text != ")" {
		return false
	}
	openIdx := matchParenBackward(tokens, len(tokens)-1)
	if openIdx <= 0 {
		return false
	}
	k := openIdx - 1
	// Skip optional TS generics `<...>`.
	if k >= 0 && tokens[k].Kind == JSTokPunct && tokens[k].Text == ">" {
		k = skipAnglesBackward(tokens, k)
	}
	// Skip optional function name.
	if k >= 0 && tokens[k].Kind == JSTokIdent && tokens[k].Text != "function" {
		k--
	}
	// Skip optional `*`.
	if k >= 0 && tokens[k].Kind == JSTokPunct && tokens[k].Text == "*" {
		k--
	}
	if k < 0 || tokens[k].Kind != JSTokIdent || tokens[k].Text != "function" {
		return false
	}
	// Check whether `function` (or `async function`) is in statement position.
	startIdx := k
	if startIdx > 0 && tokens[startIdx-1].Kind == JSTokIdent && tokens[startIdx-1].Text == "async" && !tokens[startIdx].NewlineBefore {
		startIdx--
	}
	if startIdx == 0 {
		return true
	}
	prev := tokens[startIdx-1]
	if prev.Kind == JSTokPunct {
		return prev.Text == ";" || prev.Text == "}" || tokens[startIdx].NewlineBefore
	}
	return tokens[startIdx].NewlineBefore
}

func isClassHeaderBeforeOpenBrace(tokens []JSToken) bool {
	// Walk backward on the current header looking for statement-position `class`.
	depth := 0
	for k := len(tokens) - 1; k >= 0; k-- {
		t := tokens[k]
		if t.Kind == JSTokPunct {
			switch t.Text {
			case ")", "]", "}", ">":
				depth++
				continue
			case "(", "[", "{", "${", "<":
				if depth == 0 {
					return false
				}
				depth--
				continue
			case ";", "=":
				if depth == 0 {
					return false
				}
			}
		}
		if depth == 0 && t.Kind == JSTokIdent && t.Text == "class" {
			if k == 0 {
				return true
			}
			prev := tokens[k-1]
			if prev.Kind == JSTokPunct && (prev.Text == ";" || prev.Text == "}") {
				return true
			}
			return t.NewlineBefore
		}
	}
	return false
}

func isSwitchOrLabelColon(tokens []JSToken, stack []lexDelim) bool {
	if len(tokens) < 2 {
		return false
	}
	// Inside a `{` that is an object literal, `:` is an object property value.
	if len(stack) > 0 && stack[len(stack)-1].kind == lexDelimBrace && !stack[len(stack)-1].stmtBlock {
		return false
	}
	// Check `default: {`
	if tokens[len(tokens)-2].Kind == JSTokIdent && tokens[len(tokens)-2].Text == "default" {
		return true
	}
	// Check `ident: {` at statement start (label).
	if tokens[len(tokens)-2].Kind == JSTokIdent {
		idx := len(tokens) - 2
		if idx == 0 {
			return true
		}
		p := tokens[idx-1]
		if p.Kind == JSTokPunct && (p.Text == ";" || p.Text == "{" || p.Text == "}") {
			return true
		}
		if tokens[idx].NewlineBefore && !(p.Kind == JSTokPunct && (p.Text == "?" || p.Text == ",")) {
			return true
		}
	}
	return false
}

func matchParenBackward(toks []JSToken, closeIdx int) int {
	depth := 0
	for k := closeIdx; k >= 0; k-- {
		if toks[k].Kind == JSTokPunct {
			if toks[k].Text == ")" {
				depth++
			} else if toks[k].Text == "(" {
				depth--
				if depth == 0 {
					return k
				}
			}
		}
	}
	return -1
}

func skipAnglesBackward(toks []JSToken, closeIdx int) int {
	depth := 0
	for k := closeIdx; k >= 0; k-- {
		if toks[k].Kind == JSTokPunct {
			switch toks[k].Text {
			case ">":
				depth++
			case ">>":
				depth += 2
			case ">>>":
				depth += 3
			case "<":
				depth--
				if depth <= 0 {
					return k - 1
				}
			case ";", "{", "}":
				return closeIdx
			}
		}
	}
	return closeIdx
}

func scanRegexLiteral(src string, start int) (int, bool) {
	i := start + 1
	inClass := false
	for i < len(src) {
		c := src[i]
		if c == '\n' || c == '\r' {
			return 0, false
		}
		if c >= utf8.RuneSelf {
			r, sz := utf8.DecodeRuneInString(src[i:])
			if r == '\u2028' || r == '\u2029' {
				return 0, false
			}
			i += sz
			continue
		}
		if c == '\\' {
			if i+1 >= len(src) || src[i+1] == '\n' || src[i+1] == '\r' {
				return 0, false
			}
			if src[i+1] >= utf8.RuneSelf {
				r, sz := utf8.DecodeRuneInString(src[i+1:])
				if r == '\u2028' || r == '\u2029' {
					return 0, false
				}
				i += 1 + sz
				continue
			}
			i += 2
			continue
		}
		if c == '[' && !inClass {
			inClass = true
		} else if c == ']' && inClass {
			inClass = false
		} else if c == '/' && !inClass {
			i++
			for i < len(src) && isASCIILetter(src[i]) {
				i++
			}
			return i, true
		}
		i++
	}
	return 0, false
}

func matchPunctLen(s string) int {
	if len(s) >= 4 && s[:4] == ">>>=" {
		return 4
	}
	if len(s) >= 3 {
		switch s[:3] {
		case "===", "!==", ">>>", "<<=", ">>=", "**=", "&&=", "||=", "??=", "...":
			return 3
		}
	}
	if len(s) >= 2 {
		switch s[:2] {
		case "==", "!=", "<=", ">=", "=>", "++", "--", "<<", ">>", "**", "&&", "||", "??", "?.", "+=", "-=", "*=", "/=", "%=", "&=", "^=", "|=":
			return 2
		}
	}
	return 1
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isASCIIDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isJSIdentStart(c byte) bool {
	return isASCIILetter(c) || c == '_' || c == '$'
}
func isJSIdentPart(c byte) bool {
	return isJSIdentStart(c) || isASCIIDigit(c)
}
func isUnicodeIdentStart(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsLetter(r)
}

// --- Structural brace classification ---

type classifyFrame struct {
	openTok        string    // "(", "[", "{", "${"
	braceKind      BraceKind // valid when openTok is "{" or "${"
	blockHead      bool      // for "(": if/for/while/with/switch/catch
	afterColon     bool      // inside BraceObject: true after `:`, `=`, or `...` until `,`
	inFieldInit    bool      // inside BraceClass: true after `=` until `;` or ASI newline
	afterTypeColon bool      // inside BraceClass: true after `:` (when !inFieldInit) until `=`, `;`, ASI newline, or method/static body `}`
}

// ClassifyBraces classifies every `{` and `${` token in toks (parsed as a
// statement list) as one of BraceBlock, BraceFunction, BraceClass, BraceObject,
// or BraceTemplate. The returned slice has length len(toks); entries for
// non-brace tokens are zero (BraceBlock).
func ClassifyBraces(toks []JSToken) []BraceKind {
	return classifyBracesMode(toks, false)
}

func classifyBracesMode(toks []JSToken, exprContext bool) []BraceKind {
	res := make([]BraceKind, len(toks))
	claimed := make([]BraceKind, len(toks))
	hasClaim := make([]bool, len(toks))

	var stack []classifyFrame
	lastClosedBlockHead := false
	lastClosedStmtBlock := false

	claim := func(idx int, kind BraceKind) {
		if idx >= 0 && idx < len(toks) && !hasClaim[idx] {
			hasClaim[idx] = true
			claimed[idx] = kind
		}
	}

	markTypeBracesAsObject := func(from, to int) {
		for k := from; k < to && k < len(toks); k++ {
			if toks[k].Kind == JSTokPunct && toks[k].Text == "{" {
				claim(k, BraceObject)
			}
		}
	}

	for i := 0; i < len(toks); i++ {
		t := toks[i]

		// Track property-value vs member-header state in enclosing object/class.
		if len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.openTok == "{" && top.braceKind == BraceObject {
				if t.Kind == JSTokPunct && (t.Text == ":" || t.Text == "=" || t.Text == "...") {
					top.afterColon = true
				} else if t.Kind == JSTokPunct && t.Text == "," {
					top.afterColon = false
				}
			} else if top.openTok == "{" && top.braceKind == BraceClass {
				if t.NewlineBefore && (top.inFieldInit || top.afterTypeColon) && i > 0 && !ContinuesExpr(toks, i) {
					top.inFieldInit = false
					top.afterTypeColon = false
				}
				if t.Kind == JSTokPunct {
					switch t.Text {
					case "=":
						top.inFieldInit = true
						top.afterTypeColon = false
					case ":":
						if !top.inFieldInit {
							top.afterTypeColon = true
						}
					case ";":
						top.inFieldInit = false
						top.afterTypeColon = false
					}
				}
			}
		}

		// Pre-claim `function ... (...) [: ReturnType] {`
		if t.Kind == JSTokIdent && t.Text == "function" &&
			(i == 0 || !isDotPunct(toks[i-1])) &&
			!(i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":") {
			j := i + 1
			if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "*" {
				j++
			}
			if j < len(toks) && toks[j].Kind == JSTokIdent {
				j++
			}
			if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "<" {
				next := skipBalancedAngles(toks, j)
				markTypeBracesAsObject(j, next)
				j = next
			}
			if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "(" {
				closeParen := matchBalancedDelim(toks, j, "(", ")")
				if closeParen >= 0 {
					bodyIdx := closeParen + 1
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == ":" {
						afterType := skipTSTypeAnnotation(toks, bodyIdx, false, false)
						markTypeBracesAsObject(bodyIdx, afterType)
						bodyIdx = afterType
					}
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == "{" {
						claim(bodyIdx, BraceFunction)
					}
				}
			}
		}

		// Pre-claim `class ... {`
		if t.Kind == JSTokIdent && t.Text == "class" &&
			(i == 0 || !isDotPunct(toks[i-1])) &&
			!(i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":") {
			if bodyIdx := findClassBodyBrace(toks, i); bodyIdx >= 0 {
				claim(bodyIdx, BraceClass)
			}
		}

		// Pre-claim TS type annotation on `const`/`let`/`var` bindings so
		// `const f: () => { a: number } = ...` marks `{ a: number }` as BraceObject.
		if t.Kind == JSTokIdent && (t.Text == "const" || t.Text == "let" || t.Text == "var") &&
			(i == 0 || !isDotPunct(toks[i-1])) &&
			!(i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":") {
			j := i + 1
			if j < len(toks) {
				switch {
				case toks[j].Kind == JSTokIdent:
					j++
				case toks[j].Kind == JSTokPunct && toks[j].Text == "{":
					if end := matchBalancedDelim(toks, j, "{", "}"); end >= 0 {
						j = end + 1
					}
				case toks[j].Kind == JSTokPunct && toks[j].Text == "[":
					if end := matchBalancedDelim(toks, j, "[", "]"); end >= 0 {
						j = end + 1
					}
				}
				if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == ":" {
					afterType := skipTSTypeAnnotation(toks, j, true, false)
					markTypeBracesAsObject(j, afterType)
				}
			}
		}

		// Pre-claim object/class methods, getters, setters, constructors:
		// directly inside BraceObject (!afterColon) or BraceClass (!inFieldInit && !afterTypeColon).
		if t.Kind == JSTokPunct && t.Text == "(" && len(stack) > 0 {
			top := stack[len(stack)-1]
			inObjMethod := top.openTok == "{" && top.braceKind == BraceObject && !top.afterColon
			inClassMethod := top.openTok == "{" && top.braceKind == BraceClass && !top.inFieldInit && !top.afterTypeColon
			if (inObjMethod || inClassMethod) && isMemberMethodParen(toks, i) {
				if closeParen := matchBalancedDelim(toks, i, "(", ")"); closeParen >= 0 {
					bodyIdx := closeParen + 1
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == ":" {
						afterType := skipTSTypeAnnotation(toks, bodyIdx, false, false)
						markTypeBracesAsObject(bodyIdx, afterType)
						bodyIdx = afterType
					}
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == "{" {
						claim(bodyIdx, BraceFunction)
					}
				}
			}
		}

		// Update delimiter stack and classify braces.
		if t.Kind != JSTokPunct {
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
			continue
		}

		switch t.Text {
		case "(":
			stack = append(stack, classifyFrame{openTok: "(", blockHead: isBlockHeaderParen(toks, i)})
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
		case "[":
			stack = append(stack, classifyFrame{openTok: "["})
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
		case "${":
			res[i] = BraceTemplate
			stack = append(stack, classifyFrame{openTok: "${", braceKind: BraceTemplate})
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
		case "{":
			var kind BraceKind
			switch {
			case hasClaim[i]:
				kind = claimed[i]
			case i > 0 && toks[i-1].Kind == JSTokPunct && toks[i-1].Text == "=>":
				kind = BraceFunction
			default:
				kind = classifyUnclaimedBrace(toks, i, stack, lastClosedBlockHead, lastClosedStmtBlock, exprContext)
			}
			res[i] = kind
			stack = append(stack, classifyFrame{openTok: "{", braceKind: kind})
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
		case ")", "]", "}":
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				matches := (t.Text == ")" && top.openTok == "(") ||
					(t.Text == "]" && top.openTok == "[") ||
					(t.Text == "}" && (top.openTok == "{" || top.openTok == "${"))
				if matches {
					stack = stack[:len(stack)-1]
					if t.Text == ")" {
						lastClosedBlockHead = top.blockHead
					} else if t.Text == "}" && top.openTok == "{" {
						lastClosedStmtBlock = top.braceKind == BraceBlock || top.braceKind == BraceFunction || top.braceKind == BraceClass
						// After closing a method/static-block body in a class, reset type-colon state.
						if len(stack) > 0 {
							enc := &stack[len(stack)-1]
							if enc.openTok == "{" && enc.braceKind == BraceClass && !enc.inFieldInit &&
								(top.braceKind == BraceFunction || top.braceKind == BraceBlock) {
								enc.afterTypeColon = false
							}
						}
					}
				}
			}
		default:
			lastClosedBlockHead = false
			lastClosedStmtBlock = false
		}
	}

	return res
}

// IsFunctionBodyBrace reports whether toks[braceIdx] is an opening `{` of a
// function, arrow, method, getter, setter, or constructor body.
func IsFunctionBodyBrace(toks []JSToken, braceIdx int) bool {
	if braceIdx < 0 || braceIdx >= len(toks) {
		return false
	}
	if toks[braceIdx].Kind != JSTokPunct || toks[braceIdx].Text != "{" {
		return false
	}
	return ClassifyBraces(toks)[braceIdx] == BraceFunction
}

func classifyUnclaimedBrace(toks []JSToken, i int, stack []classifyFrame, lastClosedBlockHead, lastClosedStmtBlock, exprContext bool) BraceKind {
	if len(stack) > 0 {
		top := stack[len(stack)-1]
		switch top.openTok {
		case "(", "[", "${":
			return BraceObject
		case "{":
			if top.braceKind == BraceObject {
				return BraceObject
			}
			if top.braceKind == BraceClass {
				// `static { ... }` block inside a class body.
				if i > 0 && toks[i-1].Kind == JSTokIdent && toks[i-1].Text == "static" {
					return BraceBlock
				}
				return BraceObject
			}
		}
	}
	if i == 0 {
		if exprContext {
			return BraceObject
		}
		return BraceBlock
	}
	prev := toks[i-1]
	switch prev.Kind {
	case JSTokPunct:
		switch prev.Text {
		case ";":
			return BraceBlock
		case "}":
			if lastClosedStmtBlock || toks[i].NewlineBefore {
				return BraceBlock
			}
			return BraceObject
		case ")":
			if lastClosedBlockHead || toks[i].NewlineBefore {
				return BraceBlock
			}
			return BraceObject
		case ":":
			if isLabelOrCaseColonAt(toks, i-1) {
				return BraceBlock
			}
			return BraceObject
		case "++", "--", "]":
			if toks[i].NewlineBefore {
				return BraceBlock
			}
			return BraceObject
		default:
			return BraceObject
		}
	case JSTokIdent:
		switch prev.Text {
		case "else", "try", "finally", "do", "catch":
			return BraceBlock
		case "const", "let", "var":
			return BraceObject
		case "return", "throw", "yield", "break", "continue":
			if toks[i].NewlineBefore {
				return BraceBlock
			}
			return BraceObject
		case "await", "typeof", "void", "delete", "new", "in", "instanceof", "of", "export", "import", "default":
			return BraceObject
		default:
			if toks[i].NewlineBefore {
				return BraceBlock
			}
			return BraceObject
		}
	case JSTokLiteral:
		if toks[i].NewlineBefore {
			return BraceBlock
		}
		return BraceObject
	default:
		return BraceObject
	}
}

func isLabelOrCaseColonAt(toks []JSToken, colonIdx int) bool {
	if colonIdx <= 0 {
		return false
	}
	if toks[colonIdx-1].Kind == JSTokIdent && toks[colonIdx-1].Text == "default" {
		return true
	}
	// Walk backward on the current line/statement to check for `case ...:` or statement-start `label:`.
	depth := 0
	for k := colonIdx - 1; k >= 0; k-- {
		t := toks[k]
		if t.Kind == JSTokPunct {
			switch t.Text {
			case ")", "]", "}":
				depth++
				continue
			case "(", "[", "{", "${":
				if depth == 0 {
					return k == colonIdx-2 && toks[colonIdx-1].Kind == JSTokIdent
				}
				depth--
				continue
			case "?":
				if depth == 0 {
					return false // ternary expression `cond ? a : { ... }`
				}
			case ";":
				if depth == 0 {
					return k == colonIdx-2 && toks[colonIdx-1].Kind == JSTokIdent
				}
			}
		}
		if depth == 0 && t.Kind == JSTokIdent && t.Text == "case" {
			return true
		}
		if depth == 0 && k == colonIdx-1 && t.Kind == JSTokIdent {
			if k == 0 {
				return true
			}
			prev := toks[k-1]
			if prev.Kind == JSTokPunct && (prev.Text == ";" || prev.Text == "{" || prev.Text == "}") {
				return true
			}
			if t.NewlineBefore && !(prev.Kind == JSTokPunct && prev.Text == "?") {
				return true
			}
		}
	}
	return false
}

func isMemberMethodParen(toks []JSToken, openIdx int) bool {
	if openIdx <= 0 {
		return false
	}
	prevIdx := openIdx - 1
	// Skip optional TS method generics `foo<T>(...)`.
	if toks[prevIdx].Kind == JSTokPunct && (toks[prevIdx].Text == ">" || toks[prevIdx].Text == ">>" || toks[prevIdx].Text == ">>>") {
		prevIdx = skipAnglesBackward(toks, prevIdx)
		if prevIdx < 0 {
			return false
		}
	}
	prev := toks[prevIdx]
	switch prev.Kind {
	case JSTokIdent, JSTokLiteral:
		return true
	case JSTokPunct:
		// Computed method name `[expr](...)`
		return prev.Text == "]"
	default:
		return false
	}
}

func findClassBodyBrace(toks []JSToken, classIdx int) int {
	depth := 0
	angleDepth := 0
	for k := classIdx + 1; k < len(toks); k++ {
		t := toks[k]
		if t.Kind != JSTokPunct {
			continue
		}
		switch t.Text {
		case "(", "[", "${":
			depth++
		case ")", "]":
			if depth > 0 {
				depth--
			}
		case "<":
			if depth == 0 {
				angleDepth++
			}
		case ">":
			if depth == 0 && angleDepth > 0 {
				angleDepth--
			}
		case ">>":
			if depth == 0 && angleDepth > 0 {
				angleDepth = max(0, angleDepth-2)
			}
		case ">>>":
			if depth == 0 && angleDepth > 0 {
				angleDepth = max(0, angleDepth-3)
			}
		case "{":
			if depth == 0 && angleDepth == 0 {
				return k
			}
			depth++
		case "}":
			if depth > 0 {
				depth--
			}
		case ";":
			if depth == 0 && angleDepth == 0 {
				return -1
			}
		}
	}
	return -1
}

func matchBalancedDelim(toks []JSToken, openIdx int, openStr, closeStr string) int {
	depth := 0
	for k := openIdx; k < len(toks); k++ {
		if toks[k].Kind != JSTokPunct {
			continue
		}
		if toks[k].Text == openStr || (openStr == "{" && toks[k].Text == "${") {
			depth++
		} else if toks[k].Text == closeStr {
			depth--
			if depth == 0 {
				return k
			}
		}
	}
	return -1
}

func skipBalancedAngles(toks []JSToken, openIdx int) int {
	depth := 0
	for k := openIdx; k < len(toks); k++ {
		t := toks[k]
		if t.Kind != JSTokPunct {
			continue
		}
		switch t.Text {
		case "(":
			if end := matchBalancedDelim(toks, k, "(", ")"); end >= 0 {
				k = end
			}
		case "[":
			if end := matchBalancedDelim(toks, k, "[", "]"); end >= 0 {
				k = end
			}
		case "{", "${":
			if end := matchBalancedDelim(toks, k, "{", "}"); end >= 0 {
				k = end
			}
		case "<":
			depth++
		case ">":
			depth--
			if depth <= 0 {
				return k + 1
			}
		case ">>":
			depth -= 2
			if depth <= 0 {
				return k + 1
			}
		case ">>>":
			depth -= 3
			if depth <= 0 {
				return k + 1
			}
		case ";":
			return k
		}
	}
	return len(toks)
}

// skipTSTypeAnnotation skips a TypeScript type annotation starting at colonIdx
// (where toks[colonIdx].Text == ":") and returns the index of the first token
// after the type annotation (for example `{` of a function/method body, `=>` of
// an arrow function, or `=` of a variable initializer).
func skipTSTypeAnnotation(toks []JSToken, colonIdx int, stopAtAssign, stopAtArrow bool) int {
	i := colonIdx + 1
	angleDepth := 0
	condDepth := 0
	expectType := true

	for i < len(toks) {
		t := toks[i]

		if angleDepth > 0 {
			if t.Kind == JSTokPunct {
				switch t.Text {
				case "(":
					if end := matchBalancedDelim(toks, i, "(", ")"); end >= 0 {
						i = end + 1
						continue
					}
				case "[":
					if end := matchBalancedDelim(toks, i, "[", "]"); end >= 0 {
						i = end + 1
						continue
					}
				case "{", "${":
					if end := matchBalancedDelim(toks, i, "{", "}"); end >= 0 {
						i = end + 1
						continue
					}
				case "<":
					angleDepth++
					i++
					continue
				case ">":
					angleDepth--
					i++
					if angleDepth == 0 {
						expectType = false
					}
					continue
				case ">>":
					angleDepth = max(0, angleDepth-2)
					i++
					if angleDepth == 0 {
						expectType = false
					}
					continue
				case ">>>":
					angleDepth = max(0, angleDepth-3)
					i++
					if angleDepth == 0 {
						expectType = false
					}
					continue
				case ">=":
					angleDepth--
					i++
					if angleDepth == 0 {
						expectType = false
					}
					continue
				case ";":
					return i
				}
			}
			i++
			continue
		}

		// angleDepth == 0
		if t.Kind == JSTokPunct {
			switch t.Text {
			case "{":
				if expectType {
					if end := matchBalancedDelim(toks, i, "{", "}"); end >= 0 {
						i = end + 1
						expectType = false
						continue
					}
					return len(toks)
				}
				return i
			case "(":
				if expectType {
					if end := matchBalancedDelim(toks, i, "(", ")"); end >= 0 {
						i = end + 1
						expectType = false
						continue
					}
					return len(toks)
				}
				return i
			case "[":
				if end := matchBalancedDelim(toks, i, "[", "]"); end >= 0 {
					i = end + 1
					expectType = false
					continue
				}
				return len(toks)
			case "<":
				angleDepth = 1
				i++
				continue
			case "|", "&", ".":
				expectType = true
				i++
				continue
			case "=>":
				if stopAtArrow {
					return i
				}
				expectType = true
				i++
				continue
			case "?":
				condDepth++
				expectType = true
				i++
				continue
			case ":":
				if condDepth > 0 {
					condDepth--
					expectType = true
					i++
					continue
				}
				return i
			case "-":
				if expectType {
					i++
					continue
				}
				return i
			case "=":
				if stopAtAssign {
					return i
				}
				return i
			case ";", ",", ")", "]", "}":
				return i
			default:
				return i
			}
		}

		if t.Kind == JSTokIdent {
			if expectType {
				if tsPrefixTypeKeywords[t.Text] {
					i++
					continue
				}
				expectType = false
				i++
				continue
			}
			if tsInfixTypeKeywords[t.Text] {
				expectType = true
				i++
				continue
			}
			return i
		}

		// Literal type (`"ok"`, `42`, etc.)
		if expectType {
			expectType = false
			i++
			continue
		}
		return i
	}
	return i
}

// --- Binding pattern and declaration extraction ---

// ExtractBindingIdents extracts bound variable identifier names from a JS/TS
// binding pattern (simple identifier, object destructuring, array destructuring,
// rest elements, default values, and optional TS type annotations).
//
// It skips JavaScript keywords but preserves non-keyword identifiers such as
// host bindings (`args`, `vars`, `mako`) and internal names (`__o`) so callers
// (like the compiler) can validate and reject reserved declarations.
func ExtractBindingIdents(toks []JSToken) []string {
	var out []string
	var ctx []byte // '{' for object pattern, '[' for array pattern

	inObjectPattern := func() bool {
		return len(ctx) > 0 && ctx[len(ctx)-1] == '{'
	}

	for i := 0; i < len(toks); {
		t := toks[i]

		if t.Kind == JSTokPunct {
			switch t.Text {
			case "{":
				ctx = append(ctx, '{')
				i++
				continue
			case "}":
				if len(ctx) > 0 && ctx[len(ctx)-1] == '{' {
					ctx = ctx[:len(ctx)-1]
				}
				i++
				// After closing a top-level destructuring pattern `{ a }: Type`, skip TS type annotation.
				if len(ctx) == 0 && i < len(toks) && toks[i].Kind == JSTokPunct && toks[i].Text == ":" {
					i = skipTSTypeAnnotation(toks, i, true, false)
				}
				continue
			case "[":
				// Inside an object pattern, `[expr]: target` is a computed property key!
				if inObjectPattern() {
					if end := matchBalancedDelim(toks, i, "[", "]"); end >= 0 &&
						end+1 < len(toks) && toks[end+1].Kind == JSTokPunct && toks[end+1].Text == ":" {
						i = end + 2
						continue
					}
				}
				ctx = append(ctx, '[')
				i++
				continue
			case "]":
				if len(ctx) > 0 && ctx[len(ctx)-1] == '[' {
					ctx = ctx[:len(ctx)-1]
				}
				i++
				if len(ctx) == 0 && i < len(toks) && toks[i].Kind == JSTokPunct && toks[i].Text == ":" {
					i = skipTSTypeAnnotation(toks, i, true, false)
				}
				continue
			case "=":
				// Skip default value expression up to `,` or closing `}` / `]` / `)` at depth 0.
				i = skipDefaultExpr(toks, i+1)
				continue
			case ":":
				if len(ctx) == 0 {
					// Top-level parameter/binding TS type annotation: `x: number`
					i = skipTSTypeAnnotation(toks, i, true, false)
					continue
				}
				i++
				continue
			case "...", ",", "?":
				i++
				continue
			default:
				i++
				continue
			}
		}

		if t.Kind == JSTokIdent {
			// In an object pattern, `prop: target` skips the property key `prop` and `:`.
			if inObjectPattern() && i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":" {
				i += 2
				continue
			}
			if !jsKeywords[t.Text] {
				out = append(out, t.Text)
			}
			i++
			continue
		}

		// String/number property key in an object pattern (`{ "a-b": local }`): skip key and `:`.
		if inObjectPattern() && i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":" {
			i += 2
			continue
		}
		i++
	}
	return out
}

func skipDefaultExpr(toks []JSToken, from int) int {
	depth := 0
	for i := from; i < len(toks); i++ {
		if toks[i].Kind != JSTokPunct {
			continue
		}
		switch toks[i].Text {
		case "(", "[", "{", "${":
			depth++
		case ")", "]", "}":
			if depth == 0 {
				return i
			}
			depth--
		case ",":
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}

// ExtractJSDecls returns all top-level lexical declarations (`const`, `let`,
// statement-position `function`, statement-position `class`) and all hoisted
// `var` declarations at function-nesting depth 0 from toks.
func ExtractJSDecls(toks []JSToken) []JSDecl {
	braces := ClassifyBraces(toks)
	var out []JSDecl
	parenDepth, bracketDepth := 0, 0
	var braceStack []BraceKind
	var parenIsControl []bool
	lastClosedControlParen := false

	allBracesAreBlocks := func() bool {
		for _, bk := range braceStack {
			if bk != BraceBlock {
				return false
			}
		}
		return true
	}

	for i := 0; i < len(toks); i++ {
		t := toks[i]

		if t.Kind == JSTokIdent &&
			(i == 0 || (!isDotPunct(toks[i-1]) && !(toks[i-1].Kind == JSTokPunct && toks[i-1].Text == "#"))) &&
			!(i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":") {

			atTop := parenDepth == 0 && bracketDepth == 0 && len(braceStack) == 0

			switch t.Text {
			case "const", "let":
				if atTop {
					for _, name := range collectDeclaratorNames(toks, i+1) {
						out = append(out, JSDecl{Name: name, Kind: t.Text})
					}
				}
			case "var":
				if allBracesAreBlocks() && bracketDepth == 0 {
					for _, name := range collectDeclaratorNames(toks, i+1) {
						out = append(out, JSDecl{Name: name, Kind: "var"})
					}
				}
			case "function":
				if atTop && isDeclStatementStart(toks, i, lastClosedControlParen, true) {
					j := i + 1
					if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "*" {
						j++
					}
					if j < len(toks) && toks[j].Kind == JSTokIdent && !jsKeywords[toks[j].Text] {
						out = append(out, JSDecl{Name: toks[j].Text, Kind: "function"})
					}
				}
			case "class":
				if atTop && isDeclStatementStart(toks, i, lastClosedControlParen, false) {
					if i+1 < len(toks) && toks[i+1].Kind == JSTokIdent && toks[i+1].Text != "extends" && !jsKeywords[toks[i+1].Text] {
						out = append(out, JSDecl{Name: toks[i+1].Text, Kind: "class"})
					}
				}
			}
		}

		// Update depth/brace stacks after inspecting token i.
		lastClosedControlParen = false
		if t.Kind == JSTokPunct {
			switch t.Text {
			case "(":
				parenIsControl = append(parenIsControl, IsControlParen(toks, i))
				parenDepth++
			case ")":
				if parenDepth > 0 {
					parenDepth--
				}
				if len(parenIsControl) > 0 {
					lastClosedControlParen = parenIsControl[len(parenIsControl)-1]
					parenIsControl = parenIsControl[:len(parenIsControl)-1]
				}
			case "[":
				bracketDepth++
			case "]":
				if bracketDepth > 0 {
					bracketDepth--
				}
			case "{", "${":
				braceStack = append(braceStack, braces[i])
			case "}":
				if len(braceStack) > 0 {
					braceStack = braceStack[:len(braceStack)-1]
				}
			}
		}
	}
	return out
}

// isDeclStatementStart reports whether `function` or `class` at kwIdx begins a
// declaration statement rather than a function/class expression.
func isDeclStatementStart(toks []JSToken, kwIdx int, lastClosedControlParen, allowAsyncPrefix bool) bool {
	startIdx := kwIdx
	if allowAsyncPrefix && startIdx > 0 &&
		toks[startIdx-1].Kind == JSTokIdent && toks[startIdx-1].Text == "async" &&
		!toks[startIdx].NewlineBefore {
		startIdx--
	}
	if startIdx == 0 {
		return true
	}
	prev := toks[startIdx-1]
	switch prev.Kind {
	case JSTokPunct:
		switch prev.Text {
		case ";", "}":
			return true
		case ")":
			return lastClosedControlParen || toks[startIdx].NewlineBefore
		case "]", "++", "--":
			return toks[startIdx].NewlineBefore
		default:
			return false
		}
	case JSTokLiteral:
		return toks[startIdx].NewlineBefore
	case JSTokIdent:
		switch prev.Text {
		case "export", "else":
			return true
		case "return", "throw", "yield", "break", "continue":
			return toks[startIdx].NewlineBefore
		default:
			if !toks[startIdx].NewlineBefore {
				return false
			}
			return !nonStmtStartKeywords[prev.Text]
		}
	default:
		return false
	}
}

func collectDeclaratorNames(toks []JSToken, startIdx int) []string {
	var out []string
	i := startIdx
	for i < len(toks) {
		patStart := i
		depth := 0
		for i < len(toks) {
			t := toks[i]
			if t.Kind == JSTokPunct {
				switch t.Text {
				case "(", "[", "{", "${":
					depth++
				case ")":
					if depth == 0 {
						goto patDone
					}
					depth--
				case "]", "}":
					if depth > 0 {
						depth--
					} else {
						goto patDone
					}
				case "=", ",", ";", ":":
					if depth == 0 {
						goto patDone
					}
				}
			} else if depth == 0 {
				if t.Kind == JSTokIdent && (t.Text == "in" || t.Text == "of") {
					goto patDone
				}
				if i > patStart && t.NewlineBefore {
					goto patDone
				}
			}
			i++
		}
	patDone:
		out = append(out, ExtractBindingIdents(toks[patStart:i])...)

		// Optional TypeScript type annotation `: Type`
		if i < len(toks) && toks[i].Kind == JSTokPunct && toks[i].Text == ":" {
			i = skipTSTypeAnnotation(toks, i, true, false)
		}

		// Optional initializer `= expr`
		if i < len(toks) && toks[i].Kind == JSTokPunct && toks[i].Text == "=" {
			i++
			depth = 0
			for i < len(toks) {
				t := toks[i]
				if t.Kind == JSTokPunct {
					switch t.Text {
					case "(", "[", "{", "${":
						depth++
					case ")":
						if depth == 0 {
							goto initDone
						}
						depth--
					case "]", "}":
						if depth == 0 {
							goto initDone
						}
						depth--
					case ",", ";":
						if depth == 0 {
							goto initDone
						}
					}
				}
				if depth == 0 && i > 0 && t.NewlineBefore && !ContinuesExpr(toks, i) {
					goto initDone
				}
				i++
			}
		}
	initDone:

		if i < len(toks) && toks[i].Kind == JSTokPunct && toks[i].Text == "," {
			i++
			continue
		}
		break
	}
	return out
}

// --- Free identifier analysis for expressions (e.g., {@use} arguments) ---

// FreeJSIdentifiers returns the deduplicated list of free identifier references
// in a JavaScript expression, ignoring property names (`obj.prop`), object
// literal keys (`{ key: val }`), method names (`{ m() {} }`), and locally bound
// arrow/function/catch/block parameters and declarations inside the expression.
func FreeJSIdentifiers(toks []JSToken) []string {
	braces := classifyBracesMode(toks, true)
	var scopes []map[string]bool
	inLocal := func(name string) bool {
		for k := len(scopes) - 1; k >= 0; k-- {
			if scopes[k][name] {
				return true
			}
		}
		return false
	}

	type exprFrame struct {
		openTok        string
		braceKind      BraceKind
		afterColon     bool
		inFieldInit    bool
		afterTypeColon bool
		pushedScope    bool
	}

	var stack []exprFrame
	var activeExprArrows []int // stack of baseDepths for expression-body arrows whose scope is active

	seen := map[string]bool{}
	var out []string

	// Pre-scan arrow parameter lists and function expressions so we know which
	// identifiers are binding sites vs free references.
	isBindingToken := make([]bool, len(toks))
	fnBodyBindings := map[int][]string{} // open `{` idx -> local names to bind inside body
	arrowExprBindings := map[int][]string{}

	markParamBindings := func(from, to int) []string {
		// Mark only the bound identifier positions in toks[from:to] as bindings
		// (default expressions like `(a = missing)` stay free!).
		names := ExtractBindingIdents(toks[from:to])
		markBindingPositions(toks, from, to, isBindingToken)
		return names
	}

	for i := 0; i < len(toks); i++ {
		t := toks[i]

		// Single-param arrow: `ident => ...`
		if t.Kind == JSTokIdent && !jsKeywords[t.Text] &&
			(i == 0 || !isDotPunct(toks[i-1])) &&
			i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == "=>" {
			isBindingToken[i] = true
			if i > 0 && toks[i-1].Kind == JSTokIdent && toks[i-1].Text == "async" && !t.NewlineBefore {
				isBindingToken[i-1] = true
			}
			bodyIdx := i + 2
			if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == "{" && braces[bodyIdx] == BraceFunction {
				fnBodyBindings[bodyIdx] = append(fnBodyBindings[bodyIdx], t.Text)
			} else if bodyIdx < len(toks) {
				arrowExprBindings[bodyIdx] = append(arrowExprBindings[bodyIdx], t.Text)
			}
			continue
		}

		// Multi-param arrow: `(...) [: Ret] => ...`
		if t.Kind == JSTokPunct && t.Text == "(" {
			if closeParen := matchBalancedDelim(toks, i, "(", ")"); closeParen >= 0 {
				arrowIdx := closeParen + 1
				if arrowIdx < len(toks) && toks[arrowIdx].Kind == JSTokPunct && toks[arrowIdx].Text == ":" {
					afterType := skipTSTypeAnnotation(toks, arrowIdx, false, true)
					for k := arrowIdx; k < afterType && k < len(toks); k++ {
						isBindingToken[k] = true
					}
					arrowIdx = afterType
				}
				if arrowIdx < len(toks) && toks[arrowIdx].Kind == JSTokPunct && toks[arrowIdx].Text == "=>" {
					if i > 0 && toks[i-1].Kind == JSTokIdent && toks[i-1].Text == "async" && !t.NewlineBefore {
						isBindingToken[i-1] = true
					}
					params := markParamBindings(i+1, closeParen)
					bodyIdx := arrowIdx + 1
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == "{" && braces[bodyIdx] == BraceFunction {
						fnBodyBindings[bodyIdx] = append(fnBodyBindings[bodyIdx], params...)
					} else if bodyIdx < len(toks) {
						arrowExprBindings[bodyIdx] = append(arrowExprBindings[bodyIdx], params...)
					}
					continue
				}
			}
		}

		// `function [name](params) { ... }`
		if t.Kind == JSTokIdent && t.Text == "function" && (i == 0 || !isDotPunct(toks[i-1])) {
			if i > 0 && toks[i-1].Kind == JSTokIdent && toks[i-1].Text == "async" && !t.NewlineBefore {
				isBindingToken[i-1] = true
			}
			j := i + 1
			if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "*" {
				j++
			}
			var fnNames []string
			if j < len(toks) && toks[j].Kind == JSTokIdent {
				isBindingToken[j] = true
				fnNames = append(fnNames, toks[j].Text)
				j++
			}
			if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "<" {
				j = skipBalancedAngles(toks, j)
			}
			if j < len(toks) && toks[j].Kind == JSTokPunct && toks[j].Text == "(" {
				if closeParen := matchBalancedDelim(toks, j, "(", ")"); closeParen >= 0 {
					params := markParamBindings(j+1, closeParen)
					bodyIdx := closeParen + 1
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == ":" {
						afterType := skipTSTypeAnnotation(toks, bodyIdx, false, false)
						for k := bodyIdx; k < afterType && k < len(toks); k++ {
							isBindingToken[k] = true
						}
						bodyIdx = afterType
					}
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == "{" {
						fnBodyBindings[bodyIdx] = append(fnBodyBindings[bodyIdx], fnNames...)
						fnBodyBindings[bodyIdx] = append(fnBodyBindings[bodyIdx], params...)
					}
				}
			}
		}

		// `catch (err) { ... }`
		if t.Kind == JSTokIdent && t.Text == "catch" && i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == "(" {
			if closeParen := matchBalancedDelim(toks, i+1, "(", ")"); closeParen >= 0 {
				params := markParamBindings(i+2, closeParen)
				if closeParen+1 < len(toks) && toks[closeParen+1].Kind == JSTokPunct && toks[closeParen+1].Text == "{" {
					fnBodyBindings[closeParen+1] = append(fnBodyBindings[closeParen+1], params...)
				}
			}
		}
	}

	for i := 0; i < len(toks); i++ {
		t := toks[i]

		// Pop expression-body arrow scopes when a delimiter at their base depth closes them.
		for len(activeExprArrows) > 0 && len(stack) == activeExprArrows[len(activeExprArrows)-1] {
			if t.Kind == JSTokPunct && (t.Text == "," || t.Text == ")" || t.Text == "]" || t.Text == "}" || t.Text == ";") {
				activeExprArrows = activeExprArrows[:len(activeExprArrows)-1]
				scopes = scopes[:len(scopes)-1]
				continue
			}
			break
		}

		// Activate expression-body arrow scope starting at token i.
		if names, ok := arrowExprBindings[i]; ok {
			frame := map[string]bool{}
			for _, nm := range names {
				frame[nm] = true
			}
			scopes = append(scopes, frame)
			activeExprArrows = append(activeExprArrows, len(stack))
		}

		if len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.openTok == "{" && top.braceKind == BraceObject {
				if t.Kind == JSTokPunct && (t.Text == ":" || t.Text == "=" || t.Text == "...") {
					top.afterColon = true
				} else if t.Kind == JSTokPunct && t.Text == "," {
					top.afterColon = false
				}
			} else if top.openTok == "{" && top.braceKind == BraceClass {
				if t.NewlineBefore && (top.inFieldInit || top.afterTypeColon) && i > 0 && !ContinuesExpr(toks, i) {
					top.inFieldInit = false
					top.afterTypeColon = false
				}
				if t.Kind == JSTokPunct {
					switch t.Text {
					case "=":
						top.inFieldInit = true
						top.afterTypeColon = false
					case ":":
						if !top.inFieldInit {
							top.afterTypeColon = true
						}
					case ";":
						top.inFieldInit = false
						top.afterTypeColon = false
					}
				}
			}
		}

		// Handle local declarations inside nested blocks/function bodies within the expression.
		if t.Kind == JSTokIdent && (t.Text == "const" || t.Text == "let" || t.Text == "var") &&
			len(scopes) > 0 && (i == 0 || !isDotPunct(toks[i-1])) {
			for _, name := range collectDeclaratorNames(toks, i+1) {
				scopes[len(scopes)-1][name] = true
			}
		}

		if t.Kind == JSTokIdent && !isBindingToken[i] {
			isProp := i > 0 && (isDotPunct(toks[i-1]) || (toks[i-1].Kind == JSTokPunct && toks[i-1].Text == "#"))
			isObjKey := false
			if !isProp && len(stack) > 0 {
				top := stack[len(stack)-1]
				if top.openTok == "{" && top.braceKind == BraceObject && !top.afterColon {
					if i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && (toks[i+1].Text == ":" || toks[i+1].Text == "(") {
						isObjKey = true
					} else if (t.Text == "get" || t.Text == "set" || t.Text == "async") &&
						i+2 < len(toks) && (toks[i+1].Kind == JSTokIdent || toks[i+1].Kind == JSTokLiteral || toks[i+1].Text == "*" || toks[i+1].Text == "[") {
						isObjKey = true
					}
				} else if top.openTok == "{" && top.braceKind == BraceClass && !top.inFieldInit && !top.afterTypeColon {
					if i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && (toks[i+1].Text == "(" || toks[i+1].Text == "=" || toks[i+1].Text == ":" || toks[i+1].Text == ";" || toks[i+1].Text == "?") {
						isObjKey = true
					}
				}
			}
			// Method params inside `{ m(x) { return x; } }`
			if isObjKey && i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == "(" {
				if closeParen := matchBalancedDelim(toks, i+1, "(", ")"); closeParen >= 0 {
					bodyIdx := closeParen + 1
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == ":" {
						afterType := skipTSTypeAnnotation(toks, bodyIdx, false, false)
						for k := bodyIdx; k < afterType && k < len(toks); k++ {
							isBindingToken[k] = true
						}
						bodyIdx = afterType
					}
					if bodyIdx < len(toks) && toks[bodyIdx].Kind == JSTokPunct && toks[bodyIdx].Text == "{" && braces[bodyIdx] == BraceFunction {
						params := markParamBindings(i+2, closeParen)
						fnBodyBindings[bodyIdx] = append(fnBodyBindings[bodyIdx], params...)
					}
				}
			}

			if !isProp && !isObjKey && !jsKeywords[t.Text] && !inLocal(t.Text) && !seen[t.Text] {
				seen[t.Text] = true
				out = append(out, t.Text)
			}
		}

		// Update delimiter stack.
		if t.Kind == JSTokPunct {
			switch t.Text {
			case "(", "[":
				stack = append(stack, exprFrame{openTok: t.Text})
			case "${":
				stack = append(stack, exprFrame{openTok: "${", braceKind: BraceTemplate})
			case "{":
				bk := braces[i]
				pushed := false
				if names, ok := fnBodyBindings[i]; ok {
					frame := map[string]bool{}
					for _, nm := range names {
						frame[nm] = true
					}
					scopes = append(scopes, frame)
					pushed = true
				} else if bk == BraceBlock || bk == BraceFunction {
					scopes = append(scopes, map[string]bool{})
					pushed = true
				}
				stack = append(stack, exprFrame{openTok: "{", braceKind: bk, pushedScope: pushed})
			case ")", "]", "}":
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					matches := (t.Text == ")" && top.openTok == "(") ||
						(t.Text == "]" && top.openTok == "[") ||
						(t.Text == "}" && (top.openTok == "{" || top.openTok == "${"))
					if matches {
						stack = stack[:len(stack)-1]
						if top.pushedScope && len(scopes) > 0 {
							scopes = scopes[:len(scopes)-1]
						}
						if t.Text == "}" && top.openTok == "{" && len(stack) > 0 {
							enc := &stack[len(stack)-1]
							if enc.openTok == "{" && enc.braceKind == BraceClass && !enc.inFieldInit &&
								(top.braceKind == BraceFunction || top.braceKind == BraceBlock) {
								enc.afterTypeColon = false
							}
						}
					}
				}
			}
		}
	}

	return out
}

// markBindingPositions marks the token indices in toks[from:to] that are
// binding target identifiers (leaving default value expressions unmarked).
func markBindingPositions(toks []JSToken, from, to int, marked []bool) {
	var ctx []byte
	inObj := func() bool { return len(ctx) > 0 && ctx[len(ctx)-1] == '{' }
	for i := from; i < to; {
		t := toks[i]
		if t.Kind == JSTokPunct {
			switch t.Text {
			case "{":
				ctx = append(ctx, '{')
				i++
				continue
			case "}":
				if len(ctx) > 0 && ctx[len(ctx)-1] == '{' {
					ctx = ctx[:len(ctx)-1]
				}
				i++
				if len(ctx) == 0 && i < to && toks[i].Kind == JSTokPunct && toks[i].Text == ":" {
					end := skipTSTypeAnnotation(toks[:to], i, true, false)
					for k := i; k < end; k++ {
						marked[k] = true
					}
					i = end
				}
				continue
			case "[":
				if inObj() {
					if end := matchBalancedDelim(toks[:to], i, "[", "]"); end >= 0 &&
						end+1 < to && toks[end+1].Kind == JSTokPunct && toks[end+1].Text == ":" {
						i = end + 2
						continue
					}
				}
				ctx = append(ctx, '[')
				i++
				continue
			case "]":
				if len(ctx) > 0 && ctx[len(ctx)-1] == '[' {
					ctx = ctx[:len(ctx)-1]
				}
				i++
				if len(ctx) == 0 && i < to && toks[i].Kind == JSTokPunct && toks[i].Text == ":" {
					end := skipTSTypeAnnotation(toks[:to], i, true, false)
					for k := i; k < end; k++ {
						marked[k] = true
					}
					i = end
				}
				continue
			case "=":
				i = skipDefaultExpr(toks[:to], i+1)
				continue
			case ":":
				if len(ctx) == 0 {
					end := skipTSTypeAnnotation(toks[:to], i, true, false)
					for k := i; k < end; k++ {
						marked[k] = true
					}
					i = end
					continue
				}
				i++
				continue
			}
			i++
			continue
		}
		if t.Kind == JSTokIdent {
			if inObj() && i+1 < to && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":" {
				marked[i] = true // object key is not a free ref either
				i += 2
				continue
			}
			marked[i] = true
			i++
			continue
		}
		i++
	}
}

// hasTopLevelKeyword reports whether toks contains any of the specified
// keywords at function-nesting depth 0 (outside function/arrow/method/class
// bodies, property accesses, property keys, and method names).
func hasTopLevelKeyword(toks []JSToken, wantReturn, wantAwait bool) bool {
	braces := ClassifyBraces(toks)
	var stack []BraceKind
	inFunc := func() bool {
		return slices.Contains(stack, BraceFunction)
	}
	inObjOrClassDirect := func() bool {
		return len(stack) > 0 && (stack[len(stack)-1] == BraceObject || stack[len(stack)-1] == BraceClass)
	}

	for i, t := range toks {
		if t.Kind == JSTokPunct {
			switch t.Text {
			case "{", "${":
				stack = append(stack, braces[i])
			case "}":
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
			continue
		}
		if t.Kind != JSTokIdent {
			continue
		}
		match := (wantReturn && t.Text == "return") || (wantAwait && t.Text == "await")
		if !match || inFunc() {
			continue
		}
		// Skip property access (`obj.return`, `obj?.await`, `this.#return`).
		if i > 0 && (isDotPunct(toks[i-1]) || (toks[i-1].Kind == JSTokPunct && toks[i-1].Text == "#")) {
			continue
		}
		// Skip property keys or labels (`{ return: 1 }`).
		if i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && toks[i+1].Text == ":" {
			continue
		}
		// A `return` statement cannot appear directly inside an object literal or class body
		// (only property/method/field names like `{ return: 1 }`, `{ return() {} }`,
		// `class C { return = 1; }`, `class C { static return = 2; }`).
		// Static initialization blocks (`class C { static { ... } }`) push BraceBlock,
		// so `inObjOrClassDirect()` is false there and `return` is still caught.
		if t.Text == "return" && inObjOrClassDirect() {
			continue
		}
		// Skip method names directly inside an object literal or class body (`{ await() {} }`, `class C { await<T>() {} }`).
		if inObjOrClassDirect() && i+1 < len(toks) && toks[i+1].Kind == JSTokPunct && (toks[i+1].Text == "(" || toks[i+1].Text == "<") {
			continue
		}
		// Skip `get await()` / `set await()` / `async await()` inside object/class.
		if inObjOrClassDirect() && i > 0 && toks[i-1].Kind == JSTokIdent &&
			(toks[i-1].Text == "get" || toks[i-1].Text == "set" || toks[i-1].Text == "async") {
			continue
		}
		return true
	}
	return false
}
