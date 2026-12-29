package spec

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggrep/regexp"
)

// Tag kinds.
const (
	TagIf      = "if"      // {#if expr}
	TagElseIf  = "elseif"  // {:else if expr}, in an if
	TagElse    = "else"    // {:else}
	TagEach    = "each"    // {#each expr as item, index}
	TagMatch   = "match"   // {#match subject}
	TagArm     = "arm"     // {:patterns}, in a match
	TagSnippet = "snippet" // {#snippet name(params)}
	TagEnd     = "end"     // {/if}, {/each}, {/match}, {/snippet}
	TagConst   = "const"   // {@const declaration}
	TagRender  = "render"  // {@render call}
	TagUse     = "use"     // {@use name key=expr ...}
	TagRaw     = "raw"     // {#raw}, text up to its {/raw} as it is
)

// Tag is a tag of a prompt: its kind; the block it opens, closes or is
// in, "if", "each", "match" or "snippet"; its bytes [Start, End); what it
// holds after its keyword; and [From, To), what it takes of the prompt:
// its line, when it stands on one with tags alone, and an arm's or an
// else's the spaces after it.
type Tag struct {
	Kind, Block string
	Start, End  int
	Arg         string
	From, To    int
}

// Script is a fenced block of JavaScript or TypeScript in a prompt: its bytes
// [Start, End), fences and all, its code, whether it runs only, and whether it
// is TypeScript.
type Script struct {
	Start, End int
	Code       string
	Run        bool
	TS         bool
}

// UseArg is one key=expr argument passed in a {@use name key=expr ...} tag.
type UseArg struct {
	Key, Expr string
}

// scriptFence is a fenced block of JavaScript or TypeScript, on lines of its
// own: its info string, js, javascript, ts, or typescript, with run for one
// run only, its code, and its closing fence.
var scriptFence = regexp.MustCompile("(?m)^[ \t]*```[ \t]*(js|javascript|ts|typescript)([ \t]+run)?[ \t]*\n((?s:.*?))^[ \t]*```[ \t]*(?:\n|$)")

// fences are the fenced blocks of JavaScript or TypeScript in body, in order,
// raw blocks or not.
func fences(body string) []Script {
	var out []Script
	for _, m := range scriptFence.FindAllStringSubmatchIndex(body, -1) {
		lang := body[m[2]:m[3]]
		out = append(out, Script{
			Start: m[0],
			End:   m[1],
			Code:  body[m[6]:m[7]],
			Run:   m[4] >= 0,
			TS:    lang == "ts" || lang == "typescript",
		})
	}
	return out
}

// scriptAt is the script that i, a byte of the prompt, is in.
func scriptAt(scripts []Script, i int) (Script, bool) {
	for _, s := range scripts {
		if i >= s.Start && i < s.End {
			return s, true
		}
	}
	return Script{}, false
}

var (
	openTagRe  = regexp.MustCompile(`^#(if|each|match|snippet|raw)(?:\s+(.*?))?\s*$`)
	closeTagRe = regexp.MustCompile(`^/(if|each|match|snippet|raw)\s*$`)
	atTagRe    = regexp.MustCompile(`^@(const|render|use)(?:\s+(.*?))?\s*$`)
	elseTagRe  = regexp.MustCompile(`^:else(?:\s+if(?:\s+(.*?))?)?\s*$`)
)

// rawTagRe is a raw block's start or end, which pair up within one.
var rawTagRe = regexp.MustCompile(`\{([#/])raw\s*\}`)

