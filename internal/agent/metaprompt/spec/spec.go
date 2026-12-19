// Package spec parses Meta Prompts (v2), validates their front matter and
// static syntax, binds call arguments, provides editor completions, and fills
// plain (non-scripted) meta prompts in pure Go without a JavaScript runtime.
package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ironpark/ggrep/regexp"
	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
)

// Type is the kind of value an argument takes.
type Type string

const (
	String  Type = "string"  // any text on one line
	Text    Type = "text"    // any text, lines and all
	Integer Type = "integer" // a whole number
	Number  Type = "number"  // any number
	Boolean Type = "boolean" // true or false, yes or no
	Select  Type = "select"  // one of its options
	File    Type = "file"    // a single file path
	Files   Type = "files"   // a list of file paths ([]string)
	Branch  Type = "branch"  // a git branch name
	Agent   Type = "agent"   // an agent or agent:profile target
	List    Type = "list"    // a list of strings ([]string)
)

// HasOptions reports whether t picks one value from predefined options.
func (t Type) HasOptions() bool { return t == Select }

// IsMulti reports whether t holds a slice of string values.
func (t Type) IsMulti() bool { return t == Files || t == List }

// Types are the types an argument can take in UI pickers and documentation.
var Types = []Type{String, Text, Integer, Number, Boolean, Select, File, Files, Branch, Agent, List}

// Mode controls how a meta prompt's output is used by Mako.
type Mode string

const (
	ModePrompt   Mode = "prompt"   // default: renders a prompt to send to the agent
	ModeWorkflow Mode = "workflow" // orchestrated workflow that may act via mako.* without sending a prompt
)

// Scope identifies where a meta prompt was loaded from.
type Scope string

const (
	ScopeBuiltin Scope = "builtin" // shipped with Mako
	ScopeUser    Scope = "user"    // ~/.mako/meta-prompts
	ScopeProject Scope = "project" // <repo>/.mako/meta-prompts
)

// Arg is an argument a meta prompt takes.
type Arg struct {
	Name        string   `yaml:"name"`
	Type        Type     `yaml:"type,omitempty"`
	Description string   `yaml:"description,omitempty"`
	Required    bool     `yaml:"required,omitempty"`
	Default     *string  `yaml:"default,omitempty"`
	Options     []string `yaml:"options,omitempty,flow"`
	// Rest has the last argument take the rest of a call as it is typed
	// (or as a token list for files/list), so free text needs no quotes.
	Rest bool `yaml:"rest,omitempty"`
}

// MetaPrompt is a meta prompt's metadata and body.
type MetaPrompt struct {
	Name        string   `yaml:"-"`
	Path        string   `yaml:"-"` // "" for a built-in
	Scope       Scope    `yaml:"-"`
	Builtin     bool     `yaml:"-"`
	Description string   `yaml:"description,omitempty"`
	Agents      []string `yaml:"agents,omitempty,flow"`
	Tags        []string `yaml:"tags,omitempty,flow"`
	Mode        Mode     `yaml:"mode,omitempty"`
	Args        []Arg    `yaml:"args,omitempty"`
	Body        string   `yaml:"-"`
	nodes       []*Node
}

// ParsedNodes returns the AST nodes snapshot captured when m was parsed via
// ParseStatic or SetParsedNodes, or nil if m was only metadata-parsed.
func (m *MetaPrompt) ParsedNodes() []*Node { return m.nodes }

// SetParsedNodes stores an immutable parse-time AST snapshot on m.
func (m *MetaPrompt) SetParsedNodes(nodes []*Node) {
	if nodes == nil {
		m.nodes = nil
		return
	}
	m.nodes = nodes
}

// Builtins are the variables every meta prompt may use, filled from the
// session it is sent to.
var Builtins = []string{"agent", "profile", "model", "project", "branch", "repo", "date"}

// namePattern is how a name is spelt: an argument's, a built-in
// variable's, or the one a {#match} matches.
const namePattern = `[A-Za-z_][A-Za-z0-9_-]*`

