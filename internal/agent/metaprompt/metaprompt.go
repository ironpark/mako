// Package metaprompt parses, validates, compiles, and expands Meta Prompts v2
// using a sandboxed QuickJS runtime (qngg). Pure-Go parsing, metadata, static
// validation, completion, and plain substitution live in subpackage spec.
package metaprompt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

// Type is the kind of value an argument takes.
type Type = spec.Type

const (
	String  = spec.String
	Text    = spec.Text
	Integer = spec.Integer
	Number  = spec.Number
	Boolean = spec.Boolean
	Select  = spec.Select
	File    = spec.File
	Files   = spec.Files
	Branch  = spec.Branch
	Agent   = spec.Agent
	List    = spec.List
)

// Types are the types an argument can take in UI pickers and documentation.
var Types = spec.Types

// Mode controls how an expanded meta prompt is handled by the caller.
type Mode = spec.Mode

const (
	ModePrompt   = spec.ModePrompt
	ModeWorkflow = spec.ModeWorkflow
)

// Scope identifies where a meta prompt was loaded from.
type Scope = spec.Scope

const (
	ScopeBuiltin = spec.ScopeBuiltin
	ScopeUser    = spec.ScopeUser
	ScopeProject = spec.ScopeProject
)

// Arg is an argument a meta prompt takes.
type Arg = spec.Arg

// Placeholder is a {{…}} in a meta prompt's body.
type Placeholder = spec.Placeholder

// What the caret may be in, not yet closed, for an editor to complete.
const (
	CompleteName    = spec.CompleteName
	CompleteSubject = spec.CompleteSubject
	CompleteTag     = spec.CompleteTag
	CompleteArm     = spec.CompleteArm
)

// Completion is what the end of a text is in, not yet closed.
type Completion = spec.Completion

// Tag kinds.
const (
	TagIf      = spec.TagIf
	TagElseIf  = spec.TagElseIf
	TagElse    = spec.TagElse
	TagEach    = spec.TagEach
	TagMatch   = spec.TagMatch
	TagArm     = spec.TagArm
	TagSnippet = spec.TagSnippet
	TagEnd     = spec.TagEnd
	TagConst   = spec.TagConst
	TagRender  = spec.TagRender
	TagRaw     = spec.TagRaw
	TagUse     = spec.TagUse
)

// AtTags are the {@...} tag names offered by editor completion.
var AtTags = spec.AtTags

// Tag is a tag of a meta prompt.
type Tag = spec.Tag

// Script is a fenced block of JavaScript or TypeScript in a meta prompt.
type Script = spec.Script

// UseArg is a single key=expr argument of a {@use} tag.
type UseArg = spec.UseArg

// Node is a parsed AST node of a meta prompt body.
type Node = spec.Node

// IfBranch is one branch of an {#if} block.
type IfBranch = spec.IfBranch

// Arm is one arm of a {#match} block.
type Arm = spec.Arm

// ErrorKind says what is wrong with a call's arguments.
type ErrorKind = spec.ErrorKind

const (
	Missing  = spec.Missing
	Extra    = spec.Extra
	Twice    = spec.Twice
	BadValue = spec.BadValue
	Unquoted = spec.Unquoted
)

// ArgError is what is wrong with a call's arguments.
type ArgError = spec.ArgError

// Call is a meta prompt called from a draft: //name and its arguments.
type Call = spec.Call

// Broken is a meta prompt file that did not read, and why.
type Broken = spec.Broken

// Compiled is a compiled meta prompt JavaScript program and its syntax checks.
type Compiled = spec.Compiled

// JSCheck is a snippet of JavaScript validated at parse time.
type JSCheck = spec.JSCheck

// Builtins are the variables every meta prompt may use, filled from the
// session it is sent to.
var Builtins = spec.Builtins

// MetaPrompt is a meta prompt with optional compiled runtime state.
type MetaPrompt struct {
	spec.MetaPrompt
	nodes []*spec.Node
	comp  *spec.Compiled
}

func Complete(before string) (Completion, bool) { return spec.Complete(before) }
func Closing(after string) int                  { return spec.Closing(after) }
func ClosingOne(after string) int               { return spec.ClosingOne(after) }
func IsName(s string) bool                      { return spec.IsName(s) }
func IsBuiltin(name string) bool                { return spec.IsBuiltin(name) }
func ValidName(name string) bool                { return spec.ValidName(name) }
func ParseCall(draft string) (Call, bool)       { return spec.ParseCall(draft) }
func ParseDraft(draft string) (Call, bool)      { return spec.ParseDraft(draft) }
func ParseStatic(name string, content []byte) (*spec.MetaPrompt, error) {
	return spec.ParseStatic(name, content)
}
func ParseMultiValue(raw string) ([]string, error) { return spec.ParseMultiValue(raw) }
func ParseMultiRest(raw string) ([]string, error)  { return spec.ParseMultiRest(raw) }
func Tags(body string) []Tag                       { return spec.Tags(body) }
func Placeholders(body string) []Placeholder       { return spec.Placeholders(body) }
func Scripts(body string) []Script                 { return spec.Scripts(body) }
func ParseBody(body string) ([]*Node, error)       { return spec.ParseBody(body) }
func WalkNodes(nodes []*Node, fn func(*Node))      { spec.WalkNodes(nodes, fn) }
func LocalsFromNodes(nodes []*Node) []string       { return spec.LocalsFromNodes(nodes) }
func Plain(nodes []*Node, m *MetaPrompt) bool      { return spec.Plain(nodes, &m.MetaPrompt) }
func NeedsFunction(code string) bool               { return spec.NeedsFunction(code) }
func NeedsTopLevelReturn(code string) bool         { return spec.NeedsTopLevelReturn(code) }