// scan finds body's tags and its {{…}}s, but for those in a script's code
// or a raw block, and its scripts, but for those in a raw block.
func scan(body string) ([]Tag, []Placeholder, []Script) {
	var tags []Tag
	var holes []Placeholder
	scripts := fences(body)
	var open []string
	for i := 0; i < len(body); i++ {
		if body[i] != '{' {
			continue
		}
		if sc, ok := scriptAt(scripts, i); ok {
			i = sc.End - 1
			continue
		}
		if strings.HasPrefix(body[i:], "{{") {
			end := closingDouble(body, i+2)
			if end < 0 {
				continue
			}
			h := Placeholder{Start: i, End: end + 2}
			if in := strings.TrimSpace(body[i+2 : end]); IsName(in) {
				h.Name = in
			} else {
				h.Expr = in
			}
			holes = append(holes, h)
			i = end + 1
			continue
		}
		if i+1 >= len(body) || !strings.ContainsRune("#/@:", rune(body[i+1])) {
			continue
		}
		end := closingBrace(body, i+1)
		if end < 0 {
			continue
		}
		t, ok := tagOf(body[i+1:end], open)
		if !ok {
			continue
		}
		t.Start, t.End = i, end+1
		if t.Kind == TagRaw {
			tags = append(tags, t)
			from, to := rawEnd(body, t.End)
			if from < 0 {
				from, to = len(body), len(body)
			} else {
				tags = append(tags, Tag{Kind: TagEnd, Block: TagRaw, Start: from, End: to})
			}
			scripts = slices.DeleteFunc(scripts, func(s Script) bool { return s.Start >= t.End && s.Start < from })
			i = to - 1
			continue
		}
		switch t.Kind {
		case TagIf, TagEach, TagMatch, TagSnippet:
			open = append(open, t.Block)
		case TagEnd:
			if len(open) > 0 {
				open = open[:len(open)-1]
			}
		}
		tags = append(tags, t)
		i = end
	}
	for i := range tags {
		tags[i].From, tags[i].To = tags[i].Start, tags[i].End
		if k := tags[i].Kind; k == TagArm || k == TagElse || k == TagElseIf {
			rest := body[tags[i].End:]
			tags[i].To = tags[i].End + len(rest) - len(strings.TrimLeft(rest, " \t"))
		}
	}
	standalone(body, tags)
	return tags, holes, scripts
}

func rawEnd(body string, from int) (int, int) {
	depth := 1
	for _, m := range rawTagRe.FindAllStringSubmatchIndex(body[from:], -1) {
		if body[from+m[2]] == '#' {
			depth++
		} else if depth--; depth == 0 {
			return from + m[0], from + m[1]
		}
	}
	return -1, -1
}

func tagOf(in string, open []string) (Tag, bool) {
	inner := ""
	if len(open) > 0 {
		inner = open[len(open)-1]
	}
	if m := openTagRe.FindStringSubmatch(in); m != nil {
		return Tag{Kind: map[string]string{"if": TagIf, "each": TagEach, "match": TagMatch, "snippet": TagSnippet, "raw": TagRaw}[m[1]], Block: m[1], Arg: m[2]}, true
	}
	if m := closeTagRe.FindStringSubmatch(in); m != nil {
		return Tag{Kind: TagEnd, Block: m[1]}, true
	}
	if m := atTagRe.FindStringSubmatch(in); m != nil {
		return Tag{Kind: map[string]string{"const": TagConst, "render": TagRender, "use": TagUse}[m[1]], Arg: m[2]}, true
	}
	if in[0] != ':' || inner == "" {
		return Tag{}, false
	}
	if m := elseTagRe.FindStringSubmatch(in); m != nil {
		if strings.HasPrefix(strings.TrimSpace(in[len(":else"):]), "if") {
			return Tag{Kind: TagElseIf, Block: inner, Arg: m[1]}, true
		}
		return Tag{Kind: TagElse, Block: inner}, true
	}
	if inner == TagMatch {
		return Tag{Kind: TagArm, Block: inner, Arg: strings.TrimSpace(in[1:])}, true
	}
	return Tag{}, false
}

func standalone(body string, tags []Tag) {
	for i := 0; i < len(tags); {
		lineStart := strings.LastIndexByte(body[:tags[i].Start], '\n') + 1
		j, at := i, lineStart
		for j < len(tags) && strings.TrimSpace(body[at:tags[j].Start]) == "" && !strings.Contains(body[at:tags[j].Start], "\n") {
			at = tags[j].End
			j++
		}
		lineEnd := strings.IndexByte(body[at:], '\n')
		if lineEnd < 0 {
			lineEnd = len(body) - at
		}
		if j > i && strings.TrimSpace(body[at:at+lineEnd]) == "" {
			tags[i].From = lineStart
			for k := i; k < j; k++ {
				tags[k].To = min(at+lineEnd+1, len(body))
				if k+1 < j {
					tags[k].To = tags[k+1].Start
				}
			}
		}
		i = max(j, i+1)
	}
}