var (
	argName     = regexp.MustCompile(`^` + namePattern + `$`)
	validNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	validTagRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

const maxTags = 16

// Placeholder is a {{…}} in a meta prompt's body: its bytes [Start, End),
// braces and all, and what it holds: a name alone, or an expression.
type Placeholder struct {
	Start, End int
	Name, Expr string
}

// What the caret may be in, not yet closed, for an editor to complete.
const (
	CompleteName    = "name"    // {{name, a placeholder's
	CompleteSubject = "subject" // {#match name, a match's subject
	CompleteTag     = "tag"     // {#, {/ or {@, a tag begun
	CompleteArm     = "arm"     // {:, an arm or an else of the block it is in
)

// AtTags are the {@...} tag names offered by editor completion.
var AtTags = []string{"const", "render", "use"}

// Completion is what the end of a text is in, not yet closed: its kind;
// where its { is, and where what is typed in it starts; what is typed; and
// the innermost block open there, "if", "each", "match" or "snippet", with
// a match's subject.
type Completion struct {
	Kind         string
	Brace, Start int
	Typed        string
	Open, Block  string
}

var (
	openName    = regexp.MustCompile(`\{\{\s*(` + namePattern + `)?$`)
	openSubject = regexp.MustCompile(`\{#match\s+(` + namePattern + `)?$`)
	openTag     = regexp.MustCompile(`\{([#/@][A-Za-z]*)$`)
	openArm     = regexp.MustCompile(`\{:\s*([^{}\n]*)$`)
	closing     = regexp.MustCompile(`^\s*\}\}`)
	closingOne  = regexp.MustCompile(`^\s*\}`)
)

// Complete finds what the end of before is in, not yet closed; ok is
// false when it is in none.
func Complete(before string) (c Completion, ok bool) {
	found := func(kind string, m []int) (Completion, bool) {
		c := Completion{Kind: kind, Brace: m[0], Start: len(before)}
		c.Open, c.Block = openBlock(before[:m[0]])
		if m[2] >= 0 {
			c.Start, c.Typed = m[2], before[m[2]:m[3]]
		}
		return c, true
	}
	if open, _ := openBlock(before); open == TagRaw {
		// What a raw block holds is text: all it can take is its end.
		if m := openTag.FindStringSubmatchIndex(before); m != nil && strings.HasPrefix(before[m[2]:], "/") {
			return found(CompleteTag, m)
		}
		return Completion{}, false
	}
	if m := openArm.FindStringSubmatchIndex(before); m != nil {
		if open, _ := openBlock(before[:m[0]]); open != "" && open != "snippet" {
			return found(CompleteArm, m)
		}
	}
	if m := openSubject.FindStringSubmatchIndex(before); m != nil {
		return found(CompleteSubject, m)
	}
	if m := openTag.FindStringSubmatchIndex(before); m != nil {
		return found(CompleteTag, m)
	}
	if m := openName.FindStringSubmatchIndex(before); m != nil {
		return found(CompleteName, m)
	}
	return Completion{}, false
}

// openBlock is the innermost block open at the end of s, "" for none,
// with a match's subject.
func openBlock(s string) (block, subject string) {
	var open []Tag
	for _, t := range Tags(s) {
		switch t.Kind {
		case TagIf, TagEach, TagMatch, TagSnippet, TagRaw:
			open = append(open, t)
		case TagEnd:
			if len(open) > 0 {
				open = open[:len(open)-1]
			}
		}
	}
	if len(open) == 0 {
		return "", ""
	}
	t := open[len(open)-1]
	if t.Kind == TagMatch {
		return t.Block, t.Arg
	}
	return t.Block, ""
}

// Closing is how long the }} that after begins with is, spaces before it
// and all; 0 when it begins with none.
func Closing(after string) int {
	if m := closing.FindStringIndex(after); m != nil {
		return m[1]
	}
	return 0
}

// ClosingOne is how long the } that after begins with is, spaces before it
// and all; 0 when it begins with none.
func ClosingOne(after string) int {
	if m := closingOne.FindStringIndex(after); m != nil {
		return m[1]
	}
	return 0
}

// IsName reports whether s is spelt as a name: an argument's or built-in
// variable's; a block's subject spelt otherwise is JavaScript.
func IsName(s string) bool { return argName.MatchString(s) }

// IsBuiltin reports whether name is one of the built-in variables.
func IsBuiltin(name string) bool { return slices.Contains(Builtins, name) }

// ValidName reports whether name is a valid meta prompt name: starts with an
// ASCII letter or digit, followed by up to 63 ASCII letters, digits, '.', '_', or '-'.
func ValidName(name string) bool { return validNameRe.MatchString(name) }

// ParseMetadata reads a meta prompt's front matter, metadata, and raw body
// without parsing tags, compiling expressions, or instantiating a JavaScript
// runtime.
func ParseMetadata(name string, content []byte) (*MetaPrompt, error) {
	m := &MetaPrompt{Name: name}
	front, body, err := split(content)
	if err != nil {
		return nil, err
	}
	if len(front) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(front))
		dec.KnownFields(true)
		if err := dec.Decode(m); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("front matter: %w", err)
		}
	}
	m.Body = body
	return m, m.checkMetadata()
}

// ParseStatic reads a meta prompt and checks its front matter, tags, names,
// scopes, and match patterns statically in pure Go without instantiating a
// JavaScript runtime.
func ParseStatic(name string, content []byte) (*MetaPrompt, error) {
	m, err := ParseMetadata(name, content)
	if err != nil {
		return nil, err
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		return nil, err
	}
	if _, err := m.Compile(nodes); err != nil {
		return nil, err
	}
	if nodes == nil {
		nodes = []*Node{}
	}
	m.nodes = nodes
	return m, nil
}

// split parts a file into its front matter and the body after it.
func split(content []byte) (front []byte, body string, err error) {
	s := strings.ReplaceAll(string(content), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return nil, s, nil
	}
	rest := s[len("---\n"):]
	end := -1
	if strings.HasPrefix(rest, "---\n") || rest == "---" {
		end = 0
	} else if i := strings.Index(rest, "\n---\n"); i >= 0 {
		end = i + 1
	} else if strings.HasSuffix(rest, "\n---") {
		end = len(rest) - len("---")
	}
	if end < 0 {
		return nil, "", errors.New("front matter has no closing ---")
	}
	front = []byte(rest[:end])
	body = strings.TrimPrefix(rest[end:], "---")
	return front, strings.TrimPrefix(body, "\n"), nil
}

