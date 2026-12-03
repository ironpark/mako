package spec

import (
	"embed"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
)

// MakerName is the built-in template that has the agent write a template
// from a description and save it through the mako MCP server's
// save_template: //template.
const MakerName = "template"

// PluginMakerName is the built-in template that has the agent build a Mako
// plugin from a description into the node's plugins directory: //plugin.
const PluginMakerName = "plugin"

//go:embed builtin
var builtinFiles embed.FS

// builtinSources are the built-in templates' files, by name.
var builtinSources = map[string]string{
	MakerName:       "builtin/maker.md",
	PluginMakerName: "builtin/plugin.md",
}

// BuiltinNames returns the sorted names of all built-in templates.
func BuiltinNames() []string {
	names := make([]string, 0, len(builtinSources))
	for name := range builtinSources {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

var builtinsMetadata = sync.OnceValue(func() []*Template {
	var out []*Template
	for name, path := range builtinSources {
		data, err := builtinFiles.ReadFile(path)
		if err != nil {
			continue
		}
		t, err := ParseMetadata(name, data)
		if err != nil {
			continue
		}
		t.Builtin = true
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *Template) int { return strings.Compare(a.Name, b.Name) })
	return out
})

// BuiltinTemplates returns the built-in templates' metadata, by name in order.
func BuiltinTemplates() []*Template { return slices.Clone(builtinsMetadata()) }

// BuiltinTemplate returns the built-in template called name, or nil for none.
func BuiltinTemplate(name string) *Template {
	for _, t := range builtinsMetadata() {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// BuiltinSource is the file of the built-in template called name, as it
// is written; nil for none.
func BuiltinSource(name string) []byte {
	path, ok := builtinSources[name]
	if !ok {
		return nil
	}
	data, _ := builtinFiles.ReadFile(path)
	return data
}

// Reference is the template language's reference, in Markdown: what the
// built-in //template tells the agent of it, in its raw block, and what
// docs/usage.md and Settings ▸ Templates show, word for word.
func Reference() string {
	src := string(BuiltinSource(MakerName))
	start := strings.Index(src, "\n{#raw}\n")
	end := strings.LastIndex(src, "{/raw}\n")
	if start < 0 || end < start {
		return ""
	}
	return src[start+len("\n{#raw}\n") : end]
}

// FindStatic reads the template called name using static validation: the
// user's, from dir, or the built-in of the name when dir has none.
func FindStatic(dir, name string) (*Template, error) {
	t, err := LoadStatic(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if b := BuiltinTemplate(name); b != nil {
			return b, nil
		}
	}
	return t, err
}

// FindMetadata reads the template metadata called name: the user's, from dir,
// or the built-in of the name when dir has none.
func FindMetadata(dir, name string) (*Template, error) {
	t, err := LoadMetadata(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if b := BuiltinTemplate(name); b != nil {
			return b, nil
		}
	}
	return t, err
}

// LoadAllMetadata reads the templates' metadata in dir, as LoadDirMetadata
// does, with the built-in templates' metadata no file of dir stands in for, by
// name in order, without instantiating a JavaScript runtime.
func LoadAllMetadata(dir string) ([]*Template, []Broken) {
	out, broken := LoadDirMetadata(dir)
	return mergeWithBuiltins(out, broken, builtinsMetadata())
}

// LoadAllStatic reads the templates in dir using static validation, with the
// built-in templates no file of dir stands in for, by name in order.
func LoadAllStatic(dir string) ([]*Template, []Broken) {
	out, broken := LoadDirStatic(dir)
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