// Format is the file a meta prompt is kept in: its front matter, when it
// has anything to say, then its body. Parse reads it back as it was.
func Format(m *MetaPrompt) []byte { return spec.Format(&m.MetaPrompt) }

// Locals are the names body defines: each's items and indexes, consts,
// snippets and their parameters, and what its scripts define; for an
// editor to colour.
func Locals(body string) []string {
	nodes, err := spec.ParseBody(body)
	if err != nil {
		return nil
	}
	spec.WalkNodes(nodes, func(n *spec.Node) {
		if n.Kind == "script" && n.TS {
			if js, err := transpileTSBlock(n.Text); err == nil {
				n.Text = js
				n.TS = false
			}
		}
	})
	return spec.LocalsFromNodes(nodes)
}

// Parse reads a meta prompt named name from its file's content, transpiling
// TypeScript blocks, compiling the body, and validating all JavaScript in
// QuickJS.
func Parse(name string, content []byte) (*MetaPrompt, error) {
	sm, err := spec.ParseMetadata(name, content)
	if err != nil {
		return nil, err
	}
	m := &MetaPrompt{MetaPrompt: *sm}
	nodes, comp, err := m.prepare()
	if err != nil {
		return nil, err
	}
	m.nodes, m.comp = nodes, comp
	return m, nil
}

// Validate parses and validates a meta prompt including QuickJS syntax checks.
func Validate(name string, content []byte) error {
	_, err := Parse(name, content)
	return err
}

// ParseMetadata reads a meta prompt's front matter, metadata, and raw body
// without compiling expressions or instantiating a JavaScript runtime.
func ParseMetadata(name string, content []byte) (*MetaPrompt, error) {
	sm, err := spec.ParseMetadata(name, content)
	if err != nil {
		return nil, err
	}
	return &MetaPrompt{MetaPrompt: *sm}, nil
}

// Expand binds args and fills the meta prompt without a live Mako host.
func (m *MetaPrompt) Expand(ctx context.Context, args string, builtins map[string]string) (string, error) {
	return m.ExpandWith(ctx, args, builtins, nil)
}

// ExpandWith binds args and fills the meta prompt with an optional host bridge
// for mako.* calls.
func (m *MetaPrompt) ExpandWith(ctx context.Context, args string, builtins map[string]string, host Host) (string, error) {
	values, err := m.BindArgs(args)
	if err != nil {
		return "", err
	}
	return m.FillWith(ctx, values, builtins, host)
}

// Load reads the meta prompt name from dir.
func Load(dir, name string) (*MetaPrompt, error) {
	return loadWith(dir, name, Parse)
}

// LoadMetadata reads the meta prompt name's front matter and raw body from dir
// without compiling expressions or instantiating a JavaScript runtime.
func LoadMetadata(dir, name string) (*MetaPrompt, error) {
	return loadWith(dir, name, ParseMetadata)
}

func loadWith(dir, name string, parse func(string, []byte) (*MetaPrompt, error)) (*MetaPrompt, error) {
	if !ValidName(name) {
		return nil, errors.New("a meta prompt's name must start with a letter or digit and use only letters, digits, '.', '_' or '-'")
	}
	path := filepath.Join(dir, name+".md")
	body, err := os.ReadFile(path)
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

// LoadDir reads the meta prompts in dir, by name in order, and those of its
// files that did not read. A missing dir has none.
func LoadDir(dir string) ([]*MetaPrompt, []Broken) {
	return loadDirWith(dir, Load)
}

// LoadDirMetadata reads the meta prompts' metadata in dir, by name in order,
// and those of its files whose front matter did not read, without compiling
// bodies or instantiating a JavaScript runtime. A missing dir has none.
func LoadDirMetadata(dir string) ([]*MetaPrompt, []Broken) {
	return loadDirWith(dir, LoadMetadata)
}

func loadDirWith(dir string, load func(string, string) (*MetaPrompt, error)) ([]*MetaPrompt, []Broken) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	slices.Sort(paths)
	var out []*MetaPrompt
	var broken []Broken
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".md")
		m, err := load(dir, name)
		if err != nil {
			broken = append(broken, Broken{Name: name, Path: path, Err: err})
			continue
		}
		out = append(out, m)
	}
	return out, broken
}