// checkMetadata validates front matter fields and arguments, applying defaults
// and normalizing tags and mode without parsing or compiling the body.
func (m *MetaPrompt) checkMetadata() error {
	m.Mode = Mode(strings.TrimSpace(string(m.Mode)))
	if m.Mode == "" {
		m.Mode = ModePrompt
	} else if m.Mode != ModePrompt && m.Mode != ModeWorkflow {
		return fmt.Errorf("mode: unknown mode %q (want %q or %q)", m.Mode, ModePrompt, ModeWorkflow)
	}

	if len(m.Tags) > 0 {
		seenTags := make(map[string]bool, len(m.Tags))
		normalized := make([]string, 0, len(m.Tags))
		for _, raw := range m.Tags {
			tag := strings.ToLower(strings.TrimSpace(raw))
			if !validTagRe.MatchString(tag) {
				return fmt.Errorf("tag %q: must match ^[a-z0-9][a-z0-9_-]{0,31}$", raw)
			}
			if seenTags[tag] {
				continue
			}
			seenTags[tag] = true
			normalized = append(normalized, tag)
		}
		if len(normalized) > maxTags {
			return fmt.Errorf("tags: at most %d tags allowed (got %d)", maxTags, len(normalized))
		}
		m.Tags = normalized
	}

	seen := map[string]bool{}
	for i := range m.Args {
		a := &m.Args[i]
		if !argName.MatchString(a.Name) {
			return fmt.Errorf("argument %q: not a name", a.Name)
		}
		if seen[a.Name] {
			return fmt.Errorf("argument %q: given twice", a.Name)
		}
		if IsBuiltin(a.Name) {
			return fmt.Errorf("argument %q: a built-in variable has that name", a.Name)
		}
		if isHostBinding(a.Name) {
			return fmt.Errorf("argument %q: reserved for mako host scripts", a.Name)
		}
		if isCompilerInternal(a.Name) {
			return fmt.Errorf("argument %q: reserved for internal compiler use", a.Name)
		}
		seen[a.Name] = true

		if a.Type == Type("choice") {
			return fmt.Errorf("arg %q: type \"choice\" was removed in Meta Prompts v2; use \"select\"", a.Name)
		}
		if a.Type == "" {
			if len(a.Options) > 0 {
				a.Type = Select
			} else {
				a.Type = String
			}
		}
		if !slices.Contains(Types, a.Type) {
			return fmt.Errorf("argument %q: no type %q", a.Name, a.Type)
		}
		if a.Type.HasOptions() && len(a.Options) == 0 {
			return fmt.Errorf("argument %q: a %s needs options", a.Name, a.Type)
		}
		if !a.Type.HasOptions() && len(a.Options) > 0 {
			return fmt.Errorf("argument %q: only a select has options", a.Name)
		}
		if a.Rest && i != len(m.Args)-1 {
			return fmt.Errorf("argument %q: only the last argument takes the rest", a.Name)
		}
		if a.Rest && a.Type != String && a.Type != Text && a.Type != Files && a.Type != List {
			return fmt.Errorf("argument %q: only string, text, files, or list takes the rest", a.Name)
		}
		if a.Default != nil {
			if a.Type.IsMulti() {
				vals, err := ParseMultiValue(*a.Default)
				if err != nil {
					return fmt.Errorf("argument %q: default: %w", a.Name, &ArgError{Kind: BadValue, Arg: a.Name, Value: *a.Default, Type: a.Type})
				}
				formatted := formatMultiDefault(vals)
				a.Default = &formatted
			} else {
				v, err := a.Convert(*a.Default)
				if err != nil {
					return fmt.Errorf("argument %q: default: %w", a.Name, err)
				}
				a.Default = &v
			}
		}
	}
	return nil
}

// formatMultiDefault formats a multi-value slice so ParseMultiValue round-trips
// it losslessly.
func formatMultiDefault(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	needsJSON := false
	for i, v := range vals {
		if v == "" || strings.TrimSpace(v) != v || strings.ContainsAny(v, ",\"'\n\r") || (i == 0 && strings.HasPrefix(v, "[")) {
			needsJSON = true
			break
		}
	}
	if needsJSON {
		b, _ := json.Marshal(vals)
		return string(b)
	}
	return strings.Join(vals, ", ")
}

// For reports whether the meta prompt is for agent, started with profile.
func (m *MetaPrompt) For(agent, profile string) bool {
	if len(m.Agents) == 0 {
		return true
	}
	for _, a := range m.Agents {
		name, prof := agentspec.SplitTarget(a)
		if name == agent && (prof == "" || prof == profile) {
			return true
		}
	}
	return false
}

// Usage is the meta prompt's arguments as a call shows them: <name:type>
// for those required, [name:type=default] for the rest.
func (m *MetaPrompt) Usage() string {
	parts := make([]string, len(m.Args))
	for i, a := range m.Args {
		kind := string(a.Type)
		if a.Type.HasOptions() {
			kind = strings.Join(a.Options, "|")
		}
		if a.Rest {
			kind += "…"
		}
		switch {
		case a.Required:
			parts[i] = "<" + a.Name + ":" + kind + ">"
		case a.Default != nil:
			parts[i] = "[" + a.Name + ":" + kind + "=" + *a.Default + "]"
		default:
			parts[i] = "[" + a.Name + ":" + kind + "]"
		}
	}
	return strings.Join(parts, " ")
}

// ErrorKind says what is wrong with a call's arguments.
type ErrorKind int

const (
	Missing  ErrorKind = iota // a required argument has no value
	Extra                     // more values than arguments
	Twice                     // an argument given twice
	BadValue                  // a value the argument's type does not take
	Unquoted                  // a quote left open
)

// ArgError is what is wrong with a call's arguments.
type ArgError struct {
	Kind  ErrorKind
	Arg   string
	Value string
	// Type and Options are what the argument takes, for BadValue.
	Type    Type
	Options []string
}

func (e *ArgError) Error() string {
	switch e.Kind {
	case Missing:
		return fmt.Sprintf("%s: required", e.Arg)
	case Extra:
		return fmt.Sprintf("%q: more values than arguments", e.Value)
	case Twice:
		return fmt.Sprintf("%s: given twice", e.Arg)
	case BadValue:
		if e.Type.HasOptions() {
			return fmt.Sprintf("%s: %q is not one of %s", e.Arg, e.Value, strings.Join(e.Options, ", "))
		}
		return fmt.Sprintf("%s: %q is not a valid %s", e.Arg, e.Value, e.Type)
	case Unquoted:
		return "a quote is not closed"
	}
	return "bad arguments"
}

