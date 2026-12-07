package spec

import (
	"embed"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
)

// Built-in meta prompt names.
const (
	// MetaName is the built-in meta prompt that has the agent author a Meta Prompt
	// (v2) from a description and save it via save_meta_prompt: //meta.
	MetaName = "meta"

	// MigrateName is the built-in meta prompt that helps migrate legacy v1
	// prompt templates and api = 1 plugins to v2: //migrate.
	MigrateName = "migrate"

	// PluginName is the built-in meta prompt that has the agent build a Mako
	// Plugin API v2 plugin into the node's plugins directory: //plugin.
	PluginName = "plugin"
)

//go:embed builtin
var builtinFiles embed.FS

// builtinSources are the built-in meta prompts' files, by name.
var builtinSources = map[string]string{
	MetaName:    "builtin/meta.md",
	MigrateName: "builtin/migrate.md",
	PluginName:  "builtin/plugin.md",
}

// BuiltinNames returns the sorted names of all built-in meta prompts.
func BuiltinNames() []string {
	names := make([]string, 0, len(builtinSources))
	for name := range builtinSources {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

var builtinsMetadata = sync.OnceValue(func() []*MetaPrompt {
	var out []*MetaPrompt
	for name, path := range builtinSources {
		data, err := builtinFiles.ReadFile(path)
		if err != nil {
			continue
		}
		m, err := ParseMetadata(name, data)
		if err != nil {
			continue
		}
		m.Builtin = true
		m.Scope = ScopeBuiltin
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *MetaPrompt) int { return strings.Compare(a.Name, b.Name) })
	return out
})

// BuiltinMetaPrompts returns the built-in meta prompts' metadata, by name in order.
func BuiltinMetaPrompts() []*MetaPrompt { return slices.Clone(builtinsMetadata()) }

// BuiltinMetaPrompt returns the built-in meta prompt called name, or nil for none.
func BuiltinMetaPrompt(name string) *MetaPrompt {
	for _, m := range builtinsMetadata() {
		if m.Name == name {
			return m
		}
	}
	return nil
}

// BuiltinSource is the file of the built-in meta prompt called name, as it
// is written; nil for none.
func BuiltinSource(name string) []byte {
	path, ok := builtinSources[name]
	if !ok {
		return nil
	}
	data, _ := builtinFiles.ReadFile(path)
	return data
}

// Reference is the Meta Prompts (v2) language reference, in Markdown: what the
// built-in //meta tells the agent of it, in its raw block, and what
// docs/usage.md and Settings ▸ Meta Prompts show.
func Reference() string {
	src := string(BuiltinSource(MetaName))
	start := strings.Index(src, "\n{#raw}\n")
	end := strings.LastIndex(src, "{/raw}\n")
	if start < 0 || end < start {
		return ""
	}
	return src[start+len("\n{#raw}\n") : end]
}

// FindStatic reads the meta prompt called name using static validation: the
// user's, from dir, or the built-in of the name when dir has none.
func FindStatic(dir, name string) (*MetaPrompt, error) {
	m, err := LoadStatic(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if b := BuiltinMetaPrompt(name); b != nil {
			return b, nil
		}
	}
	return m, err
}

// FindMetadata reads the meta prompt metadata called name: the user's, from dir,
// or the built-in of the name when dir has none.
func FindMetadata(dir, name string) (*MetaPrompt, error) {
	m, err := LoadMetadata(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if b := BuiltinMetaPrompt(name); b != nil {
			return b, nil
		}
	}
	return m, err
}

// LoadAllMetadata reads the meta prompts' metadata in dir, as LoadDirMetadata
// does, with the built-in meta prompts' metadata no file of dir stands in for,
// by name in order, without instantiating a JavaScript runtime.
func LoadAllMetadata(dir string) ([]*MetaPrompt, []Broken) {
	out, broken := LoadDirMetadata(dir)
	return mergeWithBuiltins(out, broken, builtinsMetadata())
}

// LoadAllStatic reads the meta prompts in dir using static validation, with
// the built-in meta prompts no file of dir stands in for, by name in order.
func LoadAllStatic(dir string) ([]*MetaPrompt, []Broken) {
	out, broken := LoadDirStatic(dir)
	return mergeWithBuiltins(out, broken, builtinsMetadata())
}

func mergeWithBuiltins(out []*MetaPrompt, broken []Broken, built []*MetaPrompt) ([]*MetaPrompt, []Broken) {
	for _, b := range built {
		taken := slices.ContainsFunc(out, func(m *MetaPrompt) bool { return m.Name == b.Name }) ||
			slices.ContainsFunc(broken, func(x Broken) bool { return x.Name == b.Name })
		if !taken {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b *MetaPrompt) int { return strings.Compare(a.Name, b.Name) })
	return out, broken
}
