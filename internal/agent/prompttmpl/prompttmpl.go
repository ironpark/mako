// Package prompttmpl reads prompt templates and fills them in using a
// sandboxed QuickJS runtime (qngg). Pure-Go parsing, metadata, static
// validation, completion, and plain substitution live in subpackage spec.
package prompttmpl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent/prompttmpl/spec"
)

// Type is the kind of value an argument takes.
type Type = spec.Type

const (
	String  = spec.String
	Text    = spec.Text
	Integer = spec.Integer
	Number  = spec.Number
	Boolean = spec.Boolean
	Choice  = spec.Choice
	Select  = spec.Select
)

// Types are the types an argument can take in UI pickers and documentation.
var Types = spec.Types

// Arg is an argument a template takes.
type Arg = spec.Arg

// Placeholder is a {{…}} in a template's body.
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
)

// Tag is a tag of a prompt.
type Tag = spec.Tag

// Script is a fenced block of JavaScript or TypeScript in a prompt.
type Script = spec.Script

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

// Call is a template called from a draft: //name and its arguments.
type Call = spec.Call

// Broken is a template file that did not read, and why.
type Broken = spec.Broken

// Builtins are the variables every template may use, filled from the
// session it is sent to.
var Builtins = spec.Builtins

// Template is a prompt template with optional compiled runtime state.
type Template struct {
	spec.Template
	nodes []*spec.Node
	comp  *spec.Compiled
}

func Complete(before string) (Completion, bool) { return spec.Complete(before) }
func Closing(after string) int                  { return spec.Closing(after) }
func ClosingOne(after string) int               { return spec.ClosingOne(after) }
func IsName(s string) bool                      { return spec.IsName(s) }
func IsBuiltin(name string) bool                { return spec.IsBuiltin(name) }
func ParseCall(draft string) (Call, bool)       { return spec.ParseCall(draft) }
func ParseDraft(draft string) (Call, bool)      { return spec.ParseDraft(draft) }
func ValidName(name string) bool                { return spec.ValidName(name) }
func Tags(body string) []Tag                    { return spec.Tags(body) }
func Placeholders(body string) []Placeholder    { return spec.Placeholders(body) }
func Scripts(body string) []Script              { return spec.Scripts(body) }

// Format is the file a template is kept in: its front matter, when it
// has anything to say, then its prompt. Parse reads it back as it was.
func Format(t *Template) []byte { return spec.Format(&t.Template) }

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

// Parse reads a template named name from its file's content.
func Parse(name string, content []byte) (*Template, error) {
	st, err := spec.ParseMetadata(name, content)
	if err != nil {
		return nil, err
	}
	t := &Template{Template: *st}
	nodes, comp, err := t.prepare()
	if err != nil {
		return nil, err
	}
	t.nodes, t.comp = nodes, comp
	return t, nil
}

// ParseMetadata reads a template's front matter, metadata, and raw body
// without compiling expressions or instantiating a JavaScript runtime.
func ParseMetadata(name string, content []byte) (*Template, error) {
	st, err := spec.ParseMetadata(name, content)
	if err != nil {
		return nil, err
	}
	return &Template{Template: *st}, nil
}

// Expand is what a call of the template sends: its arguments bound and
// its prompt filled.
func (t *Template) Expand(ctx context.Context, args string, builtins map[string]string) (string, error) {
	return t.ExpandWith(ctx, args, builtins, nil)
}

// ExpandWith expands the template with an optional host bridge for mako.* calls.
func (t *Template) ExpandWith(ctx context.Context, args string, builtins map[string]string, host Host) (string, error) {
	values, err := t.Bind(args)
	if err != nil {
		return "", err
	}
	return t.FillWith(ctx, values, builtins, host)
}

// Load reads the template name from dir.
func Load(dir, name string) (*Template, error) {
	return loadWith(dir, name, Parse)
}

// LoadMetadata reads the template name's front matter and raw body from dir
// without compiling expressions or instantiating a JavaScript runtime.
func LoadMetadata(dir, name string) (*Template, error) {
	return loadWith(dir, name, ParseMetadata)
}

func loadWith(dir, name string, parse func(string, []byte) (*Template, error)) (*Template, error) {
	if !ValidName(name) {
		return nil, errors.New("a template's name has no spaces, slashes or colons")
	}
	path := filepath.Join(dir, name+".md")
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	t, err := parse(name, body)
	if err != nil {
		return nil, err
	}
	t.Path = path
	return t, nil
}

// LoadDir reads the templates in dir, by name in order, and those of its
// files that did not read. A missing dir has none.
func LoadDir(dir string) ([]*Template, []Broken) {
	return loadDirWith(dir, Load)
}

// LoadDirMetadata reads the templates' metadata in dir, by name in order, and
// those of its files whose front matter did not read, without compiling bodies
// or instantiating a JavaScript runtime. A missing dir has none.
func LoadDirMetadata(dir string) ([]*Template, []Broken) {
	return loadDirWith(dir, LoadMetadata)
}

func loadDirWith(dir string, load func(string, string) (*Template, error)) ([]*Template, []Broken) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	slices.Sort(paths)
	var out []*Template
	var broken []Broken
	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".md")
		t, err := load(dir, name)
		if err != nil {
			broken = append(broken, Broken{Name: name, Path: path, Err: err})
			continue
		}
		out = append(out, t)
	}
	return out, broken
}