// Convert checks v is a value of the argument's type, and returns its canonical
// string representation.
func (a *Arg) Convert(v string) (string, error) {
	bad := &ArgError{Kind: BadValue, Arg: a.Name, Value: v, Type: a.Type, Options: a.Options}
	switch a.Type {
	case String:
		if strings.ContainsAny(v, "\n\r") {
			return "", bad
		}
	case File, Agent:
		if strings.ContainsAny(v, "\n\r") {
			return "", bad
		}
		return strings.TrimSpace(v), nil
	case Branch:
		if strings.ContainsAny(v, "\n\r") {
			return "", bad
		}
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "-") {
			return "", bad
		}
		return trimmed, nil
	case Files, List:
		vals, err := ParseMultiValue(v)
		if err != nil {
			return "", bad
		}
		return strings.Join(vals, ", "), nil
	case Integer:
		trimmed := strings.TrimSpace(v)
		if _, err := strconv.ParseInt(trimmed, 10, 64); err != nil {
			return "", bad
		}
		return trimmed, nil
	case Number:
		trimmed := strings.TrimSpace(v)
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", bad
		}
		return trimmed, nil
	case Boolean:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "yes", "y", "on", "1":
			return "true", nil
		case "false", "no", "n", "off", "0":
			return "false", nil
		}
		return "", bad
	case Select:
		trimmed := strings.TrimSpace(v)
		for _, o := range a.Options {
			if strings.EqualFold(o, trimmed) {
				return o, nil
			}
		}
		return "", bad
	}
	return v, nil
}

// Values returns every discrete value a can take, or nil when unbounded.
func (a *Arg) Values() []string {
	if a == nil {
		return nil
	}
	var out []string
	switch a.Type {
	case Select:
		out = slices.Clone(a.Options)
	case Boolean:
		out = []string{"true", "false"}
	default:
		return nil
	}
	if !a.Required && a.Default == nil {
		out = append(out, "")
	}
	return out
}

// Call is a meta prompt called from a draft: //name and its arguments.
type Call struct {
	Name string
	Args string // what follows the name
}

// ParseCall reads a draft that calls a meta prompt: two slashes, the name,
// then its arguments. It reports false for any other draft, including bare "//".
func ParseCall(draft string) (Call, bool) {
	c, ok := ParseDraft(draft)
	return c, ok && c.Name != ""
}

// ParseDraft reads a composer draft that calls or begins calling a meta prompt
// (including bare "//" for autocomplete prefix matching). It reports false for
// any other draft.
func ParseDraft(draft string) (Call, bool) {
	if !strings.HasPrefix(draft, "//") {
		return Call{}, false
	}
	rest := draft[2:]
	i := strings.IndexAny(rest, " \t\n")
	if i < 0 {
		return Call{Name: rest}, true
	}
	return Call{Name: rest[:i], Args: rest[i+1:]}, rest[:i] != ""
}

// ParseMultiValue parses a multi-value argument string (files or list) into a
// slice of strings. Empty/whitespace input returns an empty slice. If trimmed
// input starts with '[', it is decoded strictly as a JSON array of strings.
// Otherwise it splits on commas outside single/double quotes, preserving commas
// inside quotes, unquoting quoted items, and rejecting unclosed quotes.
func ParseMultiValue(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return []string{}, nil
	}
	if strings.HasPrefix(s, "[") {
		return parseJSONStringArray(s)
	}
	out := []string{}
	start := 0
	var quote byte
	for i := 0; i <= len(s); i++ {
		if i < len(s) {
			c := s[i]
			switch {
			case quote == '\'':
				if c == '\'' {
					quote = 0
				}
				continue
			case quote == '"':
				if c == '\\' && i+1 < len(s) {
					i++
				} else if c == '"' {
					quote = 0
				}
				continue
			case c == '\'' || c == '"':
				quote = c
				continue
			case c != ',':
				continue
			}
		} else if quote != 0 {
			return nil, errors.New("unclosed quote in multi-value argument")
		}
		chunk := strings.TrimSpace(s[start:i])
		start = i + 1
		if chunk == "" {
			continue
		}
		val, err := unquoteItem(chunk)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
	}
	return out, nil
}

// ParseMultiRest parses a rest: true multi-value argument string into a slice
// of strings. Empty/whitespace input returns an empty slice. If trimmed input
// starts with '[', it is decoded strictly as a JSON array of strings. Otherwise
// it splits on whitespace and/or commas outside single/double quotes.
func ParseMultiRest(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return []string{}, nil
	}
	if strings.HasPrefix(s, "[") {
		return parseJSONStringArray(s)
	}
	out := []string{}
	i := 0
	for i < len(s) {
		for i < len(s) && isMultiRestSep(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		var b strings.Builder
		var quote byte
		for i < len(s) {
			c := s[i]
			switch {
			case quote == '\'':
				if c == '\'' {
					quote = 0
				} else {
					b.WriteByte(c)
				}
				i++
			case quote == '"':
				if c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
					b.WriteByte(s[i+1])
					i += 2
				} else if c == '"' {
					quote = 0
					i++
				} else {
					b.WriteByte(c)
					i++
				}
			case c == '\'' || c == '"':
				quote = c
				i++
			case c == '\\' && i+1 < len(s) && strings.IndexByte(" \t\n\r,'\"\\", s[i+1]) >= 0:
				b.WriteByte(s[i+1])
				i += 2
			case isMultiRestSep(c):
				goto doneToken
			default:
				b.WriteByte(c)
				i++
			}
		}
	doneToken:
		if quote != 0 {
			return nil, errors.New("unclosed quote in multi-value argument")
		}
		out = append(out, b.String())
	}
	return out, nil
}

func isMultiRestSep(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ','
}

func parseJSONStringArray(s string) ([]string, error) {
	var raw []any
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("invalid JSON string array: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid JSON string array: trailing content")
	}
	if raw == nil {
		return nil, errors.New("invalid JSON string array")
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		str, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("JSON array element %d is not a string", i)
		}
		out[i] = str
	}
	return out, nil
}