func closingBrace(s string, from int) int {
	depth := 1
	var quote byte
	var tmplHoles []int
	for i := from; i < len(s); i++ {
		c := s[i]
		if c == '\n' {
			return -1
		}
		if quote == '`' {
			switch {
			case c == '\\':
				i++
			case c == '`':
				quote = 0
			case c == '$' && i+1 < len(s) && s[i+1] == '{':
				tmplHoles = append(tmplHoles, 0)
				quote = 0
				i++
			}
			continue
		}
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '{':
			if len(tmplHoles) > 0 {
				tmplHoles[len(tmplHoles)-1]++
			} else {
				depth++
			}
		case c == '}':
			if len(tmplHoles) > 0 {
				if tmplHoles[len(tmplHoles)-1] == 0 {
					tmplHoles = tmplHoles[:len(tmplHoles)-1]
					quote = '`'
				} else {
					tmplHoles[len(tmplHoles)-1]--
				}
			} else {
				if depth--; depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func closingDouble(s string, from int) int {
	depth := 0
	var quote byte
	var tmplHoles []int
	for i := from; i < len(s); i++ {
		c := s[i]
		if c == '\n' {
			return -1
		}
		if quote == '`' {
			switch {
			case c == '\\':
				i++
			case c == '`':
				quote = 0
			case c == '$' && i+1 < len(s) && s[i+1] == '{':
				tmplHoles = append(tmplHoles, 0)
				quote = 0
				i++
			}
			continue
		}
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '{':
			if len(tmplHoles) > 0 {
				tmplHoles[len(tmplHoles)-1]++
			} else {
				depth++
			}
		case c == '}':
			if len(tmplHoles) > 0 {
				if tmplHoles[len(tmplHoles)-1] == 0 {
					tmplHoles = tmplHoles[:len(tmplHoles)-1]
					quote = '`'
				} else {
					tmplHoles[len(tmplHoles)-1]--
				}
			} else if depth == 0 {
				if i+1 < len(s) && s[i+1] == '}' {
					return i
				}
				return -1
			} else {
				depth--
			}
		}
	}
	return -1
}

// Tags are body's tags, in order.
func Tags(body string) []Tag { tags, _, _ := scan(body); return tags }

// Placeholders are body's {{…}}s, in order, but for those in a script's
// code or a raw block.
func Placeholders(body string) []Placeholder { _, holes, _ := scan(body); return holes }

// Scripts are the fenced blocks of JavaScript in body, in order, but for
// those in a raw block.
func Scripts(body string) []Script { _, _, scripts := scan(body); return scripts }

// Node is a piece of a prompt read: text, a {{…}}, a script, a tag of its
// own or a block with what it holds.
type Node struct {
	Kind string // "text", "hole", "script", or a tag's kind
	Text string // text's; a hole's name or expression; a script's code; a tag's
	Raw  string // a hole as written, braces and all
	Name bool   // a hole holds a name alone
	Run  bool   // a script only runs
	TS   bool   // a script is TypeScript
	NL   bool   // a script's block ended a line
	// if's branches, the last's cond "" for else; each's iterable, item
	// and index, its body and else; match's subject and arms; snippet's
	// name, params and body; use's target meta prompt name (Expr) and args (UseArgs).
	Branches     []IfBranch
	Expr, As, At string
	Body, Empty  []*Node
	Arms         []Arm
	UseArgs      []UseArg
}

// IfBranch is one arm of an {#if} block.
type IfBranch struct {
	Cond string
	Body []*Node
}

// Arm is one arm of a {#match} block.
type Arm struct {
	Patterns []string
	Body     []*Node
}

// WalkNodes calls fn for each node in nodes and all nested block nodes.
func WalkNodes(nodes []*Node, fn func(*Node)) {
	for _, n := range nodes {
		fn(n)
		for _, b := range n.Branches {
			WalkNodes(b.Body, fn)
		}
		for _, a := range n.Arms {
			WalkNodes(a.Body, fn)
		}
		WalkNodes(n.Body, fn)
		WalkNodes(n.Empty, fn)
	}
}

// piece is a tag, a hole or a script, by where it is in the prompt.
type piece struct {
	from, to int
	tag      *Tag
	hole     *Placeholder
	script   *Script
}

// ParseBody reads body into its AST nodes.
func ParseBody(body string) ([]*Node, error) {
	return ParseBodyWith(body, nil)
}

// ParseBodyWith reads body into its AST nodes, validating {@use} target names
// with validUseName (defaulting to ValidName when nil).
func ParseBodyWith(body string, validUseName func(string) bool) ([]*Node, error) {
	tags, holes, scripts := scan(body)
	var pieces []piece
	for i := range tags {
		pieces = append(pieces, piece{from: tags[i].From, to: tags[i].To, tag: &tags[i]})
	}
	for i := range holes {
		pieces = append(pieces, piece{from: holes[i].Start, to: holes[i].End, hole: &holes[i]})
	}
	for i := range scripts {
		pieces = append(pieces, piece{from: scripts[i].Start, to: scripts[i].End, script: &scripts[i]})
	}
	slices.SortFunc(pieces, func(a, b piece) int { return a.from - b.from })
	p := &parser{body: body, pieces: pieces, validUseName: validUseName}
	nodes, stop, err := p.run()
	if err != nil {
		return nil, err
	}
	if stop != nil {
		return nil, fmt.Errorf("%s with no block open", tagText(stop))
	}
	return nodes, nil
}

type parser struct {
	body         string
	pieces       []piece
	validUseName func(string) bool
	i, at        int
}

func (p *parser) run() ([]*Node, *Tag, error) {
	var nodes []*Node
	for ; p.i < len(p.pieces); p.i++ {
		pc := p.pieces[p.i]
		if pc.from > p.at {
			nodes = append(nodes, &Node{Kind: "text", Text: p.body[p.at:pc.from]})
		}
		p.at = max(p.at, pc.to)
		switch {
		case pc.hole != nil:
			nodes = append(nodes, &Node{Kind: "hole", Text: pc.hole.Name + pc.hole.Expr, Name: pc.hole.Name != "",
				Raw: p.body[pc.hole.Start:pc.hole.End]})
		case pc.script != nil:
			nodes = append(nodes, piecesScriptText(p.body, pc.script))
		default:
			t := pc.tag
			switch t.Kind {
			case TagElse, TagElseIf, TagArm, TagEnd:
				return nodes, t, nil
			case TagConst, TagRender:
				if t.Arg == "" {
					return nil, nil, fmt.Errorf("%s needs what to %s", tagText(t), t.Kind)
				}
				nodes = append(nodes, &Node{Kind: t.Kind, Text: t.Arg, NL: strings.HasSuffix(p.body[t.From:t.To], "\n")})
			case TagUse:
				if t.Arg == "" {
					return nil, nil, fmt.Errorf("%s needs a meta prompt name", tagText(t))
				}
				name, useArgs, err := parseUseArgsWith(t.Arg, p.validUseName)
				if err != nil {
					return nil, nil, fmt.Errorf("%s: %w", tagText(t), err)
				}
				nodes = append(nodes, &Node{Kind: TagUse, Text: t.Arg, Expr: name, UseArgs: useArgs, NL: strings.HasSuffix(p.body[t.From:t.To], "\n")})
			default:
				p.i++
				n, err := p.block(t)
				if err != nil {
					return nil, nil, err
				}
				nodes = append(nodes, n)
			}
		}
	}
	if p.at < len(p.body) {
		nodes = append(nodes, &Node{Kind: "text", Text: p.body[p.at:]})
		p.at = len(p.body)
	}
	return nodes, nil, nil
}

func piecesScriptText(body string, sc *Script) *Node {
	return &Node{
		Kind: "script",
		Text: sc.Code,
		Run:  sc.Run,
		TS:   sc.TS,
		NL:   strings.HasSuffix(body[sc.Start:sc.End], "\n"),
	}
}

// parseUseArgs parses `<name>` followed by zero or more `key=expr` pairs
// separated by top-level whitespace.
func parseUseArgs(raw string) (string, []UseArg, error) {
	return parseUseArgsWith(raw, nil)
}

func parseUseArgsWith(raw string, validName func(string) bool) (string, []UseArg, error) {
	isDefault := validName == nil
	if isDefault {
		validName = ValidName
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil, fmt.Errorf("missing meta prompt name")
	}
	i := 0
	for i < len(s) && !isSpace(s[i]) {
		i++
	}
	name := s[:i]
	if !validName(name) {
		if isDefault {
			return "", nil, fmt.Errorf("invalid meta prompt name %q", name)
		}
		return "", nil, fmt.Errorf("invalid name %q", name)
	}

	var args []UseArg
	seen := map[string]bool{}
	for i < len(s) {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		keyStart := i
		for i < len(s) && s[i] != '=' && !isSpace(s[i]) {
			i++
		}
		key := s[keyStart:i]
		if i >= len(s) || s[i] != '=' {
			return "", nil, fmt.Errorf("expected key=expr near %q", key)
		}
		if !IsName(key) {
			return "", nil, fmt.Errorf("invalid argument name %q", key)
		}
		if seen[key] {
			return "", nil, fmt.Errorf("duplicate argument %q", key)
		}
		seen[key] = true
		i++ // skip '='
		if i >= len(s) || isSpace(s[i]) {
			return "", nil, fmt.Errorf("argument %q: missing value", key)
		}

		exprStart := i
		paren, brack, brace := 0, 0, 0
		var quote byte
		var tmplHoles []int
		for i < len(s) {
			c := s[i]
			if quote == '`' {
				switch {
				case c == '\\':
					if i+1 >= len(s) {
						return "", nil, fmt.Errorf("argument %q: unclosed template literal", key)
					}
					i += 2
				case c == '`':
					quote = 0
					i++
				case c == '$' && i+1 < len(s) && s[i+1] == '{':
					tmplHoles = append(tmplHoles, 0)
					quote = 0
					i += 2
				default:
					i++
				}
				continue
			}
			if quote != 0 {
				if c == '\\' {
					if i+1 >= len(s) {
						return "", nil, fmt.Errorf("argument %q: unclosed quote", key)
					}
					i += 2
					continue
				}
				if c == quote {
					quote = 0
				}
				i++
				continue
			}
			switch c {
			case '\'', '"', '`':
				quote = c
				i++
			case '(':
				paren++
				i++
			case ')':
				if paren == 0 {
					return "", nil, fmt.Errorf("argument %q: unexpected ')'", key)
				}
				paren--
				i++
			case '[':
				brack++
				i++
			case ']':
				if brack == 0 {
					return "", nil, fmt.Errorf("argument %q: unexpected ']'", key)
				}
				brack--
				i++
			case '{':
				if len(tmplHoles) > 0 {
					tmplHoles[len(tmplHoles)-1]++
				} else {
					brace++
				}
				i++
			case '}':
				if len(tmplHoles) > 0 {
					if tmplHoles[len(tmplHoles)-1] == 0 {
						tmplHoles = tmplHoles[:len(tmplHoles)-1]
						quote = '`'
					} else {
						tmplHoles[len(tmplHoles)-1]--
					}
				} else {
					if brace == 0 {
						return "", nil, fmt.Errorf("argument %q: unexpected '}'", key)
					}
					brace--
				}
				i++
			default:
				if isSpace(c) && paren == 0 && brack == 0 && brace == 0 && len(tmplHoles) == 0 {
					goto doneExpr
				}
				i++
			}
		}
	doneExpr:
		if quote != 0 || paren != 0 || brack != 0 || brace != 0 || len(tmplHoles) != 0 {
			return "", nil, fmt.Errorf("argument %q: unclosed quote or bracket", key)
		}
		expr := s[exprStart:i]
		if expr == "" {
			return "", nil, fmt.Errorf("argument %q: missing value", key)
		}
		args = append(args, UseArg{Key: key, Expr: expr})
	}
	return name, args, nil
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func (p *parser) block(open *Tag) (*Node, error) {
	n := &Node{Kind: open.Kind}
	if open.Kind == TagRaw && open.Arg != "" {
		return nil, fmt.Errorf("%s: a raw block takes nothing after raw", tagText(open))
	}
	if open.Arg == "" && open.Kind != TagRaw {
		return nil, fmt.Errorf("%s needs %s", tagText(open), map[string]string{"if": "a condition", "each": "a list", "match": "what to match", "snippet": "a name"}[open.Block])
	}
	body, stop, err := p.run()
	if err != nil {
		return nil, err
	}
	end := func(stop *Tag) error {
		switch {
		case stop == nil:
			return fmt.Errorf("%s has no {/%s}", tagText(open), open.Block)
		case stop.Kind != TagEnd:
			return fmt.Errorf("%s in %s", tagText(stop), tagText(open))
		case stop.Block != open.Block:
			return fmt.Errorf("{/%s} closes %s", stop.Block, tagText(open))
		}
		return nil
	}
	switch open.Kind {
	case TagIf:
		n.Branches = []IfBranch{{Cond: open.Arg, Body: body}}
		for stop != nil && (stop.Kind == TagElseIf || stop.Kind == TagElse) {
			cond := stop.Arg
			if stop.Kind == TagElseIf && cond == "" {
				return nil, fmt.Errorf("{:else if} in %s needs a condition", tagText(open))
			}
			if n.Branches[len(n.Branches)-1].Cond == "" {
				return nil, fmt.Errorf("%s after {:else} in %s", tagText(stop), tagText(open))
			}
			p.i++
			if body, stop, err = p.run(); err != nil {
				return nil, err
			}
			n.Branches = append(n.Branches, IfBranch{Cond: cond, Body: body})
		}
	case TagEach:
		var err error
		if n.Expr, n.As, n.At, err = eachParts(open.Arg); err != nil {
			return nil, fmt.Errorf("%s: %w", tagText(open), err)
		}
		n.Body = body
		if stop != nil && stop.Kind == TagElse {
			p.i++
			if n.Empty, stop, err = p.run(); err != nil {
				return nil, err
			}
		}
	case TagMatch:
		n.Expr = open.Arg
		if strings.TrimSpace(nodesText(body)) != "" {
			return nil, fmt.Errorf("%s: text before its first {:pattern}", tagText(open))
		}
		for stop != nil && (stop.Kind == TagArm || stop.Kind == TagElse) {
			pats := stop.Arg
			if stop.Kind == TagElse || pats == "else" {
				pats = "_"
			}
			if !patternList.MatchString(pats) {
				return nil, fmt.Errorf("%s: {:%s} is not a pattern", tagText(open), stop.Arg)
			}
			p.i++
			if body, stop, err = p.run(); err != nil {
				return nil, err
			}
			n.Arms = append(n.Arms, Arm{Patterns: patternOne.FindAllString(pats, -1), Body: body})
		}
		if len(n.Arms) == 0 && stop != nil && stop.Kind == TagEnd {
			return nil, fmt.Errorf("%s has no arms", tagText(open))
		}
	case TagSnippet:
		m := snippetRe.FindStringSubmatch(open.Arg)
		if m == nil {
			return nil, fmt.Errorf("%s: a snippet is name(params)", tagText(open))
		}
		n.Expr, n.As, n.Body = m[1], m[2], body
	case TagRaw:
		n.Kind, n.Text = "text", nodesText(body)
	}
	if err := end(stop); err != nil {
		return nil, err
	}
	return n, nil
}

var snippetRe = regexp.MustCompile(`^([A-Za-z_$][\w$]*)\s*\((.*)\)\s*$`)

func eachParts(arg string) (list, item, index string, err error) {
	at := lastTopLevel(arg, " as ")
	if at < 0 {
		return "", "", "", fmt.Errorf("an each is list as item")
	}
	list, rest := strings.TrimSpace(arg[:at]), strings.TrimSpace(arg[at+4:])
	if k := strings.LastIndexByte(rest, '('); k > 0 && strings.HasSuffix(rest, ")") && topLevel(rest, k) {
		rest = strings.TrimSpace(rest[:k])
	}
	if c := lastTopLevel(rest, ","); c >= 0 {
		item, index = strings.TrimSpace(rest[:c]), strings.TrimSpace(rest[c+1:])
	} else {
		item = rest
	}
	if list == "" || item == "" {
		return "", "", "", fmt.Errorf("an each is list as item")
	}
	return list, item, index, nil
}

func lastTopLevel(s, sep string) int {
	last := -1
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep && topLevel(s, i) {
			last = i
		}
	}
	return last
}

func topLevel(s string, i int) bool {
	depth := 0
	var quote byte
	for j := 0; j < i; j++ {
		c := s[j]
		switch {
		case quote != 0:
			if c == '\\' {
				j++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case strings.IndexByte("([{", c) >= 0:
			depth++
		case strings.IndexByte(")]}", c) >= 0:
			depth--
		}
	}
	return depth == 0 && quote == 0
}

func nodesText(nodes []*Node) string {
	var b strings.Builder
	for _, n := range nodes {
		if n.Kind == "text" {
			b.WriteString(n.Text)
		} else {
			b.WriteString("x")
		}
	}
	return b.String()
}

func tagText(t *Tag) string {
	switch t.Kind {
	case TagEnd:
		return "{/" + t.Block + "}"
	case TagElse:
		return "{:else}"
	case TagElseIf:
		return "{:else if " + t.Arg + "}"
	case TagArm:
		return "{:" + t.Arg + "}"
	case TagConst:
		return "{@const " + t.Arg + "}"
	case TagRender:
		return "{@render " + t.Arg + "}"
	case TagUse:
		return "{@use " + t.Arg + "}"
	}
	return strings.TrimSpace("{#"+t.Block+" "+t.Arg) + "}"
}

// patternWord is one pattern of a match's arm, and patternList an arm's
// patterns, joined by |.
var (
	patternWord = `"[^"\n]*"|(?:-?\d+(?:\.\d+)?)?\.\.=?(?:-?\d+(?:\.\d+)?)?|[^\s|"]+`
	patternList = regexp.MustCompile(`^\s*(?:` + patternWord + `)(?:\s*\|\s*(?:` + patternWord + `))*\s*$`)
	patternOne  = regexp.MustCompile(patternWord)
	rangeWord   = regexp.MustCompile(`^(-?\d+(?:\.\d+)?)?\.\.(=)?(-?\d+(?:\.\d+)?)?$`)
)

// Matches reports whether value matches pattern, as the compiled test of
// it does: what the arms of a match cover is worked out by it.
func Matches(pattern, value string) bool {
	switch {
	case pattern == "_":
		return true
	case len(pattern) >= 2 && pattern[0] == '"':
		return pattern[1:len(pattern)-1] == value
	}
	if m := rangeWord.FindStringSubmatch(pattern); m != nil {
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return false
		}
		if m[1] != "" {
			if lo, _ := strconv.ParseFloat(m[1], 64); v < lo {
				return false
			}
		}
		if m[3] != "" {
			hi, _ := strconv.ParseFloat(m[3], 64)
			return v < hi || (m[2] == "=" && v == hi)
		}
		return true
	}
	return pattern == value
}

// CheckPattern finds what is wrong with pattern p for arg, nil for any
// other subject: a range of what is not a number, or a value the
// argument does not take, or spells another way, which no call matches.
func CheckPattern(arg *Arg, p string) error {
	if p == "_" || p == `""` || arg == nil {
		return nil
	}
	if rangeWord.MatchString(p) && p != ".." {
		if arg.Type != Integer && arg.Type != Number {
			return fmt.Errorf("%s: a range matches only numbers", p)
		}
		return nil
	}
	v := strings.Trim(p, `"`)
	as, err := arg.Convert(v)
	if err != nil {
		return err
	}
	if as != v {
		return fmt.Errorf("%s: a call gives it as %s", p, as)
	}
	return nil
}
