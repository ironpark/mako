package prompttmpl

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent/prompttmpl/spec"
)

// MakerName is the built-in template that has the agent write a template
// from a description and save it through the mako MCP server's
// save_template: //template.
const MakerName = spec.MakerName

// PluginMakerName is the built-in template that has the agent build a Mako
// plugin from a description into the node's plugins directory: //plugin.
const PluginMakerName = spec.PluginMakerName

var builtins = sync.OnceValue(func() []*Template {
	return loadBuiltins(Parse)
})

var builtinsMetadata = sync.OnceValue(func() []*Template {
	return loadBuiltins(ParseMetadata)
})

func loadBuiltins(parse func(string, []byte) (*Template, error)) []*Template {
	var out []*Template
	for _, name := range spec.BuiltinNames() {
		data := spec.BuiltinSource(name)
		if data == nil {
			continue
		}
		t, err := parse(name, data)
		if err != nil {
			continue
		}
		t.Builtin = true
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *Template) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// BuiltinTemplates are the templates mako comes with, by name in order.
func BuiltinTemplates() []*Template { return slices.Clone(builtins()) }

// BuiltinTemplate is the built-in template called name, nil for none.
func BuiltinTemplate(name string) *Template {
	for _, t := range builtins() {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// BuiltinSource is the file of the built-in template called name, as it
// is written; nil for none.
func BuiltinSource(name string) []byte { return spec.BuiltinSource(name) }

// Reference is the template language's reference, in Markdown.
func Reference() string { return spec.Reference() }

// Find reads the template called name: the user's, from dir, or the
// built-in of the name when dir has none.
func Find(dir, name string) (*Template, error) {
	t, err := Load(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if b := BuiltinTemplate(name); b != nil {
			return b, nil
		}
	}
	return t, err
}

// LoadAll reads the templates in dir, as LoadDir does, with the built-in
// templates no file of dir stands in for, by name in order.
func LoadAll(dir string) ([]*Template, []Broken) {
	out, broken := LoadDir(dir)
	return mergeWithBuiltins(out, broken, builtins())
}

// LoadAllMetadata reads the templates' metadata in dir, as LoadDirMetadata
// does, with the built-in templates' metadata no file of dir stands in for, by
// name in order, without instantiating a JavaScript runtime.
func LoadAllMetadata(dir string) ([]*Template, []Broken) {
	out, broken := LoadDirMetadata(dir)
	return mergeWithBuiltins(out, broken, builtinsMetadata())
}

func mergeWithBuiltins(out []*Template, broken []Broken, built []*Template) ([]*Template, []Broken) {
	for _, b := range built {
		taken := slices.ContainsFunc(out, func(t *Template) bool { return t.Name == b.Name }) ||
			slices.ContainsFunc(broken, func(x Broken) bool { return x.Name == b.Name })
		if !taken {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b *Template) int { return strings.Compare(a.Name, b.Name) })
	return out, broken
}