func unquoteItem(s string) (string, error) {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		case quote == '"':
			if c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				b.WriteByte(s[i+1])
				i++
			} else if c == '"' {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote = c
		default:
			b.WriteByte(c)
		}
	}
	if quote != 0 {
		return "", errors.New("unclosed quote in multi-value argument")
	}
	return b.String(), nil
}

// Bind gives each of the meta prompt's arguments its string value from a call's
// arguments. Multi-value arguments are joined with ", ".
func (m *MetaPrompt) Bind(args string) (map[string]string, error) {
	bound, err := m.BindArgs(args)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(bound))
	for k, v := range bound {
		switch tv := v.(type) {
		case []string:
			out[k] = strings.Join(tv, ", ")
		case string:
			out[k] = tv
		default:
			out[k] = fmt.Sprint(tv)
		}
	}
	return out, nil
}

// BindArgs gives each of the meta prompt's arguments its value from a call's
// arguments: []string for files/list arguments and converted strings for scalar
// arguments.
func (m *MetaPrompt) BindArgs(args string) (map[string]any, error) {
	values := map[string]any{}
	rest := m.restArg()
	next := 0 // the argument the next positional value is for

	nextPositional := func() *Arg {
		for next < len(m.Args) {
			if _, given := values[m.Args[next].Name]; !given {
				return &m.Args[next]
			}
			next++
		}
		return nil
	}

	allowBracketFor := func(rem string) bool {
		rem = strings.TrimLeft(rem, " \t\n")
		if rem == "" {
			return false
		}
		if rem[0] == '[' {
			a := nextPositional()
			return a != nil && !a.Rest && a.Type.IsMulti()
		}
		if eq := unquotedEqualsBeforeSpace(rem); eq > 0 && eq+1 < len(rem) && rem[eq+1] == '[' {
			a := m.ArgByName(rem[:eq])
			return a != nil && !a.Rest && a.Type.IsMulti()
		}
		return false
	}

	bindArg := func(a *Arg, raw string) error {
		if a.Type.IsMulti() {
			vals, err := parseCallMultiArg(raw, a)
			if err != nil {
				return err
			}
			values[a.Name] = vals
			return nil
		}
		unquoted, err := unquoteShellWord(raw)
		if err != nil {
			return &ArgError{Kind: Unquoted}
		}
		conv, err := a.Convert(unquoted)
		if err != nil {
			return err
		}
		values[a.Name] = conv
		return nil
	}

	take := func(raw string) error {
		if eq := unquotedEquals(raw); eq > 0 {
			name, rawVal := raw[:eq], raw[eq+1:]
			if a := m.ArgByName(name); a != nil && !a.Rest {
				if _, given := values[name]; given {
					return &ArgError{Kind: Twice, Arg: name}
				}
				return bindArg(a, rawVal)
			}
		} else if len(raw) > 0 && raw[0] != '[' {
			// Preserve v1 shell-word named-argument handling for quoted words
			// such as "who=Ada" when `who` is a declared non-rest argument.
			if unquoted, err := unquoteShellWord(raw); err == nil {
				if name, v, ok := strings.Cut(unquoted, "="); ok {
					if a := m.ArgByName(name); a != nil && !a.Rest {
						if _, given := values[name]; given {
							return &ArgError{Kind: Twice, Arg: name}
						}
						if a.Type.IsMulti() {
							vals, perr := ParseMultiValue(v)
							if perr != nil {
								return &ArgError{Kind: BadValue, Arg: a.Name, Value: v, Type: a.Type}
							}
							values[name] = vals
							return nil
						}
						conv, cerr := a.Convert(v)
						if cerr != nil {
							return cerr
						}
						values[name] = conv
						return nil
					}
				}
			}
		}
		a := nextPositional()
		if a == nil {
			unquoted, err := unquoteShellWord(raw)
			if err != nil {
				return &ArgError{Kind: Unquoted}
			}
			return &ArgError{Kind: Extra, Value: unquoted}
		}
		if err := bindArg(a, raw); err != nil {
			return err
		}
		next++
		return nil
	}

	if rest == nil {
		rem := args
		for {
			raw, end, ok, err := nextCallWord(rem, allowBracketFor(rem))
			if err != nil {
				return nil, err
			}
			if !ok {
				break
			}
			if err := take(raw); err != nil {
				return nil, err
			}
			rem = rem[end:]
		}
	} else {
		rem := args
		for m.waiting(values, rest) {
			raw, end, ok, err := nextCallWord(rem, allowBracketFor(rem))
			if err != nil {
				return nil, err
			}
			if !ok {
				rem = ""
				break
			}
			if err := take(raw); err != nil {
				return nil, err
			}
			rem = rem[end:]
		}
		if v := strings.TrimSpace(rem); v != "" {
			if rest.Type.IsMulti() {
				vals, err := ParseMultiRest(v)
				if err != nil {
					return nil, &ArgError{Kind: BadValue, Arg: rest.Name, Value: v, Type: rest.Type}
				}
				values[rest.Name] = vals
			} else {
				conv, err := rest.Convert(v)
				if err != nil {
					return nil, err
				}
				values[rest.Name] = conv
			}
		}
	}

	for _, a := range m.Args {
		if _, given := values[a.Name]; given {
			continue
		}
		switch {
		case a.Default != nil:
			if a.Type.IsMulti() {
				vals, err := ParseMultiValue(*a.Default)
				if err != nil {
					return nil, &ArgError{Kind: BadValue, Arg: a.Name, Value: *a.Default, Type: a.Type}
				}
				values[a.Name] = vals
			} else {
				values[a.Name] = *a.Default
			}
		case a.Required:
			return nil, &ArgError{Kind: Missing, Arg: a.Name}
		default:
			if a.Type.IsMulti() {
				values[a.Name] = []string{}
			} else {
				values[a.Name] = ""
			}
		}
	}
	return values, nil
}

// NormalizeValues validates and normalizes argument values (from BindArgs,
// mako.use, or raw maps) into raw display strings and typed runtime values
// ([]string for multi-value, float64 for integer/number, bool for boolean,
// string for all other scalars).
func (m *MetaPrompt) NormalizeValues(values map[string]any) (raw map[string]string, typed map[string]any, err error) {
	raw = make(map[string]string, len(m.Args))
	typed = make(map[string]any, len(m.Args))

	for i := range m.Args {
		a := &m.Args[i]
		v, given := values[a.Name]
		if !given || v == nil {
			if a.Default != nil {
				if a.Type.IsMulti() {
					vals, perr := ParseMultiValue(*a.Default)
					if perr != nil {
						return nil, nil, &ArgError{Kind: BadValue, Arg: a.Name, Value: *a.Default, Type: a.Type}
					}
					typed[a.Name] = vals
					raw[a.Name] = strings.Join(vals, ", ")
				} else {
					r, t, cerr := normalizeScalarString(a, *a.Default)
					if cerr != nil {
						return nil, nil, cerr
					}
					raw[a.Name] = r
					typed[a.Name] = t
				}
				continue
			}
			if a.Required {
				return nil, nil, &ArgError{Kind: Missing, Arg: a.Name}
			}
			if a.Type.IsMulti() {
				typed[a.Name] = []string{}
				raw[a.Name] = ""
			} else {
				typed[a.Name] = ""
				raw[a.Name] = ""
			}
			continue
		}

		if a.Type.IsMulti() {
			vals, merr := normalizeMulti(a, v)
			if merr != nil {
				return nil, nil, merr
			}
			typed[a.Name] = vals
			raw[a.Name] = strings.Join(vals, ", ")
			continue
		}

		r, t, serr := normalizeScalar(a, v)
		if serr != nil {
			return nil, nil, serr
		}
		raw[a.Name] = r
		typed[a.Name] = t
	}
	return raw, typed, nil
}

func normalizeMulti(a *Arg, v any) ([]string, error) {
	bad := func(val string) error {
		return &ArgError{Kind: BadValue, Arg: a.Name, Value: val, Type: a.Type}
	}
	switch tv := v.(type) {
	case []string:
		if tv == nil {
			return []string{}, nil
		}
		return slices.Clone(tv), nil
	case []any:
		out := make([]string, len(tv))
		for i, elem := range tv {
			switch e := elem.(type) {
			case string:
				out[i] = e
			case bool:
				out[i] = strconv.FormatBool(e)
			case int:
				out[i] = strconv.Itoa(e)
			case int64:
				out[i] = strconv.FormatInt(e, 10)
			case float64:
				if math.IsNaN(e) || math.IsInf(e, 0) {
					return nil, bad(fmt.Sprint(elem))
				}
				out[i] = strconv.FormatFloat(e, 'f', -1, 64)
			case json.Number:
				out[i] = e.String()
			default:
				return nil, bad(fmt.Sprint(elem))
			}
		}
		return out, nil
	case string:
		vals, err := ParseMultiValue(tv)
		if err != nil {
			return nil, bad(tv)
		}
		return vals, nil
	default:
		return nil, bad(fmt.Sprint(v))
	}
}

func normalizeScalar(a *Arg, v any) (string, any, error) {
	bad := func(val string) error {
		return &ArgError{Kind: BadValue, Arg: a.Name, Value: val, Type: a.Type, Options: a.Options}
	}
	switch a.Type {
	case Integer, Number:
		var cand string
		switch tv := v.(type) {
		case string:
			if tv == "" && !a.Required && a.Default == nil {
				return "", "", nil
			}
			cand = tv
		case int:
			cand = strconv.Itoa(tv)
		case int8:
			cand = strconv.FormatInt(int64(tv), 10)
		case int16:
			cand = strconv.FormatInt(int64(tv), 10)
		case int32:
			cand = strconv.FormatInt(int64(tv), 10)
		case int64:
			cand = strconv.FormatInt(tv, 10)
		case uint:
			cand = strconv.FormatUint(uint64(tv), 10)
		case uint8:
			cand = strconv.FormatUint(uint64(tv), 10)
		case uint16:
			cand = strconv.FormatUint(uint64(tv), 10)
		case uint32:
			cand = strconv.FormatUint(uint64(tv), 10)
		case uint64:
			cand = strconv.FormatUint(tv, 10)
		case float32:
			f := float64(tv)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return "", nil, bad(fmt.Sprint(tv))
			}
			cand = formatFloatCandidate(a.Type, f)
		case float64:
			if math.IsNaN(tv) || math.IsInf(tv, 0) {
				return "", nil, bad(fmt.Sprint(tv))
			}
			cand = formatFloatCandidate(a.Type, tv)
		case json.Number:
			cand = tv.String()
		default:
			return "", nil, bad(fmt.Sprint(v))
		}
		return normalizeScalarString(a, cand)
	case Boolean:
		switch tv := v.(type) {
		case bool:
			return strconv.FormatBool(tv), tv, nil
		case string:
			if tv == "" && !a.Required && a.Default == nil {
				return "", "", nil
			}
			return normalizeScalarString(a, tv)
		default:
			return "", nil, bad(fmt.Sprint(v))
		}
	default:
		s, ok := v.(string)
		if !ok {
			return "", nil, bad(fmt.Sprint(v))
		}
		if a.Type == Select && s == "" && !a.Required && a.Default == nil && !slices.Contains(a.Options, "") {
			return "", "", nil
		}
		return normalizeScalarString(a, s)
	}
}

func formatFloatCandidate(typ Type, f float64) string {
	// float64(math.MaxInt64) rounds up to 2^63 (9223372036854775808.0), which
	// overflows int64(f); use strict `< float64(1<<63)` to stay within int64.
	const maxInt64Exclusive = float64(1 << 63)
	if typ == Integer && math.Trunc(f) == f && f >= math.MinInt64 && f < maxInt64Exclusive {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func normalizeScalarString(a *Arg, s string) (string, any, error) {
	conv, err := a.Convert(s)
	if err != nil {
		return "", nil, err
	}
	switch a.Type {
	case Integer, Number:
		f, perr := strconv.ParseFloat(conv, 64)
		if perr != nil {
			return "", nil, &ArgError{Kind: BadValue, Arg: a.Name, Value: s, Type: a.Type}
		}
		return conv, f, nil
	case Boolean:
		return conv, conv == "true", nil
	default:
		return conv, conv, nil
	}
}

// restArg is the argument that takes the rest of a call, nil for none.
func (m *MetaPrompt) restArg() *Arg {
	if n := len(m.Args); n > 0 && m.Args[n-1].Rest {
		return &m.Args[n-1]
	}
	return nil
}

// waiting reports whether an argument before rest has no value yet.
func (m *MetaPrompt) waiting(values map[string]any, rest *Arg) bool {
	for _, a := range m.Args {
		if a.Name == rest.Name {
			return false
		}
		if _, given := values[a.Name]; !given {
			return true
		}
	}
	return false
}

// nextCallWord reads the next raw token from s, preserving quotes. When
// allowJSONBracket is true (the target argument is a multi-value files/list
// arg), balanced JSON array tokens ([...], or name=[...]) are kept intact as
// single words.
func nextCallWord(s string, allowJSONBracket bool) (raw string, end int, ok bool, err error) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
		i++
	}
	if i >= len(s) {
		return "", len(s), false, nil
	}
	start := i
	var quote byte
	seenEq := false
	for i < len(s) {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
			i++
		case quote == '"':
			if c == '\\' && i+1 < len(s) && strings.IndexByte(`"\$`, s[i+1]) >= 0 {
				i += 2
			} else if c == '"' {
				quote = 0
				i++
			} else {
				i++
			}
		case allowJSONBracket && c == '[' && (i == start || (seenEq && s[i-1] == '=')):
			if closeIdx := matchJSONBracket(s, i); closeIdx >= 0 && (closeIdx+1 == len(s) || s[closeIdx+1] == ' ' || s[closeIdx+1] == '\t' || s[closeIdx+1] == '\n') {
				return s[start : closeIdx+1], closeIdx + 1, true, nil
			}
			i++
		case c == '\'' || c == '"':
			quote = c
			i++
		case c == '\\' && i+1 < len(s) && strings.IndexByte(" \t\n'\"$", s[i+1]) >= 0:
			i += 2
		case c == ' ' || c == '\t' || c == '\n':
			return s[start:i], i, true, nil
		default:
			if c == '=' && !seenEq {
				seenEq = true
			}
			i++
		}
	}
	if quote != 0 {
		return "", len(s), false, &ArgError{Kind: Unquoted}
	}
	return s[start:i], i, true, nil
}

func unquotedEqualsBeforeSpace(s string) int {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '\\', ' ', '\t', '\n':
			return -1
		case '=':
			return i
		}
	}
	return -1
}

// matchJSONBracket finds the matching ']' for s[from] == '[', respecting JSON
// string literals and nested brackets. Returns -1 if unbalanced.
func matchJSONBracket(s string, from int) int {
	depth := 0
	inStr := false
	for i := from; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// unquotedEquals returns the index of the first '=' in raw if no quote or
// backslash precedes it; -1 otherwise.
func unquotedEquals(raw string) int {
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\'', '"', '\\':
			return -1
		case '=':
			return i
		}
	}
	return -1
}

func unquoteShellWord(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	words, err := agentspec.SplitArgs(raw)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return "", nil
	}
	return words[0], nil
}

// parseCallMultiArg parses a raw call token for a multi-value (files/list) arg.
func parseCallMultiArg(raw string, a *Arg) ([]string, error) {
	candidate := raw
	if len(raw) >= 2 && ((raw[0] == '\'' && raw[len(raw)-1] == '\'') || (raw[0] == '"' && raw[len(raw)-1] == '"')) {
		if inner, ok := unwrapSingleOuterQuote(raw); ok && strings.HasPrefix(strings.TrimSpace(inner), "[") {
			candidate = inner
		}
	}
	vals, err := ParseMultiValue(candidate)
	if err != nil {
		return nil, &ArgError{Kind: BadValue, Arg: a.Name, Value: raw, Type: a.Type}
	}
	return vals, nil
}

// unwrapSingleOuterQuote returns the unquoted inner content if s is a single
// quote-wrapped string from index 0 to len(s)-1 with no intermediate close.
func unwrapSingleOuterQuote(s string) (string, bool) {
	if len(s) < 2 {
		return "", false
	}
	q := s[0]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s)-1; i++ {
		c := s[i]
		if q == '"' && c == '\\' && i+1 < len(s)-1 && strings.IndexByte(`"\$`, s[i+1]) >= 0 {
			i++
			b.WriteByte(s[i])
			continue
		}
		if c == q {
			return "", false
		}
		b.WriteByte(c)
	}
	return b.String(), true
}

// ArgByName returns the argument named name, or nil if none exists.
func (m *MetaPrompt) ArgByName(name string) *Arg {
	for i := range m.Args {
		if m.Args[i].Name == name {
			return &m.Args[i]
		}
	}
	return nil
}

// HasScripts reports whether the meta prompt needs JavaScript execution
// (scripts, control-flow tags, {@use}, or expression placeholders) rather than
// plain Go substitution. When m has a parsed AST snapshot, it uses it directly.
func (m *MetaPrompt) HasScripts() bool {
	if m.nodes != nil {
		return !Plain(m.nodes, m)
	}
	nodes, err := ParseBody(m.Body)
	return err == nil && !Plain(nodes, m)
}

// NeedsTrust reports whether a project-scoped meta prompt must pass repotrust
// verification before running. It fails closed: parse errors or any non-plain
// construct (scripts, expressions, control flow, {@use}) return true. When m
// has a parsed AST snapshot, it uses it directly.
func (m *MetaPrompt) NeedsTrust() bool {
	if m.nodes != nil {
		return !Plain(m.nodes, m)
	}
	nodes, err := ParseBody(m.Body)
	if err != nil {
		return true
	}
	return !Plain(nodes, m)
}

// FillPlainNodes substitutes plain (non-scripted) AST nodes using already
// normalized raw argument strings and built-in variables.
func (m *MetaPrompt) FillPlainNodes(nodes []*Node, raw map[string]string, builtins map[string]string) string {
	var b strings.Builder
	for _, n := range nodes {
		if n.Kind == "text" {
			b.WriteString(n.Text)
		} else if v, ok := raw[n.Text]; ok && m.ArgByName(n.Text) != nil {
			b.WriteString(v)
		} else {
			b.WriteString(builtins[n.Text])
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// FillPlain fills a plain (non-scripted) meta prompt in pure Go. It returns an
// error if the body has syntax errors, requires JavaScript execution, or has
// invalid/missing argument values.
func (m *MetaPrompt) FillPlain(values map[string]any, builtins map[string]string) (string, error) {
	nodes := m.nodes
	if nodes == nil {
		var err error
		nodes, err = ParseBody(m.Body)
		if err != nil {
			return "", err
		}
	}
	if !Plain(nodes, m) {
		return "", errors.New("meta prompt requires JavaScript runtime")
	}
	raw, _, err := m.NormalizeValues(values)
	if err != nil {
		return "", err
	}
	return m.FillPlainNodes(nodes, raw, builtins), nil
}

// ExpandPlain binds args and fills a plain (non-scripted) meta prompt in pure Go.
func (m *MetaPrompt) ExpandPlain(args string, builtins map[string]string) (string, error) {
	values, err := m.BindArgs(args)
	if err != nil {
		return "", err
	}
	return m.FillPlain(values, builtins)
}

// Broken is a meta prompt file that did not read, and why.
type Broken struct {
	Name, Path string
	Err        error
}

// LoadFile validates name and reads <dir>/<name>.md, returning its path and
// raw bytes.
func LoadFile(dir, name string) (path string, data []byte, err error) {
	if !ValidName(name) {
		return "", nil, fmt.Errorf("meta prompt name %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", name)
	}
	path = filepath.Join(dir, name+".md")
	data, err = os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	return path, data, nil
}

// LoadDir reads every *.md file in dir in sorted name order using load,
// returning loaded items and any broken entries. A missing dir has none.
func LoadDir[T any](dir string, load func(dir, name string) (T, error)) ([]T, []Broken) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	slices.Sort(paths)
	var out []T
	var broken []Broken
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".md")
		item, err := load(dir, name)
		if err != nil {
			broken = append(broken, Broken{Name: name, Path: path, Err: err})
			continue
		}
		out = append(out, item)
	}
	return out, broken
}

// LoadMetadata reads the meta prompt name's front matter and raw body from dir
// without parsing tags, compiling expressions, or instantiating a JavaScript
// runtime.
func LoadMetadata(dir, name string) (*MetaPrompt, error) {
	return loadWith(dir, name, ParseMetadata)
}

// LoadStatic reads the meta prompt name from dir and validates its front matter
// and static syntax without instantiating a JavaScript runtime.
func LoadStatic(dir, name string) (*MetaPrompt, error) {
	return loadWith(dir, name, ParseStatic)
}

func loadWith(dir, name string, parse func(string, []byte) (*MetaPrompt, error)) (*MetaPrompt, error) {
	path, body, err := LoadFile(dir, name)
	if err != nil {
		return nil, err
	}
	m, err := parse(name, body)
	if err != nil {
		return nil, err
	}
	m.Path = path
	return m, nil
}

// LoadDirMetadata reads the meta prompts' metadata in dir, by name in order,
// and those of its files whose front matter did not read. A missing dir has none.
func LoadDirMetadata(dir string) ([]*MetaPrompt, []Broken) {
	return LoadDir(dir, LoadMetadata)
}

// LoadDirStatic reads the meta prompts in dir using static validation (without
// JavaScript compilation), by name in order, and those of its files that did
// not read. A missing dir has none.
func LoadDirStatic(dir string) ([]*MetaPrompt, []Broken) {
	return LoadDir(dir, LoadStatic)
}

// Format is the file a meta prompt is kept in: its front matter, when it
// has anything to say, then its body. Parse reads it back as it was.
func Format(m *MetaPrompt) []byte {
	front := *m
	if front.Mode == ModePrompt {
		front.Mode = "" // the default, left unsaid
	}
	front.Args = slices.Clone(m.Args)
	for i := range front.Args {
		if front.Args[i].Type == String {
			front.Args[i].Type = "" // the default, left unsaid
		}
	}
	body := strings.TrimRight(m.Body, "\n") + "\n"
	if m.Description == "" && len(m.Agents) == 0 && len(m.Tags) == 0 && front.Mode == "" && len(m.Args) == 0 {
		if strings.HasPrefix(body, "---\n") {
			return []byte("---\n---\n" + body) // so the body is not read as front matter
		}
		return []byte(body)
	}
	var buf bytes.Buffer
	buf.WriteString("---\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(&front)
	_ = enc.Close()
	buf.WriteString("---\n")
	buf.WriteString(body)
	return buf.Bytes()
}
